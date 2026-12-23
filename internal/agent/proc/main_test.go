package proc_test

import (
	"os"
	"testing"

	"coagents/internal/testkit"
)

func TestMain(m *testing.M) {
	code := m.Run()
	testkit.CleanupHelper()
	os.Exit(code)
}
