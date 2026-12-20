package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/ItsEricRao/ovlfwd/internal/api"
	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/probe"
	"github.com/ItsEricRao/ovlfwd/internal/sched"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

var (
	stTitle  = lipgloss.NewStyle().Bold(true)
	stTabOn  = lipgloss.NewStyle().Bold(true).Reverse(true).Padding(0, 1)
	stTabOff = lipgloss.NewStyle().Padding(0, 1).Faint(true)
	stDim    = lipgloss.NewStyle().Faint(true)
	stGood   = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	stWarn   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	stBad    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	stSel    = lipgloss.NewStyle().Reverse(true)
	stErr    = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
	stHelp   = lipgloss.NewStyle().Faint(true)
)

func pad(s string, n int) string {
	if w := lipgloss.Width(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

func lpad(s string, n int) string {
	if w := lipgloss.Width(s); w < n {
		return strings.Repeat(" ", n-w) + s
	}
	return s
}

type tickMsg time.Time
type stateMsg struct {
	node string
	st   *api.State
	err  error
}
type docMsg struct {
	doc *services.Doc
	err error
}
type putMsg struct {
	doc  *services.Doc
	err  error
	what string
}

type model struct {
	cfg     *config.Config
	clients []*api.Client
	local   *api.Client
	states  map[string]*api.State
	errs    map[string]string
	doc     services.Doc
	docErr  string
	tab     int
	sel     int
	form    *svcForm
	confirm bool
	status  string
	w, h    int
}

func Run(cfg *config.Config) error {
	m := &model{cfg: cfg, states: map[string]*api.State{}, errs: map[string]string{}}
	for _, n := range cfg.Nodes {
		if api.Host(cfg, n) == "" {
			continue
		}
		c := api.NewClient(cfg, n)
		m.clients = append(m.clients, c)
		if n.Name == cfg.Self {
			m.local = c
		}
	}
	if m.local == nil {
		return fmt.Errorf("找不到本机 %s 的 API 地址", cfg.Self)
	}
	_, err := tea.NewProgram(m, tea.WithAltScreen()).Run()
	return err
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *model) fetchAll() tea.Cmd {
	var cmds []tea.Cmd
	for _, c := range m.clients {
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			st, err := c.State(ctx)
			return stateMsg{c.Node, st, err}
		})
	}
	cmds = append(cmds, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		d, err := m.local.Services(ctx)
		return docMsg{d, err}
	})
	return tea.Batch(cmds...)
}

func (m *model) Init() tea.Cmd { return tea.Batch(m.fetchAll(), tick()) }

func (m *model) put(d services.Doc, what string) tea.Cmd {
	d.Revision = max(time.Now().UnixMilli(), m.doc.Revision+1)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := m.local.PutServices(ctx, d, "")
		return putMsg{out, err, what}
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case tickMsg:
		return m, tea.Batch(m.fetchAll(), tick())
	case stateMsg:
		if msg.err != nil {
			m.errs[msg.node] = msg.err.Error()
		} else {
			delete(m.errs, msg.node)
			m.states[msg.node] = msg.st
		}
	case docMsg:
		if msg.err != nil {
			m.docErr = msg.err.Error()
		} else {
			m.docErr = ""
			m.doc = *msg.doc
		}
	case putMsg:
		switch {
		case errors.Is(msg.err, api.ErrStale):
			m.doc = *msg.doc
			m.status = "服务表刚被别处改过，已刷新，请重新操作"
		case msg.err != nil:
			if m.form != nil {
				m.form.err = msg.err.Error()
				return m, nil
			}
			m.status = "保存失败：" + msg.err.Error()
		default:
			m.doc = *msg.doc
			m.form = nil
			m.status = fmt.Sprintf("%s，版本 %d，正在同步到其他节点", msg.what, msg.doc.Revision)
		}
	case tea.KeyMsg:
		m.sel = min(m.sel, max(0, len(m.doc.Services)-1)) // 服务表可能被别处改短了
		if m.form != nil {
			return m.updateForm(msg)
		}
		return m.updateKeys(msg)
	}
	return m, nil
}

func (m *model) updateKeys(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.confirm {
		m.confirm = false
		if k.String() == "y" && m.sel < len(m.doc.Services) {
			d := m.cloneDoc()
			name := d.Services[m.sel].Name
			d.Services = slices.Delete(d.Services, m.sel, m.sel+1)
			m.sel = max(0, m.sel-1)
			return m, m.put(d, "已删除 "+name)
		}
		m.status = "已取消"
		return m, nil
	}
	switch k.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "tab":
		m.tab = (m.tab + 1) % 3
	case "shift+tab":
		m.tab = (m.tab + 2) % 3
	case "1", "2", "3":
		m.tab = int(k.String()[0] - '1')
	case "up", "k":
		m.sel = max(0, m.sel-1)
	case "down", "j":
		m.sel = min(max(0, len(m.doc.Services)-1), m.sel+1)
	case "a":
		m.tab = 1
		m.form = newForm(m.cfg, nil, -1)
		m.status = ""
	case "e", "enter":
		if m.tab == 1 && m.sel < len(m.doc.Services) {
			s := m.doc.Services[m.sel]
			m.form = newForm(m.cfg, &s, m.sel)
			m.status = ""
		}
	case "d", "delete":
		if m.tab == 1 && m.sel < len(m.doc.Services) {
			m.confirm = true
			m.status = fmt.Sprintf("删除 %s？按 y 确认，其他键取消", m.doc.Services[m.sel].Name)
		}
	case " ":
		if m.tab == 1 && m.sel < len(m.doc.Services) {
			d := m.cloneDoc()
			s := &d.Services[m.sel]
			s.Disabled = !s.Disabled
			what := "已启用 " + s.Name
			if s.Disabled {
				what = "已停用 " + s.Name
			}
			if err := services.Validate(d, m.cfg); err != nil {
				m.status = "不能启用：" + err.Error()
				return m, nil
			}
			return m, m.put(d, what)
		}
	}
	return m, nil
}

func (m *model) cloneDoc() services.Doc {
	d := m.doc
	d.Services = slices.Clone(m.doc.Services)
	return d
}

// ---------- 表单 ----------

type svcForm struct {
	idx    int // 编辑第几个；-1 为新增
	field  int
	inputs [7]textinput.Model // 0 名称 1 所在节点（选择） 2 协议（选择） 3 端口 4 目标 5 入口 6 PROXY 协议（选择）
	owners []string
	owner  int
	protos []string
	proto  int
	pp     int // 0 关 1 开
	err    string
}

var formLabels = [7]string{"名称", "所在节点", "协议", "公网端口", "目标", "入口", "PROXY 协议"}

var ppOpts = []string{"关", "开（只限 tcp，后端拿到玩家真实 IP）"}

func isSelector(field int) bool { return field == 1 || field == 2 || field == 6 }

func newForm(cfg *config.Config, s *services.Service, idx int) *svcForm {
	f := &svcForm{idx: idx, protos: []string{"tcp", "udp", "tcp+udp"}}
	for _, n := range cfg.Nodes {
		if n.Public != "" && n.Public != "-" {
			f.owners = append(f.owners, n.Name)
		}
	}
	ph := [7]string{"如 mc、web", "", "", "1–65535", "留空：所在节点本机同端口；或 192.168.1.20:25565", "留空：所有节点；或 n2,n4", ""}
	for i := range f.inputs {
		t := textinput.New()
		t.Placeholder = ph[i]
		t.CharLimit = 64
		t.Width = 48
		f.inputs[i] = t
	}
	if s != nil {
		f.inputs[0].SetValue(s.Name)
		f.owner = max(0, slices.Index(f.owners, s.Owner))
		f.proto = max(0, slices.Index(f.protos, s.Proto))
		f.inputs[3].SetValue(strconv.Itoa(s.Port))
		f.inputs[4].SetValue(s.Target)
		f.inputs[5].SetValue(strings.Join(s.Entries, ","))
		if s.ProxyProtocol {
			f.pp = 1
		}
	}
	f.focus()
	return f
}

func (f *svcForm) focus() {
	for i := range f.inputs {
		if i == f.field {
			f.inputs[i].Focus()
		} else {
			f.inputs[i].Blur()
		}
	}
}

func (f *svcForm) service(old *services.Service) (services.Service, error) {
	port, err := strconv.Atoi(strings.TrimSpace(f.inputs[3].Value()))
	if err != nil {
		return services.Service{}, fmt.Errorf("端口要填数字")
	}
	s := services.Service{
		Name:   strings.TrimSpace(f.inputs[0].Value()),
		Owner:  f.owners[f.owner],
		Proto:  f.protos[f.proto],
		Port:   port,
		Target: strings.TrimSpace(f.inputs[4].Value()),

		ProxyProtocol: f.pp == 1,
	}
	for _, e := range strings.Split(f.inputs[5].Value(), ",") {
		if e = strings.TrimSpace(e); e != "" {
			s.Entries = append(s.Entries, e)
		}
	}
	if old != nil {
		s.Disabled = old.Disabled
	}
	return s, nil
}

func (m *model) updateForm(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	f := m.form
	switch k.String() {
	case "esc":
		m.form = nil
		m.status = "已取消"
		return m, nil
	case "tab", "down":
		f.field = (f.field + 1) % len(formLabels)
		f.focus()
		return m, nil
	case "shift+tab", "up":
		f.field = (f.field + len(formLabels) - 1) % len(formLabels)
		f.focus()
		return m, nil
	case "left", "right":
		d := 1
		if k.String() == "left" {
			d = -1
		}
		switch f.field {
		case 1:
			f.owner = (f.owner + d + len(f.owners)) % len(f.owners)
			return m, nil
		case 2:
			f.proto = (f.proto + d + len(f.protos)) % len(f.protos)
			return m, nil
		case 6:
			f.pp = 1 - f.pp
			return m, nil
		}
	case "enter", "ctrl+s":
		var old *services.Service
		if f.idx >= 0 && f.idx < len(m.doc.Services) {
			o := m.doc.Services[f.idx]
			old = &o
		}
		s, err := f.service(old)
		if err != nil {
			f.err = err.Error()
			return m, nil
		}
		d := m.cloneDoc()
		what := "已添加 " + s.Name
		if old != nil {
			d.Services[f.idx] = s
			what = "已修改 " + s.Name
		} else {
			d.Services = append(d.Services, s)
		}
		if err := services.Validate(d, m.cfg); err != nil {
			f.err = err.Error()
			return m, nil
		}
		f.err = ""
		if old == nil {
			m.sel = len(d.Services) - 1 // 保存成功后选中新加的这一行
		}
		return m, m.put(d, what)
	}
	if isSelector(f.field) {
		return m, nil
	}
	var cmd tea.Cmd
	f.inputs[f.field], cmd = f.inputs[f.field].Update(k)
	return m, cmd
}

// ---------- 画面 ----------

func (m *model) View() string {
	var b strings.Builder
	tabs := []string{"1 延迟矩阵", "2 转发服务", "3 日志"}
	for i, t := range tabs {
		if i == m.tab {
			b.WriteString(stTabOn.Render(t))
		} else {
			b.WriteString(stTabOff.Render(t))
		}
	}
	b.WriteString(stDim.Render(fmt.Sprintf("   ovlfwd · 本机 %s · 服务表版本 %d · %s", m.cfg.Self, m.doc.Revision, time.Now().Format("15:04:05"))))
	b.WriteString("\n\n")
	switch {
	case m.form != nil:
		b.WriteString(m.viewForm())
	case m.tab == 0:
		b.WriteString(m.viewMatrix())
	case m.tab == 1:
		b.WriteString(m.viewServices())
	default:
		b.WriteString(m.viewLogs())
	}
	b.WriteString("\n")
	if m.status != "" {
		b.WriteString(stWarn.Render(m.status) + "\n")
	}
	help := "tab/1-3 切换页面 · a 新增服务 · q 退出"
	if m.tab == 1 && m.form == nil {
		help = "↑↓ 选择 · a 新增 · e/回车 编辑 · d 删除 · 空格 启用/停用 · tab 切换页面 · q 退出"
	}
	if m.form != nil {
		help = "tab/↑↓ 换栏 · ←→ 选择节点、协议、PROXY 协议 · 回车 保存 · esc 取消"
	}
	b.WriteString(stHelp.Render(help))
	return b.String()
}

func (m *model) route(from, to string) *sched.RouteState {
	st := m.states[from]
	if st == nil {
		return nil
	}
	for i := range st.Routes {
		if st.Routes[i].Dest == to {
			return &st.Routes[i]
		}
	}
	return nil
}

func fmtMs(v float64) string {
	if v < 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f", v)
}

// cell 显示一条路径的延迟：中位数（丢包率），按延迟着色。
func cell(p probe.Stats) string {
	switch p.State {
	case "down":
		return stBad.Render("断")
	case "warming":
		if p.Median < 0 {
			return stDim.Render("…")
		}
	}
	s := fmtMs(p.Median)
	if p.Loss > 0 {
		s += fmt.Sprintf("(%.0f%%)", p.Loss*100)
	}
	switch {
	case p.Loss >= 0.1 || p.Median >= 250:
		return stBad.Render(s)
	case p.Loss > 0 || p.Median >= 150:
		return stWarn.Render(s)
	default:
		return stGood.Render(s)
	}
}

func (m *model) nodeNames() []string {
	var ns []string
	for _, n := range m.cfg.Nodes {
		if n.Public != "" && n.Public != "-" {
			ns = append(ns, n.Name)
		}
	}
	return ns
}

func (m *model) viewMatrix() string {
	var b strings.Builder
	ns := m.nodeNames()
	const cw = 11
	b.WriteString(stTitle.Render("直连往返延迟（ms，行 → 列，最近 10 次中位数，括号内为丢包）") + "\n")
	b.WriteString(pad("", 8))
	for _, to := range ns {
		b.WriteString(lpad(to, cw))
	}
	b.WriteString("\n")
	for _, from := range ns {
		b.WriteString(pad(from, 8))
		for _, to := range ns {
			var c string
			switch {
			case from == to:
				c = stDim.Render("—")
			case m.states[from] == nil:
				c = stDim.Render("?")
			default:
				r := m.route(from, to)
				if r == nil || len(r.Paths) == 0 {
					c = stDim.Render("?")
				} else {
					c = cell(r.Paths[0])
					if r.Current != "" {
						c += stWarn.Render("*")
					}
				}
			}
			b.WriteString(lpad(c, cw))
		}
		if e, ok := m.errs[from]; ok {
			b.WriteString("  " + stErr.Render("连不上："+shorten(e, 40)))
		}
		b.WriteString("\n")
	}
	b.WriteString(stDim.Render("  * 表示这一对当前走中转") + "\n\n")

	b.WriteString(stTitle.Render("当前选路（只列走中转或准备切换的）") + "\n")
	any := false
	for _, from := range ns {
		st := m.states[from]
		if st == nil {
			continue
		}
		for _, r := range st.Routes {
			if r.Current == "" && r.Candidate == nil {
				continue
			}
			any = true
			cur := pathOf(r, r.Current)
			line := fmt.Sprintf("  %s → %s：%s %s ms（直连 %s ms）", from, r.Dest, sched.Label(r.Current), fmtMs(cur.Median), fmtMs(r.Paths[0].Median))
			if r.SinceS >= 0 {
				line += fmt.Sprintf("，已 %s", dur(r.SinceS))
			}
			if r.Candidate != nil {
				c := pathOf(r, *r.Candidate)
				line += stWarn.Render(fmt.Sprintf("；准备换到%s（%s ms）", sched.Label(*r.Candidate), fmtMs(c.Median)))
			}
			b.WriteString(line + "\n")
		}
	}
	if !any {
		b.WriteString(stDim.Render("  全部直连") + "\n")
	}
	for _, n := range ns {
		if st := m.states[n]; st != nil && st.ApplyErr != "" {
			b.WriteString(stErr.Render(fmt.Sprintf("  %s 规则下发失败：%s", n, shorten(st.ApplyErr, 80))) + "\n")
		}
	}
	return b.String()
}

func pathOf(r sched.RouteState, via string) probe.Stats {
	for _, p := range r.Paths {
		if p.Via == via {
			return p
		}
	}
	return probe.Stats{Median: -1}
}

func dur(s int) string {
	switch {
	case s < 120:
		return fmt.Sprintf("%d 秒", s)
	case s < 7200:
		return fmt.Sprintf("%d 分钟", s/60)
	default:
		return fmt.Sprintf("%d 小时", s/3600)
	}
}

func shorten(s string, n int) string {
	r := []rune(strings.ReplaceAll(s, "\n", " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (m *model) viewServices() string {
	var b strings.Builder
	if m.docErr != "" {
		b.WriteString(stErr.Render("读取本机服务表失败："+shorten(m.docErr, 80)) + "\n\n")
	}
	cols := []int{14, 8, 11, 7, 24, 16, 6}
	hdr := []string{"名称", "所在", "协议", "端口", "目标", "入口", "状态"}
	for i, h := range hdr {
		b.WriteString(stTitle.Render(pad(h, cols[i])))
	}
	b.WriteString("\n")
	if len(m.doc.Services) == 0 {
		b.WriteString(stDim.Render("  还没有服务。按 a 新增：选一台服务器上的端口，发布到整个网络。") + "\n")
		return b.String()
	}
	for i, s := range m.doc.Services {
		tgt := s.Target
		if tgt == "" {
			tgt = "本机"
		}
		state := "启用"
		if s.Disabled {
			state = "停用"
		}
		proto := s.Proto
		if s.ProxyProtocol {
			proto += "+PROXY"
		}
		row := []string{s.Name, s.Owner, proto, strconv.Itoa(s.Port), tgt, config.JoinNames(s.Entries), state}
		var line strings.Builder
		for j, c := range row {
			line.WriteString(pad(shorten(c, cols[j]-1), cols[j]))
		}
		l := line.String()
		switch {
		case i == m.sel:
			l = stSel.Render(l)
		case s.Disabled:
			l = stDim.Render(l)
		}
		b.WriteString(l + "\n")
	}
	if m.sel < len(m.doc.Services) {
		s := m.doc.Services[m.sel]
		b.WriteString("\n" + stTitle.Render(fmt.Sprintf("%s：各入口怎么到 %s", s.Name, s.Owner)) + "\n")
		if s.ProxyProtocol {
			var conns []string
			for _, n := range m.nodeNames() {
				if st := m.states[n]; st != nil && st.Proxy[s.Name] > 0 {
					conns = append(conns, fmt.Sprintf("%s %d", n, st.Proxy[s.Name]))
				}
			}
			cs := "无"
			if len(conns) > 0 {
				cs = strings.Join(conns, " · ")
			}
			b.WriteString(stDim.Render("  PROXY 协议：入口在用户态转发并加 PROXY v2 头，后端要打开 proxy-protocol。当前连接：") + cs + "\n")
		}
		for _, n := range m.nodeNames() {
			var line string
			switch {
			case n == s.Owner:
				line = stDim.Render("所在节点")
			case !s.IsEntry(n):
				line = stDim.Render("不是入口（仍可给别人中转）")
			case m.states[n] == nil:
				line = stDim.Render("状态未知")
			default:
				r := m.route(n, s.Owner)
				if r == nil {
					line = stDim.Render("没有路由")
					break
				}
				cur := pathOf(*r, r.Current)
				line = fmt.Sprintf("%s  %s ms", sched.Label(r.Current), cell(cur))
				if r.Current != "" {
					line += stDim.Render(fmt.Sprintf("（直连 %s ms）", fmtMs(r.Paths[0].Median)))
				}
				var alts []string
				for _, p := range r.Paths {
					if p.Via != r.Current {
						alts = append(alts, fmt.Sprintf("%s %s", p.Label, cell(p)))
					}
				}
				if len(alts) > 0 {
					line += stDim.Render("   其他：") + strings.Join(alts, stDim.Render(" · "))
				}
			}
			b.WriteString("  " + pad(n, 6) + line + "\n")
		}
	}
	return b.String()
}

func (m *model) viewLogs() string {
	var lines []string
	for _, n := range m.nodeNames() {
		if st := m.states[n]; st != nil {
			for _, e := range st.Events {
				if len(e) > 9 {
					lines = append(lines, e[:9]+pad(n, 5)+e[9:])
				}
			}
		}
	}
	slices.Sort(lines)
	keep := max(5, m.h-6)
	if len(lines) > keep {
		lines = lines[len(lines)-keep:]
	}
	if len(lines) == 0 {
		return stDim.Render("还没有日志")
	}
	return strings.Join(lines, "\n")
}

func (m *model) viewForm() string {
	f := m.form
	var b strings.Builder
	title := "新增服务"
	if f.idx >= 0 {
		title = "编辑服务"
	}
	b.WriteString(stTitle.Render(title) + stDim.Render("：把一台服务器上的端口发布到整个网络，所有入口节点的公网同一端口都会转发过去") + "\n\n")
	for i, l := range formLabels {
		mark := "  "
		if i == f.field {
			mark = stWarn.Render("▸ ")
		}
		var v string
		switch i {
		case 1:
			v = selector(f.owners, f.owner, i == f.field)
		case 2:
			v = selector(f.protos, f.proto, i == f.field)
		case 6:
			v = selector(ppOpts, f.pp, i == f.field)
		default:
			v = f.inputs[i].View()
		}
		b.WriteString(mark + pad(l, 10) + v + "\n")
	}
	if f.err != "" {
		b.WriteString("\n" + stErr.Render(f.err) + "\n")
	}
	return b.String()
}

func selector(opts []string, cur int, focused bool) string {
	var parts []string
	for i, o := range opts {
		if i == cur {
			if focused {
				parts = append(parts, stSel.Render(" "+o+" "))
			} else {
				parts = append(parts, stTitle.Render("["+o+"]"))
			}
		} else {
			parts = append(parts, stDim.Render(" "+o+" "))
		}
	}
	return strings.Join(parts, " ")
}
