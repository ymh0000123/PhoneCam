// Package proto 定义手机端和电脑端之间传递的消息。
// 两端的画面和控制消息走同一条 TCP 连接，这里只管“一条消息长什么样”，不管怎么收发。
package proto

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Version 是协议版本。两端不一致时电脑端直接拒绝。
const Version = 1

// DefaultPort 是电脑端默认监听的端口。
const DefaultPort = 17173

// headerSize 是每条消息开头的固定部分：1 字节类型 + 4 字节负载长度（小端）。
const headerSize = 5

// MaxPayload 是单条消息负载的上限。1080 档的关键帧实测只有几十 KB，
// 这里留足余量，同时防止损坏的数据把内存撑爆。
const MaxPayload = 4 << 20

// 消息类型。
const (
	KindHello    byte = 0x01 // 手机 → 电脑：打招呼，带配对码
	KindWelcome  byte = 0x02 // 电脑 → 手机：接受或拒绝
	KindVideo    byte = 0x10 // 手机 → 电脑：一个编码后的画面块
	KindKeyframe byte = 0x20 // 电脑 → 手机：请马上发一张基准帧
	KindQuality  byte = 0x21 // 电脑 → 手机：切换画质档位
	KindStats    byte = 0x30 // 手机 → 电脑：每秒一次的统计
	KindPing     byte = 0x40 // 双向：测量往返时间，负载原样带回
	KindPong     byte = 0x41
	KindBye      byte = 0x7F // 双向：结束连接，带原因
)

// Hello 是手机连上后发的第一条消息。
type Hello struct {
	Protocol int    `json:"protocol"`
	Code     string `json:"code"`
	Name     string `json:"name"`
	// Resume 是上次连接成功后电脑发的恢复令牌（见 Welcome.Resume）。
	// 断线自动重连时带上它，就不用再输入一次配对码。
	Resume string `json:"resume,omitempty"`
}

// ReasonResumeRetry 是电脑端对带着有效恢复令牌的重连说“旧连接还在收尾，请重试”的原因。
// 手机端看到它要继续重试，而不是当成配对失败放弃。
const ReasonResumeRetry = "旧连接还在收尾，请重试"

// ReasonWrongCode 是配对码不对时电脑端给出的拒绝原因。
const ReasonWrongCode = "配对码不对"

// Quality 是一档画质。
type Quality struct {
	Width            int `json:"width"`
	Height           int `json:"height"`
	FPS              int `json:"fps"`
	Bitrate          int `json:"bitrate"`          // 比特每秒
	KeyframeInterval int `json:"keyframeInterval"` // 每隔多少帧一张基准帧
}

// 720 档。
var Quality720 = Quality{Width: 1280, Height: 720, FPS: 30, Bitrate: 3_000_000, KeyframeInterval: 60}

// 1080 档。手机编码器会把不是 16 倍数的边向下取整，实际画面是 1920×1072。
var Quality1080 = Quality{Width: 1920, Height: 1080, FPS: 30, Bitrate: 6_000_000, KeyframeInterval: 60}

// Welcome 是电脑对 Hello 的回答。
type Welcome struct {
	OK      bool    `json:"ok"`
	Reason  string  `json:"reason,omitempty"`
	Quality Quality `json:"quality"`
	// Resume 是这次连接成功后发给手机的恢复令牌，手机断线重连时原样带回来。
	Resume string `json:"resume,omitempty"`
}

// Stats 是手机每秒报告一次的发送情况。
type Stats struct {
	EncodedFPS  float64 `json:"encodedFps"`  // 实际编码的帧率
	SentBPS     float64 `json:"sentBps"`     // 发送码率（比特每秒）
	EncodeMS    float64 `json:"encodeMs"`    // 平均编码耗时
	EncodeQueue int     `json:"encodeQueue"` // 编码器里排着没编完的帧数
	// ClockOffsetMS 是手机时钟减电脑时钟（毫秒），由 Ping/Pong 往返估算。
	ClockOffsetMS float64 `json:"clockOffsetMs,omitempty"`
	// ClockSynced 表示时钟差是否已经测出来。
	ClockSynced bool `json:"clockSynced,omitempty"`
}

// Bye 是结束连接前发的告别消息。
type Bye struct {
	Reason string `json:"reason"`
}

// ErrTooLarge 表示对端发来的消息超过上限。
var ErrTooLarge = errors.New("消息超过长度上限")

// VideoHeaderSize 是画面块负载开头的固定部分：1 字节是否基准帧 + 3 字节留空 + 8 字节时间戳 + 8 字节时长。
const VideoHeaderSize = 20

// VideoChunk 是一个编码后的画面块（H.264，Annex-B 格式）。
type VideoChunk struct {
	Key             bool
	TimestampMicros int64 // 这一帧的采集时刻，手机端统一换算成 Unix 微秒
	DurationMicros  int64
	Data            []byte
}

// EncodeVideo 把画面块拼成线上传输的负载。
func EncodeVideo(c *VideoChunk) []byte {
	payload := make([]byte, VideoHeaderSize+len(c.Data))
	if c.Key {
		payload[0] = 1
	}
	binary.LittleEndian.PutUint64(payload[4:12], uint64(c.TimestampMicros))
	binary.LittleEndian.PutUint64(payload[12:20], uint64(c.DurationMicros))
	copy(payload[VideoHeaderSize:], c.Data)
	return payload
}

// DecodeVideo 解析画面块负载。Data 直接指向负载内部，不另拷贝。
func DecodeVideo(payload []byte) (VideoChunk, error) {
	if len(payload) < VideoHeaderSize {
		return VideoChunk{}, errors.New("画面块不完整")
	}
	return VideoChunk{
		Key:             payload[0] == 1,
		TimestampMicros: int64(binary.LittleEndian.Uint64(payload[4:12])),
		DurationMicros:  int64(binary.LittleEndian.Uint64(payload[12:20])),
		Data:            payload[VideoHeaderSize:],
	}, nil
}

// ReadMessage 读一条完整消息，返回类型和负载。连接结束或出错时返回错误。
func ReadMessage(r io.Reader) (kind byte, payload []byte, err error) {
	return ReadMessageLimit(r, MaxPayload)
}

// ReadMessageLimit 和 ReadMessage 一样，但单条消息的上限改用调用方给的 limit。
// 握手阶段的 Hello 用更小的上限，免得还没核对身份的连接就能让电脑端一次分配 4MB。
func ReadMessageLimit(r io.Reader, limit uint32) (kind byte, payload []byte, err error) {
	var header [headerSize]byte
	if _, err = io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	kind = header[0]
	size := binary.LittleEndian.Uint32(header[1:])
	if size > MaxPayload || size > limit {
		return 0, nil, fmt.Errorf("%w：%d 字节", ErrTooLarge, size)
	}
	payload = make([]byte, size)
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return kind, payload, nil
}

// WriteMessage 写一条消息。头和负载拼在一起一次写出，免得两条消息在连接上交错。
func WriteMessage(w io.Writer, kind byte, payload []byte) error {
	message := make([]byte, headerSize+len(payload))
	message[0] = kind
	binary.LittleEndian.PutUint32(message[1:headerSize], uint32(len(payload)))
	copy(message[headerSize:], payload)
	_, err := w.Write(message)
	return err
}

// EncodeJSON 把一条文本类消息的内容编成负载。
func EncodeJSON(v any) []byte {
	payload, err := json.Marshal(v)
	if err != nil {
		// 这些结构体只有基本类型和字符串，编不出错；真出错就发空负载，对端会报格式不对。
		return nil
	}
	return payload
}

// DecodeJSON 解析一条文本类消息的负载。
func DecodeJSON(payload []byte, v any) error {
	return json.Unmarshal(payload, v)
}
