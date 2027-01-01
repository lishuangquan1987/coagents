package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

// m3ConsoleVerdictACs 清洗 AC 名单：仅去掉空/空白项，不改写/不排序/不猜测缺失 AC。
func m3ConsoleVerdictACs(acs []string) []string {
	out := make([]string, 0, len(acs))
	for _, ac := range acs {
		if s := strings.TrimSpace(ac); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// m3ConsoleVerdictFieldPresent 判断 M3View 是否带有真实终验数据（含 requested 但尚未产出）。
// 必须由 Engine/workbench 映射字段驱动；旧夹具/LocalEngine 零值保持“未提供”，不拿 review 卡冒充终验。
func m3ConsoleVerdictFieldPresent(v M3View) bool {
	return v.FinalVerdictRequested || strings.TrimSpace(v.FinalVerdictMember) != "" ||
		len(m3ConsoleVerdictACs(v.FinalVerdictACs)) > 0 || strings.TrimSpace(v.FinalVerdictStepID) != "" ||
		strings.TrimSpace(v.FinalVerdictOverall) != "" || strings.TrimSpace(v.FinalVerdictReason) != "" ||
		strings.TrimSpace(v.FinalVerdictDigest) != "" || len(v.FinalVerdictItems) > 0
}

// m3ConsoleMainMergePresent 判断是否带有主分支合回结果字段；main=manual/未尝试/旧夹具时为零值→不渲染。
func m3ConsoleMainMergePresent(v M3View) bool {
	return strings.TrimSpace(v.MainMergeStatus) != "" || strings.TrimSpace(v.MainMergeSHA) != "" ||
		strings.TrimSpace(v.MainMergeReason) != ""
}

// m3ConsoleHasVerdictData 判断终验页是否应渲染真实数据面（否则保留原“尚无终验结论”空态）。
func m3ConsoleHasVerdictData(v M3View) bool {
	return m3ConsoleVerdictFieldPresent(v) || m3ConsoleMainMergePresent(v)
}

// m3ConsoleVerdictClassification 仅把 requested=true 且 Overall 恰为 pass/fail 视为正常终验结论；
// 未请求却带 Overall、或未知 Overall 都是不一致数据→状态异常（fail-closed，绝不显示通过）。
func m3ConsoleVerdictClassification(v M3View) (overall string, anomalous bool) {
	overall = strings.ToLower(strings.TrimSpace(v.FinalVerdictOverall))
	if overall == "" {
		// 只有逐条 AC 明细却没有任何权威总体结论：必属不一致数据，状态异常而非“待终验/尚未产出”。
		if len(v.FinalVerdictItems) > 0 {
			return overall, true
		}
		return "", false
	}
	if !v.FinalVerdictRequested {
		return overall, true
	}
	return overall, overall != "pass" && overall != "fail"
}

// m3ConsoleVerdictUnresolvedRun 在“已请求终验但 Overall/Reason 尚未产出”时读取活动会话的真实 run 状态：
// needs-human/failed/cancelled/interrupted/abandoned 时终验步已失败/中断/取消（Engine 不写 FinalVerdictReason），
// 必须显示需人工处理而不是“待终验”；completed 却无 Overall 说明运行已结束但没有终验结论（finish 门禁下正常不可达），
// 按状态异常 fail-closed。runErr 是 RunView.Err 原文，只作为运行原因展示，不冒充终验原因。
func m3ConsoleVerdictUnresolvedRun(v M3View) (needsAttention, anomalous bool, runErr string) {
	sess, ok := m3ConsoleActiveSession(v)
	if !ok || !sess.Run.Present {
		return false, false, ""
	}
	runErr = strings.TrimSpace(sess.Run.Err)
	switch strings.ToLower(strings.TrimSpace(sess.Run.Status)) {
	case "needs-human", "failed", "cancelled", "interrupted", "abandoned":
		return true, false, runErr
	case "completed":
		return false, true, runErr
	default:
		return false, false, runErr
	}
}

// m3ConsoleVerdictStage 只读派生阶段条「终验」：pass/fail 只在 FinalVerdictOverall 真实为 pass/fail 时显示；
// 空总体但有真实原因或 run 已停在终验失败/中断/取消→需人工处理；已完成却无结论→状态异常；
// requested 且终验步骤在跑→终验中，否则待终验；未知 Overall→状态异常；无字段→未提供。
func m3ConsoleVerdictStage(v M3View) (string, consoleStageState) {
	if !m3ConsoleVerdictFieldPresent(v) {
		return "未提供", consoleStageWait
	}
	overall, anomalous := m3ConsoleVerdictClassification(v)
	if anomalous {
		return "状态异常", consoleStageWarning
	}
	acs := m3ConsoleVerdictACs(v.FinalVerdictACs)
	switch overall {
	case "pass":
		if len(acs) > 0 {
			return fmt.Sprintf("%d 条 AC 全部通过", len(acs)), consoleStageDone
		}
		return "全部通过", consoleStageDone
	case "fail":
		return "未通过", consoleStageError
	case "":
		if strings.TrimSpace(v.FinalVerdictReason) != "" {
			return "需人工处理", consoleStageWarning
		}
		runAttention, runAnomalous, _ := m3ConsoleVerdictUnresolvedRun(v)
		if runAttention {
			return "需人工处理", consoleStageWarning
		}
		if runAnomalous {
			return "状态异常", consoleStageWarning
		}
		if strings.TrimSpace(v.FinalVerdictStepID) != "" && v.Running {
			return "终验中", consoleStageActive
		}
		return "待终验", consoleStageWait
	default:
		return "状态异常", consoleStageWarning
	}
}

// m3ConsoleVerdictTag 返回终验状态标签（不伪造结论文字）。
func m3ConsoleVerdictTag(v M3View) (string, ant.TagOption) {
	if !m3ConsoleVerdictFieldPresent(v) {
		return "未提供", ant.TagPrimary()
	}
	overall, anomalous := m3ConsoleVerdictClassification(v)
	if anomalous {
		return "状态异常", ant.TagWarning()
	}
	switch overall {
	case "pass":
		return "通过", ant.TagSuccess()
	case "fail":
		return "未通过", ant.TagError()
	case "":
		if strings.TrimSpace(v.FinalVerdictReason) != "" {
			return "需人工处理", ant.TagWarning()
		}
		runAttention, runAnomalous, _ := m3ConsoleVerdictUnresolvedRun(v)
		if runAttention {
			return "需人工处理", ant.TagWarning()
		}
		if runAnomalous {
			return "状态异常", ant.TagWarning()
		}
		if strings.TrimSpace(v.FinalVerdictStepID) != "" && v.Running {
			return "终验中", ant.TagPrimary()
		}
		return "待终验", ant.TagPrimary()
	default:
		return "状态异常", ant.TagWarning()
	}
}

// m3ConsoleMainMergeTag 返回主分支合回状态标签；merged/refused/needs-human 为 Engine 已知枚举，其余原样显示。
func m3ConsoleMainMergeTag(v M3View) (string, ant.TagOption) {
	switch strings.ToLower(strings.TrimSpace(v.MainMergeStatus)) {
	case "merged":
		return "已合并", ant.TagSuccess()
	case "refused":
		return "已拒绝", ant.TagWarning()
	case "needs-human":
		return "需人工处理", ant.TagWarning()
	case "":
		return "状态未提供", ant.TagWarning()
	default:
		return strings.TrimSpace(v.MainMergeStatus), ant.TagWarning()
	}
}

// renderConsoleVerdict 渲染终验页的真实只读数据面：自动终验状态/总体结论/AC 名单/终验成员/步骤/digest/原因，
// 主分支合回状态/SHA/原因，以及（有逐条明细时）独立的逐条 AC 结果与证据卡。只展示 Engine 映射的真实字段；
// 缺失部分不补造。纯只读，无新命令/回调。
func renderConsoleVerdict(v M3View) {
	consoleCard("终验与验收", func() {
		ui.Column().Style(style.Width(style.Fill), style.Gap(8)).Children(func() {
			if m3ConsoleVerdictFieldPresent(v) {
				verdictTag, tagOpt := m3ConsoleVerdictTag(v)
				ui.Row().Style(style.Gap(8), style.Align(style.Center), style.Wrap(true)).Children(func() {
					ant.Paragraph("自动终验", ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
					ant.Tag(verdictTag, tagOpt)
					if member := strings.TrimSpace(v.FinalVerdictMember); member != "" {
						ant.Paragraph("终验成员："+member, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary), style.BreakAll(true), style.MaxWidth(style.Fill))
					}
				})
				acs := m3ConsoleVerdictACs(v.FinalVerdictACs)
				overall, anomalous := m3ConsoleVerdictClassification(v)
				runAttention, runAnomalous, runErr := m3ConsoleVerdictUnresolvedRun(v)
				summary := "总体结论：尚未产出（等待终验步骤完成）"
				switch {
				case anomalous:
					summary = "总体结论：状态异常"
				case overall == "pass":
					if len(acs) > 0 {
						summary = fmt.Sprintf("总体结论：通过（%d 条 AC 全部通过）", len(acs))
					} else {
						summary = "总体结论：通过"
					}
				case overall == "fail":
					summary = "总体结论：未通过"
				default:
					if strings.TrimSpace(v.FinalVerdictReason) != "" {
						summary = "总体结论：需人工处理"
					} else if runAttention {
						summary = "总体结论：需人工处理（终验未产出）"
					} else if runAnomalous {
						summary = "总体结论：状态异常（运行已结束但无终验结论）"
					} else if v.FinalVerdictRequested && strings.TrimSpace(v.FinalVerdictStepID) != "" && v.Running {
						summary = "总体结论：终验进行中"
					} else if v.FinalVerdictRequested {
						summary = "总体结论：待终验"
					}
				}
				ant.Paragraph(summary, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary), style.BreakAll(true), style.MaxWidth(style.Fill))
				if len(acs) > 0 {
					ant.Paragraph("AC："+strings.Join(acs, "、"), ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary), style.BreakAll(true), style.MaxWidth(style.Fill))
				} else if v.FinalVerdictRequested {
					ant.Paragraph("AC：未提供", ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
				}
				if step := strings.TrimSpace(v.FinalVerdictStepID); step != "" {
					ant.Paragraph("终验步骤："+step, ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary), style.BreakAll(true), style.MaxWidth(style.Fill))
				}
				if digest := strings.TrimSpace(v.FinalVerdictDigest); digest != "" {
					ant.Paragraph("Verdict 摘要（SHA256）："+digest, ant.TextSecondary()).Style(style.FontSize(12), style.Font("monospace"), style.TextColor(consoleTextSecondary), style.BreakAll(true), style.MaxWidth(style.Fill))
				}
				if reason := strings.TrimSpace(v.FinalVerdictReason); reason != "" {
					ant.Paragraph("终验原因："+reason, ant.TextWarning()).Style(style.FontSize(12), style.TextColor(consoleWarning), style.BreakAll(true), style.MaxWidth(style.Fill))
				}
				if overall == "" && strings.TrimSpace(v.FinalVerdictReason) == "" && (runAttention || runAnomalous) && runErr != "" {
					ant.Paragraph("运行原因："+runErr, ant.TextWarning()).Style(style.FontSize(12), style.TextColor(consoleWarning), style.BreakAll(true), style.MaxWidth(style.Fill))
				}
			}
			if m3ConsoleMainMergePresent(v) {
				mergeTag, mergeOpt := m3ConsoleMainMergeTag(v)
				ui.Row().Style(style.Gap(8), style.Align(style.Center), style.Wrap(true)).Children(func() {
					ant.Paragraph("主分支合并", ant.TextSecondary()).Style(style.FontSize(12), style.TextColor(consoleTextSecondary))
					ant.Tag(mergeTag, mergeOpt)
				})
				if sha := strings.TrimSpace(v.MainMergeSHA); sha != "" {
					ant.Paragraph("main 合并提交："+sha, ant.TextSecondary()).Style(style.FontSize(12), style.Font("monospace"), style.TextColor(consoleTextSecondary), style.BreakAll(true), style.MaxWidth(style.Fill))
				}
				if reason := strings.TrimSpace(v.MainMergeReason); reason != "" {
					ant.Paragraph("主分支合并原因："+reason, ant.TextWarning()).Style(style.FontSize(12), style.TextColor(consoleWarning), style.BreakAll(true), style.MaxWidth(style.Fill))
				}
			}
		})
	})
	renderConsoleVerdictItems(v)
}
