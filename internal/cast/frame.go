// Package cast 定义客户端 ↔ ops-api 之间 WS 协议帧，以及把 PTY 输出
// 编码为 cast v2 兼容片段的工具。
//
// 上行帧（client → server）：hdr / o / r / m / hb / abort / end
// 下行帧（server → client）：ack / hb / stop / warn
//
// 服务端落盘时把上行 o/r/m 帧转写为 cast v2 行格式，hdr 帧转写为 cast v2 header。
package cast

// FrameKind 是单字段 "k" 的取值，所有上下行帧共用。
type FrameKind string

const (
	KindHeader    FrameKind = "hdr"   // 上行：会话首帧
	KindOutput    FrameKind = "o"     // 上行：PTY 输出
	KindResize    FrameKind = "r"     // 上行：终端 resize
	KindMarker    FrameKind = "m"     // 上行：标记点（abort、login_ok 等）
	KindHeartbeat FrameKind = "hb"    // 双向：心跳
	KindAbort     FrameKind = "abort" // 上行：异常退出
	KindEnd       FrameKind = "end"   // 上行：正常收尾

	KindAck  FrameKind = "ack"  // 下行：累计 ack
	KindStop FrameKind = "stop" // 下行：服务端强制下线
	KindWarn FrameKind = "warn" // 下行：警告（如即将达到大小上限）
)

// Frame 是一个胖结构体覆盖所有帧类型；omitempty 自动跳过空字段。
//
// Exit 用 *int 是为了区分"未设置"与"正常退出码 0"。
type Frame struct {
	Kind FrameKind `json:"k"`
	Seq  uint64    `json:"seq"`
	T    float64   `json:"t,omitempty"`

	// hdr
	Width  int               `json:"width,omitempty"`
	Height int               `json:"height,omitempty"`
	Env    map[string]string `json:"env,omitempty"`

	// o
	Data string `json:"d,omitempty"`

	// r
	W int `json:"w,omitempty"`
	H int `json:"h,omitempty"`

	// m
	Label string `json:"label,omitempty"`

	// abort
	Reason  string `json:"reason,omitempty"`
	Signal  string `json:"signal,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Stack   string `json:"stack,omitempty"`
	Pending int    `json:"pending,omitempty"`

	// abort / end
	Exit   *int  `json:"exit,omitempty"`
	Bytes  int64 `json:"bytes,omitempty"`
	Frames int64 `json:"frames,omitempty"`

	// ack（下行）
	LastSeq uint64 `json:"last_seq,omitempty"`

	// stop / warn（下行）
	Msg string `json:"msg,omitempty"`
}

// AbortReason 是 abort 帧的 reason 标准取值。
const (
	AbortSignal       = "signal"
	AbortPanic        = "panic"
	AbortIdle         = "idle"
	AbortMaxDuration  = "max_duration"
	AbortConnectLost  = "connection_lost"
	AbortChildCrashed = "child_crashed"
)
