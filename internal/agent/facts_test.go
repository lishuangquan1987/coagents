package agent_test

import (
	"coagents/internal/agent"
	"coagents/internal/agent/acp"
	"coagents/internal/agent/dsh"
)

// 编译期锁定：可选事实接口与既有真实驱动的签名一致。
// dsh 直接实现 FactsAgent；acp 实现 LastStopFactsAgent（每成员独立 driver 由 driverboot 决定）。
var (
	_ agent.FactsAgent         = (*dsh.Driver)(nil)
	_ agent.LastStopFactsAgent = (*acp.Driver)(nil)
)
