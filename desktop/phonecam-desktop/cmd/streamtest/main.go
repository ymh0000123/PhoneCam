//go:build windows

// streamtest 模拟一台手机：连上电脑端、核对配对码，再把现成的 H.264 码流按块发过去。
// 用来不等真机就验证电脑端的“监听 → 配对 → 收块 → 解码 → 预览”整条链路；
// 把 -loops 调大可以当长时间压测用。
//
//	streamtest -server 127.0.0.1:17173 -code 123456 -in <码流.h264> -meta <分块信息.json> [-speed 1] [-loops 1]
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"phonecam/common/proto"
)

// 编码端导出的分块信息：每个块是 [类型, 时间戳微秒, 时长微秒, 字节数]。
type meta struct {
	ChunkList [][]interface{} `json:"chunkList"`
}

func main() {
	server := flag.String("server", fmt.Sprintf("127.0.0.1:%d", proto.DefaultPort), "电脑端的地址和端口")
	code := flag.String("code", "", "配对码")
	inPath := flag.String("in", "", "H.264 码流文件")
	metaPath := flag.String("meta", "", "编码端导出的分块信息 .json")
	speed := flag.Float64("speed", 1, "发送速度是正常速度的几倍；0 表示不等、尽快发")
	loops := flag.Int("loops", 1, "把整段码流重复发几遍（每遍都从第一张基准帧开始）；0 表示一直发，直到被断开")
	name := flag.String("name", "模拟手机", "报给电脑的设备名")
	flag.Parse()
	if *code == "" || *inPath == "" || *metaPath == "" || *loops < 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*server, *code, *inPath, *metaPath, *speed, *loops, *name); err != nil {
		fmt.Fprintln(os.Stderr, "出错:", err)
		os.Exit(1)
	}
}

func run(server, code, inPath, metaPath string, speed float64, loops int, name string) error {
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
	if len(m.ChunkList) == 0 {
		return errors.New("分块信息里没有任何数据块")
	}

	conn, err := net.DialTimeout("tcp", server, 5*time.Second)
	if err != nil {
		return fmt.Errorf("连不上 %s: %w", server, err)
	}
	defer conn.Close()
	hello := proto.Hello{Protocol: proto.Version, Code: strings.TrimSpace(code), Name: name}
	if err := proto.WriteMessage(conn, proto.KindHello, proto.EncodeJSON(hello)); err != nil {
		return err
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, payload, err := proto.ReadMessage(conn)
	var welcome proto.Welcome
	if err != nil || kind != proto.KindWelcome || proto.DecodeJSON(payload, &welcome) != nil {
		return errors.New("电脑端没有正常回应")
	}
	_ = conn.SetReadDeadline(time.Time{})
	if !welcome.OK {
		return errors.New("电脑端拒绝了: " + welcome.Reason)
	}
	fmt.Printf("已连上 %s，电脑要求画质 %dx%d %d 帧\n", server, welcome.Quality.Width, welcome.Quality.Height, welcome.Quality.FPS)

	// 另开一个协程收电脑发来的控制消息，只打印出来。
	go func() {
		for {
			kind, payload, err := proto.ReadMessage(conn)
			if err != nil {
				return
			}
			switch kind {
			case proto.KindKeyframe:
				fmt.Println("  电脑要求补一张基准帧")
			case proto.KindQuality:
				var q proto.Quality
				proto.DecodeJSON(payload, &q)
				fmt.Printf("  电脑要求切换画质 %dx%d\n", q.Width, q.Height)
			case proto.KindBye:
				var bye proto.Bye
				proto.DecodeJSON(payload, &bye)
				fmt.Println("  电脑断开:", bye.Reason)
			}
		}
	}()

	started := time.Now()
	var sentChunks, sentBytes int
	for loop := 0; loops == 0 || loop < loops; loop++ {
		// 每一遍的时间戳都从 0 开始，计时也跟着重来，这样每一遍都按原始节奏发。
		started = time.Now()
		offset := 0
		for i, row := range m.ChunkList {
			if len(row) != 4 {
				return fmt.Errorf("第 %d 块的分块信息不完整", i)
			}
			ts := int64(number(row[1]))
			size := int(number(row[3]))
			if size < 0 || offset+size > len(bitstream) {
				return fmt.Errorf("第 %d 块超出了码流文件的长度", i)
			}
			chunk := proto.VideoChunk{
				Key:             row[0] == "key",
				TimestampMicros: ts,
				DurationMicros:  int64(number(row[2])),
				Data:            bitstream[offset : offset+size],
			}
			offset += size

			// 按原始节奏发（可以整体加速），好让两端的丢帧逻辑也有机会被触发。
			if speed > 0 {
				wait := time.Duration(float64(ts)*1000/speed) - time.Since(started)
				if wait > 0 {
					time.Sleep(wait)
				}
			}
			payload := proto.EncodeVideo(&chunk)
			if err := proto.WriteMessage(conn, proto.KindVideo, payload); err != nil {
				return fmt.Errorf("发第 %d 块失败: %w", i, err)
			}
			sentChunks++
			sentBytes += len(payload)
		}
	}
	elapsed := time.Since(started)
	_ = proto.WriteMessage(conn, proto.KindBye, proto.EncodeJSON(proto.Bye{Reason: "码流发完了"}))
	fmt.Printf("发完 %d 遍共 %d 块、%d 字节，用时 %.1f 秒（平均 %.2f Mbps）\n",
		loops, sentChunks, sentBytes, elapsed.Seconds(), float64(sentBytes)*8/elapsed.Seconds()/1e6)
	return nil
}

func number(v interface{}) float64 {
	n, _ := v.(float64)
	return n
}
