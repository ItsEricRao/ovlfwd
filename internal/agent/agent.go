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
	"slices"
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
	leafState map[string]leafState // 挂在本机下面的专线入口交上来的状态（专线只能由入口发起，别的节点经本机看它）
}

type leafState struct {
	st api.State
	at time.Time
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

	self := cfg.Node(cfg.Self)
	if self.IsLeaf() {
		// 专线入口：只有到上游的一条路，探测经专线发往映射的第一个端口
		a.routes[self.Upstream] = &sched.Route{Dest: self.Upstream, Paths: []*probe.Path{{Dest: self.Upstream}}}
	} else {
		// 到每个其他骨干节点一条 Route：直连 + 经每个可中转节点
		for _, d := range cfg.Nodes {
			if d.Name == cfg.Self || !d.Backbone() {
				continue
			}
			r := &sched.Route{Dest: d.Name, Paths: []*probe.Path{{Dest: d.Name}}}
			for _, v := range cfg.Nodes {
				if v.Name != cfg.Self && v.Name != d.Name && v.Relay && v.Backbone() {
					r.Paths = append(r.Paths, &probe.Path{Dest: d.Name, Via: v.Name})
				}
			}
			a.routes[d.Name] = r
		}
	}
	a.updatePathAddrs()
	for _, r := range a.routes {
		for _, p := range r.Paths {
			go p.Run(ctx, cfg.Sched)
		}
	}
	go probe.RunResponder(ctx, cfg.ProbePort, a.probeAllowed, a.logf)
	go a.serveAPI(ctx)
	go a.syncLoop(ctx)
	if self.IsLeaf() {
		go a.leafLoop(ctx)
	}
	if len(cfg.Leaves(cfg.Self)) > 0 {
		go func() {
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				a.ensureTunnelPorts(ctx)
			}
		}()
	}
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

// isPeer：ip 是不是其他骨干节点的公网地址。
func (a *Agent) isPeer(ip netip.Addr) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, n := range a.cfg.Nodes {
		if v, ok := a.addrs[n.Name]; ok && v == ip && n.Name != a.cfg.Self && n.Backbone() {
			return true
		}
	}
	return false
}

// probeAllowed：回显只回其他骨干节点，以及挂在本机下面的专线入口（来源是专线对端机器的地址）。
func (a *Agent) probeAllowed(ip netip.Addr) bool {
	if a.isPeer(ip) {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, l := range a.cfg.Leaves(a.cfg.Self) {
		if v, ok := a.addrs[config.ExitKey(l.Name)]; ok && v == ip {
			return true
		}
	}
	return false
}

func (a *Agent) updatePathAddrs() {
	a.mu.Lock()
	defer a.mu.Unlock()
	self := a.cfg.Node(a.cfg.Self)
	for _, r := range a.routes {
		d := a.cfg.Node(r.Dest)
		for _, p := range r.Paths {
			var ap netip.AddrPort
			if self.IsLeaf() { // 经专线：入口地址 + 映射的第一个端口（上游把它重定向到回显端口）
				if ae, ok := a.addrs[config.EntryKey(self.Name)]; ok {
					ap = netip.AddrPortFrom(ae, uint16(self.Tunnel.From))
				}
			} else if p.Via == "" {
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
	srv := &http.Server{Handler: a.apiHandler(), ReadHeaderTimeout: 5 * time.Second}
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

func (a *Agent) apiHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/state", a.auth(func(w http.ResponseWriter, r *http.Request) {
		n := r.URL.Query().Get("node")
		if n == "" || n == a.cfg.Self {
			api.WriteJSON(w, 200, a.State())
			return
		}
		node := a.cfg.Node(n)
		switch {
		case node == nil:
			http.Error(w, "没有节点 "+n, http.StatusNotFound)
		case node.Upstream == a.cfg.Self: // 挂在本机下面的专线入口：给它最近交上来的状态
			a.mu.Lock()
			ls, ok := a.leafState[n]
			a.mu.Unlock()
			if !ok || time.Since(ls.at) > 30*time.Second {
				http.Error(w, n+" 的状态超过 30 秒没更新（专线不通或它没在运行）", http.StatusServiceUnavailable)
				return
			}
			api.WriteJSON(w, 200, ls.st)
		case a.cfg.Node(a.cfg.Self).IsLeaf():
			http.Error(w, "专线入口不转交别的节点的状态", http.StatusBadRequest)
		default: // 替专线入口上的管理端去取（专线入口只能连到上游）
			ctx, cancel := context.WithTimeout(r.Context(), 1200*time.Millisecond)
			defer cancel()
			st, err := api.NewClient(a.cfg, *node).State(ctx)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			api.WriteJSON(w, 200, st)
		}
	}))
	mux.HandleFunc("PUT /v1/leaf-state", a.auth(func(w http.ResponseWriter, r *http.Request) {
		var st api.State
		if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if n := a.cfg.Node(st.Node); n == nil || n.Upstream != a.cfg.Self {
			http.Error(w, st.Node+" 不是挂在本机下面的专线入口", http.StatusForbidden)
			return
		}
		a.mu.Lock()
		if a.leafState == nil {
			a.leafState = map[string]leafState{}
		}
		a.leafState[st.Node] = leafState{st, time.Now()}
		a.mu.Unlock()
		w.WriteHeader(204)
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
		from := r.Header.Get("X-Ovlfwd-From")
		if from == "" { // 管理端发来的：沿用并补齐专线端口（哪个节点算结果都一样）
			a.mu.Lock()
			prev := a.doc
			a.mu.Unlock()
			services.CarryTunnelPorts(&d, prev)
			if _, full := services.AssignTunnelPorts(&d, a.cfg); len(full) > 0 {
				a.logf("专线端口不够分，这些服务暂时不能从专线入口进来：%v", full)
			}
		}
		cur, err := a.adopt(d, from)
		if errors.Is(err, api.ErrStale) {
			api.WriteJSON(w, http.StatusConflict, cur)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		// 管理端发来的推给所有节点；挂在本机下面的专线入口改的，也由本机推给其他节点
		if fn := a.cfg.Node(from); from == "" || (fn != nil && fn.Upstream == a.cfg.Self) {
			go a.pushAll(context.Background(), cur)
		}
		api.WriteJSON(w, 200, cur)
	}))
	return mux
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

// peerClients 是同步服务表的对象：骨干节点之间互相同步；专线入口只和上游同步（其他节点不连它）。
func (a *Agent) peerClients() map[string]*api.Client {
	m := map[string]*api.Client{}
	self := a.cfg.Node(a.cfg.Self)
	for _, n := range a.cfg.Nodes {
		if n.Name == a.cfg.Self {
			continue
		}
		if self.IsLeaf() && n.Name != self.Upstream || !self.IsLeaf() && !n.Backbone() {
			continue
		}
		if addr, _ := api.Addr(a.cfg, n); addr != "" {
			m[n.Name] = api.NewClient(a.cfg, n)
		}
	}
	return m
}

// leafLoop（专线入口）：每 2 秒把自己的状态交给上游，别的节点的管理端经上游看本机。
func (a *Agent) leafLoop(ctx context.Context) {
	up := *a.cfg.Node(a.cfg.Node(a.cfg.Self).Upstream)
	c := api.NewClient(a.cfg, up)
	fails := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := c.PutLeafState(cctx, a.State())
		cancel()
		if err != nil {
			if fails++; fails == 5 {
				a.logf("连续 5 次没能把状态交给上游 %s：%v", up.Name, err)
			}
		} else {
			fails = 0
		}
	}
}

// ensureTunnelPorts（上游）：服务表里有该经专线入口进来、却还没分到专线端口的服务（例如加专线之前就有的），
// 补齐后作为新版本推给全网。分配结果只取决于服务表，别的节点不会算出不同的结果。
func (a *Agent) ensureTunnelPorts(ctx context.Context) {
	a.mu.Lock()
	d := a.doc
	a.mu.Unlock()
	d.Services = slices.Clone(d.Services)
	changed, full := services.AssignTunnelPorts(&d, a.cfg)
	if len(full) > 0 {
		a.logf("专线端口不够分，这些服务暂时不能从专线入口进来：%v", full)
	}
	if !changed {
		return
	}
	d.Revision = max(time.Now().UnixMilli(), d.Revision+1)
	cur, err := a.adopt(d, "")
	if err != nil {
		if !errors.Is(err, api.ErrStale) {
			a.logf("补齐专线端口失败：%v", err)
		}
		return
	}
	a.logf("已补齐专线端口，服务表版本 %d", cur.Revision)
	a.pushAll(ctx, cur)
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
			} else if a.cfg.Node(a.cfg.Self).IsLeaf() { // 专线入口上改的、当时没推到上游的，补推（上游不会来拉）
				a.mu.Lock()
				mine := a.doc
				a.mu.Unlock()
				if mine.Revision > d.Revision {
					cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
					c.PutServices(cctx, mine, a.cfg.Self)
					cancel()
				}
			}
		}
		if len(a.cfg.Leaves(a.cfg.Self)) > 0 {
			a.ensureTunnelPorts(ctx)
		}
	}
}
