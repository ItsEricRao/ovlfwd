package services

import (
	"testing"

	"github.com/ItsEricRao/ovlfwd/internal/config"
)

func testCfg(self string) *config.Config {
	c := &config.Config{Self: self, WAN: "eth0", Token: "t", Nodes: []config.Node{
		{Name: "n1", ID: 1, Public: "203.0.113.1", Overlay: "10.99.0.1", Relay: true},
		{Name: "n2", ID: 2, Public: "203.0.113.2", Overlay: "10.99.0.2", Relay: true},
		{Name: "n3", ID: 3, Public: "203.0.113.3", Overlay: "10.99.0.3", Relay: false},
		{Name: "n4", ID: 4, Public: "203.0.113.4", Overlay: "10.99.0.4", Relay: true},
		{Name: "n6", ID: 6, Public: "-", Overlay: "10.99.0.6"},
	}, Reserved: []config.PortRange{{Proto: "udp", From: 40000, To: 40099}, {Proto: "tcp", From: 22, To: 22}}}
	c.Defaults()
	return c
}

// ---------- 校验 ----------

func TestValidate(t *testing.T) {
	c := testCfg("n1")
	ok := Doc{Services: []Service{{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565}}}
	if err := Validate(ok, c); err != nil {
		t.Fatal(err)
	}
	bad := map[string]Service{
		"保留端口":      {Name: "x", Owner: "n1", Proto: "udp", Port: 40005},
		"保留端口 SSH":  {Name: "x", Owner: "n1", Proto: "tcp", Port: 22},
		"探测端口":      {Name: "x", Owner: "n1", Proto: "tcp+udp", Port: 7777},
		"API 端口":    {Name: "x", Owner: "n1", Proto: "tcp", Port: 7780},
		"没有公网的节点":   {Name: "x", Owner: "n6", Proto: "tcp", Port: 80},
		"未知节点":      {Name: "x", Owner: "nyc", Proto: "tcp", Port: 80},
		"名称大写":      {Name: "X", Owner: "n1", Proto: "tcp", Port: 80},
		"目标格式":      {Name: "x", Owner: "n1", Proto: "tcp", Port: 80, Target: "vm1"},
		"未知入口":      {Name: "x", Owner: "n1", Proto: "tcp", Port: 80, Entries: []string{"lax"}},
		"协议":        {Name: "x", Owner: "n1", Proto: "sctp", Port: 80},
		"端口冲突（tcp）": {Name: "y", Owner: "n2", Proto: "tcp+udp", Port: 25565},
	}
	for what, s := range bad {
		d := Doc{Services: append([]Service{ok.Services[0]}, s)}
		if err := Validate(d, c); err == nil {
			t.Errorf("%s：应该报错", what)
		}
	}
	// 停用的服务不占端口
	d := Doc{Services: []Service{ok.Services[0], {Name: "y", Owner: "n2", Proto: "tcp", Port: 25565, Disabled: true}}}
	if err := Validate(d, c); err != nil {
		t.Errorf("停用的服务不应算端口冲突：%v", err)
	}
	// 目标只写 IP 时端口沿用公网端口
	s := Service{Name: "z", Owner: "n1", Proto: "tcp", Port: 443, Target: "192.168.1.30"}
	if ap, err := s.TargetAddr(); err != nil || ap.String() != "192.168.1.30:443" {
		t.Errorf("只写 IP 的目标应沿用端口，得到 %v %v", ap, err)
	}
}

func TestValidateProxy(t *testing.T) {
	c := testCfg("n1")
	bad := []Service{
		{Name: "a", Owner: "n1", Proto: "udp", Port: 19132, ProxyProtocol: true},
		{Name: "b", Owner: "n1", Proto: "tcp+udp", Port: 25565, ProxyProtocol: true},
		{Name: "c", Owner: "n1", Proto: "tcp", Port: 7781},
	}
	for _, s := range bad {
		if err := Validate(Doc{Services: []Service{s}}, c); err == nil {
			t.Errorf("%+v 应该被拒", s)
		}
	}
	if err := Validate(Doc{Services: []Service{{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565, ProxyProtocol: true}}}, c); err != nil {
		t.Errorf("tcp + PROXY 应该通过：%v", err)
	}
}
