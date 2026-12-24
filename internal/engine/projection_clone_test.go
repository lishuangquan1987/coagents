package engine

import (
	"fmt"
	"sync"
	"testing"

	"coagents/internal/store"
)

// TestProjectionReturnsDeepIsolatedCopy 固化 Projection 的只读契约：
// 外部修改返回的 map 不能让后续 Projection 读到污染，也不能改写 Engine 已发布的投影。
func TestProjectionReturnsDeepIsolatedCopy(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e, sid, _ := startTestEngine(t, st, NoopRunner{})

	first := e.Projection()
	if len(first.Sessions) == 0 || first.Sessions[sid].ID != sid {
		t.Fatalf("前置：Projection 应包含已启动的会话 %s: %+v", sid, first.Sessions)
	}
	// 直接改写返回快照的顶层 map 与嵌套 bindings map。
	delete(first.Sessions, sid)
	first.Facts["injected"] = "by-caller"

	second := e.Projection()
	got, ok := second.Sessions[sid]
	if !ok || got.ID != sid {
		t.Fatalf("修改前一份 Projection 的 Sessions 不得影响 Engine 已发布投影: %+v", second.Sessions)
	}
	if _, polluted := second.Facts["injected"]; polluted {
		t.Fatal("修改前一份 Projection 的 Facts 不得写入 Engine 已发布投影")
	}
	// 返回的快照之间也不得共享嵌套 map。
	second.Sessions[sid] = got
	got.Bindings["coder.c1"] = got.Bindings["coder.c1"]
	delete(got.Bindings, "coder.c1")
	third := e.Projection()
	if _, still := third.Sessions[sid].Bindings["coder.c1"]; !still {
		t.Fatal("修改快照的嵌套 Bindings map 不得影响后续 Projection 快照")
	}
}

// TestProjectionConcurrentReadsWhileLoopPublishes 验证外部并发读 Projection 与 Engine loop
// 重建投影同时发生时不会出现 map 并发读写（历史缺陷：cloneProjection 把 JSON 解回浅拷贝的同一批 map）。
func TestProjectionConcurrentReadsWhileLoopPublishes(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e, sid, runID := startTestEngine(t, st, NoopRunner{})

	const readers = 6
	const readsPerReader = 80
	var wg sync.WaitGroup
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for i := 0; i < readsPerReader; i++ {
				p := e.Projection()
				// 读者像普通调用方一样读取/修改自己的快照副本。
				_ = p.Sessions[sid].ID
				_ = len(p.Runs[runID].Steps)
				p.Facts[fmt.Sprintf("reader-%d-%d", idx, i)] = "local"
				delete(p.Sessions, sid)
			}
		}(r)
	}
	// 同时不断向 loop 提交命令，强制 rebuildProjection 与读者竞争。
	// 未知命令本身会被拒绝（错误不影响本次要测的投影读并发），但 loop 仍会重建并发布投影。
	for i := 0; i < 60; i++ {
		if _, err := e.Submit(Command{
			ID: fmt.Sprintf("projection-probe-%d", i), RunID: runID, Kind: "projection-probe-unknown",
		}); err == nil {
			t.Fatalf("未知命令不应被接受（用于触发错误路径重建）")
		}
	}
	wg.Wait()
	if p := e.Projection(); p.Sessions[sid].ID != sid {
		t.Fatalf("并发读取后 Engine 投影被破坏: %+v", p.Sessions)
	}
}
