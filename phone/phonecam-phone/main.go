package main

import (
	"embed"

	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// 前端编好的文件都打进程序里（frontend/dist）。
//
//go:embed all:frontend/dist
var assets embed.FS

func main() {
	stream := NewStreamService()

	app := application.New(application.Options{
		Name:        "PhoneCam",
		Description: "把手机摄像头画面传到电脑",
		Services: []application.Service{
			application.NewService(stream),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})
	stream.app = app

	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "PhoneCam",
		Width:            420,
		Height:           860,
		BackgroundColour: application.NewRGB(0, 0, 0),
		URL:              "/",
	})

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
