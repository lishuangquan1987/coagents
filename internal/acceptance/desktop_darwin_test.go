//go:build coagents_acceptance && darwin

package acceptance_test

import "testing"

func runAuthorizedRealEntry(t *testing.T, entry string) {
	t.Helper()
	t.Skip("real-entry capture requires explicit authorized collector: " + entry)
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
