package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/ItsEricRao/ovlfwd/internal/api"
	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/nft"
	"github.com/ItsEricRao/ovlfwd/internal/probe"
	"github.com/ItsEricRao/ovlfwd/internal/sched"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

type Agent struct {
	cfg *config.Config

	mu        sync.Mutex
	doc       services.Doc
	addrs     map[string]netip.Addr
	routes    map[string]*sched.Route
	states    []sched.RouteState
	ruleset   string // 上次成功下发的规则
	appliedAt time.Time
	applyErr  string
	events    []string
	dirty     bool
	checkedAt time.Time            // 上次检查表是否还在（nftables.service 重启会 flush ruleset）
	nextHop   map[string]string    // 目的节点 → 当前下一跳（空为直连），PROXY 转发用
	pconns    map[string]int64     // 服务名 → 经本机 PROXY 转发的当前连接数
	perrAt    map[string]time.Time // PROXY 转发出错的日志限流
}

func (a *Agent) logf(f string, args ...any) {
	msg := fmt.Sprintf(f, args...)
	log.Print(msg)
	a.mu.Lock()
	a.events = append(a.events, time.Now().Format("15:04:05 ")+msg)
	if len(a.events) > 50 {
		a.events = a.events[len(a.events)-50:]
	}
	a.mu.Unlock()
}

func Run(ctx context.Context, cfg *config.Config) error {
	a := &Agent{cfg: cfg, routes: map[string]*sched.Route{}}
	doc, err := services.Load(cfg)
	if err != nil {
		return fmt.Errorf("读取 %s：%w", services.DocPath(cfg), err)
	}
	if err := services.Validate(doc, cfg); err != nil {
		a.logf("本地保存的服务表无效，先按空表运行：%v", err)
		doc = services.Doc{}
	}
	a.doc = doc
	addrs, errs := config.ResolvePublic(ctx, cfg.Nodes, nil)
	for _, e := range errs {
		a.logf("%s", e)
	}
	a.addrs = addrs

	// 到每个有公网地址的其他节点一条 Route：直连 + 经每个可中转节点
	for _, d := range cfg.Nodes {
		if d.Name == cfg.Self || d.Public == "" || d.Public == "-" {
			continue
		}
		r := &sched.Route{Dest: d.Name, Paths: []*probe.Path{{Dest: d.Name}}}
		for _, v := range cfg.Nodes {
			if v.Name != cfg.Self && v.Name != d.Name && v.Relay && v.Public != "" && v.Public != "-" {
				r.Paths = append(r.Paths, &probe.Path{Dest: d.Name, Via: v.Name})
			}
		}
		a.routes[d.Name] = r
	}
	a.updatePathAddrs()
	for _, r := range a.routes {
		for _, p := range r.Paths {
			go p.Run(ctx, cfg.Sched)
		}
	}
	go probe.RunResponder(ctx, cfg.ProbePort, a.isPeer, a.logf)
	go a.serveAPI(ctx)
	go a.syncLoop(ctx)
	go a.resolveLoop(ctx)
	go a.runProxy(ctx)
	a.logf("启动：节点 %s，%d 个目的节点，%d 个服务（版本 %d），API %s", cfg.Self, len(a.routes), len(doc.Services), doc.Revision, cfg.Listen)

	tk := time.NewTicker(time.Duration(cfg.Sched.IntervalMs) * time.Millisecond)
	defer tk.Stop()
	for {
		a.tick(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tk.C:
		}
	}
}

func (a *Agent) isPeer(ip netip.Addr) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for n, v := range a.addrs {
		if v == ip && n != a.cfg.Self {
			return true
		}
	}
	return false
}

func (a *Agent) updatePathAddrs() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.routes {
		d := a.cfg.Node(r.Dest)
		for _, p := range r.Paths {
			var ap netip.AddrPort
			if p.Via == "" {
				if ad, ok := a.addrs[r.Dest]; ok {
					ap = netip.AddrPortFrom(ad, uint16(a.cfg.ProbePort))
				}
			} else if av, ok := a.addrs[p.Via]; ok {
				ap = netip.AddrPortFrom(av, uint16(a.cfg.RelayBase+d.ID))
			}
			p.SetAddr(ap)
		}
	}
}

func (a *Agent) resolveLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
		a.mu.Lock()
		prev := a.addrs
		a.mu.Unlock()
		addrs, errs := config.ResolvePublic(ctx, a.cfg.Nodes, prev)
		for _, e := range errs {
			a.logf("%s", e)
		}
		a.mu.Lock()
		changed := fmt.Sprint(addrs) != fmt.Sprint(prev)
		a.addrs = addrs
		a.dirty = a.dirty || changed
		a.mu.Unlock()
		if changed {
			a.logf("公网地址有变化：%v", addrs)
			a.updatePathAddrs()
		}
	}
}

func (a *Agent) tick(ctx context.Context) {
	now := time.Now()
	s := a.cfg.Sched
	a.mu.Lock()
	var states []sched.RouteState
	nh := map[string]string{}
	var msgs []string
	for _, n := range a.cfg.Nodes { // 按节点顺序，输出稳定
		r, ok := a.routes[n.Name]
		if !ok {
			continue
		}
		msg, st := r.Tick(now, s)
		if msg != "" {
			msgs = append(msgs, msg)
		}
		states = append(states, r.State(now, st))
		nh[r.Dest] = r.Current
	}
	a.states = states
	a.nextHop = nh
	in := nft.Input{Cfg: a.cfg, Addrs: a.addrs, Services: a.doc.Services, NextHop: nh}
	rs := nft.Render(in)
	need := rs != a.ruleset || a.dirty || now.Sub(a.appliedAt) >= time.Duration(s.ReassertS)*time.Second
	check := !need && now.Sub(a.checkedAt) >= 10*time.Second
	if check {
		a.checkedAt = now
	}
	a.mu.Unlock()
	if check && !nft.TableExists(ctx, a.cfg.Nft) {
		a.logf("ip ovlfwd 表不见了（可能 nftables.service 重启过），重新下发")
		need = true
	}
	for _, m := range msgs {
		a.logf("%s", m)
	}
	if !need {
		return
	}
	err := nft.Apply(ctx, a.cfg.Nft, rs)
	a.mu.Lock()
	if err != nil {
		if a.applyErr != err.Error() {
			defer a.logf("下发 nftables 规则失败：%v", err)
		}
		a.applyErr = err.Error()
	} else {
		a.ruleset, a.appliedAt, a.applyErr, a.dirty = rs, now, "", false
	}
	a.mu.Unlock()
}

// ---------- API ----------

func (a *Agent) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := api.Verify(a.cfg.Token, r, body, time.Now()); err != nil {
			http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		h(w, r)
	}
}

func (a *Agent) serveAPI(ctx context.Context) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/state", a.auth(func(w http.ResponseWriter, r *http.Request) {
		api.WriteJSON(w, 200, a.State())
	}))
	mux.HandleFunc("GET /v1/services", a.auth(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		d := a.doc
		a.mu.Unlock()
		api.WriteJSON(w, 200, d)
	}))
	mux.HandleFunc("GET /v1/ruleset", a.auth(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		rs := a.ruleset
		a.mu.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, rs)
	}))
	mux.HandleFunc("PUT /v1/services", a.auth(func(w http.ResponseWriter, r *http.Request) {
		var d services.Doc
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&d); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		cur, err := a.adopt(d, r.Header.Get("X-Ovlfwd-From"))
		if errors.Is(err, api.ErrStale) {
			api.WriteJSON(w, http.StatusConflict, cur)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if r.Header.Get("X-Ovlfwd-From") == "" { // 管理端发来的：推给所有节点
			go a.pushAll(context.Background(), cur)
		}
		api.WriteJSON(w, 200, cur)
	}))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); srv.Close() }()
	for ctx.Err() == nil {
		ln, err := net.Listen("tcp4", a.cfg.Listen) // 只听 IPv4：防火墙规则和节点地址都是 IPv4
		if err != nil {
			a.logf("API 监听 %s 失败：%v，10 秒后重试", a.cfg.Listen, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
			continue
		}
		srv.Serve(ln)
	}
}

// adopt 接受一份更新的服务表：校验、保存、下一轮 tick 下发。
func (a *Agent) adopt(d services.Doc, from string) (services.Doc, error) {
	if err := services.Validate(d, a.cfg); err != nil {
		return services.Doc{}, err
	}
	a.mu.Lock()
	cur := a.doc
	if d.Revision <= cur.Revision {
		a.mu.Unlock()
		return cur, api.ErrStale
	}
	if err := services.Save(a.cfg, d); err != nil {
		a.mu.Unlock()
		return cur, fmt.Errorf("保存失败：%w", err)
	}
	a.doc = d
	a.mu.Unlock()
	src := "管理端"
	if from != "" {
		src = from
	}
	a.logf("服务表更新到版本 %d（来自 %s），%d 个服务", d.Revision, src, len(d.Services))
	return d, nil
}

func (a *Agent) State() api.State {
	a.mu.Lock()
	defer a.mu.Unlock()
	ad := map[string]string{}
	for k, v := range a.addrs {
		ad[k] = v.String()
	}
	var pc map[string]int64
	if len(a.pconns) > 0 {
		pc = maps.Clone(a.pconns)
	}
	return api.State{Node: a.cfg.Self, Time: time.Now(), Revision: a.doc.Revision, Addrs: ad,
		Routes: a.states, Applied: a.appliedAt, ApplyErr: a.applyErr, Proxy: pc, Events: append([]string(nil), a.events...)}
}

func (a *Agent) peerClients() map[string]*api.Client {
	m := map[string]*api.Client{}
	for _, n := range a.cfg.Nodes {
		if n.Name != a.cfg.Self && api.Host(a.cfg, n) != "" {
			m[n.Name] = api.NewClient(a.cfg, n)
		}
	}
	return m
}

func (a *Agent) pushAll(ctx context.Context, d services.Doc) {
	var wg sync.WaitGroup
	for name, c := range a.peerClients() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if _, err := c.PutServices(cctx, d, a.cfg.Self); err != nil && !errors.Is(err, api.ErrStale) {
				a.logf("推送服务表到 %s 失败：%v（之后同步会补上）", name, err)
			}
		}()
	}
	wg.Wait()
}

// syncLoop 每 15 秒向其他节点取服务表，版本更新就采用；这样宕机期间错过的修改恢复后会补上。
func (a *Agent) syncLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
		for name, c := range a.peerClients() {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			d, err := c.Services(cctx)
			cancel()
			if err != nil {
				continue
			}
			a.mu.Lock()
			newer := d.Revision > a.doc.Revision
			a.mu.Unlock()
			if newer {
				if _, err := a.adopt(*d, name); err != nil && !errors.Is(err, api.ErrStale) {
					a.logf("%s 的服务表（版本 %d）无效，不采用：%v", name, d.Revision, err)
				}
			}
		}
	}
}
