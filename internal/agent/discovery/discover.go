// Package discovery 协调四家入口的发现、并发、限时、缓存原子提交与模型选择。
package discovery

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"coagents/internal/agent"
	"coagents/internal/agent/calibration"
)

const (
	// GlobalCacheFile 是全局 agents.json 缓存文件名。
	GlobalCacheFile = "agents.json"
	// BatchTimeout 是整批发现软期限；需覆盖 DSH 最坏整次探针 75s（15+30+30）+ 收尾余量 5s。
	// 其它厂商单探针仍只用 VersionTimeout=20s，仅异常/损坏入口时整批等待上限由 60s 增至 80s。
	BatchTimeout = 80 * time.Second
	// VersionTimeout 是 DSH 以外厂商的单家版本采集预算。
	// DSH 探针需连续执行 --version/--help/--profile headless --help 三次 CLI，
	// 真实扫描（与多个 ACP 握手并发）下 8s 会误判探测超时；DSH 改走 DSHVersionTimeout。
	VersionTimeout = 20 * time.Second
	// DSHVersionTimeout 是 DSH 整次探针预算：--version 15s + --help 30s + --profile headless --help 30s = 75s，
	// 与 internal/agent/dsh 的 probeVersionTimeout/probeHelpTimeout 对齐（dsh probe_budget_test 锁定不漂移）。
	DSHVersionTimeout = 75 * time.Second
	// ModelTimeout 是模型或发现握手采集预算。
	ModelTimeout = 5 * time.Second
	workerCount  = 4
)

// VendorVersionTimeout 返回单个厂商整次探针预算：DSH 75s（覆盖两次 30s help 与 15s version），其余 20s。
func VendorVersionTimeout(vendor string) time.Duration {
	if vendor == "dsh" {
		return DSHVersionTimeout
	}
	return VersionTimeout
}

// VendorProbeTimeout 是调用方（UI 手动添加、CLI probe）包住单路径探针的外层预算：整次探针预算 + 2s 收尾余量。
func VendorProbeTimeout(vendor string) time.Duration {
	return VendorVersionTimeout(vendor) + 2*time.Second
}

// Instance 是 agents.json 中一条已登记实例；状态互斥，来源可追溯。
type Instance struct {
	ID           string            `json:"id"`
	Vendor       string            `json:"vendor"`
	DriverID     string            `json:"driverId"`
	Label        string            `json:"label"`
	Path         string            `json:"path"`
	Version      string            `json:"version"`
	Status       agent.AgentStatus `json:"status"`
	StatusReason string            `json:"statusReason"`
	Err          string            `json:"err,omitempty"`
	Source       string            `json:"source"`
	ManualPath   string            `json:"manualPath,omitempty"`
	LastSeenOK   *CachedKnown      `json:"lastSeenOK,omitempty"`
	Models       []agent.ModelInfo `json:"models"`
	Caps         agent.Caps        `json:"caps"`
	Bridge       string            `json:"bridge,omitempty"`
	Missing      []string          `json:"missing,omitempty"`
	FixAction    string            `json:"fixAction,omitempty"`
	UpdatedAt    time.Time         `json:"updatedAt"`
}

// CachedKnown 保留上次完整探测到的版本/入口事实，供瞬态失败时参考，不冒充当前可用。
type CachedKnown struct {
	Version string    `json:"version"`
	Path    string    `json:"path"`
	At      time.Time `json:"at"`
}

// ManualEntry 是用户手动指定路径与 CLI 类型的记录，与扫描候选分开存。
type ManualEntry struct {
	ID     string `json:"id"`
	Vendor string `json:"vendor"`
	Path   string `json:"path"`
}

// CacheFile 是 agents.json 的完整磁盘结构。
type CacheFile struct {
	Schema     int                         `json:"schema"`
	Epoch      uint64                      `json:"epoch"`
	Completed  bool                        `json:"completed"`
	LastFullAt time.Time                   `json:"lastFullAt"`
	Instances  []Instance                  `json:"instances"`
	Manual     []ManualEntry               `json:"manual"`
	Models     map[string]ModelChoiceState `json:"models,omitempty"`
}

// ModelChoiceState 记录一个实例的用户模型选择；与当前默认分离。
type ModelChoiceState struct {
	Choice   agent.ModelChoice `json:"choice"`
	Disabled bool              `json:"disabled"`
	Reason   string            `json:"reason,omitempty"`
}

// Candidate 是扫描器提供的一个待探测候选。
type Candidate struct {
	ID       string
	Vendor   string
	DriverID string
	Path     string
	Source   string
}

// Prober 对单个候选执行限时只读探测。实现者不得读取厂商认证文件。
type Prober interface {
	Probe(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error)
}

// ProberFunc 便于函数适配为 Prober。
type ProberFunc func(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error)

// Probe 实现 Prober。
func (f ProberFunc) Probe(ctx context.Context, vendor, driverID, path string) (agent.ProbeResult, error) {
	return f(ctx, vendor, driverID, path)
}

// ModelProber 可选：探测某实例实际可用模型目录；失败不能伪造默认。
type ModelProber interface {
	Models(ctx context.Context, inst Instance) ([]agent.ModelInfo, error)
}

// Options 配置 Scanner 的根目录、候选源、时钟与超时，便于确定性测试。
// Certs 提供通过任务 2 真实校准的驱动证书（键为 driverID）；只有持有 CertifiedAvailable 证书的驱动组合才能标 available。
type Options struct {
	GlobalDir      string
	Candidates     []Candidate
	Prober         Prober
	Models         ModelProber
	Certs          map[string]*calibration.Manifest
	Now            func() time.Time
	Sleep          func(ctx context.Context, d time.Duration) error
	VersionTimeout time.Duration // 0 表示按厂商默认（VendorVersionTimeout）；>0 表示统一覆盖所有厂商（测试/调用方）
	// VendorVersionTimeouts 可选：按 vendor 覆盖整次探针预算，优先于 VersionTimeout 与厂商默认。
	VendorVersionTimeouts map[string]time.Duration
	ModelTimeout          time.Duration
	BatchTimeout          time.Duration
}

// ScanReport 是单批扫描结果报告。
type ScanReport struct {
	Epoch       uint64     `json:"epoch"`
	Skipped     bool       `json:"skipped"`
	CachedHit   bool       `json:"cachedHit"`
	FromRunning bool       `json:"fromRunning"`
	Scanned     []string   `json:"scanned"`
	Instances   []Instance `json:"instances"`
	Warnings    []string   `json:"warnings,omitempty"`
}

type runningScan struct {
	epoch  uint64
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	report ScanReport
}

// Scanner 协调扫描批次、缓存读写与模型选择。并发安全。
type Scanner struct {
	opts Options
	mu   sync.Mutex

	epochNext     uint64
	currentEpoch  uint64
	active        *runningScan
	committedEp   uint64
	manual        []ManualEntry
	lastInstances []Instance
	modelChoices  map[string]ModelChoiceState
	modelCatalog  map[string][]agent.ModelInfo
	modelCaps     map[string]agent.Caps
}

// NewScanner 创建扫描协调器并恢复磁盘上的 epoch、手动项与模型选择。
func NewScanner(opts Options) *Scanner {
	if opts.ModelTimeout <= 0 {
		opts.ModelTimeout = ModelTimeout
	}
	if opts.BatchTimeout <= 0 {
		opts.BatchTimeout = BatchTimeout
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Scanner{
		opts:         opts,
		modelChoices: map[string]ModelChoiceState{},
		modelCatalog: map[string][]agent.ModelInfo{},
		modelCaps:    map[string]agent.Caps{},
	}
	s.loadMemoryFromDisk()
	return s
}

func (s *Scanner) loadMemoryFromDisk() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cf, err := s.loadCacheLocked(); err == nil {
		s.committedEp = cf.Epoch
		s.epochNext = cf.Epoch
		s.lastInstances = append([]Instance(nil), cf.Instances...)
		for k, v := range cf.Models {
			s.modelChoices[k] = v
		}
		s.manual = append([]ManualEntry(nil), cf.Manual...)
	}
	// 独立的用户偏好文件优先级更高，且在未完成全量扫描时也能安全保存手动项与模型原态。
	manual, models := s.loadPrefsLocked()
	if len(manual) > 0 || len(models) > 0 {
		s.manual = manual
		for k, v := range models {
			s.modelChoices[k] = v
		}
	}
}

// StartupScan 在启动时调用：无完整缓存才自动发现，有完整缓存直接返回缓存命中，不自动重扫。
func (s *Scanner) StartupScan(ctx context.Context) (ScanReport, error) {
	s.mu.Lock()
	cf, err := s.loadCacheLocked()
	s.mu.Unlock()
	if err == nil {
		return ScanReport{Epoch: cf.Epoch, CachedHit: true, Instances: append([]Instance(nil), cf.Instances...)}, nil
	}
	return s.Scan(ctx, true)
}

// probeTimeoutFor 解析某厂商整次探针预算：按 vendor 覆盖 > 显式统一 VersionTimeout > 厂商默认。
func (s *Scanner) probeTimeoutFor(vendor string) time.Duration {
	if d := s.opts.VendorVersionTimeouts[vendor]; d > 0 {
		return d
	}
	if s.opts.VersionTimeout > 0 {
		return s.opts.VersionTimeout
	}
	return VendorVersionTimeout(vendor)
}

// ScanAsync 启动异步批次并返回 epoch 与完成通知 channel，供 Skip 或测试驱动取消。
func (s *Scanner) ScanAsync(ctx context.Context, automatic bool) (uint64, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		return s.active.epoch, s.active.done
	}
	rs := s.beginBatchLocked()
	done := rs.done
	go func() {
		_, _ = s.runBatch(ctx, rs, automatic)
	}()
	return rs.epoch, done
}

// Scan 同步执行一批扫描；若已有在途批次则复用该批次而不排队隐式续扫。
func (s *Scanner) Scan(ctx context.Context, automatic bool) (ScanReport, error) {
	s.mu.Lock()
	if s.active != nil {
		act := s.active
		s.mu.Unlock()
		<-act.done
		rep := act.report
		rep.FromRunning = true
		return rep, nil
	}
	rs := s.beginBatchLocked()
	s.mu.Unlock()
	return s.runBatch(ctx, rs, automatic)
}

func (s *Scanner) beginBatchLocked() *runningScan {
	s.epochNext++
	s.currentEpoch = s.epochNext
	ctx, cancel := context.WithCancel(context.Background())
	rs := &runningScan{epoch: s.currentEpoch, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	s.active = rs
	return rs
}

func (s *Scanner) finishBatchLocked(rs *runningScan, rep ScanReport) {
	// 只有当前仍指向该批次时才摘除；无论是否已被 Skip 摘除都不二次 close。
	if s.active == rs {
		s.active.report = rep
		s.active = nil
		close(rs.done)
	}
}

// Rescan 对单家或全部（instanceID 为空）执行显式重探。
func (s *Scanner) Rescan(ctx context.Context, instanceID string) (ScanReport, error) {
	if instanceID == "" {
		return s.Scan(ctx, false)
	}
	s.mu.Lock()
	prev := s.findInstanceLocked(instanceID)
	manual := s.findManualLocked(instanceID)
	var cand Candidate
	if manual != nil {
		cand = Candidate{ID: manual.ID, Vendor: manual.Vendor, DriverID: driverForVendor(manual.Vendor), Path: manual.Path, Source: "manual"}
	} else if prev != nil {
		p := prev.Path
		if prev.ManualPath != "" {
			p = prev.ManualPath
		}
		cand = Candidate{ID: prev.ID, Vendor: prev.Vendor, DriverID: prev.DriverID, Path: p, Source: prev.Source}
	} else {
		for _, c := range s.opts.Candidates {
			if c.ID == instanceID {
				cand = c
				break
			}
		}
	}
	var prevCopy *Instance
	if prev != nil {
		v := *prev
		prevCopy = &v
	}
	s.mu.Unlock()

	if cand.Path == "" {
		return ScanReport{}, fmt.Errorf("instance %q is not registered", instanceID)
	}
	inst := s.probeOne(ctx, cand, prevCopy)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upsertInstanceLocked(inst)
	// 若已有完整缓存则同步写回；没有完整缓存也保存 manual 到 preferences。
	if err := s.saveResultsLocked(false); err != nil {
		return ScanReport{Instances: []Instance{inst}}, err
	}
	return ScanReport{Epoch: s.committedEp, Instances: []Instance{inst}}, nil
}

// runBatch 执行一批并发探测。Skip(epoch) 通过 rs.cancel 立即取消 batch 内部 ctx。
func (s *Scanner) runBatch(ctx context.Context, rs *runningScan, automatic bool) (ScanReport, error) {
	_ = automatic
	batchCtx, batchCancel := context.WithTimeout(rs.ctx, s.opts.BatchTimeout)
	defer batchCancel()

	// 将调用方 ctx 取消也接入 batchCancel。
	stopWatch := context.AfterFunc(ctx, batchCancel)
	defer stopWatch()

	s.mu.Lock()
	cands := s.collectCandidatesLocked()
	manuals := append([]ManualEntry(nil), s.manual...)
	prevMap := map[string]Instance{}
	for _, inst := range s.lastInstances {
		prevMap[inst.ID] = inst
	}
	s.mu.Unlock()

	type job struct {
		cand Candidate
	}
	var jobs []job
	seenKey := map[string]bool{} // key = driverID|path，按入口+路径去重
	manualPaths := map[string]bool{}
	for _, m := range manuals {
		key := driverForVendor(m.Vendor) + "|" + normPath(m.Path)
		manualPaths[normPath(m.Path)] = true
		seenKey[key] = true
		jobs = append(jobs, job{cand: Candidate{ID: m.ID, Vendor: m.Vendor, DriverID: driverForVendor(m.Vendor), Path: m.Path, Source: "manual"}})
	}
	for _, c := range MergeCandidates(cands) {
		key := c.DriverID + "|" + normPath(c.Path)
		// 同一物理路径已被手动项占用时不让自动候选顶替；不同 driver 入口若路径不同照常探测。
		if manualPaths[normPath(c.Path)] || seenKey[key] {
			continue
		}
		seenKey[key] = true
		items := make([]jobItem, len(jobs))
		for k, j := range jobs {
			items[k] = jobItem{cand: j.cand}
		}
		// 确保候选 ID 全局唯一：若候选自带重复 ID，附加序号后缀。
		jobs = append(jobs, job{cand: uniqueCandidateID(c, items)})
	}

	results := make([]Instance, len(jobs))
	probed := make([]bool, len(jobs))
	jobCh := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-batchCtx.Done():
					return
				case idx, ok := <-jobCh:
					if !ok {
						return
					}
					c := jobs[idx].cand
					var prevPtr *Instance
					if p, ok := prevMap[c.ID]; ok {
						v := p
						prevPtr = &v
					}
					results[idx] = s.probeOne(batchCtx, c, prevPtr)
					probed[idx] = true
				}
			}
		}()
	}
feed:
	for i := range jobs {
		select {
		case <-batchCtx.Done():
			break feed
		case jobCh <- i:
		}
	}
	close(jobCh)
	<-waitGroupChan(&wg)

	s.mu.Lock()
	defer s.mu.Unlock()

	skipped := ctx.Err() != nil || rs.ctx.Err() != nil
	batchExpired := batchCtx.Err() != nil && !skipped

	if skipped {
		// 跳过/用户取消：不写缓存，保留内存与磁盘旧完整缓存不变。
		rep := ScanReport{Epoch: rs.epoch, Skipped: true}
		s.finishBatchLocked(rs, rep)
		return rep, nil
	}

	// 未超时且未跳过时构造完整候选结果：未完成探测的项标 broken（探测超时/未运行），绝不出现零值 Instance。
	finalInst := make([]Instance, 0, len(jobs))
	scannedIDs := make([]string, 0, len(jobs))
	for i, j := range jobs {
		c := j.cand
		if probed[i] {
			finalInst = append(finalInst, results[i])
			scannedIDs = append(scannedIDs, c.ID)
			continue
		}
		// 逾期未完成标 broken，原因写「探测超时」，保留已知上次信息供参考。
		inst := Instance{
			ID: c.ID, Vendor: c.Vendor, DriverID: c.DriverID, Label: labelForVendor(c.Vendor),
			Path: c.Path, Source: c.Source, Status: agent.AgentBroken, UpdatedAt: s.opts.Now(),
			StatusReason: "探测超时",
		}
		if prev, ok := prevMap[c.ID]; ok {
			inst = preserveTimeoutFields(inst, prev)
		}
		finalInst = append(finalInst, inst)
	}
	if batchExpired {
		for i := range finalInst {
			if !probed[i] {
				finalInst[i].StatusReason = "探测超时（整批预算到期）"
			}
		}
	}

	// 整批超时未完整完成 -> 不写 Completed=true 缓存，只更新内存报告；显式手动/偏好不受影响。
	rep := ScanReport{Epoch: rs.epoch, Instances: finalInst, Scanned: scannedIDs}
	if batchExpired {
		rep.Warnings = append(rep.Warnings, "整批探测超过期限，逾期未完成项标 broken，本次未提交完整缓存")
		s.lastInstances = finalInst
		s.finishBatchLocked(rs, rep)
		return rep, nil
	}

	if err := s.commitFullScanLocked(rs.epoch, finalInst, manuals); err != nil {
		rep.Warnings = append(rep.Warnings, err.Error())
		s.finishBatchLocked(rs, rep)
		return rep, err
	}
	s.finishBatchLocked(rs, rep)
	return rep, nil
}

func waitGroupChan(wg *sync.WaitGroup) <-chan struct{} {
	ch := make(chan struct{})
	go func() { wg.Wait(); close(ch) }()
	return ch
}

func preserveTimeoutFields(inst Instance, prev Instance) Instance {
	inst.Version = prev.Version
	inst.Models = append([]agent.ModelInfo(nil), prev.Models...)
	inst.LastSeenOK = prev.LastSeenOK
	return inst
}

func uniqueCandidateID(c Candidate, existing []jobItem) Candidate {
	id := c.ID
	if id == "" {
		id = c.DriverID + "-" + shortHash(c.Path)
	}
	used := func(target string) bool {
		for _, j := range existing {
			if j.cand.ID == target {
				return true
			}
		}
		return false
	}
	candidate := id
	for i := 2; used(candidate); i++ {
		candidate = fmt.Sprintf("%s-%d", id, i)
	}
	c.ID = candidate
	return c
}

type jobItem = struct{ cand Candidate }

func (s *Scanner) commitFullScanLocked(epoch uint64, instances []Instance, manuals []ManualEntry) error {
	// 清除已被删除的手动项对应的旧实例，然后替换为新一批完整结果（按 driver+path 或实例 ID 稳定排序由 jobs 顺序保证）。
	cf := &CacheFile{
		Schema:     1,
		Epoch:      epoch,
		Completed:  true,
		LastFullAt: s.opts.Now(),
		Instances:  append([]Instance(nil), instances...),
		Manual:     append([]ManualEntry(nil), manuals...),
		Models:     copyChoices(s.modelChoices),
	}
	if err := s.writeCacheAtomic(cf); err != nil {
		return err
	}
	s.committedEp = epoch
	s.lastInstances = append([]Instance(nil), instances...)
	return nil
}

func copyChoices(in map[string]ModelChoiceState) map[string]ModelChoiceState {
	out := make(map[string]ModelChoiceState, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Skip 立即取消指定 epoch 的扫描：取消 worker ctx、不再启动新探测、不写缓存。
// 返回前等待已开始的 worker 观察到取消并退出；若某 Prober 拒不响应 ctx，其迟到结果只会留在其局部缓冲，绝不写盘。
func (s *Scanner) Skip(epoch uint64) error {
	s.mu.Lock()
	rs := s.active
	if rs == nil || rs.epoch != epoch {
		s.mu.Unlock()
		return nil
	}
	rep := ScanReport{Epoch: epoch, Skipped: true}
	s.finishBatchLocked(rs, rep)
	s.mu.Unlock()

	// 触发 context 取消，让 worker 及正在跑的 probeOne 的 select ctx.Done() 立即返回。
	rs.cancel()
	return nil
}

func (s *Scanner) probeOne(ctx context.Context, c Candidate, prev *Instance) Instance {
	probeID := c.ID
	if probeID == "" {
		probeID = shortID(c.DriverID, c.Path)
	}
	base := Instance{ID: probeID, Vendor: c.Vendor, DriverID: c.DriverID, Label: labelForVendor(c.Vendor), Path: c.Path, Source: c.Source, UpdatedAt: s.opts.Now()}
	if s.opts.Prober == nil {
		base.Status = agent.AgentPendingDriver
		base.StatusReason = "未配置探针"
		return base
	}
	vctx, cancel := context.WithTimeout(ctx, s.probeTimeoutFor(c.Vendor))
	defer cancel()
	type outcome struct {
		p   agent.ProbeResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		p, err := s.opts.Prober.Probe(vctx, c.Vendor, c.DriverID, c.Path)
		ch <- outcome{p, err}
	}()
	var out outcome
	timedOut := false
	select {
	case out = <-ch:
	case <-vctx.Done():
		timedOut = true
		out.err = vctx.Err()
	}
	certOK := false
	if m := s.opts.Certs[c.DriverID]; m != nil {
		certOK = m.CertifiedAvailable() == nil
	}
	inst := classifyProbe(out.p, out.err, timedOut, c.DriverID, certOK, prev, s.opts.Now())
	inst.ID = probeID
	inst.Vendor = c.Vendor
	inst.DriverID = c.DriverID
	inst.Source = c.Source
	inst.Label = labelForVendor(c.Vendor)
	if c.Source == "manual" {
		inst.ManualPath = c.Path
		inst.Path = c.Path
	}
	if c.Source != "manual" && inst.Path == "" {
		inst.Path = c.Path
	}
	return inst
}

func shortID(driverID, p string) string {
	return driverID + "-" + shortHash(p)
}

func shortHash(p string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(normPath(p)))
	return strconv.FormatUint(uint64(h.Sum32()), 16)
}

func (s *Scanner) collectCandidatesLocked() []Candidate {
	return append([]Candidate(nil), s.opts.Candidates...)
}

// AddManual 实探用户手动路径并单独持久化到用户偏好，不被自动候选覆盖。
func (s *Scanner) AddManual(ctx context.Context, id, vendor, path string) (Instance, error) {
	if id == "" || path == "" {
		return Instance{}, errors.New("manual id and path are required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	s.mu.Lock()
	oldManual := append([]ManualEntry(nil), s.manual...)
	updated := false
	for i := range s.manual {
		if s.manual[i].ID == id {
			s.manual[i] = ManualEntry{ID: id, Vendor: vendor, Path: abs}
			updated = true
		}
	}
	if !updated {
		s.manual = append(s.manual, ManualEntry{ID: id, Vendor: vendor, Path: abs})
	}
	s.mu.Unlock()

	// 实探手动路径。
	cand := Candidate{ID: id, Vendor: vendor, DriverID: driverForVendor(vendor), Path: abs, Source: "manual"}
	inst := s.probeOne(ctx, cand, nil)
	inst.ManualPath = abs

	s.mu.Lock()
	defer s.mu.Unlock()
	// 先持久化偏好；写盘失败则回滚内存 manual。
	if err := s.writePrefsAtomic(s.manual, s.modelChoices); err != nil {
		s.manual = oldManual
		return inst, err
	}
	s.upsertInstanceLocked(inst)
	// 若已有完整缓存则同步更新实例列表；没有完整缓存时绝不创建 Completed=true 的假缓存。
	if err := s.saveResultsLocked(false); err != nil {
		return inst, err
	}
	return inst, nil
}

// RemoveManual 删除指定手动项；下次重扫不会再把它当手动项恢复。
func (s *Scanner) RemoveManual(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldManual := append([]ManualEntry(nil), s.manual...)
	oldInstances := append([]Instance(nil), s.lastInstances...)

	kept := make([]ManualEntry, 0, len(s.manual))
	for _, m := range s.manual {
		if m.ID != id {
			kept = append(kept, m)
		}
	}
	s.manual = kept
	instKept := make([]Instance, 0, len(s.lastInstances))
	for _, inst := range s.lastInstances {
		if !(inst.ID == id && inst.Source == "manual") {
			instKept = append(instKept, inst)
		}
	}
	s.lastInstances = instKept
	if err := s.writePrefsAtomic(s.manual, s.modelChoices); err != nil {
		s.manual = oldManual
		s.lastInstances = oldInstances
		return err
	}
	if err := s.saveResultsLocked(false); err != nil {
		s.manual = oldManual
		s.lastInstances = oldInstances
		return err
	}
	return nil
}

// saveResultsLocked 只在已有完整缓存时同步 Instances/Manual 到 agents.json，否则只保存 preferences.json。
func (s *Scanner) saveResultsLocked(_ bool) error {
	cf, err := s.loadCacheLocked()
	if err != nil {
		// 没有完整缓存属正常情况（例如尚未跑完首次全量扫描），只写 preferences 即可。
		return s.writePrefsAtomic(s.manual, s.modelChoices)
	}
	cf.Instances = append([]Instance(nil), s.lastInstances...)
	cf.Manual = append([]ManualEntry(nil), s.manual...)
	cf.Models = copyChoices(s.modelChoices)
	return s.writeCacheAtomic(cf)
}

func (s *Scanner) upsertInstanceLocked(inst Instance) {
	for i := range s.lastInstances {
		if s.lastInstances[i].ID == inst.ID {
			s.lastInstances[i] = inst
			return
		}
	}
	s.lastInstances = append(s.lastInstances, inst)
}

func (s *Scanner) findInstanceLocked(id string) *Instance {
	for i := range s.lastInstances {
		if s.lastInstances[i].ID == id {
			return &s.lastInstances[i]
		}
	}
	if cf, err := s.loadCacheLocked(); err == nil {
		for i := range cf.Instances {
			if cf.Instances[i].ID == id {
				return &cf.Instances[i]
			}
		}
	}
	return nil
}

func (s *Scanner) findManualLocked(id string) *ManualEntry {
	for i := range s.manual {
		if s.manual[i].ID == id {
			return &s.manual[i]
		}
	}
	return nil
}

func normPath(p string) string {
	clean := filepath.ToSlash(filepath.Clean(p))
	b := []byte(clean)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func driverForVendor(v string) string {
	switch v {
	case "dsh":
		return "dsh-native"
	case "claude":
		return "acp-claude"
	case "codex":
		return "acp-codex"
	case "reasonix":
		return "acp-reasonix"
	}
	return "acp"
}

func labelForVendor(v string) string {
	switch v {
	case "dsh":
		return "DeepSeek Harness"
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex"
	case "reasonix":
		return "Reasonix"
	}
	return v
}
