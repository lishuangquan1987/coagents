package discovery

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// SourceOptions 配置系统候选来源；测试可注入目录、PATH 和登录 shell 读取函数。
type SourceOptions struct {
	EnvPath           string
	MachinePath       string // Windows HKLM PATH 或注册表 PATH 字符串（由平台辅助函数提供）
	UserPath          string // Windows HKCU PATH
	ExtraDirs         []string
	DeclaredPaths     map[string][]string // vendor -> 产品声明的固定候选路径
	LoginShellPath    func(ctx context.Context) (string, error)
	IncludeLoginShell bool
}

var vendorOrder = map[string]int{"dsh": 0, "claude": 1, "codex": 2, "reasonix": 3}

// MergeCandidates 按 driver+规范化路径去重并输出稳定枚举序，保持首次来源优先。
func MergeCandidates(in []Candidate) []Candidate {
	seen := map[string]bool{}
	out := make([]Candidate, 0, len(in))
	for _, c := range in {
		if strings.TrimSpace(c.Path) == "" || strings.TrimSpace(c.Vendor) == "" {
			continue
		}
		c.Path = filepath.Clean(c.Path)
		if c.DriverID == "" {
			c.DriverID = driverForVendor(c.Vendor)
		}
		key := c.DriverID + "|" + normPath(c.Path)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		vi, okI := vendorOrder[out[i].Vendor]
		vj, okJ := vendorOrder[out[j].Vendor]
		if !okI {
			vi = 99
		}
		if !okJ {
			vj = 99
		}
		if vi != vj {
			return vi < vj
		}
		if out[i].DriverID != out[j].DriverID {
			return out[i].DriverID < out[j].DriverID
		}
		return normPath(out[i].Path) < normPath(out[j].Path)
	})
	return out
}

// DefaultSourceOptions 读取进程 PATH、Windows 机器/用户注册表 PATH 与厂商声明目录；
// 读取注册表失败或 Unix 登录 shell 失败均跳过，不伪造结果。
func DefaultSourceOptions() SourceOptions {
	opts := SourceOptions{
		EnvPath:   os.Getenv("PATH"),
		ExtraDirs: defaultExtraDirs(),
		DeclaredPaths: map[string][]string{
			"dsh":      {`C:\Program Files\nodejs`, "/usr/local/bin", "/opt/homebrew/bin"},
			"claude":   {"/usr/local/bin"},
			"codex":    {"/usr/local/bin"},
			"reasonix": {"/usr/local/bin"},
		},
		LoginShellPath:    defaultLoginShellPATH,
		IncludeLoginShell: runtime.GOOS != "windows",
	}
	if runtime.GOOS == "windows" {
		if m, err := readRegistryPath(`SYSTEM\CurrentControlSet\Control\Session Manager\Environment`, false); err == nil {
			opts.MachinePath = m
		}
		if u, err := readRegistryPath(`Environment`, true); err == nil {
			opts.UserPath = u
		}
	}
	return opts
}

func defaultExtraDirs() []string {
	home, _ := os.UserHomeDir()
	dirs := []string{}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"), filepath.Join(home, "bin"))
		if runtime.GOOS == "windows" {
			dirs = append(dirs, filepath.Join(home, "AppData", "Roaming", "npm"))
		}
	}
	return dirs
}

func defaultLoginShellPATH(ctx context.Context) (string, error) {
	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	// 用打印哨兵包围 PATH，避免登录 shell 启动横幅污染解析结果。
	out, err := exec.CommandContext(sctx, shell, "-lc", `printf '\n__COAGENTS_PATH_BEGIN__%s__COAGENTS_PATH_END__\n' "$PATH"`).Output()
	if err != nil {
		return "", err
	}
	s := string(out)
	a := strings.Index(s, "__COAGENTS_PATH_BEGIN__")
	b := strings.Index(s, "__COAGENTS_PATH_END__")
	if a < 0 || b < 0 || b <= a+23 {
		return "", os.ErrNotExist
	}
	return strings.TrimSpace(s[a+23 : b]), nil
}

// CollectCandidates 采集四家可执行文件候选；返回稳定去重列表与来源摘要。
func CollectCandidates(ctx context.Context, src SourceOptions) ([]Candidate, []string) {
	var extraSrcs []string
	cands := make([]Candidate, 0)
	collectDirList := func(raw, source string) {
		sep := string(os.PathListSeparator)
		for _, dir := range strings.Split(raw, sep) {
			dir = strings.TrimSpace(os.ExpandEnv(dir))
			if dir == "" {
				continue
			}
			found := findInDir(dir, src)
			for i := range found {
				found[i].Source = source
			}
			cands = append(cands, found...)
			if len(found) > 0 {
				extraSrcs = append(extraSrcs, source+":"+dir)
			}
		}
	}
	collectDirList(src.EnvPath, "process-path")
	collectDirList(src.MachinePath, "machine-path")
	collectDirList(src.UserPath, "user-path")
	for _, d := range src.ExtraDirs {
		found := findInDir(os.ExpandEnv(d), src)
		for i := range found {
			found[i].Source = "declared-dir"
		}
		cands = append(cands, found...)
	}
	if src.IncludeLoginShell && src.LoginShellPath != nil {
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		type shellOut struct {
			p   string
			err error
		}
		ch := make(chan shellOut, 1)
		go func() {
			p, err := src.LoginShellPath(lctx)
			ch <- shellOut{p, err}
		}()
		select {
		case out := <-ch:
			if out.err == nil && out.p != "" {
				collectDirList(out.p, "login-shell")
			}
		case <-lctx.Done():
			// 登录 shell 超时或调用方取消：限时跳过，绝不无限期阻塞发现层。
		}
		cancel()
	}
	for vendor, paths := range src.DeclaredPaths {
		for _, p := range paths {
			// DeclaredPaths 元素既可为厂商声明的目录，也可为具体可执行文件路径。
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				for _, found := range findInDir(p, src) {
					if found.Vendor == vendor {
						found.Source = "declared"
						cands = append(cands, found)
					}
				}
				continue
			}
			if isExecutableFile(p) {
				cands = append(cands, Candidate{
					ID:       shortID(driverForVendor(vendor), p),
					Vendor:   vendor,
					DriverID: driverForVendor(vendor),
					Path:     p,
					Source:   "declared",
				})
			}
		}
	}
	return MergeCandidates(cands), extraSrcs
}

// CollectCandidatesWith 是注入 SourceOptions 的导出别名。
func CollectCandidatesWith(ctx context.Context, src SourceOptions) ([]Candidate, []string) {
	return CollectCandidates(ctx, src)
}

func findInDir(dir string, _ SourceOptions) []Candidate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Candidate
	// 四家首轮固定可执行名；不对其他厂商做模糊匹配。
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.ToLower(e.Name())
		var vendor string
		switch {
		case name == "dsh" || name == "dsh.exe" || name == "dsh.cmd" || name == "dsh.bat":
			vendor = "dsh"
		case name == "claude" || name == "claude.exe" || name == "claude.cmd":
			vendor = "claude"
		case name == "codex" || name == "codex.exe" || name == "codex.cmd":
			vendor = "codex"
		case name == "reasonix" || name == "reasonix.exe" || name == "reasonix.cmd":
			vendor = "reasonix"
		default:
			continue
		}
		full := filepath.Join(dir, e.Name())
		if !isExecutableFile(full) {
			continue
		}
		drv := driverForVendor(vendor)
		out = append(out, Candidate{
			ID:       shortID(drv, full),
			Vendor:   vendor,
			DriverID: drv,
			Path:     full,
			Source:   "path",
		})
	}
	return out
}

func isExecutableFile(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		ext := strings.ToLower(filepath.Ext(p))
		return ext == ".exe" || ext == ".cmd" || ext == ".bat" || ext == ""
	}
	return st.Mode().Perm()&0o111 != 0
}
