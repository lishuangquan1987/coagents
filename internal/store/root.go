// Package store 实现运行审计、意图事务、冻结快照、只读投影与位置恢复。
// 并发与写者模型：Store 假定同一进程内单写者使用；所有持久化变更经互斥串行化，
// 每个写操作先 fsync 追加日志/意图再原子 rename 快照或 meta，不跨进程并发写同一 run。
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"coagents/internal/agent"
)

var (
	// ErrClosed 表示 Store 已关闭。
	ErrClosed = errors.New("store is closed")
	// ErrNeedsHuman 表示事务或恢复必须由人工处理，禁止自动重放副作用。
	ErrNeedsHuman = errors.New("needs human intervention")
	// ErrEffectUnknown 表示外部副作用结果未知，可能与 ErrNeedsHuman 同时包装返回。
	ErrEffectUnknown = errors.New("effect outcome unknown")
	// ErrActionConflict 表示同一 ActionID 被用于不同命令内容摘要。
	ErrActionConflict = errors.New("action ID conflict with different command digest")
	// ErrSnapshotInvalid 表示快照缺失、损坏或 digest 与记录不一致，拒绝恢复。
	ErrSnapshotInvalid = errors.New("snapshot invalid or does not match recorded digest")
	// ErrSnapshotImmutable 表示 run 已冻结，拒绝二次改写规则/编组/成员。
	ErrSnapshotImmutable = errors.New("session rules/group already frozen and immutable")
	// ErrTxFailed 表示 ActionID 对应的历史动作已失败，重放只返回持久化失败记录而不重发 fn。
	ErrTxFailed = errors.New("action previously failed")
	// ErrFeedCorrupt 表示 feed.jsonl 中存在无法解码为非空 FeedMessage 的行，不能当作完整前缀静默读取。
	ErrFeedCorrupt = errors.New("feed.jsonl corrupt")
)

// 事务与动作状态常量。
const (
	// TxIntentSaved 表示意图已 fsync 落盘但尚未允许执行 fn。
	TxIntentSaved = "intent_saved"
	// TxStarted 表示意图已持久化并即将/已经发起外部副作用回调。
	TxStarted = "started"
	// TxEffectObserved 表示外部副作用结果已被观测（与 done 一样视为可幂等返回的终态）。
	TxEffectObserved = "effect_observed"
	// TxEffectUnknown 表示外部副作用结果未确认，禁止盲目重发，需人工处理。
	TxEffectUnknown = "effect_unknown"
	// TxDone 表示动作已完成且结果已持久化。
	TxDone = "done"
	// TxFailed 表示动作已显式失败且失败信息已持久化。
	TxFailed = "failed"
)

// Hooks 提供确定性的故障注入点与提交后通知。
// 故障回调返回 error 会立即中止当前操作并原样返回错误（不吞异常、不回写补偿覆盖），
// 从而模拟对应时刻进程崩溃或磁盘失败。
type Hooks struct {
	// BeforeWriteIntent 在 intent 落盘之前调用。
	BeforeWriteIntent func() error
	// AfterWriteIntent 在首条 intent 写入并 fsync 之后调用。
	AfterWriteIntent func() error
	// AfterEffect 在外部副作用回调 fn 返回成功之后、结果持久化之前调用。
	AfterEffect func() error
	// BeforeAppendJournal 在 events.jsonl 追加写之前调用。
	BeforeAppendJournal func() error
	// AfterAppendJournal 在 events.jsonl 追加写并 fsync 之后、更新投影之前调用。
	AfterAppendJournal func() error
	// BeforeRename 在原子替换目标文件之前调用，参数为目标完整路径。
	BeforeRename func(path string) error
	// AfterRename 在原子替换目标文件之后调用。
	AfterRename func(path string) error
	// OnCommitted 在动作终态结果已持久化并 fsync 之后调用。
	OnCommitted func(status TxStatus)
	// OnProject 在 journal 已落盘且内存投影已推进之后调用。
	OnProject func(proj Projection)
}

// CommandRecord 是 meta.json 中按 command/action ID 记录的幂等账本条目。
type CommandRecord struct {
	ActionID      string    `json:"actionId"`
	CommandDigest string    `json:"commandDigest"`
	State         string    `json:"state"`
	Result        []byte    `json:"result,omitempty"`
	Error         string    `json:"error,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// Tombstone 记录写域或未知效果占位。冻结、续聊与位置恢复都不会释放它。
type Tombstone struct {
	ID         string `json:"id"`
	DomainKind string `json:"domainKind"`
	Identity   string `json:"identity"`
	Resource   string `json:"resource"`
	Reason     string `json:"reason"`
	OwnerRunID string `json:"ownerRunId"`
	Released   bool   `json:"released"`
}

// Meta 持久化在 runs/<runID>/meta.json 中，保存非纯投影可推导的权威事实。
type Meta struct {
	RunID              string                   `json:"runId"`
	State              string                   `json:"state"`
	Frozen             bool                     `json:"frozen"`
	Dir                string                   `json:"dir"`
	Cwd                string                   `json:"cwd"`
	MergeConfig        string                   `json:"mergeConfig"`
	RecoverySource     string                   `json:"recoverySource"`
	FrozenRulesJSON    []byte                   `json:"frozenRulesJson,omitempty"`
	RulesDigest        string                   `json:"rulesDigest"`
	SnapshotID         string                   `json:"snapshotId"`
	SnapshotFile       string                   `json:"snapshotFile"`
	SnapshotSHA256     string                   `json:"snapshotSha256"`
	Group              GroupSpec                `json:"group"`
	DefaultRole        string                   `json:"defaultRole"`
	Members            []MemberSpec             `json:"members"`
	CommandIDs         map[string]CommandRecord `json:"commandIds"`
	ActionIDs          map[string]TxRecord      `json:"actionIds"`
	LastTxSeq          uint64                   `json:"lastTxSeq"`
	LastEventSeq       uint64                   `json:"lastEventSeq"`
	StepStates         map[string]string        `json:"stepStates"`
	FirstStepID        string                   `json:"firstStepId"`
	FirstPromptDigest  string                   `json:"firstPromptDigest"`
	FirstInputRecorded bool                     `json:"firstInputRecorded"`
	Bindings           []agent.SessionBinding   `json:"bindings"`
	Observations       []agent.ModelObserved    `json:"observations"`
	Prompts            map[string]PromptSeal    `json:"prompts"`
	Tombstones         []Tombstone              `json:"tombstones"`
	JournalCorrupt     bool                     `json:"journalCorrupt"`
	JournalCorruptAt   int64                    `json:"journalCorruptAt"`
	JournalCorruptWhy  string                   `json:"journalCorruptWhy"`
	NeedsHuman         bool                     `json:"needsHuman"`
	AuditIncomplete    bool                     `json:"auditIncomplete"`
	InterruptedSteps   []string                 `json:"interruptedSteps"`
	RecoveryNotes      []string                 `json:"recoveryNotes"`
}

// Store 是数据根目录（其下包含 runs/）的持久化句柄。
type Store struct {
	mu   sync.Mutex
	opMu sync.Mutex // 串行化所有 mutating 事务与 journal 追加；读方法只读磁盘或短暂持 mu

	root     string
	hooks    Hooks
	closed   bool
	proj     map[string]Projection // 仅缓存已成功落盘的 journal 前缀投影；OnProject 在锁外触发
	projSize map[string]int64      // 缓存对应的 events.jsonl 字节长度，检测外部/中途追加导致缓存过期
	inflight map[string]chan struct{}
}

// GlobalRoot 返回跨平台一致的全局配置根 ~/.coagents。无法解析主目录时回退到系统配置目录，不拼相对路径。
func GlobalRoot() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".coagents")
	}
	if cfg, err := os.UserConfigDir(); err == nil && cfg != "" {
		return filepath.Join(cfg, "coagents")
	}
	return filepath.Join(os.TempDir(), ".coagents")
}

// DataRoot 返回当前操作系统的运行数据根目录（严格按设计 §14.1 三端表）。
func DataRoot() string {
	env := map[string]string{"APPDATA": os.Getenv("APPDATA")}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		if cfg, cerr := os.UserConfigDir(); cerr == nil && cfg != "" {
			home = filepath.Dir(cfg)
		}
	}
	return DataRootFor(runtime.GOOS, env, home)
}

// DataRootFor 按指定平台规则计算运行数据根（纯函数，便于三端规则测试）。
func DataRootFor(goos string, env map[string]string, home string) string {
	switch goos {
	case "windows":
		base := ""
		if env != nil {
			base = env["APPDATA"]
		}
		if base == "" {
			base = filepath.Join(home, "AppData", "Roaming")
		}
		return filepath.Join(base, "Coagents")
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Coagents")
	default: // linux 及其他类 Unix：设计 §14.1 固定 ~/.config/coagents
		return filepath.Join(home, ".config", "coagents")
	}
}

// Open 打开（必要时创建）root 作为数据根。Open 本身不修改未完结事务或审计文件，
// 避免同机另一个读句柄把仍在执行中的 started 事务误标为 effect_unknown；
// 重开后的重复提交在 Execute 里转入 effect_unknown/ErrNeedsHuman，启动扫描用 ScanUnfinished。
func Open(root string) (*Store, error) {
	if root == "" {
		return nil, errors.New("store root must not be empty")
	}
	if err := os.MkdirAll(filepath.Join(root, "runs"), 0o700); err != nil {
		return nil, fmt.Errorf("create store root: %w", err)
	}
	return &Store{
		root:     root,
		proj:     make(map[string]Projection),
		projSize: make(map[string]int64),
		inflight: make(map[string]chan struct{}),
	}, nil
}

// Close 关闭句柄并清除订阅回调。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.hooks = Hooks{}
	return nil
}

// Root 返回 Store 的数据根目录。
func (s *Store) Root() string { return s.root }

// RunDir 返回 runs/<runID> 的目录路径。
func (s *Store) RunDir(runID string) string {
	return filepath.Join(s.root, "runs", runID)
}

// SetHooks 替换故障注入与通知钩子。传入零值 Hooks{} 可清除钩子。
func (s *Store) SetHooks(h Hooks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = h
}

func (s *Store) getHooks() Hooks {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hooks
}

func (s *Store) checkOpen() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return nil
}

// CreateRun 建立 run 目录布局并写入初始 meta.json。
func (s *Store) CreateRun(runID string, meta Meta) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	if runID == "" {
		return errors.New("runID must not be empty")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if err := s.ensureRunDirs(runID); err != nil {
		return err
	}
	meta.RunID = runID
	initMetaMaps(&meta)
	if meta.State == "" {
		meta.State = "created"
	}
	return s.saveMeta(meta)
}

func (s *Store) ensureRunDirs(runID string) error {
	base := s.RunDir(runID)
	for _, sub := range []string{"", "snapshots", "handoff", "prompts", "files"} {
		if err := os.MkdirAll(filepath.Join(base, sub), 0o700); err != nil {
			return fmt.Errorf("create run directory: %w", err)
		}
	}
	metaPath := filepath.Join(base, "meta.json")
	if _, err := os.Stat(metaPath); errors.Is(err, os.ErrNotExist) {
		m := Meta{RunID: runID, State: "created"}
		initMetaMaps(&m)
		if err := s.saveMeta(m); err != nil {
			return err
		}
	}
	// feed.jsonl 按设计 §14.1 作为群聊消息流可重放文件，始终存在。
	feedPath := filepath.Join(base, "feed.jsonl")
	if _, err := os.Stat(feedPath); errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(feedPath, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		return f.Close()
	}
	return nil
}

// FeedMessage 是 feed.jsonl 中的一条群聊消息（UI 主视图可重放恢复）。
type FeedMessage struct {
	ID      string          `json:"id"`
	Seq     uint64          `json:"seq"`
	Time    time.Time       `json:"time"`
	Member  string          `json:"member,omitempty"`
	RoleID  string          `json:"roleId,omitempty"`
	StepID  string          `json:"stepId,omitempty"`
	Kind    string          `json:"kind"`
	Body    string          `json:"body"`
	CardRef string          `json:"cardRef,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// AppendFeed 追加一条群聊消息并 fsync，写入完整正文。
// 若现有 feed.jsonl 含不可解码的非空行，ReadFeed 返回错误，AppendFeed 拒绝向损坏日志续写。
// 若既有文件末尾缺少换行（例如上次写入只差换行），先补一个换行再追加，避免两条消息粘成一行。
func (s *Store) AppendFeed(runID string, msg FeedMessage) (FeedMessage, error) {
	if err := s.checkOpen(); err != nil {
		return FeedMessage{}, err
	}
	if msg.ID == "" {
		return FeedMessage{}, errors.New("feed message id must not be empty")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if err := s.ensureRunDirs(runID); err != nil {
		return FeedMessage{}, err
	}
	existing, err := s.ReadFeed(runID)
	if err != nil {
		return FeedMessage{}, err
	}
	msg.Seq = uint64(len(existing) + 1)
	if msg.Time.IsZero() {
		msg.Time = time.Now().UTC()
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return FeedMessage{}, err
	}
	feedPath := filepath.Join(s.RunDir(runID), "feed.jsonl")
	line := append(append([]byte(nil), b...), '\n')
	if info, serr := os.Stat(feedPath); serr == nil && info.Size() > 0 {
		f, oerr := os.Open(feedPath)
		if oerr != nil {
			return FeedMessage{}, oerr
		}
		var last [1]byte
		_, rerr := f.ReadAt(last[:], info.Size()-1)
		cerr := f.Close()
		if rerr != nil {
			return FeedMessage{}, rerr
		}
		if cerr != nil {
			return FeedMessage{}, cerr
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	} else if serr != nil && !errors.Is(serr, os.ErrNotExist) {
		return FeedMessage{}, serr
	}
	if err := appendLineSync(feedPath, line); err != nil {
		return FeedMessage{}, err
	}
	return msg, nil
}

// ReadFeed 重放 feed.jsonl 的全部消息。
// 任何非空行 JSON 解码失败都返回包装 ErrFeedCorrupt 的错误（含 run ID 与 1-based 物理行号），
// 不再 break 返回被截断的前缀；空文件与仅空行仍返回空消息、nil。
func (s *Store) ReadFeed(runID string) ([]FeedMessage, error) {
	raw, err := os.ReadFile(filepath.Join(s.RunDir(runID), "feed.jsonl"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []FeedMessage
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m FeedMessage
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			return nil, fmt.Errorf("%w: run %s feed.jsonl line %d: %w", ErrFeedCorrupt, runID, i+1, err)
		}
		if m.ID == "" {
			// null/{} 等顶层 JSON 合法但不是真正的消息：不能当空消息继续混进历史。
			return nil, fmt.Errorf("%w: run %s feed.jsonl line %d: message id is empty", ErrFeedCorrupt, runID, i+1)
		}
		out = append(out, m)
	}
	return out, nil
}

func initMetaMaps(m *Meta) {
	if m.CommandIDs == nil {
		m.CommandIDs = make(map[string]CommandRecord)
	}
	if m.ActionIDs == nil {
		m.ActionIDs = make(map[string]TxRecord)
	}
	if m.StepStates == nil {
		m.StepStates = make(map[string]string)
	}
	if m.Prompts == nil {
		m.Prompts = make(map[string]PromptSeal)
	}
}

func (s *Store) loadMetaUnlocked(runID string) (Meta, error) {
	raw, err := os.ReadFile(filepath.Join(s.RunDir(runID), "meta.json"))
	if err != nil {
		return Meta{}, err
	}
	var m Meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return Meta{}, fmt.Errorf("decode meta.json for %s: %w", runID, err)
	}
	if m.RunID == "" {
		m.RunID = runID
	}
	initMetaMaps(&m)
	return m, nil
}

func (s *Store) saveMeta(m Meta) error {
	initMetaMaps(&m)
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	h := s.getHooks()
	return s.atomicWriteFile(filepath.Join(s.RunDir(m.RunID), "meta.json"), append(data, '\n'), 0o600, h.BeforeRename, h.AfterRename)
}

// LoadMeta 从磁盘读取最新持久化的 meta.json。
func (s *Store) LoadMeta(runID string) (Meta, error) {
	if err := s.checkOpen(); err != nil {
		return Meta{}, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.loadMetaUnlocked(runID)
}

// AddTombstone 持久化一个写域/未知效果 tombstone（幂等按 ID 更新）。
func (s *Store) AddTombstone(runID string, ts Tombstone) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	if ts.ID == "" {
		return errors.New("tombstone ID must not be empty")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if err := s.ensureRunDirs(runID); err != nil {
		return err
	}
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return err
	}
	if ts.OwnerRunID == "" {
		ts.OwnerRunID = runID
	}
	found := false
	for i := range m.Tombstones {
		if m.Tombstones[i].ID == ts.ID {
			m.Tombstones[i] = ts
			found = true
			break
		}
	}
	if !found {
		m.Tombstones = append(m.Tombstones, ts)
	}
	return s.saveMeta(m)
}

// OpenTombstones 返回仍未释放（Released == false）的 tombstone。
func (s *Store) OpenTombstones(runID string) ([]Tombstone, error) {
	m, err := s.LoadMeta(runID)
	if err != nil {
		return nil, err
	}
	out := make([]Tombstone, 0, len(m.Tombstones))
	for _, ts := range m.Tombstones {
		if !ts.Released {
			out = append(out, ts)
		}
	}
	return out, nil
}

// atomicWriteFile 先写临时文件并 fsync + Close，再 rename 替换目标。
// 在 BeforeRename 返回错误时，目标文件原字节完全不变，临时文件被清理。
// Windows 上 os.Rename 不覆盖已存在目标，故必要时先将旧文件改名为 .bak 备份、
// 替换失败立即回滚，新文件落位成功后删除 .bak。
func (s *Store) atomicWriteFile(path string, data []byte, perm os.FileMode, beforeRename, afterRename func(string) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("generate temp file suffix: %w", err)
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.tmp-%s", filepath.Base(path), hex.EncodeToString(rnd[:])))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	writeErr := writeFull(f, data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = os.Remove(tmp)
		return writeErr
	}

	if beforeRename != nil {
		if err := beforeRename(path); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}

	if err := os.Rename(tmp, path); err != nil {
		// Windows 覆盖分支：保留回滚副本直到新文件替换完成。
		if _, statErr := os.Stat(path); statErr != nil {
			_ = os.Remove(tmp)
			return err
		}
		bak := path + ".bak"
		_ = os.Remove(bak)
		if berr := os.Rename(path, bak); berr != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("backup target before replace: %w", berr)
		}
		if rerr := os.Rename(tmp, path); rerr != nil {
			_ = os.Rename(bak, path) // 回滚旧版本，绝不留下半截新文件
			_ = os.Remove(tmp)
			return rerr
		}
		_ = os.Remove(bak)
	}
	syncDirBestEffort(dir)
	if afterRename != nil {
		return afterRename(path)
	}
	return nil
}

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

func appendLineSync(path string, line []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = writeFull(f, line)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func syncDirBestEffort(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir)
	if err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func copyBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte(nil), b...)
}

func isLocalRel(rel string) bool {
	if rel == "" || strings.Contains(rel, "\x00") {
		return false
	}
	slash := strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(slash, "/") || (len(slash) >= 2 && slash[1] == ':') {
		return false
	}
	clean := filepath.Clean(filepath.FromSlash(slash))
	if !filepath.IsLocal(clean) || clean == "." {
		return false
	}
	for _, part := range strings.Split(slash, "/") {
		if part == ".." || part == ".git" {
			return false
		}
	}
	return true
}
