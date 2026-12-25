package agent

import "context"

// FactsAgent 是可选驱动能力：Run 同时返回本轮保守的停止事实（未观测项留在 Unknown*，绝不从退出码推断已停止）。
type FactsAgent interface {
	RunWithFacts(ctx context.Context, req Request, ev chan<- Event) (Result, StopFacts, error)
}

// LastStopFactsAgent 可选：返回最近一次已结束 Run 记录的停止事实（Run 开始时必须重置，避免残留上一次取消的事实）。
type LastStopFactsAgent interface {
	LastStopFacts() StopFacts
}
