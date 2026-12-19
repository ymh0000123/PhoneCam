// Package compose 把解出来的画面整理成虚拟摄像头要的固定尺寸：
// 等比缩小或放大后居中放置，空出来的地方补黑色。
package compose

import (
	"math"

	"phonecam/desktop/internal/frames"
)

// Fitter 把各种尺寸的画面整理成同一个固定尺寸。可以反复使用，内部缓冲会复用。
type Fitter struct {
	Width   int
	Height  int
	frame   []byte // 整理好的一帧
	smaller []byte // 成倍缩小时的中间结果
}

// New 创建一个输出 width x height 的整理器。
func New(width, height int) *Fitter {
	return &Fitter{Width: width, Height: height, frame: make([]byte, width*height*3)}
}

// Frame 整理一帧。返回的切片指向内部缓冲，下一次调用会覆盖它；送进虚拟摄像头时会被拷走，所以直接送就行。
func (f *Fitter) Frame(src frames.Frame) []byte {
	dst := f.frame
	clear(dst)
	if src.Width < 2 || src.Height < 2 || len(src.Pixels) < src.Width*src.Height*3 {
		return dst
	}

	// 等比缩到刚好放得下（长边顶满一边，另一边留黑边）。
	scale := math.Min(float64(f.Width)/float64(src.Width), float64(f.Height)/float64(src.Height))
	w := max(2, int(math.Round(float64(src.Width)*scale)))
	h := max(2, int(math.Round(float64(src.Height)*scale)))
	left := (f.Width - w) / 2
	top := (f.Height - h) / 2

	// 缩小很多的时候先成倍缩小（每次长宽各减半），每一步都是相邻四个像素取平均，
	// 既快又不会丢掉细节；剩下的交给双线性插值。
	pw, ph := src.Width, src.Height
	pixels := src.Pixels
	for pw/2 >= w && ph/2 >= h {
		f.smaller = halve(pixels, pw, ph, f.smaller)
		pixels = f.smaller
		pw, ph = pw/2, ph/2
	}
	if pw == w && ph == h {
		for y := 0; y < h; y++ {
			copy(dst[((top+y)*f.Width+left)*3:], pixels[y*pw*3:(y+1)*pw*3])
		}
	} else {
		bilinear(pixels, pw, ph, dst, f.Width, left, top, w, h)
	}
	return dst
}

// halve 把画面长宽各缩一半：相邻 2×2 的四个像素取平均。结果写进 reuse（不够大就重新分配）。
func halve(src []byte, w, h int, reuse []byte) []byte {
	ow, oh := w/2, h/2
	need := ow * oh * 3
	if cap(reuse) < need {
		reuse = make([]byte, need)
	}
	out := reuse[:need]
	for y := 0; y < oh; y++ {
		rowA := src[y*2*w*3:]
		rowB := src[(y*2+1)*w*3:]
		dstRow := out[y*ow*3:]
		for x := 0; x < ow; x++ {
			i, j := x*6, x*3
			for c := 0; c < 3; c++ {
				sum := int(rowA[i+c]) + int(rowA[i+3+c]) + int(rowB[i+c]) + int(rowB[i+3+c])
				dstRow[j+c] = byte((sum + 2) >> 2)
			}
		}
	}
	return out
}

// bilinear 把 pw x ph 的画面双线性缩放成 w x h，画到 dst（每行 stride 个像素）的 (left, top) 处。
// 小数部分用 0～256 的整数表示，避免在循环里做浮点运算。
func bilinear(src []byte, pw, ph int, dst []byte, stride, left, top, w, h int) {
	lastX, lastY := pw-2, ph-2
	xs := make([]int, w)
	fx := make([]int, w)
	for x := 0; x < w; x++ {
		sx := (float64(x)+0.5)*float64(pw)/float64(w) - 0.5
		if sx < 0 {
			sx = 0
		}
		ix := int(sx)
		if ix > lastX {
			ix, sx = lastX, float64(lastX)
		}
		xs[x], fx[x] = ix, int((sx-float64(ix))*256)
	}
	for y := 0; y < h; y++ {
		sy := (float64(y)+0.5)*float64(ph)/float64(h) - 0.5
		if sy < 0 {
			sy = 0
		}
		iy := int(sy)
		if iy > lastY {
			iy, sy = lastY, float64(lastY)
		}
		fy := int((sy - float64(iy)) * 256)
		ny := 256 - fy
		rowA := src[iy*pw*3:]
		rowB := src[(iy+1)*pw*3:]
		dstRow := dst[((top+y)*stride+left)*3:]
		for x := 0; x < w; x++ {
			i := xs[x] * 3
			a, na := fx[x], 256-fx[x]
			for c := 0; c < 3; c++ {
				upper := int(rowA[i+c])*na + int(rowA[i+3+c])*a
				lower := int(rowB[i+c])*na + int(rowB[i+3+c])*a
				dstRow[x*3+c] = byte((upper*ny + lower*fy + 32768) >> 16)
			}
		}
	}
}
