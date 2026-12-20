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
	samples []float64      // 毫秒；NaN 表示丢失。旧的在前
	last    float64
}

// 运营商按五元组把流量分到不同线路（ECMP），同一对节点、不同源端口的延迟可以差几十毫秒，
// 同一个源端口却很稳定（实测 n1↔n5 263–308 ms）。固定几个源端口测，抽偏了会一直偏；
// 所以每次探测都新开一个 socket，用系统随机分配的源端口，相当于每次测一个新连接。
// 延迟估计取最近 Flows 次（Flows 个不同连接）的截尾平均：去掉最高、最低各 10%，排除尖峰；
// 不用中位数，是因为分两档的线路上中位数会在两档之间跳，平均值稳定。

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

// keep 是要留多少次探测：丢包按最近 Window 次算，延迟按最近 Flows 次算。
func keep(s config.Sched) int { return max(s.Window, s.Flows) }

func (p *Path) add(v float64, s config.Sched) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.samples = append(p.samples, v)
	if k := keep(s); len(p.samples) > k {
		p.samples = p.samples[len(p.samples)-k:]
	}
	p.last = v
}

// Add 只给测试用。
func (p *Path) Add(v float64, s config.Sched) { p.add(v, s) }

// Run 每 interval 发一个探测包，等 timeout；超时记一次丢失。每次新开一个 socket，换一个随机源端口。
func (p *Path) Run(ctx context.Context, s config.Sched) {
	interval := time.Duration(s.IntervalMs) * time.Millisecond
	timeout := time.Duration(s.TimeoutMs) * time.Millisecond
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
		v := p.probeOnce(ctx, addr, seq, start, pkt, buf, timeout)
		if ctx.Err() != nil {
			return
		}
		p.add(v, s)
	}
}

// probeOnce 用一个新 socket 发一次探测，返回往返毫秒数；丢失返回 NaN。
func (p *Path) probeOnce(ctx context.Context, addr netip.AddrPort, seq uint64, start time.Time, pkt, buf []byte, timeout time.Duration) float64 {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return math.NaN()
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	binary.BigEndian.PutUint64(pkt[4:], seq)
	binary.BigEndian.PutUint64(pkt[12:], uint64(time.Since(start)))
	if _, err := conn.WriteToUDPAddrPort(pkt, addr); err != nil {
		return math.NaN()
	}
	conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		n, from, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return math.NaN() // 超时或关闭
		}
		if n != probeLen || [4]byte(buf[:4]) != probeMagic || from.Addr().Unmap() != addr.Addr() || from.Port() != addr.Port() {
			continue
		}
		if binary.BigEndian.Uint64(buf[4:]) != seq {
			continue
		}
		sent := time.Duration(binary.BigEndian.Uint64(buf[12:]))
		return float64(time.Since(start)-sent) / 1e6
	}
}

// Stats 是一条路径的当前状态。没有数据的字段为 -1。
type Stats struct {
	Via    string  `json:"via"`
	Label  string  `json:"label"`
	State  string  `json:"state"`  // up | down | warming
	Median float64 `json:"median"` // 延迟估计：最近 Flows 次探测的截尾平均（字段名沿用旧版）
	Loss   float64 `json:"loss"`
	Score  float64 `json:"score"`
	Last   float64 `json:"last"`
	N      int     `json:"n"`
	Lo     float64 `json:"lo"`    // 最近 Flows 次里的 10% 分位
	Hi     float64 `json:"hi"`    // 90% 分位；Hi−Lo 是不同连接之间的差别
	Flows  int     `json:"flows"` // 延迟估计用了几次成功的探测
}

func (p *Path) Stats(s config.Sched) Stats {
	p.mu.Lock()
	all := slices.Clone(p.samples)
	last := p.last
	p.mu.Unlock()
	smp := all[max(0, len(all)-s.Window):] // 丢包、不通按最近 Window 次算
	st := Stats{Via: p.Via, Label: p.Label(), Median: -1, Score: -1, Last: -1, N: len(smp), Loss: 1, Lo: -1, Hi: -1}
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
	var vs []float64 // 延迟按最近 Flows 次算
	for _, v := range all[max(0, len(all)-s.Flows):] {
		if !math.IsNaN(v) {
			vs = append(vs, v)
		}
	}
	if len(vs) > 0 {
		slices.Sort(vs)
		st.Median, st.Lo, st.Hi, st.Flows = trimmedMean(vs), quantile(vs, 0.1), quantile(vs, 0.9), len(vs)
		if st.State == "up" {
			st.Score = st.Median + s.LossPenaltyMs*st.Loss
		}
	}
	return st
}

// trimmedMean 是去掉最高、最低各 10% 后的平均；vs 已排序。
func trimmedMean(vs []float64) float64 {
	k := len(vs) / 10
	t := vs[k : len(vs)-k]
	sum := 0.0
	for _, v := range t {
		sum += v
	}
	return sum / float64(len(t))
}

// quantile 是已排序 vs 的 q 分位（取最近的一个）。
func quantile(vs []float64, q float64) float64 {
	return vs[min(len(vs)-1, int(q*float64(len(vs))))]
}
