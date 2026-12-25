package workbench_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"coagents/internal/engine"
	"coagents/internal/ui"
	"coagents/internal/workbench"
)

// p5FileSnap 是一个文件的内容哈希 + 大小 + mtime（只读列表前后必须逐项不变）。
type p5FileSnap struct {
	Hash    string
	Size    int64
	ModTime time.Time
}

// p5SnapshotTree 递归记录 root 下全部普通文件的 hash/大小/mtime；不跟随目录符号链接细节（测试夹具无链接）。
func p5SnapshotTree(t *testing.T, root string) map[string]p5FileSnap {
	t.Helper()
	out := make(map[string]p5FileSnap)
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		out[filepath.ToSlash(rel)] = p5FileSnap{
			Hash: fmt.Sprintf("%x", sha256.Sum256(b)), Size: info.Size(), ModTime: info.ModTime(),
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("快照 %s 失败: %v", root, walkErr)
	}
	return out
}

// p5WriteJSONFixture 写测试夹具 JSON（先建目录；只用于测试根，不触碰真实数据根）。
func p5WriteJSONFixture(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建夹具目录 %s: %v", filepath.Dir(path), err)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("编码夹具 %s: %v", path, err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatalf("写入夹具 %s: %v", path, err)
	}
}

// p5AssertListingUntouched 在只读调用前后比较整棵数据根文件快照（内容 hash/大小/mtime）。
func p5AssertListingUntouched(t *testing.T, root string, call func() (workbench.EngineSessionsListing, error)) {
	t.Helper()
	before := p5SnapshotTree(t, root)
	listing, err := call()
	if err != nil {
		t.Fatalf("ReadEngineSessions 应成功: %v", err)
	}
	after := p5SnapshotTree(t, root)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("ReadEngineSessions 改动了数据根文件（hash/大小/mtime 或新增/删除文件）:\nbefore=%+v\nafter=%+v\nlisting=%+v",
			before, after, listing)
	}
}

// TestReadEngineSessionsReadOnlyAndHandlesCorruption 覆盖 sessions 只读持久列表的全部契约：
// 真实 Engine 数据可读且读前后 hash/mtime 不变、不取锁/不建临时文件/不触发 Agent；可与运行中 EngineApp
// （含真实在飞步骤写入）并发读取；排序/orphan/missing-run/非目标文件跳过；缺失数据根为空；
// 损坏/不可读会话或 run 文件返回带真实路径的错误；重复会话 id 也报错。
func TestReadEngineSessionsReadOnlyAndHandlesCorruption(t *testing.T) {
	t.Run("real data read-only and concurrent with running engine", func(t *testing.T) {
		env := newAppTestEnv(t, "sessions read-only final")
		res, err := workbench.RunEngineTurn(context.Background(), workbench.EngineRunRequest{
			Dir: env.repo, Role: "analyst", Prompt: "生成只读 sessions 夹具", App: env.options(),
		})
		if err != nil || res == nil || res.Outcome != workbench.EngineRunCompleted {
			t.Fatalf("前置 RunEngineTurn 应完成: res=%+v err=%v", res, err)
		}
		if _, serr := os.Stat(filepath.Join(env.dataRoot, "sessions", res.SessionID+".json")); serr != nil {
			t.Fatalf("前置：应已落盘 sessions/<id>.json: %v", serr)
		}
		if _, serr := os.Stat(filepath.Join(env.dataRoot, "runs", res.RunID, "engine-state.json")); serr != nil {
			t.Fatalf("前置：应已落盘 runs/<id>/engine-state.json: %v", serr)
		}

		// 关闭后的真实数据：读多次，整棵数据根 hash/大小/mtime 完全不变（不新增锁/临时文件、不改文件）。
		before := p5SnapshotTree(t, env.dataRoot)
		var listing workbench.EngineSessionsListing
		for i := 0; i < 3; i++ {
			var lerr error
			listing, lerr = workbench.ReadEngineSessions(env.dataRoot)
			if lerr != nil {
				t.Fatalf("第 %d 次 ReadEngineSessions: %v", i+1, lerr)
			}
		}
		after := p5SnapshotTree(t, env.dataRoot)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("ReadEngineSessions 不得改写/新增/删除任何文件:\nbefore=%+v\nafter=%+v", before, after)
		}
		if listing.DataRoot != filepath.Clean(env.dataRoot) {
			t.Fatalf("DataRoot = %q, want %q", listing.DataRoot, filepath.Clean(env.dataRoot))
		}
		if len(listing.Sessions) != 1 || len(listing.OrphanRuns) != 0 {
			t.Fatalf("真实数据应恰有 1 会话且无 orphan: %+v", listing)
		}
		sess := listing.Sessions[0]
		if sess.ID != res.SessionID || sess.Dir != filepath.Clean(env.repo) || sess.DefaultRole != "analyst" ||
			!sess.Frozen || sess.Closed || len(sess.MissingRunIDs) != 0 {
			t.Fatalf("会话字段应为真实冻结会话: %+v", sess)
		}
		if len(sess.Runs) != 1 || sess.Runs[0].ID != res.RunID || sess.Runs[0].SessionID != res.SessionID ||
			sess.Runs[0].State != "finished" || !sess.Runs[0].Finished || sess.Runs[0].NeedsHuman ||
			sess.Runs[0].StepCount != 1 || sess.Runs[0].CreatedAt.IsZero() {
			t.Fatalf("run 摘要应为真实完成事实: %+v", sess.Runs)
		}
		if got := env.fake.requestCount(); got != 1 {
			t.Fatalf("只读读取不得调用 Agent，实际累计 %d", got)
		}

		// 运行中的真实 EngineApp（持数据根锁）并发读取必须成功；随后通过真实 Backend 发起续聊，
		// 在在飞 step 运行/完成（Engine 原子写 engine-state.json）期间持续只读轮询，不能报错也不能干扰写入。
		releaseGate := make(chan struct{})
		gate := &p5GateAgent{started: make(chan struct{}, 1), release: releaseGate, final: "running engine final"}
		liveOpts := p5OptionsWithAgent(env, gate)
		app, oerr := workbench.OpenEngineApp(context.Background(), liveOpts)
		if oerr != nil {
			t.Fatalf("打开运行中 EngineApp: %v", oerr)
		}
		beforeOpenReads := p5SnapshotTree(t, env.dataRoot)
		for i := 0; i < 3; i++ {
			if l, lerr := workbench.ReadEngineSessions(env.dataRoot); lerr != nil || len(l.Sessions) != 1 || l.Sessions[0].ID != res.SessionID {
				t.Fatalf("EngineApp 运行期间只读读取失败: i=%d listing=%+v err=%v", i, l, lerr)
			}
		}
		afterOpenReads := p5SnapshotTree(t, env.dataRoot)
		if !reflect.DeepEqual(beforeOpenReads, afterOpenReads) {
			t.Fatalf("运行期间 ReadEngineSessions 不得改动文件:\nbefore=%+v\nafter=%+v", beforeOpenReads, afterOpenReads)
		}

		active := app.Backend.Projection().ActiveSessionID
		if active != res.SessionID {
			t.Fatalf("运行中 Backend 活动会话应为已有冻结会话 %q，实际 %q", res.SessionID, active)
		}
		if serr := app.Backend.Submit(ui.Command{
			Kind: "submit-input", SessionID: active, Workspace: env.repo,
			Text: "在运行中的 Engine 上并发读取 sessions",
		}); serr != nil {
			t.Fatalf("真实 Backend 续聊 submit-input 失败: %v", serr)
		}
		p5WaitSignal(t, gate.started, "续聊步骤 runner 启动", 45*time.Second)

		// 在飞期间列出：应出现同一 session 下的第二个 run（State=running/finished=false），第一个 run 仍为 finished。
		liveListing, lerr := workbench.ReadEngineSessions(env.dataRoot)
		if lerr != nil {
			t.Fatalf("在飞期间 ReadEngineSessions: %v", lerr)
		}
		if len(liveListing.Sessions) != 1 || len(liveListing.OrphanRuns) != 0 {
			t.Fatalf("在飞期间应仍为 1 会话/无 orphan: %+v", liveListing)
		}
		if len(liveListing.Sessions[0].Runs) != 2 {
			t.Fatalf("在飞期间应读到 2 个持久 run（旧 finished + 新 running）: %+v", liveListing.Sessions[0].Runs)
		}
		newRunID := ""
		for _, r := range liveListing.Sessions[0].Runs {
			if r.ID != res.RunID {
				newRunID = r.ID
				if r.SessionID != res.SessionID || r.Finished || r.NeedsHuman || r.State != "running" || r.StepCount < 1 {
					t.Fatalf("在飞新 run 摘要应为真实 running 事实: %+v", r)
				}
			}
		}
		if newRunID == "" {
			t.Fatalf("在飞期间未读到新 run: %+v", liveListing.Sessions[0].Runs)
		}

		// 释放步骤并轮询直到新 run 完成：Engine 在完成时原子替换 engine-state.json；只读读取不得报错。
		close(releaseGate)
		var finalListing workbench.EngineSessionsListing
		deadline := time.Now().Add(45 * time.Second)
		for {
			finalListing, lerr = workbench.ReadEngineSessions(env.dataRoot)
			if lerr != nil {
				if time.Now().After(deadline) {
					t.Fatalf("在步骤完成/落盘期间只读读取失败（超时）: %v", lerr)
				}
				// 文件缺失等瞬态不作为错误；继续重试直到期限（本实现共享删除不会阻塞 Engine 写入）。
				continue
			}
			if len(finalListing.Sessions) != 1 {
				// 只读快照在极短窗口里可能读不到刚替换中的会话文件；仅作为瞬态继续重试，最终仍须完整。
				if time.Now().After(deadline) {
					t.Fatalf("等待续聊期间会话快照不完整（超时）: %+v", finalListing)
				}
				continue
			}
			done := false
			for _, r := range finalListing.Sessions[0].Runs {
				if r.ID == newRunID && !r.Finished && r.State == "idle" && r.StepCount == 1 {
					done = true
				}
			}
			if done {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("等待续聊 run 完成落盘超时: %+v", finalListing.Sessions[0].Runs)
			}
		}
		if cerr := app.Close(); cerr != nil {
			t.Fatalf("app.Close: %v", cerr)
		}
		// 第二次真实读取（关闭后）仍必须与首次只读调用前后无副作用；最终会话有两个持久 run。
		closedListing, lerr := workbench.ReadEngineSessions(env.dataRoot)
		if lerr != nil {
			t.Fatalf("关闭后 ReadEngineSessions: %v", lerr)
		}
		if len(closedListing.Sessions) != 1 || len(closedListing.Sessions[0].Runs) != 2 {
			t.Fatalf("最终应仍为 1 会话/2 run: %+v", closedListing)
		}
		if closedListing.Sessions[0].Runs[0].ID != res.RunID || !closedListing.Sessions[0].Runs[0].Finished {
			t.Fatalf("旧 run 应排在先且保持 finished: %+v", closedListing.Sessions[0].Runs)
		}
		if got := env.fake.requestCount(); got != 1 {
			t.Fatalf("整个只读/concurrent 流程不得触发 env.fake（用 gate agent 续聊），实际 %d", got)
		}
		if got := gate.calls.Load(); got != 1 {
			t.Fatalf("续聊 gate agent 应恰好调用 1 次，实际 %d", got)
		}
		p5AssertNoFinishCommands(t, env.dataRoot, newRunID)
		appAcquireLockProbe(t, env.dataRoot)
	})

	t.Run("stable sorting orphans missing runs and skipped non-target files", func(t *testing.T) {
		root := t.TempDir()
		t0 := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)
		const (
			dirA   = "/repos/a"
			dirB   = `D:\repos\b`
			reason = "步骤执行失败: quota"
		)
		// 会话：s-a/s-b/s-c 按 ID 排序；s-b 的 RunIDs 原文保留并引用一个缺失 run（missing-run）。
		p5WriteJSONFixture(t, filepath.Join(root, "sessions", "s-b.json"), engine.SessionState{
			ID: "s-b", Dir: dirB, DefaultRole: "analyst", Frozen: true, Closed: false,
			RunIDs: []string{"run-b2", "run-b1", "run-b-missing"},
		})
		p5WriteJSONFixture(t, filepath.Join(root, "sessions", "s-a.json"), engine.SessionState{
			ID: "s-a", Dir: dirA, DefaultRole: "coder", Frozen: true, Closed: true,
			RunIDs: []string{"run-a1"},
		})
		p5WriteJSONFixture(t, filepath.Join(root, "sessions", "s-c.json"), engine.SessionState{
			ID: "s-c", Dir: "/repos/c", DefaultRole: "reviewer", Frozen: true, Closed: false,
		})

		// run：s-b 的 b1(1h)/b2(2h)；s-a a1(1h)；s-c 两个相同 CreatedAt 的 tie-a/tie-z（按 ID 决胜）；均含 steps 计数。
		writeRun := func(dir string, r engine.RunState) {
			p5WriteJSONFixture(t, filepath.Join(root, "runs", dir, "engine-state.json"), map[string]any{"run": r})
		}
		writeRun("run-b2", engine.RunState{
			ID: "run-b2", SessionID: "s-b", State: "needs-human", NeedsHuman: true, Reason: reason,
			CreatedAt: t0.Add(2 * time.Hour), Steps: map[string]*engine.Step{"b2-s1": {Status: engine.StepFailed}},
			PendingManualRework: &engine.PendingManualRework{
				ActionID: "act-wait", PackageID: "WP-1", Status: "waiting-stop-evidence", Reason: "人工打回原因原文",
				Actor: "local-user", CreatedAt: t0,
			},
		})
		writeRun("run-b1", engine.RunState{
			ID: "run-b1", SessionID: "s-b", State: "finished", Finished: true,
			CreatedAt: t0.Add(time.Hour), Steps: map[string]*engine.Step{"b1-s1": {Status: engine.StepDone}},
		})
		writeRun("run-a1", engine.RunState{
			ID: "run-a1", SessionID: "s-a", State: "idle", CreatedAt: t0.Add(time.Hour),
			Steps: map[string]*engine.Step{"a1-s1": {Status: engine.StepDone}, "a1-s2": {Status: engine.StepDone}},
		})
		writeRun("run-tie-z", engine.RunState{ID: "run-tie-z", SessionID: "s-c", State: "idle", CreatedAt: t0.Add(3 * time.Hour)})
		writeRun("run-tie-a", engine.RunState{ID: "run-tie-a", SessionID: "s-c", State: "idle", CreatedAt: t0.Add(3 * time.Hour)})
		// orphan runs（session-missing）：按真实 SessionID 单列，不丢弃；包含空 SessionID 与更早/更晚 CreatedAt 以验证排序。
		writeRun("run-z", engine.RunState{
			ID: "run-z", SessionID: "s-missing", State: "needs-human", NeedsHuman: true, Reason: "orphan reason",
			CreatedAt: t0.Add(4 * time.Hour), Steps: map[string]*engine.Step{"z1": {Status: engine.StepFailed}},
		})
		writeRun("run-o", engine.RunState{
			ID: "run-o", SessionID: "s-missing-2", State: "finished", Finished: true,
			CreatedAt: t0.Add(30 * time.Minute),
		})
		writeRun("run-nosid", engine.RunState{ID: "run-nosid", State: "idle", CreatedAt: t0})

		// 非目标/临时/备份文件与尚未落盘的 run 目录：必须跳过且不报错。
		for _, junk := range []string{
			filepath.Join(root, "sessions", ".tmp-engine-123.json"),
			filepath.Join(root, "sessions", ".tmp-engine-456"),
			filepath.Join(root, "sessions", "notes.txt"),
			filepath.Join(root, "sessions", "old.json.bak"),
			filepath.Join(root, "runs", "README.txt"),
		} {
			if err := os.MkdirAll(filepath.Dir(junk), 0o755); err != nil {
				t.Fatalf("mk junk dir: %v", err)
			}
			if err := os.WriteFile(junk, []byte("{this is not valid json"), 0o644); err != nil {
				t.Fatalf("write junk %s: %v", junk, err)
			}
		}
		writeRunJunk := func(path string) {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatalf("mk run junk dir: %v", err)
			}
			if err := os.WriteFile(path, []byte("{not valid json"), 0o644); err != nil {
				t.Fatalf("write run junk %s: %v", path, err)
			}
		}
		writeRunJunk(filepath.Join(root, "runs", "run-b1", ".tmp-engine-abc"))
		writeRunJunk(filepath.Join(root, "runs", "run-b1", "engine-state.json.bak"))
		if err := os.MkdirAll(filepath.Join(root, "runs", "run-empty-no-state"), 0o755); err != nil {
			t.Fatalf("创建尚无 engine-state 的 run 目录: %v", err)
		}

		before := p5SnapshotTree(t, root)
		listing, lerr := workbench.ReadEngineSessions(root)
		if lerr != nil {
			t.Fatalf("ReadEngineSessions: %v", lerr)
		}
		after := p5SnapshotTree(t, root)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("只读读取改动了合成数据根:\nbefore=%+v\nafter=%+v", before, after)
		}
		if _, serr := os.Stat(filepath.Join(root, ".engine.lock")); !os.IsNotExist(serr) {
			t.Fatalf("sessions 读取不得创建 .engine.lock: stat err=%v", serr)
		}
		if listing.DataRoot != filepath.Clean(root) {
			t.Fatalf("DataRoot=%q want %q", listing.DataRoot, filepath.Clean(root))
		}
		if len(listing.Sessions) != 3 {
			t.Fatalf("应有 3 个持久会话: %+v", listing.Sessions)
		}
		gotIDs := []string{listing.Sessions[0].ID, listing.Sessions[1].ID, listing.Sessions[2].ID}
		if !reflect.DeepEqual(gotIDs, []string{"s-a", "s-b", "s-c"}) {
			t.Fatalf("会话应按 ID 升序: %v", gotIDs)
		}

		sa, sb, sc := listing.Sessions[0], listing.Sessions[1], listing.Sessions[2]
		if sa.Dir != dirA || sa.DefaultRole != "coder" || !sa.Frozen || !sa.Closed {
			t.Fatalf("s-a 字段错误: %+v", sa)
		}
		if len(sa.Runs) != 1 || sa.Runs[0].ID != "run-a1" || sa.Runs[0].StepCount != 2 || sa.Runs[0].State != "idle" || sa.Runs[0].Finished {
			t.Fatalf("s-a runs 错误: %+v", sa.Runs)
		}
		if sb.Dir != dirB || sb.DefaultRole != "analyst" || !sb.Frozen || sb.Closed {
			t.Fatalf("s-b 字段错误: %+v", sb)
		}
		if !reflect.DeepEqual(sb.RunIDs, []string{"run-b2", "run-b1", "run-b-missing"}) {
			t.Fatalf("s-b RunIDs 应保留原文: %v", sb.RunIDs)
		}
		if !reflect.DeepEqual(sb.MissingRunIDs, []string{"run-b-missing"}) {
			t.Fatalf("s-b MissingRunIDs 应只含真实缺失的 run-b-missing: %v", sb.MissingRunIDs)
		}
		if len(sb.Runs) != 2 || sb.Runs[0].ID != "run-b1" || sb.Runs[1].ID != "run-b2" {
			t.Fatalf("s-b runs 应按 CreatedAt 升序（b1 1h, b2 2h）: %+v", sb.Runs)
		}
		if !sb.Runs[0].Finished || sb.Runs[0].State != "finished" || sb.Runs[0].NeedsHuman || sb.Runs[0].CreatedAt != t0.Add(time.Hour) {
			t.Fatalf("run-b1 摘要错误: %+v", sb.Runs[0])
		}
		if sb.Runs[1].Finished || sb.Runs[1].State != "needs-human" || !sb.Runs[1].NeedsHuman ||
			sb.Runs[1].Reason != reason || sb.Runs[1].StepCount != 1 || sb.Runs[1].CreatedAt != t0.Add(2*time.Hour) {
			t.Fatalf("run-b2 摘要错误: %+v", sb.Runs[1])
		}
		if len(sc.Runs) != 2 || sc.Runs[0].ID != "run-tie-a" || sc.Runs[1].ID != "run-tie-z" {
			t.Fatalf("相同 CreatedAt 的 run 应按 ID 升序决胜: %+v", sc.Runs)
		}

		if len(listing.OrphanRuns) != 3 {
			t.Fatalf("孤儿 run 不应丢弃（3 个）: %+v", listing.OrphanRuns)
		}
		orphanIDs := []string{listing.OrphanRuns[0].ID, listing.OrphanRuns[1].ID, listing.OrphanRuns[2].ID}
		if !reflect.DeepEqual(orphanIDs, []string{"run-nosid", "run-o", "run-z"}) {
			t.Fatalf("孤儿 run 应按 CreatedAt、ID 升序（含空 SessionID）: %v", orphanIDs)
		}
		if listing.OrphanRuns[1].SessionID != "s-missing-2" || listing.OrphanRuns[1].State != "finished" || !listing.OrphanRuns[1].Finished {
			t.Fatalf("run-o orphan 应保留真实 SessionID/状态: %+v", listing.OrphanRuns[1])
		}
		if listing.OrphanRuns[2].SessionID != "s-missing" || !listing.OrphanRuns[2].NeedsHuman || listing.OrphanRuns[2].Reason != "orphan reason" {
			t.Fatalf("run-z orphan 应保留真实 SessionID/needs-human/reason: %+v", listing.OrphanRuns[2])
		}
		// 再读一次确认结果稳定（不依赖 map 顺序）。
		again, aerr := workbench.ReadEngineSessions(root)
		if aerr != nil {
			t.Fatalf("第二次 ReadEngineSessions: %v", aerr)
		}
		if !reflect.DeepEqual(listing, again) {
			t.Fatalf("多次只读结果应稳定:\nfirst=%+v\nagain=%+v", listing, again)
		}
	})

	t.Run("missing data root is empty and not created", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "absent-engine-data-root")
		listing, err := workbench.ReadEngineSessions(missing)
		if err != nil {
			t.Fatalf("缺失数据根应返回空列表而非错误: %v", err)
		}
		if listing.DataRoot != filepath.Clean(missing) || len(listing.Sessions) != 0 || len(listing.OrphanRuns) != 0 {
			t.Fatalf("缺失数据根应为空: %+v", listing)
		}
		if listing.Sessions == nil || listing.OrphanRuns == nil {
			t.Fatalf("空列表应为空切片（JSON [] 而非 null）: %+v", listing)
		}
		if _, serr := os.Stat(missing); !os.IsNotExist(serr) {
			t.Fatalf("只读读取不得创建缺失数据根目录: stat err=%v", serr)
		}
		// 空 dataRoot 使用 DefaultEngineDataRoot()；隔离环境后默认目录不存在 → 空列表。
		p3IsolateEnv(t)
		wantRoot, derr := workbench.DefaultEngineDataRoot()
		if derr != nil {
			t.Fatalf("DefaultEngineDataRoot: %v", derr)
		}
		defaultListing, derr := workbench.ReadEngineSessions("")
		if derr != nil {
			t.Fatalf("空 dataRoot ReadEngineSessions: %v", derr)
		}
		if defaultListing.DataRoot != filepath.Clean(wantRoot) || len(defaultListing.Sessions) != 0 || len(defaultListing.OrphanRuns) != 0 {
			t.Fatalf("空 dataRoot 应使用默认数据根且为空: got=%+v wantRoot=%q", defaultListing, wantRoot)
		}
	})

	t.Run("data root is a plain file returns path error", func(t *testing.T) {
		// Windows 下对普通文件调用 os.Stat(file\sessions) 会报 not-exist；必须先确认 dataRoot 本身是目录，
		// 否则会把损坏根误当缺失→空列表 exit0。这里普通文件本身作为数据根必须得到带路径错误。
		base := t.TempDir()
		rootFile := filepath.Join(base, "engine-root-file")
		const content = "this is a file, not an engine data root"
		if err := os.WriteFile(rootFile, []byte(content), 0o644); err != nil {
			t.Fatalf("写入普通文件数据根夹具: %v", err)
		}
		listing, err := workbench.ReadEngineSessions(rootFile)
		if err == nil {
			t.Fatalf("dataRoot 是普通文件应返回错误而非空列表: %+v", listing)
		}
		for _, want := range []string{rootFile, "engine 数据根", "不是目录"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("dataRoot 普通文件错误应含 %q: %v", want, err)
			}
		}
		// 读取失败不得改动该文件或在其旁边创建任何东西。
		if b, rerr := os.ReadFile(rootFile); rerr != nil || string(b) != content {
			t.Fatalf("普通文件数据根不得被改写: err=%v content=%q", rerr, string(b))
		}
		entries, derr := os.ReadDir(base)
		if derr != nil {
			t.Fatalf("读取夹具目录: %v", derr)
		}
		if len(entries) != 1 || entries[0].Name() != "engine-root-file" {
			t.Fatalf("读取失败不得创建锁/临时文件: %v", entries)
		}
	})

	t.Run("corrupt session file returns path error", func(t *testing.T) {
		root := t.TempDir()
		bad := filepath.Join(root, "sessions", "bad.json")
		p5WriteJSONFixture(t, filepath.Join(root, "sessions", "good.json"), engine.SessionState{ID: "good", Dir: "/repos/good", Frozen: true})
		if err := os.WriteFile(bad, []byte("{not valid json"), 0o644); err != nil {
			t.Fatalf("write corrupt session: %v", err)
		}
		_, err := workbench.ReadEngineSessions(root)
		if err == nil {
			t.Fatal("损坏 session 文件应返回错误")
		}
		if !strings.Contains(err.Error(), bad) || !strings.Contains(err.Error(), "持久会话文件") {
			t.Fatalf("损坏 session 错误应含真实路径与上下文: %v", err)
		}

		root2 := t.TempDir()
		noid := filepath.Join(root2, "sessions", "noid.json")
		p5WriteJSONFixture(t, noid, map[string]any{"dir": "/repos/x", "defaultRole": "analyst"})
		_, err = workbench.ReadEngineSessions(root2)
		if err == nil || !strings.Contains(err.Error(), noid) || !strings.Contains(err.Error(), "缺少会话 id") {
			t.Fatalf("缺少会话 id 应返回带路径错误: %v", err)
		}

		root3 := t.TempDir()
		dup1 := filepath.Join(root3, "sessions", "dup1.json")
		dup2 := filepath.Join(root3, "sessions", "dup2.json")
		p5WriteJSONFixture(t, dup1, engine.SessionState{ID: "dup", Dir: "/repos/1"})
		p5WriteJSONFixture(t, dup2, engine.SessionState{ID: "dup", Dir: "/repos/2"})
		_, err = workbench.ReadEngineSessions(root3)
		if err == nil || !strings.Contains(err.Error(), "重复") || !strings.Contains(err.Error(), dup1) || !strings.Contains(err.Error(), dup2) {
			t.Fatalf("重复会话 id 应返回带双方路径的错误: %v", err)
		}

		root4 := t.TempDir()
		sessionAsFile := filepath.Join(root4, "sessions")
		if err := os.WriteFile(sessionAsFile, []byte("not a dir"), 0o644); err != nil {
			t.Fatalf("write sessions as file: %v", err)
		}
		_, err = workbench.ReadEngineSessions(root4)
		if err == nil || !strings.Contains(err.Error(), sessionAsFile) {
			t.Fatalf("sessions 不是目录应返回带路径错误: %v", err)
		}
	})

	t.Run("corrupt unreadable or malformed run files return path errors", func(t *testing.T) {
		newRootWithRun := func(t *testing.T) (root, runDir, statePath string) {
			t.Helper()
			root = t.TempDir()
			p5WriteJSONFixture(t, filepath.Join(root, "sessions", "s1.json"), engine.SessionState{ID: "s1", Dir: "/repos/s", RunIDs: []string{"r1"}})
			runDir = filepath.Join(root, "runs", "r1")
			return root, runDir, filepath.Join(runDir, "engine-state.json")
		}

		t.Run("invalid json", func(t *testing.T) {
			root, _, statePath := newRootWithRun(t)
			if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(statePath, []byte(`{"run":`), 0o644); err != nil {
				t.Fatalf("write bad run json: %v", err)
			}
			_, err := workbench.ReadEngineSessions(root)
			if err == nil || !strings.Contains(err.Error(), statePath) || !strings.Contains(err.Error(), "持久 run 状态文件") {
				t.Fatalf("损坏 run 文件应返回带真实路径错误: %v", err)
			}
		})

		t.Run("missing run object", func(t *testing.T) {
			root, _, statePath := newRootWithRun(t)
			p5WriteJSONFixture(t, statePath, map[string]any{"ledger": map[string]any{}})
			_, err := workbench.ReadEngineSessions(root)
			if err == nil || !strings.Contains(err.Error(), statePath) || !strings.Contains(err.Error(), "缺少 run") {
				t.Fatalf("缺 run 对象应返回带路径错误: %v", err)
			}
		})

		t.Run("unreadable run state", func(t *testing.T) {
			root, _, statePath := newRootWithRun(t)
			// 用同名目录占位制造不可读（Windows/Linux 读取目录都会报错而非 ErrNotExist）。
			if err := os.MkdirAll(statePath, 0o755); err != nil {
				t.Fatalf("mkdir as state file: %v", err)
			}
			_, err := workbench.ReadEngineSessions(root)
			if err == nil || !strings.Contains(err.Error(), statePath) {
				t.Fatalf("不可读 run 状态应返回带路径错误: %v", err)
			}
		})

		t.Run("runs is a file", func(t *testing.T) {
			root := t.TempDir()
			runsAsFile := filepath.Join(root, "runs")
			if err := os.WriteFile(runsAsFile, []byte("not a dir"), 0o644); err != nil {
				t.Fatalf("write runs as file: %v", err)
			}
			_, err := workbench.ReadEngineSessions(root)
			if err == nil || !strings.Contains(err.Error(), runsAsFile) {
				t.Fatalf("runs 不是目录应返回带路径错误: %v", err)
			}
		})

		t.Run("duplicate run id", func(t *testing.T) {
			root := t.TempDir()
			p1 := filepath.Join(root, "runs", "dup-dir-a", "engine-state.json")
			p2 := filepath.Join(root, "runs", "dup-dir-b", "engine-state.json")
			p5WriteJSONFixture(t, p1, map[string]any{"run": engine.RunState{ID: "dup-run", SessionID: "s1", State: "idle"}})
			p5WriteJSONFixture(t, p2, map[string]any{"run": engine.RunState{ID: "dup-run", SessionID: "s1", State: "idle"}})
			_, err := workbench.ReadEngineSessions(root)
			if err == nil {
				t.Fatal("重复 run.ID 应返回错误")
			}
			for _, want := range []string{"持久 run id", "dup-run", "重复", p1, p2} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("重复 run.ID 错误应含 %q: %v", want, err)
				}
			}
		})

		t.Run("run id mismatches directory name", func(t *testing.T) {
			root := t.TempDir()
			statePath := filepath.Join(root, "runs", "dir-name", "engine-state.json")
			p5WriteJSONFixture(t, statePath, map[string]any{"run": engine.RunState{ID: "other-run", SessionID: "s1", State: "idle"}})
			_, err := workbench.ReadEngineSessions(root)
			if err == nil {
				t.Fatal("run.ID 与目录名不一致应返回错误")
			}
			for _, want := range []string{statePath, "run.id", `"other-run"`, "与目录名", `"dir-name"`} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("run.ID 与目录名不一致错误应含 %q: %v", want, err)
				}
			}
		})
	})

}
