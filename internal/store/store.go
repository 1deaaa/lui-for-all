// Package store 定义持久化协议：所有写操作都必须通过单一 Apply 入口，
// 便于 WAL 落账、事件序号分配、幂等去重与跨进程恢复（AGENTS.md 2.4）。
package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/observability"
)

// ErrNotFound 表示实体不存在。
var ErrNotFound = errors.New("store: 实体不存在")

// Op 是所有允许的状态变更操作，写入顺序由 WAL 严格记录。
type Op string

const (
	OpSaveGraph           Op = "save_graph"
	OpCommitGraph         Op = "commit_graph" // 一次事务内保存并发布，明确图产物的事务边界
	OpPublishGraph        Op = "publish_graph"
	OpCreateTaskRun       Op = "create_task_run"
	OpUpdateTaskRun       Op = "update_task_run"
	OpAppendEvent         Op = "append_event"
	OpPutApproval         Op = "put_approval"
	OpUpdateApproval      Op = "update_approval"
	OpClaimIdempotency    Op = "claim_idempotency"
	OpCompleteIdempotency Op = "complete_idempotency"
	OpReleaseIdempotency  Op = "release_idempotency"
	OpAppendAudit         Op = "append_audit"
	OpPutProject          Op = "put_project"
	OpDeleteProject       Op = "delete_project"
	OpPutSession          Op = "put_session"
	OpDeleteSession       Op = "delete_session"
	OpPutMessage          Op = "put_message"
	OpPutSetting          Op = "put_setting"
	OpPutCheckpoint       Op = "put_checkpoint"
	OpDeleteCheckpoint    Op = "delete_checkpoint"
)

// Command 是唯一写入单元，Value 为已序列化的实体。
type Command struct {
	Op      Op     `json:"op"`
	ID      string `json:"id"`
	Value   []byte `json:"value"`
	TraceID string `json:"trace_id"`
	Seq     int64  `json:"seq"`
	Created bool   `json:"created"` // 幂等占用是否首次成功
}

// Reader 提供强类型只读查询；内存索引只是 WAL 的投影，不是事实来源。
type Reader interface {
	ActiveGraph(ctx context.Context, projectID string) (contract.GraphArtifact, error)
	GraphVersion(ctx context.Context, projectID, versionID string) (contract.GraphArtifact, error)
	GraphVersions(ctx context.Context, projectID string) ([]contract.GraphArtifact, error)
	TaskRun(ctx context.Context, id string) (contract.TaskRun, error)
	TaskRuns(ctx context.Context, projectID string) ([]contract.TaskRun, error)
	Events(ctx context.Context, taskRunID string, afterSeq int64) ([]contract.TaskEvent, error)
	Approval(ctx context.Context, id string) (contract.Approval, error)
	Approvals(ctx context.Context, taskRunID string) ([]contract.Approval, error)
	Idempotency(ctx context.Context, key string) (IdempotencyRecord, error)
	Audits(ctx context.Context, taskRunID string) ([]AuditRecord, error)
	Project(ctx context.Context, id string) (Project, error)
	Projects(ctx context.Context) ([]Project, error)
	Session(ctx context.Context, id string) (Session, error)
	Sessions(ctx context.Context, projectID string) ([]Session, error)
	Messages(ctx context.Context, sessionID string) ([]Message, error)
	Setting(ctx context.Context, key string) (Setting, error)
	Checkpoint(ctx context.Context, id string) ([]byte, bool, error)
	NextSeq(ctx context.Context) int64
}

// Engine 是可替换的存储引擎：内存实现用于测试，WAL 实现用于生产。
type Engine interface {
	Reader
	Apply(ctx context.Context, c Command) (Command, error)
	Close() error
}

// Facade 把强类型业务方法转换为 Command，是上层唯一允许使用的写入口。
type Facade struct {
	Engine Engine
	// overrideMu 序列化"读覆盖表 -> 合并 -> 写回"，避免并发 PATCH 互相覆盖。
	overrideMu sync.Mutex
}

// New 构造存储门面。
func New(e Engine) *Facade { return &Facade{Engine: e} }

func (f *Facade) apply(ctx context.Context, op Op, id string, v any) (Command, error) {
	if f == nil || f.Engine == nil {
		return Command{}, fmt.Errorf("存储引擎未初始化")
	}
	raw, err := contract.Marshal(v)
	if err != nil {
		return Command{}, err
	}
	return f.Engine.Apply(ctx, Command{
		Op: op, ID: id, Value: raw,
		TraceID: traceOf(ctx),
	})
}

func traceOf(ctx context.Context) string {
	return observability.TraceFrom(ctx)
}

// SaveGraph 在一个事务内保存 RouteMap + CapabilityGraph。
func (f *Facade) SaveGraph(ctx context.Context, a contract.GraphArtifact) error {
	if err := a.Validate(); err != nil {
		return err
	}
	_, err := f.apply(ctx, OpSaveGraph, a.RouteMap.Version.ID, a)
	return err
}

// CommitGraph 在单个 Apply 事务内完成「保存 + 发布 + 旧版本失效」，
// 是建图阶段唯一允许使用的提交入口（AGENTS.md 2.2 事务边界）。
func (f *Facade) CommitGraph(ctx context.Context, a contract.GraphArtifact, at time.Time) error {
	if err := a.Validate(); err != nil {
		return err
	}
	a.Active = true
	a.PublishedAt = at
	_, err := f.apply(ctx, OpCommitGraph, a.RouteMap.Version.ID, a)
	return err
}

// PublishGraph 原子切换 active 版本，旧版本标记为失效。
func (f *Facade) PublishGraph(ctx context.Context, projectID, versionID string, at time.Time) error {
	_, err := f.apply(ctx, OpPublishGraph, versionID, struct {
		ProjectID string    `json:"project_id"`
		VersionID string    `json:"version_id"`
		At        time.Time `json:"at"`
	}{projectID, versionID, at})
	return err
}

// capabilityOverridesKey 是能力权限覆盖表的设置键（按项目隔离）。
func capabilityOverridesKey(projectID string) string {
	return "capability_permissions:" + projectID
}

// capabilityOverrides 读取运行时权限覆盖。设置项经 JSON 往返后是
// map[string]any，这里统一归一成 map[string]string。
func (f *Facade) capabilityOverrides(ctx context.Context, projectID string) map[string]string {
	setting, err := f.Engine.Setting(ctx, capabilityOverridesKey(projectID))
	if err != nil {
		return nil
	}
	m, ok := setting.Value.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if str, ok := v.(string); ok {
			out[k] = str
		}
	}
	return out
}

// SetCapabilityPermission 保存一条运行时权限覆盖。
// 不修改已发布契约（AGENTS.md 2.2 要求版本不可变），覆盖在每次读取时叠加。
func (f *Facade) SetCapabilityPermission(ctx context.Context, projectID, capabilityID, level string) error {
	f.overrideMu.Lock()
	defer f.overrideMu.Unlock()
	key := capabilityOverridesKey(projectID)
	merged := map[string]any{}
	if setting, err := f.Engine.Setting(ctx, key); err == nil {
		if old, ok := setting.Value.(map[string]any); ok {
			for k, v := range old {
				merged[k] = v
			}
		}
	}
	merged[capabilityID] = level
	return f.PutSetting(ctx, Setting{Key: key, Value: merged, UpdatedAt: time.Now()})
}

// ActiveGraph 返回当前生效的契约版本，并叠加能力权限的运行时覆盖。
// 必须复制 Capabilities 切片后再改：直接改元素会污染引擎内存索引里的契约对象。
func (f *Facade) ActiveGraph(ctx context.Context, projectID string) (contract.GraphArtifact, error) {
	graph, err := f.Engine.ActiveGraph(ctx, projectID)
	if err != nil {
		return graph, err
	}
	overrides := f.capabilityOverrides(ctx, projectID)
	if len(overrides) == 0 {
		return graph, nil
	}
	caps := make([]contract.Capability, len(graph.CapabilityGraph.Capabilities))
	copy(caps, graph.CapabilityGraph.Capabilities)
	for i := range caps {
		if level, ok := overrides[caps[i].CapabilityID]; ok {
			caps[i].Permission = contract.PermissionLevel(level)
		}
	}
	graph.CapabilityGraph.Capabilities = caps
	return graph, nil
}

// GraphVersion 读取指定版本契约。
func (f *Facade) GraphVersion(ctx context.Context, projectID, versionID string) (contract.GraphArtifact, error) {
	return f.Engine.GraphVersion(ctx, projectID, versionID)
}

// GraphVersions 返回全部历史版本。
func (f *Facade) GraphVersions(ctx context.Context, projectID string) ([]contract.GraphArtifact, error) {
	return f.Engine.GraphVersions(ctx, projectID)
}

// CreateTaskRun 创建业务运行记录。
func (f *Facade) CreateTaskRun(ctx context.Context, r contract.TaskRun) error {
	_, err := f.apply(ctx, OpCreateTaskRun, r.ID, r)
	return err
}

// UpdateTaskRun 更新业务运行记录。
func (f *Facade) UpdateTaskRun(ctx context.Context, r contract.TaskRun) error {
	_, err := f.apply(ctx, OpUpdateTaskRun, r.ID, r)
	return err
}

// GetTaskRun 读取业务运行记录。
func (f *Facade) GetTaskRun(ctx context.Context, id string) (contract.TaskRun, error) {
	return f.Engine.TaskRun(ctx, id)
}

// ListTaskRuns 列出项目下的运行记录。
func (f *Facade) ListTaskRuns(ctx context.Context, projectID string) ([]contract.TaskRun, error) {
	return f.Engine.TaskRuns(ctx, projectID)
}

// AppendEvent 持久化一条可排序可去重事件，返回带序号的事件。
func (f *Facade) AppendEvent(ctx context.Context, e contract.TaskEvent) (contract.TaskEvent, error) {
	if e.DedupKey == "" || !contract.ValidEventType(e.Type) {
		return e, fmt.Errorf("非法事件")
	}
	c, err := f.apply(ctx, OpAppendEvent, e.TaskRunID, e)
	if err != nil {
		return e, err
	}
	var saved contract.TaskEvent
	if err := contract.Unmarshal(c.Value, &saved); err != nil {
		return e, err
	}
	return saved, nil
}

// ListEvents 按序号读取事件，供 SSE Last-Event-ID 重放。
func (f *Facade) ListEvents(ctx context.Context, taskRunID string, afterSeq int64) ([]contract.TaskEvent, error) {
	return f.Engine.Events(ctx, taskRunID, afterSeq)
}

// PutApproval 写入审批单（幂等键为审批单 ID）。
func (f *Facade) PutApproval(ctx context.Context, a contract.Approval) error {
	_, err := f.apply(ctx, OpPutApproval, a.ID, a)
	return err
}

// UpdateApproval 更新审批单状态。
func (f *Facade) UpdateApproval(ctx context.Context, a contract.Approval) error {
	_, err := f.apply(ctx, OpUpdateApproval, a.ID, a)
	return err
}

// GetApproval 读取审批单。
func (f *Facade) GetApproval(ctx context.Context, id string) (contract.Approval, error) {
	return f.Engine.Approval(ctx, id)
}

// ListApprovals 列出任务下的审批单。
func (f *Facade) ListApprovals(ctx context.Context, taskRunID string) ([]contract.Approval, error) {
	return f.Engine.Approvals(ctx, taskRunID)
}

// Claim 尝试占用幂等键；返回 (记录, 是否新占用, 错误)。
// 重试、网络超时、SSE 重连与 interrupt 恢复必须复用同一个键。
func (f *Facade) Claim(ctx context.Context, key, taskRunID, stepID string, now time.Time) (IdempotencyRecord, bool, error) {
	rec := IdempotencyRecord{
		Key: key, TaskRunID: taskRunID, StepID: stepID,
		Status: IdempotencyInProgress, CreatedAt: now, UpdatedAt: now,
	}
	c, err := f.apply(ctx, OpClaimIdempotency, key, rec)
	if err != nil {
		return IdempotencyRecord{}, false, err
	}
	var out IdempotencyRecord
	if err := contract.Unmarshal(c.Value, &out); err != nil {
		return IdempotencyRecord{}, false, err
	}
	return out, c.Created, nil
}

// Complete 标记幂等键已完成并记录脱敏后的结果。
func (f *Facade) Complete(ctx context.Context, key string, result map[string]any, kind contract.FailureKind, now time.Time) error {
	_, err := f.apply(ctx, OpCompleteIdempotency, key, struct {
		Key         string               `json:"key"`
		Result      map[string]any       `json:"result"`
		FailureKind contract.FailureKind `json:"failure_kind"`
		At          time.Time            `json:"at"`
	}{key, result, kind, now})
	return err
}

// ReleaseIdempotency 删除占用中的幂等记录。仅用于「已执行但结果不可复用」的
// 瞬态失败（如上游 401 需换凭据重登）：删除后同键可重新占用并真实重传，
// 不能用 Complete 代替——Complete 会把 401 结果缓存成终态，后续同键重试恒返回旧 401。
func (f *Facade) ReleaseIdempotency(ctx context.Context, key string) error {
	_, err := f.apply(ctx, OpReleaseIdempotency, key, struct {
		Key string `json:"key"`
	}{key})
	return err
}

// GetIdempotency 读取幂等记录。
func (f *Facade) GetIdempotency(ctx context.Context, key string) (IdempotencyRecord, error) {
	return f.Engine.Idempotency(ctx, key)
}

// AppendAudit 写入统一审计记录。
func (f *Facade) AppendAudit(ctx context.Context, a AuditRecord) error {
	_, err := f.apply(ctx, OpAppendAudit, a.ID, a)
	return err
}

// ListAudit 读取任务审计记录。
func (f *Facade) ListAudit(ctx context.Context, taskRunID string) ([]AuditRecord, error) {
	return f.Engine.Audits(ctx, taskRunID)
}

// PutProject / GetProject / ListProjects / DeleteProject 管理项目实体。
func (f *Facade) PutProject(ctx context.Context, p Project) error {
	_, err := f.apply(ctx, OpPutProject, p.ID, p)
	return err
}
func (f *Facade) GetProject(ctx context.Context, id string) (Project, error) {
	return f.Engine.Project(ctx, id)
}
func (f *Facade) ListProjects(ctx context.Context) ([]Project, error) { return f.Engine.Projects(ctx) }
func (f *Facade) DeleteProject(ctx context.Context, id string) error {
	_, err := f.apply(ctx, OpDeleteProject, id, struct {
		ID string `json:"id"`
	}{id})
	return err
}

// PutSession / GetSession / ListSessions / DeleteSession 管理会话实体。
func (f *Facade) PutSession(ctx context.Context, s Session) error {
	_, err := f.apply(ctx, OpPutSession, s.ID, s)
	return err
}
func (f *Facade) GetSession(ctx context.Context, id string) (Session, error) {
	return f.Engine.Session(ctx, id)
}
func (f *Facade) ListSessions(ctx context.Context, projectID string) ([]Session, error) {
	return f.Engine.Sessions(ctx, projectID)
}
func (f *Facade) DeleteSession(ctx context.Context, id string) error {
	_, err := f.apply(ctx, OpDeleteSession, id, struct {
		ID string `json:"id"`
	}{id})
	return err
}

// PutMessage / ListMessages 管理消息实体。
func (f *Facade) PutMessage(ctx context.Context, m Message) error {
	_, err := f.apply(ctx, OpPutMessage, m.ID, m)
	return err
}
func (f *Facade) ListMessages(ctx context.Context, sessionID string) ([]Message, error) {
	return f.Engine.Messages(ctx, sessionID)
}

// GetSetting / PutSetting 管理设置。
func (f *Facade) GetSetting(ctx context.Context, key string) (Setting, error) {
	return f.Engine.Setting(ctx, key)
}

// PutSetting 写入设置项。
func (f *Facade) PutSetting(ctx context.Context, s Setting) error {
	_, err := f.apply(ctx, OpPutSetting, s.Key, s)
	return err
}

// PutCheckpoint 持久化图检查点。检查点只是「可恢复的图状态」，
// 不能替代 TaskRun/TaskEvent 成为业务事实来源（AGENTS.md 2.4）。
func (f *Facade) PutCheckpoint(ctx context.Context, id string, raw []byte) error {
	if id == "" {
		return fmt.Errorf("检查点 ID 不能为空")
	}
	_, err := f.apply(ctx, OpPutCheckpoint, id, struct {
		ID  string `json:"id"`
		Raw []byte `json:"raw"`
	}{id, raw})
	return err
}

// GetCheckpoint 读取检查点。
func (f *Facade) GetCheckpoint(ctx context.Context, id string) ([]byte, bool, error) {
	return f.Engine.Checkpoint(ctx, id)
}

// DeleteCheckpoint 删除检查点（任务进入终态后由运行层清理）。
func (f *Facade) DeleteCheckpoint(ctx context.Context, id string) error {
	_, err := f.apply(ctx, OpDeleteCheckpoint, id, struct {
		ID string `json:"id"`
	}{id})
	return err
}
