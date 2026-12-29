package verdict

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"coagents/internal/agent"
)

func asValidationError(t *testing.T, err error) *ValidationError {
	t.Helper()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *ValidationError, got %T: %v", err, err)
	}
	return ve
}

func TestJSONSyntaxShapeAndTypesRejectedAsSchema(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		kind string // want field substring
	}{
		{"syntax error", `{"verdict":"pass",`, "$"},
		{"root array", `[{"verdict":"pass"}]`, ""},
		{"root null", `null`, ""},
		{"root string", `"pass"`, ""},
		{"missing verdict", `{"summary":"ok","issues":[]}`, "verdict"},
		{"missing issues", `{"verdict":"pass","summary":"ok"}`, "issues"},
		{"missing summary", `{"verdict":"pass","issues":[]}`, "summary"},
		{"line string not int", `{"verdict":"fail","summary":"s","issues":[{"id":"B-1","severity":"blocker","file":"a.go","line":"12","ac":"AC-1","title":"t","detail":"d","suggestion":"s"}]}`, "issues[0].line"},
		{"line negative", `{"verdict":"fail","summary":"s","issues":[{"id":"B-1","severity":"blocker","file":"a.go","line":-1,"ac":"AC-1","title":"t","detail":"d","suggestion":"s"}]}`, "issues[0].line"},
		{"issue missing suggestion", `{"verdict":"fail","summary":"s","issues":[{"id":"B-1","severity":"blocker","file":"a.go","line":1,"ac":"AC-1","title":"t","detail":"d"}]}`, "issues[0].suggestion"},
		{"ac array instead of string in review issue", `{"verdict":"fail","summary":"s","issues":[{"id":"B-1","severity":"blocker","file":"a.go","line":1,"ac":["AC-1"],"title":"t","detail":"d","suggestion":"s"}]}`, "issues[0].ac"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ValidateReview([]byte(tc.raw))
			if res != nil {
				t.Fatalf("invalid schema must not return a pass/review result: %+v", res)
			}
			ve := asValidationError(t, err)
			if ve.Kind != ErrorSchema {
				t.Fatalf("kind = %s, want schema (%v)", ve.Kind, ve)
			}
			if tc.kind != "" && !strings.Contains(ve.Field, tc.kind) {
				t.Fatalf("field = %q, want substring %q (err=%v)", ve.Field, tc.kind, ve)
			}
		})
	}

	// Plan ac as string instead of array -> schema error.
	_, err := ValidatePlan([]byte(`{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":"AC-1"}]}`), PlanOptions{KnownACs: []string{"AC-1"}})
	ve := asValidationError(t, err)
	if ve.Kind != ErrorSchema || !strings.Contains(ve.Field, "packages[0].ac") {
		t.Fatalf("plan ac wrong type error = %+v", ve)
	}

	// Verdict item pass as string -> schema error.
	_, err = ValidateVerdict([]byte(`{"items":[{"ac":"AC-1","pass":"true","evidence":"ok"}],"overall":"pass"}`), []string{"AC-1"})
	ve = asValidationError(t, err)
	if ve.Kind != ErrorSchema {
		t.Fatalf("verdict wrong type kind = %s", ve.Kind)
	}
}

func TestNoBlockerFailWarnsAndNormalizes(t *testing.T) {
	raw := []byte(`{"verdict":"fail","summary":"只有轻微问题","issues":[{"id":"m-1","severity":"minor","file":"a.go","line":3,"ac":"AC-1","title":"命名","detail":"命名略差","suggestion":"改名"}]}`)
	res, err := ValidateReview(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.NormalizedVerdict != "pass" {
		t.Fatalf("NormalizedVerdict = %q, want pass", res.NormalizedVerdict)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("expected at least one warning for fail without blocker")
	}
	if !bytes.Equal(res.Raw, raw) {
		t.Fatal("raw bytes must be preserved verbatim")
	}
	if res.Review.Verdict != "fail" || res.RawVerdict != "fail" {
		t.Fatalf("original review verdict not preserved: %+v", res)
	}

	// Blocker fail stays fail and no normalization warning.
	blockerRaw := []byte(`{"verdict":"fail","summary":"阻断","issues":[{"id":"B-1","severity":"blocker","file":"a.go","line":1,"ac":"AC-1","title":"panic","detail":"空指针","suggestion":"判空"}]}`)
	bres, err := ValidateReview(blockerRaw)
	if err != nil || bres.NormalizedVerdict != "fail" {
		t.Fatalf("blocker fail should stay fail: %+v err=%v", bres, err)
	}

	// Invalid severity is rejected with error (not silently treated as pass).
	_, err = ValidateReview([]byte(`{"verdict":"fail","summary":"s","issues":[{"id":"X","severity":"critical","file":"a.go","line":1,"ac":"AC-1","title":"t","detail":"d","suggestion":"s"}]}`))
	ve := asValidationError(t, err)
	if !strings.Contains(ve.Field, "severity") {
		t.Fatalf("severity error field = %s", ve.Field)
	}

	// Duplicate issue IDs rejected.
	_, err = ValidateReview([]byte(`{"verdict":"pass","summary":"s","issues":[{"id":"M-1","severity":"minor","file":"a.go","line":1,"ac":"AC-1","title":"t","detail":"d","suggestion":"s"},{"id":"M-1","severity":"major","file":"b.go","line":2,"ac":"AC-1","title":"t2","detail":"d","suggestion":"s"}]}`))
	if err == nil || !strings.Contains(asValidationError(t, err).Field, "id") {
		t.Fatalf("duplicate issue id must be rejected: %v", err)
	}
}

func TestUnknownACOrMissingVerdictItemNeedsHuman(t *testing.T) {
	known := []string{"AC-1", "AC-2"}
	cases := []string{
		`{"items":[{"ac":"AC-1","pass":true,"evidence":"ok"}],"overall":"pass"}`,                                                                                     // missing AC-2
		`{"items":[{"ac":"AC-1","pass":true,"evidence":"ok"},{"ac":"AC-1","pass":false,"evidence":"x"},{"ac":"AC-2","pass":true,"evidence":"ok"}],"overall":"fail"}`, // dup
		`{"items":[{"ac":"AC-1","pass":true,"evidence":"ok"},{"ac":"AC-2","pass":true,"evidence":"ok"},{"ac":"AC-9","pass":true,"evidence":"?"}],"overall":"pass"}`,  // unknown
		`{"items":[{"ac":"AC-1","pass":true,"evidence":""},{"ac":"AC-2","pass":true,"evidence":"ok"}],"overall":"pass"}`,                                             // no evidence
		`{"items":[{"ac":"AC-1","pass":false,"evidence":"未实现"},{"ac":"AC-2","pass":true,"evidence":"ok"}],"overall":"pass"}`,                                         // inconsistent overall
		`{"items":[{"ac":"AC-1","pass":true,"evidence":"ok"},{"ac":"AC-2","pass":true,"evidence":"ok"}],"overall":"fail"}`,                                           // inconsistent all true
	}
	for _, raw := range cases {
		v, err := ValidateVerdict([]byte(raw), known)
		if v != nil && err == nil {
			t.Fatalf("bad verdict accepted: %s", raw)
		}
		ve := asValidationError(t, err)
		if !ve.NeedsHuman {
			t.Fatalf("verdict failure must set NeedsHuman=true: %+v (%s)", ve, raw)
		}
	}

	// Valid verdict passes cleanly.
	v, err := ValidateVerdict([]byte(`{"items":[{"ac":"AC-2","pass":true,"evidence":"test2"},{"ac":"AC-1","pass":true,"evidence":"test1"}],"overall":"pass"}`), known)
	if err != nil || v.Overall != "pass" || len(v.Items) != 2 {
		t.Fatalf("valid verdict rejected: %+v err=%v", v, err)
	}
}

func TestOneSchemaRepairRequestAndNoRewriteRound(t *testing.T) {
	ctx := context.Background()
	bad := []byte(`{"verdict":"fail","issues":[]}`) // missing summary
	validAfter := []byte(`{"verdict":"pass","summary":"补全后合法","issues":[]}`)

	calls := 0
	res, err := ValidateReviewWithRepair(ctx, bad, "sess-123", func(ctx context.Context, sid, prompt string) ([]byte, error) {
		calls++
		if sid != "sess-123" {
			t.Errorf("repair called with session %q, want same session sess-123", sid)
		}
		if !strings.Contains(prompt, "summary") || !strings.Contains(strings.ToLower(prompt), "json") {
			t.Errorf("repair prompt must point out field error and ask only for valid JSON: %s", prompt)
		}
		return validAfter, nil
	})
	if err != nil || res.NormalizedVerdict != "pass" {
		t.Fatalf("repair to valid JSON failed: %+v err=%v", res, err)
	}
	if calls != 1 {
		t.Fatalf("repair calls = %d, want exactly 1", calls)
	}
	if res.NeedsHuman {
		t.Fatal("successfully repaired result must not be NeedsHuman")
	}

	// Retry still invalid: called exactly once total (1), returns NeedsHuman=true and error.
	calls = 0
	res, err = ValidateReviewWithRepair(ctx, bad, "sess-123", func(ctx context.Context, sid, prompt string) ([]byte, error) {
		calls++
		return []byte(`{"verdict":"unknown"}`), nil
	})
	if err == nil {
		t.Fatal("second invalid output must return error")
	}
	if calls != 1 {
		t.Fatalf("repair calls after failed retry = %d, must never exceed 1", calls)
	}
	if res == nil || !res.NeedsHuman {
		t.Fatalf("second failure must classify NeedsHuman=true: %+v", res)
	}
	ve := asValidationError(t, err)
	if !ve.NeedsHuman {
		t.Fatalf("second failure ValidationError.NeedsHuman must be true: %+v", ve)
	}

	// Already valid: zero repair calls.
	calls = 0
	res, err = ValidateReviewWithRepair(ctx, validAfter, "sess-123", func(ctx context.Context, sid, prompt string) ([]byte, error) {
		calls++
		return nil, errors.New("must not be called")
	})
	if err != nil || calls != 0 || res.NormalizedVerdict != "pass" {
		t.Fatalf("valid input must not trigger repair: calls=%d err=%v", calls, err)
	}

	// Semantic-only normalization (fail without blocker) is valid protocol output: zero repair calls.
	calls = 0
	res, err = ValidateReviewWithRepair(ctx, []byte(`{"verdict":"fail","summary":"m","issues":[{"id":"m-1","severity":"minor","file":"a","line":0,"ac":"AC-1","title":"t","detail":"d","suggestion":"s"}]}`), "sess-1", func(ctx context.Context, sid, prompt string) ([]byte, error) {
		calls++
		return nil, nil
	})
	if err != nil || calls != 0 || res.NormalizedVerdict != "pass" || res.NeedsHuman {
		t.Fatalf("no-blocker fail must normalize without repair: calls=%d res=%+v err=%v", calls, res, err)
	}
}

func TestPlanRejectsUnknownDepsCyclesPathEscapeAndUnknownAssignee(t *testing.T) {
	opts := PlanOptions{KnownACs: []string{"AC-1", "AC-2"}, CoderMemberIDs: []string{"coder.coder-1"}}
	valid := `{"packages":[{"id":"WP-1","goal":"g1","owns":["internal/a"],"depends":[],"ac":["AC-1"],"assignee":"coder.coder-1"},{"id":"WP-2","goal":"g2","owns":["internal/b"],"depends":["WP-1"],"ac":["AC-2"],"assignee":""}]}`
	p, err := ValidatePlan([]byte(valid), opts)
	if err != nil || len(p.Packages) != 2 {
		t.Fatalf("valid plan rejected: %+v err=%v", p, err)
	}
	reviewAllPlan := `{"reviewAll":true,"packages":[{"id":"WP-1","goal":"g1","owns":["internal/a"],"depends":[],"ac":["AC-1"]}]}`
	pRA, err := ValidatePlan([]byte(reviewAllPlan), opts)
	if err != nil || pRA.ReviewAll != true || len(pRA.Packages) != 1 {
		t.Fatalf("plan reviewAll=true must be parsed and preserved: %+v err=%v", pRA, err)
	}
	pDefault, err := ValidatePlan([]byte(valid), opts)
	if err != nil || pDefault.ReviewAll {
		t.Fatalf("omitted reviewAll must default false: %+v err=%v", pDefault, err)
	}

	badPlans := []struct {
		name string
		body string
	}{
		{"empty packages", `{"packages":[]}`},
		{"dup package id", `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-1"]},{"id":"WP-1","goal":"g","owns":["b"],"depends":[],"ac":["AC-1"]}]}`},
		{"empty owns", `{"packages":[{"id":"WP-1","goal":"g","owns":[],"depends":[],"ac":["AC-1"]}]}`},
		{"escape dotdot", `{"packages":[{"id":"WP-1","goal":"g","owns":["../secret"],"depends":[],"ac":["AC-1"]}]}`},
		{"escape inner dotdot", `{"packages":[{"id":"WP-1","goal":"g","owns":["a/../../b"],"depends":[],"ac":["AC-1"]}]}`},
		{"abs path", `{"packages":[{"id":"WP-1","goal":"g","owns":["/etc/passwd"],"depends":[],"ac":["AC-1"]}]}`},
		{"windows drive", `{"packages":[{"id":"WP-1","goal":"g","owns":["C:/temp/x"],"depends":[],"ac":["AC-1"]}]}`},
		{"backslash", `{"packages":[{"id":"WP-1","goal":"g","owns":["internal\\a"],"depends":[],"ac":["AC-1"]}]}`},
		{"dot segment", `{"packages":[{"id":"WP-1","goal":"g","owns":["./a"],"depends":[],"ac":["AC-1"]}]}`},
		{"git segment", `{"packages":[{"id":"WP-1","goal":"g","owns":[".git/config"],"depends":[],"ac":["AC-1"]}]}`},
		{"coagents runtime segment", `{"packages":[{"id":"WP-1","goal":"g","owns":[".coagents/runs/1"],"depends":[],"ac":["AC-1"]}]}`},
		{"unknown ac", `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-99"]}]}`},
		{"duplicate ac in package", `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-1","AC-1"]}]}`},
		{"unknown depends", `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":["WP-9"],"ac":["AC-1"]}]}`},
		{"self dependency", `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":["WP-1"],"ac":["AC-1"]}]}`},
		{"cycle", `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":["WP-3"],"ac":["AC-1"]},{"id":"WP-2","goal":"g","owns":["b"],"depends":["WP-1"],"ac":["AC-1"]},{"id":"WP-3","goal":"g","owns":["c"],"depends":["WP-2"],"ac":["AC-1"]}]}`},
		{"non coder assignee", `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-1"],"assignee":"analyst.analyst"}]}`},
		{"unlisted coder assignee", `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-1"],"assignee":"coder.stranger"}]}`},
		{"reviewAll string", `{"reviewAll":"true","packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-1"]}]}`},
		{"reviewAll null", `{"reviewAll":null,"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-1"]}]}`},
		{"reviewAll number", `{"reviewAll":1,"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-1"]}]}`},
	}
	for _, tc := range badPlans {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidatePlan([]byte(tc.body), opts)
			ve := asValidationError(t, err)
			if ve.Field == "" {
				t.Fatalf("error must carry field path: %+v", ve)
			}
		})
	}
}

func TestReportKeepsPerStepFailureEvidence(t *testing.T) {
	raw := []byte(`{"workPackage":"WP-1","summary":"部分步骤失败","changes":["internal/a.go","internal/b.go"],"stderrSummary":"FAIL: TestFoo expected 1 got 2\nexit status 1","verification":["go test ./internal/a: FAIL"]}`)
	rep, err := ValidateReport(raw, "WP-1")
	if err != nil {
		t.Fatalf("valid report rejected: %v", err)
	}
	if rep.StderrSummary != "FAIL: TestFoo expected 1 got 2\nexit status 1" {
		t.Fatalf("stderr failure evidence altered: %q", rep.StderrSummary)
	}
	if len(rep.Changes) != 2 || len(rep.Verification) != 1 || rep.WorkPackage != "WP-1" {
		t.Fatalf("report fields not preserved: %+v", rep)
	}

	// Wrong work package or missing summary rejected.
	if _, err := ValidateReport(raw, "WP-2"); err == nil {
		t.Fatal("mismatched workPackage must fail")
	}
	if _, err := ValidateReport([]byte(`{"workPackage":"WP-1","summary":"","changes":[]}`), ""); err == nil {
		t.Fatal("empty summary must fail")
	}
	// Path escape in changes rejected.
	if _, err := ValidateReport([]byte(`{"workPackage":"WP-1","summary":"s","changes":["../outside"]}`), "WP-1"); err == nil {
		t.Fatal("escaping change path must fail")
	}

	// Secrets in stderr rejected with a secret-specific error, never echoed verbatim as success.
	for _, secret := range []string{
		"Authorization: Bearer abcdefghijklmnop",
		"api_key=sk-1234567890abcdef1234567890",
		"token=tok_1234567890abcdef",
		"Authorization: Basic dXNlcjpwYXNz",
	} {
		r := []byte(`{"workPackage":"WP-1","summary":"s","changes":["a.go"],"stderrSummary":` + mustJSON(t, secret) + `}`)
		_, err := ValidateReport(r, "WP-1")
		ve := asValidationError(t, err)
		if !strings.Contains(ve.Field, "stderrSummary") {
			t.Fatalf("secret rejection must point to stderrSummary: %+v", ve)
		}
	}
}

func TestIndexSpecACsAndIssueRefs(t *testing.T) {
	spec := []byte("# 规格\n\n## 目标\n无关 ### AC-99 正文\n\n## 验收标准\n\n### AC-1 登录\n第一条内容\n第二行\n\n### AC-2\n第二条内容\n\n## 约束\n### AC-3 不在验收区\n")
	spans, err := IndexSpecACs(spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) != 2 || spans[0].ID != "AC-1" || spans[1].ID != "AC-2" {
		t.Fatalf("spans = %+v", spans)
	}
	if !strings.Contains(string(spans[0].Raw), "第一条内容") || strings.Contains(string(spans[0].Raw), "第二条内容") {
		t.Fatalf("span0 raw slice wrong: %q", spans[0].Raw)
	}
	if spans[0].StartLine <= 0 || spans[0].EndLine < spans[0].StartLine {
		t.Fatalf("span line numbers invalid: %+v", spans[0])
	}
	if _, err := IndexSpecACs([]byte("## 验收标准\n### AC-1\n### AC-1 重复\n")); err == nil {
		t.Fatal("duplicate AC ID must fail")
	}

	ref := agent.IssueRef{Member: "coder.coder-1", IssueID: "B-1"}
	if got := FormatIssueRef(ref); got != "coder.coder-1~B-1" {
		t.Fatalf("FormatIssueRef = %q", got)
	}
	prompt := BuildReworkPrompt("WP-1", []ScopedIssue{
		{Member: "coder.coder-1", Issue: agent.Issue{ID: "B-1", Title: "空指针", Suggestion: "先判空"}},
		{Member: "coder.coder-2", Issue: agent.Issue{ID: "M-2", Title: "边界", Suggestion: "补边界"}},
	})
	if !strings.Contains(prompt, "WP-1") || !strings.Contains(prompt, "coder.coder-1~B-1") || !strings.Contains(prompt, "coder.coder-2~M-2") || !strings.Contains(prompt, "先判空") {
		t.Fatalf("rework prompt incomplete:\n%s", prompt)
	}
}

// TestIndexSpecACsHeadingSeparators 回归真实 E2E5：真实模型把验收标准写成「### AC-1：去除首尾空白」
// （全角冒号紧贴编号），旧解析器把整段文本当 AC ID → KnownACs 为空拒绝派发。标题编号后的常见
// 中英文分隔标点必须被识别为同一 AC-1；同时不得把 AC-1.1/AC-1x/AC-1-2 等误收为 AC-1。
func TestIndexSpecACsHeadingSeparators(t *testing.T) {
	good := []struct {
		heading string
		id      string
	}{
		{"### AC-1 登录", "AC-1"},
		{"### AC-1：去除首尾空白", "AC-1"},
		{"### AC-1: 去除首尾空白", "AC-1"},
		{"### AC-1. 去除首尾空白", "AC-1"},
		{"### AC-1.去除首尾空白", "AC-1"},
		{"### AC-1。去除首尾空白", "AC-1"},
		{"### AC-1、去除首尾空白", "AC-1"},
		{"### AC-1，去除首尾空白", "AC-1"},
		{"### AC-1；去除首尾空白", "AC-1"},
		{"### AC-1（去除首尾空白）", "AC-1"},
		{"### AC-1\u00a0标题", "AC-1"},
		{"### AC-1\u2003标题", "AC-1"},
		{"### AC-1\u202f标题", "AC-1"},
		{"### AC-1\u0085标题", "AC-1"},
		{"### AC-10：第十条", "AC-10"},
		{"### AC-2", "AC-2"},
		{"### AC-3.", "AC-3"},
	}
	for _, tc := range good {
		spec := []byte("## 验收标准\n\n" + tc.heading + "\n判定内容\n\n## 约束\n")
		spans, err := IndexSpecACs(spec)
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", tc.heading, err)
		}
		if len(spans) != 1 || spans[0].ID != tc.id {
			t.Fatalf("%q: spans=%+v, want single id %s", tc.heading, spans, tc.id)
		}
		if !strings.Contains(string(spans[0].Raw), tc.heading) || !strings.Contains(string(spans[0].Raw), "判定内容") {
			t.Fatalf("%q: span raw slice must keep the whole AC body: %q", tc.heading, spans[0].Raw)
		}
	}

	bad := []string{
		"### AC-1.1 子编号",
		"### AC-1x 标题",
		"### AC-1-2 子编号",
		"### AC-1_标题",
		"### AC-1/2 子编号",
		"### AC-1..2 子编号",
		"### AC-1.x 标题",
		"### AC- 标题",
		"### AC-标题",
		"### ac-1 小写",
		"### 验收标准",
		"### AC-1abc",
		"### AC-1\x01标题",
		"### AC-1\x1f标题",
		"### AC-1\x00标题",
	}
	for _, heading := range bad {
		spans, err := IndexSpecACs([]byte("## 验收标准\n\n" + heading + "\n内容\n"))
		if err != nil {
			t.Fatalf("%q should be ignored, got error: %v", heading, err)
		}
		if len(spans) != 0 {
			t.Fatalf("%q must not be indexed as an AC: %+v", heading, spans)
		}
	}

	if _, err := IndexSpecACs([]byte("## 验收标准\n### AC-1 标题\n一\n### AC-1：重复\n二\n")); err == nil {
		t.Fatal("same AC id with different heading separators must be detected as duplicate")
	}
	crlfSpans, err := IndexSpecACs([]byte("## 验收标准\r\n### AC-1：去除首尾空白\r\n判定内容\r\n"))
	if err != nil || len(crlfSpans) != 1 || crlfSpans[0].ID != "AC-1" || !strings.Contains(string(crlfSpans[0].Raw), "### AC-1：去除首尾空白") || crlfSpans[0].StartLine != 2 || crlfSpans[0].EndLine != 3 {
		t.Fatalf("CRLF spec with full-width colon heading must index AC-1: spans=%+v err=%v", crlfSpans, err)
	}
}

func mustJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReviewFixSchemaIDRepairAndSpanBounds(t *testing.T) {
	_, err := ValidatePlan([]byte(`{"packages":[{"id":123,"goal":"g","owns":["a"],"depends":[],"ac":["AC-1"]}]}`), PlanOptions{KnownACs: []string{"AC-1"}})
	var ve *ValidationError
	if err == nil || !errors.As(err, &ve) || ve.Kind != ErrorSchema {
		t.Fatalf("non-string plan id should be ErrorSchema, got %v", err)
	}
	r, err := ValidateReviewWithRepair(context.Background(), []byte(`{broken`), "s-1", func(ctx context.Context, sid string, p string) ([]byte, error) {
		return []byte(`still broken`), nil
	})
	if err == nil || r == nil || !r.NeedsHuman || r.NormalizedVerdict != "fail" || string(r.Raw) != `still broken` {
		t.Fatalf("second repair failure must report fail/needs-human and raw bytes: %+v %v", r, err)
	}
	spans, err := IndexSpecACs([]byte("## 验收标准\r\n### AC-1\r\n第一条\r\n\r\n"))
	if err != nil || len(spans) != 1 || spans[0].EndLine != 3 || strings.Contains(string(spans[0].Raw), "\n\r\n") {
		t.Fatalf("AC span should end at last non-blank line: %+v %v raw=%q", spans, err, spans[0].Raw)
	}
}

// TestValidatePlanFinalVerdictStrictBool 锁定 P7f plan.json 顶层可选 finalVerdict：仅布尔 true/false 合法；
// 省略默认 false；字符串/null/数字/对象/数组等必须按 finalVerdict 字段校验错误拒绝，不能静默当 false。
func TestValidatePlanFinalVerdictStrictBool(t *testing.T) {
	opts := PlanOptions{KnownACs: []string{"AC-1"}, CoderMemberIDs: []string{"coder.c1"}}
	body := func(field string) string {
		return `{"packages":[{"id":"WP-1","goal":"g","owns":["a"],"depends":[],"ac":["AC-1"],"assignee":"coder.c1"}]` + field + `}`
	}
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{name: "omitted defaults false", body: body(""), want: false},
		{name: "explicit false", body: body(`,"finalVerdict":false`), want: false},
		{name: "explicit true", body: body(`,"finalVerdict":true`), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := ValidatePlan([]byte(tc.body), opts)
			if err != nil {
				t.Fatalf("valid finalVerdict plan rejected: %v", err)
			}
			if p.FinalVerdict != tc.want {
				t.Fatalf("plan.FinalVerdict=%v, want %v", p.FinalVerdict, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		value string
	}{
		{name: "string true", value: `"true"`},
		{name: "string false", value: `"false"`},
		{name: "string 1", value: `"1"`},
		{name: "null", value: `null`},
		{name: "number 1", value: `1`},
		{name: "number 0", value: `0`},
		{name: "object", value: `{"enabled":true}`},
		{name: "array", value: `[true]`},
	} {
		t.Run("reject "+tc.name, func(t *testing.T) {
			_, err := ValidatePlan([]byte(body(`,"finalVerdict":`+tc.value)), opts)
			ve := asValidationError(t, err)
			if ve.Field != "finalVerdict" {
				t.Fatalf("field=%q, want finalVerdict (err=%v)", ve.Field, err)
			}
		})
	}
}
