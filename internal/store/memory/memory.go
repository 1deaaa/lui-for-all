// Package memory 提供并发安全的内存索引实现，用于测试与只读影子比对。
// 它实现 store.Reader 与 Apply，生产环境由 wal 包在前面追加持久化层。
package memory

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/redact"
	"lui-for-all/backend/internal/store"
)

// Memory 是纯内存状态索引。任何正确性判断都不得依赖进程内变量，
// 因此本实现只作为 WAL 的投影或测试替身使用。
type Memory struct {
	mu           sync.RWMutex
	graphs       map[string]map[string]contract.GraphArtifact
	active       map[string]string
	taskRuns     map[string]contract.TaskRun
	events       []contract.TaskEvent
	eventByDedup map[string]contract.TaskEvent
	approvals    map[string]contract.Approval
	idempotency  map[string]store.IdempotencyRecord
	audits       []store.AuditRecord
	projects     map[string]store.Project
	sessions     map[string]store.Session
	messages     map[string]store.Message
	messageOrder map[string]int64 // 同一时间戳下的稳定插入顺序，WAL 重放后仍确定
	messageSeq   int64
	settings     map[string]store.Setting
	checkpoints  map[string][]byte
	seq          int64
}

// New 构造内存引擎。
func New() *Memory {
	return &Memory{
		graphs:       map[string]map[string]contract.GraphArtifact{},
		active:       map[string]string{},
		taskRuns:     map[string]contract.TaskRun{},
		eventByDedup: map[string]contract.TaskEvent{},
		approvals:    map[string]contract.Approval{},
		idempotency:  map[string]store.IdempotencyRecord{},
		projects:     map[string]store.Project{},
		sessions:     map[string]store.Session{},
		messages:     map[string]store.Message{},
		messageOrder: map[string]int64{},
		settings:     map[string]store.Setting{},
		checkpoints:  map[string][]byte{},
	}
}

// Apply 执行唯一写入口；返回的 Command.Value 是已补齐序号/状态的最终值。
func (m *Memory) Apply(ctx context.Context, c store.Command) (store.Command, error) {
	switch c.Op {
	case store.OpSaveGraph:
		var a contract.GraphArtifact
		if err := decode(c, &a); err != nil {
			return c, err
		}
		if err := a.Validate(); err != nil {
			return c, err
		}
		a.Active = false
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.graphs[a.ProjectID] == nil {
			m.graphs[a.ProjectID] = map[string]contract.GraphArtifact{}
		}
		m.graphs[a.ProjectID][a.RouteMap.Version.ID] = a
		return c, nil

	case store.OpCommitGraph:
		var a contract.GraphArtifact
		if err := decode(c, &a); err != nil {
			return c, err
		}
		if err := a.Validate(); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.graphs[a.ProjectID] == nil {
			m.graphs[a.ProjectID] = map[string]contract.GraphArtifact{}
		}
		bucket := m.graphs[a.ProjectID]
		for id, old := range bucket {
			old.Active = false
			old.RouteMap.BuildStatus = contract.BuildInvalidated
			old.CapabilityGraph.BuildStatus = contract.BuildInvalidated
			bucket[id] = old
		}
		a.Active = true
		a.RouteMap.BuildStatus = contract.BuildPublished
		a.CapabilityGraph.BuildStatus = contract.BuildPublished
		bucket[a.RouteMap.Version.ID] = a
		m.active[a.ProjectID] = a.RouteMap.Version.ID
		return c, nil

	case store.OpPublishGraph:
		var req struct {
			ProjectID string    `json:"project_id"`
			VersionID string    `json:"version_id"`
			At        time.Time `json:"at"`
		}
		if err := decode(c, &req); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		bucket := m.graphs[req.ProjectID]
		if bucket == nil {
			return c, fmt.Errorf("项目 %q 没有图产物", req.ProjectID)
		}
		a, ok := bucket[req.VersionID]
		if !ok {
			return c, fmt.Errorf("图版本 %q 不存在", req.VersionID)
		}
		for id, old := range bucket {
			old.Active = false
			old.RouteMap.BuildStatus = contract.BuildInvalidated
			old.CapabilityGraph.BuildStatus = contract.BuildInvalidated
			bucket[id] = old
		}
		a.Active = true
		a.PublishedAt = req.At
		a.RouteMap.BuildStatus = contract.BuildPublished
		a.CapabilityGraph.BuildStatus = contract.BuildPublished
		bucket[req.VersionID] = a
		m.active[req.ProjectID] = req.VersionID
		return c, nil

	case store.OpCreateTaskRun, store.OpUpdateTaskRun:
		var r contract.TaskRun
		if err := decode(c, &r); err != nil {
			return c, err
		}
		if r.ID == "" {
			return c, fmt.Errorf("TaskRun 缺少 ID")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.taskRuns[r.ID] = r
		return c, nil

	case store.OpAppendEvent:
		var e contract.TaskEvent
		if err := decode(c, &e); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if prior, ok := m.eventByDedup[e.DedupKey]; ok {
			c.Value = encode(prior)
			c.Seq = prior.Seq
			c.Created = false
			return c, nil
		}
		if e.ID == "" {
			e.ID = contract.NewID()
		}
		if e.OccurredAt.IsZero() {
			e.OccurredAt = time.Now().UTC()
		}
		if e.Seq > 0 {
			if e.Seq > m.seq {
				m.seq = e.Seq
			}
		} else {
			m.seq++
			e.Seq = m.seq
		}
		m.events = append(m.events, e)
		m.eventByDedup[e.DedupKey] = e
		c.Value = encode(e)
		c.Seq = e.Seq
		c.Created = true
		return c, nil

	case store.OpPutApproval:
		var a contract.Approval
		if err := decode(c, &a); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if existing, ok := m.approvals[a.ID]; ok {
			c.Value = encode(existing)
			c.Created = false
			return c, nil
		}
		m.approvals[a.ID] = a
		c.Created = true
		return c, nil

	case store.OpUpdateApproval:
		var a contract.Approval
		if err := decode(c, &a); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, ok := m.approvals[a.ID]; !ok {
			return c, fmt.Errorf("审批单 %q 不存在", a.ID)
		}
		m.approvals[a.ID] = a
		return c, nil

	case store.OpClaimIdempotency:
		var rec store.IdempotencyRecord
		if err := decode(c, &rec); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if existing, ok := m.idempotency[rec.Key]; ok {
			c.Value = encode(existing)
			c.Created = false
			return c, nil
		}
		m.idempotency[rec.Key] = rec
		c.Value = encode(rec)
		c.Created = true
		return c, nil

	case store.OpCompleteIdempotency:
		var req struct {
			Key         string               `json:"key"`
			Result      map[string]any       `json:"result"`
			FailureKind contract.FailureKind `json:"failure_kind"`
			At          time.Time            `json:"at"`
		}
		if err := decode(c, &req); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		rec, ok := m.idempotency[req.Key]
		if !ok {
			return c, fmt.Errorf("幂等键 %q 未占用", req.Key)
		}
		rec.Status = store.IdempotencyCompleted
		rec.Result = redact.Map(req.Result)
		rec.FailureKind = req.FailureKind
		rec.UpdatedAt = req.At
		m.idempotency[req.Key] = rec
		c.Value = encode(rec)
		return c, nil

	case store.OpReleaseIdempotency:
		var req struct {
			Key string `json:"key"`
		}
		if err := decode(c, &req); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if rec, ok := m.idempotency[req.Key]; ok && rec.Status == store.IdempotencyInProgress {
			delete(m.idempotency, req.Key)
			c.Created = true
		}
		return c, nil

	case store.OpAppendAudit:
		var a store.AuditRecord
		if err := decode(c, &a); err != nil {
			return c, err
		}
		if a.ID == "" {
			a.ID = contract.NewID()
		}
		a.Payload = redact.Map(a.Payload)
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, existing := range m.audits {
			if existing.ID == a.ID {
				return c, nil
			}
		}
		m.audits = append(m.audits, a)
		c.Value = encode(a)
		return c, nil

	case store.OpPutProject:
		var p store.Project
		if err := decode(c, &p); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.projects[p.ID] = p
		return c, nil

	case store.OpDeleteProject:
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.projects, c.ID)
		return c, nil

	case store.OpPutSession:
		var s store.Session
		if err := decode(c, &s); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.sessions[s.ID] = s
		return c, nil

	case store.OpDeleteSession:
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.sessions, c.ID)
		return c, nil

	case store.OpPutMessage:
		var msg store.Message
		if err := decode(c, &msg); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, exists := m.messageOrder[msg.ID]; !exists {
			m.messageSeq++
			m.messageOrder[msg.ID] = m.messageSeq
		}
		m.messages[msg.ID] = msg
		return c, nil

	case store.OpPutSetting:
		var s store.Setting
		if err := decode(c, &s); err != nil {
			return c, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.settings[s.Key] = s
		return c, nil

	case store.OpPutCheckpoint:
		var p struct {
			ID  string `json:"id"`
			Raw []byte `json:"raw"`
		}
		if err := decode(c, &p); err != nil {
			return c, err
		}
		if p.ID == "" {
			return c, fmt.Errorf("检查点 ID 不能为空")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.checkpoints[p.ID] = append([]byte(nil), p.Raw...)
		return c, nil

	case store.OpDeleteCheckpoint:
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.checkpoints, c.ID)
		return c, nil

	default:
		return c, fmt.Errorf("未知写入操作 %q", c.Op)
	}
}

// Close 是空实现。
func (m *Memory) Close() error { return nil }

// ActiveGraph 返回当前发布的契约版本。
func (m *Memory) ActiveGraph(ctx context.Context, projectID string) (contract.GraphArtifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.active[projectID]
	if !ok {
		return contract.GraphArtifact{}, store.ErrNotFound
	}
	return clone(m.graphs[projectID][id]), nil
}

// GraphVersion 读取指定版本。
func (m *Memory) GraphVersion(ctx context.Context, projectID, versionID string) (contract.GraphArtifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.graphs[projectID][versionID]
	if !ok {
		return contract.GraphArtifact{}, store.ErrNotFound
	}
	return clone(a), nil
}

// GraphVersions 按版本 ID 排序列出全部版本。
func (m *Memory) GraphVersions(ctx context.Context, projectID string) ([]contract.GraphArtifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]contract.GraphArtifact, 0, len(m.graphs[projectID]))
	for _, a := range m.graphs[projectID] {
		out = append(out, clone(a))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].RouteMap.Version.ID < out[j].RouteMap.Version.ID
	})
	return out, nil
}

// TaskRun 读取运行记录。
func (m *Memory) TaskRun(ctx context.Context, id string) (contract.TaskRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.taskRuns[id]
	if !ok {
		return contract.TaskRun{}, store.ErrNotFound
	}
	return clone(r), nil
}

// TaskRuns 列出项目运行记录。
func (m *Memory) TaskRuns(ctx context.Context, projectID string) ([]contract.TaskRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []contract.TaskRun{}
	for _, r := range m.taskRuns {
		if projectID == "" || r.ProjectID == projectID {
			out = append(out, clone(r))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// Events 按序号返回事件（SSE 重放使用）。
func (m *Memory) Events(ctx context.Context, taskRunID string, afterSeq int64) ([]contract.TaskEvent, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []contract.TaskEvent{}
	for _, e := range m.events {
		if e.TaskRunID == taskRunID && e.Seq > afterSeq {
			out = append(out, clone(e))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

// Approval 读取审批单。
func (m *Memory) Approval(ctx context.Context, id string) (contract.Approval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.approvals[id]
	if !ok {
		return contract.Approval{}, store.ErrNotFound
	}
	return clone(a), nil
}

// Approvals 列出任务的审批单。
func (m *Memory) Approvals(ctx context.Context, taskRunID string) ([]contract.Approval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []contract.Approval{}
	for _, a := range m.approvals {
		if taskRunID == "" || a.TaskRunID == taskRunID {
			out = append(out, clone(a))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Idempotency 读取幂等记录。
func (m *Memory) Idempotency(ctx context.Context, key string) (store.IdempotencyRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.idempotency[key]
	if !ok {
		return store.IdempotencyRecord{}, store.ErrNotFound
	}
	return clone(r), nil
}

// Audits 读取任务审计记录。
func (m *Memory) Audits(ctx context.Context, taskRunID string) ([]store.AuditRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []store.AuditRecord{}
	for _, a := range m.audits {
		if taskRunID == "" || a.TaskRunID == taskRunID {
			out = append(out, clone(a))
		}
	}
	return out, nil
}

// Project 读取项目。
func (m *Memory) Project(ctx context.Context, id string) (store.Project, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.projects[id]
	if !ok {
		return store.Project{}, store.ErrNotFound
	}
	return clone(p), nil
}

// Projects 列出全部项目。
func (m *Memory) Projects(ctx context.Context) ([]store.Project, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]store.Project, 0, len(m.projects))
	for _, p := range m.projects {
		out = append(out, clone(p))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Session 读取会话。
func (m *Memory) Session(ctx context.Context, id string) (store.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok {
		return store.Session{}, store.ErrNotFound
	}
	return clone(s), nil
}

// Sessions 列出项目会话。
func (m *Memory) Sessions(ctx context.Context, projectID string) ([]store.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []store.Session{}
	for _, s := range m.sessions {
		if s.ProjectID == projectID {
			out = append(out, clone(s))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// Messages 列出会话消息。
func (m *Memory) Messages(ctx context.Context, sessionID string) ([]store.Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []store.Message{}
	for _, msg := range m.messages {
		if msg.SessionID == sessionID {
			out = append(out, clone(msg))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return m.messageOrder[out[i].ID] < m.messageOrder[out[j].ID]
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// Setting 读取设置项。
func (m *Memory) Setting(ctx context.Context, key string) (store.Setting, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.settings[key]
	if !ok {
		return store.Setting{}, store.ErrNotFound
	}
	return clone(s), nil
}

// Checkpoint 读取图检查点原始字节。
func (m *Memory) Checkpoint(ctx context.Context, id string) ([]byte, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	raw, ok := m.checkpoints[id]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), raw...), true, nil
}

// NextSeq 返回当前事件序号。
func (m *Memory) NextSeq(ctx context.Context) int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.seq
}

func decode(c store.Command, v any) error {
	if err := contract.Unmarshal(c.Value, v); err != nil {
		return fmt.Errorf("解码 %s 失败: %w", c.Op, err)
	}
	return nil
}

func encode(v any) []byte {
	b, err := contract.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("内存引擎序列化失败: %v", err))
	}
	return b
}

// clone 通过 JSON round-trip 做深拷贝，避免外部修改内部索引。
func clone[T any](v T) T {
	b, err := contract.Marshal(v)
	if err != nil {
		return v
	}
	var out T
	if err := contract.Unmarshal(b, &out); err != nil {
		return v
	}
	return out
}
