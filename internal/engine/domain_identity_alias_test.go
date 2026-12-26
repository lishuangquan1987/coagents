package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"coagents/internal/agent"
)

// TestSameDomainLocationRecognizesAliasesButNotDistinctOrMissing 固化身份等价 helper：同一物理目录经
// junction/symlink 别名或 Windows 大小写变体访问视为相同；不同现有目录、缺失/非目录路径视为不同；
// 字符串完全相等直接 true（即使路径不存在也不额外 stat）。
func TestSameDomainLocationRecognizesAliasesButNotDistinctOrMissing(t *testing.T) {
	base := t.TempDir()
	realRepo := filepath.Join(base, "real-repo")
	otherRepo := filepath.Join(base, "other-repo")
	missing := filepath.Join(base, "missing-repo")
	for _, d := range []string{realRepo, otherRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	alias := filepath.Join(base, "alias-repo")
	makeAutoCommitLink(t, alias, realRepo)

	if !sameDomainLocation(realRepo, realRepo) {
		t.Fatal("identical existing identity string must be the same location")
	}
	if !sameDomainLocation(realRepo, alias) || !sameDomainLocation(alias, realRepo) {
		t.Fatalf("junction/symlink alias must be the same location: real=%q alias=%q", realRepo, alias)
	}
	if !sameDomainLocation(realRepo, realRepo+string(os.PathSeparator)) {
		t.Fatal("trailing separator variant of the same directory must be the same location")
	}
	if sameDomainLocation(realRepo, otherRepo) {
		t.Fatalf("distinct existing directories must not be the same location: %q vs %q", realRepo, otherRepo)
	}
	if sameDomainLocation(realRepo, missing) || sameDomainLocation(missing, realRepo) {
		t.Fatal("missing directory must not be treated as the same location")
	}
	if sameDomainLocation(missing, filepath.Join(base, "missing-other")) {
		t.Fatal("two different missing paths must not be the same location")
	}
	if !sameDomainLocation(missing, missing) {
		t.Fatal("equal identity strings (missing path) must still compare equal")
	}
	filePath := filepath.Join(base, "a-file")
	if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if sameDomainLocation(filePath, realRepo) || sameDomainLocation(filePath, alias) {
		t.Fatal("non-directory identity must not match a directory")
	}

	// Windows 大小写变体（大小写不敏感文件系统上 stat 同一目录且 SameFile=true）。
	caseRepo := strings.ToUpper(realRepo)
	if caseRepo != realRepo {
		fi, ciErr := os.Stat(caseRepo)
		fj, rjErr := os.Stat(realRepo)
		if ciErr == nil && rjErr == nil && fi.IsDir() && fj.IsDir() && os.SameFile(fi, fj) {
			if !sameDomainLocation(realRepo, caseRepo) {
				t.Fatalf("case variant of same physical directory must be the same location: %q vs %q", realRepo, caseRepo)
			}
			if sameDomainLocation(caseRepo, otherRepo) {
				t.Fatal("case variant must still differ from another directory")
			}
		}
	}
}

// TestDomainKeysConflictAcrossRepoAliases 固化 domainKeysConflict 的别名感知：同一物理仓库经别名/大小写访问时，
// 同路径/同依赖的键现在会判冲突（旧代码仅按原始 Identity 字符串比较会漏判）；不同仓库同名路径、不同路径仍不冲突；
// 空 Identity 的旧语义保持。
func TestDomainKeysConflictAcrossRepoAliases(t *testing.T) {
	base := t.TempDir()
	realRepo := filepath.Join(base, "real-repo")
	otherRepo := filepath.Join(base, "other-repo")
	for _, d := range []string{realRepo, otherRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	alias := filepath.Join(base, "alias-repo")
	makeAutoCommitLink(t, alias, realRepo)

	pathKey := func(identity, resource string) agent.DomainKey {
		return agent.DomainKey{Kind: "path", Identity: identity, Resource: resource}
	}
	if !domainKeysConflict(pathKey(realRepo, "src/a.txt"), pathKey(alias, "src/a.txt")) {
		t.Fatal("same relative path in the same physical repo via alias must conflict")
	}
	if !domainKeysConflict(pathKey(alias, "src/a.txt"), pathKey(realRepo, "src/a.txt")) {
		t.Fatal("alias-vs-real same path must conflict symmetrically")
	}
	if domainKeysConflict(pathKey(realRepo, "src/a.txt"), pathKey(alias, "src/b.txt")) {
		t.Fatal("disjoint paths in the same aliased repo must not conflict")
	}
	if domainKeysConflict(pathKey(realRepo, "src/a.txt"), pathKey(otherRepo, "src/a.txt")) {
		t.Fatal("same relative path in two distinct physical repos must not conflict")
	}
	if domainKeysConflict(pathKey(realRepo, "src/a.txt"), pathKey("missing-repo-xyz", "src/a.txt")) {
		t.Fatal("missing/unknown identity must not be treated as the same repo")
	}
	// 空 Identity 的旧语义：两非空且不同才 early false；一方为空继续按路径比较。
	if !domainKeysConflict(pathKey("", "src/a.txt"), pathKey(realRepo, "src/a.txt")) {
		t.Fatal("legacy empty-identity path semantics must remain: same path conflicts")
	}

	realDep := agent.DomainKey{Kind: "deps", Identity: realRepo, Resource: "lock-1"}
	aliasDep := agent.DomainKey{Kind: "deps", Identity: alias, Resource: "lock-1"}
	if !domainKeysConflict(realDep, aliasDep) {
		t.Fatal("same dependency identity in same physical repo via alias must conflict")
	}
	if domainKeysConflict(realDep, agent.DomainKey{Kind: "deps", Identity: alias, Resource: "lock-2"}) {
		t.Fatal("different dependency resources must not conflict")
	}
	repoReal := agent.DomainKey{Kind: "repo", Identity: realRepo}
	repoAlias := agent.DomainKey{Kind: "repo", Identity: alias}
	if !domainKeysConflict(repoReal, repoAlias) || !domainKeysConflict(repoReal, pathKey(alias, "anything")) {
		t.Fatal("repo key must conflict with same physical repo via alias and its path keys")
	}
	if domainKeysConflict(repoReal, agent.DomainKey{Kind: "repo", Identity: otherRepo}) {
		t.Fatal("repo keys in distinct physical repos must not conflict")
	}
}

// TestAdmitAndCoverageDetectAliasRepoIdentityOverlap 用真实 ScopeManager 覆盖：旧预留以真实 repo 身份登记后，
// 经 junction/symlink 别名身份发起的同路径写入/证据/覆盖判断必须命中同一物理仓库（否则别名可绕过写域互斥）。
func TestAdmitAndCoverageDetectAliasRepoIdentityOverlap(t *testing.T) {
	base := t.TempDir()
	realRepo := filepath.Join(base, "real-repo")
	otherRepo := filepath.Join(base, "other-repo")
	for _, d := range []string{realRepo, otherRepo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	alias := filepath.Join(base, "alias-repo")
	makeAutoCommitLink(t, alias, realRepo)

	sm, err := NewScopeManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewScopeManager: %v", err)
	}
	defer func() { _ = sm.Close() }()
	realKey := agent.DomainKey{Kind: "path", Identity: realRepo, Resource: "src/a.txt"}
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "scope-alias-test", Member: "coder.c1", RunID: "run-alias", RepoIdentity: realRepo,
		WriteKeys: []agent.DomainKey{realKey}, Revision: 1,
	}); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	ts, ok, terr := sm.Tombstone("scope-alias-test")
	if terr != nil || !ok {
		t.Fatalf("tombstone missing: ok=%v err=%v", ok, terr)
	}
	// 别名身份的新写者预留（自身覆盖 alias src/a.txt 与 alias src/b.txt）；其请求写 alias src/a.txt 时自身
	// tombstone 被跳过，必须靠 domainKeysConflict 的别名感知命中上面以 realRepo 身份登记的旧预留。
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "scope-alias-writer", Member: "coder.c2", RunID: "run-alias-2", RepoIdentity: alias,
		WriteKeys: []agent.DomainKey{
			{Kind: "path", Identity: alias, Resource: "src/a.txt"},
			{Kind: "path", Identity: alias, Resource: "src/b.txt"},
		}, Revision: 1,
	}); err != nil {
		t.Fatalf("Reserve alias writer: %v", err)
	}
	tsWriter, ok, terr := sm.Tombstone("scope-alias-writer")
	if terr != nil || !ok {
		t.Fatalf("alias writer tombstone missing: ok=%v err=%v", ok, terr)
	}
	// 别名身份的同路径写入必须被旧预留（原始身份）阻断。
	decAlias := sm.Admit(ScopeRequest{
		IntentID: "scope-alias-writer", ScopeRevision: tsWriter.Revision, Member: "coder.c2", RunID: "run-alias-2",
		Kind: "tool", ToolName: "write", Write: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: alias, Resource: "src/a.txt"}}},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if decAlias.Allowed {
		t.Fatalf("alias-identity write to the same physical repo path must be blocked by original-identity reservation: %+v", decAlias)
	}
	if !strings.Contains(strings.Join(decAlias.Reasons, " | "), "未释放写域重叠") {
		t.Fatalf("alias overlap block must be a write-domain conflict: %+v", decAlias)
	}
	// 不同物理仓库的写者（自有预留覆盖 otherRepo 的 src/a.txt + src/b.txt）；请求 otherRepo src/a.txt 时
	// 与 realRepo 旧预留、alias writer 预留均不相交 → Admit 放行。
	if _, err := sm.Reserve(ScopeIntent{
		IntentID: "scope-other-writer", Member: "coder.c3", RunID: "run-alias-3", RepoIdentity: otherRepo,
		WriteKeys: []agent.DomainKey{
			{Kind: "path", Identity: otherRepo, Resource: "src/a.txt"},
			{Kind: "path", Identity: otherRepo, Resource: "src/b.txt"},
		}, Revision: 1,
	}); err != nil {
		t.Fatalf("Reserve other writer: %v", err)
	}
	tsOther, ok, terr := sm.Tombstone("scope-other-writer")
	if terr != nil || !ok {
		t.Fatalf("other writer tombstone missing: ok=%v err=%v", ok, terr)
	}
	decOther := sm.Admit(ScopeRequest{
		IntentID: "scope-other-writer", ScopeRevision: tsOther.Revision, Member: "coder.c3", RunID: "run-alias-3",
		Kind: "tool", ToolName: "write", Write: agent.DomainSet{Complete: true, Keys: []agent.DomainKey{{Kind: "path", Identity: otherRepo, Resource: "src/a.txt"}}},
		Frozen: ScopePermission{Sandbox: "workspace-write"},
	})
	if !decOther.Allowed {
		t.Fatalf("distinct physical repo same relative path must stay allowed: %+v", decOther)
	}
	// 别名身份同路径属于预留覆盖（reservationCoversKey / evidenceCoversKey 均用同一身份等价口径）。
	if !reservationCoversKey(ts, agent.DomainKey{Kind: "path", Identity: alias, Resource: "src/a.txt"}) {
		t.Fatal("reservationCoversKey must cover the same physical repo path via alias identity")
	}
	if reservationCoversKey(ts, agent.DomainKey{Kind: "path", Identity: otherRepo, Resource: "src/a.txt"}) {
		t.Fatal("reservationCoversKey must not cover a different physical repo")
	}
	ev := ScopeEvidence{
		IntentID: "scope-alias-test", ScopeRef: DomainScopeRef(realKey), Kind: "executor-closed", Verified: true,
		Ref: "test-evidence", Revision: ts.Revision,
	}
	if !evidenceCoversKey(ev, agent.DomainKey{Kind: "path", Identity: alias, Resource: "src/a.txt"}) {
		t.Fatal("evidenceCoversKey must match the same physical repo path via alias identity")
	}
	if evidenceCoversKey(ev, agent.DomainKey{Kind: "path", Identity: otherRepo, Resource: "src/a.txt"}) {
		t.Fatal("evidenceCoversKey must not match a different physical repo")
	}
}
