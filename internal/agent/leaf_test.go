package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/api"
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

func TestLeafAPIAddr(t *testing.T) {
	cases := []struct{ self, node, addr, as string }{
		{"n8", "n7", "198.51.100.10:20001", ""},
		{"n8", "n1", "198.51.100.10:20001", "n1"},
		{"n8", "n8", "127.0.0.1:7780", ""},
		{"n1", "n8", "203.0.113.7:7780", "n8"},
		{"n1", "n7", "203.0.113.7:7780", ""},
		{"n7", "n8", "127.0.0.1:7780", "n8"},
	}
	for _, k := range cases {
		c := leafCfg(k.self)
		if a, as := api.Addr(c, *c.Node(k.node)); a != k.addr || as != k.as {
			t.Errorf("%s 访问 %s：%s as=%q，应该是 %s as=%q", k.self, k.node, a, as, k.addr, k.as)
		}
	}
	// 专线入口只和上游同步；骨干节点不和专线入口同步
	n8 := &Agent{cfg: leafCfg("n8")}
	if pc := n8.peerClients(); len(pc) != 1 || pc["n7"] == nil {
		t.Errorf("n8 的同步对象：%v", pc)
	}
	n1 := &Agent{cfg: leafCfg("n1")}
	if pc := n1.peerClients(); len(pc) != 2 || pc["n8"] != nil {
		t.Errorf("n1 的同步对象：%v", pc)
	}
}

func TestLeafProbeAndProxy(t *testing.T) {
	c := leafCfg("n7")
	up := &Agent{cfg: c, addrs: leafAddrs(c)}
	for ip, want := range map[string]bool{"203.0.113.20": true, "203.0.113.1": true, "198.51.100.8": false, "192.0.2.1": false} {
		if up.probeAllowed(netip.MustParseAddr(ip)) != want {
			t.Errorf("n7 回不回 %s 的探测：应该 %v", ip, want)
		}
	}
	lc := leafCfg("n8")
	leaf := &Agent{cfg: lc, addrs: leafAddrs(lc), doc: services.Doc{Services: leafSvcs()}}
	leaf.doc.Services = append(leaf.doc.Services, services.Service{Name: "pp2", Owner: "n2", Proto: "tcp", Port: 8444, ProxyProtocol: true})
	if name, ap, err := leaf.proxyUpstream(8443); err != nil || name != "web" || ap.String() != "198.51.100.10:20003" {
		t.Errorf("n8 上 PROXY 服务的下一跳：%s %s %v", name, ap, err)
	}
	if _, _, err := leaf.proxyUpstream(8444); err == nil {
		t.Error("还没分到专线端口的 PROXY 服务应该报错")
	}
}

func TestLeafStateRelay(t *testing.T) {
	c := leafCfg("n7")
	c.StateDir = t.TempDir()
	a := &Agent{cfg: c, addrs: leafAddrs(c)}
	srv := httptest.NewServer(a.apiHandler())
	defer srv.Close()
	cl := func(as string) *api.Client {
		return &api.Client{Node: "x", Base: srv.URL, As: as, Token: c.Token, HTTP: srv.Client()}
	}
	ctx := context.Background()

	if err := cl("").PutLeafState(ctx, api.State{Node: "n1"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("n1 不是专线入口，交状态应该被拒：%v", err)
	}
	if _, err := cl("n8").State(ctx); err == nil {
		t.Error("n8 还没交过状态，应该报错")
	}
	if err := cl("").PutLeafState(ctx, api.State{Node: "n8", Revision: 42}); err != nil {
		t.Fatal(err)
	}
	if st, err := cl("n8").State(ctx); err != nil || st.Node != "n8" || st.Revision != 42 {
		t.Errorf("经 n7 取 n8 的状态：%+v %v", st, err)
	}
	if st, err := cl("").State(ctx); err != nil || st.Node != "n7" {
		t.Errorf("n7 自己的状态：%+v %v", st, err)
	}
	a.mu.Lock()
	ls := a.leafState["n8"]
	ls.at = time.Now().Add(-time.Minute)
	a.leafState["n8"] = ls
	a.mu.Unlock()
	if _, err := cl("n8").State(ctx); err == nil || !strings.Contains(err.Error(), "30 秒") {
		t.Errorf("状态过期应该报错：%v", err)
	}

	// 管理端提交的服务表（不带专线端口）：收到的节点补齐专线端口
	d := services.Doc{Revision: 5, Services: []services.Service{{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565}}}
	out, err := cl("").PutServices(ctx, d, "")
	if err != nil || out.Services[0].TunnelPorts["n8"] != 20002 {
		t.Fatalf("提交后应该分到专线端口：%+v %v", out, err)
	}
	// 再提交一版（旧版 TUI 不带这个字段）：沿用
	d.Revision, d.Services[0].Port = 6, 25566
	if out, err = cl("").PutServices(ctx, d, ""); err != nil || out.Services[0].TunnelPorts["n8"] != 20002 {
		t.Fatalf("改服务后应该沿用专线端口：%+v %v", out, err)
	}
	if _, err := http.Get(srv.URL + "/v1/state?node=n8"); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureTunnelPorts(t *testing.T) {
	c := leafCfg("n7")
	c.StateDir = t.TempDir()
	a := &Agent{cfg: c, doc: services.Doc{Revision: 7, Services: []services.Service{{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565}}}}
	c.Node("n1").Public, c.Node("n2").Public = "127.0.0.2", "127.0.0.3" // 推送立即失败，不用等超时
	a.ensureTunnelPorts(context.Background())
	if a.doc.Revision <= 7 || a.doc.Services[0].TunnelPorts["n8"] != 20002 {
		t.Fatalf("上游应该补齐专线端口并升版本：%+v", a.doc)
	}
	rev := a.doc.Revision
	a.ensureTunnelPorts(context.Background())
	if a.doc.Revision != rev {
		t.Error("没有缺的就不该升版本")
	}
}
