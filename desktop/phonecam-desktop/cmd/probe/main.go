package main

import (
	"embed"

	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// 临时对照程序：只做“开一个 Wails 窗口”这一件事，用来判断窗口打不开是不是环境问题。
// 用完移除。
//
//go:embed all:dist
var assets embed.FS

func main() {
	app := application.New(application.Options{
		Name: "probe",
		Windows: application.WindowsOptions{
			// 这台机器上新编的程序不能往用户配置目录里写，浏览器控件的数据目录改放程序旁边。
			WebviewUserDataPath: `E:\p\phonecam\desktop\phonecam-desktop\bin\probe-data`,
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})
	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:  "probe",
		Width:  400,
		Height: 300,
		URL:    "/",
	})
	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
