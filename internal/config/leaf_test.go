package config

import (
	"context"
	"net/netip"
	"testing"
)

// 专线入口（n8，挂在 n7 下面，经专线对端 203.0.113.20 出来）的测试配置。专线端口只有 20001–20005：
// 20001 给探测和 API，服务能分到 20002–20005 四个。
func leafCfg(self string) *Config {
	c := &Config{Self: self, WAN: "eth0", Token: "0123456789abcdef", Nodes: []Node{
		{Name: "n1", ID: 1, Public: "203.0.113.1", Relay: true},
		{Name: "n2", ID: 2, Public: "203.0.113.2", Relay: true},
		{Name: "n7", ID: 7, Public: "203.0.113.7", Relay: true},
		{Name: "n8", ID: 8, Public: "198.51.100.8", Relay: true, Upstream: "n7",
			Tunnel: &Tunnel{Entry: "198.51.100.10", Exit: "203.0.113.20", From: 20001, To: 20005}},
	}, Reserved: []PortRange{{Proto: "tcp", From: 22, To: 22}}}
	c.Defaults()
	if err := c.Validate(); err != nil {
		panic(err)
	}
	return c
}

func leafAddrs(c *Config) map[string]netip.Addr {
	m, errs := ResolvePublic(context.Background(), c.Nodes, nil)
	if len(errs) > 0 {
		panic(errs)
	}
	return m
}

func TestLeafConfig(t *testing.T) {
	c := leafCfg("n8")
	if c.Node("n8").Relay {
		t.Error("专线入口不能当中转")
	}
	if !c.Node("n7").Backbone() || c.Node("n8").Backbone() {
		t.Error("Backbone 判断不对")
	}
	if ls := c.Leaves("n7"); len(ls) != 1 || ls[0].Name != "n8" {
		t.Errorf("Leaves(n7) = %v", ls)
	}
	a := leafAddrs(c)
	if a[EntryKey("n8")].String() != "198.51.100.10" || a[ExitKey("n8")].String() != "203.0.113.20" {
		t.Errorf("专线地址没解析出来：%v", a)
	}
	bad := map[string]func(*Config){
		"上游不存在":        func(c *Config) { c.Node("n8").Upstream = "nyc" },
		"上游是专线入口":      func(c *Config) { c.Node("n8").Upstream = "n8" },
		"没有 tunnel":    func(c *Config) { c.Node("n8").Tunnel = nil },
		"端口范围反了":       func(c *Config) { c.Node("n8").Tunnel.To = 20001 },
		"有 tunnel 没上游": func(c *Config) { c.Node("n1").Tunnel = &Tunnel{Entry: "x", Exit: "y", From: 1, To: 2} },
	}
	for what, f := range bad {
		c := leafCfg("n1")
		f(c)
		if c.Validate() == nil {
			t.Errorf("%s：应该报错", what)
		}
	}
}
