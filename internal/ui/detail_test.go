package ui

import (
	"strings"
	"testing"
)

func findActionButton(btns []ActionButton, id string) (ActionButton, bool) {
	for _, b := range btns {
		if b.ID == id || b.ActionID == id || b.Kind == id {
			return b, true
		}
	}
	return ActionButton{}, false
}

func TestActionButtonNeedsLiveEngineClaimsAndCapability(t *testing.T) {
	running := DetailLiveState{
		RunID: "run-1", MemberID: "m1", StepID: "s1", StepMemberID: "m1",
		Status: "running", PromptStored: true,
	}
	allClaims := DetailClaims{
		AllowViewPrompt: true, AllowCancel: true, AllowRetry: true, AllowRework: true,
	}

	btns := AvailableDetailActions(running, allClaims)
	copyBtn, ok := findActionButton(btns, DetailActionCopyPrompt)
	if !ok || copyBtn.Disabled {
		t.Fatalf("有持久化 prompt 且有权限时「复制 prompt」应可用: %+v found=%v", copyBtn, ok)
	}
	cancelBtn, ok := findActionButton(btns, DetailActionCancel)
	if !ok || cancelBtn.Disabled {
		t.Fatalf("运行中的 step 取消按钮应可用: %+v", cancelBtn)
	}
	retryBtn, ok := findActionButton(btns, DetailActionRetry)
	if !ok || !retryBtn.Disabled || !strings.Contains(retryBtn.Reason, "停止未证实") {
		t.Fatalf("运行中（停止未证实）重试必须禁用且说明「停止未证实」: %+v", retryBtn)
	}
	reworkBtn, ok := findActionButton(btns, DetailActionRework)
	if !ok || !reworkBtn.Disabled || !strings.Contains(reworkBtn.Reason, "停止未证实") {
		t.Fatalf("运行中打回必须禁用并写明停止未证实: %+v", reworkBtn)
	}
	for _, b := range btns {
		if b.ID == "pause" || b.Kind == "pause" || b.ActionID == "pause" || b.Label == "暂停" {
			t.Fatalf("无暂停能力时绝不能出现「暂停」按钮: %+v", b)
		}
	}

	// 已证实停止后，具备权限时重试/打回可用；完成后的取消按钮禁用。
	stopped := running
	stopped.Status = "cancelled"
	stopped.ProcessTreeReaped = true
	stopped.ClosedOutputs = true
	stopped.ToolsStopped = true
	stopped.EffectsStopped = true
	stoppedBtns := AvailableDetailActions(stopped, allClaims)
	if b, _ := findActionButton(stoppedBtns, DetailActionRetry); b.Disabled {
		t.Fatalf("已证实停止且有权限时重试应可用: %+v", b)
	}
	if b, _ := findActionButton(stoppedBtns, DetailActionRework); b.Disabled {
		t.Fatalf("已证实停止且有权限时打回应可用: %+v", b)
	}
	if b, _ := findActionButton(stoppedBtns, DetailActionCancel); !b.Disabled || b.Reason == "" {
		t.Fatalf("非运行中 step 取消按钮应禁用并给出原因: %+v", b)
	}

	// 工具/副作用 Unknown 时即使 ProcessTreeReaped=true 也禁用重试/打回。
	unknownTools := stopped
	unknownTools.ToolsStopped = false
	unknownTools.ToolsUnknown = true
	unknownTools.UnknownTools = []string{"bash-daemon"}
	unkBtns := AvailableDetailActions(unknownTools, allClaims)
	if b, _ := findActionButton(unkBtns, DetailActionRetry); !b.Disabled || !strings.Contains(b.Reason, "停止未证实") {
		t.Fatalf("存在工具 Unknown 时重试必须禁用并注明停止未证实: %+v", b)
	}
	// ProcessTreeReaped=false 时同样禁用。
	notReaped := stopped
	notReaped.ProcessTreeReaped = false
	nrBtns := AvailableDetailActions(notReaped, allClaims)
	if b, _ := findActionButton(nrBtns, DetailActionRework); !b.Disabled || !strings.Contains(b.Reason, "停止未证实") {
		t.Fatalf("ProcessTreeReaped=false 时打回必须禁用: %+v", b)
	}

	// 每次调用按最新 claims 重算：权限撤销立即禁用，不缓存旧的 true。
	revoked := allClaims
	revoked.AllowRetry = false
	revoked.AllowViewPrompt = false
	revBtns := AvailableDetailActions(stopped, revoked)
	if b, _ := findActionButton(revBtns, DetailActionRetry); !b.Disabled || b.Reason == "" {
		t.Fatalf("权限撤销后重试仍可用: %+v", b)
	}
	if b, _ := findActionButton(revBtns, DetailActionCopyPrompt); !b.Disabled {
		t.Fatalf("权限撤销后复制 prompt 仍可用: %+v", b)
	}
	noPrompt := stopped
	noPrompt.PromptStored = false
	if b, _ := findActionButton(AvailableDetailActions(noPrompt, allClaims), DetailActionCopyPrompt); !b.Disabled {
		t.Fatal("无已存 prompt 引用时复制 prompt 必须禁用")
	}

	// 点击按钮只产生发向 Engine 的命令，不直接改 live 状态；禁用按钮不可发命令。
	liveCopy := running
	cmd, err := BuildDetailCommand(cancelBtn, "run-1", "m1", "s1")
	if err != nil {
		t.Fatalf("可用按钮生成命令失败: %v", err)
	}
	if cmd.RunID != "run-1" || cmd.MemberID != "m1" || cmd.StepID != "s1" || (cmd.ActionID != DetailActionCancel && cmd.Kind != "cancel") {
		t.Fatalf("命令未携带目标与动作标识: %+v", cmd)
	}
	if liveCopy.Status != running.Status || liveCopy.ProcessTreeReaped != running.ProcessTreeReaped {
		t.Fatal("点击取消按钮不得直接修改本地状态为已停止")
	}
	if _, err := BuildDetailCommand(retryBtn, "run-1", "m1", "s1"); err == nil {
		t.Fatal("禁用按钮不应生成可执行命令")
	}
}

func TestStoppedStateNeedsEvidenceAndAbandonedStillWarns(t *testing.T) {
	// 只有进程回收与输出关闭，没有工具/副作用闭合证据：不算已停止。
	partial := DetailLiveState{
		RunID: "run-1", MemberID: "m1", StepID: "s1",
		Status: "cancelling", CancelRequested: true,
		ProcessTreeReaped: true, ClosedOutputs: true,
		ToolsStopped: false, EffectsStopped: false, ToolsUnknown: true,
	}
	st := EvaluateDetailStop(partial)
	if st.Stopped || st.SafeCancelled {
		t.Fatalf("进程回收/输出关闭不等于已安全取消: %+v", st)
	}
	if st.Severity == "ok" || strings.Contains(st.Label, "已安全取消") {
		t.Fatalf("停止未证实不得显示绿色成功或「已安全取消」: %+v", st)
	}

	// 证据齐全才算已停止。
	full := partial
	full.ToolsStopped = true
	full.EffectsStopped = true
	full.ToolsUnknown = false
	full.UnknownTools = nil
	full.UnknownEffects = nil
	full.UnknownScopes = nil
	if s := EvaluateDetailStop(full); !s.Stopped {
		t.Fatalf("全部证据齐全应判定已停止: %+v", s)
	}

	// Abandoned：用户放弃等待不是取消成功，必须显示警告横幅且冲突写仍阻断。
	abandoned := partial
	abandoned.Abandoned = true
	abandoned.WriteBlocked = true
	abandoned.AbandonedWarning = "用户放弃等待：原写域阻断保留"
	abSt := EvaluateDetailStop(abandoned)
	if abSt.Stopped || abSt.SafeCancelled || strings.Contains(abSt.Label, "已安全取消") {
		t.Fatalf("Abandoned 绝不能显示为已安全取消/已停止: %+v", abSt)
	}
	if abSt.WarningBanner == "" || !strings.Contains(abSt.WarningBanner, "放弃") {
		t.Fatalf("Abandoned 必须显示放弃等待警告横幅: %+v", abSt)
	}
	if !abSt.ConflictBlocked {
		t.Fatalf("Abandoned 且写域未闭合时冲突写必须保持阻断提示: %+v", abSt)
	}
}

func TestNarrowWindowDetailIsUsablePageNotHiddenControl(t *testing.T) {
	live := DetailLiveState{
		RunID: "run-7", MemberID: "m9", StepID: "s3", StepMemberID: "m9",
		Status: "running", PromptStored: true,
	}
	claims := DetailClaims{AllowViewPrompt: true, AllowCancel: true, AllowRetry: true, AllowRework: true}

	narrow := OpenDetailNav(NarrowWidthThreshold-1, "run-7", "m9", "s3", live, claims)
	if narrow.Mode != "page" {
		t.Fatalf("窄窗必须以整页 page 展示详情，实际 Mode=%s", narrow.Mode)
	}
	if narrow.Page.Hidden || narrow.Page.RunID != "run-7" || narrow.Page.MemberID != "m9" || narrow.Page.StepID != "s3" {
		t.Fatalf("窄窗详情页不应隐藏或丢失目标信息: %+v", narrow.Page)
	}
	if len(narrow.Page.Actions) == 0 || len(narrow.Page.FilterOptions) == 0 {
		t.Fatalf("窄窗详情页必须保留完整动作按钮与过滤控件: %+v", narrow.Page)
	}
	if narrow.BackAction.Kind == "" {
		t.Fatalf("窄窗详情页必须提供返回群聊导航动作")
	}

	wide := OpenDetailNav(NarrowWidthThreshold+400, "run-7", "m9", "s3", live, claims)
	if wide.Mode != "drawer" {
		t.Fatalf("宽窗应以右侧抽屉 drawer 展示详情，实际 Mode=%s", wide.Mode)
	}
	if wide.Page.Hidden || len(wide.Page.Actions) != len(narrow.Page.Actions) {
		t.Fatalf("宽窗与窄窗详情功能应一致且不隐藏: wide=%d narrow=%d", len(wide.Page.Actions), len(narrow.Page.Actions))
	}

	// 稳定路由键：同 (runID, memberID, stepID) 同键，不同 step 不同键。
	k1 := DetailRouteKey("run-7", "m9", "s3")
	k2 := DetailRouteKey("run-7", "m9", "s3")
	k3 := DetailRouteKey("run-7", "m9", "s4")
	if k1 == "" || k1 != k2 || k1 == k3 {
		t.Fatalf("详情路由键不稳定或未区分 step: %q %q %q", k1, k2, k3)
	}
	if narrow.Route.Key != k1 {
		t.Fatalf("导航路由键与 DetailRouteKey 不一致: %q vs %q", narrow.Route.Key, k1)
	}

	// 返回群聊回到原 run。
	back := narrow.HandleAction(narrow.BackAction)
	if back.InDetail || back.ChatRunID != "run-7" {
		t.Fatalf("返回群聊未回到原 run 会话: %+v", back)
	}
}
