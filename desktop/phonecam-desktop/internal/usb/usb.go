// Package usb 用 adb 给数据线连接建一条反向通道：
// 手机连自己本机的 127.0.0.1:<端口> 会转到电脑上监听的同一个端口。
package usb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// 检查 adb 和手机时可能遇到的情况。
var (
	ErrNoADB        = errors.New("没找到 adb（装了 Android 平台工具并加入 PATH 后可用）")
	ErrNoDevice     = errors.New("没检测到 USB 手机（用数据线连电脑并打开 USB 调试）")
	ErrUnauthorized = errors.New("请在手机上允许这台电脑的 USB 调试")
)

// FindADB 找 adb：PATH 优先，再看常见的安装位置。
func FindADB() string {
	if p, err := exec.LookPath("adb"); err == nil {
		return p
	}
	var candidates []string
	for _, env := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if dir := os.Getenv(env); dir != "" {
			candidates = append(candidates, filepath.Join(dir, "platform-tools", "adb.exe"))
		}
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		candidates = append(candidates, filepath.Join(local, "Android", "Sdk", "platform-tools", "adb.exe"))
	}
	if home := os.Getenv("USERPROFILE"); home != "" {
		candidates = append(candidates, filepath.Join(home, "platform-tools", "adb.exe"))
	}
	candidates = append(candidates, `D:\platform-tools\adb.exe`, `C:\platform-tools\adb.exe`)
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// Device 是 adb 列出的一台手机。
type Device struct {
	Serial string
	State  string // device：可用；unauthorized：等手机允许；offline：离线
}

// ParseDevices 解析 adb devices 的输出，认出里面每台手机和状态。
func ParseDevices(out string) []Device {
	var devices []Device
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "List of devices") || strings.HasPrefix(line, "* daemon") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			devices = append(devices, Device{Serial: fields[0], State: fields[1]})
		}
	}
	return devices
}

// runADB 跑一条 adb 命令，把标准输出和标准错误合在一起返回。
func runADB(adb string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, adb, args...)
	// 桌面程序本身没有控制台窗口；不隐藏的话，每跑一次 adb 都会闪出一个黑框。
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(out.String()); msg != "" {
			return out.String(), errors.New(msg)
		}
		return out.String(), err
	}
	return out.String(), nil
}

// EnsureReverse 检查有没有可用的 USB 手机，并把手机的端口反向转到电脑的同一个端口。
// 返回手机序列号；没有 adb、没有手机或手机还没允许调试时返回对应的错误。
func EnsureReverse(adb string, port int) (string, error) {
	if adb == "" {
		return "", ErrNoADB
	}
	out, err := runADB(adb, 5*time.Second, "devices")
	if err != nil {
		return "", fmt.Errorf("运行 adb 失败：%w", err)
	}
	var ready []Device
	unauthorized := false
	for _, d := range ParseDevices(out) {
		switch d.State {
		case "device":
			ready = append(ready, d)
		case "unauthorized":
			unauthorized = true
		}
	}
	if len(ready) == 0 {
		if unauthorized {
			return "", ErrUnauthorized
		}
		return "", ErrNoDevice
	}
	serial := ready[0].Serial
	spec := fmt.Sprintf("tcp:%d", port)
	if _, err := runADB(adb, 5*time.Second, "-s", serial, "reverse", spec, spec); err != nil {
		return "", fmt.Errorf("建立数据线通道失败：%w", err)
	}
	return serial, nil
}

// Check 检查并保证反向通道可用，返回一句给界面看的当前情况。
func Check(adb string, port int) string {
	serial, err := EnsureReverse(adb, port)
	if err != nil {
		return "数据线：" + err.Error()
	}
	return fmt.Sprintf("数据线：手机 %s 已连好，手机上选“数据线连接”填配对码即可", serial)
}
