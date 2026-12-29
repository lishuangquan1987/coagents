package acp

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"coagents/internal/agent"
)

func TestRunRefusesInteractiveApprovalWithRestrictedSandbox(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "both")
	for _, tc := range []struct {
		name         string
		sandbox      agent.SandboxPolicy
		reqApproval  agent.ApprovalPolicy
		roleApproval agent.ApprovalPolicy
	}{
		{name: "read-only req ask", sandbox: agent.SandboxPolicy("read-only"), reqApproval: agent.ApprovalPolicy("ask")},
		{name: "workspace-write req ask", sandbox: agent.SandboxPolicy("workspace-write"), reqApproval: agent.ApprovalPolicy("ask")},
		{name: "read-only role ask", sandbox: agent.SandboxPolicy("read-only"), roleApproval: agent.ApprovalPolicy("ask")},
		{name: "workspace-write role ask", sandbox: agent.SandboxPolicy("workspace-write"), roleApproval: agent.ApprovalPolicy("ask")},
		{name: "read-only default ask", sandbox: agent.SandboxPolicy("read-only")},
		{name: "workspace-write default ask", sandbox: agent.SandboxPolicy("workspace-write")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			logPath := filepath.Join(tmp, "wire.jsonl")
			cbCalls := 0
			d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
				c.ModeSandbox = true
				c.HostPolicy = agent.HostPolicy{
					ReadFiles: true, WriteFiles: true, Terminal: true,
					RequestPermission: true, WritableRoots: []string{tmp},
				}
				c.RequestApproval = func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
					cbCalls++
					yes := true
					a.Answer = &yes
					return a, nil
				}
			})
			if tc.reqApproval == "" && tc.roleApproval == "" && d.cfg.ApprovalPolicy != "" {
				t.Fatalf("default ask case must have empty req/role/Config approval, got Config=%q", d.cfg.ApprovalPolicy)
			}
			req := agent.Request{Cwd: tmp, Prompt: "must not start", Sandbox: tc.sandbox, Approval: tc.reqApproval}
			if tc.roleApproval != "" {
				req.Role = agent.RoleSpec{Approval: tc.roleApproval}
			}
			res, err := d.Run(context.Background(), req, nil)
			if !errors.Is(err, ErrApprovalUnsupported) {
				t.Fatalf("restricted sandbox with effective approval=ask must be refused: err=%v res=%+v", err, res)
			}
			if res.Err == nil || !errors.Is(res.Err, ErrApprovalUnsupported) {
				t.Fatalf("Result.Err must carry ErrApprovalUnsupported too: %+v", res)
			}
			if cbCalls != 0 {
				t.Fatalf("approval callback must not be consulted for a refused combination: calls=%d", cbCalls)
			}
			recs := readLogRecords(t, logPath)
			for _, method := range []string{"initialize", "session/new", "session/set_mode", "session/prompt"} {
				if hasMethod(recs, method) {
					t.Fatalf("refused combination must not start/communicate with bridge; found %s", method)
				}
			}
		})
	}
}

func TestRunRestrictedSandboxNeverApprovalStillRuns(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "both")
	for _, policy := range []agent.SandboxPolicy{"read-only", "workspace-write"} {
		t.Run(string(policy), func(t *testing.T) {
			tmp := t.TempDir()
			logPath := filepath.Join(tmp, "wire.jsonl")
			cbCalls := 0
			d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
				c.ModeSandbox = true
				c.HostPolicy = agent.HostPolicy{
					ReadFiles: true, WriteFiles: true, Terminal: true,
					RequestPermission: true, WritableRoots: []string{tmp},
				}
				c.ApprovalPolicy = agent.ApprovalPolicy("ask")
				c.RequestApproval = func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
					cbCalls++
					yes := true
					a.Answer = &yes
					return a, nil
				}
			})
			res, err := d.Run(context.Background(), agent.Request{
				Cwd: tmp, Prompt: "never approval should still run with mode sandbox",
				Sandbox: policy, Approval: agent.ApprovalPolicy("never"),
			}, nil)
			if err != nil || res.Err != nil {
				t.Fatalf("explicit approval=never with verified mode sandbox should run: err=%v res=%+v", err, res)
			}
			if cbCalls != 0 {
				t.Fatalf("never approval must not consult callback: calls=%d", cbCalls)
			}
			if d.Caps().IntermediateAsk {
				t.Fatal("restricted sandbox must not advertise the host request-permission channel")
			}
		})
	}
}

func TestRunRefusesAskWithModeSandboxForAllSandboxPolicies(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "both")
	for _, tc := range []struct {
		name         string
		sandbox      agent.SandboxPolicy
		reqApproval  agent.ApprovalPolicy
		roleApproval agent.ApprovalPolicy
	}{
		{name: "full req ask", sandbox: agent.SandboxPolicy("full"), reqApproval: agent.ApprovalPolicy("ask")},
		{name: "unrestricted role ask", sandbox: agent.SandboxPolicy("unrestricted"), roleApproval: agent.ApprovalPolicy("ask")},
		{name: "empty default ask"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			logPath := filepath.Join(tmp, "wire.jsonl")
			cbCalls := 0
			d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
				c.ModeSandbox = true
				c.HostPolicy = agent.HostPolicy{
					ReadFiles: true, WriteFiles: true, Terminal: true,
					RequestPermission: true, WritableRoots: []string{tmp},
				}
				c.RequestApproval = func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
					cbCalls++
					yes := true
					a.Answer = &yes
					return a, nil
				}
			})
			if tc.reqApproval == "" && tc.roleApproval == "" && d.cfg.ApprovalPolicy != "" {
				t.Fatalf("empty default ask case must have empty req/role/Config approval, got Config=%q", d.cfg.ApprovalPolicy)
			}
			req := agent.Request{Cwd: tmp, Prompt: "must not start", Sandbox: tc.sandbox, Approval: tc.reqApproval}
			if tc.roleApproval != "" {
				req.Role = agent.RoleSpec{Approval: tc.roleApproval}
			}
			res, err := d.Run(context.Background(), req, nil)
			if !errors.Is(err, ErrApprovalUnsupported) {
				t.Fatalf("ModeSandbox session with approval=ask must be refused for sandbox %q: err=%v res=%+v", tc.sandbox, err, res)
			}
			if res.Err == nil || !errors.Is(res.Err, ErrApprovalUnsupported) {
				t.Fatalf("Result.Err must carry ErrApprovalUnsupported too: %+v", res)
			}
			if cbCalls != 0 {
				t.Fatalf("approval callback must not be consulted for a refused combination: calls=%d", cbCalls)
			}
			recs := readLogRecords(t, logPath)
			for _, method := range []string{"initialize", "session/new", "session/set_mode", "session/prompt"} {
				if hasMethod(recs, method) {
					t.Fatalf("refused combination must not start/communicate with bridge; found %s", method)
				}
			}
		})
	}
}

func TestRunModeSandboxNeverApprovalStillRunsForNonRestrictedPolicies(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "both")
	for _, tc := range []struct {
		name    string
		sandbox agent.SandboxPolicy
	}{
		{name: "full", sandbox: agent.SandboxPolicy("full")},
		{name: "unrestricted", sandbox: agent.SandboxPolicy("unrestricted")},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			logPath := filepath.Join(tmp, "wire.jsonl")
			cbCalls := 0
			d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
				c.ModeSandbox = true
				c.HostPolicy = agent.HostPolicy{
					ReadFiles: true, WriteFiles: true, Terminal: true,
					RequestPermission: true, WritableRoots: []string{tmp},
				}
				c.ApprovalPolicy = agent.ApprovalPolicy("ask")
				c.RequestApproval = func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
					cbCalls++
					yes := true
					a.Answer = &yes
					return a, nil
				}
			})
			res, err := d.Run(context.Background(), agent.Request{
				Cwd: tmp, Prompt: "never approval should still run with mode sandbox",
				Sandbox: tc.sandbox, Approval: agent.ApprovalPolicy("never"),
			}, nil)
			if err != nil || res.Err != nil {
				t.Fatalf("explicit approval=never with verified mode sandbox should run: err=%v res=%+v", err, res)
			}
			if cbCalls != 0 {
				t.Fatalf("never approval must not consult callback: calls=%d", cbCalls)
			}
			if d.Caps().IntermediateAsk {
				t.Fatal("ModeSandbox run must not advertise the host request-permission channel")
			}
		})
	}
}

func TestRunRefusesAskWithoutModeSandboxForUnrestrictedOrEmpty(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "both")
	for _, tc := range []struct {
		name         string
		sandbox      agent.SandboxPolicy
		reqApproval  agent.ApprovalPolicy
		roleApproval agent.ApprovalPolicy
	}{
		{name: "empty req ask", reqApproval: agent.ApprovalPolicy("ask")},
		{name: "unrestricted role ask", sandbox: agent.SandboxPolicy("unrestricted"), roleApproval: agent.ApprovalPolicy("ask")},
		{name: "empty default ask"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			logPath := filepath.Join(tmp, "wire.jsonl")
			cbCalls := 0
			d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
				c.HostPolicy = agent.HostPolicy{
					ReadFiles: true, WriteFiles: true, Terminal: true,
					RequestPermission: true, WritableRoots: []string{tmp},
				}
				c.RequestApproval = func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
					cbCalls++
					yes := true
					a.Answer = &yes
					return a, nil
				}
			})
			if tc.reqApproval == "" && tc.roleApproval == "" && d.cfg.ApprovalPolicy != "" {
				t.Fatalf("empty default ask case must have empty req/role/Config approval, got Config=%q", d.cfg.ApprovalPolicy)
			}
			req := agent.Request{Cwd: tmp, Prompt: "must not start", Sandbox: tc.sandbox, Approval: tc.reqApproval}
			if tc.roleApproval != "" {
				req.Role = agent.RoleSpec{Approval: tc.roleApproval}
			}
			res, err := d.Run(context.Background(), req, nil)
			if !errors.Is(err, ErrApprovalUnsupported) {
				t.Fatalf("ModeSandbox=false with sandbox %q and approval=ask must be refused: err=%v res=%+v", tc.sandbox, err, res)
			}
			if res.Err == nil || !errors.Is(res.Err, ErrApprovalUnsupported) {
				t.Fatalf("Result.Err must carry ErrApprovalUnsupported too: %+v", res)
			}
			if cbCalls != 0 {
				t.Fatalf("approval callback must not be consulted for a refused combination: calls=%d", cbCalls)
			}
			recs := readLogRecords(t, logPath)
			for _, method := range []string{"initialize", "session/new", "session/set_mode", "session/prompt"} {
				if hasMethod(recs, method) {
					t.Fatalf("refused combination must not start/communicate with bridge; found %s", method)
				}
			}
		})
	}
}

func TestRunNeverApprovalDisablesPermissionChannelWithoutModeSandbox(t *testing.T) {
	t.Setenv("GO_ACP_MODES", "both")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "wire.jsonl")
	cbCalls := 0
	d := newHelperDriver(t, "mode-sandbox", logPath, func(c *Config) {
		c.HostPolicy = agent.HostPolicy{
			ReadFiles: true, WriteFiles: true, Terminal: true,
			RequestPermission: true, WritableRoots: []string{tmp},
		}
		c.ApprovalPolicy = agent.ApprovalPolicy("ask")
		c.RequestApproval = func(ctx context.Context, a agent.Approval) (agent.Approval, error) {
			cbCalls++
			yes := true
			a.Answer = &yes
			return a, nil
		}
	})
	res, err := d.Run(context.Background(), agent.Request{
		Cwd: tmp, Prompt: "never approval with host request-permission configured",
		Approval: agent.ApprovalPolicy("never"),
	}, nil)
	if err != nil || res.Err != nil {
		t.Fatalf("explicit never with ModeSandbox=false should run: err=%v res=%+v", err, res)
	}
	if cbCalls != 0 {
		t.Fatalf("never approval must not consult callback: calls=%d", cbCalls)
	}
	if d.Caps().IntermediateAsk {
		t.Fatal("Run must not advertise the host request-permission channel when approval=ask is unsupported")
	}
}

func TestSandboxModeIDNeverSelectsAutoReviewMode(t *testing.T) {
	// Round66 真实负结果：Codex "agent"（Auto review）模式可在 approvals=0 时越出 WritableRoots，
	// 因此沙箱策略映射绝不能被映射/回落到 "agent"。
	for policy, want := range map[agent.SandboxPolicy]string{
		"read-only":       "read-only",
		"workspace-write": "workspace-write",
		"full":            "agent-full-access",
	} {
		if got := sandboxModeID(policy); got != want {
			t.Fatalf("sandboxModeID(%q) = %q, want %q", policy, got, want)
		}
		if sandboxModeID(policy) == "agent" {
			t.Fatalf("sandboxModeID(%q) must never select the auto-review agent mode", policy)
		}
	}
	// 即使会话暴露了 "agent" 模式但没有精确 "workspace-write"，也不得回落到 auto-review。
	modes := sessionModes{AvailableModes: []modeInfo{{ID: "read-only"}, {ID: "agent"}, {ID: "agent-full-access"}}}
	if id, ok := availableSandboxMode(agent.SandboxPolicy("workspace-write"), modes); ok {
		t.Fatalf("workspace-write fell back to mode %q; must require exact workspace-write and never auto-review", id)
	}
}
