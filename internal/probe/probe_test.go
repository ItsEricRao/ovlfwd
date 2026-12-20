package probe

import (
	"context"
	"math"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
)

// 两档线路（像实测的 n2↔n5：约 3/4 的连接 220、1/4 的连接 230），每次探测是一个随机连接。
func TestPathEstimate(t *testing.T) {
	s := testCfg("n1").Sched
	if s.Flows != 32 {
		t.Fatalf("默认应按最近 32 次算，得到 %d", s.Flows)
	}
	r := rand.New(rand.NewPCG(1, 2))
	lane := func() float64 {
		if r.IntN(4) == 0 {
			return 230
		}
		return 220
	}
	p := &Path{Dest: "n5", Via: "n2"}
	var lo, hi float64 = 999, 0
	for i := range 600 { // 10 分钟：估计值要一直稳定，不在两档之间跳
		p.Add(lane(), s)
		if i >= s.Flows {
			m := p.Stats(s).Median
			lo, hi = min(lo, m), max(hi, m)
		}
	}
	if lo < 220 || hi > 226 { // 只在快档一侧小幅浮动，不会像中位数那样跳到 230 那一档
		t.Fatalf("两档线路的估计值应稳定在 220–226，实际在 %.1f–%.1f 之间", lo, hi)
	}
	st := p.Stats(s)
	if st.State != "up" || st.Lo != 220 || st.Hi != 230 || st.Flows != 32 || st.Loss != 0 {
		t.Fatalf("统计不对：%+v", st)
	}

	// 偶尔一次尖峰：被截掉，估计值几乎不动
	before := p.Stats(s).Median
	p.Add(900, s)
	if d := p.Stats(s).Median - before; math.Abs(d) > 1 {
		t.Fatalf("单次尖峰不应明显影响估计值，变化 %.1f", d)
	}

	// 整条线路一起变慢 +100 ms：10 次探测后估计值已经上去一截，32 次后完全跟上
	q := &Path{Dest: "n5"}
	for range 32 {
		q.Add(220, s)
	}
	for range 10 {
		q.Add(320, s)
	}
	if m := q.Stats(s).Median; m < 240 || m > 260 {
		t.Fatalf("变慢 10 次后估计值应在 240–260，得到 %.1f", m)
	}
	for range 22 {
		q.Add(320, s)
	}
	if m := q.Stats(s).Median; m != 320 {
		t.Fatalf("变慢 32 次后估计值应为 320，得到 %.1f", m)
	}

	// 丢包率、不通仍按最近 10 次算
	nan := math.NaN()
	for range 3 {
		q.Add(nan, s)
	}
	if st := q.Stats(s); st.State != "down" || math.Abs(st.Loss-0.3) > 1e-9 || st.Median != 320 {
		t.Fatalf("连丢 3 次应算不通、丢包 30%%，估计值不受丢包影响：%+v", st)
	}
}

// 真实 socket：每次探测都换一个新的源端口。
func TestProbeFreshPorts(t *testing.T) {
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
			if n == probeLen && [4]byte(buf[:4]) == probeMagic {
				mu.Lock()
				ports[from.Port()]++
				mu.Unlock()
				srv.WriteToUDPAddrPort(buf[:n], from)
			}
		}
	}()
	s := testCfg("n1").Sched
	s.IntervalMs, s.TimeoutMs = 10, 200
	p := &Path{Dest: "x"}
	p.SetAddr(netip.MustParseAddrPort(srv.LocalAddr().String()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx, s); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for p.Stats(s).Flows < 20 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	st := p.Stats(s)
	mu.Lock()
	defer mu.Unlock()
	if st.Flows < 20 || len(ports) < 18 || st.State != "up" {
		t.Fatalf("20 次探测应用了约 20 个不同源端口：端口 %d 个，统计 %+v", len(ports), st)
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
