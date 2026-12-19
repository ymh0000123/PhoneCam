// Package frames 存放“最新的一帧画面”，供预览和虚拟摄像头各自按需取用。
package frames

import (
	"sync"
	"time"
)

// Frame 是一帧解好的画面：B、G、R 每像素 3 字节，从上到下逐行存放，每行不补齐。
type Frame struct {
	Width           int
	Height          int
	Pixels          []byte
	TimestampMicros int64 // 手机端采集这一帧的时刻
	ReceivedAt      time.Time
}

// Store 保存最新一帧。写入方只有一个（接收循环），读取方可以有很多个。
type Store struct {
	mu     sync.Mutex
	frame  Frame
	seq    uint64
	notify chan struct{}
}

// New 创建一个空的存放处。
func New() *Store {
	return &Store{notify: make(chan struct{})}
}

// Put 存入一帧，像素会被拷进内部缓冲；画面尺寸变了会自动调整内部缓冲。
func (s *Store) Put(f Frame) {
	need := f.Width * f.Height * 3
	s.mu.Lock()
	if cap(s.frame.Pixels) < need {
		s.frame.Pixels = make([]byte, need)
	} else {
		s.frame.Pixels = s.frame.Pixels[:need]
	}
	copy(s.frame.Pixels, f.Pixels)
	s.frame.Width, s.frame.Height = f.Width, f.Height
	s.frame.TimestampMicros, s.frame.ReceivedAt = f.TimestampMicros, f.ReceivedAt
	s.seq++
	close(s.notify)
	s.notify = make(chan struct{})
	s.mu.Unlock()
}

// CopyTo 把最新一帧的像素拷进 dst（空间不够就换一份更大的），返回这一帧和它的序号。
// 返回的 Frame.Pixels 指向 out（和传入的 dst 是同一份缓冲），可以随便读，不受之后的 Put 影响。
// 还没有任何画面时 ok 为 false。调用方可以反复传入自己留着的缓冲来少分配内存。
func (s *Store) CopyTo(dst []byte) (f Frame, seq uint64, ok bool, out []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seq == 0 {
		return Frame{}, 0, false, dst
	}
	need := s.frame.Width * s.frame.Height * 3
	if cap(dst) < need {
		dst = make([]byte, need)
	}
	dst = dst[:need]
	copy(dst, s.frame.Pixels)
	f = s.frame
	f.Pixels = dst
	return f, s.seq, true, dst
}

// Clear 清掉当前画面，回到“还没有任何画面”的状态。
// 一次连接结束后调用，免得虚拟摄像头或预览把上一次会话留下的旧画面当成新画面。
func (s *Store) Clear() {
	s.mu.Lock()
	s.frame = Frame{}
	s.seq = 0
	close(s.notify)
	s.notify = make(chan struct{})
	s.mu.Unlock()
}

// LatestInfo 返回最新一帧的采集时间戳和电脑收到的时刻；还没有画面时 ok 为 false。
func (s *Store) LatestInfo() (timestampMicros int64, receivedAt time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seq == 0 {
		return 0, time.Time{}, false
	}
	return s.frame.TimestampMicros, s.frame.ReceivedAt, true
}

// Changed 返回一个通道，存入新一帧时它会关闭。用来“等到下一帧”。
// 每次调用拿到的都是当前这一轮的通道，关闭后要重新调用才能等下一帧。
func (s *Store) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notify
}
