package driverboot

import (
	"reflect"
	"strings"
	"testing"
)

// TestParsePermissionModes 覆盖 COAGENTS_DSH_PERMISSION_MODES 的合法/空值/trim/非内置键与全部非法类别
// （空项、缺 '='、多于一个 '='、空键、空 preset、重复键），并锁定现桌面/CLI 的错误关键子串与 nil map。
func TestParsePermissionModes(t *testing.T) {
	valid := []struct {
		name string
		raw  string
		want map[string]string
	}{
		{name: "empty string", raw: "", want: nil},
		{name: "whitespace only", raw: " \t\n ", want: nil},
		{name: "single entry", raw: "read-only=ro-preset", want: map[string]string{"read-only": "ro-preset"}},
		{name: "trim surrounding whitespace", raw: " read-only = ro-preset , workspace-write = rw-preset ", want: map[string]string{
			"read-only": "ro-preset", "workspace-write": "rw-preset",
		}},
		{name: "non-builtin key preserved", raw: "danger-full-access=full-preset", want: map[string]string{"danger-full-access": "full-preset"}},
		{name: "tabs around key and value", raw: "\tread-only\t=\tro-preset\t", want: map[string]string{"read-only": "ro-preset"}},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			got, err := ParsePermissionModes(tc.raw)
			if err != nil {
				t.Fatalf("ParsePermissionModes(%q) 应成功，实际 %v", tc.raw, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParsePermissionModes(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}

	invalid := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "only comma", raw: ",", wantErr: "第 1 项为空"},
		{name: "trailing comma", raw: "read-only=ro,", wantErr: "第 2 项为空"},
		{name: "leading comma", raw: ",read-only=ro", wantErr: "第 1 项为空"},
		{name: "empty middle item", raw: "read-only=ro,,workspace-write=rw", wantErr: "第 2 项为空"},
		{name: "trailing whitespace item", raw: " read-only=ro , ", wantErr: "第 2 项为空"},
		{name: "missing equals", raw: "read-only", wantErr: `第 1 项 "read-only" 格式非法`},
		{name: "too many equals", raw: "read-only=ro=extra", wantErr: "必须恰好一个 '='"},
		{name: "second item missing equals", raw: "read-only=ro,workspace-write", wantErr: `第 2 项 "workspace-write" 格式非法`},
		{name: "too many equals later item", raw: "read-only=ro,workspace-write=rw=extra", wantErr: `第 2 项 "workspace-write=rw=extra" 格式非法`},
		{name: "empty key", raw: "=ro-preset", wantErr: "第 1 项缺少 sandbox 键"},
		{name: "whitespace-only key", raw: " = ro-preset", wantErr: "第 1 项缺少 sandbox 键"},
		{name: "empty preset", raw: "read-only=", wantErr: `第 1 项键 "read-only" 的 preset 值为空`},
		{name: "whitespace-only preset", raw: "read-only=   ", wantErr: `第 1 项键 "read-only" 的 preset 值为空`},
		{name: "second item empty preset", raw: "read-only=ro,workspace-write= ", wantErr: `第 2 项键 "workspace-write" 的 preset 值为空`},
		{name: "duplicate key", raw: "read-only=ro,read-only=rw", wantErr: `键 "read-only" 重复声明`},
		{name: "duplicate key after trim", raw: " read-only = ro , read-only = rw ", wantErr: `键 "read-only" 重复声明`},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			got, err := ParsePermissionModes(tc.raw)
			if err == nil || got != nil {
				t.Fatalf("ParsePermissionModes(%q) 应失败且不返回映射，实际 map=%#v err=%v", tc.raw, got, err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParsePermissionModes(%q) 错误 = %q，应含关键子串 %q", tc.raw, err.Error(), tc.wantErr)
			}
		})
	}
}

// TestParsePermissionModesReturnsIndependentMap 固化每次调用返回独立映射，调用方修改结果不影响后续解析。
func TestParsePermissionModesReturnsIndependentMap(t *testing.T) {
	first, err := ParsePermissionModes("read-only=ro")
	if err != nil {
		t.Fatalf("ParsePermissionModes: %v", err)
	}
	first["read-only"] = "tampered"
	first["extra"] = "x"
	second, err := ParsePermissionModes("read-only=ro")
	if err != nil {
		t.Fatalf("ParsePermissionModes: %v", err)
	}
	want := map[string]string{"read-only": "ro"}
	if !reflect.DeepEqual(second, want) {
		t.Fatalf("修改前一次返回值影响了后续解析：got=%#v want=%#v", second, want)
	}
}
