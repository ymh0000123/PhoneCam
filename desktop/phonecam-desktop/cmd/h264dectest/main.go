//go:build windows

// h264dectest 用一段现成的 H.264 码流检验电脑端的解码助手：按编码端导出的分块信息
// 逐块送入、逐帧取出，导出指定帧为 JPEG，并统计每块的解码耗时。
// 这样不用等网络部分做好，就能单独验证“电脑端能不能正确解码”。
//
//	go run ./cmd/h264dectest -dll <h264dec.dll> -in <码流.h264> -meta <编码端导出的.json> -out <导出目录>
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"phonecam/desktop/internal/h264decode"
)

// 编码端导出的分块信息：每个块是 [类型, 时间戳微秒, 时长微秒, 字节数]。
type meta struct {
	FramesSent int             `json:"framesSent"`
	Chunks     int             `json:"chunks"`
	ChunkList  [][]interface{} `json:"chunkList"`
}

// 一块的解析结果。原始形式是 [类型, 时间戳微秒, 时长微秒, 字节数]，类型是文字，其余是数字。
type chunkInfo struct {
	Type      string
	Timestamp int64
	Duration  int64
	Bytes     int
}

func parseChunk(row []interface{}) (chunkInfo, error) {
	var c chunkInfo
	if len(row) != 4 {
		return c, errors.New("分块信息不完整")
	}
	c.Type, _ = row[0].(string)
	c.Timestamp = int64(number(row[1]))
	c.Duration = int64(number(row[2]))
	c.Bytes = int(number(row[3]))
	return c, nil
}

func number(v interface{}) float64 {
	n, _ := v.(float64)
	return n
}

func main() {
	dllPath := flag.String("dll", "", "64 位 h264dec.dll 的路径（必填）")
	inPath := flag.String("in", "", "H.264 码流文件（必填）")
	metaPath := flag.String("meta", "", "编码端导出的分块信息 .json（必填）")
	outDir := flag.String("out", "", "导出 JPEG 的目录（留空则不导出）")
	save := flag.String("save", "0,1", "要导出为 JPEG 的帧序号，从 0 开始，逗号分隔")
	tsdiv := flag.Int("tsdiv", 1, "送进解码器前把时间戳除以这个数（排查时间戳相关的问题时用）")
	flag.Parse()
	if err := run(*dllPath, *inPath, *metaPath, *outDir, *save, *tsdiv); err != nil {
		fmt.Fprintln(os.Stderr, "出错:", err)
		os.Exit(1)
	}
}

func run(dllPath, inPath, metaPath, outDir, save string, tsdiv int) error {
	if tsdiv <= 0 {
		tsdiv = 1
	}
	if dllPath == "" || inPath == "" || metaPath == "" {
		flag.Usage()
		os.Exit(2)
	}
	bitstream, err := os.ReadFile(inPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return err
	}
	var m meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("解析分块信息失败: %w", err)
	}

	want := map[int]bool{}
	for _, part := range strings.Split(save, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil {
			want[n] = true
		}
	}

	dll, err := h264decode.Load(dllPath)
	if err != nil {
		return err
	}
	// 解码组件要求在同一线程上使用。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dec, err := dll.New()
	if err != nil {
		return err
	}
	defer dec.Close()

	if outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return err
		}
	}

	var (
		costs           []time.Duration
		frameCount      int
		firstW, firstH  int
		firstTs, lastTs int64
		sizeChanges     int
		maxQueueSeen    int
	)
	offset := 0
	if len(m.ChunkList) == 0 {
		return errors.New("分块信息里没有任何数据块")
	}
	for i, row := range m.ChunkList {
		chunk, err := parseChunk(row)
		if err != nil {
			return fmt.Errorf("第 %d 块：%w", i, err)
		}
		ts, size := chunk.Timestamp/int64(tsdiv), chunk.Bytes
		if size < 0 {
			return fmt.Errorf("第 %d 块的长度是负数", i)
		}
		if offset+size > len(bitstream) {
			return fmt.Errorf("第 %d 块超出了码流文件的长度", i)
		}
		data := bitstream[offset : offset+size]
		offset += size

		start := time.Now()
		if err := dec.Push(data, ts); err != nil {
			return err
		}
		costs = append(costs, time.Since(start))

		got := 0
		for {
			frame, ok, err := dec.Frame()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if frameCount == 0 {
				firstW, firstH = frame.Width, frame.Height
				firstTs = frame.TimestampMicros
			} else if frame.Width != firstW || frame.Height != firstH {
				sizeChanges++
			}
			lastTs = frame.TimestampMicros
			if want[frameCount] && outDir != "" {
				if err := writeJPEG(filepath.Join(outDir, fmt.Sprintf("frame-%03d.jpg", frameCount)), frame); err != nil {
					return err
				}
			}
			frameCount++
			got++
		}
		if got > maxQueueSeen {
			maxQueueSeen = got
		}
	}
	// 数据送完后通知解码器排空，看它手里还攒着多少帧。
	flushed := 0
	if err := dec.Flush(); err != nil {
		return err
	}
	for {
		_, ok, err := dec.Frame()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		flushed++
	}
	pushed, decoded := dec.Counters()

	if offset != len(bitstream) {
		return fmt.Errorf("分块信息合计 %d 字节，与码流文件 %d 字节不一致", offset, len(bitstream))
	}

	sorted := append([]time.Duration(nil), costs...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a] < sorted[b] })
	var total time.Duration
	for _, c := range costs {
		total += c
	}
	fmt.Printf("送入 %d 块，解出 %d 帧；画面 %d x %d；首帧时间戳 %d 微秒，末帧 %d 微秒\n",
		len(costs), frameCount, firstW, firstH, firstTs, lastTs)
	fmt.Printf("每块耗时: 平均 %.2f 毫秒，一半 %.2f 毫秒，最大 %.2f 毫秒；一块送入后最多同时解出 %d 帧；尺寸变化 %d 次\n",
		float64(total.Microseconds())/float64(len(costs))/1000,
		float64(sorted[len(sorted)/2].Microseconds())/1000,
		float64(sorted[len(sorted)-1].Microseconds())/1000,
		maxQueueSeen, sizeChanges)
	fmt.Printf("计数: 解码器收到 %d 块，共吐出 %d 帧；排空后又取到 %d 帧\n", pushed, decoded, flushed)
	if sizeChanges > 0 {
		fmt.Println("注意：解码过程中画面尺寸变过，电脑端需要能跟着调整")
	}
	return nil
}

// writeJPEG 把一帧 BGR 存成 JPEG。虚拟摄像头要的排布是自顶向下，这里也按这个方向存。
func writeJPEG(path string, f h264decode.Frame) error {
	img := image.NewRGBA(image.Rect(0, 0, f.Width, f.Height))
	for y := 0; y < f.Height; y++ {
		src := f.Pixels[y*f.Width*3:]
		dst := img.Pix[y*img.Stride:]
		for x := 0; x < f.Width; x++ {
			dst[x*4+0] = src[x*3+2]
			dst[x*4+1] = src[x*3+1]
			dst[x*4+2] = src[x*3+0]
			dst[x*4+3] = 0xff
		}
	}
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return jpeg.Encode(file, img, &jpeg.Options{Quality: 92})
}
