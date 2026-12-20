package sched

import (
	"fmt"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/probe"
)

// Route 负责本节点到一个目的节点的选路。Paths[0] 总是直连。
type Route struct {
	Dest  string
	Paths []*probe.Path

	Current    string // 生效中的下一跳：空为直连，否则是中转节点名
	SwitchedAt time.Time
	cand       string
	hasCand    bool
	candSince  time.Time
	allDown    bool
}

// RouteState 给 API 和 TUI 用。
type RouteState struct {
	Dest      string        `json:"dest"`
	Current   string        `json:"current"`
	Candidate *string       `json:"candidate,omitempty"`
	SinceS    int           `json:"since_s"`
	Paths     []probe.Stats `json:"paths"`
}

func (r *Route) path(via string) *probe.Path {
	for _, p := range r.Paths {
		if p.Via == via {
			return p
		}
	}
	return nil
}

func Label(via string) string {
	if via == "" {
		return "直连"
	}
	return "经 " + via
}

// Tick 按最新探测决定是否切换，返回切换说明（空表示没切）。
// 规则：当前路径不通（连续丢包）就立刻切到最好的可用路径；否则新路径要比当前快
// max(MarginMs, MarginRel×当前分数) 以上、持续 HoldS 秒，并且距上次切换已过 MinDwellS 秒，才切。
// 全部不通时保持原样。刚启动、数据还不够时保持直连。
func (r *Route) Tick(now time.Time, s config.Sched) (string, []probe.Stats) {
	st := make([]probe.Stats, len(r.Paths))
	up := map[string]probe.Stats{}
	for i, p := range r.Paths {
		st[i] = p.Stats(s)
		if st[i].State == "up" {
			up[p.Via] = st[i]
		}
	}
	if r.path(r.Current) == nil { // 当前中转节点被删掉了
		r.Current = ""
	}
	if len(up) == 0 {
		r.hasCand = false
		if !r.allDown && anyDown(st) {
			r.allDown = true
			return fmt.Sprintf("到 %s：所有路径都不通，保持%s", r.Dest, Label(r.Current)), st
		}
		return "", st
	}
	r.allDown = false
	best, bs := "", 0.0
	first := true
	for _, p := range r.Paths { // 按 Paths 顺序遍历，分数相同时偏向直连
		if v, ok := up[p.Via]; ok && (first || v.Score < bs) {
			best, bs, first = p.Via, v.Score, false
		}
	}
	cur, curUp := up[r.Current]
	curStats := st[r.idx(r.Current)]
	switch {
	case !curUp && curStats.State == "down":
		r.hasCand = false
		return r.switchTo(best, now, fmt.Sprintf("%s不通", Label(r.Current))), st
	case !curUp:
		// 当前路径还在积累数据：不切
		return "", st
	case best != r.Current:
		gain := cur.Score - bs
		need := max(s.MarginMs, s.MarginRel*cur.Score)
		if gain <= need {
			r.hasCand = false
			return "", st
		}
		if !r.hasCand || r.cand != best {
			r.cand, r.hasCand, r.candSince = best, true, now
		}
		if now.Sub(r.candSince) >= time.Duration(s.HoldS)*time.Second &&
			now.Sub(r.SwitchedAt) >= time.Duration(s.MinDwellS)*time.Second {
			r.hasCand = false
			return r.switchTo(best, now, fmt.Sprintf("快 %.0f ms（%.0f → %.0f），已持续 %d 秒", gain, cur.Score, bs, s.HoldS)), st
		}
		return "", st
	default:
		r.hasCand = false
		return "", st
	}
}

func (r *Route) idx(via string) int {
	for i, p := range r.Paths {
		if p.Via == via {
			return i
		}
	}
	return 0
}

func anyDown(st []probe.Stats) bool {
	for _, s := range st {
		if s.State == "down" {
			return true
		}
	}
	return false
}

func (r *Route) switchTo(via string, now time.Time, why string) string {
	if via == r.Current {
		return ""
	}
	msg := fmt.Sprintf("到 %s：%s → %s，%s", r.Dest, Label(r.Current), Label(via), why)
	r.Current, r.SwitchedAt = via, now
	return msg
}

func (r *Route) State(now time.Time, st []probe.Stats) RouteState {
	rs := RouteState{Dest: r.Dest, Current: r.Current, Paths: st}
	if !r.SwitchedAt.IsZero() {
		rs.SinceS = int(now.Sub(r.SwitchedAt).Seconds())
	} else {
		rs.SinceS = -1
	}
	if r.hasCand {
		c := r.cand
		rs.Candidate = &c
	}
	return rs
}
