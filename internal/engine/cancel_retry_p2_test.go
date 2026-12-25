package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"coagents/internal/store"
)

// TestEngineCancelRetryAfterPartialFailureCompletesCancellation 覆盖 step.cancel 在 RequestCancel
// 之后失败的取消原子性边界，覆盖两种部分失败位置——
//   - run_meta_tombstone_write_fails：AddTombstone 写失败，step 内存状态尚未改变；
//   - persist_run_write_fails：AddTombstone 成功但随后 persistRun 写 engine-state.json 失败，
//     step 内存已为 cancelling；
//
// 两者都会让 ScopeManager 的预留停在 Cancelling。清故障后用新命令 ID 重试必须能幂等完成取消，
// 不因「拒绝复用旧 IntentID」永久卡死，且不伪造停止证明。
func TestEngineCancelRetryAfterPartialFailureCompletesCancellation(t *testing.T) {
	cases := []struct {
		name                    string
		breakPersistRun         bool
		wantFirstStepStatus     string
		wantFirstCancelRequest  bool
		wantFirstRunMetaTomb    bool
		firstFailureDescription string
	}{
		{
			name:                "run_meta_tombstone_write_fails",
			wantFirstStepStatus: StepRunning, wantFirstCancelRequest: false, wantFirstRunMetaTomb: false,
			firstFailureDescription: "AddTombstone 写 run meta 失败（scope 已 RequestCancel）",
		},
		{
			name: "persist_run_write_fails", breakPersistRun: true,
			wantFirstStepStatus: StepCancelling, wantFirstCancelRequest: true, wantFirstRunMetaTomb: true,
			firstFailureDescription: "persistRun 写 engine-state.json 失败（scope 已 RequestCancel、内存已 cancelling）",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			cancelCh := make(chan struct{})
			runner := &scriptedRunner{}
			runner.fn = func(call int, spec StepSpec, emit func(StepEvent)) (StepResult, error) {
				if spec.ID == "cancel-retry" {
					<-cancelCh
					return StepResult{
						SessionID: spec.BackendSessionID, Err: errors.New("cancelled after injected failure"),
						WriteState: WriteUnknown,
					}, nil
				}
				return StepResult{SessionID: spec.BackendSessionID, WriteState: WriteWritten, Delivered: true}, nil
			}
			e, _, runID := startTestEngine(t, st, runner)
			if _, err := e.Submit(Command{
				ID: "cancel-retry-submit", RunID: runID, Kind: CmdSubmitStep,
				Payload: mustJSON(SubmitStepPayload{
					RunID: runID, StepID: "cancel-retry", MemberID: "coder.c1",
					Cwd: t.TempDir(), Owns: []string{"internal/cancel-retry"}, Prompt: "work",
				}),
			}); err != nil {
				t.Fatal(err)
			}
			waitCond(t, 5*time.Second, "准备取消的写者步骤运行", func() bool {
				return stepByID(e.Projection(), runID, "cancel-retry").Status == StepRunning
			})
			step := stepByID(e.Projection(), runID, "cancel-retry")
			intent := scopeIntentID(&step)
			if ts, ok, terr := e.scopes.Tombstone(intent); terr != nil || !ok || ts.Phase == ScopePhaseCancelling {
				t.Fatalf("前置：运行中的写者应持有非 Cancelling 的 scope 预留：ok=%v phase=%q err=%v", ok, ts.Phase, terr)
			}

			// 两种场景都会先成功写一次 run meta（AddTombstone）：第一种让这次写失败；第二种让后续
			// persistRun 写 engine-state.json 失败（把该路径占为目录，使原子 rename 失败，跨平台可用）。
			var metaFailHits atomic.Int64
			st.SetHooks(store.Hooks{BeforeRename: func(path string) error {
				if filepath.Base(path) != "meta.json" || !strings.Contains(filepath.ToSlash(path), "/runs/"+runID+"/") {
					return nil
				}
				if metaFailHits.Add(1) == 1 && !tc.breakPersistRun {
					return errors.New("cancel retry test: injected run meta write failure")
				}
				return nil
			}})
			var engineStatePath, engineStateBackupPath string
			if tc.breakPersistRun {
				engineStatePath = filepath.Join(st.RunDir(runID), "engine-state.json")
				engineStateBackupPath = engineStatePath + ".bak"
				if err := os.RemoveAll(engineStatePath); err != nil {
					t.Fatalf("注入 persistRun 失败：清理 engine-state.json: %v", err)
				}
				if err := os.Mkdir(engineStatePath, 0o700); err != nil {
					t.Fatalf("注入 persistRun 失败：目录占用 engine-state.json: %v", err)
				}
				// writeJSONAtomic 在 rename 失败后会尝试把原路径移到 .bak 再重试；让 .bak 也是非空目录，
				// 使该 fallback 同样失败，确保第一次 persistRun 真正返回错误。
				if err := os.RemoveAll(engineStateBackupPath); err != nil {
					t.Fatalf("注入 persistRun 失败：清理 engine-state.json.bak: %v", err)
				}
				if err := os.Mkdir(engineStateBackupPath, 0o700); err != nil {
					t.Fatalf("注入 persistRun 失败：创建 engine-state.json.bak 目录: %v", err)
				}
				if err := os.WriteFile(filepath.Join(engineStateBackupPath, "occupied"), []byte("x"), 0o600); err != nil {
					t.Fatalf("注入 persistRun 失败：占用 engine-state.json.bak: %v", err)
				}
			}
			res1, err1 := e.Cancel(runID, "cancel-retry", "cancel-retry-command-1")
			st.SetHooks(store.Hooks{})
			if err1 == nil || res1.Accepted {
				t.Fatalf("%s 时第一次 Cancel 必须失败：res=%+v err=%v", tc.firstFailureDescription, res1, err1)
			}
			if got := metaFailHits.Load(); got != 1 {
				t.Fatalf("第一次取消应恰成功/尝试写入一次 AddTombstone run meta，实际命中钩子 %d 次", got)
			}
			ts, ok, terr := e.scopes.Tombstone(intent)
			if terr != nil || !ok || ts.Phase != ScopePhaseCancelling {
				t.Fatalf("第一次取消在 RequestCancel 后失败时 scope 预留应停在 Cancelling：ok=%v phase=%q err=%v", ok, ts.Phase, terr)
			}
			cur := stepByID(e.Projection(), runID, "cancel-retry")
			if cur.Status != tc.wantFirstStepStatus || cur.CancelRequested != tc.wantFirstCancelRequest {
				t.Fatalf("第一次取消失败后的内存步骤状态不符预期：got status=%s cancel=%v，want status=%s cancel=%v（%+v）",
					cur.Status, cur.CancelRequested, tc.wantFirstStepStatus, tc.wantFirstCancelRequest, cur)
			}
			if tc.breakPersistRun {
				if err := os.RemoveAll(engineStatePath); err != nil {
					t.Fatalf("清除 persistRun 故障注入（移除 engine-state.json 目录）: %v", err)
				}
				if err := os.RemoveAll(engineStateBackupPath); err != nil {
					t.Fatalf("清除 persistRun 故障注入（移除 engine-state.json.bak 目录）: %v", err)
				}
			}
			preTomb, terr := st.OpenTombstones(runID)
			if terr != nil {
				t.Fatalf("OpenTombstones after first failure: %v", terr)
			}
			preHasScopeTomb := false
			for _, tomb := range preTomb {
				if tomb.ID == intent || strings.HasPrefix(tomb.ID, intent+":") {
					preHasScopeTomb = true
					break
				}
			}
			if preHasScopeTomb != tc.wantFirstRunMetaTomb {
				t.Fatalf("第一次取消失败后 run meta 取消墓碑存在性=%v，期望 %v：%+v", preHasScopeTomb, tc.wantFirstRunMetaTomb, preTomb)
			}

			// 缓存失败的原命令 ID 被 ledger 挡住；换新命令 ID 重试，仍面对同一处于 Cancelling 的 scope 预留。
			res2, err2 := e.Cancel(runID, "cancel-retry", "cancel-retry-command-2")
			if err2 != nil || !res2.Accepted {
				t.Fatalf("同一 step 在 scope 已 Cancelling 时重试 step.cancel 应幂等完成取消：res=%+v err=%v", res2, err2)
			}
			step = stepByID(e.Projection(), runID, "cancel-retry")
			if step.Status != StepCancelling || !step.CancelRequested {
				t.Fatalf("重试成功后真实步骤应为 cancelling/CancelRequested：%+v", step)
			}
			tombstones, terr := st.OpenTombstones(runID)
			if terr != nil {
				t.Fatalf("OpenTombstones: %v", terr)
			}
			foundScopeTomb := false
			for _, tomb := range tombstones {
				if tomb.ID == intent || strings.HasPrefix(tomb.ID, intent+":") {
					foundScopeTomb = true
					break
				}
			}
			if !foundScopeTomb {
				t.Fatalf("重试成功应补齐 run meta 中的取消墓碑（intent=%s）：%+v", intent, tombstones)
			}
			if len(e.Projection().Runs) != 1 || len(e.Projection().Runs[runID].StepOrder) != 1 {
				t.Fatalf("取消重试不得新增 run/step：%+v", e.Projection().Runs)
			}

			close(cancelCh)
			waitCond(t, 5*time.Second, "重试后的取消在 Runner 返回后完成", func() bool {
				return stepByID(e.Projection(), runID, "cancel-retry").Status == StepCancelled
			})
			final := stepByID(e.Projection(), runID, "cancel-retry")
			if final.StopFacts != nil && final.StopFacts.ProvenStopped() {
				t.Fatalf("取消重试成功不得伪造停止证明：%+v", final.StopFacts)
			}
		})
	}
}
