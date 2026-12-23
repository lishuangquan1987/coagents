package engine_test

import (
	"coagents/internal/agent"
	"coagents/internal/engine"
	"testing"
)

func TestScopeSecondRecheckBoundaries(t *testing.T) {
	t.Run("self IntentID cannot write during Cancelling or Abandoned", func(t *testing.T) {
		sm, err := engine.OpenScopeManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer sm.Close()
		for _, mode := range []string{"cancelling", "abandoned"} {
			id := "self-" + mode
			if _, err := sm.Reserve(engine.ScopeIntent{IntentID: id, Member: "m", RunID: "r1", RepoIdentity: "repo", Paths: []string{"repo/a"}, Revision: 3}); err != nil {
				t.Fatal(err)
			}
			if mode == "cancelling" {
				if _, err := sm.RequestCancel(id); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := sm.Abandon(engine.AbandonRequest{IntentID: id, Confirmed: true, Reason: "give up", Actor: "u1"}); err != nil {
					t.Fatal(err)
				}
			}
			dec := sm.Admit(engine.ScopeRequest{
				Kind: "tool", ToolName: "fs/write_text_file", IntentID: id, ScopeRevision: 3,
				Frozen: engine.ScopePermission{Sandbox: "workspace-write"},
				Write:  engine.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "repo/a/new.go"}}},
			})
			if dec.Allowed {
				t.Fatalf("borrowed own IntentID wrote during %s: %+v", mode, dec)
			}
		}
	})

	t.Run("local path evidence and EffectID collision never clear Unknown barrier", func(t *testing.T) {
		sm, err := engine.OpenScopeManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer sm.Close()
		if _, err := sm.Reserve(engine.ScopeIntent{
			IntentID: "u-cloud", Member: "m", RunID: "r1", RepoIdentity: "repo",
			Paths: []string{"repo/src"}, UnknownWrite: true, UnknownKinds: []string{"cloud-task"},
		}); err != nil {
			t.Fatal(err)
		}
		ts := smTomb(t, sm, "u-cloud")
		// 不提供完整停证，只给路径级 entry-no-more-work、EffectID 与 cloud-task 同名的 executor-closed、以及通配 unknown 引用。
		for _, ev := range []engine.ScopeEvidence{
			{IntentID: "u-cloud", ScopeRef: "path|repo|repo/src", Kind: "entry-no-more-work", Verified: true, Ref: "p1"},
			{IntentID: "u-cloud", EffectID: "cloud-task", ScopeRef: "path|repo|repo/src", Kind: "executor-closed", Verified: true, Ref: "p2"},
			{IntentID: "u-cloud", ScopeRef: "unknown:write", Kind: "entry-no-more-work", Verified: true, Ref: "p3"},
			{IntentID: "u-cloud", ScopeRef: "unknown:cloud-task", Kind: "entry-no-more-work", Verified: true, Ref: "p4"},
		} {
			ev.Revision = ts.Revision
			if _, err := sm.ApplyEvidence(ev); err != nil {
				t.Fatal(err)
			}
		}
		after := smTomb(t, sm, "u-cloud")
		if !after.UnknownWrite || len(after.UnknownKinds) != 1 {
			t.Fatalf("partial path evidence cleared global Unknown barriers: %+v", after)
		}
		dec := sm.Admit(engine.ScopeRequest{
			Kind: "tool", ToolName: "fs/write_text_file",
			Frozen: engine.ScopePermission{Sandbox: "workspace-write"},
			Write:  engine.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "elsewhere", Resource: "other.go"}}},
		})
		if dec.Allowed {
			t.Fatal("unrelated write passed while Unknown barrier remains")
		}
	})

	t.Run("cross repo Identity, Kind whitelist and observe with tool are enforced", func(t *testing.T) {
		sm, err := engine.OpenScopeManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer sm.Close()
		if _, err := sm.Reserve(engine.ScopeIntent{IntentID: "resA", Member: "m", RunID: "r", RepoIdentity: "repo-A", Paths: []string{"src/a.go"}, Revision: 1}); err != nil {
			t.Fatal(err)
		}
		// 预留 repo-A 的 IntentID 写 repo-B 同名文件拒绝。
		if d := sm.Admit(engine.ScopeRequest{
			Kind: "tool", ToolName: "fs/write_text_file", IntentID: "resA", ScopeRevision: 1,
			Frozen: engine.ScopePermission{Sandbox: "workspace-write"},
			Write:  engine.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: "repo-B", Resource: "src/a.go"}}},
		}); d.Allowed {
			t.Fatal("cross-repository write accepted under reservation of repo-A")
		}
		// Kind=observe 带 ToolName 且 Write.Complete=false 阻断；未知 Kind 拒绝。
		for _, req := range []engine.ScopeRequest{
			{Kind: "observe", ToolName: "bash", Frozen: engine.ScopePermission{Sandbox: "read-only"}, Write: engine.DomainSet{Complete: false}},
			{Kind: "custom-kind", Frozen: engine.ScopePermission{Sandbox: "workspace-write"}, Write: engine.DomainSet{Complete: true}},
		} {
			if d := sm.Admit(req); d.Allowed {
				t.Fatalf("unexpected admit for req: %+v -> %+v", req, d)
			}
		}
	})
}

func smTomb(t *testing.T, sm *engine.ScopeManager, id string) engine.ScopeTombstone {
	t.Helper()
	ts, ok, err := sm.Tombstone(id)
	if err != nil || !ok {
		t.Fatalf("tombstone %s missing: %v", id, err)
	}
	return ts
}
