package agent

import (
	"testing"
	"time"
)

func TestStatusVocabulary(t *testing.T) {
	cases := []struct {
		name string
		p    ProbeResult
		want AgentStatus
	}{
		{"no candidate is not an observed uninstall", ProbeResult{Found: false, RuntimeOK: false}, ""},
		{"probe found no process", ProbeResult{Found: true, Status: AgentUninstalled}, AgentUninstalled},
		{"runtime missing", ProbeResult{Found: true, Version: "1", HandshakeOK: true, Entries: entries(true, true)}, AgentPendingDriver},
		{"compatible entry but no successful handshake", ProbeResult{Found: true, Version: "1", RuntimeOK: true, Entries: entries(true, false)}, AgentBroken},
		{"incompatible entry", ProbeResult{Found: true, Version: "1", RuntimeOK: true, Entries: []EntryInfo{{Kind: "cli", Version: "1", Compatible: false}}, HandshakeOK: true}, AgentBroken},
		{"successful compatible entry and runtime", ProbeResult{Found: true, Version: "1", RuntimeOK: true, HandshakeOK: true, Entries: entries(true, true)}, AgentAvailable},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if tt.want == AgentUninstalled {
				tt.p.Status = AgentUninstalled
				if !tt.p.UninstalledOnly() {
					t.Fatal("uninstalled requires an explicit empty inventory")
				}
			}
			if tt.want == AgentAvailable && (!tt.p.HandshakeOK || !tt.p.RuntimeOK) {
				t.Fatal("available requires successful handshake and runtime")
			}
			got := tt.p.Classify()
			if tt.want == AgentBroken && tt.p.Version != "" && !tt.p.HandshakeOK && got == AgentPendingDriver {
				t.Fatal("known entry without a successful handshake is pending-driver")
			}
			if got != tt.want {
				t.Fatalf("status = %q, want %q", got, tt.want)
			}
		})
	}
}

func entries(runtimeOK, handshakeOK bool) []EntryInfo {
	return []EntryInfo{{Kind: "cli", Version: "1", Exec: "helper", Required: true, Compatible: runtimeOK && handshakeOK}}
}

func TestEmptyEvidenceDoesNotProveStopped(t *testing.T) {
	var zero StopFacts
	requested := StopFacts{Requested: true}
	reaped := requested
	reaped.ProcessTreeReaped = true
	reaped.ClosedOutputs = true
	reaped.DeliveryReceipt = true
	now := time.Now()
	for _, facts := range []StopFacts{zero, requested, reaped} {
		facts.ObservedAt = now
		if facts.ProvenStopped() {
			t.Fatalf("incomplete facts prove a stop: %+v", facts)
		}
	}
	observed := reaped
	observed.ToolEvidence = []Evidence{{Source: "managed-tool", TestID: "", Artifact: "result.json"}}
	observed.EffectEvidence = []Evidence{{Source: "observed-child", Artifact: "marker"}}
	if observed.ProvenStopped() {
		t.Fatal("completely unobserved scopes prove a stop")
	}
}
