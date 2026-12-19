package proto

import (
	"bytes"
	"errors"
	"testing"
)

func TestVideoRoundTrip(t *testing.T) {
	for _, data := range [][]byte{{}, {1}, {1, 2, 3}, bytes.Repeat([]byte{7}, 1000)} {
		want := VideoChunk{Key: len(data) > 0, TimestampMicros: 123456789, DurationMicros: 33333, Data: data}
		got, err := DecodeVideo(EncodeVideo(&want))
		if err != nil {
			t.Fatalf("长度 %d：解码失败：%v", len(data), err)
		}
		if got.Key != want.Key || got.TimestampMicros != want.TimestampMicros || got.DurationMicros != want.DurationMicros || !bytes.Equal(got.Data, data) {
			t.Fatalf("长度 %d：来回一趟不一致，得到 %+v", len(data), got)
		}
	}
}

func TestDecodeVideoTooShort(t *testing.T) {
	if _, err := DecodeVideo(make([]byte, VideoHeaderSize-1)); err == nil {
		t.Fatal("比头部还短的数据应该报错")
	}
}

func TestReadMessageLimit(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteMessage(&buf, KindHello, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadMessageLimit(&buf, 50); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("超过上限应返回 ErrTooLarge，得到 %v", err)
	}
	var buf2 bytes.Buffer
	want := []byte("hello")
	_ = WriteMessage(&buf2, KindHello, want)
	kind, payload, err := ReadMessageLimit(&buf2, 50)
	if err != nil || kind != KindHello || !bytes.Equal(payload, want) {
		t.Fatalf("上限内读取失败：kind=%v payload=%q err=%v", kind, payload, err)
	}
}
