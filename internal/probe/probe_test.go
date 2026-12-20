package probe

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
)

// 8 个流：6 个在快档 220、2 个在慢档 230（像实测的 n2↔n5 两档）。
func TestPathFlowStats(t *testing.T) {
	s := testCfg("n1").Sched
	if s.Flows != 8 {
		t.Fatalf("默认应 8 个流，得到 %d", s.Flows)
	}
	p := &Path{Dest: "n5", Via: "n2"}
	lane := func(f int) float64 {
		if f >= 6 {
			return 230
		}
		return 220
	}
	for range 3 {
		for f := range 8 {
			p.AddFlow(f, lane(f), s)
		}
	}
	st := p.Stats(s)
	if st.State != "up" || st.Median != 220 || st.Min != 220 || st.Max != 230 || st.Flows != 8 || st.Loss != 0 {
		t.Fatalf("统计不对：%+v", st)
	}

	// 某个流偶尔一次尖峰：中位数不动，最慢值跟着变
	p.AddFlow(0, 500, s)
	if st = p.Stats(s); st.Median != 220 || st.Max != 500 {
		t.Fatalf("单个流的尖峰不应影响中位数：%+v", st)
	}
	p.AddFlow(1, 220, s)

	// 整条线路一起变慢 220 → 320：流 0–4 换到新值（5 次探测）后中位数就跟上
	for f := range 4 {
		p.AddFlow(f, 320, s)
	}
	if st = p.Stats(s); st.Median >= 320 {
		t.Fatalf("只有 4/8 个流变慢时中位数还不该到 320：%+v", st)
	}
	p.AddFlow(4, 320, s)
	if st = p.Stats(s); st.Median != 320 {
		t.Fatalf("5/8 个流变慢后中位数应为 320：%+v", st)
	}

	// 一个流一直丢包：丢包率按最近 Window 次算；它的旧读数留够 2 轮（16 次）后不再参与
	q := &Path{Dest: "n5"}
	nan := math.NaN()
	for i := range 32 {
		f := i % 8
		v := lane(f)
		if f == 7 && i >= 8 {
			v = nan
		}
		q.AddFlow(f, v, s)
	}
	st = q.Stats(s)
	if st.Flows != 7 || st.Max != 230 || math.Abs(st.Loss-0.2) > 1e-9 { // 最近 10 次里流 7 出现两次
		t.Fatalf("一直丢包的流应被剔除、丢包率 20%%：%+v", st)
	}
}

// 真实 socket：探测确实轮流用了 Flows 个不同的源端口，回包按流记账。
func TestProbeUsesFlows(t *testing.T) {
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	var mu sync.Mutex
	ports := map[uint16]int{}
	go func() {
		buf := make([]byte, 64)
		for {
			n, from, err := srv.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			if n == probeLen && [4]byte(buf[:4]) == probeMagic && binary.BigEndian.Uint64(buf[4:]) > 0 {
				mu.Lock()
				ports[from.Port()]++
				mu.Unlock()
				srv.WriteToUDPAddrPort(buf[:n], from)
			}
		}
	}()
	s := testCfg("n1").Sched
	s.IntervalMs, s.TimeoutMs, s.Flows = 10, 200, 4
	p := &Path{Dest: "x"}
	p.SetAddr(netip.MustParseAddrPort(srv.LocalAddr().String()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx, s); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for p.Stats(s).Flows < 4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	st := p.Stats(s)
	mu.Lock()
	defer mu.Unlock()
	if len(ports) != 4 || st.Flows != 4 || st.State != "up" {
		t.Fatalf("应看到 4 个源端口、4 个流有读数：端口 %v，统计 %+v", ports, st)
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
