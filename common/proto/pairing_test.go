package proto

import "testing"

func TestPairingURIRoundTrip(t *testing.T) {
	uri := PairingURI("192.168.1.5", 17173, "012345")
	host, port, code, err := ParsePairingURI(uri)
	if err != nil {
		t.Fatalf("解析失败：%v（%s）", err, uri)
	}
	if host != "192.168.1.5" || port != 17173 || code != "012345" {
		t.Fatalf("来回一趟不一致：host=%q port=%d code=%q", host, port, code)
	}
}

func TestParsePairingURIInvalid(t *testing.T) {
	bad := []string{
		"",
		"hello",
		"http://192.168.1.5:17173",
		"phonecam://pair?host=192.168.1.5&port=abc&code=123456",
		"phonecam://pair?host=&port=17173&code=123456",
		"phonecam://pair?host=192.168.1.5&port=17173",
		"phonecam://other?host=192.168.1.5&port=17173&code=123456",
	}
	for _, s := range bad {
		if _, _, _, err := ParsePairingURI(s); err == nil {
			t.Fatalf("本该报错却解析成功：%q", s)
		}
	}
}
