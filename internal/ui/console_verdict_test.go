package ui

import (
	"strings"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// consoleVerdictProjection 构造带真实终验/主分支合回字段的 engine 形态投影（p7UIProjection 夹具 + 活动 run）。
func consoleVerdictProjection(overall, digest, reason string) Projection {
	p := p7UIProjection(true)
	p.Sessions[0].Run = &RunProjection{
		RunID: "run-verdict", Status: "completed",
		FinalVerdictRequested: true,
		FinalVerdictMember:    "analyst.dsh",
		FinalVerdictACs:       []string{"AC-1", "AC-2", "AC-3", "AC-4", "AC-5", "AC-6", "AC-7"},
		FinalVerdictStepID:    "step-final-verdict-ws-1-run-1",
		FinalVerdictOverall:   overall,
		FinalVerdictReason:    reason,
		FinalVerdictDigest:    digest,
		MainMergeStatus:       "merged",
		MainMergeSHA:          "316ff2a21db7a38916b640d992f18f142985e318",
	}
	return p
}

// consoleVerdictVisible 用 AccessAll 裁剪后 Bounds 证明终验数据面文字真实可见（不是只存在布局）。
func consoleVerdictVisible(t *testing.T, tt *myui.Tester, text string) {
	t.Helper()
	for _, a := range tt.AccessAll() {
		hay := a.Name + "\n" + a.Value + "\n" + a.Description + "\n" + a.Placeholder
		if strings.Contains(hay, text) && a.Bounds.W > 0 && a.Bounds.H > 0 {
			return
		}
	}
	t.Fatalf("终验数据面缺少真实可见文本 %q；texts=%v", text, tt.Texts())
}

// TestConsoleVerdictStageAndTagDeriveFromRealFields 固化阶段条/标签只读派生：
// 无字段→未提供；requested 未产出→待终验/进行中；pass 仅 Overall 真为 pass；fail/原因/未知值不冒充通过。
func TestConsoleVerdictStageAndTagDeriveFromRealFields(t *testing.T) {
	base := M3View{FinalVerdictRequested: true, FinalVerdictACs: []string{" AC-1 ", "", "AC-2", "  ", " AC-1 "}}
	if got := m3ConsoleVerdictACs(base.FinalVerdictACs); len(got) != 3 || got[0] != "AC-1" || got[1] != "AC-2" || got[2] != "AC-1" {
		t.Fatalf("AC 名单只应 trim/跳过空白并保序保留：%v", got)
	}
	if m3ConsoleVerdictFieldPresent(M3View{}) || m3ConsoleHasVerdictData(M3View{}) {
		t.Fatal("零值 M3View 不应被当作终验数据")
	}
	if d, st := m3ConsoleVerdictStage(M3View{}); d != "未提供" || st != consoleStageWait {
		t.Fatalf("无终验字段必须保持未提供/wait：%q %v", d, st)
	}
	if lbl, _ := m3ConsoleVerdictTag(M3View{}); lbl != "未提供" {
		t.Fatalf("无字段标签应为未提供：%q", lbl)
	}

	// 仅 main merge 字段不算终验数据，终验阶段仍必须“未提供”。
	mainOnly := M3View{MainMergeStatus: "merged", MainMergeSHA: "abc"}
	if !m3ConsoleMainMergePresent(mainOnly) || !m3ConsoleHasVerdictData(mainOnly) {
		t.Fatal("main merge 字段应被识别为数据面内容")
	}
	if d, st := m3ConsoleVerdictStage(mainOnly); d != "未提供" || st != consoleStageWait {
		t.Fatalf("仅 main merge 不得伪造终验阶段：%q %v", d, st)
	}

	cases := []struct {
		name       string
		v          M3View
		wantDetail string
		wantState  consoleStageState
		wantTag    string
	}{
		{"requested pending no step", M3View{FinalVerdictRequested: true}, "待终验", consoleStageWait, "待终验"},
		{"requested step running", M3View{FinalVerdictRequested: true, FinalVerdictStepID: "step-final", Running: true}, "终验中", consoleStageActive, "终验中"},
		{"requested step no longer running", M3View{FinalVerdictRequested: true, FinalVerdictStepID: "step-final"}, "待终验", consoleStageWait, "待终验"},
		{"pass with AC count", M3View{FinalVerdictRequested: true, FinalVerdictOverall: "pass", FinalVerdictACs: []string{"AC-1", " AC-2 ", ""}}, "2 条 AC 全部通过", consoleStageDone, "通过"},
		{"pass without AC list", M3View{FinalVerdictRequested: true, FinalVerdictOverall: "pass"}, "全部通过", consoleStageDone, "通过"},
		{"fail", M3View{FinalVerdictRequested: true, FinalVerdictOverall: "fail", FinalVerdictACs: []string{"AC-1"}}, "未通过", consoleStageError, "未通过"},
		{"reason without overall", M3View{FinalVerdictRequested: true, FinalVerdictReason: "invalid verdict"}, "需人工处理", consoleStageWarning, "需人工处理"},
		{"unknown overall", M3View{FinalVerdictRequested: true, FinalVerdictOverall: "weird"}, "状态异常", consoleStageWarning, "状态异常"},
		{"pass without requested inconsistent", M3View{FinalVerdictOverall: "pass"}, "状态异常", consoleStageWarning, "状态异常"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, st := m3ConsoleVerdictStage(tc.v)
			if d != tc.wantDetail || st != tc.wantState {
				t.Fatalf("stage = %q/%v, want %q/%v", d, st, tc.wantDetail, tc.wantState)
			}
			if lbl, _ := m3ConsoleVerdictTag(tc.v); lbl != tc.wantTag {
				t.Fatalf("tag = %q, want %q", lbl, tc.wantTag)
			}
		})
	}

	for _, tc := range []struct {
		status string
		want   string
	}{
		{"merged", "已合并"}, {"refused", "已拒绝"}, {"needs-human", "需人工处理"},
		{"", "状态未提供"}, {"unknown-status", "unknown-status"},
	} {
		if lbl, _ := m3ConsoleMainMergeTag(M3View{MainMergeStatus: tc.status}); lbl != tc.want {
			t.Errorf("main merge tag(%q) = %q, want %q", tc.status, lbl, tc.want)
		}
	}
}

// TestConsoleVerdictChatSignatureTracksData 固化终验/主分支 10 字段与 Running 任一变化都会改变
// 聊天面板 DynamicOn 签名，保证停在终验页时真实字段或运行态更新能触发重绘，不被缓存旧页。
func TestConsoleVerdictChatSignatureTracksData(t *testing.T) {
	base := M3View{
		Width: 1584, Running: true,
		FinalVerdictRequested: true, FinalVerdictMember: "analyst.dsh",
		FinalVerdictACs: []string{"AC-1"}, FinalVerdictStepID: "step-final-verdict-ws-1-run-1",
		FinalVerdictOverall: "pass", FinalVerdictReason: "reason-1", FinalVerdictDigest: "digest-1",
		MainMergeStatus: "merged", MainMergeSHA: "sha-1", MainMergeReason: "reason-merge",
	}
	baseSig := m3ChatPanelSignature(base)
	for _, tc := range []struct {
		name   string
		mutate func(*M3View)
	}{
		{"FinalVerdictRequested", func(v *M3View) { v.FinalVerdictRequested = false }},
		{"FinalVerdictMember", func(v *M3View) { v.FinalVerdictMember = "coder.dsh" }},
		{"FinalVerdictACs", func(v *M3View) { v.FinalVerdictACs = []string{"AC-2"} }},
		{"FinalVerdictStepID", func(v *M3View) { v.FinalVerdictStepID = "step-other" }},
		{"FinalVerdictOverall", func(v *M3View) { v.FinalVerdictOverall = "fail" }},
		{"FinalVerdictReason", func(v *M3View) { v.FinalVerdictReason = "" }},
		{"FinalVerdictDigest", func(v *M3View) { v.FinalVerdictDigest = "digest-2" }},
		{"MainMergeStatus", func(v *M3View) { v.MainMergeStatus = "refused" }},
		{"MainMergeSHA", func(v *M3View) { v.MainMergeSHA = "sha-2" }},
		{"MainMergeReason", func(v *M3View) { v.MainMergeReason = "" }},
		{"Running", func(v *M3View) { v.Running = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := base
			changed.FinalVerdictACs = append([]string(nil), base.FinalVerdictACs...)
			tc.mutate(&changed)
			if m3ChatPanelSignature(changed) == baseSig {
				t.Fatalf("%s 变化必须改变 m3ChatPanelSignature", tc.name)
			}
		})
	}
}

// TestConsoleVerdictControllerViewCopiesAndClearsFields 固化 M3Controller.View 从活动会话 RunProjection
// 复制终验/主分支字段（AC 深拷贝），无活动 run 时归零，不沿用旧 run 数据。
func TestConsoleVerdictControllerViewCopiesAndClearsFields(t *testing.T) {
	eng := &m3StubEngine{proj: consoleVerdictProjection("pass", "digest-v", "")}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	v := c.View()
	if !v.FinalVerdictRequested || v.FinalVerdictOverall != "pass" || v.FinalVerdictDigest != "digest-v" ||
		v.FinalVerdictMember != "analyst.dsh" || v.FinalVerdictStepID != "step-final-verdict-ws-1-run-1" ||
		len(v.FinalVerdictACs) != 7 || v.MainMergeStatus != "merged" || v.MainMergeSHA == "" {
		t.Fatalf("M3View 应复制活动 RunProjection 的终验/主分支字段：%+v", v)
	}
	eng.proj.Sessions[0].Run.FinalVerdictACs[0] = "MUTATED"
	if v.FinalVerdictACs[0] != "AC-1" {
		t.Fatalf("M3View AC 名单应为独立拷贝，不能被投影后续修改污染：%v", v.FinalVerdictACs)
	}
	eng.proj.Sessions[0].Run = nil
	v2 := c.View()
	if v2.FinalVerdictRequested || v2.FinalVerdictOverall != "" || v2.FinalVerdictDigest != "" ||
		v2.FinalVerdictACs != nil || v2.MainMergeStatus != "" || v2.MainMergeSHA != "" || v2.MainMergeReason != "" {
		t.Fatalf("无活动 run 时终验/主分支字段必须归零，不沿用旧 run：%+v", v2)
	}
}

// TestConsoleVerdictTabShowsRealAcceptanceData：1584×1067 Tester 下切到终验页，展示真实 FinalVerdict*/
// MainMerge* 数据面（阶段条+总体结论+AC 名单+终验成员/步骤+digest+主分支合并/SHA），且全部用裁剪 Bounds
// 证明真实可见；不显示空态/不伪造旧卡片/不发送任何命令。
func TestConsoleVerdictTabShowsRealAcceptanceData(t *testing.T) {
	const digest = "2d21ae84591b0f2bb3f96907aea88222ae74589ce019a4592fc4ef87804525e2"
	const sha = "316ff2a21db7a38916b640d992f18f142985e318"
	eng := &m3StubEngine{proj: consoleVerdictProjection("pass", digest, "")}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if !tt.HasText("7 条 AC 全部通过") {
		t.Fatalf("阶段条应按真实 7 条 AC+pass 显示全部通过；texts=%v", tt.Texts())
	}
	if err := tt.Click("终验"); err != nil {
		t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{
		"终验与验收", "自动终验", "通过", "终验成员：analyst.dsh",
		"总体结论：通过（7 条 AC 全部通过）",
		"AC：AC-1、AC-2、AC-3、AC-4、AC-5、AC-6、AC-7",
		"终验步骤：step-final-verdict-ws-1-run-1",
		"Verdict 摘要（SHA256）：" + digest,
		"主分支合并", "已合并", "main 合并提交：" + sha,
	} {
		if !tt.HasText(want) {
			t.Fatalf("终验数据面缺少 %q；texts=%v", want, tt.Texts())
		}
		consoleVerdictVisible(t, tt, want)
	}
	if tt.HasText("尚无终验结论") {
		t.Fatalf("有真实终验数据时不应再显示空态；texts=%v", tt.Texts())
	}
	if tt.HasText("主分支合并原因：") || tt.HasText("终验原因：") {
		t.Fatalf("无原因时不应渲染原因行；texts=%v", tt.Texts())
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("终验页展示不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleVerdictTabHonestPendingUpdatesToPass：终验页打开 pending（requested、无 Overall），显示待终验；
// 同一页签内真实字段随后更新为 pass+merged，经周期 rev 刷新后自动重绘为通过/已合并（依赖签名包含新字段）。
func TestConsoleVerdictTabHonestPendingUpdatesToPass(t *testing.T) {
	p := consoleVerdictProjection("", "", "")
	// pending：run 仍在运行、终验步尚未建立（StepID 空），不应已有主分支合回结果。
	// 后续终验完成/main 合回时才出现 step/pass/digest/merged/SHA。
	rp := p.Sessions[0].Run
	rp.Status = "running"
	rp.FinalVerdictStepID = ""
	rp.MainMergeStatus = ""
	rp.MainMergeSHA = ""
	eng := &m3StubEngine{proj: p}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1584)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click("终验"); err != nil {
		t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"终验与验收", "待终验", "总体结论：待终验", "AC：AC-1、AC-2、AC-3、AC-4、AC-5、AC-6、AC-7"} {
		if !tt.HasText(want) {
			t.Fatalf("pending 状态缺少 %q；texts=%v", want, tt.Texts())
		}
		consoleVerdictVisible(t, tt, want)
	}
	for _, unwanted := range []string{"总体结论：通过", "已合并", "尚无终验结论", "Verdict 摘要（SHA256）："} {
		if tt.HasText(unwanted) {
			t.Fatalf("pending 状态不得显示 %q；texts=%v", unwanted, tt.Texts())
		}
	}
	// 真实字段随后更新（模拟终验完成 + main=auto 合回），周期 rev 应让同页签重绘。
	rp = eng.proj.Sessions[0].Run
	rp.Status = "completed"
	rp.FinalVerdictStepID = "step-final-verdict-ws-1-run-1"
	rp.FinalVerdictOverall = "pass"
	rp.FinalVerdictDigest = "digest-updated"
	rp.MainMergeStatus = "merged"
	rp.MainMergeSHA = "sha-updated"
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	for _, want := range []string{"总体结论：通过（7 条 AC 全部通过）", "Verdict 摘要（SHA256）：digest-updated", "已合并", "main 合并提交：sha-updated"} {
		if !tt.HasText(want) {
			t.Fatalf("rev 刷新后终验页未更新 %q；texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("总体结论：待终验") {
		t.Fatalf("终验更新后不应残留待终验文案；texts=%v", tt.Texts())
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("终验页刷新不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleVerdictTabFailAndRefusedAreHonest：终验未通过/主分支拒绝或需人工时，展示真实失败标签/原因/
// 未合回状态，不显示通过/已合并/空态；无 SHA 时不渲染伪造提交。
func TestConsoleVerdictTabFailAndRefusedAreHonest(t *testing.T) {
	p := consoleVerdictProjection("fail", "digest-fail", "verdict.json overall=fail")
	p.Sessions[0].Run.MainMergeStatus = "needs-human"
	p.Sessions[0].Run.MainMergeSHA = ""
	p.Sessions[0].Run.MainMergeReason = "main worktree dirty"
	eng := &m3StubEngine{proj: p}
	c := NewM3Controller(eng)
	c.SetWindowWidth(1024)
	tt := myui.NewTester(func() {
		applyConsoleTheme()
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
	}, 1024, 768)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click("终验"); err != nil {
		t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
	}
	tt.Frame()
	for _, want := range []string{"未通过", "总体结论：未通过", "终验原因：verdict.json overall=fail", "主分支合并", "需人工处理", "主分支合并原因：main worktree dirty"} {
		if !tt.HasText(want) {
			t.Fatalf("失败终验页缺少 %q；texts=%v", want, tt.Texts())
		}
		consoleVerdictVisible(t, tt, want)
	}
	for _, unwanted := range []string{"总体结论：通过", "已合并", "main 合并提交：", "尚无终验结论"} {
		if tt.HasText(unwanted) {
			t.Fatalf("失败终验页不得显示 %q；texts=%v", unwanted, tt.Texts())
		}
	}
	if len(eng.commands()) != 0 {
		t.Fatalf("终验失败页展示不得发送 Engine 命令：%+v", eng.commands())
	}
}

// TestConsoleVerdictUnfinishedRunIsNotPending 固化 reviewer-r115 I-1：终验步已失败/中断/取消时 Engine 只置
// run needs-human/步骤失败，不写 FinalVerdictReason；此时 Overall/Reason 都空但绝不能显示“待终验”，
// 必须显示需人工处理并展示真实运行原因（只称“运行原因”，不冒充终验原因）；运行 completed 却无终验结论按状态异常。
func TestConsoleVerdictUnfinishedRunIsNotPending(t *testing.T) {
	cases := []struct {
		name          string
		status        string
		errText       string
		clearStep     bool
		wantDetail    string
		wantSummary   string
		wantRunReason bool
	}{
		{"needs-human after final verdict step", "needs-human", "步骤执行失败: runner exited", false,
			"需人工处理", "总体结论：需人工处理（终验未产出）", true},
		{"failed", "failed", "runner failed", false,
			"需人工处理", "总体结论：需人工处理（终验未产出）", true},
		{"cancelled", "cancelled", "cancel settled", false,
			"需人工处理", "总体结论：需人工处理（终验未产出）", true},
		{"interrupted", "interrupted", "session expired", false,
			"需人工处理", "总体结论：需人工处理（终验未产出）", true},
		{"needs-human before final verdict step", "needs-human", "plan dispatch failed", true,
			"需人工处理", "总体结论：需人工处理（终验未产出）", true},
		{"completed without verdict is anomalous", "completed", "", false,
			"状态异常", "总体结论：状态异常（运行已结束但无终验结论）", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := consoleVerdictProjection("", "", "")
			rp := p.Sessions[0].Run
			rp.Status = tc.status
			rp.Err = tc.errText
			rp.FinalVerdictDigest = ""
			rp.MainMergeStatus = ""
			rp.MainMergeSHA = ""
			if tc.clearStep {
				rp.FinalVerdictStepID = ""
			}
			eng := &m3StubEngine{proj: p}
			c := NewM3Controller(eng)
			// interrupted 会额外显示既有“停止未证实”警示条，1024×768 首屏会把运行原因挤到折叠下；
			// 用 1584×1067 断言未完成终验页全部关键文案在当前视口真实可见（窄窗仍需正常手滚）。
			c.SetWindowWidth(1584)
			v := c.View()
			if detail, state := m3ConsoleVerdictStage(v); detail != tc.wantDetail || state != consoleStageWarning {
				t.Fatalf("终验阶段 = %q/%v, want %q/warning", detail, state, tc.wantDetail)
			}
			if tag, _ := m3ConsoleVerdictTag(v); tag != tc.wantDetail {
				t.Fatalf("终验标签 = %q, want %q", tag, tc.wantDetail)
			}
			tt := myui.NewTester(func() {
				applyConsoleTheme()
				renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), nil)
			}, 1584, 1067)
			defer tt.Close()
			tt.Frame()
			if err := tt.Click("终验"); err != nil {
				t.Fatalf("点击终验页签失败：%v；texts=%v", err, tt.Texts())
			}
			tt.Frame()
			for _, want := range []string{"终验与验收", "自动终验", tc.wantDetail, tc.wantSummary, "AC：AC-1、AC-2、AC-3、AC-4、AC-5、AC-6、AC-7"} {
				if !tt.HasText(want) {
					t.Fatalf("未完成终验页缺少 %q；texts=%v", want, tt.Texts())
				}
				consoleVerdictVisible(t, tt, want)
			}
			if tc.wantRunReason {
				want := "运行原因：" + tc.errText
				if !tt.HasText(want) {
					t.Fatalf("未完成终验页缺少真实运行原因 %q；texts=%v", want, tt.Texts())
				}
				consoleVerdictVisible(t, tt, want)
			} else if tt.HasText("运行原因：") {
				t.Fatalf("无运行原因时不应渲染运行原因行；texts=%v", tt.Texts())
			}
			for _, unwanted := range []string{"待终验", "终验进行中", "总体结论：通过", "全部通过", "尚无终验结论"} {
				if tt.HasText(unwanted) {
					t.Fatalf("未完成终验页不得显示 %q；texts=%v", unwanted, tt.Texts())
				}
			}
			if tt.HasText("终验原因：") {
				t.Fatalf("Engine 未写 FinalVerdictReason 时不得伪造终验原因；texts=%v", tt.Texts())
			}
			if len(eng.commands()) != 0 {
				t.Fatalf("未完成终验页展示不得发送 Engine 命令：%+v", eng.commands())
			}
		})
	}
}
