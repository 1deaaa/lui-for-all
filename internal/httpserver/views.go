package httpserver

import (
	"net/http"
	"strconv"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
)

// 快照投影层：把 Go 内部实体按 API_REFERENCE Part A / Python
// app/api/chat.py::_serialize_* 的字段形状投影，前端按契约解析。

func pageParams(r *http.Request, def, max int) (int, int) {
	limit := def
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > max {
				n = max
			}
			limit = n
		}
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			offset = n
		}
	}
	return limit, offset
}

func paginateSessions(items []store.Session, limit, offset int) []store.Session {
	if offset >= len(items) {
		return []store.Session{}
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	return items[offset:end]
}

func paginateMessages(items []store.Message, limit, offset int) []store.Message {
	if offset >= len(items) {
		return []store.Message{}
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	return items[offset:end]
}

// sessionView 对齐 Python _serialize_session。
func sessionView(s store.Session) map[string]any {
	var ended any
	if s.EndedAt != nil {
		ended = s.EndedAt.Format("2006-01-02T15:04:05")
	}
	return map[string]any{
		"id": s.ID, "project_id": s.ProjectID, "title": s.Title,
		"status": s.Status, "thread_id": s.ThreadID, "context": s.Context,
		"created_at": s.CreatedAt.Format("2006-01-02T15:04:05"),
		"updated_at": s.UpdatedAt.Format("2006-01-02T15:04:05"),
		"ended_at":   ended,
	}
}

// messageView 对齐 Python _serialize_message。
func messageView(m store.Message) map[string]any {
	return map[string]any{
		"id": m.ID, "role": m.Role, "content": m.Content,
		"task_run_id": m.TaskRunID,
		"created_at":  m.CreatedAt.Format("2006-01-02T15:04:05"),
		"metadata":    m.Metadata,
	}
}

// taskRunView 对齐 Python _serialize_task_run。
func taskRunView(run contract.TaskRun) map[string]any {
	var completed any
	if run.CompletedAt != nil {
		completed = run.CompletedAt.Format("2006-01-02T15:04:05")
	}
	return map[string]any{
		"id": run.ID, "session_id": run.SessionID, "project_id": run.ProjectID,
		"user_message": run.UserMessage, "normalized_intent": run.NormalizedIntent,
		"status": run.Status, "plan": run.Plan,
		"execution_artifacts": run.Artifacts, "summary_text": run.Summary,
		"ui_blocks": contract.SerializeBlocks(run.UIBlocks), "error": run.Error, "trace_id": run.TraceID,
		"thread_id": run.ThreadID, "checkpoint_id": run.CheckpointID,
		"created_at":   run.CreatedAt.Format("2006-01-02T15:04:05"),
		"updated_at":   run.UpdatedAt.Format("2006-01-02T15:04:05"),
		"completed_at": completed,
	}
}

// eventView 对齐 Python chat_task_events 的事件形状。
func eventView(e contract.TaskEvent) map[string]any {
	return map[string]any{
		"id": e.ID, "task_run_id": e.TaskRunID, "event_type": string(e.Type),
		"payload": e.Payload, "actor_type": e.ActorType, "actor_id": e.ActorID,
		"trace_id": e.TraceID, "evidence_refs": e.EvidenceRefs,
		"ts": e.OccurredAt.Format("2006-01-02T15:04:05"),
	}
}
