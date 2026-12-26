package main

import (
	"testing"

	"coagents/internal/agent/calibration"
)

func TestParseDSHJSONLRealCanaryShape(t *testing.T) {
	raw := []byte(`{"cwd":"<HOME>\\AppData\\Local\\Temp\\x","sessionId":"session-1","type":"session"}
{"phase":"turn_start","turn":1,"type":"status"}
{"type":"thinking","text":"Let me answer PONG"}
{"type":"text","text":"PONG"}
{"type":"status","phase":"turn_end","reason":{"kind":"completed"}}
{"type":"final","sessionId":"session-1","reason":{"kind":"completed"},"text":"PONG"}
`)
	got := parseDSHJSONL(raw)
	if !got.SawJSON || !got.SawFinal || !got.SawText {
		t.Fatalf("expected JSON, text and final events; got %+v", got)
	}
	if got.SessionID != "session-1" || got.FinalText != "PONG" || got.FinalKind != "completed" {
		t.Fatalf("unexpected fields: %+v", got)
	}
}

func TestParseDSHJSONLErrorFinalHasNoFakeProgress(t *testing.T) {
	raw := []byte(`{"type":"session","sessionId":"s","type":"status"}
{"type":"final","sessionId":"s","reason":{"kind":"error","error":{"code":"MISSING_CREDENTIAL"}},"text":""}
`)
	got := parseDSHJSONL(raw)
	if !got.SawJSON || !got.SawFinal {
		t.Fatalf("error final should still be recognized as a final frame: %+v", got)
	}
	if got.SawText || got.FinalText != "" || got.FinalKind != "error" {
		t.Fatalf("error final must not count as model progress: %+v", got)
	}
}

func TestDSHPatchFixedArgsOnlyForDsh(t *testing.T) {
	patch := `E:\Evidence\dsh-provider-patch.yml`
	got := dshPatchFixedArgs("dsh", patch)
	if len(got) != 2 || got[0] != "--patch" || got[1] != patch {
		t.Fatalf("dsh fixed args = %v", got)
	}
	if got := dshPatchFixedArgs("acp-codex", patch); got != nil {
		t.Fatalf("non-dsh must not get dsh patch args: %v", got)
	}
	if got := dshPatchFixedArgs("dsh", ""); got != nil {
		t.Fatalf("empty patch must yield no fixed args: %v", got)
	}
}

func TestDSHCanaryAndUnsupportedCapsAreInternallyValid(t *testing.T) {
	supported := dshCanaryCap("sha256:req", "sha256:reply")
	if !supported.Tested || supported.Source != calibration.SourceCanary || supported.State != calibration.StateSupported {
		t.Fatalf("supported capability invalid: %+v", supported)
	}
	unsupported := dshUnsupportedCap("sha256:req", "sha256:reply")
	if !unsupported.Tested || unsupported.Source != calibration.SourceCanary || unsupported.State != calibration.StateUnsupported {
		t.Fatalf("unsupported capability invalid: %+v", unsupported)
	}
}

func probeWithFinal(kind, text, sid string) dshProbeObservation {
	return dshProbeObservation{
		exitCode: 0,
		facts:    dshJSONFacts{SawJSON: true, SawFinal: true, SawText: true, FinalKind: kind, FinalText: text, SessionID: sid},
	}
}

func TestDSHCanaryCompletionRequiresCompletedExpectedText(t *testing.T) {
	good := probeWithFinal("completed", " PONG\n", "s1")
	if !dshFinalTextIs(good, "PONG") {
		t.Fatal("completed PONG should be accepted")
	}
	for _, bad := range []dshProbeObservation{
		probeWithFinal("completed", "SOMETHING ELSE", "s1"),
		probeWithFinal("error", "PONG", "s1"),
		probeWithFinal("", "PONG", "s1"),
		probeWithFinal("completed", "", "s1"),
		{exitCode: 0, timedOut: true, facts: good.facts},
		{exitCode: 1, facts: good.facts},
	} {
		if dshFinalTextIs(bad, "PONG") {
			t.Fatalf("must not accept non-completed/wrong-text/failed observation: %+v", bad)
		}
	}
}

func TestDSHResumeRequiresSameSessionAndResumed(t *testing.T) {
	canary := probeWithFinal("completed", "PONG", "session-1")
	if !dshResumeMatches(canary, probeWithFinal("completed", "RESUMED", "session-1")) {
		t.Fatal("same session completed RESUMED should be accepted")
	}
	for _, bad := range []dshProbeObservation{
		probeWithFinal("completed", "RESUMED", "session-2"),
		probeWithFinal("completed", "RESUMED", ""),
		probeWithFinal("completed", "PONG", "session-1"),
		probeWithFinal("error", "RESUMED", "session-1"),
	} {
		if dshResumeMatches(canary, bad) {
			t.Fatalf("must not accept mismatched/failed resume observation: %+v", bad)
		}
	}
}

func TestDSHPatchInlineSecretGuard(t *testing.T) {
	valid := []byte("providers:\n  yofc:\n    apiKeyEnv: YOFC_API_KEY\n    baseURL: https://example.invalid\n    maxTokens: 384000\n    model: deepseek\n")
	if err := validateDSHPatchNoInlineSecrets(valid); err != nil {
		t.Fatalf("environment-variable name / model config must be accepted: %v", err)
	}
	for _, bad := range []string{
		"apiKey: sk-PROBE-SECRET\n",
		"accessToken: tok-PROBE\n",
		"provider:\n  api_key: sk-PROBE-SECRET\n",
		"clientSecret: abc\n",
		"authorization: Bearer secret\n",
		"apiToken: tok\n",
		"token: tok\n",
	} {
		if err := validateDSHPatchNoInlineSecrets([]byte(bad)); err == nil {
			t.Fatalf("suspected inline credential must be rejected: %q", bad)
		}
	}
}
