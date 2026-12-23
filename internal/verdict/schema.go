// Package verdict validates structured handoff documents without calling models.
package verdict

import (
	"encoding/json"
	"fmt"

	"coagents/internal/agent"
)

// ErrorKind classifies schema vs semantic failures.
type ErrorKind string

// Validation error kinds.
const (
	ErrorSchema   ErrorKind = "schema"
	ErrorSemantic ErrorKind = "semantic"
)

// ValidationError is a field-addressable validation failure.
type ValidationError struct {
	Field      string
	Kind       ErrorKind
	Msg        string
	NeedsHuman bool
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Msg }

// PlanOptions supplies known ACs and valid coder member IDs.
type PlanOptions struct {
	KnownACs       []string
	CoderMemberIDs []string
}

// ReviewResult retains the authored review, normalized verdict and original bytes.
type ReviewResult struct {
	Review            agent.Review
	Raw               []byte
	RawVerdict        string
	NormalizedVerdict string
	Warnings          []string
	NeedsHuman        bool
}

// ACSpan locates one AC section in spec.md (StartLine/EndLine are 1-based inclusive).
type ACSpan struct {
	ID        string
	Raw       []byte
	StartLine int
	EndLine   int
}

// IssueKey is the canonical composite key of an issue, never split from a string.
type IssueKey struct {
	Member agent.MemberID
	Issue  string
}

// Key returns the structured map key for a scoped issue.
func (s ScopedIssue) Key() IssueKey {
	return IssueKey{Member: s.Member, Issue: s.Issue.ID}
}

// ScopedIssue is an issue with its owning member for display and rework prompts.
type ScopedIssue struct {
	Member agent.MemberID
	Issue  agent.Issue
}

// JSON schemas for --output-schema capable entries (design §10.1 / §11).
var schemaBytes = map[string][]byte{
	"plan": []byte(`{
  "type": "object",
  "required": ["packages"],
  "properties": {
    "packages": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "required": ["id", "goal", "owns", "depends", "ac"],
        "properties": {
          "id": {"type": "string"},
          "goal": {"type": "string"},
          "owns": {"type": "array", "minItems": 1, "items": {"type": "string"}},
          "depends": {"type": "array", "items": {"type": "string"}},
          "ac": {"type": "array", "items": {"type": "string"}},
          "assignee": {"type": "string"}
        }
      }
    }
  }
}`),
	"review": []byte(`{
  "type": "object",
  "required": ["verdict", "summary", "issues"],
  "properties": {
    "verdict": {"type": "string", "enum": ["pass", "fail"]},
    "summary": {"type": "string"},
    "issues": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["id", "severity", "file", "line", "ac", "title", "detail", "suggestion"],
        "properties": {
          "id": {"type": "string"},
          "severity": {"type": "string", "enum": ["blocker", "major", "minor"]},
          "file": {"type": "string"},
          "line": {"type": "integer", "minimum": 0},
          "ac": {"type": "string"},
          "title": {"type": "string"},
          "detail": {"type": "string"},
          "suggestion": {"type": "string"}
        }
      }
    }
  }
}`),
	"verdict": []byte(`{
  "type": "object",
  "required": ["items", "overall"],
  "properties": {
    "items": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["ac", "pass", "evidence"],
        "properties": {
          "ac": {"type": "string"},
          "pass": {"type": "boolean"},
          "evidence": {"type": "string"}
        }
      }
    },
    "overall": {"type": "string", "enum": ["pass", "fail"]}
  }
}`),
	"questions": []byte(`{
  "type": "object",
  "required": ["questions"],
  "properties": {
    "questions": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["id", "text", "options", "blocking"],
        "properties": {
          "id": {"type": "string"},
          "text": {"type": "string"},
          "options": {"type": "array", "items": {"type": "string"}},
          "blocking": {"type": "boolean"}
        }
      }
    }
  }
}`),
}

// SchemaByName maps a builtin schema name to JSON Schema bytes ("none"/"" -> nil).
func SchemaByName(name string) (json.RawMessage, error) {
	switch name {
	case "", "none":
		return nil, nil
	}
	b, ok := schemaBytes[name]
	if !ok {
		return nil, fmt.Errorf("未知内置 schema 名 %q", name)
	}
	return append(json.RawMessage(nil), b...), nil
}
