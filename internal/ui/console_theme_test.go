package ui

import (
	"testing"

	"github.com/egoist/mygo/style"
	"github.com/lishuangquan1987/mygo-antdesign/v2/ant"
)

func TestConsoleThemeUsesDarkAgentsConsoleTokens(t *testing.T) {
	// 独立字面色值：不只比较“token 等于构造它的同包变量”，避免变量本身漂移仍绿。
	colors := []struct {
		name    string
		got     style.Color
		r, g, b uint8
	}{
		{"bg.canvas", consoleBgCanvas, 0x0B, 0x0E, 0x14},
		{"bg.sidebar", consoleBgSidebar, 0x0E, 0x12, 0x1A},
		{"bg.surface", consoleBgSurface, 0x12, 0x17, 0x22},
		{"bg.raised", consoleBgRaised, 0x18, 0x20, 0x2E},
		{"bg.overlay", consoleBgOverlay, 0x1C, 0x25, 0x35},
		{"border", consoleBorder, 0x20, 0x28, 0x38},
		{"border.strong", consoleBorderStrong, 0x2C, 0x36, 0x48},
		{"text.primary", consoleTextPrimary, 0xE8, 0xED, 0xF5},
		{"text.secondary", consoleTextSecondary, 0xA3, 0xAD, 0xBD},
		{"text.muted", consoleTextMuted, 0x6F, 0x7B, 0x8F},
		{"accent", consoleAccent, 0x4C, 0x8D, 0xFF},
		{"success", consoleSuccess, 0x37, 0xD3, 0x9A},
		{"warning", consoleWarning, 0xF0, 0xB6, 0x5A},
		{"danger", consoleDanger, 0xF2, 0x72, 0x7F},
		{"info", consoleInfo, 0x58, 0xB7, 0xFF},
	}
	for _, c := range colors {
		if c.got.R != c.r || c.got.G != c.g || c.got.B != c.b {
			t.Fatalf("%s literal mismatch: got #%02X%02X%02X want #%02X%02X%02X", c.name, c.got.R, c.got.G, c.got.B, c.r, c.g, c.b)
		}
	}

	tok := consoleAntToken()
	if tok.BgLayout != consoleBgCanvas || tok.BgContainer != consoleBgSurface {
		t.Fatalf("dark canvas/surface token mismatch: %+v", tok)
	}
	if tok.Primary != consoleAccent || tok.Text != consoleTextPrimary || tok.Border != consoleBorder {
		t.Fatalf("primary/text/border token mismatch: %+v", tok)
	}
	if tok.TextSecondary != consoleTextSecondary || tok.Error != consoleDanger || tok.Success != consoleSuccess || tok.Warning != consoleWarning || tok.Info != consoleInfo {
		t.Fatalf("semantic token mismatch: %+v", tok)
	}
	if tok.FontSize != 13 || tok.Radius != 8 {
		t.Fatalf("metrics want font 13/radius 8: got font=%v radius=%v", tok.FontSize, tok.Radius)
	}
	if tok.Density != ant.Compact || tok.Spacing != 3 {
		t.Fatalf("console should use compact density with spacing 3: density=%v spacing=%v", tok.Density, tok.Spacing)
	}
}
