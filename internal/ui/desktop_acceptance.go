package ui

import (
	"fmt"
	"strings"
)

// DesktopAcceptanceSummary 汇总当前投影中可供人工核对的关键状态，
// 供后续带 coagents_acceptance 标签的真实窗口采集器引用；本身不执行采集、不声称真窗通过。
type DesktopAcceptanceSummary struct {
	Workspaces       []string
	SessionCount     int
	FrozenSessions   int
	CancelUnproven   int
	AvailableDrivers int
	PendingDrivers   int
	Scanning         bool
	ScanSkipped      bool
	Notice           string
}

// SummarizeForAcceptance 从 Controller 的只读投影提取验收核对摘要（纯函数，不触发模型或窗口）。
func SummarizeForAcceptance(c *Controller) DesktopAcceptanceSummary {
	v := c.View()
	s := DesktopAcceptanceSummary{
		Workspaces:  append([]string(nil), v.Workspaces...),
		Scanning:    v.Discovery.Scanning,
		ScanSkipped: v.Discovery.Skipped,
		Notice:      v.Notice,
	}
	for _, sess := range v.Sessions {
		if sess.Closed {
			continue
		}
		s.SessionCount++
		if sess.Frozen {
			s.FrozenSessions++
		}
		if strings.Contains(sess.Run.StatusText, "未证实") {
			s.CancelUnproven++
		}
	}
	for _, d := range v.Discovery.Instances {
		if d.Usable {
			s.AvailableDrivers++
		} else {
			s.PendingDrivers++
		}
	}
	return s
}

// String 返回单行可读的摘要文本，便于写入人工核对记录。
func (s DesktopAcceptanceSummary) String() string {
	return fmt.Sprintf("sessions=%d frozen=%d cancelUnproven=%d driversAvailable=%d driversOther=%d scanning=%v skipped=%v workspaces=%v notice=%s",
		s.SessionCount, s.FrozenSessions, s.CancelUnproven, s.AvailableDrivers, s.PendingDrivers, s.Scanning, s.ScanSkipped, s.Workspaces, s.Notice)
}
