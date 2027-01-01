package ui

import (
	"crypto/sha256"
	"fmt"
	"image/png"
	"os"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// writeConsolePreviewPNG 渲染一张 1584×1067 Tester 截图。仅用于本地视觉检查与证据，
// 不参与普通测试断言，不伪造真窗/CUA/产品门证据。
func writeConsolePreviewPNG(t *testing.T, out string, snap func() M3View, controller *M3Controller, actions M3Actions) {
	t.Helper()
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(snap(), controller, actions, nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	encodeTesterPNG(t, tt, out)
}

func encodeTesterPNG(t *testing.T, tt *myui.Tester, out string) {
	t.Helper()
	f, err := os.Create(out)
	if err != nil {
		t.Fatalf("create preview %s: %v", out, err)
	}
	defer f.Close()
	if err := png.Encode(f, tt.Image()); err != nil {
		t.Fatalf("encode preview %s: %v", out, err)
	}
}

// writeD1PreviewPNGWithClick 先点击指定可访问名称再截图；仅用于 D1 新布局人工视觉检查，
// 不参与普通测试断言，不伪造真窗/CUA/产品门证据。
func writeD1PreviewPNGWithClick(t *testing.T, out string, snap func() M3View, controller *M3Controller, actions M3Actions, clicks ...string) {
	t.Helper()
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3GroupRoot(snap(), controller, actions, rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	for _, label := range clicks {
		if err := tt.Click(label); err != nil {
			t.Fatalf("D1 preview click %q: %v; texts=%v", label, err, tt.Texts())
		}
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}
	encodeTesterPNG(t, tt, out)
}

// verdictPreviewDigest 计算预览夹具 verdict.json 原文的 SHA256，使预览中的 Verdict 摘要与逐条明细
// 来自同一段夹具原文（仅样式样本，不代表真实 DSH 运行或真实 provider 判定）。
func verdictPreviewDigest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%x", sum[:])
}

// TestConsolePreviewImage 仅在显式设置 COAGENTS_UI_PREVIEW_OUT / COAGENTS_UI_PREVIEW_ENGINE_OUT /
// COAGENTS_UI_PREVIEW_EMPTY_OUT / COAGENTS_UI_PREVIEW_DETAIL_OUT / COAGENTS_UI_PREVIEW_VERDICT_OUT /
// COAGENTS_UI_PREVIEW_AC_OUT / COAGENTS_UI_PREVIEW_AC_FAIL_OUT 时输出 Tester 截图，供人工检查
// 深色壳层与首屏/详情/终验页/逐条 AC 验证明细（不进入产品门）。
//
//   - COAGENTS_UI_PREVIEW_OUT：真实 LocalEngine + 真实 OpenWorkspace 的默认首屏（生产可达路径，
//     含本地只读引导、选择文件夹与角色团队只读态）。
//   - COAGENTS_UI_PREVIEW_ENGINE_OUT：engine 形态投影（BackendKind=engine、可编辑角色模板、
//     草稿 WorkMerge=manual、MainMerge=manual 与 5 个发现实例）；它验证 engine 态布局，但仍是 Tester 夹具而非真实窗口。
//   - COAGENTS_UI_PREVIEW_EMPTY_OUT：真实 LocalEngine 尚未打开工作区的首次启动空态（生产可达路径，
//     含三步引导、工作区输入/选择/打开与本地只读引导）。
//   - COAGENTS_UI_PREVIEW_DETAIL_OUT：C3 详情抽屉夹具（m3DetailEngine：3 条 text/tool/超长输出（截断+仅诊断）
//     与真实动作按钮/禁用原因），在 1584×1067 展示 360px 右侧抽屉新布局；Tester 渲染，非真实 provider/真窗。
//   - COAGENTS_UI_PREVIEW_VERDICT_OUT：C4 终验数据面夹具（engine 形态 p7UIProjection + active RunProjection 的
//     FinalVerdict*/MainMerge* 字段；终验页签截图，1584×1067）；Tester 渲染，非真实 provider/真窗。
//   - COAGENTS_UI_PREVIEW_AC_OUT：C6 逐条 AC 验收卡夹具（合法 pass、3 条 AC 全通过 + 证据原文；主滚动到
//     逐条卡）；digest 由夹具 verdict.json 原文 SHA256 计算，仅样式样本；Tester 渲染，非真实 provider/真窗。
//   - COAGENTS_UI_PREVIEW_AC_FAIL_OUT：C6 逐条 AC 验收卡夹具（合法 fail、AC-2 未通过 + 两项通过；主滚动到
//     逐条卡）；digest 由夹具原文 SHA256 计算，仅样式样本；Tester 渲染，非真实 provider/真窗。
func TestConsolePreviewImage(t *testing.T) {
	localOut := os.Getenv("COAGENTS_UI_PREVIEW_OUT")
	engineOut := os.Getenv("COAGENTS_UI_PREVIEW_ENGINE_OUT")
	emptyOut := os.Getenv("COAGENTS_UI_PREVIEW_EMPTY_OUT")
	detailOut := os.Getenv("COAGENTS_UI_PREVIEW_DETAIL_OUT")
	verdictOut := os.Getenv("COAGENTS_UI_PREVIEW_VERDICT_OUT")
	acOut := os.Getenv("COAGENTS_UI_PREVIEW_AC_OUT")
	acFailOut := os.Getenv("COAGENTS_UI_PREVIEW_AC_FAIL_OUT")
	groupChatOut := os.Getenv("COAGENTS_UI_PREVIEW_GROUP_CHAT_OUT")
	groupSettingsOut := os.Getenv("COAGENTS_UI_PREVIEW_GROUP_SETTINGS_OUT")
	groupRolesOut := os.Getenv("COAGENTS_UI_PREVIEW_GROUP_ROLES_OUT")
	if localOut == "" && engineOut == "" && emptyOut == "" && detailOut == "" && verdictOut == "" && acOut == "" && acFailOut == "" &&
		groupChatOut == "" && groupSettingsOut == "" && groupRolesOut == "" {
		t.Skip("set COAGENTS_UI_PREVIEW_OUT, COAGENTS_UI_PREVIEW_ENGINE_OUT, COAGENTS_UI_PREVIEW_EMPTY_OUT, COAGENTS_UI_PREVIEW_DETAIL_OUT, COAGENTS_UI_PREVIEW_VERDICT_OUT, COAGENTS_UI_PREVIEW_AC_OUT, COAGENTS_UI_PREVIEW_AC_FAIL_OUT and/or D1 group preview envs (COAGENTS_UI_PREVIEW_GROUP_CHAT_OUT / _GROUP_SETTINGS_OUT / _GROUP_ROLES_OUT) to render preview")
	}
	if emptyOut != "" {
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir()})
		c := NewM3Controller(eng)
		actions := defaultM3Actions(c, M3Actions{})
		writeConsolePreviewPNG(t, emptyOut, c.View, c, actions)
	}
	if localOut != "" {
		repo := initGitRepo(t)
		eng := NewLocalEngine(LocalEngineOptions{GlobalDir: t.TempDir(), ScopeGate: &recordingScopeGate{}})
		c := NewM3Controller(eng)
		if err := c.OpenWorkspace(repo); err != nil {
			t.Fatalf("LocalEngine open-workspace: %v", err)
		}
		actions := defaultM3Actions(c, M3Actions{})
		writeConsolePreviewPNG(t, localOut, c.View, c, actions)
	}
	if engineOut != "" {
		p := p52WorkMergeM3Projection(false, "manual")
		p.Sessions[1].MainMerge = "manual"
		p.BackendKind = "engine"
		p.RoleCatalogEditable = true
		p.Workspaces = []string{p7UIWorkspace, `E:\repo2`}
		fake := &m3WorkMergeFake{proj: p}
		c := NewM3Controller(fake)
		actions := defaultM3Actions(c, M3Actions{})
		writeConsolePreviewPNG(t, engineOut, c.View, c, actions)
	}
	// D1 群聊优先布局预览：同一 engine 形态投影+真实 controller 投影路径；群聊样本消息仅用于展示
	// 气泡标签/角色最新活动（标明为视觉样本），不冒充真实 DSH 运行或模型输出。
	if groupChatOut != "" || groupSettingsOut != "" || groupRolesOut != "" {
		p := p52WorkMergeM3Projection(false, "manual")
		p.Sessions[1].MainMerge = "manual"
		p.BackendKind = "engine"
		p.RoleCatalogEditable = true
		p.Workspaces = []string{p7UIWorkspace, `E:\repo2`}
		fake := &m3WorkMergeFake{proj: p}
		c := NewM3Controller(fake)
		c.SetWindowWidth(1584)
		c.SetMessages([]Message{
			{ID: "d1-user", RunID: "run-d1", Author: "user", Kind: "user-input", Body: "写一个计算器"},
			{ID: "d1-analyst", RunID: "run-d1", Author: "analyst.analyst", Role: "analyst", Kind: "spec", Summary: "需求分析：四则运算、历史记录与桌面窗口。", Body: "需求分析：四则运算、历史记录与桌面窗口。"},
			{ID: "d1-coder", RunID: "run-d1", Author: "coder.c1", Role: "coder", Kind: "coder-result", Summary: "已实现计算器核心与桌面界面。", Body: "已实现计算器核心与桌面界面。"},
			{ID: "d1-reviewer", RunID: "run-d1", Author: "reviewer.r1", Role: "reviewer", Kind: "review", Summary: "正在核对边界条件与历史记录。", Body: "正在核对边界条件与历史记录。"},
		})
		actions := defaultM3Actions(c, M3Actions{})
		if groupChatOut != "" {
			writeConsolePreviewPNG(t, groupChatOut, c.View, c, actions)
		}
		if groupSettingsOut != "" {
			writeD1PreviewPNGWithClick(t, groupSettingsOut, c.View, c, actions, "设置")
		}
		if groupRolesOut != "" {
			writeD1PreviewPNGWithClick(t, groupRolesOut, c.View, c, actions, "管理角色", "编辑成员")
		}
	}
	if detailOut != "" {
		_, c := newM3DetailRenderController(1584, consoleDetailPreviewItems())
		actions := defaultM3Actions(c, M3Actions{})
		writeConsolePreviewPNG(t, detailOut, c.View, c, actions)
	}
	if verdictOut != "" {
		// 终验页签需通过真实页签点击进入，不能靠默认对话首屏；夹具值取本轮计算器真实验收 digest/SHA 仅作展示样本。
		p := consoleVerdictProjection("pass", "2d21ae84591b0f2bb3f96907aea88222ae74589ce019a4592fc4ef87804525e2", "")
		c := NewM3Controller(&m3StubEngine{proj: p})
		c.SetWindowWidth(1584)
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
		}, 1584, 1067)
		defer tt.Close()
		tt.Frame()
		if err := tt.Click("终验"); err != nil {
			t.Fatalf("verdict preview click 终验: %v; texts=%v", err, tt.Texts())
		}
		tt.Frame()
		encodeTesterPNG(t, tt, verdictOut)
	}
	// C6 逐条 AC 验收预览：从真实终验页签进入并滚动主区，让主卡下方的新「逐条 AC 验收」卡完整可见。
	renderACPreview := func(out, raw, overall, reason string) {
		p := consoleVerdictProjection(overall, verdictPreviewDigest(raw), reason)
		rp := p.Sessions[0].Run
		// 本轮只展示逐条明细卡；不混入 C4/C5 的主分支合并真实样本值。
		rp.MainMergeStatus = ""
		rp.MainMergeSHA = ""
		rp.MainMergeReason = ""
		rp.FinalVerdictACs = []string{"AC-1", "AC-2", "AC-3"}
		if overall == "pass" {
			rp.FinalVerdictItems = []VerdictItemView{
				{AC: "AC-1", Pass: true, Evidence: "go test ./... 全部通过"},
				{AC: "AC-2", Pass: true, Evidence: "模块 B 与需求逐项比对通过"},
				{AC: "AC-3", Pass: true, Evidence: "README 已更新并核对"},
			}
		} else {
			rp.FinalVerdictItems = []VerdictItemView{
				{AC: "AC-1", Pass: true, Evidence: "go test ./... 全部用例通过"},
				{AC: "AC-2", Pass: false, Evidence: "缺少模块 B 的实现，未满足"},
				{AC: "AC-3", Pass: true, Evidence: "README 已更新并核对"},
			}
		}
		c := NewM3Controller(&m3StubEngine{proj: p})
		c.SetWindowWidth(1584)
		tt := myui.NewTester(func() {
			applyConsoleTheme()
			renderM3GroupRoot(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
		}, 1584, 1067)
		defer tt.Close()
		tt.Frame()
		if err := tt.Click("终验"); err != nil {
			t.Fatalf("AC preview click 终验: %v; texts=%v", err, tt.Texts())
		}
		tt.Frame()
		// 滚到最后一条证据完整可见，同时确认新卡标题仍在视口内（整张逐条卡可见）。
		consoleDetailRevealDown(t, tt, "证据：README 已更新并核对", 1584)
		if !consoleDetailFullyVisible(t, tt, "逐条 AC 验收") {
			t.Fatalf("AC preview 滚动到末条证据后「逐条 AC 验收」标题未完整可见")
		}
		tt.Frame()
		encodeTesterPNG(t, tt, out)
	}
	if acOut != "" {
		raw := `{"items":[{"ac":"AC-1","pass":true,"evidence":"go test ./... 全部通过"},{"ac":"AC-2","pass":true,"evidence":"模块 B 与需求逐项比对通过"},{"ac":"AC-3","pass":true,"evidence":"README 已更新并核对"}],"overall":"pass"}`
		renderACPreview(acOut, raw, "pass", "")
	}
	if acFailOut != "" {
		raw := `{"items":[{"ac":"AC-1","pass":true,"evidence":"go test ./... 全部用例通过"},{"ac":"AC-2","pass":false,"evidence":"缺少模块 B 的实现，未满足"},{"ac":"AC-3","pass":true,"evidence":"README 已更新并核对"}],"overall":"fail"}`
		renderACPreview(acFailOut, raw, "fail", "verdict.json overall=fail（AC-2 未满足）")
	}
}
