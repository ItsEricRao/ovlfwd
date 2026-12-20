package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/services"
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

func addrs(c *config.Config) map[string]netip.Addr {
	m := map[string]netip.Addr{}
	for _, n := range c.Nodes {
		if a, err := netip.ParseAddr(n.Public); err == nil {
			m[n.Name] = a
		}
	}
	return m
}

func TestProxyHeader(t *testing.T) {
	h := proxyV2Header(netip.MustParseAddrPort("198.51.100.7:51234"), netip.MustParseAddrPort("203.0.113.2:25565"))
	want := append([]byte("\r\n\r\n\x00\r\nQUIT\n"), 0x21, 0x11, 0x00, 0x0c,
		198, 51, 100, 7, 203, 0, 113, 2, 0xc8, 0x22, 0x63, 0xdd)
	if !bytes.Equal(h, want) {
		t.Fatalf("PROXY v2 头不对：\n得到 % x\n应为 % x", h, want)
	}
	// IPv4 映射的 IPv6 地址（Go 的 TCPAddr 常给这种）也要写成 IPv4
	h2 := proxyV2Header(netip.MustParseAddrPort("[::ffff:198.51.100.7]:51234"), netip.MustParseAddrPort("203.0.113.2:25565"))
	if !bytes.Equal(h2, want) {
		t.Fatalf("映射地址没有转成 IPv4：% x", h2)
	}
}

func TestProxyUpstream(t *testing.T) {
	c := testCfg("n2")
	a := &Agent{cfg: c, addrs: addrs(c), nextHop: map[string]string{"n1": "n4"}, doc: services.Doc{Services: []services.Service{
		{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565, ProxyProtocol: true},
		{Name: "web", Owner: "n1", Proto: "tcp", Port: 8443, ProxyProtocol: true, Entries: []string{"n4"}},
		{Name: "plain", Owner: "n1", Proto: "tcp", Port: 8080},
	}}}
	if n, up, err := a.proxyUpstream(25565); err != nil || n != "mc" || up.String() != "203.0.113.4:25565" {
		t.Errorf("经 n4 中转时应连 n4：%s %s %v", n, up, err)
	}
	a.nextHop["n1"] = ""
	if _, up, _ := a.proxyUpstream(25565); up.String() != "203.0.113.1:25565" {
		t.Errorf("直连时应连 n1：%s", up)
	}
	if _, _, err := a.proxyUpstream(8443); err == nil {
		t.Error("n2 不是 web 的入口，应该拒绝")
	}
	if _, _, err := a.proxyUpstream(8080); err == nil {
		t.Error("没开 PROXY 的服务不应走用户态转发")
	}
	// 所在节点自己当入口：有目标连目标
	c2 := testCfg("n1")
	a2 := &Agent{cfg: c2, addrs: addrs(c2), doc: services.Doc{Services: []services.Service{
		{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565, Target: "192.168.1.4", ProxyProtocol: true}}}}
	if _, up, _ := a2.proxyUpstream(25565); up.String() != "192.168.1.4:25565" {
		t.Errorf("所在节点应直接连目标：%s", up)
	}
}

// 本机端到端：假后端解析 PROXY 头再回显；前端连接用注入的"原始目的地址"代替 SO_ORIGINAL_DST
func TestProxyForward(t *testing.T) {
	back, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	gotHdr := make(chan []byte, 1)
	go func() {
		c, err := back.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		h := make([]byte, 28)
		if _, err := io.ReadFull(c, h); err != nil {
			return
		}
		gotHdr <- h
		io.Copy(c, c) // 回显
	}()

	c := testCfg("n1")
	a := &Agent{cfg: c, addrs: addrs(c), doc: services.Doc{Services: []services.Service{
		{Name: "mc", Owner: "n1", Proto: "tcp", Port: 25565, Target: back.Addr().String(), ProxyProtocol: true}}}}
	front, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()
	entry := netip.MustParseAddrPort("203.0.113.1:25565")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			fc, err := front.Accept()
			if err != nil {
				return
			}
			go a.serveProxied(ctx, fc.(*net.TCPConn), func(*net.TCPConn) (netip.AddrPort, error) { return entry, nil })
		}
	}()

	cl, err := net.Dial("tcp4", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cl.SetDeadline(time.Now().Add(5 * time.Second))
	msg := bytes.Repeat([]byte("ping-"), 20000) // 100 KB，确认 splice 转发完整
	go cl.Write(msg)
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(cl, got); err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("回显不完整：%v", err)
	}
	h := <-gotHdr
	clAddr := netip.MustParseAddrPort(cl.LocalAddr().String())
	if !bytes.Equal(h[:12], ppSig) || h[12] != 0x21 || h[13] != 0x11 {
		t.Fatalf("后端收到的不是 PROXY v2 头：% x", h)
	}
	if src := netip.AddrFrom4([4]byte(h[16:20])); src != clAddr.Addr() || binary.BigEndian.Uint16(h[24:26]) != clAddr.Port() {
		t.Errorf("头里的用户地址 %s:%d，应为 %s", src, binary.BigEndian.Uint16(h[24:26]), clAddr)
	}
	if dst := netip.AddrFrom4([4]byte(h[20:24])); dst != entry.Addr() || binary.BigEndian.Uint16(h[26:28]) != 25565 {
		t.Errorf("头里的入口地址 %s，应为 %s", dst, entry)
	}
	if n := a.State().Proxy["mc"]; n != 1 {
		t.Errorf("转发中连接数应为 1，得到 %d", n)
	}
	cl.Close()
	deadline := time.Now().Add(3 * time.Second)
	for a.State().Proxy["mc"] != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := a.State().Proxy["mc"]; n != 0 {
		t.Errorf("用户断开后连接数应归零，得到 %d", n)
	}

	// 直接连 ProxyPort（没有经过重定向）的一律断开，不连后端
	p1, p2 := tcpPair(t)
	defer p1.Close()
	done := make(chan struct{})
	go func() {
		a.serveProxied(ctx, p2, func(*net.TCPConn) (netip.AddrPort, error) {
			return netip.AddrPortFrom(entry.Addr(), uint16(c.ProxyPort)), nil
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("直接连 ProxyPort 的连接应立即断开")
	}
}

func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c1, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	return c1.(*net.TCPConn), c2.(*net.TCPConn)
}
