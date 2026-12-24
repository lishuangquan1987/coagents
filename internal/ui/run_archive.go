package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"coagents/internal/agent"
)

// runArchiveVersion 是 <GlobalDir>/runs/<runID>/run.json 的归档格式版本；
// 读取到其它版本按无效归档跳过，绝不按当前格式猜测恢复。
const runArchiveVersion = 1

// runInterruptedNotice 是重开时对上次进程退出时仍未终态（running/cancelling）运行的诚实说明：
// 不声称已停止，不自动重跑，也不把取消请求当作停止证据。
const runInterruptedNotice = "上次运行在应用重启时中断，停止未证实，不会自动重跑"

const (
	// maxReportedNotices 限制 Notice 中逐条列出的归档告警数量，其余以摘要计数，避免海量损坏归档撑爆 UI 文案。
	maxReportedNotices = 8
	// maxNoticeRunes 限制单条投影 Notice 的字符上限（超长截断并保留标记）。
	maxNoticeRunes = 2000
	// atomicRenameAttempts 是 Windows 上遇到共享冲突/拒绝访问时 rename 的最大尝试次数（含首次）。
	atomicRenameAttempts = 25
	// eventLogSyncEvery 是 events.jsonl 批量 fsync 的间隔条数；终态 run.json 原子落盘始终包含完整事件，是最终权威。
	eventLogSyncEvery = 32
)

// atomicRenameAttempts 只重试目标文件被其它读者短暂持有的错误码；其它 rename 错误立即返回。
// 数值来自 Windows 系统错误码，使用数值而非平台专用常量以保持三端可编译。
const (
	winErrorAccessDenied     = 5  // ERROR_ACCESS_DENIED
	winErrorSharingViolation = 32 // ERROR_SHARING_VIOLATION
	winErrorLockViolation    = 33 // ERROR_LOCK_VIOLATION
)

// runArchive 是单个 run 的持久归档：<GlobalDir>/runs/<runID>/run.json 保存会话冻结快照、
// RunProjection 快照（含 Events 与停止事实）与起止时间；同目录 prompt.txt 保存逐字节原文；
// events.jsonl 是运行中事件的追加日志（每行一个 JSON 事件），用于进程在 run 终态落盘前崩溃时补齐最新事件。
// run.json 只在启动/取消/取消事实回写/终态等状态迁移时原子重写，不在每条事件上重写；终态 run.json
// 包含完整 Events（最终权威），events.jsonl 仅补足比快照更新的已确认事件。归档是「重开可读」的唯一来源：
// 恢复只读它，不重新探测驱动、不调用模型、不自动重跑。
//
// 多进程约束：LocalEngine 假定同一 GlobalDir 由单一进程写入（无跨进程锁/租约）；多个进程共用同一
// GlobalDir 同时运行会互相覆盖 run/session 归档，需由调用方保证单实例或后续引入跨进程锁。
type runArchive struct {
	Version   int               `json:"version"`
	RunID     string            `json:"runId"`
	Seq       uint64            `json:"seq"`
	StartedAt time.Time         `json:"startedAt"`
	UpdatedAt time.Time         `json:"updatedAt"`
	Session   runArchiveSession `json:"session"`
	Run       RunProjection     `json:"run"`
}

// runArchiveSession 是归档时的会话冻结快照；重开时据此恢复会话（Frozen 恒为 true，
// 因为能归档 run 的会话必然已冻结）。
type runArchiveSession struct {
	ID            string `json:"id"`
	Dir           string `json:"dir"`
	Frozen        bool   `json:"frozen"`
	DefaultRole   string `json:"defaultRole"`
	Model         string `json:"model"`
	DriverID      string `json:"driverId"`
	FrozenSummary string `json:"frozenSummary"`
	BackendSessID string `json:"backendSessId"`
	Closed        bool   `json:"closed"`
}

// runArchiveEvent 是 events.jsonl 的一行：EventSummary 的内容字段 + 追加时间（供追溯）。
// Text 与 run.json.Run.Events 中同序事件一致（已含工具前缀），kind 必须非空，否则视为损坏行。
type runArchiveEvent struct {
	Seq        int       `json:"seq"`
	Kind       string    `json:"kind"`
	Text       string    `json:"text"`
	Tool       string    `json:"tool,omitempty"`
	Truncated  bool      `json:"truncated,omitempty"`
	RecordedAt time.Time `json:"recordedAt"`
}

// runArchiveClock 记录本进程内 run 的起止时间，仅用于归档排序（会话按最近更新时间、群聊按开始时间）。
type runArchiveClock struct {
	startedAt time.Time
	updatedAt time.Time
}

// restoredRun 是构造时从归档恢复出的单个 run 只读快照（含非该会话最新的历史 run），
// 供 M3SessionDetail 在不依赖内存事件的情况下打开恢复 run 的详情。
type restoredRun struct {
	sessionID string
	dir       string
	role      string
	run       RunProjection
}

// archiveCompletion 是单 run 终态归档落盘的完成信号：runLoop 在终态快照写入（成功或失败）后关闭 done，
// RunTurn 等待它以保证返回时磁盘归档已是终态（或如实返回归档失败）。
type archiveCompletion struct {
	done chan struct{}
	err  error
}

func cloneRunProjection(r RunProjection) RunProjection {
	cp := r
	cp.Events = append([]EventSummary(nil), r.Events...)
	return cp
}

// clipNotice 把单条 Notice 限制在上限内，超长时截断并附加明确标记。
func clipNotice(s string) string {
	runes := []rune(s)
	if len(runes) <= maxNoticeRunes {
		return s
	}
	return string(runes[:maxNoticeRunes]) + "…（告警过长已截断）"
}

// joinNotices 把多条告警拼成单条 Notice：最多逐条列出 maxReportedNotices 条，其余汇总计数，并整体限长。
func joinNotices(notices []string) string {
	if len(notices) == 0 {
		return ""
	}
	shown := notices
	omitted := 0
	if len(shown) > maxReportedNotices {
		omitted = len(shown) - maxReportedNotices
		shown = shown[:maxReportedNotices]
	}
	parts := append([]string(nil), shown...)
	if omitted > 0 {
		parts = append(parts, fmt.Sprintf("另有 %d 条归档告警未列出", omitted))
	}
	return clipNotice(strings.Join(parts, "；"))
}

// archiveFailureNotice 构造归档失败时写入 UI Notice 的可读说明（指明 run 与原因，不声称已保存）。
func archiveFailureNotice(runID string, err error) string {
	return clipNotice(fmt.Sprintf("run %s 归档写入失败，最新状态未保存到磁盘: %v", runID, err))
}

// eventLogFailureNotice 构造事件日志追加失败的可读说明：事件仍在内存中，终态归档仍会包含完整事件（若终态写入成功）。
func eventLogFailureNotice(runID string, err error) string {
	return clipNotice(fmt.Sprintf("run %s 的事件日志追加失败，该事件仅保留在内存/终态归档中: %v", runID, err))
}

// saveTrackedBaseNoticeLocked 在没有任何跟踪告警时保存当前 Notice，作为全部告警清除后要还原的“此前提示”。
// 调用方必须持 e.mu。
func (e *LocalEngine) saveTrackedBaseNoticeLocked() {
	if e.archiveErrNotice == "" && e.eventLogErrNotice == "" && !e.trackedBaseSaved {
		e.trackedBaseNotice = e.proj.Notice
		e.trackedBaseSaved = true
	}
}

// setArchiveFailureNoticeLocked 记录归档瞬时失败告警；调用方必须持 e.mu。
func (e *LocalEngine) setArchiveFailureNoticeLocked(runID string, err error) {
	e.saveTrackedBaseNoticeLocked()
	e.archiveErrNotice = archiveFailureNotice(runID, err)
	e.archiveErrRunID = runID
	e.proj.Notice = e.archiveErrNotice
}

// clearArchiveFailureNoticeLocked 在同一 run 后续归档成功后清除对应告警；调用方必须持 e.mu。
func (e *LocalEngine) clearArchiveFailureNoticeLocked(runID string) {
	if e.archiveErrNotice == "" || e.archiveErrRunID != runID {
		return
	}
	removed := e.archiveErrNotice
	e.archiveErrNotice, e.archiveErrRunID = "", ""
	e.afterTrackedNoticeClearedLocked(removed)
}

// setEventLogFailureNoticeLocked 记录事件日志瞬时失败告警；调用方必须持 e.mu。
func (e *LocalEngine) setEventLogFailureNoticeLocked(runID string, err error) {
	e.saveTrackedBaseNoticeLocked()
	e.eventLogErrNotice = eventLogFailureNotice(runID, err)
	e.eventLogErrRunID = runID
	e.proj.Notice = e.eventLogErrNotice
}

// clearEventLogFailureNoticeLocked 在同一 run 后续事件追加成功后清除对应告警；调用方必须持 e.mu。
func (e *LocalEngine) clearEventLogFailureNoticeLocked(runID string) {
	if e.eventLogErrNotice == "" || e.eventLogErrRunID != runID {
		return
	}
	removed := e.eventLogErrNotice
	e.eventLogErrNotice, e.eventLogErrRunID = "", ""
	e.afterTrackedNoticeClearedLocked(removed)
}

// afterTrackedNoticeClearedLocked 在清除一类告警后重算 Notice：还有其它跟踪告警则显示它；
// 全部清除时，仅当当前 Notice 仍是被清除的那条告警才还原“此前提示”，不覆盖期间出现的其它告警。调用方必须持 e.mu。
func (e *LocalEngine) afterTrackedNoticeClearedLocked(removed string) {
	switch {
	case e.eventLogErrNotice != "":
		e.proj.Notice = e.eventLogErrNotice
		return
	case e.archiveErrNotice != "":
		e.proj.Notice = e.archiveErrNotice
		return
	}
	if e.trackedBaseSaved {
		if e.proj.Notice == removed {
			e.proj.Notice = e.trackedBaseNotice
		}
		e.trackedBaseSaved = false
		e.trackedBaseNotice = ""
	}
}

// retryableRenameError 判断是否为 Windows 上因其它读者短暂持有目标文件导致的 rename 临时失败
// （拒绝访问/共享冲突/锁冲突）。POSIX 上 rename 可原子替换被打开的文件，不需要也不重试。
func retryableRenameError(err error) bool {
	if err == nil || runtime.GOOS != "windows" {
		return false
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch uintptr(errno) {
	case winErrorAccessDenied, winErrorSharingViolation, winErrorLockViolation:
		return true
	default:
		return false
	}
}

// renameFileWithRetry 原子重命名临时文件到目标路径。Windows 上目标文件被读者短暂打开时 Rename 会返回
// 共享冲突/拒绝访问；只对这类可重试错误做有限退避（10ms 起、每次 +5ms、上限 50ms、最多 atomicRenameAttempts 次），
// 不重写临时文件，其它错误立即返回。读者释放句柄后下一次重试即可成功。
func renameFileWithRetry(tmpName, path string) error {
	delay := 10 * time.Millisecond
	var err error
	for attempt := 1; ; attempt++ {
		err = os.Rename(tmpName, path)
		if err == nil {
			return nil
		}
		if !retryableRenameError(err) || attempt >= atomicRenameAttempts {
			return err
		}
		time.Sleep(delay)
		if delay < 50*time.Millisecond {
			delay += 5 * time.Millisecond
			if delay > 50*time.Millisecond {
				delay = 50 * time.Millisecond
			}
		}
	}
}

// writeFileAtomic 在 dir 内创建临时文件，写入并 Sync 后原子重命名到 path（目录 0700、文件 perm）。
// 临时文件与目标同目录，失败时清理临时文件，不留下半写入的目标或 .tmp 残留；
// Windows 上目标被读者短暂占用时由 renameFileWithRetry 有限重试。
func writeFileAtomic(dir, pattern, path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建归档目录: %w", err)
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置文件权限: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入文件: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("同步文件: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭文件: %w", err)
	}
	if err := renameFileWithRetry(tmpName, path); err != nil {
		return fmt.Errorf("落盘文件: %w", err)
	}
	removeTmp = false
	return nil
}

func (e *LocalEngine) runArchivePath(runID string) string {
	return filepath.Join(e.globalDir, "runs", runID, "run.json")
}

func (e *LocalEngine) runEventsPath(runID string) string {
	return filepath.Join(e.globalDir, "runs", runID, "events.jsonl")
}

// snapshotRunLocked 在持 e.mu 时深拷贝指定会话当前 run 与会话快照，并分配递增的归档序号；
// 只做内存拷贝与时间读取，不执行磁盘 IO。runID 不是该会话当前 run 时返回 false。
func (e *LocalEngine) snapshotRunLocked(s *localSession, runID string) (runArchive, bool) {
	if s == nil || s.proj.Run == nil || s.proj.Run.RunID != runID {
		return runArchive{}, false
	}
	now := time.Now().UTC()
	if e.runClocks == nil {
		e.runClocks = map[string]runArchiveClock{}
	}
	if e.archiveSeq == nil {
		e.archiveSeq = map[string]uint64{}
	}
	clock := e.runClocks[runID]
	if clock.startedAt.IsZero() {
		clock.startedAt = now
	}
	clock.updatedAt = now
	e.runClocks[runID] = clock
	e.archiveSeq[runID]++
	return runArchive{
		Version: runArchiveVersion, RunID: runID, Seq: e.archiveSeq[runID],
		StartedAt: clock.startedAt, UpdatedAt: clock.updatedAt,
		Session: runArchiveSession{
			ID: s.proj.ID, Dir: s.proj.Dir, Frozen: s.proj.Frozen,
			DefaultRole: s.proj.DefaultRole, Model: s.proj.Model, DriverID: s.proj.DriverID,
			FrozenSummary: s.proj.FrozenSummary, BackendSessID: s.proj.BackendSessID, Closed: s.proj.Closed,
		},
		Run: cloneRunProjection(*s.proj.Run),
	}, true
}

// writeRunArchiveSnapshot 原子写入一份 run.json 快照，按 Seq 保证较旧快照不会覆盖已落盘的更新状态
// （runLoop、取消 goroutine 等可能在锁外并发写入）。不要求持 e.mu；调用方保证不持 archiveMu。
func (e *LocalEngine) writeRunArchiveSnapshot(a runArchive) error {
	data, err := json.MarshalIndent(&a, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 run 归档: %w", err)
	}
	path := e.runArchivePath(a.RunID)
	e.archiveMu.Lock()
	defer e.archiveMu.Unlock()
	if e.archiveWritten == nil {
		e.archiveWritten = map[string]uint64{}
	}
	if a.Seq <= e.archiveWritten[a.RunID] {
		return nil
	}
	var werr error
	if e.writeRunArchiveFile != nil {
		werr = e.writeRunArchiveFile(path, data)
	} else {
		werr = writeFileAtomic(filepath.Dir(path), ".run-*.tmp", path, data, 0o600)
	}
	if werr != nil {
		return fmt.Errorf("写入 %s: %w", path, werr)
	}
	e.archiveWritten[a.RunID] = a.Seq
	return nil
}

// persistRunSnapshot 写入一份 run 快照（启动/取消/取消事实/终态）：成功时清除同一 run 先前的归档失败告警，
// 失败时保留内存事实并把可读错误写入 proj.Notice，绝不静默吞掉或假装保存成功。返回写入错误供终态完成信号使用。
func (e *LocalEngine) persistRunSnapshot(a runArchive) error {
	err := e.writeRunArchiveSnapshot(a)
	e.mu.Lock()
	if err != nil {
		e.setArchiveFailureNoticeLocked(a.RunID, err)
	} else {
		e.clearArchiveFailureNoticeLocked(a.RunID)
	}
	e.mu.Unlock()
	// 终态快照已包含完整 Events；关闭 events.jsonl 追加句柄（cancel/cancelling 等中间状态继续复用句柄追加事件）。
	if a.Run.Status != "running" && a.Run.Status != "cancelling" {
		e.closeRunEventLog(a.RunID)
	}
	return err
}

// appendRunEventLog 把单条事件以一行 JSON 追加到 <runs>/<runID>/events.jsonl（0600，O_APPEND），
// 不重写整个 run.json：同一 run 复用同一追加句柄（见 eventLogs），每条事件只做一次 Write，O(1)；
// 每 eventLogSyncEvery 条批量 fsync 一次，终态 run.json 原子包含完整 Events 并 fsync 作为最终权威。
// 进程在运行中崩溃时，已写入系统缓存的 events.jsonl 行可在下次 loadRunsLocked 时补齐快照未包含的较新事件。
// 写入失败时关闭并丢弃该句柄（下次重新打开重试），错误由调用方写入可读 Notice。
func (e *LocalEngine) appendRunEventLog(runID string, ev EventSummary, recordedAt time.Time, syncNow bool) error {
	if !safeRunID(runID) {
		return fmt.Errorf("非法的 runID %q", runID)
	}
	line, err := json.Marshal(runArchiveEvent{
		Seq: ev.Seq, Kind: ev.Kind, Text: ev.Text, Tool: ev.Tool, Truncated: ev.Truncated, RecordedAt: recordedAt,
	})
	if err != nil {
		return fmt.Errorf("编码事件日志: %w", err)
	}
	line = append(line, '\n')
	path := e.runEventsPath(runID)
	e.eventLogMu.Lock()
	defer e.eventLogMu.Unlock()
	if e.eventLogs == nil {
		e.eventLogs = map[string]*os.File{}
	}
	f := e.eventLogs[runID]
	if f == nil {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("创建事件日志目录: %w", err)
		}
		opened, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return fmt.Errorf("打开事件日志: %w", err)
		}
		f = opened
		e.eventLogs[runID] = f
	}
	n, werr := f.Write(line)
	if werr == nil && n != len(line) {
		werr = fmt.Errorf("事件日志仅写入 %d/%d 字节", n, len(line))
	}
	if syncNow && werr == nil {
		if serr := f.Sync(); serr != nil {
			werr = fmt.Errorf("同步事件日志: %w", serr)
		}
	}
	if werr != nil {
		// 写/同步失败的句柄状态未知：关闭并丢弃，下一次追加重新打开文件（O_APPEND）重试。
		_ = f.Close()
		delete(e.eventLogs, runID)
		return fmt.Errorf("追加事件日志: %w", werr)
	}
	return nil
}

// closeRunEventLog 关闭并移除指定 run 的追加句柄（幂等）；终态落盘后或 runLoop 退出时调用。
func (e *LocalEngine) closeRunEventLog(runID string) {
	e.eventLogMu.Lock()
	if f := e.eventLogs[runID]; f != nil {
		_ = f.Close()
		delete(e.eventLogs, runID)
	}
	e.eventLogMu.Unlock()
}

// closeAllEventLogs 关闭全部追加句柄；用于测试收尾清理（避免 Windows 上临时目录被打开句柄占用）。
func (e *LocalEngine) closeAllEventLogs() {
	e.eventLogMu.Lock()
	for runID, f := range e.eventLogs {
		_ = f.Close()
		delete(e.eventLogs, runID)
	}
	e.eventLogMu.Unlock()
}

// readRunEventLog 读取 events.jsonl 的完整有效前缀：遇到截断/无法解析/缺少 kind 的行即停止，
// 其后的行一律不采信（不跳过损坏行再拼接后续内容）；返回已确认事件与可读问题说明。
// 文件不存在返回空事件、空问题、nil 错误。
func readRunEventLog(path string) (events []EventSummary, problem string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("读取 events.jsonl: %w", err)
	}
	for i, raw := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var le runArchiveEvent
		if err := json.Unmarshal(raw, &le); err != nil {
			return events, fmt.Sprintf("第 %d 行无法解析: %v", i+1, err), nil
		}
		if le.Kind == "" {
			return events, fmt.Sprintf("第 %d 行缺少 kind", i+1), nil
		}
		events = append(events, EventSummary{Seq: le.Seq, Kind: le.Kind, Text: le.Text, Tool: le.Tool, Truncated: le.Truncated})
	}
	return events, "", nil
}

// mergeArchivedEvents 用 events.jsonl 中比 run.json 更新的事件补齐快照事件（只追加、不重复、不改写既有事件）。
// 补齐部分按 appendEvent 同一规则把 text 事件累加进 Final，使运行中崩溃的 run 恢复时也能保留已归档的部分输出；
// 终态快照若已包含全部事件则不改任何字段。
func mergeArchivedEvents(a *runArchive, logEvents []EventSummary) {
	if len(logEvents) <= len(a.Run.Events) {
		return
	}
	extra := logEvents[len(a.Run.Events):]
	a.Run.Events = append(append([]EventSummary(nil), a.Run.Events...), extra...)
	for _, ev := range extra {
		if ev.Kind == string(agent.EventText) && ev.Text != "" {
			a.Run.Final += ev.Text
		}
	}
}

// registerRunArchiveCompletion 为 run 注册终态归档完成信号；必须在启动 runLoop 之前调用。
func (e *LocalEngine) registerRunArchiveCompletion(runID string) {
	e.archiveDoneMu.Lock()
	if e.archiveDone == nil {
		e.archiveDone = map[string]*archiveCompletion{}
	}
	e.archiveDone[runID] = &archiveCompletion{done: make(chan struct{})}
	e.archiveDoneMu.Unlock()
}

// signalRunArchiveFinal 在 runLoop 完成终态归档写入（成功或失败）后发出完成信号；每个 run 只调用一次。
func (e *LocalEngine) signalRunArchiveFinal(runID string, err error) {
	e.archiveDoneMu.Lock()
	c := e.archiveDone[runID]
	if c != nil {
		c.err = err
		close(c.done)
	}
	e.archiveDoneMu.Unlock()
}

// waitRunArchiveFinal 等待 run 的终态归档完成信号并返回其写入结果；没有信号（非 startRun 启动的 run）返回错误。
func (e *LocalEngine) waitRunArchiveFinal(runID string) error {
	e.archiveDoneMu.Lock()
	c := e.archiveDone[runID]
	e.archiveDoneMu.Unlock()
	if c == nil {
		return fmt.Errorf("run %s 缺少终态归档完成信号", runID)
	}
	<-c.done
	return c.err
}

// readPromptArchive 读取归档 prompt 原文（不裁剪、不改行尾）。
func (e *LocalEngine) readPromptArchive(runID string) (string, error) {
	path, ok := e.promptPath(runID)
	if !ok {
		return "", fmt.Errorf("非法的 runID %q", runID)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// knownRunStatus 是归档允许的运行状态集合：本引擎产生的 running/cancelling/completed/failed/cancelled，
// 以及兼容的 succeeded 与已归一化的 interrupted；其它未知状态按损坏归档明确跳过，不猜测语义。
func knownRunStatus(status string) bool {
	switch status {
	case "running", "cancelling", "completed", "succeeded", "failed", "cancelled", "interrupted":
		return true
	default:
		return false
	}
}

// readRunArchive 读取并校验单个 run 归档：版本不符、runId 与目录不一致、session.id 非法（path 安全字符集）、
// 缺少关键字段、未知 run.status 或缺起止时间戳均按无效归档拒绝（调用方记录 Notice 并跳过）。
func readRunArchive(dir, runID string) (runArchive, error) {
	b, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		return runArchive{}, fmt.Errorf("读取 run.json: %w", err)
	}
	var a runArchive
	if err := json.Unmarshal(b, &a); err != nil {
		return runArchive{}, fmt.Errorf("解析 run.json: %w", err)
	}
	switch {
	case a.Version != runArchiveVersion:
		return runArchive{}, fmt.Errorf("不支持的归档版本 %d", a.Version)
	case a.RunID == "":
		return runArchive{}, errors.New("缺少 runId")
	case a.RunID != runID:
		return runArchive{}, fmt.Errorf("runId %q 与目录名不一致", a.RunID)
	case a.Run.RunID == "":
		return runArchive{}, errors.New("缺少 run.runId")
	case a.Run.RunID != a.RunID:
		return runArchive{}, fmt.Errorf("run.runId %q 与 runId 不一致", a.Run.RunID)
	case a.Session.ID == "":
		return runArchive{}, errors.New("缺少 session.id")
	case !safeRunID(a.Session.ID):
		return runArchive{}, fmt.Errorf("session.id %q 含非法字符", a.Session.ID)
	case a.Session.Dir == "":
		return runArchive{}, errors.New("缺少 session.dir")
	case a.Session.DefaultRole == "":
		return runArchive{}, errors.New("缺少 session.defaultRole")
	case a.Run.Status == "":
		return runArchive{}, errors.New("缺少 run.status")
	case !knownRunStatus(a.Run.Status):
		return runArchive{}, fmt.Errorf("未知的 run.status %q", a.Run.Status)
	case a.StartedAt.IsZero():
		return runArchive{}, errors.New("缺少 startedAt")
	case a.UpdatedAt.IsZero():
		return runArchive{}, errors.New("缺少 updatedAt")
	}
	return a, nil
}

func archiveStartedAt(a runArchive) time.Time { return a.StartedAt }
func archiveUpdatedAt(a runArchive) time.Time { return a.UpdatedAt }

func archiveRunBefore(a, b runArchive) bool {
	as, bs := archiveStartedAt(a), archiveStartedAt(b)
	if !as.Equal(bs) {
		return as.Before(bs)
	}
	au, bu := archiveUpdatedAt(a), archiveUpdatedAt(b)
	if !au.Equal(bu) {
		return au.Before(bu)
	}
	return a.RunID < b.RunID
}

func archiveRunNewer(a, b runArchive) bool {
	au, bu := archiveUpdatedAt(a), archiveUpdatedAt(b)
	if !au.Equal(bu) {
		return au.After(bu)
	}
	as, bs := archiveStartedAt(a), archiveStartedAt(b)
	if !as.Equal(bs) {
		return as.After(bs)
	}
	return a.RunID > b.RunID
}

// sessionSeqNumber 解析本引擎生成的 ws-<n> 会话 ID，重开后新会话从最大序号之后继续，避免 ID 冲突。
func sessionSeqNumber(sessionID string) (int, bool) {
	rest, ok := strings.CutPrefix(sessionID, "ws-")
	if !ok || rest == "" {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// runNoFinalSummary 是无 Final 的恢复 run 的诚实系统说明：明确没有最终回答并给出状态/错误，不伪造成员回答。
func runNoFinalSummary(r RunProjection) string {
	msg := fmt.Sprintf("本次运行未产生最终回答（状态：%s）", r.Status)
	if r.Err != "" {
		msg += "；错误：" + r.Err
	}
	return msg
}

// loadRunsLocked 从 <GlobalDir>/runs/*/run.json（并用同目录 events.jsonl 补齐较新事件）恢复会话、
// 各会话最新 run 与各恢复会话的群聊历史。只做只读文件访问：不启动驱动/模型/探测/自动重跑。
// 损坏、缺字段、非法目录名/session.id、未知状态、缺时间戳或 runId 不一致的归档逐个跳过并写入可读 Notice，
// 不影响其它归档；events.jsonl 的损坏行及其后续行被忽略并记 Notice，run.json 仍有效时仍恢复该 run。
// 归档状态为 running/cancelling 的 run 标为 interrupted，保留已记录的停止事实（不补真），并写入明确 Err/Notice。
func (e *LocalEngine) loadRunsLocked() {
	runsDir := filepath.Join(e.globalDir, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			e.proj.Notice = clipNotice(fmt.Sprintf("读取 run 归档目录失败，未恢复历史会话：%v", err))
		}
		return
	}
	if e.restoredRuns == nil {
		e.restoredRuns = map[string]restoredRun{}
	}
	if e.reopenFeeds == nil {
		e.reopenFeeds = map[string][]Message{}
	}
	var notices []string
	var archives []runArchive
	interrupted := map[string]bool{}
	for _, ent := range entries {
		name := ent.Name()
		if !ent.IsDir() {
			// runs 下的普通文件不是 run 归档（例如用户误放的文件），不参与恢复也不当作损坏归档报告。
			continue
		}
		if !safeRunID(name) {
			notices = append(notices, fmt.Sprintf("跳过非法 run 归档目录 %q", name))
			continue
		}
		dir := filepath.Join(runsDir, name)
		a, rerr := readRunArchive(dir, name)
		if rerr != nil {
			notices = append(notices, fmt.Sprintf("跳过损坏的 run 归档 %q：%v", name, rerr))
			continue
		}
		logEvents, logProblem, logErr := readRunEventLog(filepath.Join(dir, "events.jsonl"))
		if logErr != nil {
			notices = append(notices, fmt.Sprintf("run %s 的 events.jsonl 不可读，仅使用 run.json 快照事件：%v", a.RunID, logErr))
		} else if logProblem != "" {
			notices = append(notices, fmt.Sprintf("run %s 的 events.jsonl 损坏（%s），已忽略该行及其后内容，保留此前 %d 条完整事件", a.RunID, logProblem, len(logEvents)))
		}
		mergeArchivedEvents(&a, logEvents)
		if a.Run.Status == "running" || a.Run.Status == "cancelling" {
			// 上次进程退出时还未终态：取消请求/输出关闭等已记录事实原样保留，但不伪造停止证据，也不保持可取消的运行态。
			a.Run.Status = "interrupted"
			a.Run.Stopped = false
			interrupted[a.RunID] = true
			if a.Run.Err == "" {
				a.Run.Err = runInterruptedNotice
			} else {
				a.Run.Err += "；" + runInterruptedNotice
			}
			notices = append(notices, fmt.Sprintf("run %s 上次运行在应用重启时中断，停止未证实，不会自动重跑", a.RunID))
		}
		archives = append(archives, a)
	}
	if len(archives) == 0 {
		e.proj.Notice = joinNotices(notices)
		return
	}

	bySession := map[string][]runArchive{}
	var sessionIDs []string
	for _, a := range archives {
		sid := a.Session.ID
		if _, seen := bySession[sid]; !seen {
			sessionIDs = append(sessionIDs, sid)
		}
		bySession[sid] = append(bySession[sid], a)
	}
	type restoredSessionEntry struct {
		proj          SessionProjection
		latestUpdated time.Time
		runs          []runArchive
	}
	restored := make([]*restoredSessionEntry, 0, len(sessionIDs))
	for _, sid := range sessionIDs {
		runs := bySession[sid]
		sort.SliceStable(runs, func(i, j int) bool { return archiveRunBefore(runs[i], runs[j]) })
		latest := runs[0]
		for _, a := range runs[1:] {
			if archiveRunNewer(a, latest) {
				latest = a
			}
		}
		sp := SessionProjection{
			ID: sid, Dir: latest.Session.Dir, Frozen: true,
			DefaultRole: latest.Session.DefaultRole, Model: latest.Session.Model,
			DriverID: latest.Session.DriverID, FrozenSummary: latest.Session.FrozenSummary,
			BackendSessID: latest.Session.BackendSessID, Closed: latest.Session.Closed,
		}
		if sp.FrozenSummary == "" {
			sp.FrozenSummary = fmt.Sprintf("默认角色 %s · 驱动 %s · 模型 %s（重开后规则保持冻结）", sp.DefaultRole, sp.DriverID, modelLabel(sp.Model))
		}
		run := cloneRunProjection(latest.Run)
		sp.Run = &run
		restored = append(restored, &restoredSessionEntry{proj: sp, latestUpdated: archiveUpdatedAt(latest), runs: runs})
	}
	// 会话按最近更新时间升序排列（最近的在最后），活动会话取最近更新时间最新的那个。
	sort.SliceStable(restored, func(i, j int) bool {
		a, b := restored[i].latestUpdated, restored[j].latestUpdated
		if !a.Equal(b) {
			return a.Before(b)
		}
		return restored[i].proj.ID < restored[j].proj.ID
	})
	for _, rs := range restored {
		e.sessions[rs.proj.ID] = &localSession{proj: rs.proj}
		e.proj.Sessions = append(e.proj.Sessions, rs.proj)
		for _, a := range rs.runs {
			e.restoredRuns[a.RunID] = restoredRun{
				sessionID: rs.proj.ID, dir: a.Session.Dir,
				role: a.Session.DefaultRole, run: cloneRunProjection(a.Run),
			}
		}
		if n, ok := sessionSeqNumber(rs.proj.ID); ok && n > e.seq {
			e.seq = n
		}
	}
	activeID := restored[len(restored)-1].proj.ID
	e.proj.ActiveSessionID = activeID

	// 按会话恢复群聊历史（只读快照）：每个恢复 run 一条用户原文 + 一条结果或诚实系统说明；
	// 只有当前活动会话的历史会被 M3Controller 取用，NewSession/OpenWorkspace 后的新会话查不到历史。
	for _, rs := range restored {
		var feed []Message
		for _, a := range rs.runs {
			started, updated := archiveStartedAt(a), archiveUpdatedAt(a)
			prompt, perr := e.readPromptArchive(a.RunID)
			if perr != nil || prompt == "" {
				reason := "归档为空"
				if perr != nil {
					reason = perr.Error()
				}
				notices = append(notices, fmt.Sprintf("run %s 的 prompt 原文归档不可读（%s），未恢复该条用户输入", a.RunID, reason))
			} else {
				feed = append(feed, Message{
					ID: "reopen-user-" + a.RunID, RunID: a.RunID, Author: "user", Kind: "user-input",
					Body: prompt, At: started,
				})
			}
			role := a.Session.DefaultRole
			if strings.TrimSpace(a.Run.Final) != "" {
				feed = append(feed, Message{
					ID: "engine-run-" + a.RunID, RunID: a.RunID, Author: role + "." + role, Role: role,
					Kind: "result", Body: a.Run.Final, At: updated,
				})
				if interrupted[a.RunID] {
					// 中断前的部分输出是真实归档内容（不丢弃也不改写），但必须紧跟系统说明其仅为部分输出且停止未证实。
					feed = append(feed, Message{
						ID: "reopen-interrupted-" + a.RunID, RunID: a.RunID, Author: "system", Kind: "system",
						Body: "上次运行在应用重启时中断，停止未证实，不会自动重跑；以上为该 run 已归档的部分输出", At: updated,
					})
				}
			} else {
				feed = append(feed, Message{
					ID: "engine-run-" + a.RunID, RunID: a.RunID, Author: "system", Kind: "system",
					Body: runNoFinalSummary(a.Run), At: updated,
				})
			}
		}
		e.reopenFeeds[rs.proj.ID] = feed
	}
	e.proj.Notice = joinNotices(notices)
}
