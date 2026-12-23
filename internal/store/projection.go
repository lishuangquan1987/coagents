package store

import "os"

// RunView 是 run 的只读摘要视图，不含 UI 本地折叠/焦点状态。
type RunView struct {
	ID             string `json:"id"`
	State          string `json:"state"`
	Frozen         bool   `json:"frozen"`
	EventCount     int    `json:"eventCount"`
	LastSeq        uint64 `json:"lastSeq"`
	JournalCorrupt bool   `json:"journalCorrupt"`
	NeedsHuman     bool   `json:"needsHuman"`
}

// Projection 是只读服务端投影（折叠、展开属于 UI 本地状态，不写入这里）。
type Projection struct {
	Run           RunView
	Meta          Meta
	ReadView      []EventRecord
	HistoryEvents []EventRecord
}

func (s *Store) buildProjectionLocked(runID string, m Meta, events []EventRecord) Projection {
	copied := make([]EventRecord, len(events))
	for i, e := range events {
		e.Data = copyBytes(e.Data)
		copied[i] = e
	}
	return Projection{
		Run: RunView{
			ID:             runID,
			State:          m.State,
			Frozen:         m.Frozen,
			EventCount:     len(copied),
			LastSeq:        m.LastEventSeq,
			JournalCorrupt: m.JournalCorrupt,
			NeedsHuman:     m.NeedsHuman,
		},
		Meta:          m,
		ReadView:      append([]EventRecord(nil), copied...),
		HistoryEvents: append([]EventRecord(nil), copied...),
	}
}

func cloneProjection(p Projection) Projection {
	out := p
	out.ReadView = append([]EventRecord(nil), p.ReadView...)
	out.HistoryEvents = append([]EventRecord(nil), p.HistoryEvents...)
	return out
}

// Projection 返回只读投影。内存未加载或进程重启时，从磁盘 events.jsonl 完整前缀重放恢复；
// 折叠状态不在其中。
func (s *Store) Projection(runID string) (Projection, error) {
	if err := s.checkOpen(); err != nil {
		return Projection{}, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	jst, err := ReadJournalFile(s.eventsPath(runID))
	if err != nil {
		return Projection{}, err
	}
	m, err := s.loadMetaUnlocked(runID)
	if err != nil {
		return Projection{}, err
	}
	fi, _ := os.Stat(s.eventsPath(runID))
	var curSize int64
	if fi != nil {
		curSize = fi.Size()
	}

	s.mu.Lock()
	p, ok := s.proj[runID]
	cachedSize := s.projSize[runID]
	s.mu.Unlock()
	// 缓存仅在与磁盘完整前缀（事件条数、最后序号、文件字节长度）完全一致时命中；
	// 一旦 journal 有新增/改动或缓存作废，就从完整前缀重建，绝不返回漏事件的陈旧投影。
	if ok && cachedSize == curSize && p.Run.LastSeq == jst.CompleteSeq && len(p.ReadView) == len(jst.Records) {
		return cloneProjection(p), nil
	}
	proj := s.buildProjectionLocked(runID, m, jst.Records)
	proj.Run.LastSeq = jst.CompleteSeq
	proj.Run.JournalCorrupt = jst.Corrupt
	s.mu.Lock()
	s.proj[runID] = proj
	s.projSize[runID] = curSize
	s.mu.Unlock()
	return cloneProjection(proj), nil
}
