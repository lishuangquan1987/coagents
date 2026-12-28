package ui

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"coagents/internal/agent"

	myui "github.com/egoist/mygo/ui"
)

func m3CLIInventoryTestProjection(d DiscoveryProjection) Projection {
	return Projection{
		Workspaces:      []string{`E:\repo`},
		ActiveSessionID: "s1",
		Sessions:        []SessionProjection{{ID: "s1", Dir: `E:\repo`, DefaultRole: "analyst"}},
		Discovery:       d,
		RoleTemplates: []RoleTemplateSummary{{
			ID: "analyst", Name: "需求分析师", Enabled: true, Source: "builtin", Sandbox: "read-only",
			Members: []RoleMemberSummary{{LocalID: "analyst", MemberID: "analyst.analyst", AgentID: "dsh-main"}},
		}},
	}
}

func newM3CLIInventoryTestController(d DiscoveryProjection) (*m3FakeEngine, *M3Controller) {
	fake := &m3FakeEngine{proj: m3CLIInventoryTestProjection(d)}
	return fake, NewM3Controller(fake)
}

func TestM3CLIInventoryHelpers(t *testing.T) {
	instances := []DriverInstance{
		{ID: "dsh-main", Label: "DSH Main", Version: "1.2.3", Path: `C:\Tools\dsh.exe`, Status: agent.AgentAvailable, StatusReason: "仅供了解"},
		{ID: "broken-empty", Label: "  ", Version: "", Path: "", Status: agent.AgentBroken},
		{ID: "pending-1", Label: "待校准", Status: agent.AgentPendingDriver, StatusReason: "等待校准"},
		{ID: "legacy-1", Label: "", Status: agent.AgentUninstalled},
	}
	if registered, available := m3CLIInventoryCounts(instances); registered != 4 || available != 1 {
		t.Fatalf("汇总应为已登记 4、可用 1；got registered=%d available=%d", registered, available)
	}
	if registered, available := m3CLIInventoryCounts(nil); registered != 0 || available != 0 {
		t.Fatalf("空清单汇总应为 0/0；got registered=%d available=%d", registered, available)
	}
	if got := m3CLIInventoryLabel(instances[1]); got != "broken-empty" {
		t.Fatalf("空 Label 应以 ID 回退：got=%q", got)
	}
	if got := m3CLIInventoryLabel(instances[3]); got != "legacy-1" {
		t.Fatalf("空白 Label 应以 ID 回退：got=%q", got)
	}
	if got := m3CLIInventoryLabel(DriverInstance{}); got != "未命名实例" {
		t.Fatalf("Label/ID 都为空时应标未命名：got=%q", got)
	}
	if got := m3CLIInventoryVersionPathLine(instances[1]); got != "版本：未提供 · 路径：未提供" {
		t.Fatalf("空版本/路径应如实回退：got=%q", got)
	}
	if got := m3CLIInventoryIdentityLine(DriverInstance{}); got != "实例 ID：未提供 · 厂商：未提供 · 驱动：未提供" {
		t.Fatalf("空实例字段应如实回退：got=%q", got)
	}

	wantStatus := map[agent.AgentStatus]string{
		agent.AgentAvailable:     "可用",
		agent.AgentBroken:        "不可用",
		agent.AgentPendingDriver: "待驱动",
		agent.AgentUninstalled:   "未安装",
		"":                       "状态未知",
		agent.AgentStatus("odd"): "未知状态（odd）",
	}
	for status, want := range wantStatus {
		if got := m3CLIInventoryStatusLabel(status); got != want {
			t.Fatalf("状态 %q 标签 got=%q want=%q", status, got, want)
		}
	}
	if got := m3CLIInventoryReasonLine(instances[1]); got != "原因：未提供" {
		t.Fatalf("不可用但无原因时应明确未提供：got=%q", got)
	}
	if got := m3CLIInventoryReasonLine(instances[2]); got != "原因：等待校准" {
		t.Fatalf("不可用原因应原样展示：got=%q", got)
	}
	if got := m3CLIInventoryReasonLine(instances[0]); got != "说明：仅供了解" {
		t.Fatalf("可用实例的 StatusReason 只能作为说明：got=%q", got)
	}
	if got := m3CLIInventoryReasonLine(DriverInstance{Status: agent.AgentAvailable}); got != "" {
		t.Fatalf("可用且无说明时不应补造原因：got=%q", got)
	}

	if got := m3CLIInventoryDiscoveryLine(M3View{}); got != "发现状态：尚无扫描状态记录（仅展示当前投影）" {
		t.Fatalf("无扫描状态时应如实回退：got=%q", got)
	}
	if got := m3CLIInventoryDiscoveryLine(M3View{DiscoveryScanning: true, DiscoveryStatus: "正在收集候选入口…"}); !strings.Contains(got, "扫描中") || !strings.Contains(got, "正在收集候选入口…") {
		t.Fatalf("扫描中状态应透传：got=%q", got)
	}
	if got := m3CLIInventoryDiscoveryLine(M3View{DiscoverySkipped: true}); !strings.Contains(got, "已跳过本批扫描") {
		t.Fatalf("跳过状态应透传：got=%q", got)
	}
	if got := m3CLIInventoryDiscoveryLine(M3View{DiscoveryError: "读取缓存失败"}); !strings.Contains(got, "扫描错误：读取缓存失败") {
		t.Fatalf("错误状态应透传：got=%q", got)
	}
}

// TestM3ViewCarriesCLIDiscoveryStatus 验证 M3View 把发现层扫描状态与全部实例透传给只读总览；
// 未知/空值不得被提升为可用，且纯 View 读取不提交任何 Engine 命令。
func TestM3ViewCarriesCLIDiscoveryStatus(t *testing.T) {
	instances := []DriverInstance{
		{ID: "dsh-main", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH Main", Status: agent.AgentAvailable},
		{ID: "legacy-1", Label: "", Status: agent.AgentUninstalled, StatusReason: "入口已移除"},
	}
	d := DiscoveryProjection{
		Scanning: true, Skipped: true, Epoch: 9, Status: "正在扫描本机 CLI", Error: "读取缓存失败",
		Instances: instances,
	}
	fake, c := newM3CLIInventoryTestController(d)
	v := c.View()
	if !v.DiscoveryScanning || !v.DiscoverySkipped || v.DiscoveryStatus != d.Status || v.DiscoveryError != d.Error {
		t.Fatalf("发现状态未逐字段透传到 M3View：scanning=%v skipped=%v status=%q err=%q",
			v.DiscoveryScanning, v.DiscoverySkipped, v.DiscoveryStatus, v.DiscoveryError)
	}
	if !reflect.DeepEqual(v.DiscoveryInstances, instances) {
		t.Fatalf("全部发现实例（含未安装/空 Label）应原样透传：got=%+v want=%+v", v.DiscoveryInstances, instances)
	}
	if len(fake.cmds) != 0 {
		t.Fatalf("读取 M3View 不应提交 Engine 命令：%+v", fake.cmds)
	}
	// 返回的实例切片与源投影隔离：调用方改 View 副本不得污染 Engine 投影。
	v.DiscoveryInstances[0].Label = "MUTATED"
	if fake.proj.Discovery.Instances[0].Label != "DSH Main" {
		t.Fatalf("M3View.DiscoveryInstances 应与源投影隔离：source=%q", fake.proj.Discovery.Instances[0].Label)
	}

	// 零值安全：无发现状态/实例时仍可渲染，不把 0 实例伪装成可用。
	fake.proj.Discovery = DiscoveryProjection{}
	v = c.View()
	if v.DiscoveryScanning || v.DiscoverySkipped || v.DiscoveryStatus != "" || v.DiscoveryError != "" || len(v.DiscoveryInstances) != 0 {
		t.Fatalf("空发现投影应映射为零值：%+v", v)
	}

	// 同一 controller 的后续 View 必须重新读取最新投影：LocalEngine 异步扫描由 Scanning=true/旧实例
	// 迁移到完成/错误/新实例后，下一次 View 立即反映新状态，不缓存旧 Discovery。
	fake.proj.Discovery = DiscoveryProjection{
		Status: "扫描完成", Error: "",
		Instances: []DriverInstance{{
			ID: "claude-1", Vendor: "claude", DriverID: "acp-claude", Label: "Claude Code",
			Status: agent.AgentBroken, StatusReason: "桥接缺失",
		}},
	}
	latest := c.View()
	if latest.DiscoveryScanning || latest.DiscoverySkipped || latest.DiscoveryStatus != "扫描完成" || latest.DiscoveryError != "" ||
		len(latest.DiscoveryInstances) != 1 || latest.DiscoveryInstances[0].ID != "claude-1" ||
		latest.DiscoveryInstances[0].Status != agent.AgentBroken || latest.DiscoveryInstances[0].StatusReason != "桥接缺失" {
		t.Fatalf("再次 View 应读到异步扫描后的最新发现状态/实例：%+v instances=%+v", latest, latest.DiscoveryInstances)
	}
}

// TestM3RootCLIInventoryShowsAllInstances 用真实桌面尺寸渲染默认 M3 根视图，验证全局总览列出四种真实状态、
// 空 Label/版本/路径回退与不可用原因，位于右侧滚动区角色团队之后；空聊天时标题及完整实例清单在首屏内、
// 最后一个实例行仍在固定 footer 之上（不只是标题可见），footer 保留且不提交任何命令。
func TestM3RootCLIInventoryShowsAllInstances(t *testing.T) {
	d := DiscoveryProjection{
		Scanning: true, Epoch: 7, Status: "正在收集候选入口…",
		Instances: []DriverInstance{
			{ID: "dsh-main", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH Main", Path: `C:\Tools\dsh.exe`, Version: "1.2.3", Status: agent.AgentAvailable},
			{ID: "broken-1", Vendor: "claude", DriverID: "acp-claude", Label: "损坏入口", Path: `C:\Tools\broken.exe`, Version: "0.8.0", Status: agent.AgentBroken, StatusReason: "入口损坏"},
			{ID: "pending-1", Vendor: "codex", DriverID: "acp-codex", Label: "待校准", Path: `C:\Tools\pending.exe`, Status: agent.AgentPendingDriver, StatusReason: "等待校准"},
			{ID: "legacy-empty", Vendor: "reasonix", DriverID: "", Label: "   ", Status: agent.AgentUninstalled},
		},
	}
	fake, c := newM3CLIInventoryTestController(d)
	tt := myui.NewTester(func() { renderM3Root(c.View(), c, M3Actions{}, nil) }, 1584, 1067)
	defer tt.Close()
	tt.Frame()

	texts := tt.Texts()
	joined := strings.Join(texts, "\n")
	for _, want := range []string{
		"本机 Agent CLI",
		"已登记 4 个实例，可用 1 个",
		"清单来自当前发现投影",
		"发现状态：扫描中；正在收集候选入口…",
		"DSH Main",
		"实例 ID：dsh-main · 厂商：dsh · 驱动：dsh-native",
		`版本：1.2.3 · 路径：C:\Tools\dsh.exe`,
		"损坏入口",
		"原因：入口损坏",
		"待校准",
		"原因：等待校准",
		"原因：未提供",
		"版本：未提供 · 路径：未提供",
		"实例 ID：legacy-empty · 厂商：reasonix · 驱动：未提供",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("本机 Agent CLI 总览缺少 %q；texts=%v", want, texts)
		}
	}
	for _, want := range []string{"可用", "不可用", "待驱动", "未安装"} {
		if !slices.Contains(texts, want) {
			t.Fatalf("状态标签 %q 未按真实中文状态渲染；texts=%v", want, texts)
		}
	}
	invRect, ok := tt.Find("本机 Agent CLI")
	if !ok {
		t.Fatalf("未找到“本机 Agent CLI”总览卡；texts=%v", texts)
	}
	roleRect, ok := tt.Find("角色团队（多成员 / 多实例）")
	if !ok {
		t.Fatalf("未找到角色团队卡；texts=%v", texts)
	}
	if invRect.Y <= roleRect.Y {
		t.Fatalf("总览卡应位于右侧滚动区角色团队之后：inventory=%+v roleTeam=%+v", invRect, roleRect)
	}
	if invRect.Y < 0 || invRect.Y+invRect.H > 1067 {
		t.Fatalf("空聊天时总览卡应在 1584x1067 首屏可见：inventory=%+v", invRect)
	}
	if footerRect, ok := tt.Find("发送消息"); ok && invRect.Y+invRect.H > footerRect.Y {
		t.Fatalf("总览卡不应被固定输入面板遮挡：inventory=%+v footer=%+v", invRect, footerRect)
	}
	// 仅检查卡片标题不足以证明 4 个实例全部可见：最后一个实例（未安装、无原因）的原因行位于卡片
	// 最下方，空聊天时初始仍在首屏滚动区下方。断言它存在于内容中，再通过右侧滚动区向下滚动，
	// 确认该行进入 1584×1067 视口且没有被固定 footer 标题遮挡（完整清单可滚动查看）。
	lastLine, ok := tt.Find("原因：未提供")
	if !ok {
		t.Fatalf("未找到最后一个实例的原因行“原因：未提供”；texts=%v", texts)
	}
	if lastLine.Y <= invRect.Y {
		t.Fatalf("最后一个实例行应位于总览标题下方：last=%+v title=%+v", lastLine, invRect)
	}
	scrolled := false
	for i := 0; i < 12; i++ {
		tt.Scroll(myui.Point{X: 800, Y: 500}, 0, 360)
		line, lok := tt.Find("原因：未提供")
		footer, fok := tt.Find("发送消息")
		if lok && fok && line.Y >= 0 && line.Y+line.H <= 1067 && line.Y+line.H <= footer.Y {
			lastLine, scrolled = line, true
			break
		}
	}
	if !scrolled {
		t.Fatalf("向下滚动右侧内容区后，最后一个实例 reason 行仍未进入视口/未避开固定 footer：last=%+v", lastLine)
	}
	if _, ok := tt.Find("发送"); !ok {
		t.Fatal("加入只读总览后底部发送面板应仍存在")
	}
	assertSendFooterPinnedAtBottom(t, tt, "带本机 Agent CLI 总览")
	for _, unwanted := range []string{"重新扫描", "手动添加路径", "安装桥接"} {
		if tt.HasText(unwanted) {
			t.Fatalf("只读总览不应出现操作入口 %q；texts=%v", unwanted, texts)
		}
	}
	if len(fake.cmds) != 0 {
		t.Fatalf("渲染/读取只读总览不得提交任何 Engine 命令：%+v", fake.cmds)
	}
}

// TestM3RootCLIInventoryEmptyAndErrorStates 验证零实例空态、跳过/错误状态透传与真实发现指引；无假实例、无操作命令。
func TestM3RootCLIInventoryEmptyAndErrorStates(t *testing.T) {
	d := DiscoveryProjection{
		Skipped: true, Epoch: 2, Status: "扫描结束（未写入完整缓存）", Error: "读取缓存失败",
	}
	fake, c := newM3CLIInventoryTestController(d)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() { renderM3Root(c.View(), c, M3Actions{}, rev) }, 1584, 1067)
	defer tt.Close()
	tt.Frame()

	texts := tt.Texts()
	joined := strings.Join(texts, "\n")
	for _, want := range []string{
		"本机 Agent CLI",
		"已登记 0 个实例，可用 0 个",
		"发现状态：已跳过本批扫描；扫描结束（未写入完整缓存）；扫描错误：读取缓存失败",
		"暂无已登记实例（0 个可用）",
		"可由 Coagents 的发现扫描或显式入口登记本机 CLI",
		"不代表本机全部已安装 CLI",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("空态/错误态总览缺少 %q；texts=%v", want, texts)
		}
	}
	if strings.Contains(joined, "实例 ID：") {
		t.Fatalf("0 实例时不得渲染实例行：texts=%v", texts)
	}
	if len(fake.cmds) != 0 {
		t.Fatalf("空态/错误态渲染不得提交任何 Engine 命令：%+v", fake.cmds)
	}

	// 异步发现完成后经既有 rev 刷新：空态卡在同一 Tester 中重渲染为最新状态/实例，不缓存旧空态。
	fake.proj.Discovery = DiscoveryProjection{
		Status: "扫描完成",
		Instances: []DriverInstance{{
			ID: "dsh-ready", Vendor: "dsh", DriverID: "dsh-native", Label: "DSH Ready",
			Version: "2.0.0", Path: `C:\Tools\dsh.exe`, Status: agent.AgentAvailable,
		}},
	}
	rev.Update(func(n int) int { return n + 1 })
	tt.Frame()
	updated := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"已登记 1 个实例，可用 1 个", "发现状态：扫描完成", "DSH Ready"} {
		if !strings.Contains(updated, want) {
			t.Fatalf("异步扫描完成后经 rev 刷新应显示 %q；texts=%v", want, tt.Texts())
		}
	}
	if strings.Contains(updated, "已登记 0 个实例") || strings.Contains(updated, "扫描错误：读取缓存失败") {
		t.Fatalf("刷新后不得残留旧空态/旧错误文案：texts=%v", tt.Texts())
	}
	if len(fake.cmds) != 0 {
		t.Fatalf("异步刷新渲染不得提交任何 Engine 命令：%+v", fake.cmds)
	}
}
