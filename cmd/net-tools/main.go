// Command net-tools 是 Pod 内网络调试工具的客户端二进制。
//
// 工作流：横幅 → LDAP 登录（最多 3 次） → 建立 WSS 长连 → PTY 包 bash
// → 三向 IO + 实时录制推帧 → exit/Ctrl-D/超时/信号 → end/abort 帧 → 回放链接。
//
// 全程零本地写：token、cast 数据、session_id 全部仅在内存。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"net-tools/internal/cast"
	"net-tools/internal/login"
	"net-tools/internal/meta"
	"net-tools/internal/ptywrap"
	"net-tools/internal/recorder"
	"net-tools/internal/signals"
	"net-tools/internal/term"
	"net-tools/internal/version"
	"net-tools/internal/wsclient"
)

const (
	maxLoginAttempts = 3
	flushOnExit      = 2 * time.Second
	wsCloseTimeout   = 2 * time.Second
)

func init() {
	if version.OpsAPIURL == "" {
		fmt.Fprintln(os.Stderr, "fatal: opsAPIURL not injected at build time (use Makefile)")
		os.Exit(2)
	}
	// 禁止 core dump，减少 token 被 dump 的窗口（非 Linux 为 no-op）
	disableCoreDump()
}

func main() {
	if handleSimpleArgs() {
		return
	}

	term.PrintBanner(version.Version)

	info := meta.Collect()

	resp, err := loginLoop(info)
	if err != nil {
		// loginLoop 已打过日志，这里只决定退出码
		os.Exit(1)
	}

	if err := runSession(resp); err != nil {
		fmt.Fprintf(os.Stderr, "session error: %v\r\n", err)
		os.Exit(1)
	}
}

// handleSimpleArgs 处理 --version / --help。返回 true 表示已处理并应退出。
func handleSimpleArgs() bool {
	if len(os.Args) < 2 {
		return false
	}
	switch os.Args[1] {
	case "--version", "-v", "version":
		fmt.Println(version.String())
		fmt.Println("ops-api:", version.OpsAPIURL)
		return true
	case "--help", "-h", "help":
		fmt.Println("Usage: net-tools")
		fmt.Println("       net-tools --version")
		fmt.Println("")
		fmt.Println("启动后输入 LDAP 用户名/密码，所有操作将被记录到服务端审计系统。")
		return true
	}
	return false
}

func loginLoop(info meta.ClientInfo) (*login.Response, error) {
	for attempt := 1; attempt <= maxLoginAttempts; attempt++ {
		username, err := term.ReadUsername("Username: ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "read username: %v\r\n", err)
			return nil, err
		}
		if username == "" {
			fmt.Fprintln(os.Stderr, "用户名不能为空")
			continue
		}

		password, err := term.ReadPasswordMasked("Password: ")
		if err != nil {
			if errors.Is(err, term.ErrInterrupted) || errors.Is(err, io.EOF) {
				return nil, err
			}
			fmt.Fprintf(os.Stderr, "read password: %v\r\n", err)
			return nil, err
		}

		resp, err := login.Do(username, password, info)
		// best-effort 立刻让 password 变量失去引用
		password = ""
		if err == nil {
			return resp, nil
		}
		// 首次出现的 error 在 login 包内部已抛出含 verb；这里仅转述给用户
		fmt.Fprintf(os.Stderr, "登录失败: %v\r\n", err)
		if attempt == maxLoginAttempts {
			return nil, err
		}
	}
	return nil, errors.New("login attempts exhausted")
}

func runSession(resp *login.Response) error {
	enc := cast.New()

	var (
		handler *signals.AbortHandler
		ws      *wsclient.Client
	)

	ws = wsclient.New(resp.StreamURL, resp.Token, wsclient.Options{
		OnStop: func(reason string) {
			fmt.Fprintf(os.Stderr, "\r\n服务端终止会话: %s\r\n", reason)
		},
		OnWarn: func(msg string) {
			fmt.Fprintf(os.Stderr, "\r\n[warn] %s\r\n", msg)
		},
		OnFatal: func(err error) {
			if handler != nil {
				handler.HandleConnectionLost(nil)
			} else {
				fmt.Fprintf(os.Stderr, "ws fatal: %v\r\n", err)
				os.Exit(1)
			}
		},
		OnState: func(s wsclient.State) {
			switch s {
			case wsclient.StateRecovering:
				fmt.Fprint(os.Stderr, "\r\n⚠ 服务端连接中断，重连中...\r\n")
			case wsclient.StateActive:
				// 主动恢复时不打扰
			}
		},
	})

	if err := ws.Connect(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "ws connect: %v\r\n", err)
		return err
	}
	defer ws.Close(wsCloseTimeout)

	rec := recorder.New(enc, ws)
	handler = signals.New(rec, func() { _ = ws.Close(1 * time.Second) })

	defer signals.HandlePanic(handler)

	term.PrintLoginOK(resp.SessionID, resp.AvailableTools)
	_ = rec.Marker("login_ok")

	idle := time.Duration(resp.IdleTimeoutSec) * time.Second
	maxD := time.Duration(resp.MaxDurationSec) * time.Second

	var sess *ptywrap.Session
	sess = ptywrap.New(rec, ptywrap.Options{
		IdleTimeout: idle,
		MaxDuration: maxD,
		OnTimeout: func(reason ptywrap.TimeoutReason) {
			handler.HandleTimeout(timeoutReasonToCast(reason), sess.ChildProcess())
		},
	})

	stopSig := handler.Install(func() *os.Process {
		return sess.ChildProcess()
	})
	defer stopSig()

	exitCode, err := sess.Run(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "ptywrap: %v\r\n", err)
	}

	_ = rec.End(exitCode)
	rec.FlushUrgent(flushOnExit)

	term.PrintExitMessage(replayURL(resp.SessionID))

	if exitCode != 0 {
		os.Exit(exitCode)
	}
	return nil
}

func timeoutReasonToCast(r ptywrap.TimeoutReason) string {
	switch r {
	case ptywrap.TimeoutIdle:
		return cast.AbortIdle
	case ptywrap.TimeoutMax:
		return cast.AbortMaxDuration
	}
	return string(r)
}

// replayURL 由 ops-api 地址猜测 ops-fe 域名（替换 ops-api → ops-fe）。
// MVP 阶段没有播放页面（小宝说 P1 再做），这里仅作为退出提示文本。
func replayURL(sessionID string) string {
	base := strings.Replace(version.OpsAPIURL, "ops-api", "ops-fe", 1)
	base = strings.TrimRight(base, "/")
	return base + "/net-tools/sessions/" + sessionID
}
