package engine

import (
	"encoding/json"
	"fmt"

	"coagents/internal/agent"
	"coagents/internal/store"
)

// buildProgressRecord 把 AgentRunner 转发的 EvProgress（Data=原始 agent.Event JSON）还原为
// DetailReader 可直接读取的事件记录：Kind 透传 agent.Event.Kind（thinking/text/tool_call/tool_result/
// error/plan/status/session/final，以及调用方自定义的 command/exit/stderr 等），Body 为原文但脱敏，
// Truncated 原样透传；Data 保留原始 agent.Event JSON（agentEvent）并提供 DetailReader 约定的 tool 字段。
// Data 解析失败或字段缺失时仍安全落一条 kind=progress、无伪造正文的记录。
func buildProgressRecord(step *Step, ev StepEvent) store.EventRecord {
	rec := store.EventRecord{
		Kind:     "progress",
		Time:     ev.At,
		StepID:   ev.StepID,
		MemberID: string(ev.MemberID),
		Phase:    "observed",
	}
	if rec.Time.IsZero() {
		rec.Time = nowUTC()
	}
	if step != nil {
		rec.RoleID = step.RoleID
		rec.Origin = step.Origin
	}
	if len(ev.Data) == 0 {
		rec.Data = mustJSON(map[string]any{"missing": true})
		return rec
	}
	var ae agent.Event
	if err := json.Unmarshal(ev.Data, &ae); err != nil {
		// 解析失败不猜内容：保留原始 Data 文本（脱敏后）作为不可解析诊断，正文保持为空。
		payload := map[string]any{"raw": redactDetailSecrets(string(ev.Data))}
		if json.Valid(ev.Data) {
			payload["parseError"] = "progress data cannot be decoded as agent.Event"
		} else {
			payload["parseError"] = "progress data is not valid JSON"
		}
		rec.Data = mustJSON(payload)
		return rec
	}
	if k := string(ae.Kind); k != "" {
		rec.Kind = k
	}
	rec.Body = redactDetailSecrets(ae.Text)
	rec.Truncated = ae.Truncated

	payload := make(map[string]any)
	if len(ae.Data) > 0 {
		var top map[string]json.RawMessage
		if json.Unmarshal(ae.Data, &top) == nil {
			for k, v := range top {
				payload[k] = v
			}
		}
	}
	payload["agentEvent"] = json.RawMessage(append([]byte(nil), ev.Data...))
	payload["kind"] = string(ae.Kind)
	payload["seq"] = ae.Seq
	payload["truncated"] = ae.Truncated
	if !ae.At.IsZero() {
		payload["at"] = ae.At
	}
	if ae.Tool != "" {
		payload["tool"] = ae.Tool
	}
	encoded := mustJSON(payload)
	if clean, err := redactDetailJSONData(encoded); err == nil {
		rec.Data = clean
	} else {
		rec.Data = encoded
	}
	return rec
}

// recordProgress 在 Engine loop 内把一条过程事件追加到 events.jsonl。它绝不改 Step/Delivered/WriteState/
// ReviewRaw/StopFacts 或 run 状态；写入失败时只写一条 progress.write-failed 审计事件并在 Engine 内存计数，
// 计数在 Projection.Facts 暴露为 events.progress.failed / events.progress.lastError。审计写入不再递归写审计，
// 因此不会死循环或递归失败。
func (e *Engine) recordProgress(st *RunState, step *Step, ev StepEvent) {
	rec := buildProgressRecord(step, ev)
	if _, err := e.st.AppendEvent(st.ID, rec); err != nil {
		e.progressWriteFailures++
		e.progressWriteLastError = err.Error()
		audit := store.EventRecord{
			Kind: "progress.write-failed", StepID: ev.StepID, MemberID: string(ev.MemberID),
			Phase: "observed", Time: nowUTC(),
			Body: fmt.Sprintf("过程事件 kind=%s 未落盘：%v", rec.Kind, err),
			Data: mustJSON(map[string]any{"progressKind": rec.Kind, "truncated": rec.Truncated, "error": err.Error()}),
		}
		if step != nil {
			audit.RoleID = step.RoleID
			audit.Origin = step.Origin
		}
		if _, aerr := e.st.AppendEvent(st.ID, audit); aerr != nil {
			e.progressWriteLastError = err.Error() + "；审计事件 progress.write-failed 也未落盘: " + aerr.Error()
		}
	}
}
