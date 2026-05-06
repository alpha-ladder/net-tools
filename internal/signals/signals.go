// Package signals 处理 net-tools 主进程的异常退出，把信号 / panic / 超时
// 转换为 abort 帧 + 紧急 flush + 优雅退出。
//
// 不可捕获场景（SIGKILL / OOMKill）由服务端检测 WS 断开兜底，本包不处理。
package signals

import (
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"sync/atomic"
	"syscall"
	"time"

	"net-tools/internal/cast"
	"net-tools/internal/recorder"
)

// FlushTimeout 是 abort 帧紧急 flush 的最长等待。
const FlushTimeout = 2 * time.Second

// AbortHandler 把异常事件统一转成 abort 帧 + flush + 退出。
type AbortHandler struct {
	rec *recorder.Recorder

	// onShutdown 在 abort 帧已 flush（或超时）后调用，用于关闭 WS / 还原终端。
	onShutdown func()

	fired atomic.Bool
}

// New 构造 AbortHandler。onShutdown 可为 nil。
func New(rec *recorder.Recorder, onShutdown func()) *AbortHandler {
	if onShutdown == nil {
		onShutdown = func() {}
	}
	return &AbortHandler{rec: rec, onShutdown: onShutdown}
}

// Install 注册 OS 信号 handler。childGetter 在收到信号时调用获取当前
// PTY 子进程（可能尚未启动，返回 nil）。
//
// 返回的 stop 函数在进程正常退出路径调用，反注册 handler。
func (h *AbortHandler) Install(childGetter func() *os.Process) (stop func()) {
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh,
		syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP,
		syscall.SIGQUIT, syscall.SIGPIPE,
		syscall.SIGUSR1, syscall.SIGUSR2,
	)

	// Linux 专属：父进程异常退出时让自己也收到 SIGTERM；
	// 非 Linux 上为 no-op，便于本地开发 vet/test。
	setParentDeathSignal()

	if childGetter == nil {
		childGetter = func() *os.Process { return nil }
	}

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-doneCh:
			return
		case sig := <-sigCh:
			h.handleSignal(sig, childGetter())
		}
		// 第二次信号：硬退出
		<-sigCh
		os.Exit(130)
	}()

	return func() {
		signal.Stop(sigCh)
		close(doneCh)
	}
}

func (h *AbortHandler) handleSignal(sig os.Signal, child *os.Process) {
	if !h.fired.CompareAndSwap(false, true) {
		return
	}
	sigName := signalName(sig)
	exitCode := 128 + signalNum(sig)

	if err := h.rec.WriteAbort(cast.AbortSignal, sigName, "", "", exitCode); err != nil {
		fmt.Fprintf(os.Stderr, "signals: write abort: %v\n", err)
	}
	h.rec.FlushUrgent(FlushTimeout)

	if child != nil {
		_ = child.Signal(sig)
		// 给子进程最多 1s 退出
		done := make(chan struct{})
		go func() { _, _ = child.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(1 * time.Second):
		}
	}

	h.onShutdown()
	os.Exit(exitCode)
}

// HandleTimeout 把 idle / max_duration 超时转成 abort 帧并退出。
//
// reason 取 cast.AbortIdle / cast.AbortMaxDuration。
func (h *AbortHandler) HandleTimeout(reason string, child *os.Process) {
	if !h.fired.CompareAndSwap(false, true) {
		return
	}
	if err := h.rec.WriteAbort(reason, "", "", "", 124); err != nil {
		fmt.Fprintf(os.Stderr, "signals: write abort: %v\n", err)
	}
	h.rec.FlushUrgent(FlushTimeout)
	if child != nil {
		_ = child.Signal(syscall.SIGTERM)
	}
	h.onShutdown()
	os.Exit(124)
}

// HandlePanic 在 main 顶层 defer 中调用：捕获 panic，写 abort 帧，再 re-panic
// 保留原始堆栈便于调试。
//
//	defer signals.HandlePanic(handler)
func HandlePanic(h *AbortHandler) {
	r := recover()
	if r == nil {
		return
	}
	if h != nil && h.fired.CompareAndSwap(false, true) {
		stack := string(debug.Stack())
		_ = h.rec.WriteAbort(cast.AbortPanic, "", fmt.Sprint(r), stack, 2)
		h.rec.FlushUrgent(FlushTimeout)
		h.onShutdown()
	}
	panic(r)
}

// HandleConnectionLost 在 WS 重连失败超时时调用。
func (h *AbortHandler) HandleConnectionLost(child *os.Process) {
	if !h.fired.CompareAndSwap(false, true) {
		return
	}
	// 此时 WS 已断，abort 帧大概率发不出去，但仍尝试一次（有可能恰好重连成功）
	_ = h.rec.WriteAbort(cast.AbortConnectLost, "", "", "", 1)
	h.rec.FlushUrgent(500 * time.Millisecond)
	if child != nil {
		_ = child.Signal(syscall.SIGTERM)
	}
	h.onShutdown()
	os.Exit(1)
}

func signalNum(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return int(s)
	}
	return 15 // 兜底当 SIGTERM
}

func signalName(sig os.Signal) string {
	if s, ok := sig.(syscall.Signal); ok {
		return s.String()
	}
	return sig.String()
}
