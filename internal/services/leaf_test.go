package services

import (
	"slices"
	"testing"

	"github.com/ItsEricRao/ovlfwd/internal/config"
)

// 专线入口（n8，挂在 n7 下面，经专线对端 203.0.113.20 出来）的测试配置。专线端口只有 20001–20005：
// 20001 给探测和 API，服务能分到 20002–20005 四个。
func leafCfg(self string) *config.Config {
	c := &config.Config{Self: self, WAN: "eth0", Token: "0123456789abcdef", Nodes: []config.Node{
		{Name: "n1", ID: 1, Public: "203.0.113.1", Relay: true},
		{Name: "n2", ID: 2, Public: "203.0.113.2", Relay: true},
		{Name: "n7", ID: 7, Public: "203.0.113.7", Relay: true},
		{Name: "n8", ID: 8, Public: "198.51.100.8", Relay: true, Upstream: "n7",
			Tunnel: &config.Tunnel{Entry: "198.51.100.10", Exit: "203.0.113.20", From: 20001, To: 20005}},
	}, Reserved: []config.PortRange{{Proto: "tcp", From: 22, To: 22}}}
	c.Defaults()
	if err := c.Validate(); err != nil {
		panic(err)
	}
	return c
}

func TestAssignTunnelPorts(t *testing.T) {
	c := leafCfg("n7")
	d := Doc{Revision: 1, Services: []Service{
		{Name: "a", Owner: "n1", Proto: "tcp", Port: 1001},
		{Name: "b", Owner: "n1", Proto: "tcp", Port: 1002, Entries: []string{"n1"}}, // 不从 n8 进
		{Name: "c", Owner: "n2", Proto: "udp", Port: 1003, Entries: []string{"n8"}},
		{Name: "d", Owner: "n1", Proto: "tcp", Port: 1004, Disabled: true}, // 停用的也保留端口
	}}
	changed, full := AssignTunnelPorts(&d, c)
	got := map[string]int{}
	for _, s := range d.Services {
		got[s.Name] = s.TunnelPorts["n8"]
	}
	if !changed || len(full) > 0 || got["a"] != 20002 || got["b"] != 0 || got["c"] != 20003 || got["d"] != 20004 {
		t.Fatalf("分配结果 %v（changed=%v full=%v）", got, changed, full)
	}
	if err := Validate(d, c); err != nil {
		t.Fatal(err)
	}
	if changed, _ := AssignTunnelPorts(&d, c); changed {
		t.Error("再分一次不应该有变化")
	}

	// 删掉 a、加 e：e 拿到空出来的最小端口，其余不动；原来那份服务表里的 map 不受影响
	d2 := Doc{Revision: 2, Services: append(slices.Clone(d.Services[1:]), Service{Name: "e", Owner: "n2", Proto: "tcp", Port: 1005})}
	AssignTunnelPorts(&d2, c)
	if d2.Services[1].TunnelPorts["n8"] != 20003 || d2.Services[3].TunnelPorts["n8"] != 20002 {
		t.Errorf("删一个加一个后：c=%d e=%d", d2.Services[1].TunnelPorts["n8"], d2.Services[3].TunnelPorts["n8"])
	}
	d2.Services[1].Entries = []string{"n1"} // c 不再从 n8 进：端口收回
	AssignTunnelPorts(&d2, c)
	if d2.Services[1].TunnelPorts != nil {
		t.Errorf("c 不从 n8 进了，端口应该收回：%v", d2.Services[1].TunnelPorts)
	}
	if d.Services[2].TunnelPorts["n8"] != 20003 {
		t.Error("改 d2 影响到了 d 里共用的 map")
	}

	// 端口用完：4 个服务端口，第 5 个分不到
	var many Doc
	for i := range 5 {
		many.Services = append(many.Services, Service{Name: string(rune('a' + i)), Owner: "n1", Proto: "tcp", Port: 2000 + i})
	}
	if _, full := AssignTunnelPorts(&many, c); len(full) != 1 || full[0] != "e" {
		t.Errorf("端口用完时 full = %v", full)
	}

	// 管理端提交的表里没带专线端口（比如旧版 TUI）：沿用原来的
	sent := Doc{Revision: 3, Services: []Service{{Name: "c", Owner: "n2", Proto: "udp", Port: 1003, Entries: []string{"n8"}},
		{Name: "a", Owner: "n1", Proto: "tcp", Port: 1001}}}
	CarryTunnelPorts(&sent, d)
	AssignTunnelPorts(&sent, c)
	if sent.Services[0].TunnelPorts["n8"] != 20003 || sent.Services[1].TunnelPorts["n8"] != 20002 {
		t.Errorf("没沿用原来的专线端口：%v %v", sent.Services[0].TunnelPorts, sent.Services[1].TunnelPorts)
	}

	bad := map[string]Service{
		"专线入口当所在节点": {Name: "x", Owner: "n8", Proto: "tcp", Port: 80},
		"专线端口超出范围":  {Name: "x", Owner: "n1", Proto: "tcp", Port: 80, TunnelPorts: map[string]int{"n8": 20006}},
		"占了探测端口":    {Name: "x", Owner: "n1", Proto: "tcp", Port: 80, TunnelPorts: map[string]int{"n8": 20001}},
		"专线端口重复":    {Name: "x", Owner: "n1", Proto: "tcp", Port: 80, TunnelPorts: map[string]int{"n8": 20002}},
		"不是专线入口":    {Name: "x", Owner: "n1", Proto: "tcp", Port: 80, TunnelPorts: map[string]int{"n2": 20009}},
	}
	for what, s := range bad {
		if err := Validate(Doc{Services: append(slices.Clone(d.Services), s)}, c); err == nil {
			t.Errorf("%s：应该报错", what)
		}
	}
}
