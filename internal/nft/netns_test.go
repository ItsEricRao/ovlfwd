package nft

import (
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

// 生成的整张表能被 nft 实际加载（同样只在 unshare -rn 里跑）
func TestRenderLoadsNetns(t *testing.T) {
	if os.Getenv("OVL_NETNS_TEST") != "1" {
		t.Skip("只在 unshare -rn 里跑")
	}
	svcs := []services.Service{
		{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565, Target: "192.168.1.4:25565", ProxyProtocol: true},
		{Name: "web", Owner: "n1", Proto: "tcp", Port: 8443, ProxyProtocol: true, Entries: []string{"n2"}},
		{Name: "bt", Owner: "n4", Proto: "tcp+udp", Port: 6881},
	}
	for _, self := range []string{"n1", "n2", "n3", "n4"} {
		c := testCfg(self)
		c.WAN = "lo"
		rs := Render(Input{Cfg: c, Addrs: addrs(c), Services: svcs, NextHop: map[string]string{"n1": "n4"}})
		cmd := exec.Command("nft", "-f", "-")
		cmd.Stdin = strings.NewReader(rs)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s 的规则加载失败：%v %s\n%s", self, err, out, rs)
		}
	}
}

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

func addrs(c *config.Config) map[string]netip.Addr {
	m := map[string]netip.Addr{}
	for _, n := range c.Nodes {
		if a, err := netip.ParseAddr(n.Public); err == nil {
			m[n.Name] = a
		}
	}
	return m
}
