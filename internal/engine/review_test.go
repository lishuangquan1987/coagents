package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"coagents/internal/agent"
)

func rgReviewSpec(shardID string, member agent.MemberID, ac string) ReviewShardSpec {
	return ReviewShardSpec{
		ShardID: shardID, RunID: "run-2", Member: member, Artifact: OID("commit-new"), Base: OID("base-2"),
		RuleDigest: "rule-digest-1", RequiredAC: []string{ac}, Toolchain: "go1.27.3",
		RoleID: "reviewer", Sandbox: agent.SandboxPolicy("read-only"), HostReadOnlyEnforced: true,
	}
}

func rgShardMeta(spec ReviewShardSpec) ShardMeta {
	covs := make([]Coverage, 0, len(spec.RequiredAC))
	for _, ac := range spec.RequiredAC {
		covs = append(covs, Coverage{AC: ac, SourceRef: "internal/foo.go#AC-1", SpanDigest: "span-" + ac, Complete: true})
	}
	return ShardMeta{
		RunID: spec.RunID, SourceRunID: spec.RunID, Member: spec.Member, Artifact: spec.Artifact, Base: spec.Base,
		RuleDigest: spec.RuleDigest, SessionID: "sess-" + spec.ShardID,
		RequiredAC: append([]string(nil), spec.RequiredAC...), Covered: covs,
		RequiredFiles: []string{"internal/foo.go"}, OwnedExact: []string{"internal/foo.go"},
		Dependencies: []agent.DomainKey{}, RequiredDomains: []agent.DomainKey{{Kind: "path", Identity: "repo", Resource: "internal/foo.go"}},
		Toolchain: spec.Toolchain, Source: "review",
	}
}

func rgPassReviewJSON(summary string) []byte {
	return []byte(fmt.Sprintf(`{"verdict":"pass","summary":%q,"issues":[]}`, summary))
}

func rgFailBlockerJSON(id, title string) []byte {
	return []byte(fmt.Sprintf(`{"verdict":"fail","summary":"未通过","issues":[{"id":%q,"severity":"blocker","file":"internal/foo.go","line":12,"ac":"AC-1","title":%q,"detail":"空输入 panic","suggestion":"判空后再用"}]}`, id, title))
}

func TestMissingReviewShardCannotPass(t *testing.T) {
	s1 := rgReviewSpec("wp-1", "reviewer.r1", "AC-1")
	s2 := rgReviewSpec("wp-2", "reviewer.r2", "AC-2")
	s2.RequiredAC = []string{"AC-2"}
	g := NewReviewGate([]ReviewShardSpec{s1, s2})

	out, err := g.Submit(s1.ShardID, rgPassReviewJSON("ok"), rgShardMeta(s1))
	if err != nil {
		t.Fatalf("提交有效分片失败: %v", err)
	}
	if out.NormalizedVerdict != "pass" || out.State != ShardSlotValid {
		t.Fatalf("首分片应有效通过，实际: %+v", out)
	}
	d := g.Decision()
	if d.Approved || d.CanPublish || d.Status != GateIncomplete {
		t.Fatalf("缺一个分片时绝不能放行: %+v", d)
	}
	if len(d.MissingShards) != 1 || d.MissingShards[0] != s2.ShardID {
		t.Fatalf("缺失分片列表应精确为 wp-2: %v", d.MissingShards)
	}

	// 重派保住原 slot，重派在途不放行；新结果填回同一 slot。
	if err := g.Redispatch(s2.ShardID); err != nil {
		t.Fatalf("重派失败: %v", err)
	}
	// 旧 RunID 的 pass 不能贴给当前轮。
	badMeta := rgShardMeta(s2)
	badMeta.RunID = "run-1"
	if _, err := g.Submit(s2.ShardID, rgPassReviewJSON("old"), badMeta); err != nil {
		t.Fatalf("提交调用本身不应报错（通过结果状态表达）: %v", err)
	}
	if d2 := g.Decision(); d2.CanPublish || d2.Status != GateIncomplete {
		t.Fatalf("旧 RunID 的结果不能用于放行: %+v", d2)
	}
	// 未声明/未知分片 ID 不得创建新 slot。
	unknownMeta := rgShardMeta(s2)
	if _, err := g.Submit("nonexistent", rgPassReviewJSON("x"), unknownMeta); err == nil {
		t.Fatalf("未声明的分片槽位必须拒绝")
	}

	// 补齐原槽位后放行。
	if _, err := g.Submit(s2.ShardID, rgPassReviewJSON("fresh"), rgShardMeta(s2)); err != nil {
		t.Fatalf("补齐分片失败: %v", err)
	}
	d3 := g.Decision()
	if !d3.Approved || !d3.CanPublish || d3.Status != GateApproved {
		t.Fatalf("收齐且无 blocker 应放行: %+v", d3)
	}
	if len(d3.Fragments) != 2 {
		t.Fatalf("汇总结论应保留两份原始分片: %d", len(d3.Fragments))
	}
}

func TestCancelledReviewTimeoutIsMissingNotPass(t *testing.T) {
	s1 := rgReviewSpec("wp-1", "reviewer.r1", "AC-1")
	s2 := rgReviewSpec("wp-2", "reviewer.r2", "AC-2")
	g := NewReviewGate([]ReviewShardSpec{s1, s2})
	if _, err := g.Submit(s1.ShardID, rgPassReviewJSON("ok"), rgShardMeta(s1)); err != nil {
		t.Fatal(err)
	}
	if err := g.MarkMissing(s2.ShardID, "cancelled: reviewer 请求被取消"); err != nil {
		t.Fatalf("标记取消失败: %v", err)
	}
	d := g.Decision()
	if d.Approved || d.CanPublish || d.Status != GateIncomplete {
		t.Fatalf("取消的分片不能视为 pass: %+v", d)
	}
	if len(d.MissingShards) != 1 || d.MissingShards[0] != s2.ShardID {
		t.Fatalf("取消的分片必须进入 MissingShards: %v", d.MissingShards)
	}
	if !strings.Contains(d.Diagnostics[s2.ShardID], "cancelled") {
		t.Fatalf("必须保留取消/丢失诊断: %v", d.Diagnostics)

	}
}

func TestBlockerAlwaysFailsEvenWithPassShards(t *testing.T) {
	s1 := rgReviewSpec("wp-1", "reviewer.r1", "AC-1")
	s2 := rgReviewSpec("wp-2", "reviewer.r2", "AC-2")
	g := NewReviewGate([]ReviewShardSpec{s1, s2})
	if _, err := g.Submit(s1.ShardID, rgPassReviewJSON("通过"), rgShardMeta(s1)); err != nil {
		t.Fatal(err)
	}
	// 无 blocker 的 fail 按规则归一 pass 并保留告警和原 raw。
	noBlockerFail := []byte(`{"verdict":"fail","summary":"major 问题","issues":[{"id":"M-1","severity":"major","file":"internal/foo.go","line":3,"ac":"AC-1","title":"命名差","detail":"不清晰","suggestion":"改名"}]}`)
	// 先把 s2 以无 blocker fail 提交，验证归一 pass 且带告警。
	out2, err := g.Submit(s2.ShardID, noBlockerFail, rgShardMeta(s2))
	if err != nil {
		t.Fatalf("提交无 blocker fail 失败: %v", err)
	}
	if out2.NormalizedVerdict != "pass" {
		t.Fatalf("无 blocker fail 应归一为 pass，实际 %q", out2.NormalizedVerdict)
	}
	dNorm := g.Decision()
	if !dNorm.CanPublish || len(dNorm.Warnings) == 0 || string(dNorm.Fragments[1].Raw) != string(noBlockerFail) {
		t.Fatalf("归一 pass 应放行、带告警且保留原 Raw: %+v", dNorm)
	}

	// 再把 s2 改派提交真实 blocker（重派后同 slot 更新），整体必须 fail/blocked。
	if err := g.Redispatch(s2.ShardID); err != nil {
		t.Fatal(err)
	}
	if err := g.MarkMissing(s2.ShardID, "timeout"); err != nil {
		t.Fatal(err)
	}
	// 未 Redispatch 直接迟到提交不得覆盖 Missing 槽位。
	lateOut, err := g.Submit(s2.ShardID, rgFailBlockerJSON("B-1", "空指针 panic"), rgShardMeta(s2))
	if err != nil {
		t.Fatal(err)
	}
	if lateOut.State != ShardSlotRejected || !lateOut.Missing || g.Decision().Status != GateIncomplete {
		t.Fatalf("Missing 槽位未重派不得被普通提交覆盖: %+v decision=%+v", lateOut, g.Decision())
	}
	if err := g.Redispatch(s2.ShardID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Submit(s2.ShardID, rgFailBlockerJSON("B-1", "空指针 panic"), rgShardMeta(s2)); err != nil {
		t.Fatal(err)
	}
	d := g.Decision()
	if d.Approved || d.CanPublish || d.Status != GateBlocked || len(d.FailedShards) != 1 {
		t.Fatalf("任一有效分片有 blocker 必须整体失败: %+v", d)
	}
	if len(d.Issues) != 1 || d.Issues[0] != (agent.IssueRef{Member: "reviewer.r2", IssueID: "B-1"}) {
		t.Fatalf("blocker 的 IssueRef 应按成员作用域: %+v", d.Issues)
	}
}

func TestSchemaErrorRepairsOnceAndDoesNotPassIfStillInvalid(t *testing.T) {
	s1 := rgReviewSpec("wp-1", "reviewer.r1", "AC-1")
	s2 := rgReviewSpec("wp-2", "reviewer.r2", "AC-2")

	// 情形 A：第一次非法，纠错一次后返回合法 JSON -> 有效通过，repair 调用恰好 1 次。
	callsA := 0
	gA := NewReviewGate([]ReviewShardSpec{s1}, ReviewRepairFunc(func(ctx context.Context, sessionID, prompt string) ([]byte, error) {
		callsA++
		if sessionID != "sess-"+s1.ShardID || !strings.Contains(prompt, "JSON") {
			return nil, fmt.Errorf("纠错必须在同 session 并说明原因")
		}
		return rgPassReviewJSON("修复后的 JSON"), nil
	}))
	outA, err := gA.SubmitContext(context.Background(), s1.ShardID, []byte(`{"verdict":"pass"`), rgShardMeta(s1))
	if err != nil {
		t.Fatalf("一次纠错成功不应报错: %v", err)
	}
	if callsA != 1 || outA.RepairCount != 1 || outA.NormalizedVerdict != "pass" || !gA.Decision().CanPublish {
		t.Fatalf("一次合法化后应有效通过: calls=%d out=%+v", callsA, outA)
	}

	// 情形 B：纠错后仍非法 -> 该分片 NeedsHuman / block，绝不 pass，且 repair 不调用第二次。
	callsB := 0
	gB := NewReviewGate([]ReviewShardSpec{s1, s2}, ReviewRepairFunc(func(ctx context.Context, sessionID, prompt string) ([]byte, error) {
		callsB++
		return []byte(`{"verdict":"unknown","issues":"bad"}`), nil
	}))
	gB.Submit(s1.ShardID, rgPassReviewJSON("ok"), rgShardMeta(s1))
	outB, err := gB.SubmitContext(context.Background(), s2.ShardID, []byte(`{"broken":true}`), rgShardMeta(s2))
	if err == nil || outB == nil {
		t.Fatalf("二次 schema 失败必须返回错误与结果对象，实际 err=%v out=%+v", err, outB)
	}
	if outB.State != ShardSlotInvalidHuman || outB.NormalizedVerdict == "pass" {
		t.Fatalf("二次非法结果不得标为有效 pass: %+v", outB)
	}
	if callsB != 1 {
		t.Fatalf("协议纠错只能请求一次，实际调用 %d 次", callsB)
	}
	dB := gB.Decision()
	if dB.Approved || dB.CanPublish || dB.Status != GateNeedHuman || len(dB.HumanShards) != 1 {
		t.Fatalf("二次仍非法必须 NeedsHuman，不能 pass: %+v", dB)
	}
}

func TestGateRegressionMissingOverwriteContextAndEmptySpec(t *testing.T) {
	s1 := rgReviewSpec("wp-1", "reviewer.r1", "AC-1")

	// I3：空 specs 与重复 ShardID 均不得假绿。
	dEmpty := NewReviewGate(nil).Decision()
	if dEmpty.Status != GateNeedHuman || dEmpty.Approved || dEmpty.CanPublish {
		t.Fatalf("空 specs 闸门不得返回 Approved: %+v", dEmpty)
	}
	dDup := NewReviewGate([]ReviewShardSpec{s1, s1}).Decision()
	if dDup.Status != GateNeedHuman || dDup.Approved || dDup.CanPublish {
		t.Fatalf("重复 ShardID 声明不得返回 Approved: %+v", dDup)
	}

	// I2：已取消的 ctx 调用 SubmitContext 必须失败并把槽位标为 Missing；后续普通 Submit 不覆盖，Redispatch 后可恢复。
	g := NewReviewGate([]ReviewShardSpec{s1})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, err := g.SubmitContext(ctx, s1.ShardID, rgPassReviewJSON("迟到 pass"), rgShardMeta(s1))
	if err == nil || out == nil || out.State != ShardSlotMissing || !out.Missing {
		t.Fatalf("已取消 ctx 必须返回包装错误和 Missing 结果: err=%v out=%+v", err, out)
	}
	if d := g.Decision(); d.Status != GateIncomplete || d.CanPublish || len(d.MissingShards) != 1 {
		t.Fatalf("取消后槽位必须保持缺失不放行: %+v", d)
	}
	if _, err := g.Submit(s1.ShardID, rgPassReviewJSON("迟到覆盖"), rgShardMeta(s1)); err != nil {
		t.Fatal(err)
	}
	if d := g.Decision(); d.Status != GateIncomplete || d.CanPublish {
		t.Fatalf("普通 Submit 不能覆盖 Missing 槽位: %+v", d)
	}
	if err := g.Redispatch(s1.ShardID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Submit(s1.ShardID, rgPassReviewJSON("重派后有效 pass"), rgShardMeta(s1)); err != nil {
		t.Fatal(err)
	}
	if d := g.Decision(); d.Status != GateApproved || !d.CanPublish {
		t.Fatalf("显式 Redispatch 后收到有效结果应正常放行: %+v", d)
	}
}
