package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func p52WorkMergeM1Projection(frozen bool, mode string) Projection {
	return Projection{
		ActiveSessionID: "s-1",
		Sessions: []SessionProjection{{
			ID: "s-1", Dir: `E:\repo`, Frozen: frozen, DefaultRole: "analyst",
			Model: "model-a", DriverID: "dsh-a", WorkMerge: mode,
		}},
		RoleTemplates: []RoleTemplateSummary{{ID: "analyst", Enabled: true}, {ID: "coder", Enabled: true}},
		Discovery:     p7UIProjection(false).Discovery,
	}
}

func p52WorkMergeNoSessionProjection(base Projection) Projection {
	base.ActiveSessionID = ""
	base.Sessions = nil
	return base
}

func newP52WorkMergeM1Engine(frozen bool, mode string) *fakeM1Engine {
	eng := &fakeM1Engine{proj: p52WorkMergeM1Projection(frozen, mode)}
	eng.onSubmit = func(cmd Command, p *Projection) {
		target := cmd.SessionID
		if target == "" {
			target = p.ActiveSessionID
		}
		for i := range p.Sessions {
			s := &p.Sessions[i]
			if s.ID != target {
				continue
			}
			switch cmd.Kind {
			case "set-work-merge":
				s.WorkMerge = cmd.WorkMerge
			case "set-main-merge":
				s.MainMerge = cmd.MainMerge
			case "submit-input":
				// 冻结只能由首条输入触发；显式 WorkMerge（或草稿组出的值）随命令写入冻结事实。
				if !s.Frozen && cmd.WorkMerge != "" {
					s.WorkMerge = cmd.WorkMerge
				}
				if !s.Frozen && cmd.MainMerge != "" {
					s.MainMerge = cmd.MainMerge
				}
				s.Frozen = true
				s.DefaultRole = cmd.Role
				s.Model = cmd.Model
				s.DriverID = cmd.DriverID
			}
		}
	}
	return eng
}

// TestP52WorkMergeM1DraftSetAndReject 覆盖 M1 草稿 WorkMerge 视图、set-work-merge 精确命令、
// fake 投影更新、后端失败不改草稿且 Notice、冻结本地拒绝零命令，以及 SubmitInput 草稿带值/冻结不带值。
func TestP52WorkMergeM1DraftSetAndReject(t *testing.T) {
	t.Run("draft initial manual then set auto and manual", func(t *testing.T) {
		eng := newP52WorkMergeM1Engine(false, "manual")
		c := NewController(eng)
		v := c.View()
		if v.Draft.WorkMerge != "manual" || v.ActiveSession == nil || v.ActiveSession.WorkMerge != "manual" ||
			v.RoleSelectorsReadOnly {
			t.Fatalf("M1 草稿初始 WorkMerge 应为 manual 且可编辑：draft=%+v active=%+v", v.Draft, v.ActiveSession)
		}
		if err := c.SetDraftWorkMerge("auto"); err != nil {
			t.Fatalf("SetDraftWorkMerge(auto): %v", err)
		}
		cmds := eng.commands()
		if len(cmds) != 1 || !reflect.DeepEqual(cmds[0], Command{Kind: "set-work-merge", SessionID: "s-1", WorkMerge: "auto"}) {
			t.Fatalf("SetDraftWorkMerge(auto) 应发精确 set-work-merge：%+v", cmds)
		}
		v = c.View()
		if v.Draft.WorkMerge != "auto" || v.ActiveSession == nil || v.ActiveSession.WorkMerge != "auto" {
			t.Fatalf("SetDraftWorkMerge(auto) 后 View Draft/ActiveSession 应为 auto：%+v", v)
		}
		if err := c.SetDraftWorkMerge("manual"); err != nil {
			t.Fatalf("SetDraftWorkMerge(manual): %v", err)
		}
		cmds = eng.commands()
		if len(cmds) != 2 || !reflect.DeepEqual(cmds[1], Command{Kind: "set-work-merge", SessionID: "s-1", WorkMerge: "manual"}) {
			t.Fatalf("SetDraftWorkMerge(manual) 应发第二条精确命令：%+v", cmds)
		}
		if v = c.View(); v.Draft.WorkMerge != "manual" || v.ActiveSession.WorkMerge != "manual" {
			t.Fatalf("SetDraftWorkMerge(manual) 后 View 应为 manual：%+v", v)
		}
	})

	t.Run("backend failure keeps manual and shows real notice", func(t *testing.T) {
		eng := newP52WorkMergeM1Engine(false, "manual")
		sentinel := errors.New("set-work-merge 后端拒绝")
		eng.submitErr = sentinel
		c := NewController(eng)
		if err := c.SetDraftWorkMerge("auto"); !errors.Is(err, sentinel) {
			t.Fatalf("后端拒绝应原样返回错误：%v", err)
		}
		cmds := eng.commands()
		if len(cmds) != 1 || cmds[0].Kind != "set-work-merge" || cmds[0].SessionID != "s-1" || cmds[0].WorkMerge != "auto" {
			t.Fatalf("失败尝试应仅发一条 set-work-merge（fake 记录失败尝试）：%+v", cmds)
		}
		v := c.View()
		if v.Draft.WorkMerge != "manual" || v.ActiveSession == nil || v.ActiveSession.WorkMerge != "manual" {
			t.Fatalf("后端失败后草稿/投影 WorkMerge 不得变成 auto：draft=%+v active=%+v", v.Draft, v.ActiveSession)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("后端失败应显示真实 Notice：%q", v.Notice)
		}
	})

	t.Run("frozen local reject zero commands", func(t *testing.T) {
		eng := newP52WorkMergeM1Engine(true, "auto")
		c := NewController(eng)
		err := c.SetDraftWorkMerge("manual")
		if !errors.Is(err, ErrFrozenSession) {
			t.Fatalf("冻结会话 SetDraftWorkMerge 应返回 ErrFrozenSession：%v", err)
		}
		if got := len(eng.commands()); got != 0 {
			t.Fatalf("冻结本地拒绝不得发任何命令：%d %+v", got, eng.commands())
		}
		v := c.View()
		if v.Draft.WorkMerge != "auto" || v.ActiveSession == nil || v.ActiveSession.WorkMerge != "auto" ||
			!v.RoleSelectorsReadOnly || !strings.Contains(v.Notice, "已冻结") {
			t.Fatalf("冻结拒绝应保留 auto、只读并展示 Notice：draft=%+v active=%+v notice=%q", v.Draft, v.ActiveSession, v.Notice)
		}
	})

	t.Run("SubmitInput draft sends auto and frozen sends empty WorkMerge", func(t *testing.T) {
		eng := newP52WorkMergeM1Engine(false, "manual")
		c := NewController(eng)
		if err := c.SetDraftWorkMerge("auto"); err != nil {
			t.Fatalf("SetDraftWorkMerge(auto): %v", err)
		}
		if err := c.SubmitInput("首条使用草稿 auto"); err != nil {
			t.Fatalf("SubmitInput(首条): %v", err)
		}
		cmds := eng.commands()
		if len(cmds) != 2 || cmds[1].Kind != "submit-input" {
			t.Fatalf("草稿提交应发 set-work-merge + submit-input：%+v", cmds)
		}
		if cmds[1].SessionID != "s-1" || cmds[1].WorkMerge != "auto" || cmds[1].Role != "analyst" || cmds[1].Text != "首条使用草稿 auto" {
			t.Fatalf("M1 草稿 SubmitInput 必带草稿 WorkMerge=auto：%+v", cmds[1])
		}
		v := c.View()
		if !v.ActiveSession.Frozen || v.Draft.WorkMerge != "auto" || v.ActiveSession.WorkMerge != "auto" {
			t.Fatalf("首条提交冻结后 View 应为冻结 auto：draft=%+v active=%+v", v.Draft, v.ActiveSession)
		}

		if err := c.SubmitInput("冻结续聊不应携带 WorkMerge"); err != nil {
			t.Fatalf("冻结会话 SubmitInput(续聊): %v", err)
		}
		cmds = eng.commands()
		if len(cmds) != 3 || cmds[2].Kind != "submit-input" {
			t.Fatalf("冻结续聊应再发一条 submit-input：%+v", cmds)
		}
		if cmds[2].WorkMerge != "" {
			t.Fatalf("冻结会话 SubmitInput 不得携带 WorkMerge（必须为空串）：%+v", cmds[2])
		}
		if v = c.View(); v.ActiveSession == nil || v.ActiveSession.WorkMerge != "auto" || !v.ActiveSession.Frozen {
			t.Fatalf("冻结续聊后合并模式仍应是真实冻结值 auto：%+v", v.ActiveSession)
		}
	})
}

type m3WorkMergeFake struct {
	proj     Projection
	cmds     []Command
	failErr  error
	failKind string
}

func (f *m3WorkMergeFake) Submit(cmd Command) error {
	if f.failErr != nil && (f.failKind == "" || f.failKind == cmd.Kind) {
		return f.failErr
	}
	f.cmds = append(f.cmds, cmd)
	target := cmd.SessionID
	if target == "" {
		target = f.proj.ActiveSessionID
	}
	for i := range f.proj.Sessions {
		s := &f.proj.Sessions[i]
		if s.ID != target {
			continue
		}
		switch cmd.Kind {
		case "set-work-merge":
			s.WorkMerge = cmd.WorkMerge
		case "set-main-merge":
			s.MainMerge = cmd.MainMerge
		case "submit-input":
			if !s.Frozen && cmd.WorkMerge != "" {
				s.WorkMerge = cmd.WorkMerge
			}
			if !s.Frozen && cmd.MainMerge != "" {
				s.MainMerge = cmd.MainMerge
			}
			s.Frozen = true
		}
	}
	return nil
}

func (f *m3WorkMergeFake) Projection() Projection {
	cp := f.proj
	cp.Sessions = append([]SessionProjection(nil), f.proj.Sessions...)
	return cp
}

func p52WorkMergeM3Projection(frozen bool, mode string) Projection {
	p := p7UIProjection(true)
	p.ActiveSessionID = "s2"
	s := &p.Sessions[1]
	s.Frozen = frozen
	s.WorkMerge = mode
	s.DefaultRole = "analyst"
	s.Model = "model-a"
	s.DriverID = "dsh-a"
	s.DefaultInstanceID = "dsh-a"
	s.Run = nil
	return p
}

// TestP52WorkMergeM3ViewSetAndReject 覆盖 M3View.WorkMerge（草稿 manual/auto、冻结真实值）、
// SetDefaultWorkMerge/defaultM3Actions.SelectWorkMerge、后端失败保留草稿+Notice、冻结本地拒绝零命令。
func TestP52WorkMergeM3ViewSetAndReject(t *testing.T) {
	t.Run("default actions set auto then direct manual", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(false, "manual")}
		c := NewM3Controller(eng)
		v := c.View()
		if v.WorkMerge != "manual" || c.m1.View().Draft.WorkMerge != "manual" || v.Frozen || !v.CanEditSelectors {
			t.Fatalf("M3 草稿初始 WorkMerge 应为 manual 且可编辑：%+v", v)
		}
		actions := defaultM3Actions(c, M3Actions{})
		if actions.SelectWorkMerge == nil {
			t.Fatal("defaultM3Actions 必须接线 SelectWorkMerge")
		}
		actions.SelectWorkMerge("auto")
		if len(eng.cmds) != 1 || !reflect.DeepEqual(eng.cmds[0], Command{Kind: "set-work-merge", SessionID: "s2", WorkMerge: "auto"}) {
			t.Fatalf("SelectWorkMerge(auto) 应发精确 set-work-merge：%+v", eng.cmds)
		}
		if v = c.View(); v.WorkMerge != "auto" || c.m1.View().Draft.WorkMerge != "auto" || v.Frozen || !v.CanEditSelectors {
			t.Fatalf("SelectWorkMerge(auto) 后 M3 草稿应为 auto：%+v", v)
		}
		if err := c.SetDefaultWorkMerge("manual"); err != nil {
			t.Fatalf("SetDefaultWorkMerge(manual): %v", err)
		}
		if len(eng.cmds) != 2 || !reflect.DeepEqual(eng.cmds[1], Command{Kind: "set-work-merge", SessionID: "s2", WorkMerge: "manual"}) {
			t.Fatalf("SetDefaultWorkMerge(manual) 应发第二条精确命令：%+v", eng.cmds)
		}
		if v = c.View(); v.WorkMerge != "manual" || c.m1.View().Draft.WorkMerge != "manual" {
			t.Fatalf("SetDefaultWorkMerge(manual) 后 M3 草稿应为 manual：%+v", v)
		}
	})

	t.Run("backend rejection keeps mode and shows notice", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(false, "manual")}
		sentinel := errors.New("set-work-merge 后端拒绝")
		eng.failKind, eng.failErr = "set-work-merge", sentinel
		c := NewM3Controller(eng)
		if err := c.SetDefaultWorkMerge("auto"); !errors.Is(err, sentinel) {
			t.Fatalf("后端拒绝应返回真实错误：%v", err)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("fake 拒绝不应记录成功命令：%+v", eng.cmds)
		}
		v := c.View()
		if v.WorkMerge != "manual" || c.m1.View().Draft.WorkMerge != "manual" || v.Frozen {
			t.Fatalf("后端拒绝后 WorkMerge 必须保持 manual：%+v", v)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("后端拒绝应展示真实 Notice：%q", v.Notice)
		}
	})

	t.Run("frozen real mode readonly and local reject", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(true, "auto")}
		c := NewM3Controller(eng)
		v := c.View()
		if v.WorkMerge != "auto" || c.m1.View().Draft.WorkMerge != "auto" || !v.Frozen || v.CanEditSelectors {
			t.Fatalf("冻结合并模式应取真实 auto 且只读：%+v", v)
		}
		err := c.SetDefaultWorkMerge("manual")
		if !errors.Is(err, ErrFrozenSession) {
			t.Fatalf("冻结会话 M3 SetDefaultWorkMerge 应返回 ErrFrozenSession：%v", err)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("冻结本地拒绝不得发命令：%+v", eng.cmds)
		}
		v = c.View()
		if v.WorkMerge != "auto" || c.m1.View().Draft.WorkMerge != "auto" || v.CanEditSelectors ||
			!strings.Contains(v.Notice, "已冻结") {
			t.Fatalf("冻结拒绝后仍应显示真实 auto 并保留只读/Notice：%+v", v)
		}
	})
}

// TestP52WorkMergeM3SubmitCarriesDraftOnly 验证 M3 SubmitInput 委托 M1：草稿 auto 随 submit-input 发送，
// 冻结后再次提交命令 WorkMerge 为空，且冻结值保持 auto。
func TestP52WorkMergeM3SubmitCarriesDraftOnly(t *testing.T) {
	eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(false, "manual")}
	c := NewM3Controller(eng)
	if err := c.SetDefaultWorkMerge("auto"); err != nil {
		t.Fatalf("SetDefaultWorkMerge(auto): %v", err)
	}
	if err := c.SubmitInput("首条走草稿 auto"); err != nil {
		t.Fatalf("M3 SubmitInput(首条): %v", err)
	}
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "submit-input" || eng.cmds[1].SessionID != "s2" ||
		eng.cmds[1].WorkMerge != "auto" {
		t.Fatalf("M3 草稿 SubmitInput 应携带草稿 auto：%+v", eng.cmds)
	}
	v := c.View()
	if !v.Frozen || v.WorkMerge != "auto" || v.CanEditSelectors {
		t.Fatalf("首条提交后 M3 应为冻结 auto/只读：%+v", v)
	}
	if err := c.SubmitInput("冻结续聊不应带 WorkMerge"); err != nil {
		t.Fatalf("M3 冻结续聊: %v", err)
	}
	if len(eng.cmds) != 3 || eng.cmds[2].Kind != "submit-input" || eng.cmds[2].WorkMerge != "" {
		t.Fatalf("M3 冻结 SubmitInput 必须不带 WorkMerge：%+v", eng.cmds)
	}
	if v = c.View(); v.WorkMerge != "auto" || !v.Frozen || v.CanEditSelectors {
		t.Fatalf("冻结续聊后 M3 合并模式应保持 auto 且只读：%+v", v)
	}
}

// TestP52WorkMergeTester1024ClickAndFrozen 用 1024×768 真 Tester 验证：草稿初始显示 manual 默认标签
// 与精确说明；点击下拉选 auto 后发 set-work-merge 并重渲染为 auto；冻结 fixture 显示真实 auto、
// 只读说明、选择器 disabled（不可展开/无命令）。
func TestP52WorkMergeTester1024ClickAndFrozen(t *testing.T) {
	t.Run("manual to auto click", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(false, "manual")}
		c := NewM3Controller(eng)
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		bump := func() {
			rev.Update(func(n int) int { return n + 1 })
			tt.Frame()
		}
		texts := strings.Join(tt.Texts(), "\n")
		for _, want := range []string{
			"会话规则与选择器", "合并模式", m3WorkMergeManualLabel,
			m3WorkMergeManualHelp, m3WorkMergeAutoHelp, m3WorkMergeScopeHelp,
		} {
			if !strings.Contains(texts, want) {
				t.Fatalf("1024 草稿选择器应显示 %q；texts=%s", want, texts)
			}
		}
		for _, unwanted := range []string{"跳过审阅", "绕过审阅", "自动终验", "auto=main"} {
			if strings.Contains(texts, unwanted) {
				t.Fatalf("合并模式文案不得出现误导性表述 %q；texts=%s", unwanted, texts)
			}
		}
		if err := tt.Click(m3WorkMergeManualLabel); err != nil {
			t.Fatalf("打开合并模式下拉失败: %v；texts=%s", err, texts)
		}
		tt.Frame()
		if err := tt.Click(m3WorkMergeAutoLabel); err != nil {
			t.Fatalf("点击下拉 auto 选项失败: %v；texts=%s", err, tt.Texts())
		}
		bump()
		if len(eng.cmds) != 1 || !reflect.DeepEqual(eng.cmds[0], Command{Kind: "set-work-merge", SessionID: "s2", WorkMerge: "auto"}) {
			t.Fatalf("Tester 点击 auto 应走真实 SelectWorkMerge 动作并发精确命令：%+v", eng.cmds)
		}
		v := c.View()
		if v.WorkMerge != "auto" || c.m1.View().Draft.WorkMerge != "auto" || v.Frozen || !v.CanEditSelectors {
			t.Fatalf("Tester 点击 auto 后视图应更新并仍可编辑（草稿）：%+v", v)
		}
		texts = strings.Join(tt.Texts(), "\n")
		if !strings.Contains(texts, m3WorkMergeAutoLabel) {
			t.Fatalf("点击并重渲染后应显示 auto 当前值；texts=%s", texts)
		}
		if strings.Contains(texts, "只读：合并模式在启动冻结后不可更改") {
			t.Fatalf("草稿阶段不应显示冻结只读说明；texts=%s", texts)
		}
	})

	t.Run("frozen auto disabled readonly", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(true, "auto")}
		c := NewM3Controller(eng)
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		bump := func() {
			rev.Update(func(n int) int { return n + 1 })
			tt.Frame()
		}
		texts := strings.Join(tt.Texts(), "\n")
		for _, want := range []string{
			"会话规则与选择器", "合并模式", m3WorkMergeAutoLabel,
			m3WorkMergeManualHelp, m3WorkMergeAutoHelp, m3WorkMergeFrozenHelp,
		} {
			if !strings.Contains(texts, want) {
				t.Fatalf("冻结选择器应显示 %q；texts=%s", want, texts)
			}
		}
		if strings.Contains(texts, m3WorkMergeScopeHelp) {
			t.Fatalf("冻结只读时应显示冻结说明而非可编辑说明；texts=%s", texts)
		}
		if !tt.HasText(m3WorkMergeAutoLabel) {
			t.Fatalf("冻结真实 auto 当前值应可见；texts=%s", texts)
		}
		// disabled 选择器不得展开 manual 选项，也不得触发任何命令；即便 Tester.Click 对 disabled
		// 控件返回 nil（无动作）或错误，都不能改变真实冻结模式。
		_ = tt.Click(m3WorkMergeAutoLabel)
		tt.Frame()
		if tt.HasText(m3WorkMergeManualLabel) {
			t.Fatalf("冻结 disabled 选择器不应展开 manual 可选项；texts=%s", tt.Texts())
		}
		bump()
		if len(eng.cmds) != 0 {
			t.Fatalf("冻结控件交互不得发命令：%+v", eng.cmds)
		}
		v := c.View()
		if v.WorkMerge != "auto" || !v.Frozen || v.CanEditSelectors {
			t.Fatalf("冻结控件交互后真实模式仍应 auto 且只读：%+v", v)
		}
	})
}

// TestP52WorkMergeUnknownCurrentAndHelpers 覆盖 helper 下拉标签/未知 current 保留项/signature 含 WorkMerge，
// 并用 Tester 验证未知 current 原样展示不静默变空。
func TestP52WorkMergeUnknownCurrentAndHelpers(t *testing.T) {
	manual := m3WorkMergeItems("manual")
	if len(manual) != 2 || manual[0].Value != "manual" || manual[0].Label != m3WorkMergeManualLabel ||
		manual[1].Value != "auto" || manual[1].Label != m3WorkMergeAutoLabel {
		t.Fatalf("m3WorkMergeItems(manual) 标签不符：%+v", manual)
	}
	if auto := m3WorkMergeItems("auto"); len(auto) != 2 || auto[0].Value != "manual" || auto[1].Value != "auto" {
		t.Fatalf("当前 auto 不应重复追加选项：%+v", auto)
	}
	if empty := m3WorkMergeItems(""); len(empty) != 2 {
		t.Fatalf("空 current 应仅返回两项合法选项（不追加空值未知项）：%+v", empty)
	}
	unknown := m3WorkMergeItems("legacy-mode")
	if len(unknown) != 3 || unknown[2].Value != "legacy-mode" || unknown[2].Label != "legacy-mode（当前值未识别）" {
		t.Fatalf("未知 current 应原样保留一项带未识别标签：%+v", unknown)
	}

	base := M3View{ActiveSessionID: "s1", CanEditSelectors: true, WorkMerge: "manual", DefaultRole: "analyst", Model: "m", DriverID: "d", DefaultInstanceID: "i", RoleOptions: []string{"analyst", "coder"}}
	sigManual := m3SessionSelectorSignature(base)
	auto := base
	auto.WorkMerge = "auto"
	sigAuto := m3SessionSelectorSignature(auto)
	if sigManual == sigAuto {
		t.Fatalf("m3SessionSelectorSignature 必须包含 WorkMerge（manual/auto 应不同）：%q", sigManual)
	}
	if same := m3SessionSelectorSignature(base); same != sigManual {
		t.Fatalf("相同 M3View 的 selector signature 应稳定：%q vs %q", sigManual, same)
	}

	eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(false, "legacy-mode")}
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"合并模式", "legacy-mode（当前值未识别）", m3WorkMergeManualHelp, m3WorkMergeAutoHelp} {
		if !strings.Contains(texts, want) {
			t.Fatalf("未知 current 应保留并展示 %q；texts=%s", want, texts)
		}
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("仅展示未知 current 不得发命令：%+v", eng.cmds)
	}
	if v := c.View(); v.WorkMerge != "legacy-mode" {
		t.Fatalf("未知 current 应原样从投影进入 M3View：%q", v.WorkMerge)
	}
}

// TestP52WorkMergeLocalEngineHidesControl 验证 LocalEngine（不支持 engine 后端 work merge）的
// WorkMerge 恒空，M3 不渲染“合并模式”标签、下拉或说明。
func TestP52WorkMergeLocalEngineHidesControl(t *testing.T) {
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	sp := SessionProjection{
		ID: "local-wm", Dir: `E:\repo`, Frozen: false, DefaultRole: "analyst",
		Model: "model-a", DriverID: "dsh-a", DefaultInstanceID: "dsh-a",
	}
	eng.mu.Lock()
	eng.proj.ActiveSessionID = sp.ID
	eng.proj.Sessions = []SessionProjection{sp}
	eng.proj.Discovery.Instances = p7UIProjection(false).Discovery.Instances
	eng.sessions[sp.ID] = &localSession{proj: sp}
	eng.mu.Unlock()
	m3 := NewM3Controller(eng)
	v := m3.View()
	m1v := m3.m1.View()
	if v.WorkMerge != "" || m1v.Draft.WorkMerge != "" {
		t.Fatalf("LocalEngine 的 M3View/Draft WorkMerge 必须为空：view=%q draft=%q", v.WorkMerge, m1v.Draft.WorkMerge)
	}
	tt := myui.NewTester(func() {
		renderM3Root(m3.View(), m3, defaultM3Actions(m3, M3Actions{}), nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	texts := strings.Join(tt.Texts(), "\n")
	for _, forbidden := range []string{
		"合并模式", m3WorkMergeManualLabel, m3WorkMergeAutoLabel,
		m3WorkMergeManualHelp, m3WorkMergeAutoHelp, m3WorkMergeScopeHelp, m3WorkMergeFrozenHelp,
	} {
		if strings.Contains(texts, forbidden) {
			t.Fatalf("LocalEngine 不应显示合并模式控件/说明 %q；texts=%s", forbidden, texts)
		}
	}
}

// TestP52WorkMergeEmptyNormalizeAndLocalValidate 覆盖 SetDraftWorkMerge/SetDefaultWorkMerge 与
// Backend normalizeWorkMerge 同口径的入口归一/校验：空串→manual（发精确 set-work-merge WorkMerge:
// "manual"，View/M3View 均为 manual 且控件仍显示）；invalid 含 AUTO/" auto"/"manual "/bogus 等在有/
// 无活动会话时均本地拒绝、Notice 含非法+auto 或 manual、零命令、原草稿/原 View（除 Notice）不变。
func TestP52WorkMergeEmptyNormalizeAndLocalValidate(t *testing.T) {
	invalidModes := []string{"AUTO", " auto", "manual ", "bogus", "auto,main=manual", "main"}

	t.Run("M1 active empty normalizes manual", func(t *testing.T) {
		eng := newP52WorkMergeM1Engine(false, "manual")
		c := NewController(eng)
		if err := c.SetDraftWorkMerge(""); err != nil {
			t.Fatalf("M1 SetDraftWorkMerge(\"\"): %v", err)
		}
		cmds := eng.commands()
		if len(cmds) != 1 || !reflect.DeepEqual(cmds[0], Command{Kind: "set-work-merge", SessionID: "s-1", WorkMerge: "manual"}) {
			t.Fatalf("M1 空串应归一后发精确 WorkMerge=manual：%+v", cmds)
		}
		v := c.View()
		if v.Draft.WorkMerge != "manual" || v.ActiveSession == nil || v.ActiveSession.WorkMerge != "manual" ||
			v.Notice != "" {
			t.Fatalf("M1 空串归一后 View Draft/ActiveSession 应为 manual 且无 Notice：draft=%+v active=%+v notice=%q",
				v.Draft, v.ActiveSession, v.Notice)
		}
		if err := c.SetDraftWorkMerge("auto"); err != nil {
			t.Fatalf("M1 SetDraftWorkMerge(auto): %v", err)
		}
		if err := c.SetDraftWorkMerge(""); err != nil {
			t.Fatalf("M1 auto 后 SetDraftWorkMerge(\"\"): %v", err)
		}
		cmds = eng.commands()
		if len(cmds) != 3 || !reflect.DeepEqual(cmds[2], Command{Kind: "set-work-merge", SessionID: "s-1", WorkMerge: "manual"}) {
			t.Fatalf("M1 auto 后空串仍应归一为 manual 命令：%+v", cmds)
		}
		if v = c.View(); v.Draft.WorkMerge != "manual" || v.ActiveSession.WorkMerge != "manual" {
			t.Fatalf("M1 auto 后空串归一应回到 manual：%+v", v)
		}
	})

	t.Run("M1 no active empty saves normalized manual without command", func(t *testing.T) {
		eng := &fakeM1Engine{proj: p52WorkMergeNoSessionProjection(p52WorkMergeM1Projection(false, "manual"))}
		c := NewController(eng)
		if err := c.SetDraftWorkMerge(""); err != nil {
			t.Fatalf("M1 无活动会话 SetDraftWorkMerge(\"\"): %v", err)
		}
		if len(eng.commands()) != 0 {
			t.Fatalf("sid==\"\" 时空串归一不得发命令：%+v", eng.commands())
		}
		v := c.View()
		if v.ActiveSession != nil || v.Draft.WorkMerge != "manual" || v.Notice != "" {
			t.Fatalf("M1 无活动会话空串应把本地草稿写为归一值 manual：draft=%+v active=%+v notice=%q",
				v.Draft, v.ActiveSession, v.Notice)
		}
	})

	t.Run("M3 active empty normalizes manual and keeps control", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(false, "manual")}
		c := NewM3Controller(eng)
		if err := c.SetDefaultWorkMerge(""); err != nil {
			t.Fatalf("M3 SetDefaultWorkMerge(\"\"): %v", err)
		}
		if len(eng.cmds) != 1 || !reflect.DeepEqual(eng.cmds[0], Command{Kind: "set-work-merge", SessionID: "s2", WorkMerge: "manual"}) {
			t.Fatalf("M3 空串应归一后发精确 WorkMerge=manual：%+v", eng.cmds)
		}
		v := c.View()
		if v.WorkMerge != "manual" || c.m1.View().Draft.WorkMerge != "manual" || v.Notice != "" {
			t.Fatalf("M3 空串归一后 View/M1 Draft 应为 manual：view=%q draft=%q notice=%q",
				v.WorkMerge, c.m1.View().Draft.WorkMerge, v.Notice)
		}
		if err := c.SetDefaultWorkMerge("auto"); err != nil {
			t.Fatalf("M3 SetDefaultWorkMerge(auto): %v", err)
		}
		if err := c.SetDefaultWorkMerge(""); err != nil {
			t.Fatalf("M3 auto 后 SetDefaultWorkMerge(\"\"): %v", err)
		}
		if len(eng.cmds) != 3 || !reflect.DeepEqual(eng.cmds[2], Command{Kind: "set-work-merge", SessionID: "s2", WorkMerge: "manual"}) {
			t.Fatalf("M3 auto 后空串仍应归一为 manual 命令：%+v", eng.cmds)
		}
		v = c.View()
		if v.WorkMerge != "manual" || c.m1.View().Draft.WorkMerge != "manual" {
			t.Fatalf("M3 auto 后空串归一应回到 manual：%+v", v)
		}
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		texts := strings.Join(tt.Texts(), "\n")
		if !strings.Contains(texts, "合并模式") || !strings.Contains(texts, m3WorkMergeManualLabel) {
			t.Fatalf("M3 空串归一 manual 后合并模式控件仍应显示 manual；texts=%s", texts)
		}
		if strings.Contains(texts, "legacy-mode（当前值未识别）") || strings.Contains(texts, "（当前值未识别）") {
			t.Fatalf("空串归一 manual 不应出现未知 current 项；texts=%s", texts)
		}
	})

	t.Run("M1 invalid matrix with and without active session rejects locally", func(t *testing.T) {
		for _, withActive := range []bool{true, false} {
			for _, raw := range invalidModes {
				name := "no-active/" + raw
				if withActive {
					name = "active/" + raw
				}
				t.Run(name, func(t *testing.T) {
					proj := p52WorkMergeM1Projection(false, "manual")
					if !withActive {
						proj = p52WorkMergeNoSessionProjection(proj)
					}
					eng := &fakeM1Engine{proj: proj}
					c := NewController(eng)
					before := c.View()
					wantBeforeWorkMerge := before.Draft.WorkMerge
					if withActive && (before.Draft.WorkMerge != "manual" || before.ActiveSession == nil ||
						before.ActiveSession.WorkMerge != "manual") {
						t.Fatalf("M1 前置草稿应为 manual：draft=%+v active=%+v", before.Draft, before.ActiveSession)
					}
					err := c.SetDraftWorkMerge(raw)
					if err == nil || !strings.Contains(err.Error(), "非法 work 合并模式") ||
						!strings.Contains(err.Error(), "auto 或 manual") {
						t.Fatalf("M1 SetDraftWorkMerge(%q) 应本地拒绝并说明可选值：%v", raw, err)
					}
					if len(eng.commands()) != 0 {
						t.Fatalf("M1 本地非法拒绝不得发命令：%+v", eng.commands())
					}
					after := c.View()
					if !strings.Contains(after.Notice, "非法 work 合并模式") ||
						!strings.Contains(after.Notice, "auto 或 manual") {
						t.Fatalf("M1 非法拒绝 Notice 应含非法与可选值：%q", after.Notice)
					}
					if after.Draft.WorkMerge != wantBeforeWorkMerge {
						t.Fatalf("M1 非法 %q 后 Draft WorkMerge 应不变：before=%q after=%q", raw, wantBeforeWorkMerge, after.Draft.WorkMerge)
					}
					if withActive && (after.ActiveSession == nil || after.ActiveSession.WorkMerge != "manual") {
						t.Fatalf("M1 非法 %q 后 ActiveSession 应仍 manual：%+v", raw, after.ActiveSession)
					}
					normalized := after
					normalized.Notice = ""
					beforeCopy := before
					if !reflect.DeepEqual(beforeCopy, normalized) {
						t.Fatalf("M1 非法 %q 后除 Notice 外原 View 应不变：\nbefore=%+v\nafter=%+v", raw, beforeCopy, normalized)
					}
				})
			}
		}
	})

	t.Run("M3 invalid matrix with and without active session rejects locally", func(t *testing.T) {
		for _, withActive := range []bool{true, false} {
			for _, raw := range invalidModes {
				name := "no-active/" + raw
				if withActive {
					name = "active/" + raw
				}
				t.Run(name, func(t *testing.T) {
					proj := p52WorkMergeM3Projection(false, "manual")
					if !withActive {
						proj = p52WorkMergeNoSessionProjection(proj)
					}
					eng := &m3WorkMergeFake{proj: proj}
					c := NewM3Controller(eng)
					before := c.View()
					beforeDraftWorkMerge := c.m1.View().Draft.WorkMerge
					wantBeforeWorkMerge := before.WorkMerge
					if withActive && (before.WorkMerge != "manual" || beforeDraftWorkMerge != "manual" ||
						before.ActiveSessionID != "s2") {
						t.Fatalf("M3 前置草稿应为 manual/s2：%+v", before)
					}
					err := c.SetDefaultWorkMerge(raw)
					if err == nil || !strings.Contains(err.Error(), "非法 work 合并模式") ||
						!strings.Contains(err.Error(), "auto 或 manual") {
						t.Fatalf("M3 SetDefaultWorkMerge(%q) 应本地拒绝并说明可选值：%v", raw, err)
					}
					if len(eng.cmds) != 0 {
						t.Fatalf("M3 本地非法拒绝不得发命令：%+v", eng.cmds)
					}
					after := c.View()
					if !strings.Contains(after.Notice, "非法 work 合并模式") ||
						!strings.Contains(after.Notice, "auto 或 manual") {
						t.Fatalf("M3 非法拒绝 Notice 应含非法与可选值：%q", after.Notice)
					}
					if after.WorkMerge != wantBeforeWorkMerge || c.m1.View().Draft.WorkMerge != beforeDraftWorkMerge {
						t.Fatalf("M3 非法 %q 后 View/M1 Draft 应不变：beforeView=%q afterView=%q beforeDraft=%q afterDraft=%q",
							raw, wantBeforeWorkMerge, after.WorkMerge, beforeDraftWorkMerge, c.m1.View().Draft.WorkMerge)
					}
					normalized := after
					normalized.Notice = ""
					beforeCopy := before
					if !reflect.DeepEqual(beforeCopy, normalized) {
						t.Fatalf("M3 非法 %q 后除 Notice 外原 View 应不变：\nbefore=%+v\nafter=%+v", raw, beforeCopy, normalized)
					}
				})
			}
		}
	})
}
