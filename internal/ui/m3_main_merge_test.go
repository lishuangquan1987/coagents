package ui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

func m3MainMergeProjection(frozen bool, mainMode string) Projection {
	p := p52WorkMergeM3Projection(frozen, "manual")
	p.Sessions[1].MainMerge = mainMode
	return p
}

// TestM3MainMergeDraftSetAndReject 覆盖 M3View.MainMerge（草稿 manual/auto、冻结真实值）、
// SetDefaultMainMerge/defaultM3Actions.SelectMainMerge 接线、非法值本地拒绝、后端失败保留草稿+Notice、
// 冻结本地拒绝零命令，且不改变既有 work 合并模式。
func TestM3MainMergeDraftSetAndReject(t *testing.T) {
	t.Run("default manual then set auto and manual", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: m3MainMergeProjection(false, "manual")}
		c := NewM3Controller(eng)
		v := c.View()
		if v.MainMerge != "manual" || v.WorkMerge != "manual" || c.m1.View().Draft.MainMerge != "manual" || v.Frozen || !v.CanEditSelectors {
			t.Fatalf("M3 草稿初始 MainMerge 应为 manual，work 仍 manual 且可编辑：%+v", v)
		}
		actions := defaultM3Actions(c, M3Actions{})
		if actions.SelectMainMerge == nil {
			t.Fatal("defaultM3Actions 必须接线 SelectMainMerge")
		}
		actions.SelectMainMerge("auto")
		if len(eng.cmds) != 1 || !reflect.DeepEqual(eng.cmds[0], Command{Kind: "set-main-merge", SessionID: "s2", MainMerge: "auto"}) {
			t.Fatalf("SelectMainMerge(auto) 应发精确 set-main-merge：%+v", eng.cmds)
		}
		if v = c.View(); v.MainMerge != "auto" || v.WorkMerge != "manual" || c.m1.View().Draft.MainMerge != "auto" || v.Frozen || !v.CanEditSelectors {
			t.Fatalf("SelectMainMerge(auto) 后 MainMerge 应为 auto，work 仍 manual：%+v", v)
		}
		if err := c.SetDefaultMainMerge("manual"); err != nil {
			t.Fatalf("SetDefaultMainMerge(manual): %v", err)
		}
		if len(eng.cmds) != 2 || !reflect.DeepEqual(eng.cmds[1], Command{Kind: "set-main-merge", SessionID: "s2", MainMerge: "manual"}) {
			t.Fatalf("SetDefaultMainMerge(manual) 应发第二条精确命令：%+v", eng.cmds)
		}
		if v = c.View(); v.MainMerge != "manual" || v.WorkMerge != "manual" || c.m1.View().Draft.MainMerge != "manual" {
			t.Fatalf("SetDefaultMainMerge(manual) 后 MainMerge 应为 manual：%+v", v)
		}
	})

	t.Run("invalid local rejects with zero commands", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: m3MainMergeProjection(false, "manual")}
		c := NewM3Controller(eng)
		for _, raw := range []string{"AUTO", " auto", "auto ", "manual ", "main", "true"} {
			err := c.SetDefaultMainMerge(raw)
			if err == nil || !strings.Contains(err.Error(), "非法 main 合并模式") {
				t.Fatalf("非法 main 模式 %q 应被明确拒绝：%v", raw, err)
			}
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("非法 main 模式不得发命令：%+v", eng.cmds)
		}
		if v := c.View(); v.MainMerge != "manual" || c.m1.View().Draft.MainMerge != "manual" || v.WorkMerge != "manual" {
			t.Fatalf("非法 main 模式后草稿/视图应保持 manual：%+v", v)
		}
	})

	t.Run("backend rejection keeps mode and shows notice", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: m3MainMergeProjection(false, "manual")}
		sentinel := errors.New("set-main-merge 后端拒绝")
		eng.failKind, eng.failErr = "set-main-merge", sentinel
		c := NewM3Controller(eng)
		if err := c.SetDefaultMainMerge("auto"); !errors.Is(err, sentinel) {
			t.Fatalf("后端拒绝应返回真实错误：%v", err)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("fake 拒绝不应记录成功命令：%+v", eng.cmds)
		}
		v := c.View()
		if v.MainMerge != "manual" || c.m1.View().Draft.MainMerge != "manual" || v.WorkMerge != "manual" {
			t.Fatalf("后端拒绝后 MainMerge 必须保持 manual：%+v", v)
		}
		if !strings.Contains(v.Notice, sentinel.Error()) {
			t.Fatalf("后端拒绝应展示真实 Notice：%q", v.Notice)
		}
	})

	t.Run("frozen real mode readonly and local reject", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: m3MainMergeProjection(true, "auto")}
		c := NewM3Controller(eng)
		v := c.View()
		if v.MainMerge != "auto" || c.m1.View().Draft.MainMerge != "auto" || v.WorkMerge != "manual" || !v.Frozen || v.CanEditSelectors {
			t.Fatalf("冻结主分支合回模式应取真实 auto 且只读，work 保持 manual：%+v", v)
		}
		err := c.SetDefaultMainMerge("manual")
		if !errors.Is(err, ErrFrozenSession) {
			t.Fatalf("冻结会话 M3 SetDefaultMainMerge 应返回 ErrFrozenSession：%v", err)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("冻结本地拒绝不得发命令：%+v", eng.cmds)
		}
		v = c.View()
		if v.MainMerge != "auto" || v.WorkMerge != "manual" || v.CanEditSelectors || !strings.Contains(v.Notice, "已冻结") {
			t.Fatalf("冻结拒绝后仍应显示真实 auto 并保留只读/Notice：%+v", v)
		}
	})
}

// TestM3MainMergeSubmitCarriesDraftOnly 验证 M3 SubmitInput 委托 M1：草稿 main auto 随首条 submit-input
// 发送并与 work 值独立；冻结后再次提交命令 MainMerge 为空，冻结值保持 auto。
func TestM3MainMergeSubmitCarriesDraftOnly(t *testing.T) {
	eng := &m3WorkMergeFake{proj: m3MainMergeProjection(false, "manual")}
	c := NewM3Controller(eng)
	if err := c.SetDefaultMainMerge("auto"); err != nil {
		t.Fatalf("SetDefaultMainMerge(auto): %v", err)
	}
	if err := c.SubmitInput("首条走草稿 main auto"); err != nil {
		t.Fatalf("M3 SubmitInput(首条): %v", err)
	}
	if len(eng.cmds) != 2 || eng.cmds[1].Kind != "submit-input" || eng.cmds[1].SessionID != "s2" ||
		eng.cmds[1].MainMerge != "auto" || eng.cmds[1].WorkMerge != "manual" {
		t.Fatalf("M3 草稿 SubmitInput 应携带 MainMerge=auto 与 WorkMerge=manual：%+v", eng.cmds)
	}
	v := c.View()
	if !v.Frozen || v.MainMerge != "auto" || v.WorkMerge != "manual" || v.CanEditSelectors {
		t.Fatalf("首条提交后 M3 应为冻结 main auto/work manual/只读：%+v", v)
	}
	if err := c.SubmitInput("冻结续聊不应带 MainMerge"); err != nil {
		t.Fatalf("M3 冻结续聊: %v", err)
	}
	if len(eng.cmds) != 3 || eng.cmds[2].Kind != "submit-input" || eng.cmds[2].MainMerge != "" || eng.cmds[2].WorkMerge != "" {
		t.Fatalf("M3 冻结 SubmitInput 必须不带 MainMerge/WorkMerge：%+v", eng.cmds)
	}
	if v = c.View(); v.MainMerge != "auto" || v.WorkMerge != "manual" || !v.Frozen || v.CanEditSelectors {
		t.Fatalf("冻结续聊后 M3 MainMerge 应保持真实 auto 且只读：%+v", v)
	}
}

// TestM3MainMergeTester1024ClickAndFrozen 用 1024×768 真 Tester 验证：草稿显示主分支合回 manual 默认、
// 精确说明；真实点击选 auto 后发 set-main-merge 并重渲染为 auto（work 不变）；冻结 fixture 显示真实 auto、
// 只读说明、选择器 disabled 不可展开/无命令；旧的空 MainMerge 投影不显示主分支选择器。
func TestM3MainMergeTester1024ClickAndFrozen(t *testing.T) {
	t.Run("manual to auto click", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: m3MainMergeProjection(false, "manual")}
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
			"会话规则与选择器", "主分支合回", m3MainMergeManualLabel,
			m3MainMergeManualHelp, m3MainMergeAutoHelp, m3MainMergeScopeHelp,
			"合并模式", m3WorkMergeManualLabel,
		} {
			if !strings.Contains(texts, want) {
				t.Fatalf("1024 草稿应显示 %q；texts=%s", want, texts)
			}
		}
		for _, unwanted := range []string{"跳过终验", "无需终验", "无条件合回", "忽略门禁", "auto=main"} {
			if strings.Contains(texts, unwanted) {
				t.Fatalf("主分支合回文案不得出现误导性表述 %q；texts=%s", unwanted, texts)
			}
		}
		if err := tt.Click(m3MainMergeManualLabel); err != nil {
			t.Fatalf("打开主分支合回下拉失败: %v；texts=%s", err, texts)
		}
		tt.Frame()
		if err := tt.Click(m3MainMergeAutoLabel); err != nil {
			t.Fatalf("点击下拉 auto 选项失败: %v；texts=%s", err, tt.Texts())
		}
		bump()
		if len(eng.cmds) != 1 || !reflect.DeepEqual(eng.cmds[0], Command{Kind: "set-main-merge", SessionID: "s2", MainMerge: "auto"}) {
			t.Fatalf("Tester 点击 auto 应走真实 SelectMainMerge 动作并发精确命令：%+v", eng.cmds)
		}
		v := c.View()
		if v.MainMerge != "auto" || v.WorkMerge != "manual" || c.m1.View().Draft.MainMerge != "auto" || v.Frozen || !v.CanEditSelectors {
			t.Fatalf("Tester 点击主分支 auto 后视图应更新且仍可编辑（草稿）：%+v", v)
		}
		texts = strings.Join(tt.Texts(), "\n")
		if !strings.Contains(texts, m3MainMergeAutoLabel) || !strings.Contains(texts, m3MainMergeScopeHelp) {
			t.Fatalf("点击并重渲染后应显示主分支 auto 当前值与可编辑说明；texts=%s", texts)
		}
		if strings.Contains(texts, m3MainMergeFrozenHelp) {
			t.Fatalf("草稿阶段不应显示主分支合回冻结只读说明；texts=%s", texts)
		}
	})

	t.Run("frozen auto disabled readonly", func(t *testing.T) {
		eng := &m3WorkMergeFake{proj: m3MainMergeProjection(true, "auto")}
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
			"主分支合回", m3MainMergeAutoLabel,
			m3MainMergeManualHelp, m3MainMergeAutoHelp, m3MainMergeFrozenHelp,
			"合并模式", m3WorkMergeManualLabel,
		} {
			if !strings.Contains(texts, want) {
				t.Fatalf("冻结主分支选择器应显示 %q；texts=%s", want, texts)
			}
		}
		if strings.Contains(texts, m3MainMergeScopeHelp) {
			t.Fatalf("冻结只读时应显示主分支冻结说明而非可编辑说明；texts=%s", texts)
		}
		if !tt.HasText(m3MainMergeAutoLabel) {
			t.Fatalf("冻结真实 main auto 当前值应可见；texts=%s", texts)
		}
		_ = tt.Click(m3MainMergeAutoLabel)
		tt.Frame()
		if tt.HasText(m3MainMergeManualLabel) {
			t.Fatalf("冻结 disabled 主分支选择器不应展开 manual 可选项；texts=%s", tt.Texts())
		}
		bump()
		if len(eng.cmds) != 0 {
			t.Fatalf("冻结控件交互不得发命令：%+v", eng.cmds)
		}
		if v := c.View(); v.MainMerge != "auto" || v.WorkMerge != "manual" || v.CanEditSelectors {
			t.Fatalf("冻结交互后主分支合回应保持真实 auto/只读：%+v", v)
		}
	})

	t.Run("backend rejection resets visible main mode to manual", func(t *testing.T) {
		// reviewer-r116 I-1：Select 在 OnChange 前把绑定信号写成 auto；后端拒绝后必须回同步为 View 的 manual，
		// 不得持续显示被拒绝的 auto，也不得让后续提交与屏幕值矛盾。
		eng := &m3WorkMergeFake{proj: m3MainMergeProjection(false, "manual")}
		sentinel := errors.New("set-main-merge 后端拒绝：closed draft")
		eng.failKind, eng.failErr = "set-main-merge", sentinel
		c := NewM3Controller(eng)
		rev := myui.NewSignal(0)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		if err := tt.Click(m3MainMergeManualLabel); err != nil {
			t.Fatalf("打开主分支合回下拉失败: %v；texts=%s", err, tt.Texts())
		}
		tt.Frame()
		if err := tt.Click(m3MainMergeAutoLabel); err != nil {
			t.Fatalf("点击 auto 选项失败: %v；texts=%s", err, tt.Texts())
		}
		tt.Frame()
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
		texts := strings.Join(tt.Texts(), "\n")
		if tt.HasText(m3MainMergeAutoLabel) {
			t.Fatalf("后端拒绝后下拉不得残留被拒绝的 auto 当前值；texts=%s", texts)
		}
		if !tt.HasText(m3MainMergeManualLabel) {
			t.Fatalf("后端拒绝后下拉应回同步显示真实 manual 当前值；texts=%s", texts)
		}
		if !strings.Contains(texts, sentinel.Error()) {
			t.Fatalf("后端拒绝的真实 Notice 应可见 %q；texts=%s", sentinel.Error(), texts)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("被拒绝的选择不得记为成功命令：%+v", eng.cmds)
		}
		v := c.View()
		if v.MainMerge != "manual" || c.m1.View().Draft.MainMerge != "manual" || v.WorkMerge != "manual" {
			t.Fatalf("后端拒绝后 M3/M1 View 应保持 manual：%+v", v)
		}
		// 后续首条提交必须发真实 manual，而不是屏幕曾选出的 auto。
		if err := c.SubmitInput("拒绝后提交应使用真实 manual"); err != nil {
			t.Fatalf("拒绝后 SubmitInput: %v", err)
		}
		if len(eng.cmds) != 1 || eng.cmds[0].Kind != "submit-input" || eng.cmds[0].MainMerge != "manual" || eng.cmds[0].WorkMerge != "manual" {
			t.Fatalf("拒绝后首条提交必须携带 MainMerge=manual/WorkMerge=manual：%+v", eng.cmds)
		}
	})

	t.Run("legacy projection without main mode hides selector", func(t *testing.T) {
		// 旧夹具/LocalEngine 形态 MainMerge 为空：不得显示主分支选择器或新增命令。
		eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(false, "manual")}
		c := NewM3Controller(eng)
		tt := myui.NewTester(func() {
			renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
		}, 1024, 768)
		defer tt.Close()
		tt.Frame()
		texts := strings.Join(tt.Texts(), "\n")
		if strings.Contains(texts, "主分支合回") || strings.Contains(texts, m3MainMergeManualLabel) ||
			strings.Contains(texts, m3MainMergeAutoHelp) || strings.Contains(texts, m3MainMergeScopeHelp) {
			t.Fatalf("MainMerge 为空的旧投影不应渲染主分支合回选择器；texts=%s", texts)
		}
		if v := c.View(); v.MainMerge != "" || v.WorkMerge != "manual" {
			t.Fatalf("空 MainMerge 应保持零值，work 仍 manual：%+v", v)
		}
		if len(eng.cmds) != 0 {
			t.Fatalf("旧投影渲染不得发命令：%+v", eng.cmds)
		}
	})
}

// TestM3SessionSelectorSignatureTracksMainMerge 固化选择器 DynamicOn 签名覆盖 MainMerge：
// 只有 main 模式变化也要重建控件，值相同则不重建。
func TestM3SessionSelectorSignatureTracksMainMerge(t *testing.T) {
	base := M3View{
		ActiveSessionID: "s2", CanEditSelectors: true, WorkMerge: "manual", MainMerge: "manual",
		DefaultRole: "analyst", Model: "model-a", DriverID: "dsh-a", DefaultInstanceID: "dsh-a",
		RoleOptions: []string{"analyst", "coder"},
	}
	auto := base
	auto.MainMerge = "auto"
	if m3SessionSelectorSignature(base) == m3SessionSelectorSignature(auto) {
		t.Fatal("MainMerge manual→auto 必须改变选择器签名")
	}
	empty := base
	empty.MainMerge = ""
	if m3SessionSelectorSignature(base) == m3SessionSelectorSignature(empty) {
		t.Fatal("MainMerge manual→空必须改变选择器签名（重建为隐藏）")
	}
	same := base
	same.RoleOptions = append([]string(nil), base.RoleOptions...)
	if m3SessionSelectorSignature(base) != m3SessionSelectorSignature(same) {
		t.Fatal("MainMerge 等输入相同的 M3View 应保持相同选择器签名")
	}
}

// TestM3MainMergeItemsUnknownCurrent 固化 main 下拉两合法项/空 current 不追加/未知 current 原样保留。
func TestM3MainMergeItemsUnknownCurrent(t *testing.T) {
	manual := m3MainMergeItems("manual")
	if len(manual) != 2 || manual[0].Value != "manual" || manual[0].Label != m3MainMergeManualLabel ||
		manual[1].Value != "auto" || manual[1].Label != m3MainMergeAutoLabel {
		t.Fatalf("m3MainMergeItems(manual) 标签不符：%+v", manual)
	}
	if auto := m3MainMergeItems("auto"); len(auto) != 2 || auto[0].Value != "manual" || auto[1].Value != "auto" {
		t.Fatalf("当前 auto 不应重复追加选项：%+v", auto)
	}
	if empty := m3MainMergeItems(""); len(empty) != 2 {
		t.Fatalf("空 current 应仅返回两项合法选项（不追加空值未知项）：%+v", empty)
	}
	unknown := m3MainMergeItems("legacy-main")
	if len(unknown) != 3 || unknown[2].Value != "legacy-main" || unknown[2].Label != "legacy-main（当前值未识别）" {
		t.Fatalf("未知 current 应原样保留一项带未识别标签：%+v", unknown)
	}
}

// TestM3MainMergeLocalEngineHidesControl 验证真实 LocalEngine 的 MainMerge 恒空，M3 不渲染主分支合回
// 标签/下拉/帮助（既有 work/LocalEngine 行为保持）。
func TestM3MainMergeLocalEngineHidesControl(t *testing.T) {
	eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
	sp := SessionProjection{
		ID: "local-mm", Dir: `E:\repo`, Frozen: false, DefaultRole: "analyst",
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
	if v.MainMerge != "" || m3.m1.View().Draft.MainMerge != "" {
		t.Fatalf("LocalEngine 的 M3View/Draft MainMerge 必须为空：view=%q draft=%q", v.MainMerge, m3.m1.View().Draft.MainMerge)
	}
	tt := myui.NewTester(func() {
		renderM3Root(m3.View(), m3, defaultM3Actions(m3, M3Actions{}), nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	texts := strings.Join(tt.Texts(), "\n")
	for _, forbidden := range []string{
		"主分支合回", m3MainMergeManualLabel, m3MainMergeAutoLabel,
		m3MainMergeManualHelp, m3MainMergeAutoHelp, m3MainMergeScopeHelp, m3MainMergeFrozenHelp,
	} {
		if strings.Contains(texts, forbidden) {
			t.Fatalf("LocalEngine 不应显示主分支合回控件/说明 %q；texts=%s", forbidden, texts)
		}
	}
}

// TestM1MainMergeEmptyNoActiveAndInvalid 补齐 M1 控制器入口：空串→manual（有活动发精确命令并更新草稿），
// 无活动空串仅写本地归一 manual 且零命令，非法矩阵在有/无活动时本地拒绝零命令不改原状态。
func TestM1MainMergeEmptyNoActiveAndInvalid(t *testing.T) {
	t.Run("active empty normalizes manual", func(t *testing.T) {
		eng := newP52WorkMergeM1Engine(false, "manual")
		eng.proj.Sessions[0].MainMerge = "manual"
		c := NewController(eng)
		if err := c.SetDraftMainMerge(""); err != nil {
			t.Fatalf("M1 SetDraftMainMerge(\"\"): %v", err)
		}
		cmds := eng.commands()
		if len(cmds) != 1 || !reflect.DeepEqual(cmds[0], Command{Kind: "set-main-merge", SessionID: "s-1", MainMerge: "manual"}) {
			t.Fatalf("M1 空串应归一后发精确 MainMerge=manual：%+v", cmds)
		}
		if v := c.View(); v.Draft.MainMerge != "manual" || v.ActiveSession == nil || v.ActiveSession.MainMerge != "manual" || v.Notice != "" {
			t.Fatalf("M1 空串归一后 View 应为 manual 且无 Notice：draft=%+v active=%+v notice=%q", v.Draft, v.ActiveSession, v.Notice)
		}
		if err := c.SetDraftMainMerge("auto"); err != nil {
			t.Fatalf("M1 SetDraftMainMerge(auto): %v", err)
		}
		if err := c.SetDraftMainMerge(""); err != nil {
			t.Fatalf("M1 auto 后 SetDraftMainMerge(\"\"): %v", err)
		}
		cmds = eng.commands()
		if len(cmds) != 3 || !reflect.DeepEqual(cmds[2], Command{Kind: "set-main-merge", SessionID: "s-1", MainMerge: "manual"}) {
			t.Fatalf("M1 auto 后空串仍应归一为 manual 命令：%+v", cmds)
		}
		if v := c.View(); v.Draft.MainMerge != "manual" || v.ActiveSession.MainMerge != "manual" {
			t.Fatalf("M1 auto 后空串归一应回到 manual：%+v", v)
		}
	})

	t.Run("no active empty saves normalized manual without command", func(t *testing.T) {
		eng := &fakeM1Engine{proj: p52WorkMergeNoSessionProjection(p52WorkMergeM1Projection(false, "manual"))}
		c := NewController(eng)
		if err := c.SetDraftMainMerge(""); err != nil {
			t.Fatalf("M1 no-active SetDraftMainMerge(\"\"): %v", err)
		}
		if len(eng.commands()) != 0 {
			t.Fatalf("M1 无活动会话空串归一只写本地草稿，不得发命令：%+v", eng.commands())
		}
		v := c.View()
		if v.ActiveSession != nil || v.Draft.MainMerge != "manual" {
			t.Fatalf("M1 无活动会话空串应保存归一 manual：active=%+v draft=%+v", v.ActiveSession, v.Draft)
		}
	})

	t.Run("invalid matrix local rejects with zero commands and unchanged state", func(t *testing.T) {
		invalidModes := []string{"AUTO", " auto", "auto ", "manual ", "main", "true", "auto,main=manual"}
		for _, active := range []bool{true, false} {
			var eng *fakeM1Engine
			if active {
				eng = newP52WorkMergeM1Engine(false, "manual")
				eng.proj.Sessions[0].MainMerge = "manual"
			} else {
				eng = &fakeM1Engine{proj: p52WorkMergeNoSessionProjection(p52WorkMergeM1Projection(false, "manual"))}
			}
			c := NewController(eng)
			want := "manual"
			if !active {
				want = ""
			}
			for _, raw := range invalidModes {
				err := c.SetDraftMainMerge(raw)
				if err == nil || !strings.Contains(err.Error(), "非法 main 合并模式") {
					t.Fatalf("active=%t 非法 main 模式 %q 应被明确拒绝：%v", active, raw, err)
				}
			}
			if len(eng.commands()) != 0 {
				t.Fatalf("active=%t 非法 main 模式不得发命令：%+v", active, eng.commands())
			}
			if v := c.View(); v.Draft.MainMerge != want {
				t.Fatalf("active=%t 非法 main 模式不得改草稿（want %q）：draft=%+v", active, want, v.Draft)
			}
		}
	})
}

// TestP52WorkMergeTesterRejectedSelectionResetsVisibleValue 覆盖 reviewer-r116 I-1 的共享既有 work
// 选择器：后端拒绝 set-work-merge 后，下拉回同步显示真实 manual（不残留 auto），Notice 可见，零命令；
// 随后首条提交携带 manual。生产同构 renderM3Root+rev，而非整树重建。
func TestP52WorkMergeTesterRejectedSelectionResetsVisibleValue(t *testing.T) {
	eng := &m3WorkMergeFake{proj: p52WorkMergeM3Projection(false, "manual")}
	sentinel := errors.New("set-work-merge 后端拒绝：closed draft")
	eng.failKind, eng.failErr = "set-work-merge", sentinel
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click(m3WorkMergeManualLabel); err != nil {
		t.Fatalf("打开合并模式下拉失败: %v；texts=%s", err, tt.Texts())
	}
	tt.Frame()
	if err := tt.Click(m3WorkMergeAutoLabel); err != nil {
		t.Fatalf("点击 work auto 选项失败: %v；texts=%s", err, tt.Texts())
	}
	tt.Frame()
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	texts := strings.Join(tt.Texts(), "\n")
	if tt.HasText(m3WorkMergeAutoLabel) {
		t.Fatalf("后端拒绝后 work 下拉不得残留被拒绝的 auto 当前值；texts=%s", texts)
	}
	if !tt.HasText(m3WorkMergeManualLabel) {
		t.Fatalf("后端拒绝后 work 下拉应回同步显示真实 manual 当前值；texts=%s", texts)
	}
	if !strings.Contains(texts, sentinel.Error()) {
		t.Fatalf("后端拒绝的真实 Notice 应可见 %q；texts=%s", sentinel.Error(), texts)
	}
	if len(eng.cmds) != 0 {
		t.Fatalf("被拒绝的 work 选择不得记为成功命令：%+v", eng.cmds)
	}
	v := c.View()
	if v.WorkMerge != "manual" || v.MainMerge != "" {
		t.Fatalf("后端拒绝后 work 应保持 manual 且 MainMerge 空不伪造：%+v", v)
	}
	if err := c.SubmitInput("拒绝后提交应使用真实 manual work"); err != nil {
		t.Fatalf("拒绝后 SubmitInput: %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "submit-input" || eng.cmds[0].WorkMerge != "manual" {
		t.Fatalf("拒绝后首条提交必须携带 WorkMerge=manual：%+v", eng.cmds)
	}
}
