package main

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"phonecam/common/proto"
)

// 发给界面的事件。
const (
	keyframeEvent     = "phonecam:needkeyframe" // 要界面让编码器马上出一张基准帧
	qualityEvent      = "phonecam:quality"      // 电脑要求换画质档位
	reconnectingEvent = "phonecam:reconnecting" // 连接断了，正在自动重连；带断开原因
	reconnectedEvent  = "phonecam:reconnected"  // 自动重连成功，带电脑当前的画质档位
	disconnectedEvent = "phonecam:disconnected" // 连接断了且不会再重连，带原因
)

const (
	dialTimeout     = 8 * time.Second
	handshakeTimeup = 10 * time.Second
	writeTimeout    = 10 * time.Second
	// readTimeout 是多久收不到电脑的任何消息就认为连接断了。电脑每收到一次 Ping 会回 Pong，
	// 所以连着的时候这个时间会被不断刷新。
	readTimeout = 20 * time.Second
	// pingInterval 是每隔多久给电脑发一次 Ping 探活。
	pingInterval = 5 * time.Second
	// pendingQueue 是等待写出的画面块最多攒几块。攒满说明网络跟不上了，要开始丢帧。
	pendingQueue = 3
	// 断线自动重连：间隔从短到长，最多试到 reconnectTimeout 就放弃。
	reconnectMinDelay = 500 * time.Millisecond
	reconnectMaxDelay = 3 * time.Second
	reconnectTimeout  = 60 * time.Second
)

func init() {
	application.RegisterEvent[proto.Quality](qualityEvent)
	application.RegisterEvent[string](reconnectingEvent)
	application.RegisterEvent[proto.Quality](reconnectedEvent)
	application.RegisterEvent[string](disconnectedEvent)
}

// ConnectResult 是连上电脑后界面需要的信息。
type ConnectResult struct {
	Quality proto.Quality `json:"quality"`
	Peer    string        `json:"peer"`
}

// SendOutcome 是 SendChunk 的结果。
type SendOutcome int

const (
	SendQueued  SendOutcome = 0 // 已交给发送队列
	SendDropped SendOutcome = 1 // 网络跟不上，这块被丢了；界面要让编码器出下一张基准帧
)

// ErrNotConnected 表示还没连上电脑。
var ErrNotConnected = errors.New("还没连上电脑")

// dialTarget 是当前连接的身份，断线重连时还要用。
type dialTarget struct {
	host string
	port int
	name string
}

// StreamService 负责手机端的“连接与发送”：连上电脑、核对配对码、把界面交来的画面块写进连接，
// 断线时凭电脑给的恢复令牌自动重连。
type StreamService struct {
	app *application.App

	mu      sync.Mutex
	conn    net.Conn
	outbox  chan *proto.VideoChunk
	needKey bool // 要等一张基准帧；这期间普通帧都丢
	sentBts atomic.Int64

	target    *dialTarget   // 当前这次连接的身份；主动断开或重连放弃后清空
	resume    string        // 电脑给的恢复令牌，重连时带上
	retryStop chan struct{} // 关闭它就是让重连循环停下

	clockOffsetMS float64 // 手机时钟减电脑时钟（毫秒），由 Ping/Pong 估算
	clockSynced   bool    // 时钟差是否已经测出来

	// writeMu 让所有往连接里写消息的地方排队，免得写超时互相干扰，
	// 也保证 Ping 的时间戳是在真正轮到自己写的时候才取。
	writeMu sync.Mutex
}

// NewStreamService 创建服务。要在 application.New 之前调用，之后记得把 app 填进来。
func NewStreamService() *StreamService {
	return &StreamService{}
}

// Connect 连接电脑并核对配对码。host 是电脑的地址，port 为 0 时用默认端口。
func (s *StreamService) Connect(host string, port int, code string, name string) (ConnectResult, error) {
	s.mu.Lock()
	busy := s.conn != nil || s.retryStop != nil
	s.mu.Unlock()
	if busy {
		return ConnectResult{}, errors.New("已经连着电脑了，先断开再连")
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return ConnectResult{}, errors.New("请填写电脑的地址")
	}
	if port <= 0 || port > 65535 {
		port = proto.DefaultPort
	}
	address := net.JoinHostPort(host, strconv.Itoa(port))

	conn, welcome, err := s.dialAndHello(address, strings.TrimSpace(code), name, "")
	if err != nil {
		return ConnectResult{}, err
	}
	if !welcome.OK {
		conn.Close()
		return ConnectResult{}, errors.New("电脑拒绝了：" + welcome.Reason)
	}

	outbox := make(chan *proto.VideoChunk, pendingQueue)
	s.mu.Lock()
	if s.conn != nil || s.retryStop != nil {
		s.mu.Unlock()
		conn.Close()
		return ConnectResult{}, errors.New("已经连着电脑了，先断开再连")
	}
	s.conn = conn
	s.outbox = outbox
	s.needKey = true // 新连接的第一块必须是基准帧
	s.clockOffsetMS, s.clockSynced = 0, false // 新连接要重新测时钟差，旧值不能再用
	s.sentBts.Store(0)
	s.target = &dialTarget{host: host, port: port, name: name}
	s.resume = welcome.Resume
	s.mu.Unlock()

	go s.writeLoop(conn, outbox)
	go s.readLoop(conn)
	go s.pingLoop(conn)
	return ConnectResult{Quality: welcome.Quality, Peer: address}, nil
}

// dialAndHello 连上 address 并完成打招呼、等电脑回应。resume 非空时用于断线续连。
func (s *StreamService) dialAndHello(address, code, name, resume string) (net.Conn, proto.Welcome, error) {
	conn, err := net.DialTimeout("tcp", address, dialTimeout)
	if err != nil {
		return nil, proto.Welcome{}, fmt.Errorf("连不上 %s：%w", address, err)
	}
	hello := proto.Hello{Protocol: proto.Version, Code: code, Name: name, Resume: resume}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeup))
	if err := proto.WriteMessage(conn, proto.KindHello, proto.EncodeJSON(hello)); err != nil {
		conn.Close()
		return nil, proto.Welcome{}, fmt.Errorf("连上了 %s 但没法通信：%w", address, err)
	}
	kind, payload, err := proto.ReadMessage(conn)
	var welcome proto.Welcome
	if err != nil || kind != proto.KindWelcome || proto.DecodeJSON(payload, &welcome) != nil {
		conn.Close()
		return nil, proto.Welcome{}, fmt.Errorf("连上了 %s，但电脑没有正常回应", address)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, welcome, nil
}

// SendChunk 交出一个编码好的画面块。data 是它的内容（Base64 文本），
// key 表示是不是基准帧，timestampMicros 和 durationMicros 是手机采集时的时间戳和时长。
// 这个调用不等网络：数据放进发送队列就返回。返回 SendDropped 表示这块没发出去。
func (s *StreamService) SendChunk(data string, key bool, timestampMicros int64, durationMicros int64) (SendOutcome, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return SendQueued, fmt.Errorf("画面块的内容不是合法的 Base64：%w", err)
	}
	return s.enqueue(&proto.VideoChunk{
		Key:             key,
		TimestampMicros: timestampMicros,
		DurationMicros:  durationMicros,
		Data:            raw,
	}), nil
}

// enqueue 把画面块放进发送队列，并在网络跟不上时决定丢什么。
// 丢帧的规则：只要丢了任何一块普通帧，后面的普通帧就都作废了（它们都参考被丢的那块），
// 要等界面送来下一张基准帧才恢复正常；基准帧自己永远会发出去。
func (s *StreamService) enqueue(chunk *proto.VideoChunk) SendOutcome {
	s.mu.Lock()
	outbox := s.outbox
	if outbox == nil {
		s.mu.Unlock()
		return SendDropped
	}
	wasWaitingKey := s.needKey
	dropped := false
	if chunk.Key {
		// 基准帧永远发出去：把队列里攒着的旧帧清掉，给它腾位置。
		s.dropQueued(outbox)
		select {
		case outbox <- chunk:
			s.needKey = false
		default:
			// 清空之后仍有写入者占位才可能走到这里；真走到了就等下一张基准帧。
			s.needKey = true
			dropped = true
		}
	} else if s.needKey {
		// 正在等基准帧，这块普通帧直接丢。
		dropped = true
	} else {
		select {
		case outbox <- chunk:
		default:
			// 队列满了：把攒着的都丢掉（它们已经过时），之后等基准帧。
			s.dropQueued(outbox)
			dropped = true
			s.needKey = true
		}
	}
	// 只在“从不等基准帧变成等基准帧”的那一下通知界面，免得每丢一帧都喊一遍。
	askKey := s.needKey && !wasWaitingKey
	s.mu.Unlock()

	if askKey {
		s.app.Event.Emit(keyframeEvent)
	}
	if dropped {
		return SendDropped
	}
	return SendQueued
}

// dropQueued 丢掉发送队列里攒着的画面块（调用时要持有锁）。
func (s *StreamService) dropQueued(outbox chan *proto.VideoChunk) {
	for {
		select {
		case <-outbox:
		default:
			return
		}
	}
}

// SendStats 每秒报告一次发送情况；encodedFps、encodeMs、encodeQueue 由界面统计。
func (s *StreamService) SendStats(encodedFps float64, encodeMs float64, encodeQueue int) error {
	sent := s.sentBts.Swap(0)
	s.mu.Lock()
	conn := s.conn
	offset, synced := s.clockOffsetMS, s.clockSynced
	s.mu.Unlock()
	if conn == nil {
		return ErrNotConnected
	}
	stats := proto.Stats{
		EncodedFPS:    encodedFps,
		SentBPS:       float64(sent) * 8,
		EncodeMS:      encodeMs,
		EncodeQueue:   encodeQueue,
		ClockOffsetMS: offset,
		ClockSynced:   synced,
	}
	return s.writeMessage(conn, proto.KindStats, proto.EncodeJSON(stats))
}

// Disconnect 主动断开和电脑的连接，并取消正在进行的重连。
func (s *StreamService) Disconnect() {
	s.mu.Lock()
	conn := s.conn
	outbox := s.outbox
	stop := s.retryStop
	s.conn, s.outbox = nil, nil
	s.needKey = false
	s.target, s.resume = nil, ""
	s.retryStop = nil
	if outbox != nil {
		close(outbox)
	}
	s.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	if conn != nil {
		_ = s.writeMessage(conn, proto.KindBye, proto.EncodeJSON(proto.Bye{Reason: "手机主动断开"}))
		conn.Close()
	}
}

// writeMessage 在写超时内往连接里写一条消息。所有往连接的写都要经过这里排队。
func (s *StreamService) writeMessage(conn net.Conn, kind byte, payload []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return proto.WriteMessage(conn, kind, payload)
}

// writePing 给电脑发一个带发送时刻的 Ping。时间戳在拿到写锁之后才取，贴近实际写出的时刻。
func (s *StreamService) writePing(conn net.Conn) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var payload [8]byte
	binary.LittleEndian.PutUint64(payload[:], uint64(time.Now().UnixMilli()))
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return proto.WriteMessage(conn, proto.KindPing, payload[:])
}

// writeLoop 把发送队列里的画面块依次写进连接。
func (s *StreamService) writeLoop(conn net.Conn, outbox <-chan *proto.VideoChunk) {
	for chunk := range outbox {
		payload := proto.EncodeVideo(chunk)
		if err := s.writeMessage(conn, proto.KindVideo, payload); err != nil {
			s.connectionLost(conn, "发送失败："+err.Error())
			return
		}
		s.sentBts.Add(int64(len(payload)))
	}
}

// readLoop 读电脑发来的控制消息。
func (s *StreamService) readLoop(conn net.Conn) {
	for {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		kind, payload, err := proto.ReadMessage(conn)
		if err != nil {
			s.connectionLost(conn, describe(err))
			return
		}
		switch kind {
		case proto.KindKeyframe:
			s.mu.Lock()
			s.needKey = true
			s.mu.Unlock()
			s.app.Event.Emit(keyframeEvent)
		case proto.KindQuality:
			var q proto.Quality
			if err := proto.DecodeJSON(payload, &q); err == nil {
				s.app.Event.Emit(qualityEvent, q)
			}
		case proto.KindPong:
			// Pong 的负载是：我们发 Ping 时的时刻（8 字节）+ 电脑收到 Ping 的时刻（8 字节），
			// 都是 Unix 毫秒。收到 Pong 的当下是第三个时刻，用这三个时刻估出两边的时钟差。
			if len(payload) == 16 {
				t0 := int64(binary.LittleEndian.Uint64(payload[0:8]))
				t1 := int64(binary.LittleEndian.Uint64(payload[8:16]))
				t3 := time.Now().UnixMilli()
				offset := float64(t0+t3)/2 - float64(t1)
				s.mu.Lock()
				s.clockOffsetMS = offset
				s.clockSynced = true
				s.mu.Unlock()
			}
		case proto.KindBye:
			var bye proto.Bye
			proto.DecodeJSON(payload, &bye)
			// 电脑主动结束（比如点了停止）：不自动重连。
			s.endedByPeer(conn, "电脑断开了连接 "+bye.Reason)
			return
		}
	}
}

// sendPing 给电脑发一个带发送时刻的 Ping；电脑会把时刻原样带回并附上它收到的时刻。
func (s *StreamService) sendPing(conn net.Conn) bool {
	s.mu.Lock()
	current := s.conn == conn
	s.mu.Unlock()
	if !current {
		return false
	}
	if err := s.writePing(conn); err != nil {
		s.connectionLost(conn, "连接中断："+err.Error())
		return false
	}
	return true
}

// pingLoop 定时给电脑发 Ping 探活；电脑收到会回 Pong，让 readLoop 的读超时不断刷新。
// 连上后先立刻发一次，好让延迟数字尽快出来。
func (s *StreamService) pingLoop(conn net.Conn) {
	if !s.sendPing(conn) {
		return
	}
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for range ticker.C {
		if !s.sendPing(conn) {
			return
		}
	}
}

// connectionLost 在连接意外断开时调用：有恢复令牌就自动重连，否则直接通知界面断开。
func (s *StreamService) connectionLost(conn net.Conn, reason string) {
	s.mu.Lock()
	if conn == nil || s.conn != conn {
		s.mu.Unlock()
		return
	}
	outbox := s.outbox
	s.conn, s.outbox = nil, nil
	s.needKey = false
	if outbox != nil {
		close(outbox)
	}
	target := s.target
	resume := s.resume
	if target == nil || resume == "" {
		s.target, s.resume = nil, ""
		s.mu.Unlock()
		conn.Close()
		s.app.Event.Emit(disconnectedEvent, reason)
		return
	}
	stop := make(chan struct{})
	s.retryStop = stop
	s.mu.Unlock()

	conn.Close()
	s.app.Event.Emit(reconnectingEvent, reason)
	go s.reconnect(*target, resume, stop)
}

// endedByPeer 处理电脑主动发来的告别：这是正常结束，不自动重连。
func (s *StreamService) endedByPeer(conn net.Conn, reason string) {
	s.mu.Lock()
	if conn == nil || s.conn != conn {
		s.mu.Unlock()
		return
	}
	outbox := s.outbox
	s.conn, s.outbox = nil, nil
	s.needKey = false
	s.target, s.resume = nil, ""
	if outbox != nil {
		close(outbox)
	}
	s.mu.Unlock()
	conn.Close()
	s.app.Event.Emit(disconnectedEvent, reason)
}

// reconnect 不断尝试用恢复令牌接回电脑，直到成功、被明确拒绝、超时或用户主动断开。
func (s *StreamService) reconnect(target dialTarget, resume string, stop chan struct{}) {
	address := net.JoinHostPort(target.host, strconv.Itoa(target.port))
	deadline := time.Now().Add(reconnectTimeout)
	giveUp := func(reason string) {
		if s.stopReconnect(stop) {
			s.app.Event.Emit(disconnectedEvent, reason)
		}
	}
	delay := reconnectMinDelay
	for {
		select {
		case <-stop:
			return
		default:
		}
		if time.Now().After(deadline) {
			giveUp("重连超时，请检查电脑端后重新连接")
			return
		}
		conn, welcome, err := s.dialAndHello(address, "", target.name, resume)
		if err == nil {
			if welcome.OK {
				outbox := make(chan *proto.VideoChunk, pendingQueue)
				s.mu.Lock()
				if s.retryStop != stop || s.target == nil {
					s.mu.Unlock()
					conn.Close()
					return
				}
				s.conn = conn
				s.outbox = outbox
				s.needKey = true
				s.clockOffsetMS, s.clockSynced = 0, false // 重新连上要重新测时钟差
				s.sentBts.Store(0)
				if welcome.Resume != "" {
					s.resume = welcome.Resume
				}
				s.retryStop = nil
				s.mu.Unlock()
				go s.writeLoop(conn, outbox)
				go s.readLoop(conn)
				go s.pingLoop(conn)
				s.app.Event.Emit(reconnectedEvent, welcome.Quality)
				return
			}
			conn.Close()
			if welcome.Reason != proto.ReasonResumeRetry {
				reason := "重连失败：" + welcome.Reason
				if welcome.Reason == proto.ReasonWrongCode {
					reason = "电脑端已重新配对过，请重新扫码或输入新的配对码"
				}
				giveUp(reason)
				return
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		if delay < reconnectMaxDelay {
			delay *= 2
			if delay > reconnectMaxDelay {
				delay = reconnectMaxDelay
			}
		}
	}
}

// stopReconnect 清掉正在重连的状态；只有它还是当前这次重连时才返回 true。
func (s *StreamService) stopReconnect(stop chan struct{}) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retryStop != stop {
		return false
	}
	s.retryStop = nil
	s.target = nil
	s.resume = ""
	return true
}

// describe 把读连接时的错误转成给用户看的话。
func describe(err error) string {
	switch {
	case errors.Is(err, io.EOF):
		return "电脑断开了连接"
	case errors.Is(err, proto.ErrTooLarge):
		return "电脑发来的消息大得不正常，已断开：" + err.Error()
	default:
		return "连接中断：" + err.Error()
	}
}
