//go:build windows

package virtualcam

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

//go:embed bin/x64/softcam.dll bin/x86/softcam.dll
var setupFiles embed.FS

const (
	filterGUID        = `{B9569527-11B6-490A-AC32-99D658BEB646}`
	categoryCLSID     = `{860BB310-5D01-11D0-BD3B-00A0C911CE86}`
	vcamDeviceName    = `PhoneCam`
	createNoWindowArg = 0x08000000 // CREATE_NO_WINDOW
)

// InstallDir 是虚拟摄像头文件装到的目录，在用户目录下，写文件不需要管理员权限。
func InstallDir() string {
	return filepath.Join(os.Getenv("LOCALAPPDATA"), "phonecam", "camera")
}

func dllPath(arch string) string {
	return filepath.Join(InstallDir(), arch, "softcam.dll")
}

// Installed 报告 32 位和 64 位两份虚拟摄像头是否都已经注册进系统。
func Installed() bool {
	return registered(registry.WOW64_64KEY) && registered(registry.WOW64_32KEY)
}

func registered(view uint32) bool {
	// 既要有 COM 的 InprocServer32，也要出现在“视频输入设备”类别里，程序才看得到 PhoneCam。
	procKey, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Classes\CLSID\`+filterGUID+`\InprocServer32`, registry.QUERY_VALUE|view)
	if err != nil {
		return false
	}
	path, _, err := procKey.GetStringValue("")
	procKey.Close()
	if err != nil || strings.TrimSpace(path) == "" {
		return false
	}
	instanceKey, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Classes\CLSID\`+categoryCLSID+`\Instance\`+vcamDeviceName, registry.QUERY_VALUE|view)
	if err != nil {
		return false
	}
	instanceKey.Close()
	return true
}

// writeEmbeddedDLLs 把程序内置的 32/64 位 softcam.dll 放到用户目录；内容已经一样就不重写。
func writeEmbeddedDLLs() error {
	for _, arch := range []string{"x64", "x86"} {
		data, err := setupFiles.ReadFile("bin/" + arch + "/softcam.dll")
		if err != nil {
			return fmt.Errorf("程序里缺少 %s 位的虚拟摄像头库：%w", arch, err)
		}
		dst := dllPath(arch)
		if old, err := os.ReadFile(dst); err == nil && bytes.Equal(old, data) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("创建目录 %s 失败：%w", filepath.Dir(dst), err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return fmt.Errorf("写入 %s 失败：%w", dst, err)
		}
	}
	return nil
}

// runRegsvr32 在隐藏窗口里注册或注销指定位数的那份 softcam.dll。
func runRegsvr32(arch string, unregister bool) error {
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	exe := filepath.Join(sysRoot, "System32", "regsvr32.exe")
	label := "64 位"
	if arch == "x86" {
		exe = filepath.Join(sysRoot, "SysWOW64", "regsvr32.exe")
		label = "32 位"
	}
	if _, err := os.Stat(exe); err != nil {
		return fmt.Errorf("找不到%s的注册工具 %s", label, exe)
	}
	args := []string{"/s"}
	if unregister {
		args = append(args, "/u")
	}
	args = append(args, dllPath(arch))
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindowArg}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if msg != "" {
			return fmt.Errorf("%s虚拟摄像头注册失败：%v（%s）", label, err, msg)
		}
		return fmt.Errorf("%s虚拟摄像头注册失败：%w", label, err)
	}
	return nil
}

func installSystem() error {
	if err := writeEmbeddedDLLs(); err != nil {
		return err
	}
	for _, arch := range []string{"x64", "x86"} {
		if err := runRegsvr32(arch, false); err != nil {
			return err
		}
	}
	if !Installed() {
		return errors.New("注册完成后在系统里没有查到 PhoneCam，可能被安全软件拦截了")
	}
	return nil
}

func uninstallSystem() error {
	var firstErr error
	for _, arch := range []string{"x64", "x86"} {
		if err := runRegsvr32(arch, true); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if Installed() {
		if firstErr != nil {
			return firstErr
		}
		return errors.New("卸载完成后系统里仍有 PhoneCam 的注册信息")
	}
	return nil
}

// RequestInstall 请系统弹一次管理员授权，然后把虚拟摄像头装好。
func RequestInstall() error {
	if err := requestElevated("--vcam-install"); err != nil {
		return err
	}
	if !Installed() {
		return errors.New("安装程序跑完了，但系统里没有查到 PhoneCam")
	}
	return nil
}

// RequestUninstall 请系统弹一次管理员授权，把虚拟摄像头从系统里注销。
func RequestUninstall() error {
	if err := requestElevated("--vcam-uninstall"); err != nil {
		return err
	}
	if Installed() {
		return errors.New("卸载程序跑完了，但系统里仍有 PhoneCam 的注册信息")
	}
	return nil
}

// requestElevated 用管理员权限重新运行本程序，让它去改注册表，并通过临时文件取回结果。
func requestElevated(modeArg string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("找不到本程序的位置：%w", err)
	}
	dir, err := os.MkdirTemp(filepath.Dir(exe), ".phonecam-vcam-*")
	if err != nil {
		// 程序目录写不了（比如放在只读位置）时再退到系统临时目录。
		dir, err = os.MkdirTemp("", "phonecam-vcam-*")
		if err != nil {
			return fmt.Errorf("创建临时目录失败：%w", err)
		}
	}
	defer os.RemoveAll(dir)
	result := filepath.Join(dir, "result.txt")
	params := modeArg + ` --vcam-result="` + result + `"`

	verb, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	args, err := windows.UTF16PtrFromString(params)
	if err != nil {
		return err
	}
	if err := windows.ShellExecute(0, verb, file, args, nil, windows.SW_HIDE); err != nil {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return errors.New("需要管理员权限，已取消")
		}
		return fmt.Errorf("请求管理员权限失败：%w", err)
	}

	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(result)
		if err == nil && len(data) > 0 {
			text := strings.TrimSpace(string(data))
			if text == "ok" {
				return nil
			}
			return errors.New(text)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("等待管理员操作结果超时")
}

// HandleCLI 处理提权助手的内部命令行参数；是助手调用就执行并返回退出码。
func HandleCLI(args []string) (handled bool, code int) {
	mode := ""
	resultPath := ""
	for _, a := range args {
		switch {
		case a == "--vcam-install":
			mode = "install"
		case a == "--vcam-uninstall":
			mode = "uninstall"
		case strings.HasPrefix(a, "--vcam-result="):
			resultPath = strings.TrimPrefix(a, "--vcam-result=")
		}
	}
	if mode == "" {
		return false, 0
	}
	var err error
	if mode == "install" {
		err = installSystem()
	} else {
		err = uninstallSystem()
	}
	if resultPath != "" {
		msg := "ok"
		if err != nil {
			msg = "失败：" + err.Error()
		}
		_ = os.WriteFile(resultPath, []byte(msg), 0o644)
	}
	if err != nil {
		return true, 1
	}
	return true, 0
}
