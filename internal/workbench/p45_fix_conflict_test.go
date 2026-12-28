package workbench_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

const p45SharedWS2TOML = `id = "shared"
name = "WS2 Shared"
sandbox = "read-only"
approval = "never"
schema = "none"
prompt = "ws2 shared prompt"

[[member]]
id = "lead"
agent = "inst-a"
`

func p45HasString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// TestP45FixUserRoleConflictSeesRestoredSessionsAndDrafts 覆盖审核 I-1 的真实 fixture 复现：
//   - ws2 不在 attempt Backend 的 WithWorkspaces，仅由 Engine 恢复会话的 Dir 已知；
//   - ws2 不在 WithWorkspaces，仅由 direct new-session(Workspace=ws2) 产生的本地草稿 Dir 已知。
//
// 两种情况下 ws2 都有 workspace 角色 shared；从 ws1 创建 user 作用域 shared 必须拒绝，
// 不得写全局文件/改 ws2 原文件。第二个场景同时省略 command 的 workspace 字段。
func TestP45FixUserRoleConflictSeesRestoredSessionsAndDrafts(t *testing.T) {
	t.Run("restored session workspace not in WithWorkspaces", func(t *testing.T) {
		env := p45NewEnv(t)
		ws1 := env.f.repo
		ws2 := initTestRepo(t)
		p2WriteRoleTemplate(t, ws2, "shared", p45SharedWS2TOML)
		ws2Path := p45RoleFile(env.globalDir, ws2, "workspace", "shared")
		orig, err := os.ReadFile(ws2Path)
		if err != nil {
			t.Fatalf("读取 ws2 原始 shared 模板: %v", err)
		}

		// 用另一个 Backend 在 ws2 启动并冻结真实 Engine 会话；随后仍用 env.b（仅 WithWorkspaces(ws1)）。
		bPrep := p2Backend(t, env.f,
			workbench.WithGlobalDir(env.globalDir),
			workbench.WithWorkspaces(ws2),
			workbench.WithMissionRef("refs/heads/main"),
			workbench.WithDiscovery(p45DiscoveryProjection(env.instances)),
			workbench.WithDriverBoot(env.boot, env.instances),
		)
		if err := bPrep.Submit(ui.Command{Kind: "open-workspace", Workspace: ws2}); err != nil {
			t.Fatalf("在 ws2 打开工作区: %v", err)
		}
		if err := bPrep.Submit(ui.Command{Kind: "submit-input", SessionID: "ws-1", Text: "ws2 恢复会话"}); err != nil {
			t.Fatalf("在 ws2 冻结恢复会话: %v", err)
		}
		runID, runState := p2CurrentRun(t, env.f, "ws-1")
		step := p2StepByKind(t, runState, engine.StepKindInitial)
		p2WaitStep(t, env.f, runID, step.ID, engine.StepDone)

		attack := env.b
		ep := attack.Projection()
		if p45HasString(ep.Workspaces, ws2) {
			t.Fatalf("夹具前提：attempt Backend 的 b.workspaces 不应包含 ws2：%v", ep.Workspaces)
		}
		sess, ok := env.f.eng.Projection().Sessions["ws-1"]
		if !ok || cleanOptionalDirForTest(sess.Dir) != cleanOptionalDirForTest(ws2) {
			t.Fatalf("夹具前提：Engine 投影应以 ws2 会话作为唯一已知来源：sess=%+v ws2=%s", sess, ws2)
		}

		fields := p45Fields("shared", "Global Shared", "global prompt", "read-only", "user", ws1,
			`[{"localId":"lead","agent":"inst-a","model":""}]`)
		err = p45Submit(t, attack, fields)
		if err == nil || !strings.Contains(err.Error(), "占用") {
			t.Fatalf("user shared 必须检测到仅由恢复会话已知的 ws2 workspace 冲突并拒绝：%v", err)
		}
		globalPath := p45RoleFile(env.globalDir, ws1, "user", "shared")
		if _, statErr := os.Stat(globalPath); !os.IsNotExist(statErr) {
			t.Fatalf("拒绝后不得写全局角色文件 %s：%v", globalPath, statErr)
		}
		if files := p45AllCustomRoleFiles(t, env.globalDir, ws1); len(files) != 0 {
			t.Fatalf("拒绝后 user/ws1 角色目录应为空：%v", files)
		}
		after, readErr := os.ReadFile(ws2Path)
		if readErr != nil || string(after) != string(orig) {
			t.Fatalf("拒绝后 ws2 原 shared 模板字节不得改变：err=%v\nbefore=%q\nafter=%q", readErr, orig, after)
		}
	})

	t.Run("local draft workspace and omitted workspace field", func(t *testing.T) {
		env := p45NewEnv(t)
		ws1 := env.f.repo
		ws2 := initTestRepo(t)
		p2WriteRoleTemplate(t, ws2, "shared", p45SharedWS2TOML)
		ws2Path := p45RoleFile(env.globalDir, ws2, "workspace", "shared")
		orig, err := os.ReadFile(ws2Path)
		if err != nil {
			t.Fatalf("读取 ws2 原始 shared 模板: %v", err)
		}

		// new-session 显式 Workspace 只建本地草稿（Dir=ws2），不会把 ws2 加入 b.workspaces。
		if err := env.b.Submit(ui.Command{Kind: "new-session", Workspace: ws2}); err != nil {
			t.Fatalf("以 ws2 创建本地草稿: %v", err)
		}
		ep := env.b.Projection()
		if p45HasString(ep.Workspaces, ws2) {
			t.Fatalf("夹具前提：b.workspaces 不应包含 ws2：%v", ep.Workspaces)
		}
		draft := p2FindSession(t, ep, ep.ActiveSessionID)
		if cleanOptionalDirForTest(draft.Dir) != cleanOptionalDirForTest(ws2) || draft.Frozen {
			t.Fatalf("夹具前提：活动项应为 ws2 未冻结本地草稿：%+v", draft)
		}
		if len(env.f.eng.Projection().Sessions) != 0 {
			t.Fatal("夹具前提：草稿场景 Engine 不应有会话")
		}

		fields := p45Fields("shared", "Global Shared", "global prompt", "read-only", "user", "",
			`[{"localId":"lead","agent":"inst-a","model":""}]`)
		delete(fields, "workspace") // direct API 省略 workspace
		err = p45Submit(t, env.b, fields)
		if err == nil || !strings.Contains(err.Error(), "占用") {
			t.Fatalf("省略 workspace 的 user shared 必须检测到仅由本地草稿已知的 ws2 冲突并拒绝：%v", err)
		}
		globalPath := p45RoleFile(env.globalDir, ws1, "user", "shared")
		if _, statErr := os.Stat(globalPath); !os.IsNotExist(statErr) {
			t.Fatalf("拒绝后不得写全局角色文件 %s：%v", globalPath, statErr)
		}
		if files := p45AllCustomRoleFiles(t, env.globalDir, ws1); len(files) != 0 {
			t.Fatalf("拒绝后 user/ws1 角色目录应为空：%v", files)
		}
		after, readErr := os.ReadFile(ws2Path)
		if readErr != nil || string(after) != string(orig) {
			t.Fatalf("拒绝后 ws2 原 shared 模板字节不得改变：err=%v\nbefore=%q\nafter=%q", readErr, orig, after)
		}
	})
}

func cleanOptionalDirForTest(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}
