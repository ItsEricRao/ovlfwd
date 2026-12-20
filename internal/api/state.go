package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/sched"
)

// State 是 GET /v1/state 的返回。
type State struct {
	Node     string             `json:"node"`
	Time     time.Time          `json:"time"`
	Revision int64              `json:"revision"`
	Addrs    map[string]string  `json:"addrs"`
	Routes   []sched.RouteState `json:"routes"`
	Applied  time.Time          `json:"applied"`
	Proxy    map[string]int64   `json:"proxy_conns,omitempty"` // 经本机 PROXY 转发的当前连接数
	ApplyErr string             `json:"apply_err,omitempty"`
	Events   []string           `json:"events"`
}

func WriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

var ErrStale = errors.New("版本不比现有的新")
