// Package matchbox 是 LLM 网关配置域：平台、模型、用途槽位、Embedding 选择、
// Agent 绑定、配额策略与用量日志的唯一权威源。
//
// 与 Python 版的关键架构差异：Python 的 Tkinter GUI 直接操作 SQLite，REST 走
// AIManager，两条路径共享表但各自缓存；本包把二者收敛为同一个 Manager，
// HTTP 与 Fyne GUI 都只能经由它读写，杜绝双写漂移。
//
// 明确已迁移（历史豁免已收回）：在线生图、兑换码、点数账户/流水、额度发放活动
// 全部在 internal/business 实现（微点定点化 + 幂等 + 有效期），GUI 价格字段仅兼容展示。
// 业务包未挂载 HTTP 前，不得声称豁免。
package matchbox

import (
	"errors"
	"time"
)

const (
	// SystemUserID 与 Python 版 SYSTEM_USER_ID 一致，系统托管配置归属该用户。
	SystemUserID = "-1"
	// DefaultUsageKey 与 Python 版 DEFAULT_USAGE_KEY 一致。
	DefaultUsageKey = "main"
	// DirectorUsageKey 是建图/推理用途，与 Python 版 DIRECTOR_DEFAULT_USAGE_KEY 一致。
	DirectorUsageKey = "reason"
	// DefaultMaxContextTokens / DefaultMaxOutputTokens 与 models.py 常量一致。
	DefaultMaxContextTokens = 256000
	DefaultMaxOutputTokens  = 64000
	// MinMasterKeyLength 与 REST /set-llm-key 的校验一致（GUI 侧原版未校验，此处补齐）。
	MinMasterKeyLength = 8
)

var (
	ErrNotFound          = errors.New("matchbox: 实体不存在")
	ErrDuplicate         = errors.New("matchbox: 名称或标识重复")
	ErrInvalidURL        = errors.New("matchbox: URL 必须是 http(s) 且主机合法")
	ErrMasterKeyMissing  = errors.New("matchbox: 未设置 LLM_KEY 主密钥")
	ErrMasterKeyMismatch = errors.New("matchbox: 主密钥无法解密历史 API Key")
	ErrQuotaExceeded     = errors.New("matchbox: 配额已用尽")
	ErrDecrypt           = errors.New("matchbox: API Key 解密失败")
	ErrEmbedding         = errors.New("matchbox: 该模型不是 Embedding 模型")
)

// Modality 与 Python 版 normalize_*_modalities 的取值一致。
type Modality string

const (
	ModalityText      Modality = "text"
	ModalityImage     Modality = "image"
	ModalityEmbedding Modality = "embedding"
)

// Platform 对应 llm_platforms 表（去掉已砍的 sys_credit_balance）。
type Platform struct {
	ID          int64     `json:"id" yaml:"-"`
	Name        string    `json:"name" yaml:"-"`
	UserID      string    `json:"user_id" yaml:"-"`
	BaseURL     string    `json:"base_url" yaml:"base_url"`
	RechargeURL string    `json:"recharge_url" yaml:"recharge_url"`
	APIKey      string    `json:"api_key" yaml:"-"` // 恒为密文：ENC: 或 AGCM:
	IsSys       bool      `json:"is_sys" yaml:"-"`
	Disabled    bool      `json:"disable" yaml:"-"`
	SortOrder   int       `json:"sort_order" yaml:"-"`
	CreatedAt   time.Time `json:"created_at" yaml:"-"`
	UpdatedAt   time.Time `json:"updated_at" yaml:"-"`
}

// Model 对应 llm_platform_models 表。价格字段保留以兼容既有 YAML 与 GUI 表单。
type Model struct {
	ID                         int64     `json:"id" yaml:"-"`
	PlatformID                 int64     `json:"platform_id" yaml:"-"`
	ModelName                  string    `json:"model_name" yaml:"model_name"`
	DisplayName                string    `json:"display_name" yaml:"-"`
	ExtraBody                  string    `json:"extra_body" yaml:"extra_body"`
	Temperature                *float64  `json:"temperature" yaml:"temperature"`
	MaxContextTokens           int       `json:"max_context_tokens" yaml:"max_context_tokens"`
	MaxOutputTokens            int       `json:"max_output_tokens" yaml:"max_output_tokens"`
	IsEmbedding                bool      `json:"is_embedding" yaml:"is_embedding"`
	InputModalities            []string  `json:"input_modalities" yaml:"input_modalities"`
	OutputModalities           []string  `json:"output_modalities" yaml:"output_modalities"`
	InputPricePerMillion       float64   `json:"sys_credit_input_price_per_million" yaml:"sys_credit_input_price_per_million"`
	CachedInputPricePerMillion float64   `json:"sys_credit_cached_input_price_per_million" yaml:"sys_credit_cached_input_price_per_million"`
	OutputPricePerMillion      float64   `json:"sys_credit_output_price_per_million" yaml:"sys_credit_output_price_per_million"`
	Disabled                   bool      `json:"disable" yaml:"-"`
	SortOrder                  int       `json:"sort_order" yaml:"-"`
	CreatedAt                  time.Time `json:"created_at" yaml:"-"`
	UpdatedAt                  time.Time `json:"updated_at" yaml:"-"`
}

// Accepts / Outputs 对应 models.py 的 model_accepts / model_outputs。
func (m Model) Accepts(v Modality) bool { return hasModality(m.InputModalities, v) }
func (m Model) Outputs(v Modality) bool { return hasModality(m.OutputModalities, v) }
func (m Model) IsChatModel() bool       { return !m.Outputs(ModalityEmbedding) && !m.IsEmbedding }
func (m Model) IsEmbeddingModel() bool  { return m.Outputs(ModalityEmbedding) || m.IsEmbedding }
func (m Model) EffectiveDisplayName() string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	return m.ModelName
}

func hasModality(list []string, v Modality) bool {
	for _, x := range list {
		if Modality(x) == v {
			return true
		}
	}
	return false
}

// SysPlatformKey 对应 llm_sys_platform_keys：用户为系统平台设置的自定义 Key。
// 复合唯一 (user_id, platform_id)，轮换时与平台表同扫。
type SysPlatformKey struct {
	ID         int64     `json:"id"`
	UserID     string    `json:"user_id"`
	PlatformID int64     `json:"platform_id"`
	APIKey     string    `json:"api_key"` // 恒为密文
	Disabled   bool      `json:"disabled"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// SearchProviderConfig 对应 search_provider_user_configs：用户对搜索提供商的覆盖。
type SearchProviderConfig struct {
	ID        int64     `json:"id"`
	UserID    string    `json:"user_id"`
	Provider  string    `json:"provider"`
	URL       string    `json:"url"`
	APIKey    string    `json:"api_key"` // 恒为密文
	UpdatedAt time.Time `json:"updated_at"`
}

// UsageSlot 对应 user_model_usages，绑定「用途 → 平台/模型」。
type UsageSlot struct {
	ID         int64     `json:"id"`
	UserID     string    `json:"user_id"`
	UsageKey   string    `json:"usage_key"`
	UsageLabel string    `json:"usage_label"`
	PlatformID int64     `json:"selected_platform_id"`
	ModelID    int64     `json:"selected_model_id"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// EmbeddingSelection 对应 user_embedding_selections。
type EmbeddingSelection struct {
	UserID     string    `json:"user_id"`
	PlatformID int64     `json:"platform_id"`
	ModelID    int64     `json:"model_id"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// AgentBinding 对应 agent_model_bindings。
type AgentBinding struct {
	ID         int64     `json:"id"`
	UserID     string    `json:"user_id"`
	AgentName  string    `json:"agent_name"`
	TargetType string    `json:"target_type"` // usage | direct
	UsageKey   string    `json:"usage_key"`
	PlatformID int64     `json:"platform_id"`
	ModelID    int64     `json:"model_id"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// QuotaPolicy 对应 user_quota_policies 的 10 个可空字段；nil 表示不限制。
type QuotaPolicy struct {
	UserID                     string    `json:"user_id"`
	SysPaidWindowHours         *int64    `json:"sys_paid_window_hours"`
	SysPaidWindowTokenLimit    *int64    `json:"sys_paid_window_token_limit"`
	SysPaidWindowRequestLimit  *int64    `json:"sys_paid_window_request_limit"`
	SysPaidTotalTokenLimit     *int64    `json:"sys_paid_total_token_limit"`
	SysPaidTotalRequestLimit   *int64    `json:"sys_paid_total_request_limit"`
	SelfPaidWindowHours        *int64    `json:"self_paid_window_hours"`
	SelfPaidWindowTokenLimit   *int64    `json:"self_paid_window_token_limit"`
	SelfPaidWindowRequestLimit *int64    `json:"self_paid_window_request_limit"`
	SelfPaidTotalTokenLimit    *int64    `json:"self_paid_total_token_limit"`
	SelfPaidTotalRequestLimit  *int64    `json:"self_paid_total_request_limit"`
	UpdatedAt                  time.Time `json:"updated_at"`
}

// QuotaWindow 是某个范围（窗口/总量）的配额状态，与 quota_services 返回结构一致。
type QuotaWindow struct {
	TokenLimit       *int64 `json:"token_limit"`
	RequestLimit     *int64 `json:"request_limit"`
	Usage            Totals `json:"usage"`
	TokenRemaining   *int64 `json:"token_remaining"`
	RequestRemaining *int64 `json:"request_remaining"`
	TokenExceeded    bool   `json:"token_exceeded"`
	RequestExceeded  bool   `json:"request_exceeded"`
}

// QuotaScopeStatus 与 admin_get_user_quota_status 返回值一致。
type QuotaScopeStatus struct {
	Scope       string      `json:"quota_scope"`
	WindowHours int64       `json:"window_hours"`
	Window      QuotaWindow `json:"window"`
	Total       QuotaWindow `json:"total"`
}

// QuotaStatus 是 10 字段策略 + 两个范围状态 + 全局汇总。
type QuotaStatus struct {
	Policy   QuotaPolicy      `json:"policy"`
	SysPaid  QuotaScopeStatus `json:"sys_paid"`
	SelfPaid QuotaScopeStatus `json:"self_paid"`
	Total    Totals           `json:"total"`
}

// Totals 用量汇总。
type Totals struct {
	Tokens   int64 `json:"tokens"`
	Requests int64 `json:"requests"`
	Errors   int64 `json:"errors"`
}

// UsageLog 对应 usage_log_entries（去掉 credit_cost / 点数相关语义，保留字段占位）。
type UsageLog struct {
	ID                    int64     `json:"id"`
	UserID                string    `json:"user_id"`
	ModelID               int64     `json:"model_id"`
	UsageKey              string    `json:"usage_key"`
	PromptTokens          int64     `json:"prompt_tokens"`
	CompletionTokens      int64     `json:"completion_tokens"`
	TotalTokens           int64     `json:"total_tokens"`
	CachedPromptTokens    int64     `json:"cached_prompt_tokens"`
	CacheMissPromptTokens *int64    `json:"cache_miss_prompt_tokens"`
	UsageSource           string    `json:"usage_source"` // upstream | mixed | estimated
	CacheSource           string    `json:"cache_source"`
	Success               bool      `json:"success"`
	AgentName             string    `json:"agent_name"`
	ContextKey            string    `json:"context_key"`
	QuotaScope            string    `json:"quota_scope"` // sys_paid | self_paid
	CreatedAt             time.Time `json:"created_at"`
}

// State 对应 matchbox_state.json。
type State struct {
	UseSysLLMConfig bool `json:"use_sys_llm_config"`
	LLMAutoKey      bool `json:"llm_auto_key"`
	BillingEnabled  bool `json:"billing_enabled"`
}

// ResolvedModel 是把用途槽位解析到最终可调用配置的产物。
type ResolvedModel struct {
	Platform   Platform `json:"platform"`
	Model      Model    `json:"model"`
	APIKey     string   `json:"-"` // 明文，仅内存，禁止序列化与日志
	BaseURL    string   `json:"base_url"`
	UsageKey   string   `json:"usage_key"`
	MaxContext int      `json:"max_context_tokens"`
	MaxOutput  int      `json:"max_output_tokens"`
	QuotaScope string   `json:"quota_scope"`
}

// Snapshot 是整个配置域的持久化快照。用单一 JSON 文件 + 原子写替代 Python 的
// 16 张 SQLite 表；语义等价且无需 CGO/驱动，Store 接口可替换为 SQL 实现。
type Snapshot struct {
	Version          int                    `json:"version"`
	State            State                  `json:"state"`
	NextID           int64                  `json:"next_id"`
	Platforms        []Platform             `json:"platforms"`
	Models           []Model                `json:"models"`
	SysPlatformKeys  []SysPlatformKey       `json:"sys_platform_keys"`
	SearchConfigs    []SearchProviderConfig `json:"search_provider_configs"`
	UsageSlots       []UsageSlot            `json:"usage_slots"`
	EmbeddingSelects []EmbeddingSelection   `json:"embedding_selections"`
	AgentBindings    []AgentBinding         `json:"agent_bindings"`
	QuotaPolicies    []QuotaPolicy          `json:"quota_policies"`
	UsageLogs        []UsageLog             `json:"usage_logs"`
	MasterKeyHint    string                 `json:"master_key_hint"` // 仅前 4 位指纹，绝不存明文
}

func newSnapshot() Snapshot {
	return Snapshot{
		Version: 1,
		State:   State{UseSysLLMConfig: false, LLMAutoKey: true, BillingEnabled: false},
		NextID:  1,
	}
}

// Entity 是所有带 ID 的配置实体共同满足的约束。
// Go 1.27 泛型方法用在 Manager 上，接口方法保持非泛型（接口不允许类型参数）。
type Entity interface {
	GetID() int64
	SetID(int64)
}

func (p *Platform) GetID() int64       { return p.ID }
func (p *Platform) SetID(id int64)     { p.ID = id }
func (m *Model) GetID() int64          { return m.ID }
func (m *Model) SetID(id int64)        { m.ID = id }
func (u *UsageSlot) GetID() int64      { return u.ID }
func (u *UsageSlot) SetID(id int64)    { u.ID = id }
func (a *AgentBinding) GetID() int64   { return a.ID }
func (a *AgentBinding) SetID(id int64) { a.ID = id }
