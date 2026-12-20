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
	samples []float64      // 毫秒；NaN 表示丢失
	last    float64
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

func (p *Path) add(v float64, window int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.samples = append(p.samples, v)
	if len(p.samples) > window {
		p.samples = p.samples[len(p.samples)-window:]
	}
	p.last = v
}

// Add 只给测试用。
func (p *Path) Add(v float64, window int) { p.add(v, window) }

// Run 每 interval 发一个探测包，等 timeout；超时记一次丢失。
func (p *Path) Run(ctx context.Context, s config.Sched) {
	interval := time.Duration(s.IntervalMs) * time.Millisecond
	timeout := time.Duration(s.TimeoutMs) * time.Millisecond
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return
	}
	defer conn.Close()
	go func() { <-ctx.Done(); conn.Close() }()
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
		binary.BigEndian.PutUint64(pkt[4:], seq)
		binary.BigEndian.PutUint64(pkt[12:], uint64(time.Since(start)))
		if _, err := conn.WriteToUDPAddrPort(pkt, addr); err != nil {
			p.add(math.NaN(), s.Window)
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
			p.add(float64(time.Since(start)-sent)/1e6, s.Window)
			got = true
			break
		}
		if !got && ctx.Err() == nil {
			p.add(math.NaN(), s.Window)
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
}

func (p *Path) Stats(s config.Sched) Stats {
	p.mu.Lock()
	smp := slices.Clone(p.samples)
	last := p.last
	p.mu.Unlock()
	st := Stats{Via: p.Via, Label: p.Label(), Median: -1, Score: -1, Last: -1, N: len(smp), Loss: 1}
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
	if len(ok) > 0 {
		slices.Sort(ok)
		m := ok[len(ok)/2]
		if len(ok)%2 == 0 {
			m = (ok[len(ok)/2-1] + ok[len(ok)/2]) / 2
		}
		st.Median = m
		if st.State == "up" {
			st.Score = m + s.LossPenaltyMs*st.Loss
		}
	}
	return st
}
