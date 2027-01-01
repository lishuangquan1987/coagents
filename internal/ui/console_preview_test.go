package ui

import (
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
		renderM3Root(snap(), controller, actions, nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	f, err := os.Create(out)
	if err != nil {
		t.Fatalf("create preview %s: %v", out, err)
	}
	defer f.Close()
	if err := png.Encode(f, tt.Image()); err != nil {
		t.Fatalf("encode preview %s: %v", out, err)
	}
}

// TestConsolePreviewImage 仅在显式设置 COAGENTS_UI_PREVIEW_OUT / COAGENTS_UI_PREVIEW_ENGINE_OUT /
// COAGENTS_UI_PREVIEW_EMPTY_OUT / COAGENTS_UI_PREVIEW_DETAIL_OUT 时输出 Tester 截图，供人工检查深色壳层与
// 首屏/详情（不进入产品门）。
//
//   - COAGENTS_UI_PREVIEW_OUT：真实 LocalEngine + 真实 OpenWorkspace 的默认首屏（生产可达路径，
//     含本地只读引导、选择文件夹与角色团队只读态）。
//   - COAGENTS_UI_PREVIEW_ENGINE_OUT：engine 形态投影（BackendKind=engine、可编辑角色模板、
//     草稿 WorkMerge=manual 与 5 个发现实例）；它验证 engine 态布局，但仍是 Tester 夹具而非真实窗口。
//   - COAGENTS_UI_PREVIEW_EMPTY_OUT：真实 LocalEngine 尚未打开工作区的首次启动空态（生产可达路径，
//     含三步引导、工作区输入/选择/打开与本地只读引导）。
//   - COAGENTS_UI_PREVIEW_DETAIL_OUT：C3 详情抽屉夹具（m3DetailEngine：3 条 text/tool/超长输出（截断+仅诊断）
//     与真实动作按钮/禁用原因），在 1584×1067 展示 360px 右侧抽屉新布局；Tester 渲染，非真实 provider/真窗。
func TestConsolePreviewImage(t *testing.T) {
	localOut := os.Getenv("COAGENTS_UI_PREVIEW_OUT")
	engineOut := os.Getenv("COAGENTS_UI_PREVIEW_ENGINE_OUT")
	emptyOut := os.Getenv("COAGENTS_UI_PREVIEW_EMPTY_OUT")
	detailOut := os.Getenv("COAGENTS_UI_PREVIEW_DETAIL_OUT")
	if localOut == "" && engineOut == "" && emptyOut == "" && detailOut == "" {
		t.Skip("set COAGENTS_UI_PREVIEW_OUT, COAGENTS_UI_PREVIEW_ENGINE_OUT, COAGENTS_UI_PREVIEW_EMPTY_OUT and/or COAGENTS_UI_PREVIEW_DETAIL_OUT to render preview")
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
		p.BackendKind = "engine"
		p.RoleCatalogEditable = true
		p.Workspaces = []string{p7UIWorkspace, `E:\repo2`}
		fake := &m3WorkMergeFake{proj: p}
		c := NewM3Controller(fake)
		actions := defaultM3Actions(c, M3Actions{})
		writeConsolePreviewPNG(t, engineOut, c.View, c, actions)
	}
	if detailOut != "" {
		_, c := newM3DetailRenderController(1584, consoleDetailPreviewItems())
		actions := defaultM3Actions(c, M3Actions{})
		writeConsolePreviewPNG(t, detailOut, c.View, c, actions)
	}
}
