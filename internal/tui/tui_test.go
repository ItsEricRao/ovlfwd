package tui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/ItsEricRao/ovlfwd/internal/api"
	"github.com/ItsEricRao/ovlfwd/internal/config"
	"github.com/ItsEricRao/ovlfwd/internal/services"
)

func testCfg(self string) *config.Config {
	c := &config.Config{Self: self, WAN: "eth0", Token: "t", Nodes: []config.Node{
		{Name: "n1", ID: 1, Public: "203.0.113.1", Overlay: "10.99.0.1", Relay: true},
		{Name: "n2", ID: 2, Public: "203.0.113.2", Overlay: "10.99.0.2", Relay: true},
		{Name: "n3", ID: 3, Public: "203.0.113.3", Overlay: "10.99.0.3", Relay: false},
		{Name: "n4", ID: 4, Public: "203.0.113.4", Overlay: "10.99.0.4", Relay: true},
		{Name: "n6", ID: 6, Public: "-", Overlay: "10.99.0.6"},
	}, Reserved: []config.PortRange{{Proto: "udp", From: 40000, To: 40099}, {Proto: "tcp", From: 22, To: 22}}}
	c.Defaults()
	return c
}

// 假 agent：只实现服务表的读写和版本检查
type fakeAgent struct {
	mu  sync.Mutex
	doc services.Doc
	cfg *config.Config
}

func (f *fakeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	if err := api.Verify("t", r, body, time.Now()); err != nil {
		http.Error(w, "unauthorized: "+err.Error(), 401)
		return
	}
	switch r.Method {
	case "GET":
		api.WriteJSON(w, 200, f.doc)
	case "PUT":
		var d services.Doc
		json.Unmarshal(body, &d)
		if err := services.Validate(d, f.cfg); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if d.Revision <= f.doc.Revision {
			api.WriteJSON(w, 409, f.doc)
			return
		}
		f.doc = d
		api.WriteJSON(w, 200, d)
	}
}

func keys(m *model, ks ...tea.KeyMsg) tea.Cmd {
	var last tea.Cmd
	for _, k := range ks {
		_, last = m.Update(k)
	}
	return last
}

func runes(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

var (
	kTab   = tea.KeyMsg{Type: tea.KeyTab}
	kRight = tea.KeyMsg{Type: tea.KeyRight}
	kEnter = tea.KeyMsg{Type: tea.KeyEnter}
)

// 执行命令并把结果送回 Update（模拟 bubbletea 的运行循环）
func exec1(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("期望得到一个保存命令")
	}
	m.Update(cmd())
}

func TestTUIForm(t *testing.T) {
	cfg := testCfg("n1")
	fa := &fakeAgent{cfg: cfg}
	srv := httptest.NewServer(fa)
	defer srv.Close()
	m := &model{cfg: cfg, states: map[string]*api.State{}, errs: map[string]string{},
		local: &api.Client{Node: "n1", Base: srv.URL, Token: "t", HTTP: srv.Client()}}

	// 新增：按 a 打开 huh 表单，在第一栏（名称）打字会写进表单的值
	keys(m, runes("a"))
	if m.form == nil {
		t.Fatal("按 a 应打开表单")
	}
	keys(m, runes("mc"))
	if m.form.v.Name != "mc" {
		t.Fatalf("在名称栏打字应写进表单，得到 %q", m.form.v.Name)
	}
	if m.form.v.Owner != "n1" || m.form.v.Proto != "tcp" {
		t.Fatalf("新增时所在节点默认本机、协议默认 tcp，得到 %+v", *m.form.v)
	}
	// 其余栏直接填值再提交（huh 的换栏交互由 huh 自己负责）
	m.form.v.Owner, m.form.v.Port, m.form.v.Target = "n2", "25565", "192.168.1.20:25565"
	exec1(t, m, m.submitForm())
	if m.form != nil || len(fa.doc.Services) != 1 {
		t.Fatalf("保存后表单应关闭、agent 收到 1 个服务；表单 %v，agent %+v", m.form, fa.doc)
	}
	got := fa.doc.Services[0]
	if got.Name != "mc" || got.Owner != "n2" || got.Proto != "tcp" || got.Port != 25565 || got.Target != "192.168.1.20:25565" || len(got.Entries) != 0 || got.ProxyProtocol {
		t.Fatalf("服务内容不对：%+v", got)
	}

	// 编辑：表单带出原来的值；打开 PROXY 协议后保存
	m.tab, m.sel = 1, 0
	keys(m, runes("e"))
	if m.form == nil || m.form.idx != 0 || m.form.v.Name != "mc" || m.form.v.Port != "25565" || m.form.v.Owner != "n2" {
		t.Fatalf("编辑应带出原值：%+v", m.form)
	}
	m.form.v.PP = true
	exec1(t, m, m.submitForm())
	if !fa.doc.Services[0].ProxyProtocol {
		t.Fatalf("PROXY 协议应已打开：%+v", fa.doc.Services[0])
	}
	if v := m.View(); !strings.Contains(v, "PROXY") {
		t.Fatalf("服务表里应看到 PROXY 徽章：\n%s", v)
	}

	// 非法输入：逐项校验先拦；整表校验不过时表单带着原值重新打开、显示原因、不提交
	keys(m, runes("a"))
	if m.validPort(m.form.v, "22") == nil || m.validPort(m.form.v, "7781") == nil || m.validPort(m.form.v, "abc") == nil {
		t.Fatal("端口 22、7781、abc 都应被逐项校验拒绝")
	}
	if validName("MC") == nil || validTarget("10.10.10") == nil || m.validEntries("n2,nope") == nil {
		t.Fatal("非法名称、目标、入口应被逐项校验拒绝")
	}
	*m.form.v = formVals{Name: "ssh", Owner: "n1", Proto: "tcp", Port: "22"}
	m.submitForm()
	if m.form == nil || m.form.saving || !strings.Contains(m.form.err, "保留") || m.form.v.Name != "ssh" || len(fa.doc.Services) != 1 {
		t.Fatalf("端口 22 应在本地被拒并保留已填内容，form=%+v", m.form)
	}
	*m.form.v = formVals{Name: "mc", Owner: "n1", Proto: "tcp", Port: "8080"}
	m.submitForm()
	if m.form == nil || !strings.Contains(m.form.err, "重复") {
		t.Fatalf("重名应被整表校验拒绝，form=%+v", m.form)
	}
	*m.form.v = formVals{Name: "be", Owner: "n1", Proto: "udp", Port: "19132", PP: true}
	m.submitForm()
	if m.form == nil || !strings.Contains(m.form.err, "tcp") {
		t.Fatalf("udp + PROXY 应被拒，form=%+v", m.form)
	}
	if v := m.View(); !strings.Contains(v, "新增服务") || !strings.Contains(v, "名称") {
		t.Fatalf("表单画面异常：\n%s", v)
	}
	keys(m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.form != nil {
		t.Fatal("esc 应取消表单")
	}

	// 空格停用、d+y 删除
	m.tab = 1
	if m.sel != 0 {
		t.Fatalf("新增失败后选中行应仍指向已有的服务，得到 %d", m.sel)
	}
	keys(m, runes("d"))
	if v := m.View(); !strings.Contains(v, "删除 mc？") {
		t.Fatalf("按 d 应显示删除确认：\n%s", v)
	}
	keys(m, runes("n"))
	if len(fa.doc.Services) != 1 {
		t.Fatal("d 之后按其他键应取消删除")
	}
	exec1(t, m, keys(m, runes(" ")))
	if !fa.doc.Services[0].Disabled {
		t.Fatal("空格应停用服务")
	}
	keys(m, runes("d"))
	exec1(t, m, keys(m, runes("y")))
	if len(fa.doc.Services) != 0 {
		t.Fatal("d+y 应删除服务")
	}

	// 画面能渲染、不崩
	for tab := range 3 {
		m.tab = tab
		if v := m.View(); !strings.Contains(v, "延迟矩阵") {
			t.Fatalf("第 %d 页渲染异常", tab)
		}
	}
}
