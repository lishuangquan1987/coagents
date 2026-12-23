//go:build coagents_test_helper

package testkit

import (
	"os"
	"testing"
)

// TestHelperProcess is exported only to the test binary when started by proc tests.
func TestHelperProcess(t *testing.T) { HelperProcess(t) }

var _ = os.Args
