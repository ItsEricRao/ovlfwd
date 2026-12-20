package sched

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/probe"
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

// ---------- 选路 ----------

func feed(r *Route, s config.Sched, vals map[string]float64, n int, now *time.Time) []string {
	var msgs []string
	for range n {
		for _, p := range r.Paths {
			p.Add(vals[p.Via], s)
		}
		*now = now.Add(time.Second)
		if m, _ := r.Tick(*now, s); m != "" {
			msgs = append(msgs, m)
		}
	}
	return msgs
}

func TestRouteSwitching(t *testing.T) {
	c := testCfg("n4")
	s := c.Sched
	r := &Route{Dest: "n1", Paths: []*probe.Path{{Dest: "n1"}, {Dest: "n1", Via: "n2"}}}
	now := time.Unix(1000, 0)
	nan := math.NaN()

	// 启动：数据不够时保持直连
	if m, _ := r.Tick(now, s); m != "" || r.Current != "" {
		t.Fatalf("启动时应保持直连，得到 %q %q", r.Current, m)
	}
	// 直连 140、经 n2 100：快 40 ms > max(10, 14)，持续 hold 秒后切（启动时没有 min_dwell 限制）
	msgs := feed(r, s, map[string]float64{"": 140, "n2": 100}, s.HoldS+3, &now)
	if r.Current != "n2" || len(msgs) != 1 {
		t.Fatalf("应切到经 n2，得到 %q，消息 %v", r.Current, msgs)
	}
	// 只差 5 ms：不切回
	feed(r, s, map[string]float64{"": 140, "n2": 145}, 40, &now)
	if r.Current != "n2" {
		t.Fatalf("差 5 ms 不应切换，得到 %q", r.Current)
	}
	// 经 n2 黑洞：连续 down_after 次丢失后立刻切直连
	msgs = feed(r, s, map[string]float64{"": 140, "n2": nan}, s.DownAfter, &now)
	if r.Current != "" || len(msgs) != 1 || !strings.Contains(msgs[0], "不通") {
		t.Fatalf("黑洞后应立刻切直连，得到 %q %v", r.Current, msgs)
	}
	// 经 n2 恢复且更快：min_dwell 内不切
	feed(r, s, map[string]float64{"": 140, "n2": 100}, s.MinDwellS-5, &now)
	if r.Current != "" {
		t.Fatalf("min_dwell 内不应切换，得到 %q", r.Current)
	}
	feed(r, s, map[string]float64{"": 140, "n2": 100}, 10, &now)
	if r.Current != "n2" {
		t.Fatalf("min_dwell 过后应切回经 n2，得到 %q", r.Current)
	}
	// 全部不通：保持
	msgs = feed(r, s, map[string]float64{"": nan, "n2": nan}, 5, &now)
	if r.Current != "n2" || len(msgs) != 1 || !strings.Contains(msgs[0], "保持") {
		t.Fatalf("全部不通应保持原样并只报一次，得到 %q %v", r.Current, msgs)
	}
	// 丢包惩罚：经 n2 100 ms 但丢 30%，直连 140 无丢包 → 切直连
	r2 := &Route{Dest: "n1", Paths: []*probe.Path{{Dest: "n1"}, {Dest: "n1", Via: "n2"}}, Current: "n2"}
	for i := range 10 {
		v := 100.0
		if i%3 == 0 {
			v = nan
		}
		r2.Paths[0].Add(140, s)
		r2.Paths[1].Add(v, s)
	}
	now = now.Add(time.Hour)
	for range s.HoldS + 2 {
		now = now.Add(time.Second)
		r2.Tick(now, s)
	}
	if r2.Current != "" {
		t.Fatalf("丢包 30%% 的路径应被换掉，得到 %q", r2.Current)
	}
	// 丢 80% 但最后 3 次不全丢：窗口满了成功不到 3 次，也要算不通、立刻切走
	r3 := &Route{Dest: "n1", Paths: []*probe.Path{{Dest: "n1"}, {Dest: "n1", Via: "n2"}}, Current: "n2"}
	for _, v := range []float64{nan, nan, nan, nan, 100, nan, nan, nan, 100, nan} {
		r3.Paths[0].Add(140, s)
		r3.Paths[1].Add(v, s)
	}
	if m, _ := r3.Tick(now.Add(time.Hour), s); r3.Current != "" || !strings.Contains(m, "不通") {
		t.Fatalf("丢 80%% 的路径应算不通并立刻切走，得到 %q %q", r3.Current, m)
	}
}

// 实测的 n2→n4：直连 161（各连接 151–168）、经 n3 149。快 12 ms：超过 max(10, 5%×161)，应切；
// 只快 8 ms 时不够 10 ms 的底线，不切。
func TestRouteMarginRealistic(t *testing.T) {
	s := testCfg("n2").Sched
	now := time.Unix(1000, 0)
	r := &Route{Dest: "n4", Paths: []*probe.Path{{Dest: "n4"}, {Dest: "n4", Via: "n3"}}}
	feed(r, s, map[string]float64{"": 161, "n3": 153}, 120, &now)
	if r.Current != "" {
		t.Fatalf("只快 8 ms 不应切，得到 %q", r.Current)
	}
	msgs := feed(r, s, map[string]float64{"": 161, "n3": 149}, 120, &now)
	if r.Current != "n3" || len(msgs) != 1 {
		t.Fatalf("快 12 ms 应切到经 n3，得到 %q %v", r.Current, msgs)
	}
	// 切过去以后，直连要比经 n3 快 10 ms 以上才切回：直连回落到 145 不切
	feed(r, s, map[string]float64{"": 145, "n3": 149}, 120, &now)
	if r.Current != "n3" {
		t.Fatalf("直连只快 4 ms 不应切回，得到 %q", r.Current)
	}
}
