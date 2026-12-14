package matchbox

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"lui-for-all/backend/internal/llm"
)

// Manager 是配置域的唯一写入点。所有操作遵循「刷新 → 校验 → 改内存 → 原子持久化」，
// 任何失败都不会留下半写入状态。
type Manager struct {
	mu        sync.RWMutex
	store     Store
	snap      Snapshot
	vault     *llm.KeyVault
	masterKey string
	paths     Paths
	now       func() time.Time
}

// Options 允许把持久化、时钟与密钥来源全部替换，便于测试与未来换 SQL 引擎。
type Options struct {
	Paths     Paths
	Store     Store
	MasterKey string
	Now       func() time.Time
}

// New 构造 Manager；MasterKey 为空时依次尝试进程环境 LLM_KEY 与 home/.env。
func New(o Options) (*Manager, error) {
	p := o.Paths
	if p.Home == "" {
		p = ResolvePaths("")
	}
	st := o.Store
	if st == nil {
		fs, err := NewFileStore(p)
		if err != nil {
			return nil, err
		}
		st = fs
	}
	// 优先级：显式注入 > 配置域 home/.env（GUI/REST 轮换后持久化的值）> 进程环境（首次引导）。
	// 显式注入让测试与嵌入式用法可控；home/.env 保证轮换后重启不会回退到旧的引导值。
	key := o.MasterKey
	if key == "" {
		if fs, ok := st.(*FileStore); ok {
			if text, err := fs.ReadText(filepathBase(p.EnvFile)); err == nil {
				key = readEnvValue(text, "LLM_KEY")
			}
		}
	}
	if key == "" {
		key = os.Getenv("LLM_KEY")
	}
	nowFn := o.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	m := &Manager{store: st, vault: llm.NewKeyVault(key), masterKey: key, paths: p, now: nowFn}
	s, err := st.Load()
	if err != nil {
		return nil, err
	}
	m.snap = s
	return m, nil
}

func filepathBase(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func readEnvValue(text, key string) string {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// Close 释放底层资源。
func (m *Manager) Close() error {
	if c, ok := m.store.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}

// Paths 返回磁盘布局（只读）。
func (m *Manager) Paths() Paths { return m.paths }

// Now 返回当前时间（可注入）。
func (m *Manager) Now() time.Time { return m.now() }

// refresh 在每次操作前感知外部写入（GUI 与 server 共用同一 home 时）。
func (m *Manager) refresh() error {
	s, changed, err := m.store.ReloadIfChanged()
	if err != nil {
		return err
	}
	if changed {
		m.snap = s
	}
	return nil
}

func (m *Manager) persist() error {
	return m.store.Save(m.snap)
}

func (m *Manager) nextID() int64 {
	m.snap.NextID++
	return m.snap.NextID - 1
}

// findPlatformLocked / findModelLocked 是持写锁时的无锁查找，
// 避免对 sync.RWMutex 的不可重入读锁造成自死锁。
func (m *Manager) findPlatformLocked(id int64) (Platform, bool) {
	for _, p := range m.snap.Platforms {
		if p.ID == id {
			return p, true
		}
	}
	return Platform{}, false
}

func (m *Manager) findModelLocked(id int64) (Model, bool) {
	for _, mod := range m.snap.Models {
		if mod.ID == id {
			return mod, true
		}
	}
	return Model{}, false
}

// SnapshotCopy 返回只读快照副本，供 GUI 渲染与 REST 序列化。
func (m *Manager) SnapshotCopy() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneSnapshot(m.snap)
}

// ListOf 是 Go 1.27 泛型方法：以类型安全的方式从当前快照投影任意集合。
// 注意：接口方法不能带类型参数，所以本方法只存在于具体类型 Manager 上。
func (m *Manager) ListOf[T any](project func(Snapshot) []T) []T {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return project(cloneSnapshot(m.snap))
}

// ByID 是第二个泛型方法演示：按 ID 在任意实体切片中查找。
func (m *Manager) ByID[T any](items []T, id int64, idOf func(T) int64) (T, bool) {
	for _, item := range items {
		if idOf(item) == id {
			return item, true
		}
	}
	var zero T
	return zero, false
}

func cloneSnapshot(s Snapshot) Snapshot {
	out := s
	out.Platforms = append([]Platform(nil), s.Platforms...)
	out.Models = append([]Model(nil), s.Models...)
	out.UsageSlots = append([]UsageSlot(nil), s.UsageSlots...)
	out.EmbeddingSelects = append([]EmbeddingSelection(nil), s.EmbeddingSelects...)
	out.AgentBindings = append([]AgentBinding(nil), s.AgentBindings...)
	out.QuotaPolicies = append([]QuotaPolicy(nil), s.QuotaPolicies...)
	out.UsageLogs = append([]UsageLog(nil), s.UsageLogs...)
	return out
}

// ---------------------------------------------------------------- 主密钥

// MasterKeyStatus 与 /llm-key-status 的语义一致。
func (m *Manager) MasterKeyStatus() map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return map[string]any{
		"has_active_key": m.masterKey != "",
		"key_hint":       m.vault.MasterKeyHint(),
		"key_length":     len(m.masterKey),
		"stored_hint":    m.snap.MasterKeyHint,
	}
}

// RotationReport 是主密钥轮换的统计，对应 Python 版四类迁移动作。
type RotationReport struct {
	RotatedWithOldKey    int `json:"rotated_with_old_key"`
	EncryptedPlaintext   int `json:"encrypted_plaintext"`
	ClearedUnrecoverable int `json:"cleared_unrecoverable"`
	NormalizedExisting   int `json:"normalized_existing"`
	KeyFileEntries       int `json:"key_file_entries"`
}

// SetMasterKey 设置/轮换主密钥。newKey 为空表示清除；oldKey 用于解密历史密文。
// allowClear 为 true 时，无法解密的历史密文会被清空（原版 GUI 的「确认清除历史密钥」）。
func (m *Manager) SetMasterKey(newKey, oldKey string, allowClear bool) (RotationReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return RotationReport{}, err
	}
	var report RotationReport
	oldVault := m.vault
	if oldKey != "" {
		oldVault = llm.NewKeyVault(oldKey)
	}
	newVault := llm.NewKeyVault(newKey)

	for i := range m.snap.Platforms {
		p := &m.snap.Platforms[i]
		if p.APIKey == "" {
			continue
		}
		res := oldVault.ResolveSecret(p.APIKey)
		switch res.Status {
		case llm.SecretSuccess, llm.SecretPlain, llm.SecretEnvRef:
			enc, err := newVault.EncryptLegacy(res.Value)
			if err != nil {
				return report, err
			}
			p.APIKey = enc
			if res.Status == llm.SecretPlain {
				report.EncryptedPlaintext++
			} else {
				report.RotatedWithOldKey++
			}
		case llm.SecretFailed, llm.SecretMissingKey:
			if !allowClear {
				return report, fmt.Errorf("%w: 平台 %q 的历史密钥无法用当前或旧主密钥解密；请提供旧主密钥或确认清除", ErrMasterKeyMismatch, p.Name)
			}
			p.APIKey = ""
			report.ClearedUnrecoverable++
		default:
			report.NormalizedExisting++
		}
		p.UpdatedAt = m.now()
	}
	if newKey == "" {
		m.masterKey, m.vault = "", llm.NewKeyVault("")
		m.snap.MasterKeyHint = ""
	} else {
		m.masterKey, m.vault = newKey, newVault
		m.snap.MasterKeyHint = newVault.MasterKeyHint()
	}
	if fs, ok := m.store.(*FileStore); ok {
		text, err := fs.ReadText(filepathBase(m.paths.EnvFile))
		if err != nil {
			return report, err
		}
		lines := make([]string, 0)
		for line := range strings.Lines(text) {
			line = strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(strings.TrimSpace(line), "LLM_KEY=") {
				continue
			}
			if strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
		}
		if newKey != "" {
			lines = append(lines, "LLM_KEY="+newKey)
		}
		if err := fs.WriteText(filepathBase(m.paths.EnvFile), strings.Join(lines, "\n")+"\n", 0o600); err != nil {
			return report, err
		}
	}
	if err := m.persist(); err != nil {
		return report, err
	}
	return report, nil
}

// ---------------------------------------------------------------- URL

// NormalizeBaseURL 复刻 utils.normalize_base_url：剥离常见端点后缀、
// 无版本段时补 /v1、校验 scheme 与 host（Go 1.26 的 net/url 更严格）。
func NormalizeBaseURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ErrInvalidURL
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("%w: 仅支持 http/https", ErrInvalidURL)
	}
	if u.Host == "" {
		return "", fmt.Errorf("%w: 缺少主机", ErrInvalidURL)
	}
	path := strings.TrimRight(u.Path, "/")
	for _, suffix := range []string{"/chat/completions", "/completions", "/embeddings", "/models", "/responses"} {
		path = strings.TrimSuffix(path, suffix)
	}
	path = strings.TrimRight(path, "/")
	if !hasVersionSegment(path) {
		path += "/v1"
	}
	u.Path = path
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimRight(u.String(), "/"), nil
}

// hasVersionSegment 识别 v1 / v2 / v1beta / v1.0 等版本段；
// Google 的 /v1beta/openai 也属此类，不能再补 /v1。
func hasVersionSegment(path string) bool {
	for seg := range strings.SplitSeq(strings.Trim(path, "/"), "/") {
		if len(seg) >= 2 && seg[0] == 'v' && seg[1] >= '0' && seg[1] <= '9' {
			return true
		}
	}
	return false
}

// NormalizeRechargeURL 校验充值链接（≤512 字符、http(s)）。
func NormalizeRechargeURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > 512 {
		return "", fmt.Errorf("%w: 超过 512 字符", ErrInvalidURL)
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", ErrInvalidURL
	}
	return s, nil
}

// ---------------------------------------------------------------- 平台

// PlatformView 是 GUI/REST 使用的平台只读视图（含模型数与 Key 状态，绝不含明文）。
type PlatformView struct {
	Platform
	ModelCount  int    `json:"model_count"`
	HasAPIKey   bool   `json:"has_api_key"`
	KeyState    string `json:"key_state"`
	IsDefault   bool   `json:"is_default"`
	ProbeStatus string `json:"probe_status"`
}

// Platforms 返回系统平台列表；includeModels 时附带模型数。
func (m *Manager) Platforms(includeDisabled, includeModels bool) []PlatformView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]PlatformView, 0, len(m.snap.Platforms))
	minOrder := 0
	for _, p := range m.snap.Platforms {
		if !p.Disabled && p.SortOrder < minOrder {
			minOrder = p.SortOrder
		}
	}
	for _, p := range m.snap.Platforms {
		if p.Disabled && !includeDisabled {
			continue
		}
		v := PlatformView{Platform: p, HasAPIKey: p.APIKey != "", KeyState: "empty"}
		if p.APIKey != "" {
			switch m.vault.ResolveSecret(p.APIKey).Status {
			case llm.SecretSuccess, llm.SecretPlain, llm.SecretEnvRef:
				v.KeyState = "ready"
			default:
				v.KeyState = "unreadable"
			}
		}
		if includeModels {
			for _, mod := range m.snap.Models {
				if mod.PlatformID == p.ID && !mod.Disabled {
					v.ModelCount++
				}
			}
		}
		v.IsDefault = p.SortOrder == 0
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// GetPlatform 按 ID 取平台。
func (m *Manager) GetPlatform(id int64) (Platform, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, p := range m.snap.Platforms {
		if p.ID == id {
			return p, nil
		}
	}
	return Platform{}, ErrNotFound
}

// DecryptedPlatformKey 严格解密平台 Key；主密钥缺失或不匹配时返回 false，
// 与 GUI 的 _decrypt_api_key_strict 一致（此时 Key 输入框显示为空）。
func (m *Manager) DecryptedPlatformKey(id int64) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, p := range m.snap.Platforms {
		if p.ID != id {
			continue
		}
		res := m.vault.ResolveSecret(p.APIKey)
		return res.Value, res.Status == llm.SecretSuccess || res.Status == llm.SecretPlain || res.Status == llm.SecretEnvRef
	}
	return "", false
}

// AddPlatform 新增系统平台；名称与 base_url 必须唯一。
func (m *Manager) AddPlatform(name, baseURL, apiKey string) (Platform, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return Platform{}, err
	}
	normalized, err := NormalizeBaseURL(baseURL)
	if err != nil {
		return Platform{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return Platform{}, fmt.Errorf("平台名称不能为空")
	}
	for _, p := range m.snap.Platforms {
		if p.Disabled {
			continue
		}
		if strings.EqualFold(p.Name, name) {
			return Platform{}, fmt.Errorf("%w: 平台名称 %q 已存在", ErrDuplicate, name)
		}
		if strings.EqualFold(p.BaseURL, normalized) {
			return Platform{}, fmt.Errorf("%w: base_url %q 已存在", ErrDuplicate, normalized)
		}
	}
	p := Platform{
		ID: m.nextID(), Name: name, UserID: SystemUserID, BaseURL: normalized,
		IsSys: true, SortOrder: len(m.snap.Platforms),
		CreatedAt: m.now(), UpdatedAt: m.now(),
	}
	if apiKey != "" {
		enc, err := m.vault.EncryptLegacy(apiKey)
		if err != nil {
			return Platform{}, err
		}
		p.APIKey = enc
	}
	m.snap.Platforms = append(m.snap.Platforms, p)
	return p, m.persist()
}

// PlatformPatch 是可空字段更新（nil 表示不改）。
type PlatformPatch struct {
	Name        *string `json:"name"`
	BaseURL     *string `json:"base_url"`
	RechargeURL *string `json:"recharge_url"`
	SortOrder   *int    `json:"sort_order"`
}

// UpdatePlatform 更新平台字段，写前做唯一性与 URL 校验。
func (m *Manager) UpdatePlatform(id int64, patch PlatformPatch) (Platform, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return Platform{}, err
	}
	idx := -1
	for i := range m.snap.Platforms {
		if m.snap.Platforms[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return Platform{}, ErrNotFound
	}
	p := &m.snap.Platforms[idx]
	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if name == "" {
			return Platform{}, fmt.Errorf("平台名称不能为空")
		}
		for _, other := range m.snap.Platforms {
			if other.ID != id && !other.Disabled && strings.EqualFold(other.Name, name) {
				return Platform{}, fmt.Errorf("%w: 平台名称 %q 已存在", ErrDuplicate, name)
			}
		}
		p.Name = name
	}
	if patch.BaseURL != nil {
		u, err := NormalizeBaseURL(*patch.BaseURL)
		if err != nil {
			return Platform{}, err
		}
		for _, other := range m.snap.Platforms {
			if other.ID != id && !other.Disabled && strings.EqualFold(other.BaseURL, u) {
				return Platform{}, fmt.Errorf("%w: base_url %q 已存在", ErrDuplicate, u)
			}
		}
		p.BaseURL = u
	}
	if patch.RechargeURL != nil {
		u, err := NormalizeRechargeURL(*patch.RechargeURL)
		if err != nil {
			return Platform{}, err
		}
		p.RechargeURL = u
	}
	if patch.SortOrder != nil {
		p.SortOrder = *patch.SortOrder
	}
	p.UpdatedAt = m.now()
	return *p, m.persist()
}

// RenamePlatform 是 UpdatePlatform 的名称快捷方式。
func (m *Manager) RenamePlatform(id int64, name string) (Platform, error) {
	return m.UpdatePlatform(id, PlatformPatch{Name: new(name)})
}

// DisablePlatform 软禁用（与 Python 版 disable=1 一致）。
func (m *Manager) DisablePlatform(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	for i := range m.snap.Platforms {
		if m.snap.Platforms[i].ID == id {
			m.snap.Platforms[i].Disabled = true
			m.snap.Platforms[i].UpdatedAt = m.now()
			return m.persist()
		}
	}
	return ErrNotFound
}

// SetDefaultPlatform 把目标平台排到 sort_order=0，其余顺延。
func (m *Manager) SetDefaultPlatform(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	found := false
	for i := range m.snap.Platforms {
		if m.snap.Platforms[i].ID == id && !m.snap.Platforms[i].Disabled {
			m.snap.Platforms[i].SortOrder = 0
			found = true
		} else {
			m.snap.Platforms[i].SortOrder++
		}
	}
	if !found {
		return ErrNotFound
	}
	return m.persist()
}

// SetPlatformAPIKey 加密保存 API Key（空值表示清除）。
func (m *Manager) SetPlatformAPIKey(id int64, plain string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	for i := range m.snap.Platforms {
		if m.snap.Platforms[i].ID != id {
			continue
		}
		if plain == "" {
			m.snap.Platforms[i].APIKey = ""
		} else {
			if m.masterKey == "" {
				return ErrMasterKeyMissing
			}
			enc, err := m.vault.EncryptLegacy(plain)
			if err != nil {
				return err
			}
			m.snap.Platforms[i].APIKey = enc
		}
		m.snap.Platforms[i].UpdatedAt = m.now()
		return m.persist()
	}
	return ErrNotFound
}

// ---------------------------------------------------------------- 模型

// Models 返回平台模型（默认过滤软禁用）。
func (m *Manager) Models(platformID int64, includeDisabled bool) []Model {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Model, 0)
	for _, mod := range m.snap.Models {
		if mod.PlatformID != platformID || (mod.Disabled && !includeDisabled) {
			continue
		}
		out = append(out, mod)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// FindModel 按 ID 取模型。
func (m *Manager) FindModel(id int64) (Model, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, mod := range m.snap.Models {
		if mod.ID == id {
			return mod, true
		}
	}
	return Model{}, false
}

// AddModel 新增模型；同平台同显示名时若 allowOverwrite 为 true 则覆盖。
func (m *Manager) AddModel(platformID int64, in Model, allowOverwrite bool) (Model, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return Model{}, err
	}
	if _, ok := m.findPlatformLocked(platformID); !ok {
		return Model{}, ErrNotFound
	}
	if strings.TrimSpace(in.ModelName) == "" {
		return Model{}, fmt.Errorf("model_name 不能为空")
	}
	if in.MaxContextTokens <= 0 {
		in.MaxContextTokens = DefaultMaxContextTokens
	}
	if in.MaxOutputTokens <= 0 {
		in.MaxOutputTokens = DefaultMaxOutputTokens
	}
	in.InputModalities = normalizeModalities(in.InputModalities)
	in.OutputModalities = normalizeModalities(in.OutputModalities)
	if in.IsEmbedding {
		in.OutputModalities = []string{string(ModalityEmbedding)}
	}
	if in.ExtraBody == "" {
		in.ExtraBody = "{}"
	}
	display := in.EffectiveDisplayName()
	for i := range m.snap.Models {
		existing := &m.snap.Models[i]
		if existing.PlatformID != platformID || existing.Disabled || existing.EffectiveDisplayName() != display {
			continue
		}
		if !allowOverwrite {
			return Model{}, fmt.Errorf("%w: 显示名 %q 已存在", ErrDuplicate, display)
		}
		in.ID, in.SortOrder, in.CreatedAt = existing.ID, existing.SortOrder, existing.CreatedAt
		in.PlatformID, in.UpdatedAt = platformID, m.now()
		*existing = in
		return in, m.persist()
	}
	in.ID = m.nextID()
	in.PlatformID = platformID
	in.SortOrder = 0
	for _, existing := range m.snap.Models {
		if existing.PlatformID == platformID && existing.SortOrder >= in.SortOrder {
			in.SortOrder = existing.SortOrder + 1
		}
	}
	in.CreatedAt, in.UpdatedAt = m.now(), m.now()
	m.snap.Models = append(m.snap.Models, in)
	return in, m.persist()
}

// UpdateModel 更新模型；ID / PlatformID / ModelName 保持不可变（与 GUI 编辑对话框一致）。
func (m *Manager) UpdateModel(id int64, in Model) (Model, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return Model{}, err
	}
	for i := range m.snap.Models {
		cur := &m.snap.Models[i]
		if cur.ID != id {
			continue
		}
		in.ID, in.PlatformID = cur.ID, cur.PlatformID
		in.ModelName, in.CreatedAt = cur.ModelName, cur.CreatedAt
		in.SortOrder, in.Disabled = cur.SortOrder, cur.Disabled
		if in.MaxContextTokens <= 0 {
			in.MaxContextTokens = DefaultMaxContextTokens
		}
		if in.MaxOutputTokens <= 0 {
			in.MaxOutputTokens = DefaultMaxOutputTokens
		}
		in.InputModalities = normalizeModalities(in.InputModalities)
		in.OutputModalities = normalizeModalities(in.OutputModalities)
		if in.IsEmbedding {
			in.OutputModalities = []string{string(ModalityEmbedding)}
		}
		in.UpdatedAt = m.now()
		*cur = in
		return in, m.persist()
	}
	return Model{}, ErrNotFound
}

// DisableModel 软禁用模型。
func (m *Manager) DisableModel(id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	for i := range m.snap.Models {
		if m.snap.Models[i].ID == id {
			m.snap.Models[i].Disabled = true
			m.snap.Models[i].UpdatedAt = m.now()
			return m.persist()
		}
	}
	return ErrNotFound
}

// ReorderModels 按给定 ID 顺序重排（对应 GUI 拖拽排序）。
func (m *Manager) ReorderModels(platformID int64, ids []int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	order := make(map[int64]int, len(ids))
	for i, id := range ids {
		order[id] = i
	}
	// 给定 ID 依次占据前 N 位，同平台其余模型顺延，
	// 保证拖拽结果真正反映在列表首位（而不是与既有 SortOrder 冲突）。
	next := len(ids)
	for i := range m.snap.Models {
		mod := &m.snap.Models[i]
		if mod.PlatformID != platformID {
			continue
		}
		if pos, ok := order[mod.ID]; ok {
			mod.SortOrder = pos
		} else {
			mod.SortOrder = next
			next++
		}
		mod.UpdatedAt = m.now()
	}
	return m.persist()
}

// SyncModels 探测结果增量同步：已存在则更新 token 上限，不存在则创建。
func (m *Manager) SyncModels(platformID int64, seeds []ModelSeed) ([]Model, error) {
	out := make([]Model, 0, len(seeds))
	for _, seed := range seeds {
		mod, err := m.AddModel(platformID, seed.Model, true)
		if err != nil {
			return nil, err
		}
		out = append(out, mod)
	}
	return out, nil
}

// ---------------------------------------------------------------- 用途 / 绑定 / Embedding

// UsageSlots 返回用户用途槽位（系统用户缺省包含 main / reason）。
func (m *Manager) UsageSlots(userID string) []UsageSlot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]UsageSlot, 0)
	for _, u := range m.snap.UsageSlots {
		if u.UserID == userID {
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UsageKey < out[j].UsageKey })
	return out
}

// CreateUsageSlot 新建用途槽位。
func (m *Manager) CreateUsageSlot(userID, key, label string) (UsageSlot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return UsageSlot{}, err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return UsageSlot{}, fmt.Errorf("用途标识不能为空")
	}
	for _, u := range m.snap.UsageSlots {
		if u.UserID == userID && u.UsageKey == key {
			return UsageSlot{}, fmt.Errorf("%w: 用途 %q 已存在", ErrDuplicate, key)
		}
	}
	if label == "" {
		label = key
	}
	slot := UsageSlot{ID: m.nextID(), UserID: userID, UsageKey: key, UsageLabel: label, CreatedAt: m.now(), UpdatedAt: m.now()}
	m.snap.UsageSlots = append(m.snap.UsageSlots, slot)
	return slot, m.persist()
}

// RenameUsageSlot 修改用途显示名。
func (m *Manager) RenameUsageSlot(userID, key, label string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	for i := range m.snap.UsageSlots {
		u := &m.snap.UsageSlots[i]
		if u.UserID == userID && u.UsageKey == key {
			u.UsageLabel, u.UpdatedAt = label, m.now()
			return m.persist()
		}
	}
	return ErrNotFound
}

// DeleteUsageSlot 删除用途槽位。
func (m *Manager) DeleteUsageSlot(userID, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	out := m.snap.UsageSlots[:0]
	found := false
	for _, u := range m.snap.UsageSlots {
		if u.UserID == userID && u.UsageKey == key {
			found = true
			continue
		}
		out = append(out, u)
	}
	if !found {
		return ErrNotFound
	}
	m.snap.UsageSlots = out
	return m.persist()
}

// SaveSelection 绑定用途到平台/模型（不存在则创建槽位）。
func (m *Manager) SaveSelection(userID, key, label string, platformID, modelID int64) (UsageSlot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return UsageSlot{}, err
	}
	if _, ok := m.findPlatformLocked(platformID); !ok {
		return UsageSlot{}, ErrNotFound
	}
	if _, ok := m.findModelLocked(modelID); !ok {
		return UsageSlot{}, ErrNotFound
	}
	for i := range m.snap.UsageSlots {
		u := &m.snap.UsageSlots[i]
		if u.UserID == userID && u.UsageKey == key {
			u.PlatformID, u.ModelID, u.UpdatedAt = platformID, modelID, m.now()
			if label != "" {
				u.UsageLabel = label
			}
			return *u, m.persist()
		}
	}
	slot := UsageSlot{ID: m.nextID(), UserID: userID, UsageKey: key, UsageLabel: label,
		PlatformID: platformID, ModelID: modelID, CreatedAt: m.now(), UpdatedAt: m.now()}
	if slot.UsageLabel == "" {
		slot.UsageLabel = key
	}
	m.snap.UsageSlots = append(m.snap.UsageSlots, slot)
	return slot, m.persist()
}

// AgentBindings 返回 Agent 绑定列表。
func (m *Manager) AgentBindings(userID string) []AgentBinding {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AgentBinding, 0)
	for _, b := range m.snap.AgentBindings {
		if b.UserID == userID {
			out = append(out, b)
		}
	}
	return out
}

// SaveAgentBinding 新增/更新 Agent 绑定。
func (m *Manager) SaveAgentBinding(b AgentBinding) (AgentBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return AgentBinding{}, err
	}
	if b.TargetType == "" {
		b.TargetType = "usage"
	}
	for i := range m.snap.AgentBindings {
		cur := &m.snap.AgentBindings[i]
		if cur.UserID == b.UserID && cur.AgentName == b.AgentName {
			b.ID, b.UpdatedAt = cur.ID, m.now()
			*cur = b
			return b, m.persist()
		}
	}
	b.ID, b.UpdatedAt = m.nextID(), m.now()
	m.snap.AgentBindings = append(m.snap.AgentBindings, b)
	return b, m.persist()
}

// DeleteAgentBinding 删除 Agent 绑定。
func (m *Manager) DeleteAgentBinding(userID, agent string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	out := m.snap.AgentBindings[:0]
	found := false
	for _, b := range m.snap.AgentBindings {
		if b.UserID == userID && b.AgentName == agent {
			found = true
			continue
		}
		out = append(out, b)
	}
	if !found {
		return ErrNotFound
	}
	m.snap.AgentBindings = out
	return m.persist()
}

// SaveEmbeddingSelection 保存用户 Embedding 选择。
func (m *Manager) SaveEmbeddingSelection(userID string, platformID, modelID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	if mod, ok := m.findModelLocked(modelID); !ok || !mod.IsEmbeddingModel() {
		return ErrEmbedding
	}
	for i := range m.snap.EmbeddingSelects {
		s := &m.snap.EmbeddingSelects[i]
		if s.UserID == userID {
			s.PlatformID, s.ModelID, s.UpdatedAt = platformID, modelID, m.now()
			return m.persist()
		}
	}
	m.snap.EmbeddingSelects = append(m.snap.EmbeddingSelects, EmbeddingSelection{
		UserID: userID, PlatformID: platformID, ModelID: modelID, UpdatedAt: m.now(),
	})
	return m.persist()
}

// EmbeddingDetail 返回用户 Embedding 选择。
func (m *Manager) EmbeddingDetail(userID string) (EmbeddingSelection, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.snap.EmbeddingSelects {
		if s.UserID == userID {
			return s, true
		}
	}
	return EmbeddingSelection{}, false
}

// ---------------------------------------------------------------- Resolve

// Resolve 把 (userID, usageKey) 解析成可直接调用 LLM 的配置。
// 优先级：显式指定 platform/model > Agent 绑定 > 用途槽位 > 默认槽位 > 首个可用模型。
// API Key 只在此处解密为明文，绝不进入日志或 JSON 序列化。
func (m *Manager) Resolve(userID, usageKey string, platformID, modelID int64) (ResolvedModel, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if usageKey == "" {
		usageKey = DefaultUsageKey
	}
	if userID == "" {
		userID = SystemUserID
	}
	var chosenP *Platform
	var chosenM *Model
	if platformID > 0 && modelID > 0 {
		for i := range m.snap.Platforms {
			if m.snap.Platforms[i].ID == platformID && !m.snap.Platforms[i].Disabled {
				chosenP = &m.snap.Platforms[i]
			}
		}
		for i := range m.snap.Models {
			if m.snap.Models[i].ID == modelID && !m.snap.Models[i].Disabled {
				chosenM = &m.snap.Models[i]
			}
		}
		if chosenP == nil || chosenM == nil {
			return ResolvedModel{}, ErrNotFound
		}
	} else {
		for _, b := range m.snap.AgentBindings {
			if b.UserID == userID && b.TargetType == "direct" && b.UsageKey == usageKey {
				for i := range m.snap.Platforms {
					if m.snap.Platforms[i].ID == b.PlatformID {
						chosenP = &m.snap.Platforms[i]
					}
				}
				for i := range m.snap.Models {
					if m.snap.Models[i].ID == b.ModelID {
						chosenM = &m.snap.Models[i]
					}
				}
			}
		}
		if chosenP == nil {
			for _, u := range m.snap.UsageSlots {
				if u.UserID == userID && u.UsageKey == usageKey {
					for i := range m.snap.Platforms {
						if m.snap.Platforms[i].ID == u.PlatformID && !m.snap.Platforms[i].Disabled {
							chosenP = &m.snap.Platforms[i]
						}
					}
					for i := range m.snap.Models {
						if m.snap.Models[i].ID == u.ModelID && !m.snap.Models[i].Disabled {
							chosenM = &m.snap.Models[i]
						}
					}
					break
				}
			}
		}
		if chosenP == nil {
			for i := range m.snap.Platforms {
				if !m.snap.Platforms[i].Disabled {
					chosenP = &m.snap.Platforms[i]
					break
				}
			}
			if chosenP != nil {
				for i := range m.snap.Models {
					if m.snap.Models[i].PlatformID == chosenP.ID && !m.snap.Models[i].Disabled && m.snap.Models[i].IsChatModel() {
						chosenM = &m.snap.Models[i]
						break
					}
				}
			}
		}
	}
	if chosenP == nil || chosenM == nil {
		return ResolvedModel{}, fmt.Errorf("没有可用于用途 %q 的模型配置", usageKey)
	}
	if chosenM.IsEmbeddingModel() {
		return ResolvedModel{}, ErrEmbedding
	}
	res := m.vault.ResolveSecret(chosenP.APIKey)
	if res.Status == llm.SecretFailed || res.Status == llm.SecretMissingKey {
		return ResolvedModel{}, fmt.Errorf("%w: 平台 %q 的 API Key：%s", ErrDecrypt, chosenP.Name, res.Detail)
	}
	return ResolvedModel{
		Platform:   *chosenP,
		Model:      *chosenM,
		APIKey:     res.Value,
		BaseURL:    chosenP.BaseURL,
		UsageKey:   usageKey,
		MaxContext: chosenM.MaxContextTokens,
		MaxOutput:  chosenM.MaxOutputTokens,
		QuotaScope: quotaScopeOf(userID, chosenP.IsSys),
	}, nil
}

func quotaScopeOf(userID string, isSys bool) string {
	if isSys && userID == SystemUserID {
		return "sys_paid"
	}
	return "self_paid"
}

// ---------------------------------------------------------------- 状态 / YAML / 种子

// State 返回运行期状态。
func (m *Manager) State() State {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snap.State
}

// SetState 更新运行期状态并落盘。
func (m *Manager) SetState(s State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	m.snap.State = s
	return m.persist()
}

// InitializeDefaults 首次启动时从内置模板或现有 matchbox_cfg.yaml 播种平台/模型/默认用途。
// 已存在平台不会被覆盖，保证幂等（对应 Python 版 initialize_defaults）。
func (m *Manager) InitializeDefaults() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	cfg := DefaultSeedYAML()
	if fs, ok := m.store.(*FileStore); ok {
		if text, err := fs.ReadText(filepathBase(m.paths.CfgYAML)); err == nil && strings.TrimSpace(text) != "" {
			cfg = text
		} else if err == nil {
			_ = fs.WriteText(filepathBase(m.paths.CfgYAML), cfg, 0o600)
		}
		if text, err := fs.ReadText(filepathBase(m.paths.KeyYAML)); err == nil && strings.TrimSpace(text) != "" {
			keys, err := ParseKeyYAML(text)
			if err == nil {
				for base, k := range keys {
					for i := range m.snap.Platforms {
						if strings.EqualFold(m.snap.Platforms[i].BaseURL, base) && m.snap.Platforms[i].APIKey == "" {
							m.snap.Platforms[i].APIKey = k
						}
					}
				}
			}
		}
	}
	seeds, err := ParseConfigYAML(cfg)
	if err != nil {
		return err
	}
	return m.applySeedsLocked(seeds, false)
}

// applySeedsLocked 把 YAML 种子合并进快照；reset=true 时以 YAML 为准禁用不再存在的条目。
func (m *Manager) applySeedsLocked(seeds []ConfigSeed, reset bool) error {
	seenPlatform := make(map[string]bool, len(seeds))
	for _, seed := range seeds {
		normalized, err := NormalizeBaseURL(seed.BaseURL)
		if err != nil {
			continue
		}
		seenPlatform[normalized] = true
		var p *Platform
		for i := range m.snap.Platforms {
			if strings.EqualFold(m.snap.Platforms[i].BaseURL, normalized) {
				p = &m.snap.Platforms[i]
				break
			}
		}
		if p == nil {
			m.snap.Platforms = append(m.snap.Platforms, Platform{
				ID: m.nextID(), Name: seed.Name, UserID: SystemUserID, BaseURL: normalized,
				RechargeURL: seed.RechargeURL, IsSys: true,
				SortOrder: len(m.snap.Platforms), CreatedAt: m.now(), UpdatedAt: m.now(),
			})
			p = &m.snap.Platforms[len(m.snap.Platforms)-1]
		} else {
			p.Name, p.RechargeURL, p.Disabled, p.UpdatedAt = seed.Name, seed.RechargeURL, false, m.now()
		}
		seenModel := make(map[string]bool, len(seed.Models))
		for _, ms := range seed.Models {
			seenModel[ms.Model.EffectiveDisplayName()] = true
			found := false
			for i := range m.snap.Models {
				mod := &m.snap.Models[i]
				if mod.PlatformID == p.ID && mod.EffectiveDisplayName() == ms.Model.EffectiveDisplayName() {
					ms.Model.ID, ms.Model.PlatformID = mod.ID, p.ID
					ms.Model.CreatedAt, ms.Model.SortOrder, ms.Model.Disabled = mod.CreatedAt, mod.SortOrder, false
					ms.Model.UpdatedAt = m.now()
					*mod = ms.Model
					found = true
					break
				}
			}
			if !found {
				mod := ms.Model
				mod.ID, mod.PlatformID = m.nextID(), p.ID
				mod.SortOrder, mod.CreatedAt, mod.UpdatedAt = len(m.snap.Models), m.now(), m.now()
				mod.InputModalities = normalizeModalities(mod.InputModalities)
				mod.OutputModalities = normalizeModalities(mod.OutputModalities)
				m.snap.Models = append(m.snap.Models, mod)
			}
		}
		if reset {
			for i := range m.snap.Models {
				if m.snap.Models[i].PlatformID == p.ID && !seenModel[m.snap.Models[i].EffectiveDisplayName()] {
					m.snap.Models[i].Disabled = true
				}
			}
		}
	}
	if reset {
		for i := range m.snap.Platforms {
			if m.snap.Platforms[i].IsSys && !seenPlatform[m.snap.Platforms[i].BaseURL] {
				m.snap.Platforms[i].Disabled = true
			}
		}
	}
	// 默认用途槽位（main / reason），与 Python 版 BUILTIN_USAGE_SLOTS 一致。
	for key, label := range map[string]string{DefaultUsageKey: "主模型", DirectorUsageKey: "建图推理"} {
		exists := false
		for _, u := range m.snap.UsageSlots {
			if u.UserID == SystemUserID && u.UsageKey == key {
				exists = true
				break
			}
		}
		if !exists {
			m.snap.UsageSlots = append(m.snap.UsageSlots, UsageSlot{
				ID: m.nextID(), UserID: SystemUserID, UsageKey: key, UsageLabel: label,
				CreatedAt: m.now(), UpdatedAt: m.now(),
			})
		}
	}
	m.snap.MasterKeyHint = m.vault.MasterKeyHint()
	return m.persist()
}

// ReloadFromYAML 用磁盘 YAML 覆盖系统平台（保留用户 API Key），对应「从配置文件重置」。
func (m *Manager) ReloadFromYAML() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	fs, ok := m.store.(*FileStore)
	if !ok {
		return errors.New("当前存储不支持 YAML 文件读取")
	}
	text, err := fs.ReadText(filepathBase(m.paths.CfgYAML))
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		text = DefaultSeedYAML()
	}
	seeds, err := ParseConfigYAML(text)
	if err != nil {
		return err
	}
	return m.applySeedsLocked(seeds, true)
}

// ImportFromYAML 用上传的 cfg/key 内容做增量同步（对应 admin_import_from_yaml）。
func (m *Manager) ImportFromYAML(cfgText, keyText string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	if strings.TrimSpace(cfgText) != "" {
		seeds, err := ParseConfigYAML(cfgText)
		if err != nil {
			return err
		}
		if err := m.applySeedsLocked(seeds, false); err != nil {
			return err
		}
	}
	if strings.TrimSpace(keyText) != "" {
		keys, err := ParseKeyYAML(keyText)
		if err != nil {
			return err
		}
		for base, k := range keys {
			for i := range m.snap.Platforms {
				if strings.EqualFold(m.snap.Platforms[i].BaseURL, base) {
					m.snap.Platforms[i].APIKey = k
				}
			}
		}
	}
	return m.persist()
}

// BuildExportData 返回可下载的 matchbox_cfg.yaml 内容。
func (m *Manager) BuildExportData() string {
	return ExportConfigYAML(m.SnapshotCopy())
}

// BuildKeyExportData 返回可下载的 matchbox_key.yaml 内容。
func (m *Manager) BuildKeyExportData() string {
	return ExportKeyYAML(m.SnapshotCopy())
}

// ExportToYAML 把快照写回两个 YAML 文件（对应「导出到配置文件」）。
func (m *Manager) ExportToYAML() error {
	fs, ok := m.store.(*FileStore)
	if !ok {
		return errors.New("当前存储不支持 YAML 文件写入")
	}
	snap := m.SnapshotCopy()
	if err := fs.WriteText(filepathBase(m.paths.CfgYAML), ExportConfigYAML(snap), 0o600); err != nil {
		return err
	}
	return fs.WriteText(filepathBase(m.paths.KeyYAML), ExportKeyYAML(snap), 0o600)
}

// SaveStateFile 同步写出 matchbox_state.json，保持与 Python 版磁盘布局一致。
func (m *Manager) SaveStateFile() error {
	fs, ok := m.store.(*FileStore)
	if !ok {
		return nil
	}
	s := m.State()
	return fs.WriteText(filepathBase(m.paths.StateFile),
		fmt.Sprintf(`{"use_sys_llm_config": %t, "llm_auto_key": %t, "billing_enabled": %t}`,
			s.UseSysLLMConfig, s.LLMAutoKey, s.BillingEnabled), 0o600)
}
