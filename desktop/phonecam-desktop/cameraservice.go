//go:build windows

package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skip2/go-qrcode"
	"github.com/wailsapp/wails/v3/pkg/application"

	"phonecam/common/proto"
	"phonecam/desktop/internal/compose"
	"phonecam/desktop/internal/frames"
	"phonecam/desktop/internal/h264decode"
	"phonecam/desktop/internal/preview"
	"phonecam/desktop/internal/receiver"
	"phonecam/desktop/internal/usb"
	"phonecam/desktop/internal/virtualcam"
)

// statusEvent 是状态有变化时发给界面的事件名。
const statusEvent = "phonecam:status"

// 虚拟摄像头对外的画面尺寸。宽和高都得是 4 的倍数。
const virtualCameraWidth, virtualCameraHeight = 1280, 720

func init() {
	application.RegisterEvent[Status](statusEvent)
}

// Status 是发给界面的整体情况。
type Status struct {
	Receiver            receiver.Status `json:"receiver"`            // 接收服务的情况
	PreviewURL          string          `json:"previewUrl"`          // 给界面看的连续画面地址
	VirtualCam          string          `json:"virtualCam"`          // 虚拟摄像头的画面尺寸，或者它为什么不可用；空字符串表示还没启动
	VirtualCamInstalled bool            `json:"virtualCamInstalled"` // 虚拟摄像头是否已经注册进系统
	CameraInUse         bool            `json:"cameraInUse"`         // 此刻有没有程序在取虚拟摄像头的画面
	USB                 string          `json:"usb"`                 // 数据线通道的情况说明
}

// CameraService 是给电脑端界面用的服务：开始/停止接收、报告状态、切换画质。
type CameraService struct {
	app *application.App

	opMu sync.Mutex // 让 Start / Stop 一个接一个来，不并发执行

	mu            sync.Mutex // 保护下面这些字段
	receiver      *receiver.Server
	previewURL    string
	previewServer *http.Server
	camera        *virtualcam.Camera
	vcamDLL       *virtualcam.DLL // 加载一次就够了，重复 Start 时接着用
	feedStop      chan struct{}   // 关闭它就是让送画面的循环停下
	feedDone      chan struct{}   // 送画面的循环退出时关闭
	virtualCam    string
	cameraInUse   atomic.Bool
	usbStatus     string        // 数据线通道的情况说明
	usbStop       chan struct{} // 关闭它就是让数据线通道的检查循环停下
	usbDone       chan struct{} // 检查循环退出时关闭

	store *frames.Store
}

// NewCameraService 创建服务。要在 application.New 之前调用，之后记得把 app 填进来。
func NewCameraService() *CameraService {
	return &CameraService{store: frames.New()}
}

// Start 开始监听端口等手机连接，同时把虚拟摄像头打开。之后再调用不会重复监听。
func (s *CameraService) Start() (Status, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if err := s.prepare(); err != nil {
		return Status{}, err
	}
	s.startVirtualCamera()
	rcv := s.getReceiver()
	if err := rcv.Start(); err != nil {
		// 监听没开起来，把刚打开的虚拟摄像头关掉，免得留下半启动的状态。
		s.stopVirtualCamera()
		return Status{}, err
	}
	s.startUSBForwarding()
	st := s.Status()
	s.emit(st)
	return st, nil
}

// Stop 停止监听、断开手机，并关掉虚拟摄像头。
func (s *CameraService) Stop() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.stopUSBForwarding()
	if rcv := s.getReceiver(); rcv != nil {
		rcv.Stop()
	}
	s.store.Clear()
	s.stopVirtualCamera()
	s.mu.Lock()
	s.usbStatus = ""
	s.mu.Unlock()
	s.emit(s.Status())
	return nil
}

// Status 返回当前情况。
func (s *CameraService) Status() Status {
	rcv := s.getReceiver()
	var st Status
	if rcv != nil {
		st.Receiver = rcv.Status()
	} else {
		st.Receiver = receiver.Status{State: receiver.StateIdle, Addresses: receiver.LocalAddresses()}
	}
	s.mu.Lock()
	st.PreviewURL, st.VirtualCam, st.USB = s.previewURL, s.virtualCam, s.usbStatus
	s.mu.Unlock()
	st.VirtualCamInstalled = virtualcam.Installed()
	st.CameraInUse = s.cameraInUse.Load()
	return st
}

// InstallVirtualCamera 让系统弹一次管理员授权，把虚拟摄像头装进系统；正在监听时马上接着用。
func (s *CameraService) InstallVirtualCamera() error {
	if err := virtualcam.RequestInstall(); err != nil {
		return err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if rcv := s.getReceiver(); rcv != nil && rcv.Status().State != receiver.StateIdle {
		s.startVirtualCamera()
	}
	s.emit(s.Status())
	return nil
}

// UninstallVirtualCamera 停止使用虚拟摄像头，并请管理员权限把它从系统里注销。
func (s *CameraService) UninstallVirtualCamera() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.stopVirtualCamera()
	if err := virtualcam.RequestUninstall(); err != nil {
		// 没卸成：还在监听的话把虚拟摄像头恢复回来，别影响正常使用。
		if rcv := s.getReceiver(); rcv != nil && rcv.Status().State != receiver.StateIdle {
			s.startVirtualCamera()
		}
		s.emit(s.Status())
		return err
	}
	s.mu.Lock()
	s.virtualCam = "不可用：虚拟摄像头还没有安装"
	s.mu.Unlock()
	s.emit(s.Status())
	return nil
}

// RequestKeyframe 让手机马上发一张基准帧。
func (s *CameraService) RequestKeyframe() error {
	rcv := s.getReceiver()
	if rcv == nil {
		return receiver.ErrNotConnected
	}
	return rcv.RequestKeyframe()
}

// SetQuality 切换画质档位：width、height 是目标宽高（竖持时手机会把它们对调）。
func (s *CameraService) SetQuality(width, height int) error {
	rcv := s.getReceiver()
	if rcv == nil {
		return receiver.ErrNotConnected
	}
	q := proto.Quality720
	if width >= 1900 || height >= 1900 {
		q = proto.Quality1080
	}
	return rcv.SetQuality(q)
}

// PairingQRCode 把当前配对信息编成二维码，返回 PNG 图片的 Base64 文本（不带 data: 前缀）。
// host 是要写进二维码的电脑地址，一般是界面从“可用地址”里选的那个。
func (s *CameraService) PairingQRCode(host string) (string, error) {
	rcv := s.getReceiver()
	if rcv == nil {
		return "", errors.New("还没有开始监听")
	}
	st := rcv.Status()
	if st.State != receiver.StateWaiting || st.Code == "" {
		return "", errors.New("现在没有等待手机来配对")
	}
	host = strings.TrimSpace(host)
	if host == "" {
		if len(st.Addresses) == 0 {
			return "", errors.New("没有找到可用的局域网地址")
		}
		host = st.Addresses[0]
	}
	png, err := qrcode.Encode(proto.PairingURI(host, st.Port, st.Code), qrcode.Medium, 240)
	if err != nil {
		return "", fmt.Errorf("生成二维码失败：%w", err)
	}
	return base64.StdEncoding.EncodeToString(png), nil
}

// getReceiver 取当前的接收服务（可能还没创建）。
func (s *CameraService) getReceiver() *receiver.Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.receiver
}

// prepare 加载解码助手并开预览用的本机地址；只在第一次 Start 时做。
func (s *CameraService) prepare() error {
	if s.getReceiver() != nil {
		return nil
	}
	// 先开预览地址再加载解码助手：开地址失败时不至于漏掉一份已加载的库。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("开预览用的本机地址失败：%w", err)
	}
	dll, err := h264decode.Load(decoderDLLPath())
	if err != nil {
		listener.Close()
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/stream", preview.Stream(s.store))
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	rcv := receiver.New(dll, s.store, func(receiver.Status) { s.emit(s.Status()) })

	s.mu.Lock()
	s.previewServer = server
	s.previewURL = fmt.Sprintf("http://%s/stream", listener.Addr().String())
	s.receiver = rcv
	s.mu.Unlock()
	return nil
}

// startVirtualCamera 创建虚拟摄像头，并开始把最新画面往里送。失败不算致命，原因记在状态里。
func (s *CameraService) startVirtualCamera() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.camera != nil {
		return
	}
	if !virtualcam.Installed() {
		s.virtualCam = "不可用：虚拟摄像头还没有安装"
		return
	}
	if s.vcamDLL == nil {
		dll, err := virtualcam.Load(virtualCameraDLLPath())
		if err != nil {
			s.virtualCam = "不可用：" + err.Error()
			return
		}
		s.vcamDLL = dll
	}
	camera, err := s.vcamDLL.CreateCamera(virtualCameraWidth, virtualCameraHeight)
	if err != nil {
		s.virtualCam = "不可用：" + err.Error()
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	s.camera, s.feedStop, s.feedDone = camera, stop, done
	s.virtualCam = fmt.Sprintf("%d × %d", camera.Width(), camera.Height())
	go feedFrames(s.store, compose.New(camera.Width(), camera.Height()), camera, &s.cameraInUse, func() { s.emit(s.Status()) }, stop, done)
}

// stopVirtualCamera 停止送画面并关掉虚拟摄像头。
func (s *CameraService) stopVirtualCamera() {
	s.mu.Lock()
	camera, stop, done := s.camera, s.feedStop, s.feedDone
	s.camera, s.feedStop, s.feedDone, s.virtualCam = nil, nil, nil, ""
	s.mu.Unlock()
	if camera == nil {
		return
	}
	close(stop)
	// 等送画面的循环自己退出：它退出时会关掉摄像头。不等的话，马上再启动会因为旧实例没释放而建不出新的。
	<-done
	s.cameraInUse.Store(false)
}

// startUSBForwarding 启动“数据线通道”的后台检查：定时看有没有 USB 手机，有就给它开端口反向转发。
func (s *CameraService) startUSBForwarding() {
	s.mu.Lock()
	if s.usbStop != nil {
		s.mu.Unlock()
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	s.usbStop, s.usbDone = stop, done
	s.mu.Unlock()
	go s.usbLoop(stop, done)
}

// stopUSBForwarding 停掉后台检查，并等它退出。
func (s *CameraService) stopUSBForwarding() {
	s.mu.Lock()
	stop, done := s.usbStop, s.usbDone
	s.usbStop, s.usbDone = nil, nil
	s.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
}

// usbLoop 每隔几秒检查一次 USB 手机并保证反向通道建好；状态文字变了才通知界面。
func (s *CameraService) usbLoop(stop, done chan struct{}) {
	defer close(done)
	adb := usb.FindADB()
	last := ""
	check := func() {
		text := usb.Check(adb, proto.DefaultPort)
		if text == last {
			return
		}
		last = text
		s.mu.Lock()
		s.usbStatus = text
		s.mu.Unlock()
		s.emit(s.Status())
	}
	check()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			check()
		}
	}
}

// feedFrames 不断把最新的一帧整理好送进虚拟摄像头。stop 关闭后退出，退出时关掉摄像头并关闭 done。
func feedFrames(store *frames.Store, fitter *compose.Fitter, camera *virtualcam.Camera, inUse *atomic.Bool, onInUseChange func(), stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	defer camera.Close()
	// 先送一帧黑画面，免得刚打开时显示上一次留下的内容。
	_ = camera.Send(fitter.Frame(frames.Frame{}))
	inUse.Store(camera.Connected())

	refresh := func() {
		now := camera.Connected()
		if inUse.Swap(now) != now && onInUseChange != nil {
			onInUseChange()
		}
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	var last uint64
	var buf []byte
	// 只送开始之后的画面；上一段会话留下的旧帧不再重发。
	if _, seq, ok, out := store.CopyTo(buf); ok {
		buf, last = out, seq
	}
	for {
		changed := store.Changed()
		if frame, seq, ok, out := store.CopyTo(buf); ok && seq != last {
			buf, last = out, seq
			_ = camera.Send(fitter.Frame(frame))
			refresh()
		}
		select {
		case <-stop:
			return
		case <-changed:
		case <-ticker.C:
			refresh()
		}
	}
}

func (s *CameraService) emit(st Status) {
	if s.app != nil {
		s.app.Event.Emit(statusEvent, st)
	}
}

// decoderDLLPath 找解码助手：先找和程序放在一起的那份，再找开发时工程里的那份。
func decoderDLLPath() string {
	const name = "h264dec.dll"
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), name))
	}
	candidates = append(candidates, name, filepath.Join("native", "bin", "x64", name))
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}

// virtualCameraDLLPath 是安装好的虚拟摄像头库里 64 位的那份（本程序是 64 位的）。
func virtualCameraDLLPath() string {
	return filepath.Join(os.Getenv("LOCALAPPDATA"), "phonecam", "camera", "x64", "softcam.dll")
}
