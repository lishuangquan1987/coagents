package agent

import (
	"encoding/json"
	"testing"
)

func TestWorkPackageUsesACWireNameAndKeepsRawInput(t *testing.T) {
	input := []byte(`{"id":"WP-1","goal":"g","owns":["internal/example"],"depends":[],"ac":["AC-1"],"assignee":"coder.coder-1"}`)
	var p WorkPackage
	if err := json.Unmarshal(input, &p); err != nil {
		t.Fatal(err)
	}
	if len(p.ACs) != 1 || p.ACs[0] != "AC-1" || p.Assignee != "coder.coder-1" {
		t.Fatalf("decoded package = %+v", p)
	}
	wire, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(wire) != string(input) {
		t.Fatalf("wire = %s, want %s", wire, input)
	}
	hand := (RawHandoff{SpecBytes: input}).Clone()
	input[0] = 'X'
	if hand.SpecPrefix() != `{"id"` {
		t.Fatalf("raw changed: %q", hand.SpecBytes)
	}
	decoded := new(Plan)
	if err := json.Unmarshal([]byte(`{"packages":[{"id":"WP-1","goal":"g","owns":["internal/example"],"depends":[],"ac":["AC-1"],"assignee":"coder.coder-1"}]}`), decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Packages) != 1 || decoded.Packages[0].ACs[0] != "AC-1" {
		t.Fatalf("plan = %+v", decoded)
	}
}

func TestEmptyUnknownScopeCannotBeComplete(t *testing.T) {
	var set DomainSet
	if set.Complete || len(set.Keys) != 0 {
		t.Fatalf("zero domain set claims a complete effect scope: %+v", set)
	}
}
