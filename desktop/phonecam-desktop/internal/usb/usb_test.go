package usb

import (
	"errors"
	"testing"
)

func TestParseDevices(t *testing.T) {
	out := "* daemon not running; starting now at tcp:5037\n" +
		"* daemon started successfully\n" +
		"List of devices attached\n" +
		"931AY052B5\tdevice\n" +
		"192.168.1.9:5555\tunauthorized\n" +
		"emulator-5554\toffline\n\n"
	got := ParseDevices(out)
	want := []Device{
		{Serial: "931AY052B5", State: "device"},
		{Serial: "192.168.1.9:5555", State: "unauthorized"},
		{Serial: "emulator-5554", State: "offline"},
	}
	if len(got) != len(want) {
		t.Fatalf("识别出 %d 台手机，应该是 %d 台：%+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 台不一致：%+v，应该是 %+v", i, got[i], want[i])
		}
	}
}

func TestParseDevicesEmpty(t *testing.T) {
	if got := ParseDevices("List of devices attached\n\n"); len(got) != 0 {
		t.Fatalf("没有手机时应该返回空：%+v", got)
	}
}

func TestEnsureReverseNoADB(t *testing.T) {
	if _, err := EnsureReverse("", 17173); !errors.Is(err, ErrNoADB) {
		t.Fatalf("没给 adb 路径时应返回 ErrNoADB，得到 %v", err)
	}
}
