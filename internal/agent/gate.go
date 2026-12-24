package agent

import "encoding/json"

// 本文件定义驱动侧的写域准入门窄契约。
// 依赖方向约束：internal/agent 及其子包（acp/dsh）不得 import internal/engine；
// engine 装配处用 ScopeManager.Admit 适配 AdmitGate 后经 Request.Gate 注入驱动。

// GatePermission 是准入门使用的冻结权限快照（来自冻结角色规则，不来自模型自述）。
type GatePermission struct {
	Sandbox  SandboxPolicy // read-only | workspace-write | full
	ReadOnly bool          // 与 Sandbox=="read-only" 等价的显式标记
}

// GateRequest 是驱动在每次实际执行 tool/RPC/进程/模型回合之前提交的写域准入请求。
// 工具调用必须用 DescribeHostAction 等成熟声明输出填充 Plan（含 ReadKeys/WriteKeys/Tool）；
// 模型回合/进程启动使用步骤级 ActionPlan。
type GateRequest struct {
	IntentID     string // 关联的写域预留 IntentID（engine 侧 scopeIntentID；无预留为空）
	RunID        string
	SessionID    string
	Member       string
	Kind         string          // tool | rpc | model
	Tool         string          // 工具/方法名（与 Plan.Tool 一致）
	Plan         ActionPlan      // 执行前声明的动作计划
	Args         json.RawMessage // 工具原始参数 JSON（模型回合为 nil）
	Cwd          string          // 执行工作区根（路径解析基准）
	RepoIdentity string          // Engine 侧规范仓库身份（可空；空时按保守方式参与比对）
	Frozen       GatePermission
}

// GateDecision 是准入门判定结果。Allowed=false 时调用方必须终止本次执行并如实上报。
// Status 语义与 engine 的 ScopeAdmitted/ScopeDenied/ScopeBlocked 一致。
type GateDecision struct {
	Allowed   bool
	Status    string
	Reasons   []string
	Conflicts []string
	Evidence  string
}

// AdmitGate 是驱动在每次真实执行前调用的写域准入门窄接口。
// 由 engine/cmd 装配处把 ScopeManager.Admit 适配进来；拒绝时驱动绝不执行该动作。
type AdmitGate interface {
	AdmitAction(req GateRequest) GateDecision
}

// AdmitGateFunc 允许用闭包实现 AdmitGate（测试夹具与轻量适配）。
type AdmitGateFunc func(GateRequest) GateDecision

// AdmitAction 实现 AdmitGate 接口。
func (f AdmitGateFunc) AdmitAction(req GateRequest) GateDecision { return f(req) }

// ErrScopeBlocked 表示真实执行被写域准入门拒绝（ScopeBlocked/ScopeDenied）。
// 步骤必须按失败/needs-human 归约并保留原因，绝不能当作成功继续。
const ErrScopeBlocked ErrKind = "scope-blocked"
