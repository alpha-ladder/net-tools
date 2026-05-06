// Package recorder 把 PTY 字节流转换为 cast 协议帧，通过 wsclient 发送到
// 服务端。对外暴露 io.Writer 与高层事件方法（Marker / Abort / End）。
//
// 设计要点：
//   - 全程零本地写：所有帧仅在内存 ringbuffer（wsclient 内部）
//   - cast.Encoder 已经处理 UTF-8 边界和单帧大小上限
//   - 总输出字节/帧数计数用于 end 帧的 bytes/frames 字段
//   - FlushUrgent 给信号路径用，等所有帧被服务端 ack 或超时
package recorder

import (
	"errors"
	"sync/atomic"
	"time"

	"net-tools/internal/cast"
	"net-tools/internal/wsclient"
)

// MaxSessionBytes 单会话录像总字节上限；超过后写入超限 marker 并停止录制。
const MaxSessionBytes int64 = 50 * 1024 * 1024

// Recorder 聚合 cast.Encoder 与 wsclient.Client。
//
// 实现 io.Writer，PTY 输出可直接 io.Copy 到这里。
type Recorder struct {
	enc *cast.Encoder
	ws  *wsclient.Client

	bytesTotal  atomic.Int64
	framesTotal atomic.Int64
	overlimit   atomic.Bool
	closed      atomic.Bool
}

// New 构造 Recorder。enc 与 ws 由调用方在外面创建，便于测试替换。
func New(enc *cast.Encoder, ws *wsclient.Client) *Recorder {
	return &Recorder{enc: enc, ws: ws}
}

// Header 发送会话首帧。env 传 SHELL/TERM 等键。
func (r *Recorder) Header(width, height int, env map[string]string) error {
	return r.send(r.enc.Header(width, height, env))
}

// Write 实现 io.Writer，把 PTY 输出切帧后逐帧 Send。
//
// 返回值 n 始终等于 len(p)（即使发送失败，也声称已"接收"，避免 io.Copy
// 中断 PTY；实际错误通过 wsclient.OnFatal 回调传给上层）。
func (r *Recorder) Write(p []byte) (int, error) {
	if r.closed.Load() {
		return 0, errors.New("recorder closed")
	}
	if r.overlimit.Load() {
		// 已超限：丢弃但仍声称写完，避免 PTY 阻塞
		return len(p), nil
	}
	frames := r.enc.Output(p)
	for _, f := range frames {
		_ = r.send(f)
		r.framesTotal.Add(1)
	}
	if newTotal := r.bytesTotal.Add(int64(len(p))); newTotal > MaxSessionBytes {
		r.overlimit.Store(true)
		_ = r.send(r.enc.Marker("size_limit_exceeded"))
	}
	return len(p), nil
}

// Resize 在终端尺寸变化时调用。
func (r *Recorder) Resize(w, h int) error {
	return r.send(r.enc.Resize(w, h))
}

// Marker 写入回放可视化标记点（如 "login_ok"、"abort"）。
func (r *Recorder) Marker(label string) error {
	return r.send(r.enc.Marker(label))
}

// WriteAbort 在异常退出路径调用。reason 取 cast.Abort* 常量。
func (r *Recorder) WriteAbort(reason, signal, detail, stack string, exitCode int) error {
	pending := r.ws.PendingCount()
	return r.send(r.enc.Abort(reason, signal, detail, stack, exitCode, pending))
}

// End 写入会话正常收尾帧。
func (r *Recorder) End(exitCode int) error {
	return r.send(r.enc.End(exitCode, r.bytesTotal.Load(), r.framesTotal.Load()))
}

// FlushUrgent 等所有已 send 帧被服务端 ack，或 timeout 到达。
//
// 信号处理路径专用：保证 abort 帧尽量送达。
func (r *Recorder) FlushUrgent(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if r.ws.PendingCount() == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Stats 用于 end 帧 / 调试。
func (r *Recorder) Stats() (bytes, frames int64) {
	return r.bytesTotal.Load(), r.framesTotal.Load()
}

// Close 标记 Recorder 关闭，后续 Write 返回错误。
//
// 真正断开 WS 由调用方 ws.Close() 完成（解耦录制器与连接生命周期）。
func (r *Recorder) Close() error {
	r.closed.Store(true)
	return nil
}

func (r *Recorder) send(f cast.Frame) error {
	return r.ws.Send(f)
}
