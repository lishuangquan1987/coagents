package verdict

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"coagents/internal/agent"
)

func schemaErr(field, msg string) error {
	return &ValidationError{Field: field, Kind: ErrorSchema, Msg: msg}
}

func semanticErr(field, msg string, needsHuman bool) error {
	return &ValidationError{Field: field, Kind: ErrorSemantic, Msg: msg, NeedsHuman: needsHuman}
}

// decodeObject strictly parses a JSON object (no trailing tokens, no null/array root)
// and returns the raw field map. Trailing data and non-object roots are schema errors.
func decodeObject(data []byte, rootField string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, schemaErr(rootField, "JSON 语法错误: "+err.Error())
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, schemaErr(rootField, "JSON 含多余尾部内容，只允许单个 JSON 对象")
	}
	trim := bytes.TrimSpace(raw)
	if len(trim) == 0 || trim[0] != '{' {
		return nil, schemaErr(rootField, "根节点必须是 JSON 对象")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, schemaErr(rootField, "无法解析为 JSON 对象")
	}
	return m, nil
}

func reqField(m map[string]json.RawMessage, key, prefix string) (json.RawMessage, error) {
	v, ok := m[key]
	path := key
	if prefix != "" {
		path = prefix + "." + key
	}
	if !ok {
		return nil, schemaErr(path, "缺少必需字段 "+path)
	}
	return v, nil
}

func decodeString(raw json.RawMessage, field string) (string, error) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", schemaErr(field, "必须是字符串")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", schemaErr(field, "字符串格式错误")
	}
	return s, nil
}

func decodeInt(raw json.RawMessage, field string) (int, error) {
	// Reject floats like 12.0 or strings like "12": must be integer token.
	trim := strings.TrimSpace(string(raw))
	for i, r := range trim {
		if i == 0 && r == '-' {
			continue
		}
		if r < '0' || r > '9' {
			return 0, schemaErr(field, "必须是整数")
		}
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, schemaErr(field, "必须是整数")
	}
	return n, nil
}

func decodeBool(raw json.RawMessage, field string) (bool, error) {
	s := strings.TrimSpace(string(raw))
	if s != "true" && s != "false" {
		return false, schemaErr(field, "必须是布尔值 true/false")
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, schemaErr(field, "必须是布尔值")
	}
	return b, nil
}

func decodeStringArray(raw json.RawMessage, field string) ([]string, error) {
	trim := strings.TrimSpace(string(raw))
	if len(trim) == 0 || trim[0] != '[' {
		return nil, schemaErr(field, "必须是字符串数组")
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, schemaErr(field, "数组解析失败")
	}
	if elems == nil {
		elems = []json.RawMessage{}
	}
	out := make([]string, 0, len(elems))
	for i, el := range elems {
		s, err := decodeString(el, fmt.Sprintf("%s[%d]", field, i))
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func decodeArray(raw json.RawMessage, field string) ([]json.RawMessage, error) {
	trim := strings.TrimSpace(string(raw))
	if len(trim) == 0 || trim[0] != '[' {
		return nil, schemaErr(field, "必须是数组")
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, schemaErr(field, "数组解析失败")
	}
	if elems == nil {
		elems = []json.RawMessage{}
	}
	return elems, nil
}

// ValidatePlan validates plan structure, ownership grammar, AC references and DAG.
func ValidatePlan(data []byte, opts PlanOptions) (*agent.Plan, error) {
	m, err := decodeObject(data, "$")
	if err != nil {
		return nil, err
	}
	rawPkgs, err := reqField(m, "packages", "")
	if err != nil {
		return nil, err
	}
	reviewAll := false
	if rawReviewAll, ok := m["reviewAll"]; ok {
		reviewAll, err = decodeBool(rawReviewAll, "reviewAll")
		if err != nil {
			return nil, err
		}
	}
	finalVerdict := false
	if rawFinalVerdict, ok := m["finalVerdict"]; ok {
		finalVerdict, err = decodeBool(rawFinalVerdict, "finalVerdict")
		if err != nil {
			return nil, err
		}
	}
	elems, err := decodeArray(rawPkgs, "packages")
	if err != nil {
		return nil, err
	}
	if len(elems) == 0 {
		return nil, semanticErr("packages", "plan 至少包含一个工作包", false)
	}
	knownAC := map[string]bool{}
	for _, ac := range opts.KnownACs {
		knownAC[ac] = true
	}
	coderIDs := map[string]bool{}
	for _, id := range opts.CoderMemberIDs {
		coderIDs[id] = true
	}

	plan := &agent.Plan{Packages: make([]agent.WorkPackage, 0, len(elems)), ReviewAll: reviewAll, FinalVerdict: finalVerdict}
	idSet := map[string]bool{}
	for i, el := range elems {
		prefix := fmt.Sprintf("packages[%d]", i)
		pm, err := decodeObject(el, prefix)
		if err != nil {
			return nil, err
		}
		idRaw, err := reqField(pm, "id", prefix)
		if err != nil {
			return nil, err
		}
		id, err := decodeString(idRaw, prefix+".id")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(id) == "" {
			return nil, semanticErr(prefix+".id", "工作包 ID 必须是非空字符串", false)
		}
		if idSet[id] {
			return nil, semanticErr(prefix+".id", fmt.Sprintf("工作包 ID %q 重复", id), false)
		}
		idSet[id] = true

		goalRaw, err := reqField(pm, "goal", prefix)
		if err != nil {
			return nil, err
		}
		goal, err := decodeString(goalRaw, prefix+".goal")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(goal) == "" {
			return nil, semanticErr(prefix+".goal", "goal 不能为空", false)
		}

		ownsRaw, err := reqField(pm, "owns", prefix)
		if err != nil {
			return nil, err
		}
		owns, err := decodeStringArray(ownsRaw, prefix+".owns")
		if err != nil {
			return nil, err
		}
		if len(owns) == 0 {
			return nil, semanticErr(prefix+".owns", "每个工作包至少声明一个 owns 路径", false)
		}
		for j, p := range owns {
			if !validPackageOwn(p) {
				return nil, semanticErr(fmt.Sprintf("%s.owns[%d]", prefix, j), fmt.Sprintf("非法仓库相对 owns 路径 %q（禁止绝对路径/盘符/反斜杠/空段/. /.. /outbox/.git/.coagents）", p), false)
			}
		}

		dependsRaw, err := reqField(pm, "depends", prefix)
		if err != nil {
			return nil, err
		}
		depends, err := decodeStringArray(dependsRaw, prefix+".depends")
		if err != nil {
			return nil, err
		}

		acRaw, err := reqField(pm, "ac", prefix)
		if err != nil {
			return nil, err
		}
		acs, err := decodeStringArray(acRaw, prefix+".ac")
		if err != nil {
			return nil, err
		}
		seenAC := map[string]bool{}
		for j, ac := range acs {
			if len(opts.KnownACs) > 0 && !knownAC[ac] {
				return nil, semanticErr(fmt.Sprintf("%s.ac[%d]", prefix, j), fmt.Sprintf("未知验收标准 %q", ac), false)
			}
			if seenAC[ac] {
				return nil, semanticErr(fmt.Sprintf("%s.ac[%d]", prefix, j), fmt.Sprintf("包内 AC %q 重复", ac), false)
			}
			seenAC[ac] = true
		}

		assignee := ""
		if ar, ok := pm["assignee"]; ok {
			assignee, err = decodeString(ar, prefix+".assignee")
			if err != nil {
				return nil, err
			}
		}
		if assignee != "" {
			if !validCoderAssignee(assignee, opts.CoderMemberIDs, coderIDs) {
				return nil, semanticErr(prefix+".assignee", fmt.Sprintf("assignee %q 必须是合法的 coder 成员 ID", assignee), false)
			}
		}

		plan.Packages = append(plan.Packages, agent.WorkPackage{
			ID: id, Goal: goal, Owns: owns, Depends: depends, ACs: acs, Assignee: assignee,
		})
	}

	deps := map[string][]string{}
	for _, p := range plan.Packages {
		for j, d := range p.Depends {
			if !idSet[d] {
				return nil, semanticErr("packages."+p.ID+".depends["+fmt.Sprint(j)+"]", fmt.Sprintf("依赖不存在的工作包 %q", d), false)
			}
		}
		deps[p.ID] = p.Depends
	}
	if cycle := findCycle(plan.Packages[0].ID, deps); cycle != nil {
		return nil, semanticErr("packages.depends", "依赖存在环: "+strings.Join(cycle, " -> "), false)
	}
	return plan, nil
}

func validPackageOwn(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
		return false
	}
	if len(p) >= 2 && p[1] == ':' {
		return false
	}
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" || seg == ".coagents" {
			return false
		}
		// Role outbox whitelist is Q, never a package repo path R.
		if i == 0 && seg == "outbox" {
			return false
		}
	}
	return true
}

func validCoderAssignee(a string, allowed []string, set map[string]bool) bool {
	if len(allowed) > 0 {
		return set[a]
	}
	if !strings.HasPrefix(a, "coder.") {
		return false
	}
	local := strings.TrimPrefix(a, "coder.")
	if local == "" {
		return false
	}
	for _, r := range local {
		if r == '.' || r == '@' || r == '~' || r == '/' || r == '\\' || r == ' ' {
			return false
		}
	}
	return true
}

func findCycle(start string, deps map[string][]string) []string {
	state := map[string]int{} // 0 unvisited, 1 visiting, 2 done
	var stack []string
	var dfs func(string) []string
	dfs = func(u string) []string {
		state[u] = 1
		stack = append(stack, u)
		for _, v := range deps[u] {
			if state[v] == 1 {
				idx := 0
				for i, s := range stack {
					if s == v {
						idx = i
						break
					}
				}
				cyc := append([]string(nil), stack[idx:]...)
				return append(cyc, v)
			}
			if state[v] == 0 {
				if c := dfs(v); c != nil {
					return c
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[u] = 2
		return nil
	}
	if c := dfs(start); c != nil {
		return c
	}
	// Disconnected components (sorted for deterministic error paths).
	keys := make([]string, 0, len(deps))
	for k := range deps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if state[k] == 0 {
			if c := dfs(k); c != nil {
				return c
			}
		}
	}
	return nil
}

// ValidateReview parses and checks review.json, normalizing fail without blocker.
func ValidateReview(raw []byte) (*ReviewResult, error) {
	m, err := decodeObject(raw, "$")
	if err != nil {
		return nil, err
	}
	verdictRaw, err := reqField(m, "verdict", "")
	if err != nil {
		return nil, err
	}
	verdictStr, err := decodeString(verdictRaw, "verdict")
	if err != nil {
		return nil, err
	}
	summaryRaw, err := reqField(m, "summary", "")
	if err != nil {
		return nil, err
	}
	summary, err := decodeString(summaryRaw, "summary")
	if err != nil {
		return nil, err
	}
	issuesRaw, err := reqField(m, "issues", "")
	if err != nil {
		return nil, err
	}
	elems, err := decodeArray(issuesRaw, "issues")
	if err != nil {
		return nil, err
	}
	if verdictStr != "pass" && verdictStr != "fail" {
		return nil, schemaErr("verdict", fmt.Sprintf("verdict 只能是 pass 或 fail，实际为 %q", verdictStr))
	}

	issues := make([]agent.Issue, 0, len(elems))
	seenID := map[string]bool{}
	hasBlocker := false
	for i, el := range elems {
		prefix := fmt.Sprintf("issues[%d]", i)
		im, err := decodeObject(el, prefix)
		if err != nil {
			return nil, err
		}
		strField := func(k string) (string, error) {
			r, err := reqField(im, k, prefix)
			if err != nil {
				return "", err
			}
			return decodeString(r, prefix+"."+k)
		}
		id, err := strField("id")
		if err != nil {
			return nil, err
		}
		sev, err := strField("severity")
		if err != nil {
			return nil, err
		}
		file, err := strField("file")
		if err != nil {
			return nil, err
		}
		lineR, err := reqField(im, "line", prefix)
		if err != nil {
			return nil, err
		}
		line, err := decodeInt(lineR, prefix+".line")
		if err != nil {
			return nil, err
		}
		ac, err := strField("ac")
		if err != nil {
			return nil, err
		}
		title, err := strField("title")
		if err != nil {
			return nil, err
		}
		detail, err := strField("detail")
		if err != nil {
			return nil, err
		}
		sugg, err := strField("suggestion")
		if err != nil {
			return nil, err
		}

		if strings.TrimSpace(id) == "" {
			return nil, semanticErr(prefix+".id", "issue id 不能为空", true)
		}
		if seenID[id] {
			return nil, semanticErr(prefix+".id", fmt.Sprintf("issue id %q 在成员内重复", id), true)
		}
		seenID[id] = true
		if sev != "blocker" && sev != "major" && sev != "minor" {
			return nil, semanticErr(prefix+".severity", fmt.Sprintf("severity 只能是 blocker/major/minor，实际为 %q", sev), true)
		}
		if line < 0 {
			return nil, schemaErr(prefix+".line", "line 必须 >= 0")
		}
		if strings.TrimSpace(file) == "" {
			return nil, semanticErr(prefix+".file", "file 不能为空", true)
		}
		if sev == "blocker" {
			hasBlocker = true
		}
		issues = append(issues, agent.Issue{
			ID: id, Severity: sev, File: file, Line: line, AC: ac,
			Title: title, Detail: detail, Suggestion: sugg,
		})
	}

	res := &ReviewResult{
		Review:            agent.Review{Verdict: verdictStr, Summary: summary, Issues: issues},
		Raw:               append([]byte(nil), raw...),
		RawVerdict:        verdictStr,
		NormalizedVerdict: verdictStr,
	}
	if verdictStr == "fail" && !hasBlocker {
		res.NormalizedVerdict = "pass"
		res.Warnings = append(res.Warnings, "review verdict=fail 但无 severity=blocker 的 issue，按规则归为 pass（保留原始 fail 与 raw 字节）")
	}
	return res, nil
}

// ValidateReviewWithRepair performs at most one same-session JSON repair request.
// Protocol errors only request a corrected JSON payload; code is never rewritten
// and business rework rounds are never consumed. A second failure needs human help.
func ValidateReviewWithRepair(ctx context.Context, raw []byte, sessionID string, repair func(ctx context.Context, sessionID, prompt string) ([]byte, error)) (*ReviewResult, error) {
	res, err := ValidateReview(raw)
	if err == nil {
		return res, nil
	}
	if repair == nil {
		needsHuman(&err)
		return &ReviewResult{Raw: append([]byte(nil), raw...), NormalizedVerdict: "fail", NeedsHuman: true}, err
	}
	prompt := fmt.Sprintf(
		"你上一条输出未通过 review.json 协议校验，错误为：%s。\n"+
			"请只重发符合 schema 的合法 JSON 原文（包含 verdict、summary、issues，issue 含 id/severity/file/line/ac/title/detail/suggestion），不要输出解释文字、不要修改任何代码文件。",
		err.Error(),
	)
	fixed, callErr := repair(ctx, sessionID, prompt)
	if callErr != nil {
		ve := &ValidationError{Field: "$", Kind: ErrorSchema, Msg: "协议纠错重发请求失败: " + callErr.Error(), NeedsHuman: true}
		return &ReviewResult{Raw: append([]byte(nil), raw...), NormalizedVerdict: "fail", NeedsHuman: true}, ve
	}
	res2, err2 := ValidateReview(fixed)
	if err2 != nil {
		needsHuman(&err2)
		return &ReviewResult{Raw: append([]byte(nil), fixed...), NormalizedVerdict: "fail", NeedsHuman: true}, err2
	}
	return res2, nil
}

func needsHuman(errp *error) {
	var ve *ValidationError
	if errors.As(*errp, &ve) {
		cp := *ve
		cp.NeedsHuman = true
		*errp = &cp
		return
	}
	*errp = &ValidationError{Field: "$", Kind: ErrorSchema, Msg: (*errp).Error(), NeedsHuman: true}
}

// ValidateVerdict checks per-AC verdict coverage, evidence and overall consistency.
func ValidateVerdict(raw []byte, knownACs []string) (*agent.Verdict, error) {
	m, err := decodeObject(raw, "$")
	if err != nil {
		needsHuman(&err)
		return nil, err
	}
	overallRaw, err := reqField(m, "overall", "")
	if err != nil {
		needsHuman(&err)
		return nil, err
	}
	overall, err := decodeString(overallRaw, "overall")
	if err != nil {
		needsHuman(&err)
		return nil, err
	}
	itemsRaw, err := reqField(m, "items", "")
	if err != nil {
		needsHuman(&err)
		return nil, err
	}
	elems, err := decodeArray(itemsRaw, "items")
	if err != nil {
		needsHuman(&err)
		return nil, err
	}
	if overall != "pass" && overall != "fail" {
		e := semanticErr("overall", "overall 只能是 pass 或 fail", true)
		return nil, e
	}

	known := map[string]bool{}
	for _, ac := range knownACs {
		known[ac] = true
	}
	seen := map[string]bool{}
	items := make([]agent.VerdictItem, 0, len(elems))
	allPass := true
	for i, el := range elems {
		prefix := fmt.Sprintf("items[%d]", i)
		im, err := decodeObject(el, prefix)
		if err != nil {
			needsHuman(&err)
			return nil, err
		}
		acR, err := reqField(im, "ac", prefix)
		if err != nil {
			needsHuman(&err)
			return nil, err
		}
		ac, err := decodeString(acR, prefix+".ac")
		if err != nil {
			needsHuman(&err)
			return nil, err
		}
		passR, err := reqField(im, "pass", prefix)
		if err != nil {
			needsHuman(&err)
			return nil, err
		}
		pass, err := decodeBool(passR, prefix+".pass")
		if err != nil {
			needsHuman(&err)
			return nil, err
		}
		evR, err := reqField(im, "evidence", prefix)
		if err != nil {
			needsHuman(&err)
			return nil, err
		}
		ev, err := decodeString(evR, prefix+".evidence")
		if err != nil {
			needsHuman(&err)
			return nil, err
		}
		if len(knownACs) > 0 && !known[ac] {
			return nil, semanticErr(prefix+".ac", fmt.Sprintf("未知 AC %q（不在 spec 已知 AC 列表中）", ac), true)
		}
		if seen[ac] {
			return nil, semanticErr(prefix+".ac", fmt.Sprintf("AC %q 的 verdict 条目重复", ac), true)
		}
		seen[ac] = true
		if strings.TrimSpace(ev) == "" {
			return nil, semanticErr(prefix+".evidence", fmt.Sprintf("AC %q 缺少证据，无证据不允许判定（包括 pass=true）", ac), true)
		}
		if !pass {
			allPass = false
		}
		items = append(items, agent.VerdictItem{AC: ac, Pass: pass, Evidence: ev})
	}
	for _, ac := range knownACs {
		if !seen[ac] {
			return nil, semanticErr("items", fmt.Sprintf("缺少 AC %q 的判定项（每个已知 AC 必须恰好一项）", ac), true)
		}
	}
	if len(knownACs) > 0 && len(items) != len(knownACs) {
		return nil, semanticErr("items", fmt.Sprintf("判定项数量 %d 与已知 AC 数 %d 不一致（存在额外或未知项）", len(items), len(knownACs)), true)
	}
	expectedOverall := "fail"
	if allPass {
		expectedOverall = "pass"
	}
	if overall != expectedOverall {
		return nil, semanticErr("overall", fmt.Sprintf("overall=%q 与条目结果不一致（按条目应为 %q）", overall, expectedOverall), true)
	}
	return &agent.Verdict{Items: items, Overall: overall}, nil
}

// IndexSpecACs indexes `### AC-n` headings under `## 验收标准` (until next ## heading).
// AC 编号后允许空白或常见分隔标点（中英文冒号、顿号/逗号/分号/句点、括号等），
// 兼容真实模型写出的「### AC-1：标题」；`AC-1.1`/`AC-1x` 等非 AC-n 边界不误收。
func IndexSpecACs(specMarkdown []byte) ([]ACSpan, error) {
	lines := strings.Split(string(specMarkdown), "\n")
	lineOffsets := make([]int, len(lines)+1)
	for i, l := range lines {
		lineOffsets[i+1] = lineOffsets[i] + len(l) + 1
	}
	lastByte := len(specMarkdown)
	if lineOffsets[len(lines)] > lastByte {
		lineOffsets[len(lines)] = lastByte
	}

	headingLevel := func(s string) int {
		t := strings.TrimSpace(s)
		n := 0
		for n < len(t) && t[n] == '#' {
			n++
		}
		if n > 0 && n < len(t) && (t[n] == ' ' || t[n] == '\t') {
			return n
		}
		return 0
	}

	inSection := false
	curID := ""
	curStart := -1
	var spans []ACSpan
	seen := map[string]bool{}

	emit := func(endLineExclusive int) {
		if curID == "" {
			return
		}
		// Trim trailing blank lines from EndLine, keep raw bytes exact.
		last := endLineExclusive
		for last > curStart+1 && strings.TrimSpace(lines[last-1]) == "" {
			last--
		}
		startByte := lineOffsets[curStart]
		endByte := min(lineOffsets[last], lastByte)
		if endByte < startByte {
			endByte = startByte
		}
		spans = append(spans, ACSpan{
			ID:        curID,
			Raw:       append([]byte(nil), specMarkdown[startByte:endByte]...),
			StartLine: curStart + 1,
			EndLine:   last,
		})
		curID = ""
		curStart = -1
	}

	for i, line := range lines {
		lvl := headingLevel(line)
		trimmed := strings.TrimSpace(line)
		if lvl == 2 {
			emit(i)
			inSection = (trimmed == "## 验收标准")
			continue
		}
		if !inSection {
			continue
		}
		if lvl == 3 {
			emit(i)
			id, ok := parseSpecACID(strings.TrimSpace(trimmed[3:]))
			if !ok {
				continue
			}
			if seen[id] {
				return nil, fmt.Errorf("spec.md 中验收标准 ID %q 重复", id)
			}
			seen[id] = true
			curID = id
			curStart = i
		}
	}
	emit(len(lines))
	return spans, nil
}

// parseSpecACID 从三级标题文本（已去掉 "###"）开头解析 AC-n 编号。
// 编号必须紧跟分隔符而不是字母/数字/连接符：避免把 "AC-1x"、"AC-1.1"、"AC-1-2"、"AC-1/2"
// 误认成 AC-1；同时兼容真实模型常见的 "AC-1：标题"、"AC-1: 标题"、"AC-1. 标题"、"AC-1、标题" 等。
func parseSpecACID(headingText string) (string, bool) {
	s := strings.TrimSpace(headingText)
	if !strings.HasPrefix(s, "AC-") {
		return "", false
	}
	rest := s[len("AC-"):]
	n := 0
	for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
		n++
	}
	if n == 0 {
		return "", false
	}
	id := "AC-" + rest[:n]
	if n == len(rest) {
		return id, true
	}
	next := rest[n]
	switch next {
	case '.':
		// "AC-1.1"/"AC-1.x"/"AC-1..2" 是更细编号/版本或非正常分隔，不是 AC-1 标题分隔；
		// 点号后可接空白、中文字符或结尾（允许 "AC-1. 标题"/"AC-1.标题"），但不能接 ASCII 续写字符。
		if n+1 < len(rest) {
			c := rest[n+1]
			if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '.' || c == '/' || c == '-' {
				return "", false
			}
		}
		return id, true
	case '-', '_', '/':
		return "", false
	}
	r, _ := utf8.DecodeRuneInString(rest[n:])
	if unicode.IsSpace(r) {
		return id, true
	}
	for _, sep := range []string{"：", ":", "、", "，", ",", "；", ";", "。", "（", "("} {
		if strings.HasPrefix(rest[n:], sep) {
			return id, true
		}
	}
	return "", false
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)Authorization\s*:\s*(Bearer|Basic|Token)?\s*\S+`),
	regexp.MustCompile(`\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`(?i)(api[_-]?key|access[_-]?token|secret[_-]?key)\s*[=:]\s*\S{6,}`),
	regexp.MustCompile(`(?i)\btoken\s*[=:]\s*[A-Za-z0-9._-]{10,}`),
}

// ValidateReport validates a coder report and rejects secrets in stderr summaries.
func ValidateReport(raw []byte, expectedWP string) (*agent.Report, error) {
	m, err := decodeObject(raw, "$")
	if err != nil {
		return nil, err
	}
	wpRaw, err := reqField(m, "workPackage", "")
	if err != nil {
		return nil, err
	}
	wp, err := decodeString(wpRaw, "workPackage")
	if err != nil {
		return nil, err
	}
	sumRaw, err := reqField(m, "summary", "")
	if err != nil {
		return nil, err
	}
	summary, err := decodeString(sumRaw, "summary")
	if err != nil {
		return nil, err
	}
	chRaw, err := reqField(m, "changes", "")
	if err != nil {
		return nil, err
	}
	changes, err := decodeStringArray(chRaw, "changes")
	if err != nil {
		return nil, err
	}
	stderr := ""
	if sr, ok := m["stderrSummary"]; ok {
		stderr, err = decodeString(sr, "stderrSummary")
		if err != nil {
			return nil, err
		}
	}
	var verification []string
	if vr, ok := m["verification"]; ok {
		verification, err = decodeStringArray(vr, "verification")
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(wp) == "" {
		return nil, semanticErr("workPackage", "workPackage 不能为空", true)
	}
	if expectedWP != "" && wp != expectedWP {
		return nil, semanticErr("workPackage", fmt.Sprintf("report workPackage=%q 与期望 %q 不一致", wp, expectedWP), true)
	}
	if strings.TrimSpace(summary) == "" {
		return nil, semanticErr("summary", "summary 不能为空", true)
	}
	for i, c := range changes {
		if !validChangePath(c) {
			return nil, semanticErr(fmt.Sprintf("changes[%d]", i), fmt.Sprintf("changes 项 %q 不是合法的仓库相对路径", c), true)
		}
	}
	for _, pat := range secretPatterns {
		if m := pat.FindString(stderr); m != "" {
			return nil, semanticErr("stderrSummary", "失败 stderr 摘要疑似包含密钥/认证信息，请先脱敏后重报（命中 secret pattern）", true)
		}
	}
	return &agent.Report{
		WorkPackage: wp, Summary: summary, Changes: changes,
		StderrSummary: stderr, Verification: verification,
	}, nil
}

func validChangePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
		return false
	}
	if len(p) >= 2 && p[1] == ':' {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// FormatIssueRef renders a display-only reference `member~issueID`. Never parse it
// back into a Member: internal map keys use IssueKey{Member, Issue}.
func FormatIssueRef(r agent.IssueRef) string {
	return string(r.Member) + "~" + r.IssueID
}

// BuildReworkPrompt builds a resume prompt listing scoped issue references in order.
func BuildReworkPrompt(pkgID string, issues []ScopedIssue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "工作包 %s 的提交被审查打回，请在原会话中逐条处理以下问题（不要重写已完成且未指摘的部分，不要 force push）：\n", pkgID)
	for i, sc := range issues {
		fmt.Fprintf(&b, "%d. [%s] (%s, %s:%d, %s) %s\n   建议：%s\n   请明确回应「已修」（附对应改动说明）或「不修」（附理由）。\n",
			i+1, FormatIssueRef(agent.IssueRef{Member: sc.Member, IssueID: sc.Issue.ID}),
			sc.Issue.Severity, sc.Issue.File, sc.Issue.Line, sc.Issue.AC,
			sc.Issue.Title, sc.Issue.Suggestion)
	}
	b.WriteString("处理完成后再次提交到当前分支（commit message 带工作包 id），并更新 outbox/report.md。\n")
	return b.String()
}
