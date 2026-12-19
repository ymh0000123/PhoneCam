package proto

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// PairingURI 生成二维码里放的文本，手机扫码后按它读出电脑地址、端口和配对码。
// 形如 phonecam://pair?host=192.168.1.5&port=17173&code=123456。
func PairingURI(host string, port int, code string) string {
	values := url.Values{}
	values.Set("host", host)
	values.Set("port", strconv.Itoa(port))
	values.Set("code", code)
	return "phonecam://pair?" + values.Encode()
}

// ParsePairingURI 解析 PairingURI 生成的文本。
func ParsePairingURI(text string) (host string, port int, code string, err error) {
	u, err := url.Parse(strings.TrimSpace(text))
	if err != nil || u.Scheme != "phonecam" || u.Host != "pair" {
		return "", 0, "", errors.New("这不是 PhoneCam 的配对二维码")
	}
	q := u.Query()
	host = strings.TrimSpace(q.Get("host"))
	code = strings.TrimSpace(q.Get("code"))
	port, err = strconv.Atoi(q.Get("port"))
	if host == "" || code == "" || err != nil || port <= 0 || port > 65535 {
		return "", 0, "", fmt.Errorf("配对二维码里的内容不完整")
	}
	return host, port, code, nil
}
