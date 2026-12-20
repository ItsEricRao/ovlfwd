package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"
)

// Node 是网络里的一个节点。
type Node struct {
	Name    string `json:"name"`
	ID      int    `json:"id"`
	Public  string `json:"public"`            // 公网 IPv4 或域名；空表示不参与转发
	Overlay string `json:"overlay,omitempty"` // 内网地址（可选）；不填时 API 走公网地址
	Relay   bool   `json:"relay"`             // 能否给别的节点当中转
}

// Sched 是选路参数。
type Sched struct {
	IntervalMs    int     `json:"interval_ms"`     // 探测间隔
	TimeoutMs     int     `json:"timeout_ms"`      // 等回包的时间，超过记丢失
	Window        int     `json:"window"`          // 丢包率、不通按最近多少次探测算
	Flows         int     `json:"flows"`           // 延迟按最近多少次探测算；每次探测用一个新的随机源端口（运营商按连接分路）
	DownAfter     int     `json:"down_after"`      // 连续丢多少次算不通
	HoldS         int     `json:"hold_s"`          // 新路径要持续更好多少秒才切
	MinDwellS     int     `json:"min_dwell_s"`     // 切换后多少秒内不因"更快"再切
	MarginMs      float64 `json:"margin_ms"`       // 至少快多少毫秒才算更好
	MarginRel     float64 `json:"margin_rel"`      // 且至少快多少比例
	LossPenaltyMs float64 `json:"loss_penalty_ms"` // 丢包率 100% 对应的加分
	ReassertS     int     `json:"reassert_s"`      // 多久重新下发一次规则
}

// PortRange 是不允许发布的端口（WireGuard、SSH、探测和 API 自己用的）。
type PortRange struct {
	Proto string `json:"proto"` // tcp | udp
	From  int    `json:"from"`
	To    int    `json:"to"`
}

type Config struct {
	Self      string      `json:"self"`
	Listen    string      `json:"listen"` // API 监听地址，默认 <本机 overlay>:7780
	APIPort   int         `json:"api_port"`
	Token     string      `json:"token"`
	TokenFile string      `json:"token_file"` // token 单独放一个文件（权限 600），配置文件本身可以公开比对
	WAN       string      `json:"wan"`
	ProbePort int         `json:"probe_port"` // UDP 回显端口
	RelayBase int         `json:"relay_base"` // 中转探测端口 = RelayBase + 目的节点 ID
	ProxyPort int         `json:"proxy_port"` // PROXY 协议服务的用户态转发端口（TCP，只接 nftables 重定向来的连接）
	StateDir  string      `json:"state_dir"`
	Nft       string      `json:"nft"`
	Nodes     []Node      `json:"nodes"`
	Reserved  []PortRange `json:"reserved"`
	Sched     Sched       `json:"sched"`
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Config{}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("%s：%w", path, err)
	}
	if c.Token == "" && c.TokenFile != "" {
		t, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("读取 token：%w", err)
		}
		c.Token = strings.TrimSpace(string(t))
	}
	c.Defaults()
	return c, c.validate()
}

func (c *Config) Defaults() {
	if c.APIPort == 0 {
		c.APIPort = 7780
	}
	if c.ProbePort == 0 {
		c.ProbePort = 7777
	}
	if c.RelayBase == 0 {
		c.RelayBase = 7700
	}
	if c.ProxyPort == 0 {
		c.ProxyPort = 7781
	}
	if c.StateDir == "" {
		c.StateDir = "/var/lib/ovlfwd"
	}
	if c.Nft == "" {
		c.Nft = "nft"
	}
	s := &c.Sched
	setI := func(p *int, v int) {
		if *p == 0 {
			*p = v
		}
	}
	setF := func(p *float64, v float64) {
		if *p == 0 {
			*p = v
		}
	}
	setI(&s.IntervalMs, 1000)
	setI(&s.TimeoutMs, 1000)
	setI(&s.Window, 10)
	setI(&s.Flows, 32)
	s.Flows = min(s.Flows, 600)
	setI(&s.DownAfter, 3)
	setI(&s.HoldS, 10)
	setI(&s.MinDwellS, 30)
	setF(&s.MarginMs, 10)
	setF(&s.MarginRel, 0.05) // 10% 时 n2↔n4 经 n3（149 对直连 161）快 12 ms 却不切
	setF(&s.LossPenaltyMs, 1000)
	setI(&s.ReassertS, 60)
	if c.Listen == "" {
		if n := c.Node(c.Self); n != nil && n.Overlay != "" {
			c.Listen = net.JoinHostPort(n.Overlay, fmt.Sprint(c.APIPort))
		} else {
			// 没有内网：监听所有地址，防火墙只放行其他节点来的（见 nft.go 的 ct mark）和本机
			c.Listen = net.JoinHostPort("0.0.0.0", fmt.Sprint(c.APIPort))
		}
	}
}

func (c *Config) validate() error {
	if c.Node(c.Self) == nil {
		return fmt.Errorf("self=%q 不在 nodes 里", c.Self)
	}
	seen := map[int]string{}
	for _, n := range c.Nodes {
		if n.Name == "" || n.ID <= 0 || n.ID > 99 {
			return fmt.Errorf("节点 %q 的名字或 ID（1–99）不对", n.Name)
		}
		if o, ok := seen[n.ID]; ok {
			return fmt.Errorf("节点 %s 和 %s 的 ID 重复", o, n.Name)
		}
		seen[n.ID] = n.Name
	}
	if c.WAN == "" {
		return fmt.Errorf("没有设置 wan（公网网卡）")
	}
	if len(c.Token) < 16 {
		return fmt.Errorf("token 太短或没有设置（token 或 token_file）")
	}
	return nil
}

func (c *Config) Node(name string) *Node {
	for i := range c.Nodes {
		if c.Nodes[i].Name == name {
			return &c.Nodes[i]
		}
	}
	return nil
}

// Reserved 判断端口是否被保留。探测、中转探测和 API 端口总是保留。
func (c *Config) IsReserved(proto string, port int) bool {
	if proto == "udp" && (port == c.ProbePort || (port > c.RelayBase && port <= c.RelayBase+99)) {
		return true
	}
	if proto == "tcp" && (port == c.APIPort || port == c.ProxyPort) {
		return true
	}
	for _, r := range c.Reserved {
		if r.Proto == proto && port >= r.From && port <= max(r.From, r.To) {
			return true
		}
	}
	return false
}

// ResolvePublic 把各节点的公网地址解析成 IPv4。解析失败的保留上次的结果。
func ResolvePublic(ctx context.Context, nodes []Node, prev map[string]netip.Addr) (map[string]netip.Addr, []string) {
	out := map[string]netip.Addr{}
	var errs []string
	for _, n := range nodes {
		if n.Public == "" || n.Public == "-" {
			continue
		}
		if a, err := netip.ParseAddr(n.Public); err == nil && a.Is4() {
			out[n.Name] = a
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := net.DefaultResolver.LookupNetIP(cctx, "ip4", n.Public)
		cancel()
		if err != nil || len(ips) == 0 {
			if p, ok := prev[n.Name]; ok {
				out[n.Name] = p
			}
			errs = append(errs, fmt.Sprintf("解析 %s（%s）失败：%v", n.Name, n.Public, err))
			continue
		}
		out[n.Name] = ips[0].Unmap()
	}
	return out, errs
}

func JoinNames(ns []string) string {
	if len(ns) == 0 {
		return "全部"
	}
	return strings.Join(ns, ",")
}
