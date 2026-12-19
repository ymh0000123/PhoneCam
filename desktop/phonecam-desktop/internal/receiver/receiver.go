// Package receiver 负责电脑端的“接收”：监听端口、核对配对码、把手机送来的画面块解码，
// 解出来的最新一帧放进 frames.Store。
package receiver

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"phonecam/common/proto"
	"phonecam/desktop/internal/frames"
	"phonecam/desktop/internal/h264decode"
)

// State 是接收服务的状态。
type State string

const (
	StateIdle      State = "idle"      // 没在监听
	StateWaiting   State = "waiting"   // 监听中，等手机来连
	StateConnected State = "connected" // 已有手机连上，正在收画面
)

const (
	// maxFailures 是同一个配对码允许输错几次，超过就换一个新码。
	maxFailures = 5
	// handshakeTimeout 是等手机打完招呼的最长时间。
	handshakeTimeout = 10 * time.Second
	// handshakeMaxPayload 是握手阶段 Hello 消息允许的最大长度。它还没核对身份，
	// 用比画面块小得多的上限，免得随便一个连接就能让电脑端一次分配 4MB。
	handshakeMaxPayload = 64 << 10
	// maxHandshakes 是同时进行中的握手数量上限。
	maxHandshakes = 8
	// writeTimeout 是往连接里写一条消息的最长时间。手机不读时不能无限等下去。
	writeTimeout = 10 * time.Second
	// idleTimeout 是连接上多久没有任何消息就认为手机掉线了。
	idleTimeout = 30 * time.Second
	// rateWindow 是统计帧率和码率的时间窗口。
	rateWindow = time.Second
)

// Status 是给界面看的整体情况。
type Status struct {
	State          State         `json:"state"`
	Port           int           `json:"port"`
	Code           string        `json:"code"`      // 当前配对码；手机连上后作废，变成空
	Peer           string        `json:"peer"`      // 手机的网络地址
	Device         string        `json:"device"`    // 手机自报的名字
	Addresses      []string      `json:"addresses"` // 本机可以用来连接的地址
	Quality        proto.Quality `json:"quality"`
	ReceivedChunks int64         `json:"receivedChunks"` // 收到的画面块数
	ReceivedBytes  int64         `json:"receivedBytes"`  // 收到的字节数
	DecodedFrames  int64         `json:"decodedFrames"`  // 解出来并交出去的帧数
	FPS            float64       `json:"fps"`            // 最近一秒收到的画面块数
	Bitrate        float64       `json:"bitrate"`        // 最近一秒的码率（比特每秒）
	LatencyMS      float64       `json:"latencyMs"`      // 最新一帧从手机采集到电脑解码收到的延迟（毫秒）；算不出来时是 0
	PhoneStats     proto.Stats   `json:"phoneStats"`     // 手机报告的情况
	LastError      string        `json:"lastError"`
}

// ErrNotConnected 表示还没有手机连上。
var ErrNotConnected = errors.New("还没有手机连上")

// session 是一台已连上的手机。
type session struct {
	conn net.Conn
	dec  *h264decode.Decoder
	// resume 是发给这台手机的恢复令牌，断线重连时凭它免配对码接回来。
	resume string
	// 解码出过错之后要等下一张基准帧，这期间收到的画面块直接丢掉。
	waitingKeyframe atomic.Bool
}

// Server 是接收服务。
type Server struct {
	dll      *h264decode.DLL
	store    *frames.Store
	onChange func(Status) // 状态有变化时调用；不要在它里面再调本服务的方法

	handshakeSem chan struct{} // 同时进行中的握手名额

	mu          sync.Mutex
	listener    net.Listener
	code        string
	resumeToken string // 当前这台手机的恢复令牌；主动断开、电脑停止或换新配对时清掉
	failures    int
	status      Status
	session     *session
}

// New 创建接收服务。dll 是解码助手，store 用来存解出来的画面。
func New(dll *h264decode.DLL, store *frames.Store, onChange func(Status)) *Server {
	return &Server{
		dll:          dll,
		store:        store,
		onChange:     onChange,
		handshakeSem: make(chan struct{}, maxHandshakes),
		status:       Status{State: StateIdle, Addresses: LocalAddresses(), Quality: proto.Quality720},
	}
}

// Start 开始监听。已经在监听就什么都不做。
func (s *Server) Start() error {
	s.mu.Lock()
	if s.listener != nil {
		s.mu.Unlock()
		return nil
	}
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", proto.DefaultPort))
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("监听 %d 端口失败：%w", proto.DefaultPort, err)
	}
	s.listener = listener
	s.code = newCode()
	s.resumeToken = ""
	s.failures = 0
	s.status = Status{
		State:     StateWaiting,
		Port:      proto.DefaultPort,
		Code:      s.code,
		Addresses: LocalAddresses(),
		Quality:   proto.Quality720,
	}
	s.mu.Unlock()
	s.notify()

	go s.acceptLoop(listener)
	return nil
}

// Stop 停止监听并断开手机。之后调用 Start 会重新生成配对码。
func (s *Server) Stop() {
	s.mu.Lock()
	listener, sess := s.listener, s.session
	s.listener, s.session = nil, nil
	s.code = ""
	s.resumeToken = ""
	s.failures = 0
	s.status = Status{State: StateIdle, Addresses: LocalAddresses(), Quality: proto.Quality720}
	// 在锁里清掉存放的画面，旧接收循环之后想再写也写不进来（decode 会在锁里核对会话）。
	s.store.Clear()
	s.mu.Unlock()

	if listener != nil {
		listener.Close()
	}
	if sess != nil {
		// 只关连接；解码器由接收循环自己收尾，免得两边同时碰它。
		_ = writeMsg(sess.conn, proto.KindBye, proto.EncodeJSON(proto.Bye{Reason: "电脑端停止了接收"}))
		sess.conn.Close()
	}
	s.notify()
}

// Status 返回当前情况。
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// RequestKeyframe 让手机马上发一张基准帧。收不到完整画面时用。
func (s *Server) RequestKeyframe() error {
	s.mu.Lock()
	sess := s.session
	s.mu.Unlock()
	if sess == nil {
		return ErrNotConnected
	}
	return writeMsg(sess.conn, proto.KindKeyframe, nil)
}

// SetQuality 切换画质档位；没连手机时只记住，连上后生效。
func (s *Server) SetQuality(q proto.Quality) error {
	s.mu.Lock()
	s.status.Quality = q
	sess := s.session
	s.mu.Unlock()
	s.notify()
	if sess == nil {
		return nil
	}
	return writeMsg(sess.conn, proto.KindQuality, proto.EncodeJSON(q))
}

// writeMsg 在写超时内往连接里写一条消息，免得手机不读时把发送方永远卡住。
func writeMsg(conn net.Conn, kind byte, payload []byte) error {
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return proto.WriteMessage(conn, kind, payload)
}

func (s *Server) acceptLoop(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			// 监听被关掉了就是正常结束；其它错误多半是临时性的，稍等再接着等。
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.setLastError("接受连接失败：" + err.Error())
			time.Sleep(200 * time.Millisecond)
			continue
		}
		go s.handle(conn)
	}
}

// handle 处理一条新来的连接：先核对配对码，通过了才进入接收循环。
func (s *Server) handle(conn net.Conn) {
	// 还没核对身份的连接数量有限，免得有人一次开很多条把内存刷爆。
	select {
	case s.handshakeSem <- struct{}{}:
	default:
		conn.Close()
		return
	}
	sess, reason := s.handshake(conn)
	<-s.handshakeSem
	if reason != "" {
		_ = writeMsg(conn, proto.KindWelcome, proto.EncodeJSON(proto.Welcome{OK: false, Reason: reason}))
		conn.Close()
		return
	}

	// 手机认了配对码，后面慢慢收，不再设读超时；接收循环里自己管空闲时间。
	conn.SetReadDeadline(time.Time{})
	if err := writeMsg(conn, proto.KindWelcome, proto.EncodeJSON(proto.Welcome{OK: true, Quality: s.Status().Quality, Resume: sess.resume})); err != nil {
		s.endSession(sess, "回应手机失败："+err.Error())
		sess.conn.Close()
		sess.dec.Close()
		return
	}
	s.receiveLoop(sess)
}

// handshake 读完手机的打招呼消息并核对配对码；通过时返回会话，否则返回拒绝原因。
func (s *Server) handshake(conn net.Conn) (*session, string) {
	var hello proto.Hello
	reason := "打招呼的消息看不懂"
	conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	if kind, payload, err := proto.ReadMessageLimit(conn, handshakeMaxPayload); err == nil && kind == proto.KindHello {
		if err := proto.DecodeJSON(payload, &hello); err == nil {
			if hello.Protocol == proto.Version {
				reason = ""
			} else {
				reason = "两边的版本对不上"
			}
		}
	}
	if reason != "" {
		return nil, reason
	}
	return s.admit(conn, hello)
}

// admit 核对配对码或恢复令牌并把连接登记为当前会话；通过了返回会话，否则返回拒绝原因。
func (s *Server) admit(conn net.Conn, hello proto.Hello) (*session, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return nil, "电脑端没有在监听"
	}
	decision := decideAdmission(hello, s.code, s.resumeToken, s.session != nil)
	switch decision {
	case admitBusy:
		return nil, "已经有手机连着了"
	case admitResumeBusy:
		// 同一台手机带着恢复令牌回来了，旧连接多半已经僵死：把它关掉，
		// 让旧的接收循环退出并释放解码器，再让手机稍后重试。
		if old := s.session; old != nil {
			go old.conn.Close()
		}
		return nil, proto.ReasonResumeRetry
	case admitWrongCode:
		s.failures++
		if s.failures >= maxFailures {
			s.code = newCode()
			s.status.Code = s.code
			s.failures = 0
		}
		go s.notify()
		return nil, proto.ReasonWrongCode
	}
	dec, err := s.dll.New()
	if err != nil {
		return nil, "电脑端准备解码器失败：" + err.Error()
	}
	if decision == admitFresh {
		s.resumeToken = newResumeToken()
	}
	// 配对码只能用一次，连上就作废。
	s.code = ""
	s.failures = 0
	sess := &session{conn: conn, dec: dec, resume: s.resumeToken}
	s.session = sess
	s.status.State = StateConnected
	s.status.Code = ""
	s.status.Peer = conn.RemoteAddr().String()
	s.status.Device = hello.Name
	s.status.LastError = ""
	s.status.FPS, s.status.Bitrate = 0, 0
	go s.notify()
	return sess, ""
}

// admitDecision 是对一次手机打招呼的处理方式。
type admitDecision int

const (
	admitWrongCode  admitDecision = iota // 配对码不对，记一次失败
	admitFresh                           // 凭配对码新配对
	admitResume                          // 凭恢复令牌接着上次的连接
	admitBusy                            // 已经有别的手机连着
	admitResumeBusy                      // 是同一台手机回来了，但旧连接还没退出
)

// decideAdmission 决定怎么处理一次打招呼。
func decideAdmission(hello proto.Hello, code, resumeToken string, busy bool) admitDecision {
	resumeOK := hello.Resume != "" && resumeToken != "" &&
		subtle.ConstantTimeCompare([]byte(hello.Resume), []byte(resumeToken)) == 1
	if busy {
		if resumeOK {
			return admitResumeBusy
		}
		return admitBusy
	}
	if resumeOK {
		return admitResume
	}
	if hello.Code != "" && code != "" && hello.Code == code {
		return admitFresh
	}
	return admitWrongCode
}

// receiveLoop 不断读手机发来的消息并解码画面，直到连接断开。
// 解码助手要求始终在同一个线程上使用，所以整个循环把线程固定住。
func (s *Server) receiveLoop(sess *session) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	conn := sess.conn
	defer conn.Close()
	defer sess.dec.Close()

	var chunks, bytesIn, decoded atomic.Int64
	done := make(chan struct{})
	defer close(done)
	go s.reportRates(sess, &chunks, &bytesIn, &decoded, done)

	for {
		conn.SetReadDeadline(time.Now().Add(idleTimeout))
		kind, payload, err := proto.ReadMessage(conn)
		if err != nil {
			s.endSession(sess, describe(err))
			return
		}
		switch kind {
		case proto.KindVideo:
			if chunk, ok := proto.DecodeVideo(payload); ok == nil {
				chunks.Add(1)
				bytesIn.Add(int64(len(payload)))
				if s.decode(sess, chunk, &decoded) {
					s.endSession(sess, "连接出了问题，收画面时写不回去了")
					return
				}
			} else {
				s.setLastError("收到的画面块不完整：" + ok.Error())
			}
		case proto.KindStats:
			var stats proto.Stats
			if err := proto.DecodeJSON(payload, &stats); err == nil {
				s.update(func(st *Status) { st.PhoneStats = stats })
			}
		case proto.KindPing:
			// 手机发 Ping 时带上了它发送的时刻（8 字节）；原样带回，再附上电脑收到的时刻，
			// 让手机能算出两边的时钟差。
			reply := payload
			if len(payload) == 8 {
				reply = make([]byte, 16)
				copy(reply, payload)
				binary.LittleEndian.PutUint64(reply[8:], uint64(time.Now().UnixMilli()))
			}
			if err := writeMsg(conn, proto.KindPong, reply); err != nil {
				s.endSession(sess, "连接出了问题："+err.Error())
				return
			}
		case proto.KindBye:
			var bye proto.Bye
			proto.DecodeJSON(payload, &bye)
			// 手机主动离开就不给它留恢复令牌，下次必须重新配对。
			s.endSessionForgetToken(sess, "手机断开了连接 "+bye.Reason)
			return
		}
	}
}

// decode 把一个画面块交给解码器，再把解出来的帧存进存放处。
// 返回 true 表示往连接里写东西失败了（连接已经不能用）。
func (s *Server) decode(sess *session, chunk proto.VideoChunk, decoded *atomic.Int64) bool {
	// 解码出过错之后要等一张基准帧才能继续，期间的画面块直接丢掉。
	if !chunk.Key && sess.waitingKeyframe.Load() {
		return false
	}
	if err := sess.dec.Push(chunk.Data, chunk.TimestampMicros); err != nil {
		sess.dec.Reset()
		sess.waitingKeyframe.Store(true)
		s.setLastError("解码出错，正在等手机补发基准帧：" + err.Error())
		return s.writeControl(sess.conn, proto.KindKeyframe, nil)
	}
	for {
		frame, ok, err := sess.dec.Frame()
		if err != nil {
			sess.dec.Reset()
			sess.waitingKeyframe.Store(true)
			s.setLastError("解码出错，正在等手机补发基准帧：" + err.Error())
			return s.writeControl(sess.conn, proto.KindKeyframe, nil)
		}
		if !ok {
			break
		}
		// 和当前会话一起核对、写入：会话被换掉或停掉之后，旧画面就不能再进存放处。
		s.mu.Lock()
		current := s.session == sess
		if current {
			s.store.Put(frames.Frame{
				Width:           frame.Width,
				Height:          frame.Height,
				Pixels:          frame.Pixels,
				TimestampMicros: frame.TimestampMicros,
				ReceivedAt:      time.Now(),
			})
		}
		s.mu.Unlock()
		if !current {
			return false
		}
		decoded.Add(1)
	}
	// 基准帧顺利解出来了，恢复正常。
	if chunk.Key {
		sess.waitingKeyframe.Store(false)
	}
	return false
}

// writeControl 给手机发一条控制消息，返回是否发送失败。
func (s *Server) writeControl(conn net.Conn, kind byte, payload []byte) bool {
	if err := writeMsg(conn, kind, payload); err != nil {
		s.setLastError("给手机发消息失败：" + err.Error())
		return true
	}
	return false
}

// reportRates 每秒把计数换算成帧率和码率，报告给界面。
func (s *Server) reportRates(sess *session, chunks, bytesIn, decoded *atomic.Int64, done <-chan struct{}) {
	ticker := time.NewTicker(rateWindow)
	defer ticker.Stop()
	var lastChunks, lastBytes int64
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			nowChunks, nowBytes := chunks.Load(), bytesIn.Load()
			s.mu.Lock()
			current := s.session == sess
			if current {
				s.status.ReceivedChunks = nowChunks
				s.status.ReceivedBytes = nowBytes
				s.status.DecodedFrames = decoded.Load()
				s.status.FPS = float64(nowChunks-lastChunks) / rateWindow.Seconds()
				s.status.Bitrate = float64(nowBytes-lastBytes) * 8 / rateWindow.Seconds()
				s.status.LatencyMS = s.frameLatencyLocked()
			}
			s.mu.Unlock()
			lastChunks, lastBytes = nowChunks, nowBytes
			if current {
				s.notify()
			}
		}
	}
}

// frameLatencyLocked 算最新一帧从手机采集到电脑收到的毫秒数。调用方要持有 s.mu。
// 画面块里的采集时刻是手机的 Unix 微秒，减掉两边时钟差（手机减电脑）换成电脑时间，
// 再和电脑收到这一帧的时刻相减。
func (s *Server) frameLatencyLocked() float64 {
	stats := s.status.PhoneStats
	if !stats.ClockSynced {
		return 0
	}
	ts, receivedAt, ok := s.store.LatestInfo()
	if !ok || ts <= 0 {
		return 0
	}
	capturePC := float64(ts)/1000 - stats.ClockOffsetMS
	delay := float64(receivedAt.UnixMicro())/1000 - capturePC
	// 时钟差算偏或时间戳不可信时会得到负值或离谱的大值，这时宁可不显示。
	if delay < 0 || delay > 5000 {
		return 0
	}
	return math.Round(delay)
}

// endSession 结束一个会话：断开连接、清掉手机的信息、换一个新的配对码，但保留恢复令牌，
// 方便手机断线后自动重连。
// 调用后接收循环必须立刻返回，因为解码器还在那个线程上，马上要被关闭。
func (s *Server) endSession(sess *session, reason string) {
	s.finishSession(sess, reason, true)
}

// endSessionForgetToken 和 endSession 一样，但连恢复令牌一起作废（手机主动断开时用）。
func (s *Server) endSessionForgetToken(sess *session, reason string) {
	s.finishSession(sess, reason, false)
}

func (s *Server) finishSession(sess *session, reason string, keepToken bool) {
	s.mu.Lock()
	if s.session != sess {
		s.mu.Unlock()
		return
	}
	s.session = nil
	if !keepToken {
		s.resumeToken = ""
	}
	s.code = newCode()
	s.failures = 0
	s.status.State = StateWaiting
	s.status.Code = s.code
	s.status.Peer, s.status.Device = "", ""
	s.status.FPS, s.status.Bitrate = 0, 0
	s.status.LatencyMS = 0
	s.status.PhoneStats = proto.Stats{}
	if reason != "" {
		s.status.LastError = reason
	}
	// 连同存放的最后一帧也清掉，免得预览或虚拟摄像头把上一段连接留下的旧画面当新画面。
	// 和会话状态放在同一把锁里清，才不会误清紧接着新连上来的会话已经写入的画面。
	s.store.Clear()
	s.mu.Unlock()
	s.notify()
}

// setLastError 记一条错误信息并通知界面。
func (s *Server) setLastError(message string) {
	s.update(func(st *Status) { st.LastError = message })
}

// update 在锁里改状态，然后通知外界。
func (s *Server) update(change func(st *Status)) {
	s.mu.Lock()
	change(&s.status)
	s.mu.Unlock()
	s.notify()
}

func (s *Server) notify() {
	if s.onChange != nil {
		s.onChange(s.Status())
	}
}

// newCode 生成一个 6 位数字的配对码，方便在手机上手动输入。
func newCode() string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%06d", time.Now().UnixNano()%1000000)
	}
	return fmt.Sprintf("%06d", binary.LittleEndian.Uint32(buf[:])%1000000)
}

// newResumeToken 生成恢复令牌；随机数取不到时返回空字符串，手机端会退化成不能自动重连。
func newResumeToken() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(buf[:])
}

// LocalAddresses 列出本机局域网里的 IPv4 地址，用来告诉用户在手机上填什么。
func LocalAddresses() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		if v4 := ipnet.IP.To4(); v4 != nil {
			out = append(out, v4.String())
		}
	}
	return out
}

// describe 把读连接时的错误转成给用户看的话。
func describe(err error) string {
	switch {
	case errors.Is(err, io.EOF):
		return "手机断开了连接"
	case errors.Is(err, proto.ErrTooLarge):
		return "手机发来的消息大得不正常，已断开：" + err.Error()
	default:
		return "连接中断：" + err.Error()
	}
}
