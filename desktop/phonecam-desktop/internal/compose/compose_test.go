package compose

import (
	"bytes"
	"testing"

	"phonecam/desktop/internal/frames"
)

// solid 造一帧纯色画面，B、G、R 各取给定的值。
func solid(width, height int, b, g, r byte) frames.Frame {
	pixels := make([]byte, width*height*3)
	for i := range pixels {
		switch i % 3 {
		case 0:
			pixels[i] = b
		case 1:
			pixels[i] = g
		default:
			pixels[i] = r
		}
	}
	return frames.Frame{Width: width, Height: height, Pixels: pixels}
}

func pixel(frame []byte, stride, x, y int) []byte {
	return frame[(y*stride+x)*3:]
}

var black = []byte{0, 0, 0}

func TestPortraitIsCentredWithBlackPillars(t *testing.T) {
	f := New(1280, 720)
	out := f.Frame(solid(720, 1280, 10, 20, 30))

	// 720×1280 缩到高度 720，宽度是 405，左右各留 (1280-405)/2 = 437 列黑边。
	const left, width = 437, 405
	for _, c := range []struct {
		name string
		x, y int
		want []byte
	}{
		{"左上角", 0, 0, black},
		{"黑边最靠画面的一列", left - 1, 360, black},
		{"画面第一列", left, 360, []byte{10, 20, 30}},
		{"画面正中", 640, 360, []byte{10, 20, 30}},
		{"画面最后一列", left + width - 1, 360, []byte{10, 20, 30}},
		{"黑边紧挨画面的第一列", left + width, 360, black},
		{"右上角", 1279, 0, black},
	} {
		if got := pixel(out, 1280, c.x, c.y); !bytes.Equal(got[:3], c.want) {
			t.Errorf("%s（%d, %d）的颜色是 %v，应该是 %v", c.name, c.x, c.y, got[:3], c.want)
		}
	}
	// 竖向正好顶满：最上和最下一行都是画面。
	for _, y := range []int{0, 719} {
		if got := pixel(out, 1280, 640, y); !bytes.Equal(got[:3], []byte{10, 20, 30}) {
			t.Errorf("第 %d 行正中应该是画面，实际是 %v", y, got[:3])
		}
	}
}

func TestSameSizeIsCopied(t *testing.T) {
	f := New(1280, 720)
	src := solid(1280, 720, 200, 100, 50)
	if out := f.Frame(src); !bytes.Equal(out, src.Pixels) {
		t.Error("尺寸相同时应该原样复制")
	}
}

func TestLandscape720FitsExactly(t *testing.T) {
	// 手机横持、720 档：1280×720，和虚拟摄像头一样大。
	f := New(1280, 720)
	out := f.Frame(solid(1280, 720, 1, 2, 3))
	if got := pixel(out, 1280, 0, 0); !bytes.Equal(got[:3], []byte{1, 2, 3}) {
		t.Errorf("左上角应该是画面，实际是 %v", got[:3])
	}
}

func TestInvalidFrameIsBlack(t *testing.T) {
	f := New(1280, 720)
	if out := f.Frame(frames.Frame{}); !bytes.Equal(out, make([]byte, len(out))) {
		t.Error("没有画面时应该全黑")
	}
	if out := f.Frame(frames.Frame{Width: 1280, Height: 720, Pixels: []byte{1, 2, 3}}); !bytes.Equal(out, make([]byte, len(out))) {
		t.Error("画面数据不完整时应该全黑")
	}
}

func TestPortrait1080FitsHeight(t *testing.T) {
	// 竖持、1080 档：手机实际给 1072×1920，缩到高度 720 后宽度是 402。
	f := New(1280, 720)
	out := f.Frame(solid(1072, 1920, 10, 20, 30))
	const left, width = 439, 402
	if got := pixel(out, 1280, left-1, 360); !bytes.Equal(got[:3], black) {
		t.Errorf("黑边最后一列应该是黑的，实际是 %v", got[:3])
	}
	if got := pixel(out, 1280, left+width-1, 360); !bytes.Equal(got[:3], []byte{10, 20, 30}) {
		t.Errorf("画面最后一列应该是画面，实际是 %v", got[:3])
	}
	if got := pixel(out, 1280, left+width, 360); !bytes.Equal(got[:3], black) {
		t.Errorf("黑边第一列应该是黑的，实际是 %v", got[:3])
	}
}

// 输出可以被下一帧复用，但内容不能串。
func TestReusedBufferIsCleared(t *testing.T) {
	f := New(1280, 720)
	f.Frame(solid(1280, 720, 255, 255, 255))
	out := f.Frame(solid(720, 1280, 0, 0, 255))
	if got := pixel(out, 1280, 0, 0); !bytes.Equal(got[:3], black) {
		t.Errorf("上一帧留在角落的白色应该被清掉，实际是 %v", got[:3])
	}
}
