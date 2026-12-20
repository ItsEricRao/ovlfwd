package services

import (
	"encoding/json"
	"fmt"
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
}

type Doc struct {
	Revision int64     `json:"revision"`
	Services []Service `json:"services"`
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,23}$`)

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
		if !nameRe.MatchString(s.Name) {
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
	}
	return nil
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
