//go:build coagents_acceptance && darwin

package acceptance_test

import "testing"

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
