package httpserver

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/contract"
	luiruntime "lui-for-all/backend/internal/runtime"
)

// dispatchChat 复用同一个 AppService 处理 Chat 与 legacy sessions 两套命名空间。
func (s *Server) dispatchChat(name string) http.HandlerFunc {
	switch name {
	case "chat_stream":
		return s.chatStream
	case "chat_resume":
		return s.chatResume
	case "chat_stop":
		return s.chatStop
	case "chat_project_sessions":
		return s.chatProjectSessions
	case "chat_session", "chat_message":
		return s.chatSessionRead(name)
	case "chat_session_messages":
		return s.chatSessionMessages
	case "chat_task_run":
		return s.chatTaskRun
	case "chat_task_events":
		return s.chatTaskEvents
	case "chat_task_approvals":
		return s.chatTaskApprovals
	case "chat_task_http":
		return s.chatTaskHTTP

	case "sessions_create":
		return s.sessionsCreate
	case "sessions_list":
		return s.sessionsList
	case "sessions_send_message":
		return s.sessionsSendMessage
	case "sessions_events_stream":
		return s.sessionsEventsStream
	case "sessions_messages":
		return s.sessionsMessages
	case "sessions_get":
		return s.sessionsGet
	case "sessions_update":
		return s.sessionsUpdate
	case "sessions_delete":
		return s.sessionsDelete
	case "sessions_stop":
		return s.sessionsStop
	case "sessions_approval", "sessions_write_approval":
		return s.sessionsApproval(name)
	default:
		return func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "端点尚未实现", "name": name})
		}
	}
}

type chatRequest struct {
	ProjectID string         `json:"project_id"`
	SessionID string         `json:"session_id"`
	Content   string         `json:"content"`
	Message   string         `json:"message"`
	Locale    string         `json:"locale"`
	Params    map[string]any `json:"params"`
	TaskRunID string         `json:"task_run_id"`
}

// chatIntent 兼容契约字段 content 与早期 Go 版 message。
func (c chatRequest) chatIntent() string {
	if c.Content != "" {
		return c.Content
	}
	return c.Message
}

func (s *Server) chatStream(w http.ResponseWriter, r *http.Request) {
	var body chatRequest
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writer, err := luiruntime.NewSSEWriter(w)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	principal := s.effectivePrincipal(r, body.ProjectID)
	after := lastEventSeq(r)
	if body.TaskRunID != "" {
		if err := writer.Replay(r.Context(), s.App.Store, body.TaskRunID, r.Header.Get("Last-Event-ID")); err != nil {
			s.Logger.Warn("SSE 重放失败", "error", err)
		}
		events, _ := s.App.TaskEvents(r.Context(), body.TaskRunID, 0)
		for _, e := range events {
			if e.Seq > after {
				after = e.Seq
			}
		}
	}
	// 同步执行期间增量推送已落账事件：StartTask 创建 TaskRun 后通过回调
	// 通知真实 task_run_id，轮询协程随即按 seq 游标增量推送；StartTask 返回
	// 后先停协程再用 streamAfter 兜底补齐，保证同一 ResponseWriter 无并发写。
	taskCh := make(chan string, 1)
	pollCtx, stopPoll := context.WithCancel(r.Context())
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		defer stopPoll()
		select {
		case <-pollCtx.Done():
			return
		case taskRunID := <-taskCh:
			s.streamLive(pollCtx, writer, taskRunID, after)
		}
	}()
	outcome, runErr := s.App.StartTask(r.Context(), app.StartRequest{
		ProjectID: body.ProjectID, SessionID: body.SessionID,
		Intent: body.chatIntent(), Principal: principal,
		Params: body.Params, OnTaskCreated: func(taskRunID string) {
			select {
			case taskCh <- taskRunID:
			default:
			}
		},
	})
	stopPoll()
	<-pollDone
	s.streamAfter(r, writer, outcome.TaskRun.ID, after)
	if outcome.NeedApproval {
		_ = writer.WriteFrame(contract.SSEFrame{
			ID:    strconv.FormatInt(time.Now().UnixNano(), 10),
			Event: contract.EventError,
			Data: map[string]any{
				"error_code":  "APPROVAL_REQUIRED",
				"approval_id": outcome.ApprovalID,
				"task_run_id": outcome.TaskRun.ID,
			},
		})
		return
	}
	if runErr != nil {
		_ = writer.WriteFrame(contract.SSEFrame{
			ID: strconv.FormatInt(time.Now().UnixNano(), 10), Event: contract.EventError,
			Data: map[string]any{"error_code": "TASK_FAILED", "message": runErr.Error()},
		})
	}
}

func (s *Server) chatResume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TaskRunID   string   `json:"task_run_id"`
		SessionID   string   `json:"session_id"`
		Action      string   `json:"action"`
		ApprovalID  string   `json:"approval_id"`
		WriteID     string   `json:"write_id"`
		BatchID     string   `json:"batch_id"`
		ApprovedIDs []string `json:"approved_ids"`
		DecidedIDs  []string `json:"decided_ids"`
		Locale      string   `json:"locale"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	decision := contract.ApprovalDecision{
		ApprovalID: body.ApprovalID, WriteID: body.WriteID, BatchID: body.BatchID,
		ApprovedIDs: body.ApprovedIDs, Principal: principalFrom(r).Subject,
	}
	// 契约（API_REFERENCE §Part A）用 session_id + task_run_id + action 表达恢复；
	// 早期 Go 版只认 approval_id，导致前端按契约提交的 approve 被当成"无批准项"拒绝。
	if decision.ApprovalID == "" {
		if approvals, err := s.App.TaskApprovals(r.Context(), body.TaskRunID); err == nil && len(approvals) > 0 {
			decision.ApprovalID = approvals[0].ID
			if decision.WriteID == "" {
				decision.WriteID = approvals[0].WriteID
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(body.Action)) {
	case "reject":
		decision.ApprovedIDs = nil
		decision.Reason = "用户拒绝"
	case "approve":
		if len(decision.ApprovedIDs) == 0 && decision.WriteID != "" {
			decision.ApprovedIDs = []string{decision.WriteID}
		}
	}
	// 校验必须在切换成 SSE 响应之前完成，否则错误响应会带着 text/event-stream 头。
	if decision.ApprovalID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "缺少审批单编号", "detail": "缺少审批单编号"})
		return
	}
	writer, err := luiruntime.NewSSEWriter(w)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, outcome, err := s.App.DecideApproval(r.Context(), decision)
	if err != nil {
		_ = writer.WriteFrame(contract.SSEFrame{
			ID: strconv.FormatInt(time.Now().UnixNano(), 10), Event: contract.EventError,
			Data: map[string]any{"error_code": "TASK_FAILED", "message": err.Error()},
		})
		return
	}
	s.streamAfter(r, writer, outcome.TaskRun.ID, lastEventSeq(r))
}

func (s *Server) streamAfter(r *http.Request, writer *luiruntime.SSEWriter, taskRunID string, after int64) {
	if taskRunID == "" {
		return
	}
	events, err := s.App.TaskEvents(r.Context(), taskRunID, after)
	if err != nil {
		return
	}
	for _, e := range events {
		if err := writer.WriteEvent(e); err != nil {
			return
		}
	}
}

// streamLive 在 StartTask 同步返回前增量拉取新事件并推送，
// 每帧带递增 seq 的 id，供 Last-Event-ID 断线恢复；任务进入终态
// （completed/failed/cancelled/waiting_approval）或上下文取消时退出。
// 这仍是「事件先落账、再投影」的模型，只是把批量回放改成执行中增量推送。
func (s *Server) streamLive(ctx context.Context, writer *luiruntime.SSEWriter, taskRunID string, after int64) int64 {
	if taskRunID == "" {
		return after
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		events, err := s.App.TaskEvents(ctx, taskRunID, after)
		if err == nil {
			for _, e := range events {
				if writeErr := writer.WriteEvent(e); writeErr != nil {
					return after
				}
				after = e.Seq
			}
		}
		run, err := s.App.GetTaskRun(ctx, taskRunID)
		if err == nil && (run.IsTerminal() || run.Status == contract.TaskWaitingApproval) {
			// 再拉最后一批，避免终态事件与状态写入之间存在竞态窗口。
			if events, err := s.App.TaskEvents(ctx, taskRunID, after); err == nil {
				for _, e := range events {
					if writeErr := writer.WriteEvent(e); writeErr != nil {
						break
					}
					after = e.Seq
				}
			}
			return after
		}
		select {
		case <-ctx.Done():
			return after
		case <-ticker.C:
		}
	}
}

func lastEventSeq(r *http.Request) int64 {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = r.URL.Query().Get("last_event_id")
	}
	seq, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return seq
}

func (s *Server) effectivePrincipal(r *http.Request, projectID string) contract.Principal {
	p := principalFrom(r)
	if p.Subject == "" {
		p = contract.Principal{Subject: "lui-admin", Kind: "admin", ProjectID: projectID, Scopes: []string{"*"}}
	}
	return p
}

func (s *Server) chatStop(w http.ResponseWriter, r *http.Request) {
	run, err := s.App.StopTask(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	// 对齐 Python chat_stop_task_run：终态返回原状态，前端据 status 判断。
	terminated := run.IsTerminal() && run.Status != contract.TaskCancelled
	_ = terminated
	writeJSON(w, http.StatusOK, map[string]any{
		"status": run.Status, "task_run_id": run.ID,
		"stream_cancelled": run.Status == contract.TaskCancelled,
		"message":          stopMessage(run.Status),
	})
}

func stopMessage(status contract.TaskStatus) string {
	if status == contract.TaskCancelled {
		return "停止请求已发送"
	}
	return "任务已结束"
}

func (s *Server) chatProjectSessions(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	limit, offset := pageParams(r, 50, 200)
	sessions, err := s.App.ListSessions(r.Context(), projectID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	total := len(sessions)
	sessions = paginateSessions(sessions, limit, offset)
	views := make([]map[string]any, 0, len(sessions))
	for _, item := range sessions {
		views = append(views, sessionView(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": projectID, "sessions": views,
		"total": total, "limit": limit, "offset": offset,
	})
}

func (s *Server) chatSessionRead(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if name == "chat_message" {
			msgs, err := s.App.ListMessages(r.Context(), r.PathValue("id"))
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			mid := r.PathValue("mid")
			for _, m := range msgs {
				if m.ID == mid {
					writeJSON(w, http.StatusOK, messageView(m))
					return
				}
			}
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "消息不存在"})
			return
		}
		session, err := s.App.GetSession(r.Context(), r.PathValue("id"))
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "会话不存在"})
			return
		}
		writeJSON(w, http.StatusOK, sessionView(session))
	}
}

func (s *Server) chatSessionMessages(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	limit, offset := pageParams(r, 50, 200)
	msgs, err := s.App.ListMessages(r.Context(), sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	total := len(msgs)
	msgs = paginateMessages(msgs, limit, offset)
	views := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		views = append(views, messageView(m))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": sessionID, "messages": views, "total": total,
	})
}

func (s *Server) chatTaskRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.App.GetTaskRun(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "任务不存在"})
		return
	}
	writeJSON(w, http.StatusOK, taskRunView(run))
}

func (s *Server) chatTaskEvents(w http.ResponseWriter, r *http.Request) {
	taskRunID := r.PathValue("id")
	events, err := s.App.TaskEvents(r.Context(), taskRunID, lastEventSeq(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	views := make([]map[string]any, 0, len(events))
	for _, e := range events {
		views = append(views, eventView(e))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_run_id": taskRunID, "events": views, "total": len(views),
	})
}

func (s *Server) chatTaskApprovals(w http.ResponseWriter, r *http.Request) {
	approvals, err := s.App.TaskApprovals(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": approvals})
}

func (s *Server) chatTaskHTTP(w http.ResponseWriter, r *http.Request) {
	records, err := s.App.TaskAudit(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"http_executions": records})
}

func (s *Server) sessionsCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProjectID string `json:"project_id"`
		Title     string `json:"title"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	session, err := s.App.CreateSession(r.Context(), body.ProjectID, body.Title)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	// 对齐 Python CreateSessionResponse：前端读 session_id，不是 id。
	writeJSON(w, http.StatusCreated, map[string]any{
		"session_id": session.ID, "project_id": session.ProjectID, "status": session.Status,
	})
}

func (s *Server) sessionsList(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.App.ListSessions(r.Context(), r.URL.Query().Get("project_id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) sessionsSendMessage(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	session, err := s.App.GetSession(r.Context(), sessionID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "会话不存在"})
		return
	}
	var body struct {
		Message string         `json:"message"`
		Content string         `json:"content"`
		Params  map[string]any `json:"params"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	intent := body.Message
	if intent == "" {
		intent = body.Content
	}
	outcome, runErr := s.App.StartTask(r.Context(), app.StartRequest{
		ProjectID: session.ProjectID, SessionID: sessionID, Intent: intent,
		Principal: s.effectivePrincipal(r, session.ProjectID), Params: body.Params,
	})
	if runErr != nil && !outcome.NeedApproval {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": runErr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_run_id": outcome.TaskRun.ID, "status": outcome.TaskRun.Status,
		"need_approval": outcome.NeedApproval, "approval_id": outcome.ApprovalID,
		"summary": outcome.TaskRun.Summary,
	})
}

func (s *Server) sessionsEventsStream(w http.ResponseWriter, r *http.Request) {
	writer, err := luiruntime.NewSSEWriter(w)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sessionID := r.PathValue("id")
	taskRunID := r.URL.Query().Get("task_run_id")
	if taskRunID == "" {
		runs, _ := s.App.ListTaskRuns(r.Context(), "")
		for _, run := range slices.Backward(runs) {
			if run.SessionID == sessionID {
				taskRunID = run.ID
				break
			}
		}
	}
	// 连接时的历史回放分两类：
	//   - 显式回放（once=1 或带 Last-Event-ID 断线恢复）：从游标续推历史事件（兼容层测试口径）；
	//   - 页面真流式首连（带 task_run_id 且无游标、非 once）：绝不整批回放已落账历史——
	//     同步发送完成后连入时整批回放正是「AI 处理中→一次性弹出全部结果」的根源，
	//     这里以当前最大 seq 为游标，只推连接之后增量到达的新事件。
	after := lastEventSeq(r)
	explicitTaskRun := r.URL.Query().Get("task_run_id") != ""
	if taskRunID != "" && (after > 0 || r.URL.Query().Get("once") == "1" || !explicitTaskRun) {
		_ = writer.Replay(r.Context(), s.App.Store, taskRunID, r.Header.Get("Last-Event-ID"))
		if events, err := s.App.TaskEvents(r.Context(), taskRunID, after); err == nil {
			for _, e := range events {
				if e.Seq > after {
					after = e.Seq
				}
			}
		}
	}
	if r.URL.Query().Get("once") == "1" {
		return
	}
	if taskRunID != "" {
		// 执行中的任务：按 seq 增量推送新落账事件，终态后退出（不再只发心跳）。
		if after == 0 && explicitTaskRun {
			// 页面真流式首连且无游标：跳过已落账历史，只推连入之后的新事件，
			// 避免「连接瞬间整批弹出」。断线恢复（after>0）已在上方回放并推进游标，不走此处。
			if events, err := s.App.TaskEvents(r.Context(), taskRunID, 0); err == nil {
				for _, e := range events {
					if e.Seq > after {
						after = e.Seq
					}
				}
			}
		}
		s.streamLive(r.Context(), writer, taskRunID, after)
		return
	}
	writer.Heartbeat(r.Context(), 15*time.Second)
}

func (s *Server) sessionsMessages(w http.ResponseWriter, r *http.Request) {
	msgs, err := s.App.ListMessages(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) sessionsGet(w http.ResponseWriter, r *http.Request) {
	session, err := s.App.GetSession(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "会话不存在"})
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (s *Server) sessionsUpdate(w http.ResponseWriter, r *http.Request) {
	session, err := s.App.GetSession(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "会话不存在"})
		return
	}
	var patch map[string]any
	if err := decodeBody(r, &patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if title, ok := patch["title"].(string); ok {
		session.Title = title
	}
	session.UpdatedAt = s.Clock.Now()
	if err := s.App.Store.PutSession(r.Context(), session); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (s *Server) sessionsDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.App.DeleteSession(r.Context(), r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) sessionsStop(w http.ResponseWriter, r *http.Request) {
	run, err := s.App.StopTask(r.Context(), r.PathValue("tid"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": run.Status, "task_run_id": run.ID,
		"stream_cancelled": run.Status == contract.TaskCancelled,
		"message":          stopMessage(run.Status),
	})
}

func (s *Server) sessionsApproval(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Approved bool     `json:"approved"`
			IDs      []string `json:"approved_ids"`
			Action   string   `json:"action"`
		}
		if err := decodeBody(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		approvalID := r.PathValue("aid")
		writeID := r.PathValue("wid")
		if name == "sessions_write_approval" && approvalID == "" {
			// 兼容入口必须映射回唯一审批协议：按 write_id 反查审批单。
			approvals, err := s.App.Store.ListApprovals(r.Context(), "")
			if err == nil {
				for _, a := range approvals {
					if a.WriteID == writeID {
						approvalID = a.ID
						break
					}
				}
			}
		}
		if approvalID == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "审批单不存在"})
			return
		}
		a, err := s.App.Store.GetApproval(r.Context(), approvalID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "审批单不存在"})
			return
		}
		decision := contract.ApprovalDecision{
			ApprovalID: approvalID, BatchID: a.BatchID, WriteID: a.WriteID,
			Principal: principalFrom(r).Subject,
		}
		// 前端契约用 action=approve|reject 表达结论；早期 Go 版只认 approved
		// 布尔字段，导致 reject 请求被当成批准而误执行写入（安全降级）。
		switch strings.ToLower(strings.TrimSpace(body.Action)) {
		case "reject", "rejected", "deny":
			decision.Reason = "用户拒绝"
		case "approve", "approved", "allow":
			decision.ApprovedIDs = append([]string{a.WriteID}, body.IDs...)
		default:
			if body.Approved || len(body.IDs) > 0 {
				decision.ApprovedIDs = append([]string{a.WriteID}, body.IDs...)
			}
		}
		updated, outcome, err := s.App.DecideApproval(r.Context(), decision)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"approval": updated, "task_run_id": outcome.TaskRun.ID, "status": outcome.TaskRun.Status,
		})
	}
}
