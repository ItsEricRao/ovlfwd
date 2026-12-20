package nft

import (
	"strings"
	"testing"

	"github.com/ItsEricRao/ovlfwd/internal/services"
)

// ---------- 规则 ----------

func TestRenderRoles(t *testing.T) {
	svcs := []services.Service{
		{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565, Target: "192.168.1.20:25565"},
		{Name: "voice", Owner: "n1", Proto: "tcp+udp", Port: 9987, Entries: []string{"n2"}},
		{Name: "off", Owner: "n1", Proto: "tcp", Port: 8080, Disabled: true},
	}
	// n1：所在节点
	c := testCfg("n1")
	rs := Render(Input{Cfg: c, Addrs: addrs(c), Services: svcs, NextHop: map[string]string{}})
	for _, want := range []string{
		`iifname != "eth0" return`,
		"tcp dport 25565 ct mark set 0x6f766c66 dnat to 192.168.1.20:25565",
		"tcp dport 9987 ct mark set 0x6f766c66\n",
		"udp dport 9987 ct mark set 0x6f766c66\n",
		"ct status dnat ip daddr { 192.168.1.20 } masquerade",
		"ip saddr @peers udp dport 7702 ct mark set 0x6f766c66 dnat to 203.0.113.2:7777",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("n1 规则缺少 %q\n%s", want, rs)
		}
	}
	if strings.Contains(rs, "8080") && strings.Contains(rs, "dport 8080") {
		t.Errorf("停用的服务不应有规则")
	}
	if strings.Contains(rs, "to_n1") {
		t.Errorf("所在节点不应有到自己的下一跳链")
	}

	// n2：入口，经 n4 中转
	c = testCfg("n2")
	rs = Render(Input{Cfg: c, Addrs: addrs(c), Services: svcs, NextHop: map[string]string{"n1": "n4"}})
	for _, want := range []string{
		"chain to_n1 {\n\t\t# 经 n4\n\t\tdnat to 203.0.113.4\n",
		"ip saddr @peers tcp dport 25565 ct mark set 0x6f766c66 dnat to 203.0.113.1",
		"tcp dport 25565 ct mark set 0x6f766c66 jump to_n1",
		"udp dport 9987 ct mark set 0x6f766c66 jump to_n1",
		"ct mark 0x6f766c66 ct status dnat ip daddr @peers masquerade",
		"elements = { 203.0.113.1, 203.0.113.3, 203.0.113.4 }",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("n2 规则缺少 %q\n%s", want, rs)
		}
	}
	// 中转规则必须在入口规则之前（其他节点转来的直接给所在节点，不再绕）
	if strings.Index(rs, "ip saddr @peers tcp dport 25565") > strings.Index(rs, "tcp dport 25565 ct mark set 0x6f766c66 jump") {
		t.Errorf("中转规则应排在入口规则前面")
	}

	// n3：不当中转，只当 mc 的入口；voice 不以 n3 为入口
	c = testCfg("n3")
	rs = Render(Input{Cfg: c, Addrs: addrs(c), Services: svcs, NextHop: map[string]string{}})
	if strings.Contains(rs, "ip saddr @peers tcp dport 25565") || strings.Contains(rs, "dport 7701") {
		t.Errorf("n3 不当中转，不应有中转规则\n%s", rs)
	}
	if !strings.Contains(rs, "tcp dport 25565 ct mark set 0x6f766c66 jump to_n1") || strings.Contains(rs, "dport 9987") {
		t.Errorf("n3 应只当 mc 的入口\n%s", rs)
	}
	if !strings.Contains(rs, "ip saddr @peers udp dport 7777 ct mark set 0x6f766c66") {
		t.Errorf("回显端口应只对其他节点放行")
	}
	if !strings.Contains(rs, "ip saddr @peers tcp dport 7780 ct mark set 0x6f766c66\n") {
		t.Errorf("API 端口应只对其他节点放行")
	}
}

func TestRenderProxy(t *testing.T) {
	mc := services.Service{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565, Target: "192.168.1.4:25565", ProxyProtocol: true}
	local := services.Service{Name: "web", Owner: "n1", Proto: "tcp", Port: 8443, ProxyProtocol: true, Entries: []string{"n2"}}
	svcs := []services.Service{mc, local}

	// 所在节点 n1：其他节点来的照旧 DNAT/放行，用户来的重定向到 7781
	c := testCfg("n1")
	rs := Render(Input{Cfg: c, Addrs: addrs(c), Services: svcs, NextHop: map[string]string{}})
	for _, want := range []string{
		"ip saddr @peers tcp dport 25565 ct mark set 0x6f766c66 dnat to 192.168.1.4:25565\n",
		"ip saddr != @peers tcp dport 25565 ct mark set 0x6f766c66 redirect to :7781\n",
		"ip saddr @peers tcp dport 8443 ct mark set 0x6f766c66 accept\n",
		"ip saddr != @peers tcp dport 8443 ct mark set 0x6f766c66 redirect to :7781\n",
		"ip daddr { 192.168.1.4 } masquerade",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("n1 缺少规则 %q\n%s", strings.TrimSpace(want), rs)
		}
	}

	// 入口兼中转 n2：中转规则照旧，用户来的重定向，不再 jump 到下一跳链
	c = testCfg("n2")
	rs = Render(Input{Cfg: c, Addrs: addrs(c), Services: svcs, NextHop: map[string]string{"n1": "n4"}})
	for _, want := range []string{
		"ip saddr @peers tcp dport 25565 ct mark set 0x6f766c66 dnat to 203.0.113.1\n",
		"ip saddr != @peers tcp dport 25565 ct mark set 0x6f766c66 redirect to :7781\n",
		"ip saddr != @peers tcp dport 8443 ct mark set 0x6f766c66 redirect to :7781\n",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("n2 缺少规则 %q\n%s", strings.TrimSpace(want), rs)
		}
	}
	if strings.Contains(rs, "dport 25565 ct mark set 0x6f766c66 jump") {
		t.Errorf("PROXY 服务不应再用 nftables 转发用户连接\n%s", rs)
	}

	// n4：web 的入口只有 n2，n4 只当中转，不重定向
	c = testCfg("n4")
	rs = Render(Input{Cfg: c, Addrs: addrs(c), Services: svcs, NextHop: map[string]string{}})
	if strings.Contains(rs, "dport 8443 ct mark set 0x6f766c66 redirect") {
		t.Errorf("n4 不是 web 的入口，不应重定向\n%s", rs)
	}
	if !strings.Contains(rs, "ip saddr @peers tcp dport 8443 ct mark set 0x6f766c66 dnat to 203.0.113.1\n") {
		t.Errorf("n4 仍应给 web 当中转\n%s", rs)
	}
}
