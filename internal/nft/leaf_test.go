package nft

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/services"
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

func leafAddrs(c *config.Config) map[string]netip.Addr {
	m, errs := config.ResolvePublic(context.Background(), c.Nodes, nil)
	if len(errs) > 0 {
		panic(errs)
	}
	return m
}

func leafSvcs() []services.Service {
	return []services.Service{
		{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565, TunnelPorts: map[string]int{"n8": 20002}},
		{Name: "web", Owner: "n1", Proto: "tcp", Port: 8443, ProxyProtocol: true, TunnelPorts: map[string]int{"n8": 20003}},
		{Name: "voice", Owner: "n7", Proto: "tcp+udp", Port: 9987, Target: "192.168.1.4:9988", TunnelPorts: map[string]int{"n8": 20004}},
		{Name: "local", Owner: "n7", Proto: "udp", Port: 7000, TunnelPorts: map[string]int{"n8": 20005}},
		{Name: "melonly", Owner: "n1", Proto: "udp", Port: 7001, Entries: []string{"n1"}},
		{Name: "pending", Owner: "n2", Proto: "tcp", Port: 7002},
	}
}

func hasLines(t *testing.T, rs string, want, notWant []string) {
	t.Helper()
	for _, l := range want {
		if !strings.Contains(rs, l) {
			t.Errorf("缺少规则：%s", l)
		}
	}
	for _, l := range notWant {
		if strings.Contains(rs, l) {
			t.Errorf("不该有：%s", l)
		}
	}
	if t.Failed() {
		t.Log("\n" + rs)
	}
}

func TestRenderLeafEntry(t *testing.T) {
	c := leafCfg("n8")
	rs := Render(Input{Cfg: c, Addrs: leafAddrs(c), Services: leafSvcs(), NextHop: map[string]string{}})
	hasLines(t, rs, []string{
		"tcp dport 25565 ct mark set 0x6f766c66 dnat to 198.51.100.10:20002",
		"tcp dport 8443 ct mark set 0x6f766c66 redirect to :7781",
		"tcp dport 9987 ct mark set 0x6f766c66 dnat to 198.51.100.10:20004",
		"udp dport 9987 ct mark set 0x6f766c66 dnat to 198.51.100.10:20004",
		"udp dport 7000 ct mark set 0x6f766c66 dnat to 198.51.100.10:20005",
		"pending：n2 tcp 7002：还没分到专线端口",
		"ct mark 0x6f766c66 ct status dnat ip daddr 198.51.100.10 masquerade",
	}, []string{"7001", "@peers", "dport 7708"})
}

func TestRenderLeafUpstream(t *testing.T) {
	c := leafCfg("n7")
	rs := Render(Input{Cfg: c, Addrs: leafAddrs(c), Services: leafSvcs(), NextHop: map[string]string{"n1": "n2"}})
	x := "ip saddr 203.0.113.20 "
	hasLines(t, rs, []string{
		x + "udp dport 20001 ct mark set 0x6f766c66 redirect to :7777",
		x + "tcp dport 20001 ct mark set 0x6f766c66 redirect to :7780",
		x + "tcp dport 20002 ct mark set 0x6f766c66 dnat to 203.0.113.2:25565", // 本机到 n1 经 n2
		x + "tcp dport 20003 ct mark set 0x6f766c66 dnat to 203.0.113.2:8443",  // PROXY 头 n8 已经写好
		x + "tcp dport 20004 ct mark set 0x6f766c66 dnat to 192.168.1.4:9988",
		x + "udp dport 20004 ct mark set 0x6f766c66 dnat to 192.168.1.4:9988",
		x + "udp dport 20005 ct mark set 0x6f766c66 redirect to :7000",
		"ip daddr { 192.168.1.4 } masquerade",
		"elements = { 203.0.113.1, 203.0.113.2 }", // 专线入口不在 peers 里
	}, []string{"198.51.100.8", "dport 7708", x + "tcp dport 20003 ct mark set 0x6f766c66 redirect"})
	// 本机到 n1 直连时
	rs = Render(Input{Cfg: c, Addrs: leafAddrs(c), Services: leafSvcs(), NextHop: map[string]string{}})
	hasLines(t, rs, []string{x + "tcp dport 20002 ct mark set 0x6f766c66 dnat to 203.0.113.1:25565"}, nil)
}

func TestRenderLeafOthers(t *testing.T) {
	c := leafCfg("n1")
	rs := Render(Input{Cfg: c, Addrs: leafAddrs(c), Services: leafSvcs(), NextHop: map[string]string{}})
	hasLines(t, rs, []string{"elements = { 203.0.113.2, 203.0.113.7 }", "dport 7707"},
		[]string{"198.51.100.8", "203.0.113.20", "dport 7708", "20002"})
}
