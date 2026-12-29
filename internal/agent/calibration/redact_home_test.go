package calibration

import (
	"runtime"
	"strings"
	"testing"
)

// TestRedactFrameReplacesLowercaseWindowsHome 锁定 Windows 工具回传的小写主目录路径也会脱敏。
func TestRedactFrameReplacesLowercaseWindowsHome(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path-case variant is only relevant on windows")
	}
	raw := []byte(`{"path":"c:\\users\\alice\\AppData\\Local\\Temp\\file.txt","note":"keep"}`)
	out := string(RedactFrame(raw, `C:\Users\Alice`))
	if strings.Contains(strings.ToLower(out), "alice") || strings.Contains(out, `c:\\users`) {
		t.Fatalf("lowercase home path leaked after RedactFrame: %s", out)
	}
	if !strings.Contains(out, "<HOME>") || !strings.Contains(out, `"keep"`) {
		t.Fatalf("RedactFrame should replace lowercase home path and preserve other fields: %s", out)
	}
}
