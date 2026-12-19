//go:build windows

// Package h264decode 通过自写的解码助手 h264dec.dll 把手机送来的 H.264 画面
// 解成虚拟摄像头能直接使用的图像。助手内部调用的是 Windows 自带的
// Media Foundation 解码器，不依赖任何第三方库。
package h264decode

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// 助手 DLL 的返回码。
const (
	rcOK       int32 = 0  // 成功，或暂时没有帧
	rcFrame    int32 = 1  // 取到了一帧
	rcTooSmall int32 = 2  // 调用方的缓冲不够
	rcFailed   int32 = -1 // 失败，原因见错误信息
	rcBadArgs  int32 = -2 // 参数无效
)

// ErrClosed 表示对已经关闭的解码器又送了数据。
var ErrClosed = errors.New("解码器已关闭")

// ErrFailed 表示解码器遇到问题后停下来了，要先 Reset 才能继续用。
var ErrFailed = errors.New("解码器出错")

// Frame 是解出来的一帧：B、G、R 每像素 3 字节，从上到下逐行存放，每行不补齐。
// Pixels 指向解码器内部复用的缓冲，下一次取帧后就会变，要用请先拷走。
type Frame struct {
	Pixels          []byte
	Width           int
	Height          int
	TimestampMicros int64
}

// DLL 是加载好的解码助手库和其中要用到的函数。
type DLL struct {
	create   syscall.Proc
	push     syscall.Proc
	getFrame syscall.Proc
	flush    syscall.Proc
	reset    syscall.Proc
	counters syscall.Proc
	destroy  syscall.Proc
	lastErr  syscall.Proc
}

// Load 加载 path 处的 h264dec.dll。必须是 64 位的那份，因为本程序是 64 位的。
func Load(path string) (*DLL, error) {
	lib, err := syscall.LoadDLL(path)
	if err != nil {
		return nil, fmt.Errorf("加载解码助手 %s 失败: %w", path, err)
	}
	d := &DLL{}
	for _, p := range []struct {
		dst  *syscall.Proc
		name string
	}{
		{&d.create, "h264dec_create"},
		{&d.push, "h264dec_push"},
		{&d.getFrame, "h264dec_get_frame"},
		{&d.flush, "h264dec_flush"},
		{&d.reset, "h264dec_reset"},
		{&d.counters, "h264dec_counters"},
		{&d.destroy, "h264dec_destroy"},
		{&d.lastErr, "h264dec_last_error"},
	} {
		proc, err := lib.FindProc(p.name)
		if err != nil {
			lib.Release()
			return nil, fmt.Errorf("解码助手里找不到函数 %s（文件版本不对？）: %w", p.name, err)
		}
		*p.dst = *proc
	}
	return d, nil
}

// Decoder 是一个解码器。系统里的解码组件不保证能跨线程随便调用，
// 所以整个解码过程应该放在同一个线程里完成（调用方用 runtime.LockOSThread 固定住）。
type Decoder struct {
	dll    *DLL
	handle uintptr
	pixels []byte
	failed bool // 出过错，助手在等 Reset
}

// New 创建一个解码器。真正的系统解码器要到第一次送数据时才建立。
func (d *DLL) New() (*Decoder, error) {
	h, _, _ := d.create.Call()
	if h == 0 {
		return nil, errors.New("创建解码器失败：内存不足")
	}
	return &Decoder{dll: d, handle: h}, nil
}

// Push 送入一个已编码的画面数据块（Annex-B 格式，关键帧里自带参数集）。
// timestampMicros 是这块画面的时间戳，单位微秒，会随解出的帧带回来。
// 解好的帧攒在解码器里，用 Frame 取；攒多了会丢掉最旧的。
// 返回包装了 ErrFailed 的错误后，要先 Reset 才能继续送数据。
func (c *Decoder) Push(data []byte, timestampMicros int64) error {
	if c.handle == 0 {
		return ErrClosed
	}
	if c.failed {
		return ErrFailed
	}
	if len(data) == 0 {
		return nil
	}
	r, _, _ := c.dll.push.Call(
		c.handle,
		uintptr(unsafe.Pointer(&data[0])),
		uintptr(len(data)),
		uintptr(timestampMicros),
	)
	switch int32(r) {
	case rcOK:
		return nil
	case rcFailed:
		c.failed = true
		return fmt.Errorf("%w：%s", ErrFailed, c.lastError())
	default:
		return errors.New("送入解码器时参数无效")
	}
}

// Flush 告诉解码器“数据送完了”，让它把手里攒着的帧都吐出来（之后用 Frame 取）。
// 只在流正常结束时收尾用；要丢掉积压的画面请用 Reset。
func (c *Decoder) Flush() error {
	if c.handle == 0 {
		return ErrClosed
	}
	if c.failed {
		return ErrFailed
	}
	r, _, _ := c.dll.flush.Call(c.handle)
	switch int32(r) {
	case rcOK:
		return nil
	case rcFailed:
		c.failed = true
		return fmt.Errorf("%w：%s", ErrFailed, c.lastError())
	default:
		return errors.New("排空解码器时参数无效")
	}
}

// Reset 丢掉解码器里的全部状态：攒着的帧、之前的出错记录。
// 流中断、丢过帧、或者 Push 报过 ErrFailed 之后调用；之后要等一个带参数集的关键帧才会再出画面。
func (c *Decoder) Reset() {
	if c.handle == 0 {
		return
	}
	c.dll.reset.Call(c.handle)
	c.failed = false
}

// Counters 读出累计计数：送入了多少个数据块、解码器吐出了多少帧。
func (c *Decoder) Counters() (pushed, decoded int64) {
	if c.handle == 0 {
		return 0, 0
	}
	c.dll.counters.Call(c.handle, uintptr(unsafe.Pointer(&pushed)), uintptr(unsafe.Pointer(&decoded)))
	return pushed, decoded
}

// Frame 取出下一解好的帧。ok 为 false 表示暂时没有帧。
// 返回包装了 ErrFailed 的错误后，要先 Reset 才能继续取帧。
func (c *Decoder) Frame() (frame Frame, ok bool, err error) {
	if c.handle == 0 {
		return Frame{}, false, ErrClosed
	}
	if c.failed {
		return Frame{}, false, ErrFailed
	}
	var width, height int32
	var timestamp int64
	for attempt := 0; attempt < 2; attempt++ {
		buf := c.pixels
		if len(buf) == 0 {
			buf = []byte{0} // 只占个位：容量是 0 时助手不会往里写
		}
		r, _, _ := c.dll.getFrame.Call(
			c.handle,
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(c.pixels)),
			uintptr(unsafe.Pointer(&width)),
			uintptr(unsafe.Pointer(&height)),
			uintptr(unsafe.Pointer(&timestamp)),
		)
		switch int32(r) {
		case rcOK:
			return Frame{}, false, nil
		case rcFrame:
			need := int(width) * int(height) * 3
			return Frame{
				Pixels:          c.pixels[:need],
				Width:           int(width),
				Height:          int(height),
				TimestampMicros: timestamp,
			}, true, nil
		case rcTooSmall:
			// 画面尺寸变了（比如手机横竖切换），按新尺寸重新分配再取一次。
			c.pixels = make([]byte, int(width)*int(height)*3)
		case rcFailed:
			c.failed = true
			return Frame{}, false, fmt.Errorf("%w：%s", ErrFailed, c.lastError())
		default:
			return Frame{}, false, errors.New("取帧时参数无效")
		}
	}
	return Frame{}, false, errors.New("取帧失败：缓冲大小反复不对")
}

// Close 释放解码器。可以重复调用。
func (c *Decoder) Close() {
	if c.handle != 0 {
		c.dll.destroy.Call(c.handle)
		c.handle = 0
	}
}

// lastError 取助手记录的最近一次失败原因。
func (c *Decoder) lastError() string {
	buf := make([]byte, 1024)
	n, _, _ := c.dll.lastErr.Call(c.handle, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if int32(n) <= 0 {
		return ""
	}
	return string(buf[:int32(n)])
}
