package receiver

import (
	"testing"

	"phonecam/common/proto"
)

func TestDecideAdmission(t *testing.T) {
	cases := []struct {
		name   string
		hello  proto.Hello
		code   string
		resume string
		busy   bool
		want   admitDecision
	}{
		{"新配对", proto.Hello{Code: "123456"}, "123456", "", false, admitFresh},
		{"配对码不对", proto.Hello{Code: "000000"}, "123456", "", false, admitWrongCode},
		{"空配对码", proto.Hello{}, "123456", "", false, admitWrongCode},
		{"凭令牌续连", proto.Hello{Resume: "abc"}, "123456", "abc", false, admitResume},
		{"令牌不对但配对码对", proto.Hello{Code: "123456", Resume: "bad"}, "123456", "abc", false, admitFresh},
		{"有手机连着拒绝", proto.Hello{Code: "123456"}, "123456", "abc", true, admitBusy},
		{"有手机连着但令牌对", proto.Hello{Resume: "abc"}, "123456", "abc", true, admitResumeBusy},
		{"空令牌不能续连", proto.Hello{Resume: ""}, "123456", "", false, admitWrongCode},
		{"电脑还没生成令牌", proto.Hello{Resume: "abc"}, "123456", "", false, admitWrongCode},
	}
	for _, c := range cases {
		if got := decideAdmission(c.hello, c.code, c.resume, c.busy); got != c.want {
			t.Errorf("%s：得到 %v，想要 %v", c.name, got, c.want)
		}
	}
}

func TestNewResumeToken(t *testing.T) {
	a := newResumeToken()
	b := newResumeToken()
	if len(a) != 32 {
		t.Fatalf("恢复令牌应是 32 个十六进制字符，得到 %q", a)
	}
	if a == b {
		t.Fatal("两次生成的恢复令牌不应相同")
	}
}
