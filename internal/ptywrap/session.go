// Package ptywrap 在宿主 PTY 上启动一个受限 bash 子进程，建立子 PTY，
// 完成 stdin/stdout 双向转发并把输出复制给 recorder。
//
// 同时负责：
//   - SIGWINCH 转发与 cast resize 帧
//   - idle timeout（最近一次按键时间）
//   - max duration timeout
//
// 信号处理（SIGINT/SIGTERM 等）不在本包，由 internal/signals 单独管理。
package ptywrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"

	"net-tools/internal/recorder"
)

// TimeoutReason 描述 idle / max 哪一种超时被触发。
type TimeoutReason string

const (
	TimeoutIdle TimeoutReason = "idle"
	TimeoutMax  TimeoutReason = "max_duration"
)

// Options 是会话的可调参数。
type Options struct {
	// ShellPath 默认 /bin/bash；alpine 镜像可能要传 /bin/sh。
	ShellPath string
	// ShellArgs 默认 ["--restricted","--noprofile","--norc"]；
	// /bin/sh 不支持 --restricted，调用方自行传 nil 或仅 ["-i"]。
	ShellArgs []string
	// ToolsBinDir 注入到 PATH 最前面，预装工具的目录。
	ToolsBinDir string
	// IdleTimeout 默认 10 分钟。
	IdleTimeout time.Duration
	// MaxDuration 默认 2 小时。
	MaxDuration time.Duration
	// OnTimeout 在 idle 或 max 触发时调用，外部据此发 abort 帧 + 终止会话。
	OnTimeout func(reason TimeoutReason)
}

func (o *Options) applyDefaults() {
	if o.ShellPath == "" {
		o.ShellPath = "/bin/bash"
	}
	if o.ShellArgs == nil {
		o.ShellArgs = []string{"--restricted", "--noprofile", "--norc"}
	}
	if o.ToolsBinDir == "" {
		o.ToolsBinDir = "/usr/local/net-tools/bin"
	}
	if o.IdleTimeout == 0 {
		o.IdleTimeout = 10 * time.Minute
	}
	if o.MaxDuration == 0 {
		o.MaxDuration = 2 * time.Hour
	}
	if o.OnTimeout == nil {
		o.OnTimeout = func(TimeoutReason) {}
	}
}

// Session 是一次 PTY 包装会话。Run 之前可调 ChildProcess 拿到 *exec.Cmd
// 的引用，便于信号处理器转发信号给子 shell。
type Session struct {
	rec  *recorder.Recorder
	opts Options

	cmd  *exec.Cmd
	ptmx *os.File

	startTime time.Time
	lastInput atomic.Int64 // unix nano

	// 用于让 timeout goroutine 在 Run 返回后停下来
	stopTimers chan struct{}
}

// New 构造 Session（未启动）。
func New(rec *recorder.Recorder, opts Options) *Session {
	opts.applyDefaults()
	return &Session{rec: rec, opts: opts, stopTimers: make(chan struct{})}
}

// ChildProcess 在 Run 启动后返回 *os.Process；信号处理器用它向 bash
// 转发 SIGTERM/SIGINT。Run 之前返回 nil。
func (s *Session) ChildProcess() *os.Process {
	if s.cmd == nil {
		return nil
	}
	return s.cmd.Process
}

// PTY 返回底层 *os.File，用于在 cleanup 时强制关闭。
func (s *Session) PTY() *os.File { return s.ptmx }

// Run 启动 bash 并阻塞到子进程退出或 ctx 取消。返回子进程退出码。
//
// 错误首次产生即记录到 stderr；返回值不再二次包装日志。
func (s *Session) Run(ctx context.Context) (int, error) {
	s.startTime = time.Now()
	s.lastInput.Store(s.startTime.UnixNano())

	// 1. 拿宿主终端尺寸
	w, h, err := termSize(int(os.Stdin.Fd()))
	if err != nil {
		fmt.Fprintf(os.Stderr, "ptywrap: get term size: %v\n", err)
		w, h = 80, 24
	}

	// 2. 启动 bash 子进程到 PTY
	cmd := exec.Command(s.opts.ShellPath, s.opts.ShellArgs...)
	cmd.Env = buildShellEnv(s.opts.ToolsBinDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(w), Rows: uint16(h)})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ptywrap: pty start: %v\n", err)
		return 0, err
	}
	s.cmd = cmd
	s.ptmx = ptmx
	defer func() {
		_ = ptmx.Close()
	}()

	// 3. 写 cast header（含初始尺寸）
	if err := s.rec.Header(w, h, map[string]string{
		"SHELL": s.opts.ShellPath,
		"TERM":  os.Getenv("TERM"),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "ptywrap: cast header: %v\n", err)
	}

	// 4. 宿主 stdin 切 raw mode
	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		fmt.Fprintf(os.Stderr, "ptywrap: makeraw: %v\n", err)
	} else {
		defer term.Restore(int(os.Stdin.Fd()), oldState)
	}

	// 5. SIGWINCH 转发
	winchDone := s.installWinchForwarder(ptmx)
	defer close(winchDone)

	// 6. idle / max timer
	go s.timerLoop()

	// 7. 三向 IO
	//    stdin -> ptmx
	//    ptmx  -> stdout & recorder
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				s.lastInput.Store(time.Now().UnixNano())
				if _, werr := ptmx.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	mw := io.MultiWriter(os.Stdout, s.rec)
	_, copyErr := io.Copy(mw, ptmx)

	// 8. 等待子进程退出
	close(s.stopTimers)
	waitErr := cmd.Wait()
	exitCode := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			fmt.Fprintf(os.Stderr, "ptywrap: cmd.Wait: %v\n", waitErr)
		}
	}
	_ = copyErr // PTY 关闭时 io.Copy 通常返回 EIO，不算错误
	_ = ctx     // 当前未通过 ctx 主动停止；信号处理走 syscall 路径
	return exitCode, nil
}

func (s *Session) installWinchForwarder(ptmx *os.File) chan struct{} {
	done := make(chan struct{})
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGWINCH)
	go func() {
		defer signal.Stop(ch)
		for {
			select {
			case <-done:
				return
			case <-ch:
				w, h, err := termSize(int(os.Stdin.Fd()))
				if err != nil {
					continue
				}
				_ = pty.Setsize(ptmx, &pty.Winsize{Cols: uint16(w), Rows: uint16(h)})
				_ = s.rec.Resize(w, h)
			}
		}
	}()
	return done
}

func (s *Session) timerLoop() {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	idle := s.opts.IdleTimeout
	maxD := s.opts.MaxDuration
	for {
		select {
		case <-s.stopTimers:
			return
		case <-tick.C:
			now := time.Now()
			if now.Sub(s.startTime) >= maxD {
				s.opts.OnTimeout(TimeoutMax)
				return
			}
			lastNs := s.lastInput.Load()
			if lastNs > 0 && time.Since(time.Unix(0, lastNs)) >= idle {
				s.opts.OnTimeout(TimeoutIdle)
				return
			}
		}
	}
}

func termSize(fd int) (int, int, error) {
	w, h, err := term.GetSize(fd)
	return w, h, err
}
