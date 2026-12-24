package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

type Client struct {
	Node  string
	Base  string
	As    string // 非空：请对方转交节点 as 的状态（见 Addr）
	Token string
	HTTP  *http.Client
}

// Addr 是访问节点 n 的 API 要连的地址（空表示连不上），以及要不要请对方转交（as：要 n 的状态，不是对方自己的）：
//   - 本机：监听地址（0.0.0.0 时用 127.0.0.1）
//   - 本机是专线入口：上游经专线（入口地址 + 映射的第一个端口）；其他节点也请上游转交
//   - n 是专线入口：请它的上游转交（专线只能由入口发起，别的节点连不到它）
//   - 其他节点：有内网地址就用内网，否则用公网地址（域名由 HTTP 客户端按 IPv4 解析）
func Addr(c *config.Config, n config.Node) (addr, as string) {
	port := fmt.Sprint(c.APIPort)
	if n.Name == c.Self {
		h, _, err := net.SplitHostPort(c.Listen)
		if err != nil || h == "" || h == "0.0.0.0" || h == "::" {
			h = "127.0.0.1"
		}
		return net.JoinHostPort(h, port), ""
	}
	if self := c.Node(c.Self); self != nil && self.IsLeaf() {
		a := net.JoinHostPort(self.Tunnel.Entry, fmt.Sprint(self.Tunnel.From))
		if n.Name == self.Upstream {
			return a, ""
		}
		return a, n.Name
	}
	if n.IsLeaf() {
		up := c.Node(n.Upstream)
		if up == nil {
			return "", ""
		}
		a, _ := Addr(c, *up)
		return a, n.Name
	}
	if n.Overlay != "" {
		return net.JoinHostPort(n.Overlay, port), ""
	}
	if n.Public == "" || n.Public == "-" {
		return "", ""
	}
	return net.JoinHostPort(n.Public, port), ""
}

var tcp4Transport = &http.Transport{
	DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 4 * time.Second}).DialContext(ctx, "tcp4", addr)
	},
	MaxIdleConnsPerHost: 2,
	IdleConnTimeout:     60 * time.Second,
}

func NewClient(c *config.Config, n config.Node) *Client {
	addr, as := Addr(c, n)
	return &Client{Node: n.Name, Base: "http://" + addr, As: as, Token: c.Token,
		HTTP: &http.Client{Timeout: 5 * time.Second, Transport: tcp4Transport}}
}

func (c *Client) do(ctx context.Context, method, path string, body any, from string, out any) error {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	Sign(c.Token, req, raw, time.Now())
	if from != "" {
		req.Header.Set("X-Ovlfwd-From", from)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusConflict {
		if out != nil {
			json.Unmarshal(b, out)
		}
		return ErrStale
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s：%s", resp.Status, bytes.TrimSpace(b))
	}
	if out == nil {
		return nil
	}
	if s, ok := out.(*string); ok {
		*s = string(b)
		return nil
	}
	return json.Unmarshal(b, out)
}

func (c *Client) State(ctx context.Context) (*State, error) {
	var s State
	path := "/v1/state"
	if c.As != "" {
		path += "?node=" + url.QueryEscape(c.As)
	}
	return &s, c.do(ctx, "GET", path, nil, "", &s)
}

// PutLeafState：专线入口把自己的状态交给上游。
func (c *Client) PutLeafState(ctx context.Context, st State) error {
	return c.do(ctx, "PUT", "/v1/leaf-state", st, "", nil)
}

func (c *Client) Services(ctx context.Context) (*services.Doc, error) {
	var d services.Doc
	return &d, c.do(ctx, "GET", "/v1/services", nil, "", &d)
}

func (c *Client) Ruleset(ctx context.Context) (string, error) {
	var s string
	return s, c.do(ctx, "GET", "/v1/ruleset", nil, "", &s)
}

// PutServices 提交服务表。from 为空表示管理端（收到的节点会再推给全网）。
func (c *Client) PutServices(ctx context.Context, d services.Doc, from string) (*services.Doc, error) {
	var out services.Doc
	return &out, c.do(ctx, "PUT", "/v1/services", d, from, &out)
}
