package contract

import (
	"fmt"
	"time"
)

// EventType 是主链路的 SSE 事件类型。即时推送只是传输方式，
// 每条事件必须先持久化到 TaskEvent 再投影为 SSE 帧（AGENTS.md 2.4）。
type EventType string

const (
	EventSessionStarted        EventType = "session_started"
	EventTaskStarted           EventType = "task_started"
	EventTaskProgress          EventType = "task_progress"
	EventNodeCompleted         EventType = "node_completed"
	EventToolStarted           EventType = "tool_started"
	EventToolCompleted         EventType = "tool_completed"
	EventTokenEmitted          EventType = "token_emitted"
	EventThoughtEmitted        EventType = "thought_emitted"
	EventAgenticIteration      EventType = "agentic_iteration"
	EventWriteApprovalRequired EventType = "write_approval_required"
	EventApprovalPending       EventType = "approval_pending"
	EventUIBlockEmitted        EventType = "ui_block_emitted"
	EventTaskCompleted         EventType = "task_completed"
	EventError                 EventType = "error"
)

var allEventTypes = map[EventType]bool{
	EventSessionStarted: true, EventTaskStarted: true, EventTaskProgress: true,
	EventNodeCompleted: true, EventToolStarted: true, EventToolCompleted: true,
	EventTokenEmitted: true, EventThoughtEmitted: true, EventAgenticIteration: true,
	EventWriteApprovalRequired: true, EventApprovalPending: true,
	EventUIBlockEmitted: true, EventTaskCompleted: true, EventError: true,
}

// ValidEventType 校验事件类型是否属于白名单。
func ValidEventType(t EventType) bool {
	return allEventTypes[t]
}

// EventTypes 返回全部事件类型，供契约文档与测试比对。
func EventTypes() []EventType {
	out := make([]EventType, 0, len(allEventTypes))
	for t := range allEventTypes {
		out = append(out, t)
	}
	return out
}

// TaskEvent 是可排序、可去重的持久化事件。
// Seq 由存储层单调分配；DedupKey 由业务语义生成，重试/重连/恢复必须复用。
// 对齐 Python models/task.py::TaskEvent：actor_type / actor_id / evidence_refs
// 全部保留，前端回放与审计直接取用。
type TaskEvent struct {
	Seq          int64          `json:"seq"`
	ID           string         `json:"id"`
	DedupKey     string         `json:"dedup_key"`
	TaskRunID    string         `json:"task_run_id"`
	ProjectID    string         `json:"project_id"`
	SessionID    string         `json:"session_id"`
	Type         EventType      `json:"type"`
	Payload      map[string]any `json:"payload"`
	ActorType    string         `json:"actor_type"`
	ActorID      string         `json:"actor_id"`
	EvidenceRefs []any          `json:"evidence_refs"`
	TraceID      string         `json:"trace_id"`
	OccurredAt   time.Time      `json:"occurred_at"`
}

// Validate 校验事件可排序可去重。
func (e TaskEvent) Validate() error {
	if e.Seq <= 0 || e.DedupKey == "" || e.TaskRunID == "" || !ValidEventType(e.Type) {
		return fmt.Errorf("非法 TaskEvent: seq=%d dedup=%q type=%q", e.Seq, e.DedupKey, e.Type)
	}
	return nil
}

// SSEFrame 是事件的传输投影，携带 id 供 Last-Event-ID 恢复。
type SSEFrame struct {
	ID    string
	Event EventType
	Data  any
}
