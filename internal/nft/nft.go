package nft

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/sched"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

const ctMark = 0x6f766c66 // "ovlf"：被 ovlfwd 接手的连接，overlay 表的 input/forward 凭这个放行

// Input 是生成本节点 nftables 规则需要的全部信息。
type Input struct {
	Cfg      *config.Config
	Addrs    map[string]netip.Addr // 各节点解析后的公网 IPv4
	Services []services.Service
	NextHop  map[string]string // 目的节点 → 下一跳（空为直连，否则中转节点名）
}

// Render 生成整张 ip ovlfwd 表。每次整表替换（一个事务），已建立的连接由 conntrack 记住 NAT 结果，不受影响。
//
// 本节点对每个服务的角色：
//   - 所在节点：公网来的（用户或其他节点转来的）该端口 → 目标（没写目标就是本机）
//   - 入口：用户来的该端口 → 下一跳（目的节点或中转节点的公网地址，端口不变）
//   - 中转：其他节点来的该端口 → 直接给所在节点（中转最多一跳，不会绕圈）
//
// 打开 PROXY 协议的服务：所在节点和入口把用户来的连接（来源不是其他节点）重定向到本机 ProxyPort，
// 由 ovlfwd 用户态转发并加 PROXY 头（见 proxy.go）；其他节点转来的连接照旧（头已经在数据里）。
func Render(in Input) string {
	c := in.Cfg
	self := c.Self
	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	mark := fmt.Sprintf("ct mark set 0x%08x", ctMark)

	selfNode := c.Node(self)
	svcs := slices.Clone(in.Services)
	slices.SortFunc(svcs, func(a, b services.Service) int { return a.Port - b.Port })
	if selfNode.IsLeaf() {
		return renderLeaf(in, svcs)
	}
	var peers []string // 其他骨干节点；专线入口不算（它的流量经专线对端机器来）
	for _, n := range c.Nodes {
		if a, ok := in.Addrs[n.Name]; ok && n.Name != self && n.Backbone() {
			peers = append(peers, a.String())
		}
	}

	w("# 由 ovlfwd 生成（节点 %s），不要手改", self)
	w("table ip ovlfwd")
	w("delete table ip ovlfwd")
	w("table ip ovlfwd {")
	w("\tset peers {")
	w("\t\ttype ipv4_addr")
	if len(peers) > 0 {
		w("\t\telements = { %s }", strings.Join(peers, ", "))
	}
	w("\t}")

	// 每个有服务的目的节点一条下一跳链，调度器改的就是这一条规则
	dests := map[string]bool{}
	for _, s := range svcs {
		if !s.Disabled && s.Owner != self && s.IsEntry(self) {
			dests[s.Owner] = true
		}
	}
	var dl []string
	for d := range dests {
		dl = append(dl, d)
	}
	slices.Sort(dl)
	hopChain := map[string]bool{}
	for _, d := range dl {
		via := in.NextHop[d]
		hop := d
		if via != "" {
			hop = via
		}
		a, ok := in.Addrs[hop]
		if !ok {
			w("\t# 到 %s：%s 的地址还没解析出来，暂不转发", d, hop)
			continue
		}
		hopChain[d] = true
		w("\tchain to_%s {", d)
		w("\t\t# %s", sched.Label(via))
		w("\t\tdnat to %s", a)
		w("\t}")
	}

	w("\tchain pre {")
	w("\t\ttype nat hook prerouting priority dstnat; policy accept;")
	w("\t\tiifname != %q return", c.WAN)
	w("\t\tfib daddr type != local return")
	w("\t\t# 探测：其他节点来的回显；中转探测（RelayBase+目的 ID）转给目的节点")
	w("\t\tip saddr @peers udp dport %d %s", c.ProbePort, mark)
	w("\t\t# 内网 API（带签名）：只放行其他节点")
	w("\t\tip saddr @peers tcp dport %d %s", c.APIPort, mark)
	if selfNode.Relay {
		for _, n := range c.Nodes {
			if a, ok := in.Addrs[n.Name]; ok && n.Name != self && n.Backbone() {
				w("\t\tip saddr @peers udp dport %d %s dnat to %s:%d", c.RelayBase+n.ID, mark, a, c.ProbePort)
			}
		}
	}
	var snat []string
	// 挂在本机下面的专线入口：它的流量经专线对端机器来，本机把它当作自己的入口流量。
	// 专线端口换回服务端口，再按本机的选路发出去（可以经中转）；PROXY 头已经由专线入口写好，这里不再重定向。
	for _, l := range c.Leaves(self) {
		x, ok := in.Addrs[config.ExitKey(l.Name)]
		if !ok {
			w("\t\t# 专线入口 %s：专线对端 %s 还没解析出来，暂不转发", l.Name, l.Tunnel.Exit)
			continue
		}
		w("\t\t# 专线入口 %s（经 %s 来）：第一个专线端口是探测和 API，其余每个服务一个", l.Name, x)
		w("\t\tip saddr %s udp dport %d %s redirect to :%d", x, l.Tunnel.From, mark, c.ProbePort)
		w("\t\tip saddr %s tcp dport %d %s redirect to :%d", x, l.Tunnel.From, mark, c.APIPort)
		for _, s := range svcs {
			q := s.TunnelPorts[l.Name]
			if s.Disabled || q == 0 || !services.NeedsTunnel(s, l.Name) {
				continue
			}
			var to, how string
			if s.Owner == self {
				how = "本机"
				if tgt, _ := s.TargetAddr(); tgt.IsValid() {
					to = "dnat to " + tgt.String()
					snat = append(snat, tgt.Addr().String())
				} else {
					to = fmt.Sprintf("redirect to :%d", s.Port)
				}
			} else {
				via := in.NextHop[s.Owner]
				hop := s.Owner
				if via != "" {
					hop = via
				}
				ha, ok := in.Addrs[hop]
				if !ok {
					w("\t\t# %s：%s 的地址还没解析出来", s.Name, hop)
					continue
				}
				how, to = sched.Label(via), fmt.Sprintf("dnat to %s:%d", ha, s.Port)
			}
			w("\t\t# %s：专线端口 %d → %s %s %d（%s）", s.Name, q, s.Owner, s.Proto, s.Port, how)
			for _, p := range s.Protos() {
				w("\t\tip saddr %s %s dport %d %s %s", x, p, q, mark, to)
			}
		}
	}
	for _, s := range svcs {
		if s.Disabled {
			continue
		}
		tgt, _ := s.TargetAddr()
		desc := fmt.Sprintf("%s：%s %s %d", s.Name, s.Owner, s.Proto, s.Port)
		if tgt.IsValid() {
			desc += " → " + tgt.String()
		}
		if s.ProxyProtocol {
			desc += "（PROXY 协议）"
		}
		w("\t\t# %s，入口 %s", desc, config.JoinNames(s.Entries))
		if s.ProxyProtocol { // 只有 tcp（services.Validate 保证）
			pp := fmt.Sprintf("ip saddr != @peers tcp dport %d %s redirect to :%d", s.Port, mark, c.ProxyPort)
			switch {
			case s.Owner == self:
				if tgt.IsValid() {
					w("\t\tip saddr @peers tcp dport %d %s dnat to %s", s.Port, mark, tgt)
					snat = append(snat, tgt.Addr().String())
				} else {
					w("\t\tip saddr @peers tcp dport %d %s accept", s.Port, mark)
				}
				w("\t\t%s", pp)
			default:
				oa, ok := in.Addrs[s.Owner]
				if !ok {
					w("\t\t# %s 的地址还没解析出来", s.Owner)
					continue
				}
				if selfNode.Relay {
					w("\t\tip saddr @peers tcp dport %d %s dnat to %s", s.Port, mark, oa)
				}
				if s.IsEntry(self) {
					w("\t\t%s", pp)
				}
			}
			continue
		}
		for _, p := range s.Protos() {
			switch {
			case s.Owner == self && tgt.IsValid():
				w("\t\t%s dport %d %s dnat to %s", p, s.Port, mark, tgt)
				snat = append(snat, tgt.Addr().String())
			case s.Owner == self:
				w("\t\t%s dport %d %s", p, s.Port, mark)
			default:
				oa, ok := in.Addrs[s.Owner]
				if !ok {
					w("\t\t# %s 的地址还没解析出来", s.Owner)
					continue
				}
				if selfNode.Relay {
					w("\t\tip saddr @peers %s dport %d %s dnat to %s", p, s.Port, mark, oa)
				}
				if s.IsEntry(self) && hopChain[s.Owner] {
					w("\t\t%s dport %d %s jump to_%s", p, s.Port, mark, s.Owner)
				}
			}
		}
	}
	w("\t}")

	w("\tchain post {")
	w("\t\ttype nat hook postrouting priority srcnat; policy accept;")
	w("\t\tct mark 0x%08x ct status dnat ip daddr @peers masquerade", ctMark)
	if len(snat) > 0 {
		slices.Sort(snat)
		snat = slices.Compact(snat)
		w("\t\tct mark 0x%08x ct status dnat ip daddr { %s } masquerade", ctMark, strings.Join(snat, ", "))
	}
	w("\t}")
	w("}")
	return b.String()
}

// renderLeaf 生成专线入口的规则：用户来的服务端口全部经专线交给上游。每个服务 DNAT 到 专线入口:分到的专线端口，
// 专线对端机器原样转给上游，上游换回服务端口再选路。PROXY 协议服务先重定向到本机 ProxyPort，
// 由 ovlfwd 写好头再经专线连过去（见 proxyUpstream）。
func renderLeaf(in Input, svcs []services.Service) string {
	c := in.Cfg
	self := c.Node(c.Self)
	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	mark := fmt.Sprintf("ct mark set 0x%08x", ctMark)
	ea, ok := in.Addrs[config.EntryKey(self.Name)]

	w("# 由 ovlfwd 生成（专线入口 %s，上游 %s），不要手改", self.Name, self.Upstream)
	w("table ip ovlfwd")
	w("delete table ip ovlfwd")
	w("table ip ovlfwd {")
	w("\tchain pre {")
	w("\t\ttype nat hook prerouting priority dstnat; policy accept;")
	w("\t\tiifname != %q return", c.WAN)
	w("\t\tfib daddr type != local return")
	if !ok {
		w("\t\t# 专线入口 %s 还没解析出来，暂不转发", self.Tunnel.Entry)
	} else {
		w("\t\t# 用户来的都经专线（%s）交给 %s，每个服务一个专线端口", ea, self.Upstream)
		for _, s := range svcs {
			if s.Disabled || !services.NeedsTunnel(s, self.Name) {
				continue
			}
			desc := fmt.Sprintf("%s：%s %s %d", s.Name, s.Owner, s.Proto, s.Port)
			q := s.TunnelPorts[self.Name]
			if q == 0 {
				w("\t\t# %s：还没分到专线端口（%s 会自动分配）", desc, self.Upstream)
				continue
			}
			if s.ProxyProtocol { // 只有 tcp（services.Validate 保证）
				w("\t\t# %s → 专线端口 %d（PROXY 协议）", desc, q)
				w("\t\ttcp dport %d %s redirect to :%d", s.Port, mark, c.ProxyPort)
				continue
			}
			w("\t\t# %s → 专线端口 %d", desc, q)
			for _, p := range s.Protos() {
				w("\t\t%s dport %d %s dnat to %s:%d", p, s.Port, mark, ea, q)
			}
		}
	}
	w("\t}")
	w("\tchain post {")
	w("\t\ttype nat hook postrouting priority srcnat; policy accept;")
	if ok {
		w("\t\tct mark 0x%08x ct status dnat ip daddr %s masquerade", ctMark, ea)
	}
	w("\t}")
	w("}")
	return b.String()
}

func Apply(ctx context.Context, nft, ruleset string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nft, "-f", "-")
	cmd.Stdin = strings.NewReader(ruleset)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%v：%s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

func Flush(ctx context.Context, nft string) error {
	return Apply(ctx, nft, "table ip ovlfwd\ndelete table ip ovlfwd\n")
}

func TableExists(ctx context.Context, nft string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, nft, "list", "table", "ip", "ovlfwd").Run() == nil
}
