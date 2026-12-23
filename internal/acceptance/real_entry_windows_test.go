//go:build coagents_acceptance && windows

package acceptance_test

import "testing"

// TestAcceptanceM1RealEntry 只在显式 -tags=coagents_acceptance 且受权采集时执行。
// 子测试与台账 CaseID 映射：dsh/claude/codex/reasonix -> m1.real-entry 四家明细，
// window -> m1.real-window，install -> m1.real-install。
func TestAcceptanceM1RealEntry(t *testing.T) {
	for _, entry := range []string{"dsh", "claude", "codex", "reasonix"} {
		t.Run(entry, func(t *testing.T) {
			runAuthorizedRealEntry(t, entry)
		})
	}
	t.Run("window", func(t *testing.T) {
		runAuthorizedWindow(t)
	})
	t.Run("install", func(t *testing.T) {
		runAuthorizedInstall(t)
	})
}
