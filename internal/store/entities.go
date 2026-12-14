package store

import (
	"time"

	"lui-for-all/backend/internal/contract"
)

// IdempotencyStatus 描述副作用调用的去重状态。
type IdempotencyStatus string

const (
	IdempotencyInProgress IdempotencyStatus = "in_progress"
	IdempotencyCompleted  IdempotencyStatus = "completed"
)

// IdempotencyRecord 保证同一逻辑写入在重试/重连/恢复中只执行一次。
type IdempotencyRecord struct {
	Key         string               `json:"key"`
	TaskRunID   string               `json:"task_run_id"`
	StepID      string               `json:"step_id"`
	Status      IdempotencyStatus    `json:"status"`
	Result      map[string]any       `json:"result"` // 已脱敏
	FailureKind contract.FailureKind `json:"failure_kind"`
	CreatedAt   time.Time            `json:"created_at"`
	UpdatedAt   time.Time            `json:"updated_at"`
}

// AuditRecord 是统一审计记录，禁止写入完整请求体或凭据。
type AuditRecord struct {
	ID        string         `json:"id"`
	TaskRunID string         `json:"task_run_id"`
	ProjectID string         `json:"project_id"`
	Kind      string         `json:"kind"` // policy | approval | http | model_call | state
	Payload   map[string]any `json:"payload"`
	TraceID   string         `json:"trace_id"`
	CreatedAt time.Time      `json:"created_at"`
}

// Project 是项目实体。
// Project 对应原版 projects 表的全部字段（Go 版合并为单一实体）。
type Project struct {
	ID                       string         `json:"id"`
	Name                     string         `json:"name"`
	Slug                     string         `json:"slug"`
	Description              string         `json:"description"`
	SourcePath               string         `json:"source_path"`
	BaseURL                  string         `json:"base_url"`
	OpenAPIURL               string         `json:"openapi_url"`
	Username                 string         `json:"username"`
	Password                 string         `json:"password"`
	LoginRouteID             string         `json:"login_route_id"`
	LoginFieldUsername       string         `json:"login_field_username"`
	LoginFieldPassword       string         `json:"login_field_password"`
	UserLoginEnabled         bool           `json:"user_login_enabled"`
	DefaultRoleProfileID     string         `json:"default_role_profile_id"`
	DiscoveryStatus          string         `json:"discovery_status"`
	DiscoveryError           string         `json:"discovery_error"`
	ModelVersion             string         `json:"model_version"`
	RouteMapVersionID        string         `json:"route_map_version_id"`
	CapabilityGraphVersionID string         `json:"capability_graph_version_id"`
	Metadata                 map[string]any `json:"metadata"`
	CreatedAt                time.Time      `json:"created_at"`
	UpdatedAt                time.Time      `json:"updated_at"`
}

// Session 是会话实体。
// 对齐 Python models/session.py::Session：created_by / context / thread_id / ended_at
// 全部保留，查询投影时按需取用。
type Session struct {
	ID        string         `json:"id"`
	ProjectID string         `json:"project_id"`
	Title     string         `json:"title"`
	CreatedBy string         `json:"created_by"`
	Status    string         `json:"status"`
	Context   map[string]any `json:"context"`
	ThreadID  string         `json:"thread_id"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	EndedAt   *time.Time     `json:"ended_at"`
}

// Message 是会话消息。
// 对齐 Python models/session.py::Message：task_run_id 独立字段可索引查询，
// 不再塞进 metadata。
type Message struct {
	ID        string         `json:"id"`
	SessionID string         `json:"session_id"`
	Role      string         `json:"role"`
	Content   string         `json:"content"`
	TaskRunID string         `json:"task_run_id"`
	Metadata  map[string]any `json:"metadata"`
	CreatedAt time.Time      `json:"created_at"`
}

// Setting 是设置项。
type Setting struct {
	Key       string    `json:"key"`
	Value     any       `json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}
