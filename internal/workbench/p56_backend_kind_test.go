package workbench_test

import (
	"context"
	"testing"
	"time"

	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// TestP56BackendProjectionKindEngine 验证真实 OpenEngineApp 的 workbench.Backend 只读元数据标记：
// Backend.Projection().BackendKind=="engine" 且 ui.NewM3Controller(backend).View().BackendKind=="engine"；
// 同时保持真实 LocalEngine 的只读类别为 local（不修改 Engine/Backend 的业务行为，不产生任何命令）。
func TestP56BackendProjectionKindEngine(t *testing.T) {
	env := newAppTestEnv(t, "should not be used")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	app, err := workbench.OpenEngineApp(ctx, env.options())
	if err != nil {
		t.Fatalf("OpenEngineApp: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = app.Close()
		}
	})
	if app.Backend == nil {
		t.Fatal("OpenEngineApp 应返回真实 Backend")
	}
	proj := app.Backend.Projection()
	if proj.BackendKind != "engine" {
		t.Fatalf("真实 Backend Projection.BackendKind=%q，want engine：%+v", proj.BackendKind, proj)
	}
	m3 := ui.NewM3Controller(app.Backend)
	if v := m3.View(); v.BackendKind != "engine" {
		t.Fatalf("真实 Backend 的 ui.NewM3Controller(backend).View().BackendKind=%q，want engine", v.BackendKind)
	}
	if got := app.Backend.Projection().BackendKind; got != "engine" {
		t.Fatalf("只读 View 后 Backend Projection.BackendKind 应仍为 engine：%q", got)
	}
	// 真实 LocalEngine 在 ui 包的 P56 测试中另有 1024 Tester 全流程覆盖；这里只核对跨包只读标记。
	local := ui.NewLocalEngine(ui.LocalEngineOptions{GlobalDir: t.TempDir()})
	if got := local.Projection().BackendKind; got != "local" {
		t.Fatalf("真实 LocalEngine Projection.BackendKind=%q，want local", got)
	}
	if err := app.Close(); err != nil {
		t.Fatalf("Close EngineApp: %v", err)
	}
	closed = true
	appAcquireLockProbe(t, env.dataRoot)
}
