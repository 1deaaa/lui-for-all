package contract

import "time"

// TaskStatus 是 TaskRun 的业务状态。result_unknown 表示外部副作用可能已发生但结果未知，
// 禁止把它误判为「未执行」而重新执行（AGENTS.md 2.4）。
type TaskStatus string

const (
	TaskPending         TaskStatus = "pending"
	TaskRunning         TaskStatus = "running"
	TaskWaitingApproval TaskStatus = "waiting_approval"
	TaskWaitingParams   TaskStatus = "waiting_params"
	TaskCompleted       TaskStatus = "completed"
	TaskFailed          TaskStatus = "failed"
	TaskCancelled       TaskStatus = "cancelled"
	TaskResultUnknown   TaskStatus = "result_unknown"
)

// RecoveryState 是任一入口重启后依据持久化状态得到的四态判断。
type RecoveryState string

const (
	RecoveryNotExecuted RecoveryState = "not_executed"
	RecoveryInProgress  RecoveryState = "in_progress"
	RecoveryCompleted   RecoveryState = "completed"
	RecoveryUnknown     RecoveryState = "result_unknown"
)

// TaskStep 是候选计划中的一个步骤。LLM 只能产生候选计划，不能自行执行。
type TaskStep struct {
	StepID       string         `json:"step_id"`
	CapabilityID string         `json:"capability_id"`
	RouteID      string         `json:"route_id"`
	Params       map[string]any `json:"params"`
	Reason       string         `json:"reason"`
}

// TaskPlan 是显式的候选计划对象（Python 版缺失此环节）。
type TaskPlan struct {
	PlanID            string     `json:"plan_id"`
	TaskRunID         string     `json:"task_run_id"`
	RouteMapVersionID string     `json:"route_map_version_id"`
	GraphVersionID    string     `json:"graph_version_id"`
	Steps             []TaskStep `json:"steps"`
	CreatedAt         time.Time  `json:"created_at"`
}

// ExecutionArtifact 保存脱敏后的执行结果，禁止写入完整请求体或凭据。
type ExecutionArtifact struct {
	ArtifactID     string         `json:"artifact_id"`
	StepID         string         `json:"step_id"`
	RouteID        string         `json:"route_id"`
	CapabilityID   string         `json:"capability_id"`
	IdempotencyKey string         `json:"idempotency_key"`
	FailureKind    FailureKind    `json:"failure_kind"`
	HTTPStatus     int            `json:"http_status"`
	RequestSummary map[string]any `json:"request_summary"`
	Response       map[string]any `json:"response"`
	DurationMs     int64          `json:"duration_ms"`
	CreatedAt      time.Time      `json:"created_at"`
}

// TaskRun 是业务运行的唯一事实来源；checkpoint 只承载可恢复的图状态。
type TaskRun struct {
	ID                  string              `json:"id"`
	ProjectID           string              `json:"project_id"`
	SessionID           string              `json:"session_id"`
	Status              TaskStatus          `json:"status"`
	Intent              string              `json:"intent"`
	UserMessage         string              `json:"user_message"`
	NormalizedIntent    string              `json:"normalized_intent"`
	Summary             string              `json:"summary"`
	Plan                TaskPlan            `json:"plan"`
	Artifacts           []ExecutionArtifact `json:"execution_artifacts"`
	UIBlocks            []UIBlock           `json:"ui_blocks"`
	ThreadID            string              `json:"thread_id"`
	CheckpointID        string              `json:"checkpoint_id"`
	RouteMapVersionID   string              `json:"route_map_version_id"`
	CapabilityVersionID string              `json:"capability_graph_version_id"`
	FailureKind         FailureKind         `json:"failure_kind"`
	Error               string              `json:"error"`
	TraceID             string              `json:"trace_id"`
	PrincipalSubject    string              `json:"principal_subject"`
	PrincipalKind       string              `json:"principal_kind"`
	CreatedAt           time.Time           `json:"created_at"`
	UpdatedAt           time.Time           `json:"updated_at"`
	CompletedAt         *time.Time          `json:"completed_at"`
}

// IsTerminal 判断任务是否已进入终态。
func (r TaskRun) IsTerminal() bool {
	switch r.Status {
	case TaskCompleted, TaskFailed, TaskCancelled:
		return true
	default:
		return false
	}
}

// Recover 依据持久化状态返回四态判断，任何入口恢复任务时都必须调用。
func (r TaskRun) Recover() RecoveryState {
	switch r.Status {
	case TaskPending, TaskWaitingParams:
		return RecoveryNotExecuted
	case TaskRunning, TaskWaitingApproval:
		return RecoveryInProgress
	case TaskCompleted, TaskFailed, TaskCancelled:
		return RecoveryCompleted
	case TaskResultUnknown:
		return RecoveryUnknown
	default:
		return RecoveryUnknown
	}
}

// CanResume 判断任务是否允许从审批中断处恢复。
func (r TaskRun) CanResume() bool {
	return r.Status == TaskWaitingApproval && r.CheckpointID != ""
}
