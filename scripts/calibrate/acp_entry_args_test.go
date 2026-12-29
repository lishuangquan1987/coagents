package main

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestACPEntryArgsForReasonixBuiltin(t *testing.T) {
	cases := []struct {
		driver string
		entry  string
		want   []string
	}{
		{"acp-reasonix", filepath.Join("tools", "npm", "reasonix.cmd"), []string{"acp"}},
		{"acp-reasonix", filepath.Join("tools", "reasonix-windows-amd64", "reasonix.exe"), []string{"acp"}},
		{"acp-reasonix", `/usr/local/bin/reasonix`, []string{"acp"}},
		{"acp-reasonix", filepath.Join("tools", "reasonix-acp.cmd"), nil},
		{"acp-claude", filepath.Join("tools", "npm", "claude-agent-acp.cmd"), nil},
		{"acp-codex", filepath.Join("tools", "npm", "codex-acp.cmd"), nil},
	}
	for _, tc := range cases {
		if got := acpEntryArgs(tc.driver, tc.entry); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("acpEntryArgs(%q, %q) = %v, want %v", tc.driver, tc.entry, got, tc.want)
		}
	}
}
