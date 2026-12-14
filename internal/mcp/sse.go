// Package mcp 的 SSE 通知通道：把 chat 执行期间的进度、日志事件推送给外部 Agent，
// 并以 Mcp-Session-Id 维护真实会话（生成、校验、复用）。
//
// 与 Python 原版 FastMCP 的 ctx.report_progress / ctx.info / ctx.warning 对齐：
// 那些调用在 Python 里由框架转成 MCP 进度通知，本文件用标准 SSE 帧承载同样的
// 事件语义；心跳保证长连接存活，Last-Event-ID 由帧 id 提供。
package mcp

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"lui-for-all/backend/internal/contract"
)

// maxSessionEvents 是单个会话保留的最近事件条数。进度是单调递增的状态快照，
// 超出上限时按序淘汰最早快照；完整历史始终由 WAL 中的 TaskEvent 持久化，
// SSE 通道只承担实时增量投递。
const maxSessionEvents = 512

// sseEvent 是一条待推送的 SSE 帧。
type sseEvent struct {
	ID    string
	Event string
	Data  any
}

// mcpSession 是 Mcp-Session-Id 对应的真实会话状态。所有跨 initialize、
// tools/call 与 GET /mcp/sse 的读写都落在同一个会话对象上。
type mcpSession struct {
	ID        string
	CreatedAt time.Time

	mu       sync.Mutex
	lastSeen time.Time
	seq      int64
	events   []sseEvent
	notify   chan struct{}
}

// touch 记录会话最近活跃时间，供会话复用判定使用。
func (s *mcpSession) touch(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSeen = at
}

// LastSeen 返回会话最近活跃时间。
func (s *mcpSession) LastSeen() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSeen
}

// append 追加一条事件并唤醒所有订阅该会话的 SSE 连接。
func (s *mcpSession) append(event string, data any) {
	s.mu.Lock()
	s.seq++
	s.events = append(s.events, sseEvent{
		ID:    strconv.FormatInt(s.seq, 10),
		Event: event,
		Data:  data,
	})
	if len(s.events) > maxSessionEvents {
		s.events = append([]sseEvent(nil), s.events[len(s.events)-maxSessionEvents:]...)
	}
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// after 返回序号大于 cursor 的事件以及当前最大序号，供 SSE 断点续传。
func (s *mcpSession) after(cursor int64) ([]sseEvent, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]sseEvent, 0, len(s.events))
	for _, e := range s.events {
		id, err := strconv.ParseInt(e.ID, 10, 64)
		if err != nil {
			continue
		}
		if id > cursor {
			out = append(out, e)
		}
	}
	latest := cursor
	if len(s.events) > 0 {
		if id, err := strconv.ParseInt(s.events[len(s.events)-1].ID, 10, 64); err == nil {
			latest = id
		}
	}
	return out, latest
}

// sessionRegistry 维护全部会话，键即 Mcp-Session-Id。
type sessionRegistry struct {
	mu   sync.Mutex
	byID map[string]*mcpSession
}

func newSessionRegistry() *sessionRegistry {
	return &sessionRegistry{byID: make(map[string]*mcpSession)}
}

// create 生成并注册一个新会话，ID 采用全局唯一标识。
func (r *sessionRegistry) create(at time.Time) *mcpSession {
	sess := &mcpSession{
		ID:        contract.NewID(),
		CreatedAt: at,
		lastSeen:  at,
		notify:    make(chan struct{}, 1),
	}
	r.mu.Lock()
	r.byID[sess.ID] = sess
	r.mu.Unlock()
	return sess
}

// lookup 按 ID 校验并取回会话；不存在的 ID 返回 nil，由调用方明确拒绝。
func (r *sessionRegistry) lookup(id string) *mcpSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byID[id]
}

// registry 延迟初始化会话表，使直接以字面量构造的 Server 也能正常工作。
func (s *Server) registry() *sessionRegistry {
	s.sessionOnce.Do(func() {
		s.sessions = newSessionRegistry()
	})
	return s.sessions
}

// resolveSession 实现 Mcp-Session-Id 的生成、校验与复用：
//   - 带 ID 且已注册：复用同一会话并刷新活跃时间；
//   - 带 ID 但未注册：明确拒绝，不允许伪造或过期会话继续调用；
//   - 未带 ID：生成新会话，响应头带回供后续请求复用。
func (s *Server) resolveSession(r *http.Request) (*mcpSession, error) {
	reg := s.registry()
	id := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	if id != "" {
		sess := reg.lookup(id)
		if sess == nil {
			return nil, fmt.Errorf("Mcp-Session-Id %q 无效或已过期，请重新调用 initialize 建立会话", id)
		}
		sess.touch(s.now())
		return sess, nil
	}
	return reg.create(s.now()), nil
}

// emit 把 chat 执行进度与日志事件挂到指定会话，供所有订阅它的 SSE 连接投递。
func (s *Server) emit(sessionID, event string, data any) {
	if sessionID == "" {
		return
	}
	sess := s.registry().lookup(sessionID)
	if sess == nil {
		return
	}
	sess.append(event, data)
}

// emitProgress 对齐 ctx.report_progress(progress, total)。
func (s *Server) emitProgress(sessionID string, progress, total int, message string) {
	s.emit(sessionID, "progress", map[string]any{
		"progress": progress,
		"total":    total,
		"message":  message,
	})
}

// emitLog 对齐 ctx.info / ctx.warning，level 取 info 或 warning。
func (s *Server) emitLog(sessionID, level, message string) {
	s.emit(sessionID, "message", map[string]any{
		"level":   level,
		"message": message,
	})
}

// logWarn 统一处理日志器为空的场景，避免任何错误被无声丢弃。
func (s *Server) logWarn(msg string, args ...any) {
	logger := s.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn(msg, args...)
}

// writeSSEFrame 写入一条标准 SSE 帧（id / event / data），并立即刷新。
func writeSSEFrame(w http.ResponseWriter, flusher http.Flusher, frame sseEvent) error {
	raw, err := contract.Marshal(frame.Data)
	if err != nil {
		return fmt.Errorf("序列化 SSE 事件 %q 失败: %w", frame.Event, err)
	}
	id := strings.ReplaceAll(frame.ID, "\n", "")
	if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", id, frame.Event, string(raw)); err != nil {
		return fmt.Errorf("写入 SSE 事件 %q 失败: %w", frame.Event, err)
	}
	flusher.Flush()
	return nil
}

// serveSSE 建立真正的 SSE 通知通道：先校验 token 与会话，再持续投递
// 会话的进度/日志事件，并按固定间隔发送心跳帧直到客户端断开。
func (s *Server) serveSSE(w http.ResponseWriter, r *http.Request) {
	token := s.currentToken()
	if token == "" || !strings.EqualFold(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer "+token) {
		http.Error(w, "MCP token 无效或未提供", http.StatusUnauthorized)
		return
	}
	sess, err := s.resolveSession(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "ResponseWriter 不支持 Flusher，无法建立 SSE 通道", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Mcp-Session-Id", sess.ID)

	if err := writeSSEFrame(w, flusher, sseEvent{
		ID:    contract.NewID(),
		Event: "ready",
		Data: map[string]any{
			"session_id":      sess.ID,
			"protocolVersion": "2024-11-05",
			"created_at":      sess.CreatedAt.Format(time.RFC3339Nano),
		},
	}); err != nil {
		s.logWarn("SSE 连接建立失败", "error", err)
		return
	}

	interval := s.HeartbeatInterval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var cursor int64
	for {
		events, latest := sess.after(cursor)
		for _, e := range events {
			if err := writeSSEFrame(w, flusher, e); err != nil {
				s.logWarn("SSE 事件投递中断", "error", err, "session_id", sess.ID)
				return
			}
		}
		cursor = latest

		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if err := writeSSEFrame(w, flusher, sseEvent{
				ID:    contract.NewID(),
				Event: "heartbeat",
				Data: map[string]any{
					"session_id":  sess.ID,
					"server_time": s.now().Format(time.RFC3339Nano),
				},
			}); err != nil {
				s.logWarn("SSE 心跳写入中断", "error", err, "session_id", sess.ID)
				return
			}
		case <-sess.notify:
			// 有新事件，下一轮循环立即投递。
		}
	}
}
