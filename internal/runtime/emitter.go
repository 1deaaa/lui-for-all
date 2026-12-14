package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/store"
)

// SSEWriter 把持久化事件投影为 SSE 帧；SSE 只是传输方式，不是事实来源。
type SSEWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
}

// NewSSEWriter 设置标准 SSE 响应头并校验 ResponseWriter 支持刷新。
func NewSSEWriter(w http.ResponseWriter) (*SSEWriter, error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("ResponseWriter 不支持 Flusher，无法推送 SSE")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	return &SSEWriter{w: w, flusher: flusher}, nil
}

// WriteFrame 写入带 id 的 SSE 帧，供 Last-Event-ID 去重与重放。
func (s *SSEWriter) WriteFrame(frame contract.SSEFrame) error {
	if !contract.ValidEventType(frame.Event) {
		return fmt.Errorf("非法 SSE 事件类型 %q", frame.Event)
	}
	data, err := contract.Marshal(frame.Data)
	if err != nil {
		return err
	}
	id := frame.ID
	if id == "" {
		id = contract.NewID()
	}
	_, err = fmt.Fprintf(s.w, "id: %s\nevent: %s\ndata: %s\n\n",
		strings.ReplaceAll(id, "\n", ""), frame.Event, string(data))
	if err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

// WriteEvent 把持久化 TaskEvent 投影为 SSE 帧。
// 前端 SSEEvent 直接读 data.token / data.block_data / data.items / data.summary，
// 并统一以 session_id/task_run_id 定位消息，因此投影时必须把事件信封字段合并进 payload，
// 不能只透传内部 payload（早期实现导致块、审批面板与完成摘要全部读不到）。
func (s *SSEWriter) WriteEvent(e contract.TaskEvent) error {
	data := map[string]any{}
	maps.Copy(data, e.Payload)
	if _, ok := data["session_id"]; !ok && e.SessionID != "" {
		data["session_id"] = e.SessionID
	}
	if _, ok := data["task_run_id"]; !ok && e.TaskRunID != "" {
		data["task_run_id"] = e.TaskRunID
	}
	if _, ok := data["event"]; !ok {
		data["event"] = string(e.Type)
	}
	return s.WriteFrame(contract.SSEFrame{
		ID:    strconv.FormatInt(e.Seq, 10),
		Event: e.Type,
		Data:  data,
	})
}

// Replay 依据 Last-Event-ID 从持久化事件重放，避免断连丢事件。
func (s *SSEWriter) Replay(ctx context.Context, f *store.Facade, taskRunID, lastEventID string) error {
	after, err := strconv.ParseInt(strings.TrimSpace(lastEventID), 10, 64)
	if err != nil {
		after = 0
	}
	events, err := f.ListEvents(ctx, taskRunID, after)
	if err != nil {
		return err
	}
	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.WriteEvent(e); err != nil {
			return err
		}
	}
	return nil
}

// Heartbeat 按间隔发送注释帧保持连接；调用方负责在 ctx 取消时退出。
func (s *SSEWriter) Heartbeat(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = fmt.Fprint(s.w, ": keepalive\n\n")
			s.flusher.Flush()
		}
	}
}
