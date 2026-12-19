package main

import (
	"embed"
	"log"
	"os"
	"path/filepath"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"phonecam/desktop/internal/virtualcam"
)

// 前端编好的文件都打进程序里（frontend/dist）。
//
//go:embed all:frontend/dist
var assets embed.FS

// 托盘图标。暂时沿用模板自带的，等换上自己的图标时一起改。
//
//go:embed build/appicon.png
var trayIcon []byte

// webviewDataPath 是内嵌浏览器控件存放自己数据的地方。免安装软件就放在程序旁边的 data 子目录里；
// 那里写不了（比如程序放在了只读位置）就退到用户目录。
// 默认位置是“用户配置目录\程序名”，但有的安全软件不许新编出来的程序往用户配置目录里写，
// 那样控件会起不来、窗口直接打不开，所以这里自己指定。
func webviewDataPath() string {
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "data", "webview"))
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		candidates = append(candidates, filepath.Join(local, "phonecam", "webview"))
	}
	for _, dir := range candidates {
		if err := os.MkdirAll(dir, 0o755); err == nil {
			return dir
		}
	}
	return ""
}

func main() {
	// 提权后重新运行本程序来安装/卸载虚拟摄像头时，只做这件事，不开窗口。
	if handled, code := virtualcam.HandleCLI(os.Args[1:]); handled {
		os.Exit(code)
	}

	camera := NewCameraService()

	app := application.New(application.Options{
		Name:        "PhoneCam",
		Description: "把手机摄像头变成电脑的虚拟摄像头",
		Services: []application.Service{
			application.NewService(camera),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Windows: application.WindowsOptions{
			WebviewUserDataPath:           webviewDataPath(),
			DisableQuitOnLastWindowClosed: true,
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})
	camera.app = app

	window := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "PhoneCam",
		Width:            960,
		Height:           700,
		MinWidth:         720,
		MinHeight:        520,
		BackgroundColour: application.NewRGB(18, 18, 22),
		URL:              "/",
	})

	// 点窗口的关闭按钮不退出程序，只是把窗口收起来；接收和虚拟摄像头继续工作。
	// 要真正退出，用托盘图标右键菜单里的“退出”。
	window.OnWindowEvent(events.Common.WindowClosing, func(event *application.WindowEvent) {
		event.Cancel()
		window.Hide()
	})

	tray := app.SystemTray.New()
	trayMenu := app.NewMenu()
	trayMenu.Add("打开 PhoneCam").OnClick(func(*application.Context) {
		window.Show()
		window.Focus()
	})
	trayMenu.Add("退出").OnClick(func(*application.Context) {
		camera.Stop()
		app.Quit()
	})
	tray.SetIcon(trayIcon)
	tray.SetTooltip("PhoneCam")
	tray.SetMenu(trayMenu)
	tray.AttachWindow(window)

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
