//go:build windows

// vcamtest 往虚拟摄像头“PhoneCam”里持续送一张会动的测试图，不用手机端
// 就能单独验证这条链路：库能加载 → 系统认得这个摄像头 → 应用里看得到 → 画面方向对。
//
//	go run ./cmd/vcamtest -dll <64 位 softcam.dll 的路径>
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"phonecam/desktop/internal/virtualcam"
)

func main() {
	dllPath := flag.String("dll", "", "64 位 softcam.dll 的路径（必填）")
	width := flag.Int("width", 1280, "画面宽")
	height := flag.Int("height", 720, "画面高")
	fps := flag.Int("fps", 30, "每秒送几帧")
	seconds := flag.Int("seconds", 0, "跑多少秒后自己退出；0 表示一直跑到按 Ctrl+C")
	flag.Parse()
	if err := run(*dllPath, *width, *height, *fps, *seconds); err != nil {
		fmt.Fprintln(os.Stderr, "出错:", err)
		os.Exit(1)
	}
}

func run(dllPath string, width, height, fps, seconds int) error {
	if dllPath == "" {
		flag.Usage()
		os.Exit(2)
	}
	if fps <= 0 {
		return fmt.Errorf("每秒帧数必须是正数，现在是 %d", fps)
	}

	d, err := virtualcam.Load(dllPath)
	if err != nil {
		return err
	}
	cam, err := d.CreateCamera(width, height)
	if err != nil {
		return err
	}
	defer cam.Close()

	// 按 Ctrl+C 或到了 -seconds 指定的时间就收工。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if seconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancel()
	}

	frame := make([]byte, cam.FrameSize())
	ticker := time.NewTicker(time.Second / time.Duration(fps))
	defer ticker.Stop()

	fmt.Printf("虚拟摄像头已启动：%d x %d，每秒 %d 帧。现在可以在相机应用或会议软件里选“PhoneCam”。\n",
		width, height, fps)
	start := time.Now()
	var sent, reported int
	reportAt := start
	for {
		select {
		case <-ctx.Done():
			fmt.Printf("退出，共送出 %d 帧。\n", sent)
			return nil
		case now := <-ticker.C:
			drawTestImage(frame, width, height, now.Sub(start))
			if err := cam.Send(frame); err != nil {
				return err
			}
			sent++
			if now.Sub(reportAt) >= time.Second {
				fmt.Printf("已送 %d 帧（这一秒 %d 帧），有程序在取画面: %v\n",
					sent, sent-reported, cam.Connected())
				reported, reportAt = sent, now
			}
		}
	}
}

// 测试图：深灰底，左边一排标准彩条，顶上一条红线，左上角一个白方块，
// 还有一个每两秒从左走到右的亮黄方块。红线在顶上、白方块在左上，
// 就说明画面上下左右都没翻；反过来能一眼看出翻在哪里。
func drawTestImage(buf []byte, w, h int, elapsed time.Duration) {
	background := [3]byte{0x20, 0x20, 0x20}
	for i := range buf {
		buf[i] = background[i%3]
	}

	// 标准彩条，按白、黄、青、绿、品红、红、蓝排列（颜色是 B、G、R 顺序）。
	bars := [][3]byte{
		{255, 255, 255}, {0, 255, 255}, {255, 255, 0}, {0, 255, 0},
		{255, 0, 255}, {0, 0, 255}, {255, 0, 0},
	}
	barsWidth := w * 2 / 5
	barWidth := barsWidth / len(bars)
	for i, color := range bars {
		// 条的宽度取整后可能对不齐右边缘，最后一条多补上差的那几个像素。
		x := i * barWidth
		rw := barWidth
		if i == len(bars)-1 {
			rw = barsWidth - x
		}
		fillRect(buf, w, x, h*15/100, rw, h*70/100, color)
	}

	// 方向标记。
	fillRect(buf, w, 0, 0, w, 6, [3]byte{0, 0, 255})
	fillRect(buf, w, 24, 24, 120, 120, [3]byte{255, 255, 255})

	// 会动的方块：两秒从左走到右一趟，走的高度在画面下半部分。
	size := h / 8
	travel := w - size
	phase := (elapsed % (2 * time.Second)).Milliseconds()
	x := int(phase) * travel / int((2 * time.Second).Milliseconds())
	fillRect(buf, w, x, h*3/4-size/2, size, size, [3]byte{0, 255, 255})
}

// fillRect 用一种颜色填满一个矩形，矩形必须完整落在画面内。
func fillRect(buf []byte, w, x, y, rw, rh int, color [3]byte) {
	for row := y; row < y+rh; row++ {
		line := buf[(row*w+x)*3 : (row*w+x+rw)*3]
		for i := 0; i < len(line); i += 3 {
			line[i], line[i+1], line[i+2] = color[0], color[1], color[2]
		}
	}
}
