package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// ErrScopeRevisionMismatch 表示动作或证据的 scope revision 与预留不一致。
var ErrScopeRevisionMismatch = errors.New("scope revision mismatch")

// ScopePhase 是预留 tombstone 的生命周期阶段。
type ScopePhase string

const (
	// ScopePhaseReserved 表示已持久化预留但尚未开始 mutation。
	ScopePhaseReserved ScopePhase = "reserved"
	// ScopePhaseRunning 表示已标记 mutation 开始。
	ScopePhaseRunning ScopePhase = "running"
	// ScopePhaseCancelling 表示已请求取消但停止尚未证实。
	ScopePhaseCancelling ScopePhase = "cancelling"
	// ScopePhaseSettled 表示已满足完整停证与全域释放。
	ScopePhaseSettled ScopePhase = "settled"
	// ScopePhaseAbandoned 表示用户显式放弃等待（墓碑与警告保留）。
	ScopePhaseAbandoned ScopePhase = "abandoned"
)

// scopeInternalRunID 是正式 store 中专门存放写域屏障的保留 runID，不污染业务 run。
const scopeInternalRunID = "scope-barriers"

// ScopeIntent 是动作前提交的写域预留意图。
type ScopeIntent struct {
	IntentID           string            `json:"intentId"`
	Member             string            `json:"member"`
	RunID              string            `json:"runId"`
	SessionID          string            `json:"sessionId,omitempty"`
	RepoIdentity       string            `json:"repoIdentity"`
	Paths              []string          `json:"paths"`
	Deps               []string          `json:"deps"`
	WriteKeys          []agent.DomainKey `json:"writeKeys,omitempty"`
	ReadKeys           []agent.DomainKey `json:"readKeys,omitempty"`
	UnknownKinds       []string          `json:"unknownKinds,omitempty"`
	UnknownScopes      []string          `json:"unknownScopes,omitempty"`
	UnknownWrite       bool              `json:"unknownWrite,omitempty"`
	SessionInputDigest string            `json:"sessionInputDigest"`
	Revision           uint64            `json:"revision"`
	ProofRefs          []string          `json:"proofRefs,omitempty"`
	EffectIDs          []string          `json:"effectIds,omitempty"`
}

// ScopeTombstone 是持久化在正式 store 中的写域墓碑；Abandoned 与重启均不自动消除。
type ScopeTombstone struct {
	IntentID           string            `json:"intentId"`
	Member             string            `json:"member"`
	RunID              string            `json:"runId"`
	SessionID          string            `json:"sessionId,omitempty"`
	RepoIdentity       string            `json:"repoIdentity"`
	Paths              []string          `json:"paths"`
	Deps               []string          `json:"deps"`
	WriteKeys          []agent.DomainKey `json:"writeKeys,omitempty"`
	ReadKeys           []agent.DomainKey `json:"readKeys,omitempty"`
	UnknownKinds       []string          `json:"unknownKinds,omitempty"`
	UnknownScopes      []string          `json:"unknownScopes,omitempty"`
	UnknownWrite       bool              `json:"unknownWrite,omitempty"`
	SessionInputDigest string            `json:"sessionInputDigest"`
	Phase              ScopePhase        `json:"phase"`
	Revision           uint64            `json:"revision"`
	StoreRevision      uint64            `json:"storeRevision"`
	ProofRefs          []string          `json:"proofRefs,omitempty"`
	ReleasedScopes     []string          `json:"releasedScopes,omitempty"`
	EffectIDs          []string          `json:"effectIds,omitempty"`
	Warning            string            `json:"warning,omitempty"`
	AbandonReason      string            `json:"abandonReason,omitempty"`
	AbandonActor       string            `json:"abandonActor,omitempty"`
	AbandonedAt        time.Time         `json:"abandonedAt,omitempty"`
	StopFacts          agent.StopFacts   `json:"stopFacts"`
	HasStopFacts       bool              `json:"hasStopFacts"`
	CreatedAt          time.Time         `json:"createdAt"`
	UpdatedAt          time.Time         `json:"updatedAt"`
}

// ScopeIntentRecord 是落盘的意图记录（先于任何 mutation 持久化）。
type ScopeIntentRecord struct {
	Intent  ScopeIntent `json:"intent"`
	Seq     uint64      `json:"seq"`
	SavedAt time.Time   `json:"savedAt"`
}

// ScopeJournalEntry 记录落盘顺序，证明预留/墓碑早于 mutation 标记。
type ScopeJournalEntry struct {
	Seq      uint64    `json:"seq"`
	Kind     string    `json:"kind"` // intent-saved | tombstone-saved | mutation-marked | phase | abandoned | evidence | manual-resolve | settle | stop-facts
	IntentID string    `json:"intentId"`
	Detail   string    `json:"detail"`
	At       time.Time `json:"at"`
}

// ScopeAbandonAudit 是「放弃等待」的独立审计记录，永不删除原墓碑。
type ScopeAbandonAudit struct {
	IntentID string    `json:"intentId"`
	Actor    string    `json:"actor"`
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
	Warning  string    `json:"warning"`
}

// scopePersistedOp 是每次正式 store Execute 事务持久化的操作快照（Result 落盘进 meta.ActionIDs 与 intents.jsonl）。
// 它是 ScopeManager 恢复墓碑/意图/日志/审计的唯一权威来源，避免双份文件状态漂移。
type scopePersistedOp struct {
	Op     string         `json:"op"` // reserve | mutation-marked | phase | stop-facts | abandoned | evidence | manual-resolve | settle
	Detail string         `json:"detail"`
	Tomb   ScopeTombstone `json:"tomb"`

	Intent ScopeIntentRecord  `json:"intent"` // 仅在 reserve 操作时非零
	Audit  *ScopeAbandonAudit `json:"audit,omitempty"`
}

// ScopeReservation 是 Reserve 成功后返回的持久化预留凭证。
type ScopeReservation struct {
	IntentID  string
	Tombstone ScopeTombstone
	Revision  uint64
}

// AbandonRequest 是用户显式「放弃等待」决定；必须 Confirmed 且有 Reason/Actor。
type AbandonRequest struct {
	IntentID  string
	Confirmed bool
	Reason    string
	Actor     string
	Now       time.Time
}

// ScopeEvidence 是绑定同一 IntentID 与 EffectID/Scope 的具名停止证据。
type ScopeEvidence struct {
	IntentID string `json:"intentId"`
	EffectID string `json:"effectId"`
	ScopeRef string `json:"scopeRef"`
	Kind     string `json:"kind"` // entry-no-more-work | executor-closed | effect-receipt-hash | external-scope-settled
	Verified bool   `json:"verified"`
	Ref      string `json:"ref"`
	Revision uint64 `json:"revision"`
	Subtree  bool   `json:"subtree"`
}

// ManualResolve 是人工核对单个外部副作用后只解除明确列出的那一项。
type ManualResolve struct {
	IntentID    string
	ScopeRef    string
	Confirmed   bool
	EvidenceRef string
	Actor       string
}

// StopDecision 是对停止事实的判定：Stopped 仅在工具与效果证据齐全且无 Unknown 时为真。
type StopDecision struct {
	Stopped        bool
	ProcessStopped bool // 仅表示受控进程树已回收且输出关闭，不代表工具或副作用停止
	Missing        []string
	Reasons        []string
	UnknownScopes  []string
}

// BarrierStore 委托任务 8 正式 store.Store 持久化写域意图、tombstone 与状态操作（无独立平行状态文件）。
type BarrierStore struct {
	dir    string
	mu     *sync.Mutex
	st     *store.Store
	closed bool
}

// OpenBarrierStore 在 dir 下打开正式 store.Store 作为写域屏障存储。
func OpenBarrierStore(dir string) (*BarrierStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("BarrierStore 目录不能为空")
	}
	mu := barrierDirLock(dir)
	mu.Lock()
	defer mu.Unlock()

	st, err := store.Open(dir)
	if err != nil {
		return nil, err
	}
	if _, err := st.LoadMeta(scopeInternalRunID); err != nil {
		if cerr := st.CreateRun(scopeInternalRunID, store.Meta{State: "internal-scope-barriers"}); cerr != nil {
			_ = st.Close()
			return nil, fmt.Errorf("初始化正式 scope-barriers run 失败: %w", cerr)
		}
	}
	return &BarrierStore{dir: dir, mu: mu, st: st}, nil
}

func (s *BarrierStore) lockOpen() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("BarrierStore 已关闭")
	}
	return nil
}

func (s *BarrierStore) unlock() { s.mu.Unlock() }

// Close 关闭本实例持有的正式 store.Store 句柄。
func (s *BarrierStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.st.Close()
}

// Dir 返回屏障存储所在目录（正式 store root）。
func (s *BarrierStore) Dir() string { return s.dir }

// FormalStore 返回底层正式 *store.Store 句柄（便于外部直接用 LoadIntent / OpenTombstones 核验）。
func (s *BarrierStore) FormalStore() *store.Store { return s.st }

func barrierDirLock(dir string) *sync.Mutex {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	abs = filepath.Clean(abs)
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	dirLocksMu.Lock()
	defer dirLocksMu.Unlock()
	if m, ok := dirLocks[abs]; ok {
		return m
	}
	m := &sync.Mutex{}
	dirLocks[abs] = m
	return m
}

var (
	dirLocksMu sync.Mutex
	dirLocks   = make(map[string]*sync.Mutex)
)

// mirrorTombstoneID 为每个 ScopeTombstone 写键/Unknown 映射正式 store.Tombstone 的稳定 ID。
func mirrorTombstoneID(intentID string, suffix string) string {
	return "scopets:" + intentID + ":" + suffix
}

func (s *BarrierStore) syncStoreTombstones(tomb ScopeTombstone) error {
	settled := tomb.Phase == ScopePhaseSettled
	for _, k := range tomb.WriteKeys {
		ref := DomainScopeRef(k)
		released := settled
		for _, r := range tomb.ReleasedScopes {
			if r == ref {
				released = true
				break
			}
		}
		reason := tomb.Warning
		if reason == "" {
			reason = "写域预留 " + tomb.IntentID + " phase=" + string(tomb.Phase)
		}
		if err := s.st.AddTombstone(scopeInternalRunID, store.Tombstone{
			ID:         mirrorTombstoneID(tomb.IntentID, ref),
			DomainKind: k.Kind,
			Identity:   k.Identity,
			Resource:   k.Resource,
			Reason:     reason,
			OwnerRunID: tomb.RunID,
			Released:   released,
		}); err != nil {
			return err
		}
	}
	hasUnknown := tomb.UnknownWrite || len(tomb.UnknownKinds) > 0 || len(tomb.UnknownScopes) > 0
	unknownReason := "Unknown 写/外部副作用屏障未闭合: " + tomb.IntentID
	if settled || !hasUnknown {
		unknownReason = "Unknown 屏障已闭合: " + tomb.IntentID
	}
	if err := s.st.AddTombstone(scopeInternalRunID, store.Tombstone{
		ID:         mirrorTombstoneID(tomb.IntentID, "unknown"),
		DomainKind: "unknown",
		Identity:   tomb.RepoIdentity,
		Resource:   "*",
		Reason:     unknownReason,
		OwnerRunID: tomb.RunID,
		Released:   settled || !hasUnknown,
	}); err != nil {
		return err
	}
	// 若原本没有写键但有 Unknown 写，也补一条覆盖 repo 的正式墓碑供 OpenTombstones 查询。
	if len(tomb.WriteKeys) == 0 && !settled {
		return s.st.AddTombstone(scopeInternalRunID, store.Tombstone{
			ID:         mirrorTombstoneID(tomb.IntentID, "scope"),
			DomainKind: "repo",
			Identity:   tomb.RepoIdentity,
			Resource:   "*",
			Reason:     "预留整体屏障（Abandoned/Unknown 均不自动释放）: " + tomb.IntentID,
			OwnerRunID: tomb.RunID,
			Released:   false,
		})
	}
	return nil
}

// commitOp 通过正式 store.Execute 持久化一次完整状态变更；fn 内同步写 store.Tombstone 表。
func (s *BarrierStore) commitOp(op scopePersistedOp, actionID string, intentPayload []byte) (ScopeTombstone, error) {
	digest, err := store.CommandDigest(intentPayload)
	if err != nil {
		return ScopeTombstone{}, err
	}
	opJSON, err := json.Marshal(op)
	if err != nil {
		return ScopeTombstone{}, err
	}
	ctx := context.Background()
	in := store.Intent{
		ActionID:      actionID,
		CommandDigest: digest,
		Kind:          "scope-" + op.Op,
		Payload:       intentPayload,
	}
	res, _, err := s.st.Execute(ctx, scopeInternalRunID, in, func(ctx context.Context) ([]byte, error) {
		if err := s.syncStoreTombstones(op.Tomb); err != nil {
			return nil, err
		}
		return opJSON, nil
	})
	if err != nil {
		return ScopeTombstone{}, err
	}
	var persisted scopePersistedOp
	if err := json.Unmarshal(res, &persisted); err != nil {
		return op.Tomb, err
	}
	return persisted.Tomb, nil
}

// loadLatestOps 从正式 store meta.ActionIDs 读取全部已提交操作，返回按 store 序号排序的最新状态。
func (s *BarrierStore) loadLatestOps() (latest map[string]scopePersistedOp, reserveOps []scopePersistedOp, allSorted []scopePersistedOp, err error) {
	meta, err := s.st.LoadMeta(scopeInternalRunID)
	if err != nil {
		return nil, nil, nil, err
	}
	type recItem struct {
		seq uint64
		op  scopePersistedOp
	}
	var items []recItem
	for _, tx := range meta.ActionIDs {
		if len(tx.Result) == 0 || (tx.State != store.TxDone && tx.State != store.TxEffectObserved) {
			continue
		}
		var op scopePersistedOp
		if uerr := json.Unmarshal(tx.Result, &op); uerr != nil || op.Tomb.IntentID == "" {
			continue
		}
		items = append(items, recItem{seq: tx.Seq, op: op})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].seq != items[j].seq {
			return items[i].seq < items[j].seq
		}
		return items[i].op.Tomb.StoreRevision < items[j].op.Tomb.StoreRevision
	})
	latest = make(map[string]scopePersistedOp)
	for _, it := range items {
		allSorted = append(allSorted, it.op)
		latest[it.op.Tomb.IntentID] = it.op
		if it.op.Op == "reserve" {
			reserveOps = append(reserveOps, it.op)
		}
	}
	return latest, reserveOps, allSorted, nil
}

// LoadTombstones 从正式 store 读取最新墓碑（合并外部直接写入 scope-barriers run 的正式 Tombstone）。
func (s *BarrierStore) LoadTombstones() ([]ScopeTombstone, error) {
	if err := s.lockOpen(); err != nil {
		return nil, err
	}
	defer s.unlock()

	latest, _, _, err := s.loadLatestOps()
	if err != nil {
		return nil, err
	}
	var out []ScopeTombstone
	seen := make(map[string]bool)
	for _, op := range latest {
		out = append(out, op.Tomb)
		seen[op.Tomb.IntentID] = true
	}

	// 同时读取正式 OpenTombstones，把非本管理器镜像的外部正式墓碑也纳入共享阻断。
	openTS, err := s.st.OpenTombstones(scopeInternalRunID)
	if err != nil {
		return nil, err
	}
	external := make(map[string]ScopeTombstone)
	for _, t := range openTS {
		if strings.HasPrefix(t.ID, "scopets:") {
			continue
		}
		ts, ok := external[t.ID]
		if !ok {
			ts = ScopeTombstone{
				IntentID:     t.ID,
				RunID:        t.OwnerRunID,
				RepoIdentity: t.Identity,
				Phase:        ScopePhaseRunning,
				Warning:      t.Reason,
				CreatedAt:    time.Now().UTC(),
			}
		}
		switch t.DomainKind {
		case "path":
			ts.Paths = append(ts.Paths, NormalizeScopePath(t.Resource))
			ts.WriteKeys = append(ts.WriteKeys, DomainKey{Kind: "path", Identity: t.Identity, Resource: NormalizeScopePath(t.Resource)})
		case "deps":
			ts.Deps = append(ts.Deps, t.Resource)
			ts.WriteKeys = append(ts.WriteKeys, DomainKey{Kind: "deps", Identity: t.Identity, Resource: t.Resource})
		case "repo":
			if t.Resource != "*" || t.DomainKind == "repo" {
				ts.WriteKeys = append(ts.WriteKeys, DomainKey{Kind: "repo", Identity: t.Identity, Resource: t.Resource})
			}
		default:
			ts.UnknownWrite = true
		}
		external[t.ID] = ts
	}
	for _, ts := range external {
		out = append(out, ts)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IntentID < out[j].IntentID })
	return out, nil
}

// LoadIntents 从正式 store intents.jsonl / meta 读取全部已持久化意图。
func (s *BarrierStore) LoadIntents() ([]ScopeIntentRecord, error) {
	if err := s.lockOpen(); err != nil {
		return nil, err
	}
	defer s.unlock()

	_, reserveOps, _, err := s.loadLatestOps()
	if err != nil {
		return nil, err
	}
	var out []ScopeIntentRecord
	for i, op := range reserveOps {
		rec := op.Intent
		rec.Seq = uint64(i + 1)
		out = append(out, rec)
	}
	return out, nil
}

// LoadJournal 从正式 store 已提交操作序列重建顺序日志，证明预留/墓碑先于 mutation。
func (s *BarrierStore) LoadJournal() ([]ScopeJournalEntry, error) {
	if err := s.lockOpen(); err != nil {
		return nil, err
	}
	defer s.unlock()

	_, _, allSorted, err := s.loadLatestOps()
	if err != nil {
		return nil, err
	}
	var out []ScopeJournalEntry
	add := func(kind, id, detail string) {
		out = append(out, ScopeJournalEntry{
			Seq: uint64(len(out)) + 1, Kind: kind, IntentID: id, Detail: detail, At: time.Now().UTC(),
		})
	}
	for _, op := range allSorted {
		switch op.Op {
		case "reserve":
			add("intent-saved", op.Tomb.IntentID, fmt.Sprintf("rev=%d", op.Tomb.Revision))
			add("tombstone-saved", op.Tomb.IntentID, fmt.Sprintf("storeRev=%d", op.Tomb.StoreRevision))
		default:
			add(op.Op, op.Tomb.IntentID, op.Detail)
		}
	}
	return out, nil
}

// LoadAudit 从正式 store 持久化操作读取放弃等待审计。
func (s *BarrierStore) LoadAudit() ([]ScopeAbandonAudit, error) {
	if err := s.lockOpen(); err != nil {
		return nil, err
	}
	defer s.unlock()

	_, _, allSorted, err := s.loadLatestOps()
	if err != nil {
		return nil, err
	}
	var out []ScopeAbandonAudit
	for _, op := range allSorted {
		if op.Audit != nil {
			out = append(out, *op.Audit)
		}
	}
	return out, nil
}

// ScopeManager 管理写域描述、预留 tombstone、停止证明与证据释放。
type ScopeManager struct {
	barrier *BarrierStore
}

// OpenScopeManager 在 dir 下打开一个由正式 store.Store 支撑持久化的 ScopeManager。
func OpenScopeManager(dir string) (*ScopeManager, error) {
	bs, err := OpenBarrierStore(dir)
	if err != nil {
		return nil, err
	}
	return &ScopeManager{barrier: bs}, nil
}

// NewScopeManager 是 OpenScopeManager 的别名构造器。
func NewScopeManager(dir string) (*ScopeManager, error) { return OpenScopeManager(dir) }

// NewScopeManagerWithStore 用已有 BarrierStore 构造 ScopeManager。
func NewScopeManagerWithStore(bs *BarrierStore) *ScopeManager {
	return &ScopeManager{barrier: bs}
}

// Store 返回底层 BarrierStore（内部由正式 store.Store 持久化）。
func (m *ScopeManager) Store() *BarrierStore { return m.barrier }

// Close 关闭 ScopeManager 的存储。
func (m *ScopeManager) Close() error {
	if m.barrier == nil {
		return nil
	}
	return m.barrier.Close()
}

// loadLatestLocked 在持有 barrier.mu 时读取指定 IntentID 的最新状态。
func (m *ScopeManager) loadLatestLocked(intentID string) (ScopeTombstone, bool, error) {
	latest, _, _, err := m.barrier.loadLatestOps()
	if err != nil {
		return ScopeTombstone{}, false, err
	}
	op, ok := latest[intentID]
	if !ok {
		return ScopeTombstone{}, false, nil
	}
	return op.Tomb, true, nil
}

// nextActionID 生成单调唯一的正式 store ActionID（避免 Execute 幂等命中跳过状态更新）。
func (m *ScopeManager) nextActionID(intentID, kind string) string {
	meta, err := m.barrier.st.LoadMeta(scopeInternalRunID)
	if err != nil {
		return fmt.Sprintf("scope:%s:%s:%d", intentID, kind, time.Now().UnixNano())
	}
	return fmt.Sprintf("scope:%s:%s:%d", intentID, kind, meta.LastTxSeq+1)
}

func normalizeIntentKeys(in ScopeIntent) (keys []agent.DomainKey, cleanIntent ScopeIntent) {
	cleanIntent = in
	cleanIntent.Paths = nil
	cleanIntent.Deps = nil
	seenPath := map[string]bool{}
	seenDep := map[string]bool{}
	seenWrite := map[string]bool{}

	for _, k := range in.WriteKeys {
		if k.Kind == "path" {
			k.Resource = NormalizeScopePath(k.Resource)
		}
		if !seenWrite[DomainScopeRef(k)] {
			seenWrite[DomainScopeRef(k)] = true
			keys = append(keys, k)
		}
	}
	for _, p := range in.Paths {
		cp := NormalizeScopePath(p)
		if cp == "" {
			continue
		}
		cleanIntent.Paths = append(cleanIntent.Paths, cp)
		if !seenPath[cp] {
			seenPath[cp] = true
			keys = append(keys, DomainKey{Kind: "path", Identity: in.RepoIdentity, Resource: cp})
		}
	}
	for _, d := range in.Deps {
		if d == "" || seenDep[d] {
			continue
		}
		seenDep[d] = true
		cleanIntent.Deps = append(cleanIntent.Deps, d)
		already := false
		for _, k := range keys {
			if k.Kind == "deps" && k.Resource == d {
				already = true
			}
		}
		if !already {
			keys = append(keys, DomainKey{Kind: "deps", Identity: in.RepoIdentity, Resource: d})
		}
	}
	cleanIntent.WriteKeys = append([]agent.DomainKey(nil), keys...)
	sort.Strings(cleanIntent.Paths)
	sort.Strings(cleanIntent.Deps)
	return keys, cleanIntent
}

// Reserve 在动作执行前通过正式 store 事务持久化意图与 tombstone；活跃预留不允许原地改边界。
func (m *ScopeManager) Reserve(intent ScopeIntent) (ScopeReservation, error) {
	if strings.TrimSpace(intent.IntentID) == "" || strings.TrimSpace(intent.Member) == "" {
		return ScopeReservation{}, errors.New("Reserve 要求非空 IntentID 与 Member")
	}
	keys, clean := normalizeIntentKeys(intent)
	hasUnknown := clean.UnknownWrite || len(clean.UnknownKinds) > 0 || len(clean.UnknownScopes) > 0
	if len(keys) == 0 && !hasUnknown {
		return ScopeReservation{}, errors.New("拒绝生成无写键且无 Unknown 标志的空写集墓碑")
	}
	if clean.SessionInputDigest == "" {
		b, _ := json.Marshal(struct {
			Member   string
			RunID    string
			Repo     string
			Keys     []agent.DomainKey
			Revision uint64
		}{clean.Member, clean.RunID, clean.RepoIdentity, keys, clean.Revision})
		clean.SessionInputDigest = store.DigestBytes(b)
	}
	now := time.Now().UTC()

	bs := m.barrier
	if err := bs.lockOpen(); err != nil {
		return ScopeReservation{}, err
	}
	defer bs.unlock()

	existing, found, err := m.loadLatestLocked(clean.IntentID)
	if err != nil {
		return ScopeReservation{}, err
	}
	if found && existing.Phase != ScopePhaseSettled {
		return ScopeReservation{}, fmt.Errorf("预留 %s 已存在（Phase=%s），边界变化请使用新 IntentID 重新预留", clean.IntentID, existing.Phase)
	}

	ts := ScopeTombstone{
		IntentID:           clean.IntentID,
		Member:             clean.Member,
		RunID:              clean.RunID,
		SessionID:          clean.SessionID,
		RepoIdentity:       clean.RepoIdentity,
		Paths:              clean.Paths,
		Deps:               clean.Deps,
		WriteKeys:          keys,
		ReadKeys:           clean.ReadKeys,
		UnknownKinds:       clean.UnknownKinds,
		UnknownScopes:      clean.UnknownScopes,
		UnknownWrite:       clean.UnknownWrite,
		SessionInputDigest: clean.SessionInputDigest,
		Phase:              ScopePhaseReserved,
		Revision:           clean.Revision,
		StoreRevision:      uint64(time.Now().UnixNano()),
		ProofRefs:          clean.ProofRefs,
		EffectIDs:          clean.EffectIDs,
		Warning:            "写域预留未获完整停止与释放证据前持续保留",
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	// Requested=false 初始未取消；不预填假 Unknown 字符串，未观测项由 StopFacts 缺证据判定。
	ts.StopFacts = agent.StopFacts{ObservedAt: now}

	intentPayload, err := json.Marshal(clean)
	if err != nil {
		return ScopeReservation{}, err
	}
	saved, err := bs.commitOp(scopePersistedOp{
		Op:     "reserve",
		Detail: "initial reservation",
		Tomb:   ts,
		Intent: ScopeIntentRecord{Intent: clean, SavedAt: now},
	}, "reserve:"+clean.IntentID, intentPayload)
	if err != nil {
		return ScopeReservation{}, err
	}
	return ScopeReservation{IntentID: saved.IntentID, Tombstone: saved, Revision: saved.Revision}, nil
}

func (m *ScopeManager) updateTomb(intentID, opKind, detail string, mutate func(*ScopeTombstone) error) (ScopeTombstone, error) {
	bs := m.barrier
	if err := bs.lockOpen(); err != nil {
		return ScopeTombstone{}, err
	}
	defer bs.unlock()

	ts, ok, err := m.loadLatestLocked(intentID)
	if err != nil {
		return ScopeTombstone{}, err
	}
	if !ok {
		return ScopeTombstone{}, fmt.Errorf("未知预留 %s", intentID)
	}
	if err := mutate(&ts); err != nil {
		return ScopeTombstone{}, err
	}
	ts.UpdatedAt = time.Now().UTC()
	ts.StoreRevision = uint64(ts.UpdatedAt.UnixNano())
	payload, err := json.Marshal(struct {
		IntentID string         `json:"intentId"`
		Tomb     ScopeTombstone `json:"tomb"`
	}{ts.IntentID, ts})
	if err != nil {
		return ScopeTombstone{}, err
	}
	return bs.commitOp(scopePersistedOp{
		Op:     opKind,
		Detail: detail,
		Tomb:   ts,
	}, m.nextActionID(intentID, opKind), payload)
}

// MarkMutationStarted 核对磁盘正式 store 中已有匹配 scope revision 的意图与墓碑后才允许标记 mutation。
func (m *ScopeManager) MarkMutationStarted(intentID string, scopeRevision uint64) error {
	if _, err := m.barrier.st.LoadIntent(scopeInternalRunID, "reserve:"+intentID); err != nil {
		return fmt.Errorf("未持久化预留意图: %w", err)
	}
	_, err := m.updateTomb(intentID, "mutation-marked", fmt.Sprintf("rev=%d", scopeRevision), func(ts *ScopeTombstone) error {
		if ts.Revision != scopeRevision {
			return fmt.Errorf("拒绝标记 mutation：%w（预留 %d，动作 %d）", ErrScopeRevisionMismatch, ts.Revision, scopeRevision)
		}
		if ts.Phase != ScopePhaseReserved && ts.Phase != ScopePhaseRunning {
			return fmt.Errorf("拒绝标记 mutation：墓碑 Phase=%s 非活跃执行阶段", ts.Phase)
		}
		return nil
	})
	return err
}

// RequestCancel 由引擎记录取消请求（Requested 只能来自引擎意图），进入 Cancelling 阶段。
func (m *ScopeManager) RequestCancel(intentID string) (ScopeTombstone, error) {
	return m.updateTomb(intentID, "phase", "cancelling", func(ts *ScopeTombstone) error {
		if ts.Phase == ScopePhaseAbandoned {
			return errors.New("已 Abandoned 的预留保持原决定与墓碑，不能通过普通取消流程清除")
		}
		if ts.Phase != ScopePhaseSettled {
			ts.Phase = ScopePhaseCancelling
		}
		ts.StopFacts.Requested = true
		if !ts.HasStopFacts {
			ts.HasStopFacts = true
		}
		return nil
	})
}

func mergeEvidenceList(dst, src []agent.Evidence) []agent.Evidence {
	seen := make(map[string]bool)
	var out []agent.Evidence
	for _, e := range append(append([]agent.Evidence(nil), dst...), src...) {
		k := e.Source + "\x00" + e.TestID + "\x00" + e.Artifact
		if !seen[k] {
			seen[k] = true
			out = append(out, e)
		}
	}
	return out
}

func mergeStringUnion(a, b []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, s := range append(append([]string(nil), a...), b...) {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// RecordStopFacts 合并记录进程/输出/工具/效果观察（布尔取并集、证据去重追加、Unknown 取并集）；Requested 不被外部伪造。
func (m *ScopeManager) RecordStopFacts(intentID string, facts agent.StopFacts) (ScopeTombstone, error) {
	return m.updateTomb(intentID, "stop-facts", "merged stop facts", func(ts *ScopeTombstone) error {
		prev := ts.StopFacts
		merged := agent.StopFacts{
			Requested:         prev.Requested, // Requested 只能由 RequestCancel 写
			DeliveryReceipt:   prev.DeliveryReceipt || facts.DeliveryReceipt,
			ProcessTreeReaped: prev.ProcessTreeReaped || facts.ProcessTreeReaped,
			ClosedOutputs:     prev.ClosedOutputs || facts.ClosedOutputs,
			ToolEvidence:      mergeEvidenceList(prev.ToolEvidence, facts.ToolEvidence),
			EffectEvidence:    mergeEvidenceList(prev.EffectEvidence, facts.EffectEvidence),
			UnknownTools:      mergeStringUnion(prev.UnknownTools, facts.UnknownTools),
			UnknownEffects:    mergeStringUnion(prev.UnknownEffects, facts.UnknownEffects),
			UnknownScopes:     mergeStringUnion(prev.UnknownScopes, facts.UnknownScopes),
			ObservedAt:        prev.ObservedAt,
		}
		if !facts.ObservedAt.IsZero() {
			merged.ObservedAt = facts.ObservedAt
		}
		ts.StopFacts = merged
		ts.HasStopFacts = true
		return nil
	})
}

// Abandon 持久化用户明确放弃等待决定与审计，绝不消除原墓碑、警告或 Unknown 阻断。
func (m *ScopeManager) Abandon(req AbandonRequest) (ScopeTombstone, error) {
	if !req.Confirmed || strings.TrimSpace(req.Reason) == "" || strings.TrimSpace(req.Actor) == "" {
		return ScopeTombstone{}, errors.New("Abandon 必须显式 Confirmed=true 且提供非空 Reason 与 Actor")
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	warning := fmt.Sprintf("用户放弃等待：原写域与 Unknown 阻断仍然有效。原因：%s（操作者：%s）", req.Reason, req.Actor)
	audit := &ScopeAbandonAudit{
		IntentID: req.IntentID, Actor: req.Actor, Reason: req.Reason, At: now, Warning: warning,
	}

	bs := m.barrier
	if err := bs.lockOpen(); err != nil {
		return ScopeTombstone{}, err
	}
	defer bs.unlock()
	ts, ok, err := m.loadLatestLocked(req.IntentID)
	if err != nil || !ok {
		return ScopeTombstone{}, fmt.Errorf("未知预留 %s", req.IntentID)
	}
	ts.Phase = ScopePhaseAbandoned
	ts.AbandonReason = req.Reason
	ts.AbandonActor = req.Actor
	ts.AbandonedAt = now
	ts.Warning = warning
	ts.UpdatedAt = time.Now().UTC()
	payload, err := json.Marshal(struct {
		Reason string `json:"reason"`
		Actor  string `json:"actor"`
	}{req.Reason, req.Actor})
	if err != nil {
		return ScopeTombstone{}, err
	}
	return bs.commitOp(scopePersistedOp{
		Op: "abandoned", Detail: "actor=" + req.Actor, Tomb: ts, Audit: audit,
	}, m.nextActionID(req.IntentID, "abandon"), payload)
}

func evidenceCoversKey(ev ScopeEvidence, k agent.DomainKey) bool {
	coveredKey, ok := parseDomainScopeRef(ev.ScopeRef)
	if !ok {
		return false
	}
	if coveredKey.Kind != k.Kind || !sameDomainLocation(coveredKey.Identity, k.Identity) {
		return false
	}
	if k.Kind == "path" {
		cp := NormalizeScopePath(coveredKey.Resource)
		ck := NormalizeScopePath(k.Resource)
		if ev.Subtree {
			return pathScopeCovers(cp, ck)
		}
		return cp == ck
	}
	return coveredKey.Resource == k.Resource
}

func evidenceCoversUnknown(ev ScopeEvidence, u string) bool {
	// 只接受显式 unknown:<精确名称> 格式，不匹配普通路径 ScopeRef，也不拿 EffectID 碰撞类别名。
	return u != "" && ev.ScopeRef == "unknown:"+u
}

func unreleasedWriteKeys(ts ScopeTombstone) []agent.DomainKey {
	released := map[string]bool{}
	for _, r := range ts.ReleasedScopes {
		released[r] = true
	}
	var out []agent.DomainKey
	for _, k := range ts.WriteKeys {
		if !released[DomainScopeRef(k)] {
			out = append(out, k)
		}
	}
	return out
}

// ApplyEvidence 按具名证据处理停止/收据事实：
// - effect-receipt-hash 只记审计 ProofRefs，绝不释放写键（X 写完不代表进程不再写）。
// - entry-no-more-work / executor-closed 只释放 ScopeRef 精确（或 Subtree 子树）覆盖的写键与逐项匹配的 Unknown。
// - external-scope-settled 仅在 EvaluateStopProof(StopFacts).Stopped 已成立时释放写键。
// 本方法绝不置 Settled；Settled 只能由 EvaluateAndSettle 在完整停证满足后设置。
func (m *ScopeManager) ApplyEvidence(ev ScopeEvidence) (ScopeTombstone, error) {
	if !ev.Verified || strings.TrimSpace(ev.IntentID) == "" || strings.TrimSpace(ev.ScopeRef) == "" || strings.TrimSpace(ev.Ref) == "" {
		return ScopeTombstone{}, errors.New("ScopeEvidence 必须 Verified=true 且提供非空 IntentID/ScopeRef/Ref")
	}
	switch ev.Kind {
	case "entry-no-more-work", "executor-closed", "effect-receipt-hash", "external-scope-settled":
	default:
		return ScopeTombstone{}, fmt.Errorf("未识别的停止/释放证据类别: %s", ev.Kind)
	}
	if ev.Kind != "effect-receipt-hash" && strings.HasPrefix(ev.ScopeRef, "unknown:") {
		// unknown 屏障引用无需解析为 DomainScopeRef
	} else if _, ok := parseDomainScopeRef(ev.ScopeRef); !ok {
		return ScopeTombstone{}, fmt.Errorf("非法 ScopeRef 格式（期望 kind|identity|resource 或 unknown:<name>）: %s", ev.ScopeRef)
	}

	return m.updateTomb(ev.IntentID, "evidence", fmt.Sprintf("kind=%s ref=%s", ev.Kind, ev.Ref), func(ts *ScopeTombstone) error {
		if ts.Revision != ev.Revision {
			return fmt.Errorf("证据 revision=%d 与预留 revision=%d 不符: %w", ev.Revision, ts.Revision, ErrScopeRevisionMismatch)
		}
		if len(ts.EffectIDs) > 0 {
			if ev.EffectID == "" {
				return errors.New("预留限定了 EffectIDs，证据必须提供匹配 EffectID")
			}
			found := false
			for _, id := range ts.EffectIDs {
				if id == ev.EffectID {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("证据 EffectID=%s 不属于预留 %s", ev.EffectID, ev.IntentID)
			}
		}

		// 收据类证据只留审计，不释放任何写域或 Unknown。
		if ev.Kind == "effect-receipt-hash" {
			if !containsString(ts.ProofRefs, ev.Ref) {
				ts.ProofRefs = append(ts.ProofRefs, ev.Ref)
			}
			return nil
		}

		releasedSet := map[string]bool{}
		for _, r := range ts.ReleasedScopes {
			releasedSet[r] = true
		}
		canReleaseWriteKeys := ev.Kind == "entry-no-more-work" || ev.Kind == "executor-closed" ||
			(ev.Kind == "external-scope-settled" && EvaluateStopProof(ts.StopFacts).Stopped)

		if canReleaseWriteKeys {
			for _, k := range ts.WriteKeys {
				if evidenceCoversKey(ev, k) {
					releasedSet[DomainScopeRef(k)] = true
				}
			}
		}
		ts.ReleasedScopes = ts.ReleasedScopes[:0]
		for _, k := range ts.WriteKeys {
			if ref := DomainScopeRef(k); releasedSet[ref] {
				ts.ReleasedScopes = append(ts.ReleasedScopes, ref)
			}
		}
		sort.Strings(ts.ReleasedScopes)

		// Unknown 屏障（未知副作用类别/外部作用域/未知写）与普通路径写键独立：
		// 外部作用域未知项只能由 external-scope-settled（且停证成立）的专属 unknown:<name> 证据逐项解除；
		// UnknownWrite（全局未知写）只能由完整停证 + 独立 unknown:write 证据解除，绝不随局部路径写键证据顺带清除。
		stopProven := EvaluateStopProof(ts.StopFacts).Stopped
		canClearExternalUnknown := ev.Kind == "external-scope-settled" && stopProven
		var remainKinds []string
		for _, u := range ts.UnknownKinds {
			if canClearExternalUnknown && evidenceCoversUnknown(ev, u) {
				continue
			}
			remainKinds = append(remainKinds, u)
		}
		ts.UnknownKinds = remainKinds
		var remainScopes []string
		for _, u := range ts.UnknownScopes {
			if canClearExternalUnknown && evidenceCoversUnknown(ev, u) {
				continue
			}
			remainScopes = append(remainScopes, u)
		}
		ts.UnknownScopes = remainScopes
		if ts.UnknownWrite && ev.Kind == "external-scope-settled" && stopProven && ev.ScopeRef == "unknown:write" {
			ts.UnknownWrite = false
		}
		if !containsString(ts.ProofRefs, ev.Ref) {
			ts.ProofRefs = append(ts.ProofRefs, ev.Ref)
		}
		return nil
	})
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ManualResolve 人工核对后只解除明确列出的单个 ScopeRef，绝不把 Phase 改成 Settled。
func (m *ScopeManager) ManualResolve(req ManualResolve) (ScopeTombstone, error) {
	if !req.Confirmed || strings.TrimSpace(req.EvidenceRef) == "" || strings.TrimSpace(req.ScopeRef) == "" || strings.TrimSpace(req.IntentID) == "" {
		return ScopeTombstone{}, errors.New("ManualResolve 必须 Confirmed=true 且提供非空 ScopeRef 与 EvidenceRef")
	}
	wantKey, ok := parseDomainScopeRef(req.ScopeRef)
	if !ok {
		return ScopeTombstone{}, fmt.Errorf("非法 ScopeRef: %s", req.ScopeRef)
	}
	return m.updateTomb(req.IntentID, "manual-resolve", "scope="+req.ScopeRef+" ref="+req.EvidenceRef, func(ts *ScopeTombstone) error {
		found := false
		releasedSet := map[string]bool{}
		for _, r := range ts.ReleasedScopes {
			releasedSet[r] = true
		}
		for _, k := range ts.WriteKeys {
			ref := DomainScopeRef(k)
			if scopeRefMatchesStoredKey(req.ScopeRef, wantKey, k) {
				found = true
				releasedSet[ref] = true
			}
		}
		if !found {
			return fmt.Errorf("ScopeRef %s 不属于预留 %s 的写键，拒绝越界释放", req.ScopeRef, req.IntentID)
		}
		ts.ReleasedScopes = ts.ReleasedScopes[:0]
		for _, k := range ts.WriteKeys {
			if ref := DomainScopeRef(k); releasedSet[ref] {
				ts.ReleasedScopes = append(ts.ReleasedScopes, ref)
			}
		}
		sort.Strings(ts.ReleasedScopes)
		if !containsString(ts.ProofRefs, req.EvidenceRef) {
			ts.ProofRefs = append(ts.ProofRefs, req.EvidenceRef)
		}
		return nil
	})
}

// EvaluateAndSettle 是唯一将预留置为 ScopePhaseSettled 的入口：必须全部写键已释放、
// 完整停证 StopFacts 满足、且 UnknownKinds/UnknownScopes/UnknownWrite 全部闭合。
func (m *ScopeManager) EvaluateAndSettle(intentID string) (ScopeTombstone, error) {
	return m.updateTomb(intentID, "settle", "full stop proof and all scopes released", func(ts *ScopeTombstone) error {
		if ts.Phase == ScopePhaseAbandoned {
			return errors.New("Abandoned 预留保留原决定 Phase，不改为 Settled")
		}
		if unreleased := unreleasedWriteKeys(*ts); len(unreleased) > 0 {
			return fmt.Errorf("仍有 %d 个写键未释放，拒绝 Settled: %v", len(unreleased), unreleased)
		}
		if sd := EvaluateStopProof(ts.StopFacts); !sd.Stopped {
			return fmt.Errorf("StopFacts 未满足完整停证，拒绝 Settled: %v", sd.Missing)
		}
		if ts.UnknownWrite || len(ts.UnknownKinds) > 0 || len(ts.UnknownScopes) > 0 {
			return errors.New("仍有 UnknownKinds/UnknownScopes/UnknownWrite 未闭合，拒绝 Settled")
		}
		ts.Phase = ScopePhaseSettled
		ts.Warning = ""
		return nil
	})
}

// IsScopeReleased 查询某预留下的特定 DomainKey 是否已被有效证据释放。
func (m *ScopeManager) IsScopeReleased(intentID string, key agent.DomainKey) (bool, error) {
	ts, ok, err := m.Tombstone(intentID)
	if err != nil || !ok {
		return false, err
	}
	if ts.Phase == ScopePhaseSettled {
		return true, nil
	}
	if key.Kind == "path" {
		key.Resource = NormalizeScopePath(key.Resource)
	}
	ref := DomainScopeRef(key)
	for _, r := range ts.ReleasedScopes {
		if r == ref {
			return true, nil
		}
		if want, ok := parseDomainScopeRef(r); ok && scopeRefMatchesStoredKey(r, want, key) {
			return true, nil
		}
	}
	return false, nil
}

// Tombstone 按 IntentID 查询当前墓碑。
func (m *ScopeManager) Tombstone(intentID string) (ScopeTombstone, bool, error) {
	m.barrier.mu.Lock()
	defer m.barrier.mu.Unlock()
	if m.barrier.closed {
		return ScopeTombstone{}, false, errors.New("BarrierStore 已关闭")
	}
	return m.loadLatestLocked(intentID)
}

// EvaluateStopProof 判定 StopFacts：进程回收或输出关闭不等于工具/远程副作用停止。
func EvaluateStopProof(facts agent.StopFacts) StopDecision {
	d := StopDecision{ProcessStopped: facts.ProcessTreeReaped && facts.ClosedOutputs}
	d.UnknownScopes = append(d.UnknownScopes, facts.UnknownScopes...)
	if !facts.Requested {
		d.Missing = append(d.Missing, "engine cancel request (Requested)")
	}
	if !facts.DeliveryReceipt {
		d.Missing = append(d.Missing, "delivery receipt")
	}
	if !facts.ProcessTreeReaped {
		d.Missing = append(d.Missing, "owned process tree reaped")
	}
	if !facts.ClosedOutputs {
		d.Missing = append(d.Missing, "closed outputs")
	}
	if len(facts.ToolEvidence) == 0 {
		d.Missing = append(d.Missing, "tool quiescence evidence (ToolEvidence)")
	}
	if len(facts.EffectEvidence) == 0 {
		d.Missing = append(d.Missing, "effect completion/settlement evidence (EffectEvidence)")
	}
	if len(facts.UnknownTools) > 0 || len(facts.UnknownEffects) > 0 || len(facts.UnknownScopes) > 0 {
		d.Reasons = append(d.Reasons, "仍存在未证实的工具/副作用/作用域 Unknown 列表，父进程退出与输出关闭不构成副作用停止证明")
	}
	if facts.ObservedAt.IsZero() {
		d.Missing = append(d.Missing, "observedAt timestamp")
	}
	d.Stopped = len(d.Missing) == 0 && len(d.Reasons) == 0
	if !d.Stopped {
		d.Reasons = append(d.Reasons, "未满足完整停止证明，写域 tombstone 保持阻断")
	}
	return d
}

// EvaluateStopProofWithTimeout 在超时/ctx 到期情形下判定停止事实；超时永不成为停止证明。
func EvaluateStopProofWithTimeout(facts agent.StopFacts, timedOut bool) StopDecision {
	d := EvaluateStopProof(facts)
	if timedOut {
		d.Stopped = false
		d.Reasons = append(d.Reasons, "ctx 超时/等待超期只说明未观测完，绝不构成停止证明")
	}
	return d
}

// EvaluateIntentStop 读取持久化的 StopFacts 判定预留对应的停止证明。
func (m *ScopeManager) EvaluateIntentStop(intentID string, timedOut bool) (StopDecision, error) {
	ts, ok, err := m.Tombstone(intentID)
	if err != nil {
		return StopDecision{}, err
	}
	if !ok || !ts.HasStopFacts {
		return StopDecision{Stopped: false, Reasons: []string{"无持久化停止事实，保持 Unknown"}}, nil
	}
	return EvaluateStopProofWithTimeout(ts.StopFacts, timedOut), nil
}
