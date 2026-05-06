// Package wsclient 实现客户端到 ops-api 的 WebSocket 长连接，负责帧推送、
// 心跳、ack 跟踪、断线重连。
//
// 协议见 doc/design.md §5.5。设计原则：
//   - 每帧立即 flush，应用层不做累积
//   - 在内存 ringbuffer（带上限）维持已 send 但未 ack 的帧；WS 断开重连后
//     先重发这部分再继续新帧
//   - 心跳由本包内自动维护（每 5s 发 hb，10s 收不到任何下行视为断开）
//   - 重连窗口 30s；超时则视为会话不可继续，调用 OnFatal 回调
package wsclient

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"net-tools/internal/cast"
	"net-tools/internal/version"
)

const (
	heartbeatInterval = 5 * time.Second
	readIdleTimeout   = 10 * time.Second
	writeWait         = 5 * time.Second
	dialTimeout       = 10 * time.Second
	reconnectWindow   = 30 * time.Second
	reconnectBackoff  = 1 * time.Second
)

// ErrClosed 在 Close 后再 Send 时返回。
var ErrClosed = errors.New("wsclient closed")

// Client 是 WS 推帧客户端。零值不可用，必须 New。
//
// 生命周期：
//
//	c := New(streamURL, token)
//	if err := c.Connect(ctx); err != nil { ... }
//	defer c.Close(2 * time.Second)
//	c.Send(frame)
type Client struct {
	streamURL string
	token     string

	sendCh chan cast.Frame
	// pending 是已 send 但未 ack 的帧（按 seq 顺序），用于断线重发。
	pending   []cast.Frame
	pendingMu sync.Mutex

	maxPending int // pending + sendCh 的总容量上限

	conn   *websocket.Conn
	connMu sync.RWMutex

	lastAcked atomic.Uint64

	// 状态
	closeOnce sync.Once
	quit      chan struct{}
	done      chan struct{}

	// 事件回调（连接生命周期内可调，调用方需保证非空）
	onStop  func(reason string)
	onWarn  func(msg string)
	onFatal func(err error)
	onState func(state State)
}

// State 反映连接状态变更。
type State int

const (
	StateConnecting State = iota
	StateActive
	StateRecovering
	StateClosed
)

// Options 配置可选回调与缓冲容量。
type Options struct {
	OnStop  func(reason string)
	OnWarn  func(msg string)
	OnFatal func(err error)
	OnState func(state State)
	// MaxPending 是 sendCh + pending 帧数上限；超出 Send 阻塞造成 PTY 反压。
	// 默认 1024。
	MaxPending int
}

// New 创建一个未连接的 Client。token 用作 Bearer 鉴权。
func New(streamURL, token string, opts Options) *Client {
	if opts.MaxPending == 0 {
		opts.MaxPending = 1024
	}
	noop := func(...any) {}
	_ = noop
	return &Client{
		streamURL:  streamURL,
		token:      token,
		sendCh:     make(chan cast.Frame, opts.MaxPending),
		maxPending: opts.MaxPending,
		quit:       make(chan struct{}),
		done:       make(chan struct{}),
		onStop:     orStop(opts.OnStop),
		onWarn:     orWarn(opts.OnWarn),
		onFatal:    orFatal(opts.OnFatal),
		onState:    orState(opts.OnState),
	}
}

// Connect 阻塞地完成首次握手，并启动后台 read/write/heartbeat goroutine。
//
// 返回前若握手失败则不会启动后台 goroutine。
func (c *Client) Connect(ctx context.Context) error {
	c.onState(StateConnecting)
	if err := c.dial(ctx); err != nil {
		return err
	}
	c.onState(StateActive)
	go c.runLoop()
	return nil
}

// Send 把帧入队。队列满（pending + sendCh ≥ MaxPending）会阻塞，借此把背压
// 传导到 PTY，避免无限内存增长。
func (c *Client) Send(f cast.Frame) error {
	select {
	case <-c.quit:
		return ErrClosed
	case c.sendCh <- f:
		return nil
	}
}

// LastAckedSeq 返回服务端最后累计 ack 的 seq。重连续传时使用。
func (c *Client) LastAckedSeq() uint64 {
	return c.lastAcked.Load()
}

// PendingCount 返回当前已发未 ack 的帧数（含 sendCh 中尚未发送的）。
func (c *Client) PendingCount() int {
	c.pendingMu.Lock()
	n := len(c.pending)
	c.pendingMu.Unlock()
	return n + len(c.sendCh)
}

// Close 关闭连接。先停止接受新帧，等待 sendCh 排空或 timeout 到达。
func (c *Client) Close(timeout time.Duration) error {
	c.closeOnce.Do(func() {
		close(c.quit)
	})
	select {
	case <-c.done:
	case <-time.After(timeout):
	}
	c.connMu.Lock()
	if c.conn != nil {
		_ = c.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(writeWait),
		)
		_ = c.conn.Close()
	}
	c.connMu.Unlock()
	c.onState(StateClosed)
	return nil
}

// runLoop 是主写循环；read/heartbeat 各自独立 goroutine。
func (c *Client) runLoop() {
	defer close(c.done)

	readErr := make(chan error, 1)
	go c.readLoop(readErr)

	hbTicker := time.NewTicker(heartbeatInterval)
	defer hbTicker.Stop()

	enc := cast.New() // 仅用于构造 hb 帧的相对时间；与外部主 encoder 共享语义即可
	_ = enc

	for {
		select {
		case <-c.quit:
			return

		case err := <-readErr:
			// 读端报错 → 进入重连
			if !c.handleDisconnect(err) {
				c.onFatal(err)
				return
			}
			readErr = make(chan error, 1)
			go c.readLoop(readErr)

		case f := <-c.sendCh:
			if err := c.writeFrame(f); err != nil {
				// 把当前帧塞回 pending，再尝试重连
				c.pendingMu.Lock()
				c.pending = append(c.pending, f)
				c.pendingMu.Unlock()
				if !c.handleDisconnect(err) {
					c.onFatal(err)
					return
				}
				readErr = make(chan error, 1)
				go c.readLoop(readErr)
			}

		case <-hbTicker.C:
			// 发送 hb 帧（seq 由外部 encoder 提供时为准；这里直接构造一个 0 seq 的轻量 hb）
			// 注意：服务端识别 k=hb 即可，不依赖 seq。
			if err := c.writeRaw(cast.Frame{Kind: cast.KindHeartbeat}); err != nil {
				if !c.handleDisconnect(err) {
					c.onFatal(err)
					return
				}
				readErr = make(chan error, 1)
				go c.readLoop(readErr)
			}
		}
	}
}

// writeFrame 写一个会被 ack 的帧（即所有非 hb 帧）。写出后追加到 pending。
func (c *Client) writeFrame(f cast.Frame) error {
	if err := c.writeRaw(f); err != nil {
		return err
	}
	if f.Kind != cast.KindHeartbeat {
		c.pendingMu.Lock()
		c.pending = append(c.pending, f)
		c.pendingMu.Unlock()
	}
	return nil
}

func (c *Client) writeRaw(f cast.Frame) error {
	c.connMu.RLock()
	conn := c.conn
	c.connMu.RUnlock()
	if conn == nil {
		return errors.New("not connected")
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
	return conn.WriteMessage(websocket.TextMessage, data)
}

// readLoop 阻塞读下行帧，处理 ack/stop/warn/hb；任何错误返回 readErr。
func (c *Client) readLoop(errCh chan<- error) {
	c.connMu.RLock()
	conn := c.conn
	c.connMu.RUnlock()
	if conn == nil {
		errCh <- errors.New("not connected")
		return
	}
	conn.SetReadDeadline(time.Now().Add(readIdleTimeout))
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			errCh <- err
			return
		}
		conn.SetReadDeadline(time.Now().Add(readIdleTimeout))

		var f cast.Frame
		if err := json.Unmarshal(raw, &f); err != nil {
			continue // 忽略畸形帧，让连接继续
		}
		switch f.Kind {
		case cast.KindAck:
			c.applyAck(f.LastSeq)
		case cast.KindHeartbeat:
			// nothing
		case cast.KindStop:
			c.onStop(f.Reason)
			errCh <- fmt.Errorf("server stop: %s", f.Reason)
			return
		case cast.KindWarn:
			c.onWarn(f.Msg)
		}
	}
}

func (c *Client) applyAck(lastSeq uint64) {
	if lastSeq == 0 {
		return
	}
	prev := c.lastAcked.Load()
	if lastSeq <= prev {
		return
	}
	c.lastAcked.Store(lastSeq)
	c.pendingMu.Lock()
	// 丢弃 seq ≤ lastSeq 的帧
	cut := 0
	for cut < len(c.pending) && c.pending[cut].Seq <= lastSeq {
		cut++
	}
	c.pending = c.pending[cut:]
	c.pendingMu.Unlock()
}

// handleDisconnect 关闭旧连接，做最长 reconnectWindow 的重连尝试，并补发 pending。
// 返回 true 表示已恢复；false 表示放弃。
func (c *Client) handleDisconnect(reason error) bool {
	c.onState(StateRecovering)
	c.connMu.Lock()
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.connMu.Unlock()

	deadline := time.Now().Add(reconnectWindow)
	for time.Now().Before(deadline) {
		select {
		case <-c.quit:
			return false
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
		err := c.dial(ctx)
		cancel()
		if err == nil {
			break
		}
		time.Sleep(reconnectBackoff)
	}
	c.connMu.RLock()
	ok := c.conn != nil
	c.connMu.RUnlock()
	if !ok {
		return false
	}

	// 重发 pending（按 seq 升序）
	c.pendingMu.Lock()
	resend := make([]cast.Frame, len(c.pending))
	copy(resend, c.pending)
	c.pending = c.pending[:0] // 清空，由 writeFrame 重新填回
	c.pendingMu.Unlock()
	for _, f := range resend {
		if err := c.writeFrame(f); err != nil {
			return false
		}
	}
	c.onState(StateActive)
	return true
}

// dial 建立 WS 连接并替换 c.conn。
func (c *Client) dial(ctx context.Context) error {
	u, err := url.Parse(c.streamURL)
	if err != nil {
		return fmt.Errorf("parse stream url: %w", err)
	}
	if u.Scheme != "wss" && u.Scheme != "ws" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}

	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+c.token)
	hdr.Set("Sec-WebSocket-Protocol", "net-tools.v1")
	hdr.Set("User-Agent", "net-tools/"+version.Version)

	dialer := websocket.Dialer{
		HandshakeTimeout: dialTimeout,
		TLSClientConfig:  &tls.Config{MinVersion: minTLSVersion()},
	}
	conn, _, err := dialer.DialContext(ctx, u.String(), hdr)
	if err != nil {
		return fmt.Errorf("ws dial: %w", err)
	}
	conn.SetReadLimit(1 << 20)
	c.connMu.Lock()
	c.conn = conn
	c.connMu.Unlock()
	return nil
}

func minTLSVersion() uint16 {
	switch version.MinTLS {
	case "1.3":
		return tls.VersionTLS13
	default:
		return tls.VersionTLS12
	}
}

// 缺省 noop 包装，避免 nil 调用。
func orStop(f func(string)) func(string) {
	if f == nil {
		return func(string) {}
	}
	return f
}
func orWarn(f func(string)) func(string) {
	if f == nil {
		return func(string) {}
	}
	return f
}
func orFatal(f func(error)) func(error) {
	if f == nil {
		return func(error) {}
	}
	return f
}
func orState(f func(State)) func(State) {
	if f == nil {
		return func(State) {}
	}
	return f
}
