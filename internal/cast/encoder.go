package cast

import (
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// MaxOutputFrameBytes 单条 output 帧 data 字段的上限；超出会拆成多帧。
const MaxOutputFrameBytes = 16 * 1024

// Encoder 负责帧序号分配、相对时间计算、UTF-8 安全切分。
//
// 所有方法可并发调用——序号用原子计数；UTF-8 buffer 仅在 Output 路径用，
// 且 Output 调用方（recorder）保证串行。
type Encoder struct {
	startMono time.Time
	seq       atomic.Uint64

	mu      sync.Mutex
	utf8Buf []byte // 上一帧切剩的不完整 UTF-8 字节
}

// New 返回一个新 Encoder，startMono 用作相对时间起点。
func New() *Encoder {
	return &Encoder{startMono: time.Now()}
}

// Header 构造首帧 hdr。env 中常见放 SHELL / TERM 以便回放还原。
func (e *Encoder) Header(width, height int, env map[string]string) Frame {
	return Frame{
		Kind:   KindHeader,
		Seq:    e.nextSeq(),
		Width:  width,
		Height: height,
		Env:    env,
	}
}

// Output 把 PTY 字节流编码为一个或多个 output 帧。
//
// 跨调用 buffer 不完整的 UTF-8 字节，避免把多字节字符切断后变成乱码。
// 单帧超过 MaxOutputFrameBytes 时拆多帧，且每帧切到 UTF-8 边界。
func (e *Encoder) Output(p []byte) []Frame {
	e.mu.Lock()
	defer e.mu.Unlock()

	if len(p) == 0 && len(e.utf8Buf) == 0 {
		return nil
	}
	data := append(e.utf8Buf, p...)
	e.utf8Buf = nil

	// 找完整 UTF-8 末尾边界。utf8.RuneStart 配合 DecodeRune 判断结尾是否完整。
	valid := validUTF8Prefix(data)
	if valid < len(data) {
		// 残留留到下次
		e.utf8Buf = append(e.utf8Buf, data[valid:]...)
		data = data[:valid]
	}
	if len(data) == 0 {
		return nil
	}

	now := e.elapsed()
	var frames []Frame
	for len(data) > 0 {
		end := len(data)
		if end > MaxOutputFrameBytes {
			end = utf8SafeBoundary(data, MaxOutputFrameBytes)
			if end == 0 {
				// 极端：单个 rune 超过 MaxOutputFrameBytes（不可能 utf8 最大 4 字节）
				end = MaxOutputFrameBytes
			}
		}
		frames = append(frames, Frame{
			Kind: KindOutput,
			Seq:  e.nextSeq(),
			T:    now,
			Data: string(data[:end]),
		})
		data = data[end:]
	}
	return frames
}

// Resize 构造 r 帧。
func (e *Encoder) Resize(w, h int) Frame {
	return Frame{Kind: KindResize, Seq: e.nextSeq(), T: e.elapsed(), W: w, H: h}
}

// Marker 构造 m 帧（用于回放可视化关键事件）。
func (e *Encoder) Marker(label string) Frame {
	return Frame{Kind: KindMarker, Seq: e.nextSeq(), T: e.elapsed(), Label: label}
}

// Heartbeat 构造 hb 帧（无业务流量时维持连接）。
func (e *Encoder) Heartbeat() Frame {
	return Frame{Kind: KindHeartbeat, Seq: e.nextSeq(), T: e.elapsed()}
}

// Abort 构造 abort 帧（异常退出标记）。
func (e *Encoder) Abort(reason, signal, detail, stack string, exitCode, pending int) Frame {
	exit := exitCode
	return Frame{
		Kind:    KindAbort,
		Seq:     e.nextSeq(),
		T:       e.elapsed(),
		Reason:  reason,
		Signal:  signal,
		Detail:  detail,
		Stack:   truncate(stack, 4096),
		Exit:    &exit,
		Pending: pending,
	}
}

// End 构造 end 帧（正常退出）。
func (e *Encoder) End(exitCode int, totalBytes, totalFrames int64) Frame {
	exit := exitCode
	return Frame{
		Kind:   KindEnd,
		Seq:    e.nextSeq(),
		T:      e.elapsed(),
		Exit:   &exit,
		Bytes:  totalBytes,
		Frames: totalFrames,
	}
}

func (e *Encoder) nextSeq() uint64 {
	return e.seq.Add(1)
}

func (e *Encoder) elapsed() float64 {
	return time.Since(e.startMono).Seconds()
}

// validUTF8Prefix 返回 b 中以完整 UTF-8 结尾的最长前缀长度。
func validUTF8Prefix(b []byte) int {
	if utf8.Valid(b) {
		return len(b)
	}
	// 从尾部回退最多 3 字节找完整 rune 边界
	for i := 1; i <= 3 && i <= len(b); i++ {
		if utf8.Valid(b[:len(b)-i]) {
			return len(b) - i
		}
	}
	return 0
}

// utf8SafeBoundary 在不超过 limit 的前提下，向前找到 UTF-8 rune 边界。
func utf8SafeBoundary(b []byte, limit int) int {
	if limit >= len(b) {
		return len(b)
	}
	// 从 limit 向前最多回退 3 字节找 rune 起始
	for i := 0; i < 4 && limit-i > 0; i++ {
		if utf8.RuneStart(b[limit-i]) {
			return limit - i
		}
	}
	return limit
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// 截到 UTF-8 边界
	cut := utf8SafeBoundary([]byte(s), max)
	return s[:cut]
}
