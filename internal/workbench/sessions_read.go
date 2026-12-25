package workbench

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"coagents/internal/engine"
)

// P5：coagents-cli sessions 的只读持久化列表。
//
// 这里只读 <DataRoot>/sessions/*.json（engine.SessionState）与 <DataRoot>/runs/*/engine-state.json
// （{"run": engine.RunState}）。不打开 Engine、不调用 store.Open/NewEngine/OpenEngineApp、不取
// .engine.lock、不启动 Runner/Agent、不调用模型、不迁移/写入/删除任何文件，也不自动推进
// PendingManualRework。临时文件（.tmp-engine-*）、*.bak 与非目标文件/目录一律跳过；缺失目录按空列表处理。
//
// 并发语义：每个目标文件都是 Engine 落盘的完整 JSON（Engine 侧原子替换）；本读取器在 Windows 以
// FILE_SHARE_READ|WRITE|DELETE 打开文件（见 sessions_read_file_windows.go），避免读取中的句柄阻塞
// Engine 的替换/重命名，因此可与运行中的桌面/CLI Engine 并发调用。各文件之间不是同一个事务，读取
// 期间若有写入，结果如实反映本次读到的各文件快照（不伪造、不回填）。

// EngineSessionsListing 是一次 ReadEngineSessions 的真实结果（按稳定顺序排序）。
type EngineSessionsListing struct {
	// DataRoot 是本次读取的 engine 数据根（已 Clean；空输入时为 DefaultEngineDataRoot()）。
	DataRoot string `json:"dataRoot"`
	// Sessions 按会话 ID 升序；每项的 Runs 按 run CreatedAt 升序、同时间按 ID 升序。
	Sessions []EngineSessionListing `json:"sessions"`
	// OrphanRuns 是持久 run 的 SessionID 在 sessions/ 中没有对应会话记录（session-missing）的 run，
	// 按 CreatedAt、ID 升序；不丢弃、不伪造会话。
	OrphanRuns []EngineRunListing `json:"orphanRuns"`
}

// EngineSessionListing 是持久化的一个会话（engine.SessionState 的真实只读字段）及其持久 run。
type EngineSessionListing struct {
	ID          string `json:"id"`
	Dir         string `json:"dir"`
	DefaultRole string `json:"defaultRole"`
	Frozen      bool   `json:"frozen"`
	Closed      bool   `json:"closed"`
	// RunIDs 是 SessionState.RunIDs 原文（真实登记顺序，供核对）；Runs 是按 run.SessionID 匹配到的持久 run。
	RunIDs []string `json:"runIds,omitempty"`
	// Runs 按 CreatedAt、ID 升序；没有持久 run 时为空数组（不伪造）。
	Runs []EngineRunListing `json:"runs"`
	// MissingRunIDs 是 SessionState.RunIDs 引用了但未找到对应 runs/<id>/engine-state.json 的 ID（不猜测其状态）。
	MissingRunIDs []string `json:"missingRunIds,omitempty"`
}

// EngineRunListing 是一个持久 run 的真实只读摘要（来自 runs/<id>/engine-state.json 的 run 对象）。
type EngineRunListing struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"sessionId"`
	State      string    `json:"state"`
	Finished   bool      `json:"finished"`
	NeedsHuman bool      `json:"needsHuman"`
	Reason     string    `json:"reason"`
	CreatedAt  time.Time `json:"createdAt"`
	StepCount  int       `json:"stepCount"`
}

// ReadEngineSessions 只读读取 dataRoot 下持久化的 engine 会话与 run 列表；不启动 Engine/不取锁/无写副作用。
//
// dataRoot 为空时使用 DefaultEngineDataRoot()。缺失的 dataRoot/sessions/runs 目录返回空列表（不创建目录）；
// 但 dataRoot 本身存在且不是目录时返回带真实路径的错误（不能把普通文件下的 sessions/runs 当作缺失而误报空）。
// 目标文件 JSON 损坏、缺少 id、不可读、重复会话 id、重复 run id 或 run.id 与所在目录名不一致时返回带真实
// 路径的错误（不静默跳过/不伪造）。
// 非目标文件（临时文件、*.bak、非 .json、子目录、其他文件）与尚未落盘的 runs/<id>/engine-state.json 跳过。
// 无对应会话记录的 run 列在 OrphanRuns（session-missing），不丢弃。
func ReadEngineSessions(dataRoot string) (EngineSessionsListing, error) {
	root := strings.TrimSpace(dataRoot)
	if root == "" {
		var err error
		root, err = DefaultEngineDataRoot()
		if err != nil {
			return EngineSessionsListing{}, err
		}
	}
	root = filepath.Clean(root)
	listing := EngineSessionsListing{
		DataRoot: root, Sessions: []EngineSessionListing{}, OrphanRuns: []EngineRunListing{},
	}
	// 先确认 dataRoot 本身：缺失→空；存在但不是目录（如普通文件）→明确报错。
	// Windows 下对普通文件下的 sessions/runs 做 Stat 会得到 not-exist，若只看子目录会把损坏根误判为空数据根。
	rootInfo, serr := os.Stat(root)
	switch {
	case errors.Is(serr, os.ErrNotExist):
		return listing, nil
	case serr != nil:
		return listing, fmt.Errorf("workbench: 读取 engine 数据根 %s 失败: %w", root, serr)
	case !rootInfo.IsDir():
		return listing, fmt.Errorf("workbench: engine 数据根 %s 存在但不是目录", root)
	}

	sessionsDir := filepath.Join(root, "sessions")
	sessEntries, err := readEngineSessionsDir(sessionsDir, "持久会话")
	if err != nil {
		return listing, err
	}
	sessions := make(map[string]engine.SessionState)
	sessionFiles := make(map[string]string)
	for _, de := range sessEntries {
		// 只认 sessions/<id>.json；跳过目录、隐藏/临时文件（Engine 原子写的 .tmp-engine-*）与 *.bak、非 .json。
		if de.IsDir() || strings.HasPrefix(de.Name(), ".") || filepath.Ext(de.Name()) != ".json" {
			continue
		}
		p := filepath.Join(sessionsDir, de.Name())
		raw, rerr := readFileForSessions(p)
		if rerr != nil {
			return listing, fmt.Errorf("workbench: 读取持久会话文件 %s 失败: %w", p, rerr)
		}
		var sess engine.SessionState
		if jerr := json.Unmarshal(raw, &sess); jerr != nil {
			return listing, fmt.Errorf("workbench: 解析持久会话文件 %s 失败: %w", p, jerr)
		}
		if strings.TrimSpace(sess.ID) == "" {
			return listing, fmt.Errorf("workbench: 持久会话文件 %s 缺少会话 id", p)
		}
		if prev, dup := sessionFiles[sess.ID]; dup {
			return listing, fmt.Errorf("workbench: 持久会话 id %q 重复（%s 与 %s）", sess.ID, prev, p)
		}
		sessionFiles[sess.ID] = p
		sessions[sess.ID] = sess
	}

	runsDir := filepath.Join(root, "runs")
	runEntries, err := readEngineSessionsDir(runsDir, "持久 run")
	if err != nil {
		return listing, err
	}
	type persistedRunFile struct {
		path    string
		dirName string
		run     engine.RunState
	}
	persistedFiles := make([]persistedRunFile, 0, len(runEntries))
	runFiles := make(map[string]string)
	for _, de := range runEntries {
		if !de.IsDir() {
			continue
		}
		p := filepath.Join(runsDir, de.Name(), "engine-state.json")
		raw, rerr := readFileForSessions(p)
		if errors.Is(rerr, os.ErrNotExist) {
			// run 目录尚在创建/首次落盘窗口或本来就没有状态文件：按未落盘跳过，不报损坏、不伪造。
			continue
		}
		if rerr != nil {
			return listing, fmt.Errorf("workbench: 读取持久 run 状态文件 %s 失败: %w", p, rerr)
		}
		var payload struct {
			Run *engine.RunState `json:"run"`
		}
		if jerr := json.Unmarshal(raw, &payload); jerr != nil {
			return listing, fmt.Errorf("workbench: 解析持久 run 状态文件 %s 失败: %w", p, jerr)
		}
		if payload.Run == nil || strings.TrimSpace(payload.Run.ID) == "" {
			return listing, fmt.Errorf("workbench: 持久 run 状态文件 %s 缺少 run 对象/id", p)
		}
		// 先做跨文件重复 run id 检查（重复时给出双方真实路径），再核对 run.id 与所在目录名一致。
		if prev, dup := runFiles[payload.Run.ID]; dup {
			return listing, fmt.Errorf("workbench: 持久 run id %q 重复（%s 与 %s）", payload.Run.ID, prev, p)
		}
		runFiles[payload.Run.ID] = p
		persistedFiles = append(persistedFiles, persistedRunFile{path: p, dirName: de.Name(), run: *payload.Run})
	}
	for _, f := range persistedFiles {
		if f.run.ID != f.dirName {
			return listing, fmt.Errorf("workbench: 持久 run 状态文件 %s 的 run.id=%q 与目录名 %q 不一致", f.path, f.run.ID, f.dirName)
		}
	}
	persistedRuns := make([]engine.RunState, 0, len(persistedFiles))
	for _, f := range persistedFiles {
		persistedRuns = append(persistedRuns, f.run)
	}

	bySession := make(map[string][]EngineRunListing)
	knownRunIDs := make(map[string]struct{}, len(persistedRuns))
	orphans := make([]EngineRunListing, 0)
	for _, r := range persistedRuns {
		item := EngineRunListing{
			ID: r.ID, SessionID: r.SessionID, State: r.State, Finished: r.Finished,
			NeedsHuman: r.NeedsHuman, Reason: r.Reason, CreatedAt: r.CreatedAt,
			StepCount: len(r.Steps),
		}
		knownRunIDs[r.ID] = struct{}{}
		if _, ok := sessions[r.SessionID]; ok {
			bySession[r.SessionID] = append(bySession[r.SessionID], item)
		} else {
			orphans = append(orphans, item)
		}
	}

	ids := make([]string, 0, len(sessions))
	for id := range sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		sess := sessions[id]
		runs := bySession[id]
		sortEngineRunListings(runs)
		if runs == nil {
			runs = []EngineRunListing{}
		}
		missing := make([]string, 0)
		for _, rid := range sess.RunIDs {
			if _, ok := knownRunIDs[rid]; !ok {
				missing = append(missing, rid)
			}
		}
		listing.Sessions = append(listing.Sessions, EngineSessionListing{
			ID: sess.ID, Dir: sess.Dir, DefaultRole: sess.DefaultRole, Frozen: sess.Frozen,
			Closed: sess.Closed, RunIDs: append([]string(nil), sess.RunIDs...), Runs: runs,
			MissingRunIDs: missing,
		})
	}
	sortEngineRunListings(orphans)
	listing.OrphanRuns = orphans
	return listing, nil
}

// readEngineSessionsDir 只读列出 sessions/ 或 runs/ 目录：缺失返回 nil（按空处理）；存在但不是目录
// 明确报错（Windows 的 os.ReadDir 在路径为普通文件时可能返回空列表/nil，不能据此误判为空数据根）。
func readEngineSessionsDir(path, label string) ([]os.DirEntry, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("workbench: 读取%s目录 %s 失败: %w", label, path, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("workbench: %s路径 %s 存在但不是目录", label, path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fmt.Errorf("workbench: 读取%s目录 %s 失败: %w", label, path, err)
	}
	return entries, nil
}

// sortEngineRunListings 按 CreatedAt 升序、同 CreatedAt 按 ID 升序稳定排序（不依赖 map 遍历顺序）。
func sortEngineRunListings(runs []EngineRunListing) {
	sort.SliceStable(runs, func(i, j int) bool {
		if !runs[i].CreatedAt.Equal(runs[j].CreatedAt) {
			return runs[i].CreatedAt.Before(runs[j].CreatedAt)
		}
		return runs[i].ID < runs[j].ID
	})
}
