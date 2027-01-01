package acp

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"coagents/internal/agent"
)

// TestRunFlushesQueuedEventsBeforeReturn 回归 Round106 的既有 flake：模型通知先于 session/prompt 回复入队，
// 旧 finishEvents 立即取消转发 goroutine，队列中已入队但尚未转发的事件会被遗留并只计 dropped。低并发调度
// （GOMAXPROCS=1）显著提高复现概率：pre-fix overlay 下本测试单独 -count=10 约 9-10/10 FAIL（reviewer 独立
// 10/10、lead 重录 9/10），同包旧用例 TestACPUnsupportedCapabilityNotGuessed 单独 -count=5 为 4/5 FAIL；
// 单轮组合运行可能相互调度而个别 PASS，因此不是“每次必红”的确定性同步探针。修复后停转发时按序非阻塞投递
// 剩余队列，容量足够的事件（thinking/hello/world）必须全部在 Run 返回前进入 ev，且不应报告 dropped。
func TestRunFlushesQueuedEventsBeforeReturn(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "flush-wire.jsonl")
	d := newHelperDriver(t, "caps-minimal", logPath, nil)
	ev := make(chan agent.Event, 64)
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "say hello", Approval: agent.ApprovalPolicy("never"),
	}, ev)
	if err != nil {
		t.Fatalf("Run failed: %v (res=%+v)", err, res)
	}
	if res.Final != "hello world" {
		t.Fatalf("unexpected Final=%q, want hello world", res.Final)
	}

	sawThinking := false
	part1 := false
	part2 := false
	for {
		select {
		case e := <-ev:
			switch e.Kind {
			case agent.EventThinking:
				if strings.Contains(e.Text, "thinking") {
					sawThinking = true
				}
			case agent.EventText:
				if e.Text == "hello " {
					part1 = true
				}
				if e.Text == "world" {
					part2 = true
				}
			case agent.EventStatus:
				if strings.Contains(e.Text, "events dropped") {
					t.Fatalf("ev 缓冲容量充足时不应报告 dropped: %q", e.Text)
				}
			}
		default:
			if !sawThinking || !part1 || !part2 {
				t.Fatalf("已入队通知而未在返回前全部投递: thinking=%v part1=%v part2=%v", sawThinking, part1, part2)
			}
			return
		}
	}
}
