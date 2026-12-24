package tui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/api"
	"github.com/ItsEricRao/ovlfwd/internal/config"
)

func PrintStatus(ctx context.Context, cfg *config.Config, snapshot bool) error {
	m := &model{cfg: cfg, states: map[string]*api.State{}, errs: map[string]string{}}
	type res struct {
		n  string
		st *api.State
		e  error
	}
	ch := make(chan res)
	cnt := 0
	for _, n := range cfg.Nodes {
		if addr, _ := api.Addr(cfg, n); addr == "" {
			continue
		}
		cnt++
		go func() {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			st, err := api.NewClient(cfg, n).State(cctx)
			ch <- res{n.Name, st, err}
		}()
	}
	for range cnt {
		r := <-ch
		if r.e != nil {
			m.errs[r.n] = r.e.Error()
		} else {
			m.states[r.n] = r.st
		}
	}
	if snapshot {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if d, err := api.NewClient(cfg, *cfg.Node(cfg.Self)).Services(cctx); err == nil {
			m.doc = *d
		}
		cancel()
		m.w, m.h = 120, 40
		for _, tab := range []int{0, 1, 2} {
			m.tab = tab
			fmt.Println(m.View())
			fmt.Println(strings.Repeat("─", 100))
		}
		return nil
	}
	fmt.Println(m.viewMatrix())
	var revs []string
	for n, st := range m.states {
		revs = append(revs, fmt.Sprintf("%s=%d", n, st.Revision))
	}
	sort.Strings(revs)
	fmt.Println("服务表版本：", revs)
	return nil
}
