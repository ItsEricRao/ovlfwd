package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"

	"github.com/ItsEricRao/ovlfwd/internal/api"
	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/probe"
	"github.com/ItsEricRao/ovlfwd/internal/sched"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

// 配色沿用 Charm（gum、huh）的紫粉风格。终端不支持颜色时 lipgloss 自动退化成纯文本。
var (
	cPurple = lipgloss.Color("99")
	cPink   = lipgloss.Color("212")
	cCream  = lipgloss.Color("230")
	cGray   = lipgloss.Color("245")
	cLine   = lipgloss.Color("238")
	cGreen  = lipgloss.Color("42")
	cYellow = lipgloss.Color("214")
	cRed    = lipgloss.Color("203")

	stBrand  = lipgloss.NewStyle().Bold(true).Foreground(cCream).Background(cPurple).Padding(0, 1)
	stTabOn  = lipgloss.NewStyle().Bold(true).Foreground(cCream).Background(cPink).Padding(0, 1)
	stTabOff = lipgloss.NewStyle().Foreground(cGray).Padding(0, 1)
	stTitle  = lipgloss.NewStyle().Bold(true).Foreground(cPink)
	stHead   = lipgloss.NewStyle().Bold(true).Foreground(cPurple)
	stBold   = lipgloss.NewStyle().Bold(true)
	stDim    = lipgloss.NewStyle().Foreground(cGray)
	stRule   = lipgloss.NewStyle().Foreground(cLine)
	stGood   = lipgloss.NewStyle().Foreground(cGreen)
	stWarn   = lipgloss.NewStyle().Foreground(cYellow)
	stBad    = lipgloss.NewStyle().Foreground(cRed)
	stErr    = lipgloss.NewStyle().Foreground(cRed).Bold(true)
	stKey    = lipgloss.NewStyle().Foreground(cPink).Bold(true)
	stBadge  = lipgloss.NewStyle().Bold(true).Foreground(cCream).Background(cPink).Padding(0, 1)
	stPanel  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cLine).Padding(0, 1)
	stDanger = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cRed).Padding(0, 1)

	nodeColors = []lipgloss.Color{"99", "212", "42", "214", "81", "203", "141"}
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

type statusKind int

const (
	stInfo statusKind = iota
	stOK
	stFail
)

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
	skind   statusKind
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

func (m *model) setStatus(k statusKind, f string, a ...any) {
	m.skind, m.status = k, fmt.Sprintf(f, a...)
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		if m.form != nil {
			return m.updateForm(msg)
		}
		return m, nil
	case tickMsg:
		return m, tea.Batch(m.fetchAll(), tick())
	case stateMsg:
		if msg.err != nil {
			m.errs[msg.node] = msg.err.Error()
		} else {
			delete(m.errs, msg.node)
			m.states[msg.node] = msg.st
		}
		return m, nil
	case docMsg:
		if msg.err != nil {
			m.docErr = msg.err.Error()
		} else {
			m.docErr = ""
			m.doc = *msg.doc
		}
		return m, nil
	case putMsg:
		switch {
		case errors.Is(msg.err, api.ErrStale):
			m.doc = *msg.doc
			if m.form != nil {
				return m, m.reopenForm("服务表刚被别处改过，已刷新，请再保存一次")
			}
			m.setStatus(stFail, "服务表刚被别处改过，已刷新，请重新操作")
		case msg.err != nil:
			if m.form != nil {
				return m, m.reopenForm(msg.err.Error())
			}
			m.setStatus(stFail, "保存失败：%v", msg.err)
		default:
			m.doc = *msg.doc
			m.form = nil
			m.setStatus(stOK, "%s，版本 %d，正在同步到其他节点", msg.what, msg.doc.Revision)
		}
		return m, nil
	case tea.KeyMsg:
		m.sel = min(m.sel, max(0, len(m.doc.Services)-1)) // 服务表可能被别处改短了
		if m.form != nil {
			return m.updateForm(msg)
		}
		return m.updateKeys(msg)
	}
	if m.form != nil { // huh 内部的消息（换栏、光标闪烁等）
		return m.updateForm(msg)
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
		m.setStatus(stInfo, "已取消")
		return m, nil
	}
	switch k.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "tab", "right", "l":
		m.tab = (m.tab + 1) % 3
	case "shift+tab", "left", "h":
		m.tab = (m.tab + 2) % 3
	case "1", "2", "3":
		m.tab = int(k.String()[0] - '1')
	case "up", "k":
		m.sel = max(0, m.sel-1)
	case "down", "j":
		m.sel = min(max(0, len(m.doc.Services)-1), m.sel+1)
	case "a":
		m.tab = 1
		return m, m.openForm(nil, -1)
	case "e", "enter":
		if m.tab == 1 && m.sel < len(m.doc.Services) {
			s := m.doc.Services[m.sel]
			return m, m.openForm(&s, m.sel)
		}
	case "d", "delete":
		if m.tab == 1 && m.sel < len(m.doc.Services) {
			m.confirm = true
			m.status = ""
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
				m.setStatus(stFail, "不能启用：%v", err)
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

// ---------- 表单（huh） ----------

type formVals struct {
	Name, Owner, Proto, Port, Target, Entries string
	PP                                        bool
}

type svcForm struct {
	idx    int // 编辑第几个；-1 为新增
	v      *formVals
	f      *huh.Form
	err    string // 整表校验或保存失败的原因
	saving bool
}

func (m *model) owners() []string {
	var os []string
	for _, n := range m.cfg.Nodes {
		if n.Public != "" && n.Public != "-" {
			os = append(os, n.Name)
		}
	}
	return os
}

func (m *model) openForm(s *services.Service, idx int) tea.Cmd {
	v := &formVals{Proto: "tcp"}
	if os := m.owners(); slices.Contains(os, m.cfg.Self) {
		v.Owner = m.cfg.Self
	} else if len(os) > 0 {
		v.Owner = os[0]
	}
	if s != nil {
		*v = formVals{Name: s.Name, Owner: s.Owner, Proto: s.Proto, Port: strconv.Itoa(s.Port),
			Target: s.Target, Entries: strings.Join(s.Entries, ","), PP: s.ProxyProtocol}
	}
	m.form = &svcForm{idx: idx, v: v}
	m.form.f = m.buildForm(v)
	m.status = ""
	return m.form.f.Init()
}

func (m *model) reopenForm(e string) tea.Cmd {
	f := m.form
	f.err, f.saving = e, false
	f.f = m.buildForm(f.v)
	return f.f.Init()
}

func validName(s string) error {
	if !services.NameRe.MatchString(strings.TrimSpace(s)) {
		return errors.New("只能用小写字母、数字和 -，最长 24 个字符")
	}
	return nil
}

func (m *model) validPort(v *formVals, s string) error {
	p, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || p < 1 || p > 65535 {
		return errors.New("填 1–65535 的数字")
	}
	for _, pr := range (services.Service{Proto: v.Proto}).Protos() {
		if m.cfg.IsReserved(pr, p) {
			return fmt.Errorf("%s %d 被保留（SSH、探测、API 或 PROXY 转发在用）", pr, p)
		}
	}
	return nil
}

func validTarget(s string) error {
	_, err := (services.Service{Target: strings.TrimSpace(s), Port: 1}).TargetAddr()
	return err
}

func (m *model) validEntries(s string) error {
	for _, e := range splitNames(s) {
		if m.cfg.Node(e) == nil {
			return fmt.Errorf("没有节点 %q", e)
		}
	}
	return nil
}

func splitNames(s string) []string {
	var out []string
	for _, e := range strings.Split(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

func (m *model) buildForm(v *formVals) *huh.Form {
	km := huh.NewDefaultKeyMap()
	km.Quit = key.NewBinding(key.WithKeys("esc", "ctrl+c"), key.WithHelp("esc", "取消"))
	f := huh.NewForm(huh.NewGroup(
		huh.NewInput().Title("名称").Placeholder("如 mc、web").CharLimit(24).
			Value(&v.Name).Validate(validName),
		huh.NewSelect[string]().Title("所在节点").Description("服务实际跑在哪台服务器上").
			Options(huh.NewOptions(m.owners()...)...).Inline(true).Value(&v.Owner),
		huh.NewSelect[string]().Title("协议").
			Options(huh.NewOptions("tcp", "udp", "tcp+udp")...).Inline(true).Value(&v.Proto),
		huh.NewInput().Title("公网端口").Description("所有入口节点都用这个端口，1–65535").Placeholder("25565").
			Value(&v.Port).Validate(func(s string) error { return m.validPort(v, s) }),
		huh.NewInput().Title("目标").Description("留空：所在节点本机同端口；内网服务器填 192.168.1.x:端口").
			Placeholder("192.168.1.4:25565").Value(&v.Target).Validate(validTarget),
		huh.NewInput().Title("入口").Description("留空：所有节点都当入口；或 n2,n4").
			Placeholder("全部").Value(&v.Entries).Validate(m.validEntries),
		huh.NewConfirm().Title("PROXY 协议 · ").
			Description("只限 tcp：入口加 PROXY v2 头，后端拿到玩家真实 IP（后端要打开 proxy-protocol）").
			Affirmative("开").Negative("关").Inline(true).Value(&v.PP).
			Validate(func(b bool) error {
				if b && v.Proto != "tcp" {
					return errors.New("PROXY 协议只支持 tcp")
				}
				return nil
			}),
	)).WithTheme(huh.ThemeCharm()).WithKeyMap(km).WithShowHelp(false)
	if m.w > 0 {
		f = f.WithWidth(min(m.w-6, 96))
	}
	return f
}

func (v *formVals) service(old *services.Service) (services.Service, error) {
	port, err := strconv.Atoi(strings.TrimSpace(v.Port))
	if err != nil {
		return services.Service{}, fmt.Errorf("端口要填数字")
	}
	s := services.Service{
		Name:          strings.TrimSpace(v.Name),
		Owner:         v.Owner,
		Proto:         v.Proto,
		Port:          port,
		Target:        strings.TrimSpace(v.Target),
		Entries:       splitNames(v.Entries),
		ProxyProtocol: v.PP,
	}
	if old != nil {
		s.Disabled = old.Disabled
	}
	return s, nil
}

func (m *model) updateForm(msg tea.Msg) (tea.Model, tea.Cmd) {
	f := m.form
	if f.saving {
		return m, nil // 等保存结果
	}
	fm, cmd := f.f.Update(msg)
	if ff, ok := fm.(*huh.Form); ok {
		f.f = ff
	}
	switch f.f.State {
	case huh.StateAborted:
		m.form = nil
		m.setStatus(stInfo, "已取消")
		return m, nil
	case huh.StateCompleted:
		return m, m.submitForm()
	}
	return m, cmd
}

// submitForm 整表校验（重名、端口冲突等单项校验查不出来的），通过就保存；不通过就带着已填的内容重新打开表单。
func (m *model) submitForm() tea.Cmd {
	f := m.form
	var old *services.Service
	if f.idx >= 0 && f.idx < len(m.doc.Services) {
		o := m.doc.Services[f.idx]
		old = &o
	}
	s, err := f.v.service(old)
	if err != nil {
		return m.reopenForm(err.Error())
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
		return m.reopenForm(err.Error())
	}
	f.err, f.saving = "", true
	if old == nil {
		m.sel = len(d.Services) - 1 // 保存成功后选中新加的这一行
	}
	return m.put(d, what)
}

// ---------- 画面 ----------

func (m *model) width() int {
	if m.w > 0 {
		return m.w
	}
	return 100
}

func (m *model) panel(title, body string) string {
	st := stPanel.Width(m.width() - 2)
	if title != "" {
		body = stTitle.Render(title) + "\n" + body
	}
	return st.Render(strings.TrimRight(body, "\n"))
}

func helpLine(pairs ...string) string {
	var parts []string
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, stKey.Render(pairs[i])+" "+stDim.Render(pairs[i+1]))
	}
	return strings.Join(parts, stRule.Render(" • "))
}

func (m *model) header() string {
	left := stBrand.Render("ovlfwd") + "  "
	for i, t := range []string{"延迟矩阵", "转发服务", "日志"} {
		l := fmt.Sprintf("%d %s", i+1, t)
		if i == m.tab {
			left += stTabOn.Render(l)
		} else {
			left += stTabOff.Render(l)
		}
		left += " "
	}
	up, all := 0, len(m.nodeNames())
	for _, n := range m.nodeNames() {
		if m.states[n] != nil && m.errs[n] == "" {
			up++
		}
	}
	nodes := stGood.Render(fmt.Sprintf("● %d/%d 节点在线", up, all))
	if up < all {
		nodes = stWarn.Render(fmt.Sprintf("● %d/%d 节点在线", up, all))
	}
	right := nodes + stDim.Render(fmt.Sprintf(" · 本机 %s · 服务表版本 %d · %s", m.cfg.Self, m.doc.Revision, time.Now().Format("15:04:05")))
	gap := max(2, m.width()-lipgloss.Width(left)-lipgloss.Width(right))
	return left + strings.Repeat(" ", gap) + right
}

func (m *model) View() string {
	var b strings.Builder
	b.WriteString(m.header() + "\n\n")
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
	if m.confirm && m.sel < len(m.doc.Services) {
		s := m.doc.Services[m.sel]
		b.WriteString(stDanger.Render(stErr.Render(fmt.Sprintf("删除 %s？", s.Name))+
			stDim.Render(fmt.Sprintf("  %s %s %d 会从所有节点撤下", s.Owner, s.Proto, s.Port))) + "\n")
	}
	switch {
	case m.status == "":
	case m.skind == stOK:
		b.WriteString(stGood.Render("✓ "+m.status) + "\n")
	case m.skind == stFail:
		b.WriteString(stErr.Render("✗ "+m.status) + "\n")
	default:
		b.WriteString(stWarn.Render(m.status) + "\n")
	}
	switch {
	case m.form != nil:
		b.WriteString(helpLine("tab/回车", "下一项", "shift+tab", "上一项", "←→", "选择", "esc", "取消"))
	case m.confirm:
		b.WriteString(helpLine("y", "确认删除", "其他键", "取消"))
	case m.tab == 1:
		b.WriteString(helpLine("↑↓", "选择", "a", "新增", "e", "编辑", "d", "删除", "空格", "启用/停用", "tab", "切换页面", "q", "退出"))
	default:
		b.WriteString(helpLine("tab/1-3", "切换页面", "a", "新增服务", "q", "退出"))
	}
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

func (m *model) nodeStyle(n string) lipgloss.Style {
	i := max(0, slices.Index(m.nodeNames(), n))
	return lipgloss.NewStyle().Bold(true).Foreground(nodeColors[i%len(nodeColors)])
}

func (m *model) viewMatrix() string {
	var b strings.Builder
	ns := m.nodeNames()
	const cw = 11
	b.WriteString(pad("", 6))
	for _, to := range ns {
		b.WriteString(lpad(stHead.Render(to), cw))
	}
	b.WriteString("\n")
	for _, from := range ns {
		b.WriteString(pad(stBold.Render(from), 6))
		for _, to := range ns {
			var c string
			switch {
			case from == to:
				c = stRule.Render("·")
			case m.states[from] == nil:
				c = stDim.Render("?")
			default:
				r := m.route(from, to)
				if r == nil || len(r.Paths) == 0 {
					c = stDim.Render("?")
				} else {
					c = cell(r.Paths[0])
					if r.Current != "" {
						c += stKey.Render("*")
					}
				}
			}
			b.WriteString(lpad(c, cw))
		}
		if e, ok := m.errs[from]; ok {
			b.WriteString("  " + stErr.Render("✗ 连不上："+shorten(e, 40)))
		}
		b.WriteString("\n")
	}
	b.WriteString("\n" + stGood.Render("●") + stDim.Render(" <150  ") + stWarn.Render("●") + stDim.Render(" 150–250 或有丢包  ") +
		stBad.Render("●") + stDim.Render(" ≥250 或丢包 ≥10%  ") + stKey.Render("*") + stDim.Render(" 走中转  ") +
		stBad.Render("断") + stDim.Render(" 不通"))
	out := m.panel("直连往返延迟 · ms · 行 → 列 · 最近 10 次中位数", b.String()) + "\n"

	var r strings.Builder
	any := false
	for _, from := range ns {
		st := m.states[from]
		if st == nil {
			continue
		}
		for _, rt := range st.Routes {
			if rt.Current == "" && rt.Candidate == nil {
				continue
			}
			any = true
			cur := pathOf(rt, rt.Current)
			line := pad(m.nodeStyle(from).Render(from), 5) + stDim.Render("→ ") + pad(m.nodeStyle(rt.Dest).Render(rt.Dest), 5) +
				pad(stKey.Render(sched.Label(rt.Current)), 9) + pad(cell(cur)+stDim.Render(" ms"), 10) +
				stDim.Render("直连 "+fmtMs(rt.Paths[0].Median)+" ms")
			if rt.SinceS >= 0 {
				line += stDim.Render(" · 已 " + dur(rt.SinceS))
			}
			if rt.Candidate != nil {
				c := pathOf(rt, *rt.Candidate)
				line += stWarn.Render(fmt.Sprintf(" · 准备换到%s（%s ms）", sched.Label(*rt.Candidate), fmtMs(c.Median)))
			}
			r.WriteString(line + "\n")
		}
	}
	if !any {
		r.WriteString(stGood.Render("✓ 全部直连") + "\n")
	}
	for _, n := range ns {
		if st := m.states[n]; st != nil && st.ApplyErr != "" {
			r.WriteString(stErr.Render(fmt.Sprintf("✗ %s 规则下发失败：%s", n, shorten(st.ApplyErr, 80))) + "\n")
		}
	}
	return out + m.panel("当前选路 · 只列走中转或准备切换的", r.String())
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
		b.WriteString(stErr.Render("✗ 读取本机服务表失败："+shorten(m.docErr, 80)) + "\n\n")
	}
	cols := []int{2, 14, 7, 15, 7, 22, 14, 8}
	hdr := []string{"", "名称", "所在", "协议", "端口", "目标", "入口", "状态"}
	total := 0
	for i, h := range hdr {
		b.WriteString(pad(stHead.Render(h), cols[i]))
		total += cols[i]
	}
	b.WriteString("\n" + stRule.Render(strings.Repeat("─", min(total, m.width()-6))) + "\n")
	if len(m.doc.Services) == 0 {
		b.WriteString(stDim.Render("还没有服务。按 ") + stKey.Render("a") + stDim.Render(" 新增：选一台服务器上的端口，发布到整个网络。"))
		return m.panel("转发服务", b.String())
	}
	for i, s := range m.doc.Services {
		mark, name := "", s.Name
		if i == m.sel {
			mark, name = stKey.Render("▌"), stBold.Render(s.Name)
		}
		proto := s.Proto
		if s.ProxyProtocol {
			proto += " " + stBadge.Render("PROXY")
		}
		tgt := s.Target
		if tgt == "" {
			tgt = stDim.Render("本机")
		}
		ent := config.JoinNames(s.Entries)
		if len(s.Entries) == 0 {
			ent = stDim.Render(ent)
		}
		state := stGood.Render("● 启用")
		if s.Disabled {
			state = stDim.Render("○ 停用")
			name = stDim.Render(s.Name)
		}
		row := []string{mark, name, m.nodeStyle(s.Owner).Render(s.Owner), proto, strconv.Itoa(s.Port), tgt, ent, state}
		for j, c := range row {
			b.WriteString(pad(c, cols[j]))
		}
		b.WriteString("\n")
	}
	out := m.panel("转发服务", b.String())
	if m.sel >= len(m.doc.Services) {
		return out
	}

	s := m.doc.Services[m.sel]
	var d strings.Builder
	if s.ProxyProtocol {
		var conns []string
		for _, n := range m.nodeNames() {
			if st := m.states[n]; st != nil && st.Proxy[s.Name] > 0 {
				conns = append(conns, fmt.Sprintf("%s %d", n, st.Proxy[s.Name]))
			}
		}
		cs := stDim.Render("无")
		if len(conns) > 0 {
			cs = stBold.Render(strings.Join(conns, " · "))
		}
		d.WriteString(stBadge.Render("PROXY") + stDim.Render(" 入口在用户态转发并加 PROXY v2 头，后端要打开 proxy-protocol · 当前连接 ") + cs + "\n\n")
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
			line = pad(stKey.Render(sched.Label(r.Current)), 9) + cell(cur) + stDim.Render(" ms")
			if r.Current != "" {
				line += stDim.Render(fmt.Sprintf("（直连 %s ms）", fmtMs(r.Paths[0].Median)))
			}
			var alts []string
			for _, p := range r.Paths {
				if p.Via != r.Current {
					alts = append(alts, stDim.Render(p.Label+" ")+cell(p))
				}
			}
			if len(alts) > 0 {
				line += stDim.Render("   其他 ") + strings.Join(alts, stRule.Render(" · "))
			}
		}
		d.WriteString(pad(m.nodeStyle(n).Render(n), 6) + line + "\n")
	}
	return out + "\n" + m.panel(fmt.Sprintf("%s · 各入口怎么到 %s", s.Name, s.Owner), d.String())
}

func (m *model) viewLogs() string {
	var lines []string
	for _, n := range m.nodeNames() {
		if st := m.states[n]; st != nil {
			for _, e := range st.Events {
				if len(e) > 9 {
					lines = append(lines, e[:9]+"\x00"+n+"\x00"+e[9:])
				}
			}
		}
	}
	slices.Sort(lines)
	keep := max(5, m.h-8)
	if len(lines) > keep {
		lines = lines[len(lines)-keep:]
	}
	if len(lines) == 0 {
		return m.panel("日志 · 所有节点", stDim.Render("还没有日志"))
	}
	for i, l := range lines {
		p := strings.SplitN(l, "\x00", 3)
		lines[i] = stDim.Render(p[0]) + pad(m.nodeStyle(p[1]).Render(p[1]), 5) + p[2]
	}
	return m.panel("日志 · 所有节点", strings.Join(lines, "\n"))
}

func (m *model) viewForm() string {
	f := m.form
	title := "新增服务"
	if f.idx >= 0 {
		title = "编辑服务"
	}
	var b strings.Builder
	b.WriteString(stDim.Render("把一台服务器上的端口发布到整个网络，所有入口节点的公网同一端口都会转发过去") + "\n\n")
	if f.saving {
		b.WriteString(stWarn.Render("保存中…"))
	} else {
		b.WriteString(f.f.View())
	}
	if f.err != "" {
		b.WriteString("\n" + stErr.Render("✗ "+f.err))
	}
	return m.panel(title, b.String())
}
