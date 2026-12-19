//go:build windows

// Package virtualcam 把画面送进系统里的虚拟摄像头“PhoneCam”。
//
// 底层是 third_party/softcam 编出来的 softcam.dll。本进程是 64 位的，
// 只加载 64 位那份并往里送帧；会议软件不管是 32 位还是 64 位，
// 都由它那边的 DLL 通过系统共享内存拿到同一份画面。
package virtualcam

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// ErrClosed 表示对已经关闭的摄像头又送了帧。
var ErrClosed = errors.New("虚拟摄像头已关闭")

// softcam 的帧是 24 位色，每个像素 3 个字节。
const bytesPerPixel = 3

// DLL 是加载好的 softcam 库，以及其中要用到的几个函数。
type DLL struct {
	createCameraI syscall.Proc
	deleteCamera  syscall.Proc
	sendFrame     syscall.Proc
	isConnected   syscall.Proc
}

// Load 加载 path 处的 softcam.dll。必须是 64 位的那份。
func Load(path string) (*DLL, error) {
	lib, err := syscall.LoadDLL(path)
	if err != nil {
		return nil, fmt.Errorf("加载虚拟摄像头库 %s 失败: %w", path, err)
	}
	d := &DLL{}
	for _, p := range []struct {
		dst  *syscall.Proc
		name string
	}{
		{&d.createCameraI, "scCreateCameraI"},
		{&d.deleteCamera, "scDeleteCamera"},
		{&d.sendFrame, "scSendFrame"},
		{&d.isConnected, "scIsConnected"},
	} {
		proc, err := lib.FindProc(p.name)
		if err != nil {
			lib.Release()
			return nil, fmt.Errorf("虚拟摄像头库里找不到函数 %s（文件版本不对？）: %w", p.name, err)
		}
		*p.dst = *proc
	}
	return d, nil
}

// Camera 是一个创建好的虚拟摄像头。系统里同一时刻只能有一个，用完要 Close。
type Camera struct {
	dll    *DLL
	handle uintptr
	width  int
	height int
	closed bool
}

// CreateCamera 创建一个 width x height 的虚拟摄像头。宽和高都必须是 4 的倍数。
// 不限制帧率：每送一帧立刻发出去，节奏由调用方掌握。
func (d *DLL) CreateCamera(width, height int) (*Camera, error) {
	if width <= 0 || height <= 0 || width%4 != 0 || height%4 != 0 {
		return nil, fmt.Errorf("画面宽和高都必须是 4 的倍数，现在是 %d x %d", width, height)
	}
	h, _, _ := d.createCameraI.Call(uintptr(width), uintptr(height), 0)
	if h == 0 {
		return nil, errors.New("创建虚拟摄像头失败：宽高不能太大，且不能有另一个 PhoneCam 实例已经在运行")
	}
	return &Camera{dll: d, handle: h, width: width, height: height}, nil
}

// Width 是画面宽度。
func (c *Camera) Width() int { return c.width }

// Height 是画面高度。
func (c *Camera) Height() int { return c.height }

// FrameSize 是一帧的字节数。
func (c *Camera) FrameSize() int { return c.width * c.height * bytesPerPixel }

// Send 送入一帧。frame 必须正好 FrameSize() 个字节，颜色按 B、G、R 排列，
// 从上到下逐行存放，每行不补齐。函数返回时数据已经拷走，frame 可以马上复用。
func (c *Camera) Send(frame []byte) error {
	if c.closed {
		return ErrClosed
	}
	if len(frame) != c.FrameSize() {
		return fmt.Errorf("一帧应是 %d 个字节，收到 %d 个", c.FrameSize(), len(frame))
	}
	c.dll.sendFrame.Call(c.handle, uintptr(unsafe.Pointer(&frame[0])))
	return nil
}

// Connected 报告此刻是否有程序（会议软件、相机应用等）正在取这个摄像头的画面。
func (c *Camera) Connected() bool {
	if c.closed {
		return false
	}
	r, _, _ := c.dll.isConnected.Call(c.handle)
	return r&0xff != 0
}

// Close 关闭摄像头。之后取画面的程序会停在最后一帧并变暗。可以重复调用。
func (c *Camera) Close() {
	if c.closed {
		return
	}
	c.closed = true
	c.dll.deleteCamera.Call(c.handle)
	c.handle = 0
}
