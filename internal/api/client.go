package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

type Client struct {
	Node  string
	Base  string
	Token string
	HTTP  *http.Client
}

func NewClient(c *config.Config, n config.Node) *Client {
	return &Client{Node: n.Name, Base: "http://" + net.JoinHostPort(n.Overlay, fmt.Sprint(c.APIPort)), Token: c.Token,
		HTTP: &http.Client{Timeout: 5 * time.Second}}
}

func (c *Client) do(ctx context.Context, method, path string, body any, from string, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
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
	return &s, c.do(ctx, "GET", "/v1/state", nil, "", &s)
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
