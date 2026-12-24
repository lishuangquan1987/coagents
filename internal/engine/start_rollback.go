package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"coagents/internal/worktree"
)

// startMissionPreState 记录 session.start 开始前规范 mission 分支/工作树的存在状态。
// 回滚只清理本次 initRunMission 新建的 Git 副作用，命令前已存在的分支或工作树绝不动。
type startMissionPreState struct {
	eligible          bool
	repo              string
	branch            string
	branchRef         string
	missionDir        string
	parentDir         string
	parentExisted     bool
	branchExisted     bool
	missionDirExisted bool
}

// startRollback 记录一次 session.start 通过校验后新建的内存与磁盘状态；命令普通失败时由 defer 回滚，
// 避免留下同 ID 的“僵尸”冻结会话/run 遮蔽工作台草稿。
type startRollback struct {
	e         *Engine
	sid       string
	sess      *SessionState
	runID     string
	seqBefore int
	mission   startMissionPreState
	committed bool
}

// beginStartRollback 在 session.start 即将写入前固定回滚所需的前置状态。此时已确认 sid/runID
// 及对应磁盘路径在命令前不存在，因此本次新建的 run 目录、session 文件可以安全清理。
func (e *Engine) beginStartRollback(sess *SessionState, runID, repo, missionRef string) *startRollback {
	return &startRollback{
		e: e, sid: sess.ID, sess: sess, runID: runID, seqBefore: e.seq,
		mission: e.captureStartMissionPreState(runID, repo, missionRef),
	}
}

func (e *Engine) captureStartMissionPreState(runID, repo, missionRef string) startMissionPreState {
	var ms startMissionPreState
	if repo == "" {
		return ms
	}
	branch, err := worktree.MissionBranch(runID)
	if err != nil {
		return ms
	}
	expectedRef := "refs/heads/" + branch
	normRef := normalizeAutoMissionRef(strings.TrimSpace(missionRef))
	// 与 initRunMission 的入口条件一致：仅空引用、本 run 规范引用或继承的规范 mission 引用会创建本 run 分支。
	if strings.TrimSpace(missionRef) != "" && normRef != expectedRef && !isCanonicalCoagentsMissionRef(normRef) {
		return ms
	}
	ms.eligible = true
	ms.repo = repo
	ms.branch = branch
	ms.branchRef = expectedRef
	ms.missionDir = filepath.Join(repo, ".coagents", "worktrees", runID, "mission-wt")
	ms.parentDir = filepath.Dir(ms.missionDir)
	if _, serr := os.Stat(ms.parentDir); serr == nil {
		ms.parentExisted = true
	}
	if _, serr := os.Stat(ms.missionDir); serr == nil {
		ms.missionDirExisted = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if ref, rerr := gitRevParse(ctx, repo, expectedRef); rerr == nil && isHexGitOID(ref) {
		ms.branchExisted = true
	}
	return ms
}

// commit 标记命令已成功提交（或按约定保留 feed 写失败的 needs-human 状态），此后 defer 不再回滚。
func (r *startRollback) commit() { r.committed = true }

// rollback 清除本次 session.start 已写入的内存与磁盘状态。返回清理过程中的错误，由调用方用
// errors.Join 附在原错误之后，既不吞掉原错误，也不掩盖清理失败。
func (r *startRollback) rollback() error {
	if r.committed {
		return nil
	}
	r.committed = true
	e := r.e
	var errs []error

	// 先移出队列：handleCommand 在命令失败后仍会调用 scheduleAfterChange，队列里不能留下本次 run 的对象。
	e.queue = dropQueuedJobsForRun(e.queue, r.runID)
	if e.sessions[r.sid] == r.sess {
		delete(e.sessions, r.sid)
	}
	if st := e.runs[r.runID]; st != nil && st.SessionID == r.sid {
		delete(e.runs, r.runID)
	}
	r.sess.RunIDs = nil
	r.sess.CurrentRunID = ""
	// 本次命令内只有这里会推进 e.seq（registerPackages/enqueueStep），单线程 loop 下整体恢复是安全的。
	e.seq = r.seqBefore

	runDir := e.st.RunDir(r.runID)
	if _, serr := os.Stat(runDir); serr == nil {
		if rerr := os.RemoveAll(runDir); rerr != nil {
			errs = append(errs, fmt.Errorf("清理本次新建 run 目录 %s: %w", runDir, rerr))
		}
	}
	sessionPath := filepath.Join(e.st.Root(), "sessions", r.sess.ID+".json")
	if _, serr := os.Stat(sessionPath); serr == nil {
		if rerr := os.Remove(sessionPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("清理本次新建 session 文件 %s: %w", sessionPath, rerr))
		}
	}
	if merr := r.rollbackMission(); merr != nil {
		errs = append(errs, merr)
	}
	return errors.Join(errs...)
}

func dropQueuedJobsForRun(queue []*queuedJob, runID string) []*queuedJob {
	kept := make([]*queuedJob, 0, len(queue))
	for _, j := range queue {
		if j != nil && j.RunID != runID {
			kept = append(kept, j)
		}
	}
	return kept
}

// rollbackMission 尽力清理本次 initRunMission 新建的 mission 分支与工作树：只清命令前不存在、
// 命令后出现的副作用，命令前已存在的一律保留。清理失败如实返回，不误删既有数据。
func (r *startRollback) rollbackMission() error {
	m := r.mission
	if !m.eligible {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var errs []error
	if !m.missionDirExisted {
		if _, serr := os.Stat(m.missionDir); serr == nil {
			if _, rerr := gitOutput(ctx, m.repo, "worktree", "remove", "--force", m.missionDir); rerr != nil {
				// 中途失败未注册为 worktree，或 remove 失败：目录级兜底后 prune 管理条目。
				if oerr := os.RemoveAll(m.missionDir); oerr != nil {
					errs = append(errs, fmt.Errorf("清理本次新建 mission worktree %s（git worktree remove 亦失败: %v）: %w", m.missionDir, rerr, oerr))
				} else if _, perr := gitOutput(ctx, m.repo, "worktree", "prune"); perr != nil {
					errs = append(errs, fmt.Errorf("清理 mission worktree 管理条目: %w", perr))
				}
			}
			if !m.parentExisted {
				_ = os.Remove(m.parentDir) // 仅在空目录时成功；还有其它内容则保留
			}
		}
	}
	if !m.branchExisted {
		if ref, gerr := gitRevParse(ctx, m.repo, m.branchRef); gerr == nil && isHexGitOID(ref) {
			if _, berr := gitOutput(ctx, m.repo, "branch", "-D", m.branch); berr != nil {
				errs = append(errs, fmt.Errorf("清理本次新建 mission 分支 %s: %w", m.branch, berr))
			}
		}
	}
	return errors.Join(errs...)
}
