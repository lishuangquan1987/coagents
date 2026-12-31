package engine

import (
	"fmt"
	"strings"
	"testing"

	"coagents/internal/agent"
)

// TestAdmitReasonsOnlyFromConflictingTombstones 回归 Round98 observation O-2：Admit 逐个墓碑检查时，
// 早先墓碑的冲突不能让后续无关/其他 repo 的预留也被写进 reasons（粘滞误报）。每个墓碑必须独立计算冲突；
// 只有真正与本次请求冲突的墓碑才出现在 reasons/conflicts 中。
func TestAdmitReasonsOnlyFromConflictingTombstones(t *testing.T) {
	sm, err := OpenScopeManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenScopeManager: %v", err)
	}
	defer func() { _ = sm.Close() }()

	reserve := func(id, member, run, repo, resource string) {
		t.Helper()
		if _, rerr := sm.Reserve(ScopeIntent{
			IntentID: id, Member: member, RunID: run, RepoIdentity: repo, Revision: 1,
			WriteKeys: []agent.DomainKey{{Kind: "path", Identity: repo, Resource: resource}},
		}); rerr != nil {
			t.Fatalf("Reserve %s: %v", id, rerr)
		}
	}
	// 一个真正冲突的预留（src/a.txt），以及 8 个与本次请求不相交的无关预留（其中含其他 repo）。
	const conflicting = "00-conflict-a"
	reserve(conflicting, "coder.c1", "run-1", "repo-main", "src/a.txt")
	unrelated := []string{conflicting}
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("zz-other-%d", i)
		reserve(id, fmt.Sprintf("coder.c%d", i+2), fmt.Sprintf("run-other-%d", i), "repo-main", fmt.Sprintf("src/other-%d.txt", i))
		unrelated = append(unrelated, id)
	}
	reserve("zz-foreign-repo-b", "coder.c7", "run-foreign-b", "repo-other", "docs/b.txt")
	unrelated = append(unrelated, "zz-foreign-repo-b")
	reserve("zz-foreign-repo-c", "coder.c8", "run-foreign-c", "repo-other", "docs/c.txt")
	unrelated = append(unrelated, "zz-foreign-repo-c")
	reserve("zz-foreign-repo-d", "coder.c9", "run-foreign-d", "repo-other3", "pkg/d.go")
	unrelated = append(unrelated, "zz-foreign-repo-d")

	base := ScopeRequest{
		ScopeRevision: 1, Member: "coder.c1", RunID: "run-1",
		Frozen: ScopePermission{Sandbox: agent.SandboxPolicy("workspace-write")}, RepoIdentity: "repo-main",
	}
	// LoadTombstones 按 IntentID 升序稳定排序（stop.go sort.Slice），00-conflict-a 恒列最首，因此每轮必先遇到
	// 冲突墓碑、随后处理全部 zz-* 无关墓碑；旧实现的粘滞 bug 在本顺序下必把后续无关预留误列进 reasons。
	// 12 轮写/只读重复用于确认修复后的聚合在重复调用下稳定，不依赖随机顺序。
	for round := 0; round < 12; round++ {
		t.Run(fmt.Sprintf("write_round_%02d", round), func(t *testing.T) {
			req := base
			req.Kind = "tool"
			req.ToolName = "fs/write_text_file"
			req.Plan = agent.ActionPlan{ID: "ap-w", MemberID: "coder.c1", Tool: "fs/write_text_file", Operation: "write"}
			req.Read = DomainSet{Complete: true}
			req.Write = DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo-main", Resource: "src/a.txt"}}}
			dec := sm.Admit(req)
			if dec.Allowed || dec.Status != ScopeBlocked {
				t.Fatalf("与 %s 的 src/a.txt 写重叠必须阻断: %+v", conflicting, dec)
			}
			assertOnlyConflictingAdmit(t, "write", dec, conflicting, "src/a.txt", unrelated)
		})
		t.Run(fmt.Sprintf("read_round_%02d", round), func(t *testing.T) {
			req := base
			req.Kind = "model"
			req.Plan = agent.ActionPlan{ID: "ap-r", MemberID: "coder.c1"}
			req.Read = DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo-main", Resource: "src/a.txt"}}}
			req.Write = DomainSet{Complete: true}
			dec := sm.Admit(req)
			if dec.Allowed || dec.Status != ScopeBlocked {
				t.Fatalf("与 %s 的 src/a.txt 读重叠必须阻断: %+v", conflicting, dec)
			}
			assertOnlyConflictingAdmit(t, "read", dec, conflicting, "src/a.txt", unrelated)
		})
	}
}

func assertOnlyConflictingAdmit(t *testing.T, label string, dec ScopeDecision, conflictingID, resource string, unrelated []string) {
	t.Helper()
	reasons := strings.Join(dec.Reasons, " | ")
	if len(dec.Reasons) != 1 || !strings.Contains(dec.Reasons[0], conflictingID) {
		t.Fatalf("%s: reasons 必须只含真正冲突预留 %s: %v", label, conflictingID, dec.Reasons)
	}
	for _, id := range unrelated[1:] {
		if strings.Contains(reasons, id) {
			t.Fatalf("%s: 无关预留 %s 被粘滞写进 reasons: %s", label, id, reasons)
		}
	}
	if len(dec.Conflicts) != 1 || !strings.Contains(dec.Conflicts[0], resource) {
		t.Fatalf("%s: conflicts 必须只含本次真冲突 %s: %v", label, resource, dec.Conflicts)
	}
	conflictText := strings.Join(dec.Conflicts, " | ")
	for _, foreign := range []string{"other-0", "other-1", "other-2", "other-3", "docs/b.txt", "docs/c.txt", "pkg/d.go"} {
		if strings.Contains(conflictText, foreign) {
			t.Fatalf("%s: 无关路径 %s 被粘滞写进 conflicts: %s", label, foreign, conflictText)
		}
	}
}
