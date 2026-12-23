package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coagents/internal/store"
)

func openDetailTestStore(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	runID := "run-detail-1"
	meta := store.Meta{
		State: "running",
		Cwd:   "E:/repo",
		StepStates: map[string]string{
			"s1": "running",
			"s2": "done",
		},
	}
	if err := st.CreateRun(runID, meta); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	return st, root, runID
}

func appendDetailEvent(t *testing.T, st *store.Store, runID string, ev store.EventRecord) store.EventRecord {
	t.Helper()
	saved, err := st.AppendEvent(runID, ev)
	if err != nil {
		t.Fatalf("AppendEvent(%s): %v", ev.Kind, err)
	}
	return saved
}

func TestDetailUsesMemberScopedPersistedEvents(t *testing.T) {
	st, root, runID := openDetailTestStore(t)
	defer st.Close()

	kinds := []string{"thinking", "text", "tool_call", "tool_result", "command", "exit", "stderr"}
	bodies := []string{"思考过程", "正文回复", "调用工具", "", "go test ./...", "exit 0", ""}
	var wantSeq []uint64
	for i, k := range kinds {
		saved := appendDetailEvent(t, st, runID, store.EventRecord{
			Kind:      k,
			StepID:    "s1",
			MemberID:  "m1",
			RoleID:    "coder",
			Body:      bodies[i],
			Origin:    "resume",
			Phase:     "observed",
			Truncated: i == 3,
			Data:      json.RawMessage(`{"k":"` + k + `"}`),
		})
		wantSeq = append(wantSeq, saved.Seq)
	}
	// 干扰数据：另一成员事件、无 memberID 的内部事件、另一 step 的事件。
	appendDetailEvent(t, st, runID, store.EventRecord{Kind: "text", StepID: "s1", MemberID: "m2", Body: "别人的输出"})
	appendDetailEvent(t, st, runID, store.EventRecord{Kind: "text", StepID: "s2", MemberID: "m1", Body: "另一 step"})
	appendDetailEvent(t, st, runID, store.EventRecord{Kind: "system", Body: "内部事件"})

	r, err := NewDetailReader(root)
	if err != nil {
		t.Fatalf("NewDetailReader: %v", err)
	}
	// 不传 stepID 时返回 m1 的全部 8 条（含 s2 那条），但不混入 m2 和内部事件。
	gotAll, err := r.Detail(runID, "m1", "", "all", 1, 50)
	if err != nil {
		t.Fatalf("Detail all steps: %v", err)
	}
	if gotAll.Total != len(kinds)+1 {
		t.Fatalf("空 stepID 应返回 m1 全部 %d 条，实际 %d", len(kinds)+1, gotAll.Total)
	}

	got, err := r.Detail(runID, "m1", "s1", "all", 1, 50)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if len(got.Items) != len(kinds) || got.Total != len(kinds) {
		t.Fatalf("got %d items (total=%d), want %d member-scoped items", len(got.Items), got.Total, len(kinds))
	}
	for i, item := range got.Items {
		if item.Kind != kinds[i] || item.Body != bodies[i] || item.Seq != wantSeq[i] {
			t.Fatalf("item[%d] = %+v, want kind=%s body=%q seq=%d", i, item, kinds[i], bodies[i], wantSeq[i])
		}
		if item.MemberID != "m1" || item.StepID != "s1" || item.Origin != "resume" || item.Phase != "observed" {
			t.Fatalf("item[%d] 元字段未如实透传: %+v", i, item)
		}
		if item.Kind == "stderr" {
			if !item.IsDiagnostic {
				t.Fatalf("stderr 必须标记为诊断用途（不可作控制指令）: %+v", item)
			}
			if item.Body != "" {
				t.Fatalf("空 stderr 不应被伪造填充: %q", item.Body)
			}
		} else if item.IsDiagnostic {
			t.Fatalf("非 stderr 事件不应标为 stderr 诊断: %+v", item)
		}
	}
	if !got.Items[3].Truncated {
		t.Fatalf("tool_result 截断标记必须保留")
	}

	// 指定 stepID=s2 只取该 step。
	gotS2, err := r.Detail(runID, "m1", "s2", "all", 1, 50)
	if err != nil {
		t.Fatalf("Detail step s2: %v", err)
	}
	if len(gotS2.Items) != 1 || gotS2.Items[0].Body != "另一 step" {
		t.Fatalf("stepID 过滤失败: %+v", gotS2.Items)
	}
}

func TestDetailKeepsUnknownAndTruncationHonest(t *testing.T) {
	st, root, runID := openDetailTestStore(t)
	defer st.Close()

	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	appendDetailEvent(t, st, runID, store.EventRecord{
		Kind: "tool_result", StepID: "s1", MemberID: "m1", Body: "部分输出", Truncated: true,
		Time: base, Data: json.RawMessage(`{"tool":"bash"}`),
	})
	// 首尾时间相差 60 秒，但没有显式 duration_ms 字段：绝不能把差额当实际耗时。
	appendDetailEvent(t, st, runID, store.EventRecord{
		Kind: "text", StepID: "s1", MemberID: "m1", Body: "完成",
		Time: base.Add(60 * time.Second),
	})
	appendDetailEvent(t, st, runID, store.EventRecord{
		Kind: "stderr", StepID: "s1", MemberID: "m1",
		Body: "Authorization: Bearer sk-live-secret-999 token=supersecrettoken",
	})

	// 真实 outbox 权威目录：两个成员各有同名 report.md，不能混归属。
	for m, content := range map[string]string{"m1": "m1 的完整报告", "m2": "m2 的报告"} {
		dir := filepath.Join(st.RunDir(runID), "handoff", "members", m)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 记录一条属于 m1/s1 的白名单 outbox 产物事件（含 stepId/memberId 绑定）。
	appendDetailEvent(t, st, runID, store.EventRecord{
		Kind: "artifact", StepID: "s1", MemberID: "m1",
		Data: json.RawMessage(`{"artifacts":[{"name":"report.md","stepId":"s1","memberId":"m1"}]}`),
	})
	// 干扰：m2 事件里也声称同名文件。
	appendDetailEvent(t, st, runID, store.EventRecord{
		Kind: "artifact", StepID: "s2", MemberID: "m2",
		Data: json.RawMessage(`{"artifacts":[{"name":"report.md","stepId":"s2","memberId":"m2"}]}`),
	})

	r, err := NewDetailReader(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Detail(runID, "m1", "s1", "all", 1, 50)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if got.Meta.DurationKnown {
		t.Fatalf("无显式耗时字段时 DurationKnown 必须为 false，不能拿首尾时间戳差额冒充: %+v", got.Meta)
	}
	if got.Meta.RoundKnown {
		t.Fatalf("未记录轮次时 RoundKnown 必须为 false")
	}
	if !got.Truncated {
		t.Fatalf("结果应汇总截断提示")
	}
	var stderrItem *DetailEvent
	for i := range got.Items {
		if got.Items[i].Kind == "stderr" {
			stderrItem = &got.Items[i]
		}
	}
	if stderrItem == nil {
		t.Fatal("缺少 stderr 事件")
	}
	if !stderrItem.IsDiagnostic {
		t.Fatalf("stderr 诊断标记丢失: %+v", *stderrItem)
	}
	if strings.Contains(stderrItem.Body, "sk-live-secret-999") || strings.Contains(stderrItem.Body, "supersecrettoken") {
		t.Fatalf("认证秘密未脱敏: %q", stderrItem.Body)
	}
	for _, item := range got.Items {
		if item.Kind == "tool_result" && !item.Truncated {
			t.Fatal("截断事件 Truncated 标记丢失")
		}
	}

	// 完整文件引用只归属同成员（且同 step）的白名单 outbox。
	if len(got.Outbox) == 0 {
		t.Fatal("缺少 m1 的 outbox 引用")
	}
	for _, ref := range got.Outbox {
		if ref.MemberID != "m1" || !strings.Contains(filepath.ToSlash(ref.Path), "/members/m1/") {
			t.Fatalf("outbox 引用了其他成员文件: %+v", ref)
		}
		b, err := os.ReadFile(ref.Path)
		if err != nil {
			t.Fatalf("读取 outbox 引用文件: %v", err)
		}
		if string(b) != "m1 的完整报告" {
			t.Fatalf("outbox 文件内容不是当前成员的: %q", string(b))
		}
	}

	// 显式给出 duration_ms 时才知道耗时。
	appendDetailEvent(t, st, runID, store.EventRecord{
		Kind: "step.result", StepID: "s1", MemberID: "m1",
		Data: json.RawMessage(`{"duration_ms": 4321}`),
	})
	withDur, err := r.Detail(runID, "m1", "s1", "all", 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if !withDur.Meta.DurationKnown || withDur.Meta.DurationMs != 4321 {
		t.Fatalf("显式 duration_ms 未被识别: %+v", withDur.Meta)
	}
}

func TestDetailFiltersAndStablePagination(t *testing.T) {
	st, root, runID := openDetailTestStore(t)
	defer st.Close()

	plan := []struct {
		kind string
		body string
		data string
	}{
		{"thinking", "think-1", ""},
		{"text", "text-1", ""},
		{"tool_call", "call-1", `{"tool":"bash"}`},
		{"tool_result", "res-1", ""},
		{"command", "cmd-1", ""},
		{"exit", "exit-0", `{"exit_code":0}`},
		{"stderr", "warn-1", ""},
		{"exit", "exit-2", `{"exitCode":2}`},
		{"error", "err-1", ""},
		{"status", "status-1", ""},
		{"text", "text-2", ""},
		{"tool_call", "call-2", ""},
	}
	for _, p := range plan {
		ev := store.EventRecord{Kind: p.kind, StepID: "s1", MemberID: "m1", Body: p.body}
		if p.data != "" {
			ev.Data = json.RawMessage(p.data)
		}
		appendDetailEvent(t, st, runID, ev)
	}
	eventsPath := filepath.Join(st.RunDir(runID), "events.jsonl")
	beforeBytes, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}

	r, err := NewDetailReader(root)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := r.Detail(runID, "m1", "s1", "tool", 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if tools.Total != 4 {
		t.Fatalf("tool 过滤期望 4 条（2 个 tool_call + tool_result + command），实际 %d", tools.Total)
	}
	texts, err := r.Detail(runID, "m1", "s1", "text", 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if texts.Total != 3 {
		t.Fatalf("text 过滤期望 3 条（thinking + text），实际 %d", texts.Total)
	}
	errs, err := r.Detail(runID, "m1", "s1", "error", 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	// 错误过滤：exit 非 0（1 条）+ stderr（1 条）+ error（1 条），exit 0 不算。
	if errs.Total != 3 {
		t.Fatalf("error 过滤期望 3 条（exit!=0、stderr、error），实际 %d: %+v", errs.Total, errs.Items)
	}
	all, err := r.Detail(runID, "m1", "s1", "", 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != len(plan) {
		t.Fatalf("默认过滤应返回全部 %d 条，实际 %d", len(plan), all.Total)
	}

	// 分页稳定性与游标。
	var collected []uint64
	for page := 1; page <= 4; page++ {
		res, err := r.Detail(runID, "m1", "s1", "all", page, 3)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		again, err := r.Detail(runID, "m1", "s1", "all", page, 3)
		if err != nil {
			t.Fatal(err)
		}
		if res.Page != page || res.PageSize != 3 || res.Total != len(plan) {
			t.Fatalf("分页元信息错误: page=%d size=%d total=%d", res.Page, res.PageSize, res.Total)
		}
		if len(res.Items) != len(again.Items) {
			t.Fatal("重复请求分页条数不一致")
		}
		for i := range res.Items {
			if res.Items[i].Seq != again.Items[i].Seq {
				t.Fatal("重复请求顺序不稳定")
			}
		}
		for i, it := range res.Items {
			if i > 0 && res.Items[i-1].Seq >= it.Seq {
				t.Fatal("seq 未严格递增")
			}
			collected = append(collected, it.Seq)
		}
		if page < 4 {
			if !res.HasMore || res.NextCursor == 0 {
				t.Fatalf("page %d 应有 HasMore 与 NextCursor", page)
			}
		} else {
			if res.HasMore {
				t.Fatal("最后一页不应 HasMore")
			}
		}
	}
	if len(collected) != len(plan) {
		t.Fatalf("翻页合计 %d 条，期望 %d", len(collected), len(plan))
	}
	afterBytes, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("详情查询改写了 events.jsonl 原始字节")
	}

	// pageSize 上限保护。
	capped, err := r.Detail(runID, "m1", "s1", "all", 1, 99999)
	if err != nil {
		t.Fatal(err)
	}
	if capped.PageSize <= 0 || capped.PageSize > DetailMaxPageSize {
		t.Fatalf("pageSize 上限保护失效: %d", capped.PageSize)
	}
	// 非法 filter 报错而非静默返回空。
	if _, err := r.Detail(runID, "m1", "s1", "bogus-filter", 1, 10); err == nil {
		t.Fatal("未知 filter 应返回错误")
	}
}

func TestCopyPromptReadsExactStoredContent(t *testing.T) {
	st, root, runID := openDetailTestStore(t)
	defer st.Close()

	rawPrompt := "你是 coder-1\n\n# 原始任务\n修改 a.go（保留尾随空格）  \n\n## handoff\n- spec 版本: v3\n- 上下文原文: αβγ\n"
	seal, err := st.SealPrompt(runID, "s1", []byte(rawPrompt), []byte("截断摘要…"))
	if err != nil {
		t.Fatalf("SealPrompt: %v", err)
	}
	if _, err := st.SealPrompt(runID, "s2", []byte("另一个 step 的 prompt"), nil); err != nil {
		t.Fatal(err)
	}
	// 追加后续事件与不同模板文本，不得影响已封存 prompt。
	appendDetailEvent(t, st, runID, store.EventRecord{Kind: "text", StepID: "s1", MemberID: "m1", Body: "后续上下文变化"})

	r, err := NewDetailReader(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.CopyPrompt(runID, "s1")
	if err != nil {
		t.Fatalf("CopyPrompt: %v", err)
	}
	if got != rawPrompt {
		t.Fatalf("CopyPrompt 与封存原文不一致:\n got=%q\nwant=%q", got, rawPrompt)
	}
	if seal.PromptDigest == "" {
		t.Fatal("测试前置 SealPrompt 摘要为空")
	}
	if _, err := r.CopyPrompt(runID, "missing-step"); err == nil {
		t.Fatal("不存在的 step prompt 应返回错误")
	} else if !errors.Is(err, os.ErrNotExist) {
		// 包装应保留原始 os.ErrNotExist 以供调用方判断。
		t.Logf("CopyPrompt 缺失错误（未包装 ErrNotExist 但返回了错误）: %v", err)
	}
}

func TestReopenRestoresFeedAndDetailWithoutModelCalls(t *testing.T) {
	st, root, runID := openDetailTestStore(t)

	if _, err := st.AppendFeed(runID, store.FeedMessage{ID: "m-1", Member: "user", Kind: "user", Body: "请实现详情面板"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendFeed(runID, store.FeedMessage{ID: "m-2", Member: "m1", StepID: "s1", Kind: "summary", Body: "已完成初版", CardRef: "card-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SealPrompt(runID, "s1", []byte("原始 prompt 内容"), nil); err != nil {
		t.Fatal(err)
	}
	saved, err := st.AppendEvent(runID, store.EventRecord{Kind: "tool_call", StepID: "s1", MemberID: "m1", Body: "go test ./internal/..."})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 重开数据根：绝不调用模型。探针一旦触发立即 panic 并计数。
	modelCalls := 0
	panicModel := func(prompt string) (string, error) {
		modelCalls++
		panic("详情/feed 恢复绝不允许调用模型")
	}
	r, err := OpenDetailReader(root, DetailWithModelCaller(panicModel))
	if err != nil {
		t.Fatalf("OpenDetailReader: %v", err)
	}
	feed, err := r.Feed(runID)
	if err != nil {
		t.Fatalf("重开 Feed: %v", err)
	}
	if len(feed) != 2 || feed[0].Body != "请实现详情面板" || feed[1].Body != "已完成初版" || feed[1].CardRef != "card-1" {
		t.Fatalf("feed 重开恢复不完整: %+v", feed)
	}
	det, err := r.Detail(runID, "m1", "s1", "all", 1, 50)
	if err != nil {
		t.Fatalf("重开 Detail: %v", err)
	}
	foundTool := false
	for _, it := range det.Items {
		if it.Seq == saved.Seq && it.Kind == "tool_call" && it.Body == "go test ./internal/..." {
			foundTool = true
		}
	}
	if !foundTool {
		t.Fatalf("重开后详情未恢复原始 tool_call 事件: %+v", det.Items)
	}
	p, err := r.CopyPrompt(runID, "s1")
	if err != nil || p != "原始 prompt 内容" {
		t.Fatalf("重开后 CopyPrompt 异常: %q %v", p, err)
	}
	// 同时验证直接 store 重开与 detail 一致（不经内存缓存）。
	st2, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	directEvents, err := st2.ReadEvents(runID)
	if err != nil {
		t.Fatal(err)
	}
	if directEvents.CompleteSeq < saved.Seq {
		t.Fatalf("磁盘事件完整前缀丢失: %+v", directEvents)
	}
	if modelCalls != 0 {
		t.Fatalf("模型调用次数 = %d，必须为 0", modelCalls)
	}
}
