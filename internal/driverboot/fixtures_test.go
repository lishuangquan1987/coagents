package driverboot

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"coagents/internal/agent/calibration"
	"coagents/internal/agent/discovery"
)

const testDSHVersion = "0.3.0-rc.4"

// testCert 构造一个格式合法、CertifiedAvailable 通过的测试证书；它是合成夹具，不是真实授权证据。
func testCert(t *testing.T, driver, entry, version string) *calibration.Manifest {
	t.Helper()
	if version == "" {
		version = "1.2.3"
	}
	m := &calibration.Manifest{
		Driver:             driver,
		Tool:               "fixture-tool",
		Version:            version,
		VendorCLI:          "fixture-cli",
		Runtime:            "go-fixture",
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
		EntryArgv:          []string{entry},
		CapturedAt:         time.Now().UTC(),
		Digests:            map[string]string{"entry": strings.Repeat("ab", 32)},
		CertificationStage: calibration.StageRealEntryVerified,
		ModelEntitlement:   true,
		Fixtures:           []string{"manifest.json"},
		Capabilities: map[string]calibration.Capability{
			calibration.CapModelProgress:   {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q1", ReplyDigest: "r1", State: calibration.StateSupported},
			calibration.CapJSONStream:      {Tested: true, Source: calibration.SourceNegotiation, RequestDigest: "q2", ReplyDigest: "r2", State: calibration.StateSupported},
			calibration.CapResume:          {Tested: true, Source: calibration.SourceNegotiation, RequestDigest: "q3", ReplyDigest: "r3", State: calibration.StateSupported},
			calibration.CapSandbox:         {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q4", ReplyDigest: "r4", State: calibration.StateSupported},
			calibration.CapOutputSchema:    {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q5", ReplyDigest: "r5", State: calibration.StateUnsupported},
			calibration.CapIntermediateAsk: {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q6", ReplyDigest: "r6", State: calibration.StateUnsupported},
			calibration.CapApproval:        {Tested: true, Source: calibration.SourceCanary, RequestDigest: "q7", ReplyDigest: "r7", State: calibration.StateUnsupported},
		},
		Fallbacks: map[string]string{
			calibration.CapOutputSchema:    calibration.FallbackPromptJSONRepair,
			calibration.CapIntermediateAsk: calibration.FallbackQuestionsFile,
			calibration.CapApproval:        calibration.FallbackStop,
		},
	}
	if err := m.CertifiedAvailable(); err != nil {
		t.Fatalf("test cert helper is not CertifiedAvailable: %v", err)
	}
	return m
}

func writeTestFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// writeDSHStub 写入一个只读假 dsh 入口：--version 输出固定版本，其余（--help 等）输出
// 让 probe 识别为命令面兼容的选项行。仅用于探测/构造测试，不启动任何模型。
func writeDSHStub(t *testing.T, dir, version string) string {
	t.Helper()
	if version == "" {
		version = testDSHVersion
	}
	if runtime.GOOS == "windows" {
		path := filepath.Join(dir, "fake-dsh.cmd")
		body := strings.Join([]string{
			"@echo off",
			`if "%~1"=="--version" goto version`,
			"echo --json",
			"echo --session-id",
			"echo --permission-mode",
			"echo --approval-policy",
			"exit /b 0",
			":version",
			"echo " + version,
			"exit /b 0",
			"",
		}, "\r\n")
		writeTestFile(t, path, body, 0o755)
		return path
	}
	path := filepath.Join(dir, "fake-dsh")
	body := "#!/bin/sh\n" +
		`if [ "$1" = "--version" ]; then` + "\n" +
		"  echo " + version + "\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo --json\n" +
		"echo --session-id\n" +
		"echo --permission-mode\n" +
		"echo --approval-policy\n" +
		"exit 0\n"
	writeTestFile(t, path, body, 0o755)
	return path
}

// writeVersionStub 写入一个对任何参数都输出固定文本的假入口；Windows 使用 .cmd，
// Unix 使用带 shebang 的可执行脚本。用于 ACP CLI/桥接的 --version 探测（不启动模型）。
func writeVersionStub(t *testing.T, path, output string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		if !strings.HasSuffix(strings.ToLower(path), ".cmd") {
			path += ".cmd"
		}
		writeTestFile(t, path, "@echo off\r\necho "+output+"\r\nexit /b 0\r\n", 0o755)
		return path
	}
	writeTestFile(t, path, "#!/bin/sh\necho "+output+"\nexit 0\n", 0o755)
	return path
}

// writeReasonixStub 写入一个 Reasonix CLI 假入口：--version 返回版本；`acp --help` 把
// Usage of acp 写到 stderr 并以 2 退出（实测 reasonix.exe 的 Go flag help 行为）；
// 其它调用返回错误，确保只有声明了内置 acp 子命令的入口才被识别。
func writeReasonixStub(t *testing.T, dir, version string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		path := filepath.Join(dir, "reasonix.cmd")
		body := strings.Join([]string{
			"@echo off",
			`if "%~1"=="--version" goto version`,
			`if "%~1"=="acp" goto acphelp`,
			"echo unsupported",
			"exit /b 1",
			":version",
			"echo reasonix v" + version,
			"exit /b 0",
			":acphelp",
			"echo Usage of acp: 1>&2",
			"echo   -model string 1>&2",
			"echo   -profile string 1>&2",
			"exit /b 2",
			"",
		}, "\r\n")
		writeTestFile(t, path, body, 0o755)
		return path
	}
	path := filepath.Join(dir, "reasonix")
	body := strings.Join([]string{
		"#!/bin/sh",
		`if [ "$1" = "--version" ]; then echo "reasonix v` + version + `"; exit 0; fi`,
		`if [ "$1" = "acp" ]; then echo "Usage of acp:" >&2; echo "  -model string" >&2; echo "  -profile string" >&2; exit 2; fi`,
		"echo unsupported",
		"exit 1",
		"",
	}, "\n")
	writeTestFile(t, path, body, 0o755)
	return path
}

// probePATH 返回只含测试目录（及 Windows 必需的 System32 供 cmd.exe 运行 .cmd）的 PATH，
// 避免测试命中机器上真实安装的桥接/厂商 CLI。
func probePATH(extra string) string {
	parts := make([]string, 0, 2)
	if extra != "" {
		parts = append(parts, extra)
	}
	if runtime.GOOS == "windows" {
		if root := os.Getenv("SystemRoot"); root != "" {
			parts = append(parts, filepath.Join(root, "System32"))
		}
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

// writeManagedActive 构造一个受 driverinstall.Manager 认可的自管 active 版本目录（含 marker 与入口），
// 返回版本目录与入口路径；不调用真实安装流程。
func writeManagedActive(t *testing.T, root, id string) (dir, entry string) {
	t.Helper()
	const version = "1.2.3"
	dir = filepath.Join(root, "versions", id, version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir managed version: %v", err)
	}
	writeTestFile(t, filepath.Join(dir, ".coagents-managed.json"),
		`{"managedBy":"coagents-driverinstall","id":"`+id+`","version":"`+version+`"}`+"\n", 0o644)
	entry = filepath.Join(dir, "acp-bridge")
	writeTestFile(t, entry, "fake bridge", 0o755)
	active := map[string]string{
		"id":          id,
		"version":     version,
		"dir":         dir,
		"activatedAt": time.Now().UTC().Format(time.RFC3339Nano),
	}
	b, err := json.MarshalIndent(active, "", "  ")
	if err != nil {
		t.Fatalf("marshal active version: %v", err)
	}
	writeTestFile(t, filepath.Join(root, "active", id+".json"), string(b), 0o644)
	return dir, entry
}

func snapshotFiles(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[path] = string(b)
			return nil
		})
		if err != nil {
			t.Fatalf("snapshot %s: %v", root, err)
		}
	}
	return out
}

func writeCompleteCache(t *testing.T, globalDir string, epoch uint64, instances []discovery.Instance) {
	t.Helper()
	cf := discovery.CacheFile{
		Schema:     1,
		Epoch:      epoch,
		Completed:  true,
		LastFullAt: time.Now().UTC(),
		Instances:  instances,
	}
	b, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		t.Fatalf("marshal cache: %v", err)
	}
	writeTestFile(t, filepath.Join(globalDir, discovery.GlobalCacheFile), string(b), 0o644)
}

func writeManifestFile(t *testing.T, path string, m *calibration.Manifest) {
	t.Helper()
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	writeTestFile(t, path, string(b), 0o644)
}
