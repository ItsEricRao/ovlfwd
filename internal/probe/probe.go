package probe

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
)

// 探测包：魔数 4 字节 + 序号 8 字节 + 发送时刻 8 字节。
var probeMagic = [4]byte{'O', 'V', 'L', 'P'}

const probeLen = 20

// RunResponder 是 UDP 回显：只回复 allowed 允许的来源（其他节点、或经中转后伪装成中转节点的地址）。
func RunResponder(ctx context.Context, port int, allowed func(netip.Addr) bool, logf func(string, ...any)) {
	for ctx.Err() == nil {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: port})
		if err != nil {
			logf("回显端口 %d 监听失败：%v，5 秒后重试", port, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		go func() { <-ctx.Done(); conn.Close() }()
		buf := make([]byte, 64)
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				conn.Close()
				break
			}
			if n == probeLen && [4]byte(buf[:4]) == probeMagic && allowed(from.Addr().Unmap()) {
				conn.WriteToUDPAddrPort(buf[:n], from)
			}
		}
	}
}

// Path 是到某个目的节点的一条候选路径：直连，或经一个中转节点。
type Path struct {
	Dest string
	Via  string // 空表示直连

	mu      sync.Mutex
	addr    netip.AddrPort // 探测发往的地址：直连是目的节点的回显端口，中转是中转节点的 RelayBase+ID
	samples []sample       // 最近的探测，旧的在前
	last    float64
	nAdd    int // 只给测试用：Add 轮流分配的流
}

// sample 是一次探测的结果。flow 是用的第几个源端口。
//
// 运营商按五元组把流量分到不同线路（ECMP），同一对节点、不同源端口的延迟可以差几十毫秒，
// 而同一个源端口很稳定（实测 n1↔n5 263–308 ms）。所以每条路径用 Flows 个源端口轮流探测，
// 取各个端口最近一次读数的中位数，代表一个普通连接会遇到的延迟。
type sample struct {
	flow int
	v    float64 // 毫秒；NaN 表示丢失
}

func (p *Path) Label() string {
	if p.Via == "" {
		return "直连"
	}
	return "经 " + p.Via
}

func (p *Path) SetAddr(a netip.AddrPort) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a != p.addr {
		p.addr = a
		p.samples = nil // 地址变了，旧数据作废
	}
}

func (p *Path) Addr() netip.AddrPort {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.addr
}

// keep 是要留多少次探测：丢包按最近 Window 次算，各流的读数要能覆盖每个流至少两轮。
func keep(s config.Sched) int { return max(s.Window, 2*s.Flows) }

func (p *Path) add(flow int, v float64, s config.Sched) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.samples = append(p.samples, sample{flow, v})
	if k := keep(s); len(p.samples) > k {
		p.samples = p.samples[len(p.samples)-k:]
	}
	p.last = v
}

// Add 只给测试用：依次轮流用 Flows 个流。
func (p *Path) Add(v float64, s config.Sched) {
	p.mu.Lock()
	f := p.nAdd % max(1, s.Flows)
	p.nAdd++
	p.mu.Unlock()
	p.add(f, v, s)
}

// AddFlow 只给测试用。
func (p *Path) AddFlow(flow int, v float64, s config.Sched) { p.add(flow, v, s) }

// Run 每 interval 发一个探测包，等 timeout；超时记一次丢失。每次轮流换一个源端口（流）。
func (p *Path) Run(ctx context.Context, s config.Sched) {
	interval := time.Duration(s.IntervalMs) * time.Millisecond
	timeout := time.Duration(s.TimeoutMs) * time.Millisecond
	var conns []*net.UDPConn
	for range max(1, s.Flows) {
		if c, err := net.ListenUDP("udp4", nil); err == nil { // 每个 socket 一个系统分配的源端口
			conns = append(conns, c)
		}
	}
	if len(conns) == 0 {
		return
	}
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	go func() {
		<-ctx.Done()
		for _, c := range conns {
			c.Close()
		}
	}()
	start := time.Now()
	buf := make([]byte, 64)
	pkt := make([]byte, probeLen)
	copy(pkt, probeMagic[:])
	var seq uint64
	tk := time.NewTicker(interval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		addr := p.Addr()
		if !addr.IsValid() {
			continue
		}
		seq++
		flow := int((seq - 1) % uint64(len(conns)))
		conn := conns[flow]
		binary.BigEndian.PutUint64(pkt[4:], seq)
		binary.BigEndian.PutUint64(pkt[12:], uint64(time.Since(start)))
		if _, err := conn.WriteToUDPAddrPort(pkt, addr); err != nil {
			p.add(flow, math.NaN(), s)
			continue
		}
		deadline := time.Now().Add(timeout)
		conn.SetReadDeadline(deadline)
		got := false
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				break // 超时或关闭
			}
			if n != probeLen || [4]byte(buf[:4]) != probeMagic || from.Addr().Unmap() != addr.Addr() || from.Port() != addr.Port() {
				continue
			}
			if binary.BigEndian.Uint64(buf[4:]) != seq {
				continue // 上一次超时后迟到的回包
			}
			sent := time.Duration(binary.BigEndian.Uint64(buf[12:]))
			p.add(flow, float64(time.Since(start)-sent)/1e6, s)
			got = true
			break
		}
		if !got && ctx.Err() == nil {
			p.add(flow, math.NaN(), s)
		}
	}
}

// Stats 是一条路径的当前状态。没有数据的字段为 -1。
type Stats struct {
	Via    string  `json:"via"`
	Label  string  `json:"label"`
	State  string  `json:"state"` // up | down | warming
	Median float64 `json:"median"`
	Loss   float64 `json:"loss"`
	Score  float64 `json:"score"`
	Last   float64 `json:"last"`
	N      int     `json:"n"`
	Min    float64 `json:"min"`   // 各流里最快的
	Max    float64 `json:"max"`   // 各流里最慢的
	Flows  int     `json:"flows"` // 有读数的流数
}

func (p *Path) Stats(s config.Sched) Stats {
	p.mu.Lock()
	all := slices.Clone(p.samples)
	last := p.last
	p.mu.Unlock()
	// 每个流最近一次成功的读数（在留下的探测里找）
	latest := map[int]float64{}
	for i := len(all) - 1; i >= 0; i-- {
		if _, ok := latest[all[i].flow]; !ok && !math.IsNaN(all[i].v) {
			latest[all[i].flow] = all[i].v
		}
	}
	// 丢包、不通按最近 Window 次算，和流无关
	var smp []float64
	for _, x := range all[max(0, len(all)-s.Window):] {
		smp = append(smp, x.v)
	}
	st := Stats{Via: p.Via, Label: p.Label(), Median: -1, Score: -1, Last: -1, N: len(smp), Loss: 1, Min: -1, Max: -1}
	if !math.IsNaN(last) && len(smp) > 0 {
		st.Last = last
	}
	var ok []float64
	for _, v := range smp {
		if !math.IsNaN(v) {
			ok = append(ok, v)
		}
	}
	if len(smp) > 0 {
		st.Loss = float64(len(smp)-len(ok)) / float64(len(smp))
	}
	down := len(smp) >= s.DownAfter
	for _, v := range smp[max(0, len(smp)-s.DownAfter):] {
		if !math.IsNaN(v) {
			down = false
		}
	}
	switch {
	case down, len(smp) >= s.Window && len(ok) < 3: // 连续丢包，或者窗口满了还成功不到 3 次
		st.State = "down"
	case len(ok) < 3:
		st.State = "warming"
	default:
		st.State = "up"
	}
	if len(latest) > 0 {
		vs := make([]float64, 0, len(latest))
		for _, v := range latest {
			vs = append(vs, v)
		}
		slices.Sort(vs)
		m := vs[len(vs)/2]
		if len(vs)%2 == 0 {
			m = (vs[len(vs)/2-1] + vs[len(vs)/2]) / 2
		}
		st.Median, st.Min, st.Max, st.Flows = m, vs[0], vs[len(vs)-1], len(vs)
		if st.State == "up" {
			st.Score = m + s.LossPenaltyMs*st.Loss
		}
	}
	return st
}
