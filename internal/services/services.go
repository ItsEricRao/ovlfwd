package services

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"

	"github.com/ItsEricRao/ovlfwd/internal/config"
)

// Service：在 Owner 节点上的一个端口，发布到整个网络——每个入口节点的公网同一端口都转发过去。
type Service struct {
	Name     string   `json:"name"`
	Owner    string   `json:"owner"`
	Proto    string   `json:"proto"`             // tcp | udp | tcp+udp
	Port     int      `json:"port"`              // 全网统一的公网端口
	Target   string   `json:"target,omitempty"`  // 空：Owner 本机同一端口；否则 IP:端口（如站点网段里的 VM）
	Entries  []string `json:"entries,omitempty"` // 空：所有节点都当入口
	Disabled bool     `json:"disabled,omitempty"`
	// 入口节点用户态转发并在连接开头加 PROXY v2 头，后端能拿到用户的真实 IP（只支持 tcp；后端要打开 PROXY 协议支持）
	ProxyProtocol bool `json:"proxy_protocol,omitempty"`
	// 专线入口节点 → 分给这个服务的专线端口（自动分配，见 AssignTunnelPorts）
	TunnelPorts map[string]int `json:"tunnel_ports,omitempty"`
}

type Doc struct {
	Revision int64     `json:"revision"`
	Services []Service `json:"services"`
}

var NameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)

func (s Service) Protos() []string {
	switch s.Proto {
	case "tcp+udp":
		return []string{"tcp", "udp"}
	default:
		return []string{s.Proto}
	}
}

func (s Service) IsEntry(node string) bool {
	return len(s.Entries) == 0 || slices.Contains(s.Entries, node)
}

// TargetAddr 解析 Target；本机服务返回无效地址。
func (s Service) TargetAddr() (netip.AddrPort, error) {
	if s.Target == "" {
		return netip.AddrPort{}, nil
	}
	ap, err := netip.ParseAddrPort(s.Target)
	if err != nil {
		if a, err2 := netip.ParseAddr(s.Target); err2 == nil {
			return netip.AddrPortFrom(a, uint16(s.Port)), nil
		}
		return ap, fmt.Errorf("目标 %q 要写成 IP:端口", s.Target)
	}
	if !ap.Addr().Is4() {
		return ap, fmt.Errorf("目标 %q 目前只支持 IPv4", s.Target)
	}
	return ap, nil
}

func Validate(d Doc, c *config.Config) error {
	names := map[string]bool{}
	ports := map[string]string{}
	for _, s := range d.Services {
		if !NameRe.MatchString(s.Name) {
			return fmt.Errorf("名称 %q：只能用小写字母、数字和 -，最长 24 个字符", s.Name)
		}
		if names[s.Name] {
			return fmt.Errorf("名称 %q 重复", s.Name)
		}
		names[s.Name] = true
		n := c.Node(s.Owner)
		if n == nil {
			return fmt.Errorf("%s：节点 %q 不存在", s.Name, s.Owner)
		}
		if n.IsLeaf() {
			return fmt.Errorf("%s：%s 是专线入口，只能当入口，不能当所在节点", s.Name, s.Owner)
		}
		if n.Public == "" || n.Public == "-" {
			return fmt.Errorf("%s：节点 %s 没有公网地址，不能发布服务", s.Name, s.Owner)
		}
		if s.Proto != "tcp" && s.Proto != "udp" && s.Proto != "tcp+udp" {
			return fmt.Errorf("%s：协议只能是 tcp、udp、tcp+udp", s.Name)
		}
		if s.Port < 1 || s.Port > 65535 {
			return fmt.Errorf("%s：端口 %d 不对", s.Name, s.Port)
		}
		if s.ProxyProtocol && s.Proto != "tcp" {
			return fmt.Errorf("%s：PROXY 协议只支持 tcp", s.Name)
		}
		for _, p := range s.Protos() {
			if c.IsReserved(p, s.Port) {
				return fmt.Errorf("%s：%s %d 被保留（WireGuard、SSH、探测或 API 在用）", s.Name, p, s.Port)
			}
			k := p + "/" + strconv.Itoa(s.Port)
			if o, ok := ports[k]; ok && !s.Disabled {
				return fmt.Errorf("%s：%s 已经被 %s 占用", s.Name, k, o)
			}
			if !s.Disabled {
				ports[k] = s.Name
			}
		}
		if _, err := s.TargetAddr(); err != nil {
			return fmt.Errorf("%s：%v", s.Name, err)
		}
		for _, e := range s.Entries {
			if c.Node(e) == nil {
				return fmt.Errorf("%s：入口节点 %q 不存在", s.Name, e)
			}
		}
		for l, q := range s.TunnelPorts {
			ln := c.Node(l)
			if ln == nil || !ln.IsLeaf() {
				return fmt.Errorf("%s：%q 不是专线入口，不能分专线端口", s.Name, l)
			}
			if q <= ln.Tunnel.From || q > ln.Tunnel.To {
				return fmt.Errorf("%s：%s 的专线端口 %d 不在 %d–%d 里", s.Name, l, q, ln.Tunnel.From+1, ln.Tunnel.To)
			}
			k := "#" + l + "/" + strconv.Itoa(q) // 和 tcp/udp 端口分开记
			if o, ok := ports[k]; ok {
				return fmt.Errorf("%s：%s 的专线端口 %d 已经分给了 %s", s.Name, l, q, o)
			}
			ports[k] = s.Name
		}
	}
	return nil
}

// NeedsTunnel：服务要不要经专线入口 leaf 进来（leaf 是它的入口；停用的也保留端口，重新启用不会换）。
func NeedsTunnel(s Service, leaf string) bool { return s.Owner != leaf && s.IsEntry(leaf) }

// AssignTunnelPorts 给每个以专线入口为入口的服务分一个专线端口：已有的保留，缺的取最小的空闲端口，
// 不再需要的去掉。结果只取决于服务表本身，哪个节点算都一样。返回有没有改动，以及端口用完、没分到的服务。
// 会改 d.Services 里的 TunnelPorts（先复制再改，不影响别处共用的 map）。
func AssignTunnelPorts(d *Doc, c *config.Config) (changed bool, full []string) {
	set := func(s *Service, leaf string, q int) {
		m := maps.Clone(s.TunnelPorts)
		if q == 0 {
			delete(m, leaf)
		} else {
			if m == nil {
				m = map[string]int{}
			}
			m[leaf] = q
		}
		if len(m) == 0 {
			m = nil
		}
		s.TunnelPorts = m
		changed = true
	}
	for i := range d.Services { // 去掉不是专线入口的
		for l := range d.Services[i].TunnelPorts {
			if n := c.Node(l); n == nil || !n.IsLeaf() {
				set(&d.Services[i], l, 0)
			}
		}
	}
	for _, ln := range c.Nodes {
		if !ln.IsLeaf() {
			continue
		}
		l, t := ln.Name, ln.Tunnel
		used := map[int]bool{}
		for i := range d.Services {
			s := &d.Services[i]
			q, ok := s.TunnelPorts[l]
			if !ok {
				continue
			}
			if !NeedsTunnel(*s, l) || q <= t.From || q > t.To || used[q] {
				set(s, l, 0)
				continue
			}
			used[q] = true
		}
		for i := range d.Services {
			s := &d.Services[i]
			if _, ok := s.TunnelPorts[l]; ok || !NeedsTunnel(*s, l) {
				continue
			}
			q := 0
			for p := t.From + 1; p <= t.To; p++ {
				if !used[p] {
					q = p
					break
				}
			}
			if q == 0 {
				full = append(full, s.Name)
				continue
			}
			used[q] = true
			set(s, l, q)
		}
	}
	return changed, full
}

// CarryTunnelPorts：管理端提交的服务表里没写专线端口的服务，沿用 prev 里同名服务的端口（改服务不换端口）。
func CarryTunnelPorts(d *Doc, prev Doc) {
	old := map[string]map[string]int{}
	for _, s := range prev.Services {
		old[s.Name] = s.TunnelPorts
	}
	for i := range d.Services {
		s := &d.Services[i]
		for l, q := range old[s.Name] {
			if _, ok := s.TunnelPorts[l]; !ok {
				m := maps.Clone(s.TunnelPorts)
				if m == nil {
					m = map[string]int{}
				}
				m[l] = q
				s.TunnelPorts = m
			}
		}
	}
}

func DocPath(c *config.Config) string { return filepath.Join(c.StateDir, "services.json") }

func Load(c *config.Config) (Doc, error) {
	var d Doc
	b, err := os.ReadFile(DocPath(c))
	if os.IsNotExist(err) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	return d, json.Unmarshal(b, &d)
}

func Save(c *config.Config, d Doc) error {
	if err := os.MkdirAll(c.StateDir, 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(d, "", "  ")
	tmp := DocPath(c) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, DocPath(c))
}
