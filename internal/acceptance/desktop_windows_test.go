//go:build coagents_acceptance && windows

package acceptance_test

import (
	"os"
	"testing"
)

// 真实采集器由受权验收入口通过环境变量显式声明并绑定；普通执行一律 skip，台账拒 skip。
func runAuthorizedRealEntry(t *testing.T, entry string) {
	t.Helper()
	dir := os.Getenv("COAGENTS_ACCEPTANCE_COLLECTOR_DIR")
	if dir == "" || os.Getenv("COAGENTS_ACCEPTANCE_AUTHORIZED") != "1" {
		t.Skip("real-entry capture requires explicit authorized collector directory")
	}
	t.Skip("independent entry collector is not attached in this environment: " + entry)
}

func runAuthorizedWindow(t *testing.T) {
	t.Helper()
	t.Skip("real-window capture requires explicit authorized desktop session collector")
}

func runAuthorizedInstall(t *testing.T) {
	t.Helper()
	t.Skip("real-install capture requires explicit authorized install collector")
}

func TestAcceptanceM3ActualWindow(t *testing.T) {
	t.Skip("M3 real-window capture requires explicit authorized collector and desktop session")
}
