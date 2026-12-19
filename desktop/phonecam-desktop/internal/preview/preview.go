// Package preview 把最新画面以“连续 JPEG”的形式交给界面显示。
// 界面里放一个图片元素指向这个地址，浏览器收到一张就显示一张。
package preview

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"time"

	"phonecam/desktop/internal/frames"
)

// 每秒最多给界面多少张图。预览不用满 30 帧，少一些省处理器。
const maxFPS = 15

// jpegQuality 是预览图的压缩质量（1～100）。
const jpegQuality = 80

// maxSide 是预览图长边的上限（像素）。界面里的预览区只有几百像素宽，
// 先把画面缩小再编 JPEG 能省掉大部分处理器开销。
const maxSide = 640

const boundary = "phonecamframe"

// Stream 返回连续输出最新画面的处理器。
func Stream(store *frames.Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "这个连接不能连续输出", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+boundary)
		w.Header().Set("Cache-Control", "no-store")
		interval := time.Second / maxFPS
		var lastSeq uint64
		var lastSent time.Time
		var fw frameWriter
		for {
			if r.Context().Err() != nil {
				return
			}
			frame, seq, ok, buf := store.CopyTo(fw.copyBuf)
			fw.copyBuf = buf
			if ok && seq != lastSeq {
				// 没到发下一张的时间：先等够剩下的时间，再去取那一刻最新的画面来发。
				if wait := interval - time.Since(lastSent); wait > 0 {
					timer := time.NewTimer(wait)
					select {
					case <-timer.C:
					case <-r.Context().Done():
						timer.Stop()
						return
					}
					continue
				}
				if err := fw.writePart(w, frame); err != nil {
					return
				}
				lastSeq, lastSent = seq, time.Now()
				flusher.Flush()
				continue
			}
			// 没有新画面：等到有新画面，或者界面不再看了。
			select {
			case <-store.Changed():
			case <-r.Context().Done():
				return
			}
		}
	})
}

// frameWriter 留着一个连接里反复使用的缓冲，免得每张图都重新分配。
type frameWriter struct {
	copyBuf []byte
	rgba    []byte
	jpg     bytes.Buffer
}

// writePart 把一帧缩小、转成 RGBA、编成 JPEG，写成 multipart 里的一个部分。
func (fw *frameWriter) writePart(w io.Writer, f frames.Frame) error {
	if f.Width < 2 || f.Height < 2 || len(f.Pixels) < f.Width*f.Height*3 {
		return nil
	}
	dw, dh := previewSize(f.Width, f.Height)
	need := dw * dh * 4
	if cap(fw.rgba) < need {
		fw.rgba = make([]byte, need)
	}
	rgba := fw.rgba[:need]
	scaleToRGBA(f.Pixels, f.Width, f.Height, rgba, dw, dh)

	img := &image.RGBA{Pix: rgba, Stride: dw * 4, Rect: image.Rect(0, 0, dw, dh)}
	fw.jpg.Reset()
	if err := jpeg.Encode(&fw.jpg, img, &jpeg.Options{Quality: jpegQuality}); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "--%s\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", boundary, fw.jpg.Len()); err != nil {
		return err
	}
	if _, err := w.Write(fw.jpg.Bytes()); err != nil {
		return err
	}
	_, err := w.Write([]byte("\r\n"))
	return err
}

// previewSize 算出预览图的目标尺寸：长边不超过 maxSide，保持原始比例。
func previewSize(w, h int) (int, int) {
	if w <= maxSide && h <= maxSide {
		return w, h
	}
	if w >= h {
		return maxSide, max(1, h*maxSide/w)
	}
	return max(1, w*maxSide/h), maxSide
}

// scaleToRGBA 把 BGR24 的源画面按区域平均缩小，并转成 RGBA 写进 dst。
// 源画面和目标一样大时就是逐像素转换；缩小比例任意都适用。
func scaleToRGBA(src []byte, sw, sh int, dst []byte, dw, dh int) {
	if dw == sw && dh == sh {
		for y := 0; y < sh; y++ {
			srow := src[y*sw*3:]
			drow := dst[y*dw*4:]
			for x := 0; x < sw; x++ {
				drow[x*4+0] = srow[x*3+2]
				drow[x*4+1] = srow[x*3+1]
				drow[x*4+2] = srow[x*3+0]
				drow[x*4+3] = 0xff
			}
		}
		return
	}
	for y := 0; y < dh; y++ {
		y0 := y * sh / dh
		y1 := (y + 1) * sh / dh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		drow := dst[y*dw*4:]
		for x := 0; x < dw; x++ {
			x0 := x * sw / dw
			x1 := (x + 1) * sw / dw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, b int
			for yy := y0; yy < y1; yy++ {
				row := src[yy*sw*3:]
				for xx := x0; xx < x1; xx++ {
					b += int(row[xx*3])
					g += int(row[xx*3+1])
					r += int(row[xx*3+2])
				}
			}
			n := (y1 - y0) * (x1 - x0)
			o := x * 4
			drow[o+0] = byte(r / n)
			drow[o+1] = byte(g / n)
			drow[o+2] = byte(b / n)
			drow[o+3] = 0xff
		}
	}
}
