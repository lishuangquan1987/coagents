package engine

import "coagents/internal/agent"

// PauseCapability 描述入口是否具备可靠的暂停/恢复能力；Caps.Resume 与 PauseSupported 须同时为真。
type PauseCapability struct {
	Caps           agent.Caps
	PauseSupported bool
	Entry          string
}

// PauseAction 是 UI 可展示的一个诚实操作项；AutoRestart 永远为 false。
type PauseAction struct {
	ID          string
	Label       string
	Kind        string // pause-resume | cancel | abandon | observe | resume-original
	HonestNote  string
	AutoRestart bool
}

// CanPause 判断入口是否支持「暂停并恢复原会话」；不支持时不得展示保证恢复的暂停。
func CanPause(caps PauseCapability) bool {
	return caps.Caps.Resume && caps.PauseSupported
}

// AvailablePauseActions 按真实能力返回可执行项：不支持暂停恢复时只给取消收集证据、放弃等待或完成后查看。
func AvailablePauseActions(caps PauseCapability) []PauseAction {
	if CanPause(caps) {
		return []PauseAction{
			{ID: "pause-resume", Label: "暂停（已验证可恢复会话）", Kind: "pause-resume", HonestNote: "暂停前仍需预留停止证据收集"},
		}
	}
	return []PauseAction{
		{ID: "cancel", Label: "取消（请求取消并收集停止证据）", Kind: "cancel", HonestNote: "发送取消请求不等于进程或外部副作用已停止，未闭合写域墓碑保留"},
		{ID: "abandon", Label: "放弃等待（保留未证实警告）", Kind: "abandon", HonestNote: "需显式确认；放弃等待不消除原 tombstone 与 Unknown 阻断"},
		{ID: "observe", Label: "完成后查看", Kind: "observe", HonestNote: "保留当前任务运行直至获得实际结果；本入口不支持可靠暂停并恢复"},
	}
}

// PostCancelActions 返回取消后的后续动作：仅支持 resume 的入口提示恢复原 session，不自动重启已取消 step。
func PostCancelActions(caps PauseCapability) []PauseAction {
	if caps.Caps.Resume {
		return []PauseAction{
			{ID: "resume-original", Label: "恢复原 session（未自动重启已取消 step）", Kind: "resume-original", AutoRestart: false, HonestNote: "仅由用户显式触发恢复同一未失效 session；不自动重放可能已写入的请求"},
			{ID: "observe", Label: "完成后查看", Kind: "observe", AutoRestart: false},
		}
	}
	return []PauseAction{
		{ID: "new-run", Label: "新建运行（不冒充原会话续跑）", Kind: "new-run", AutoRestart: false, HonestNote: "入口不支持 resume，新运行无旧会话上下文"},
	}
}
