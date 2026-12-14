package matchbox

import (
	"fmt"
	"sort"
	"time"
)

// UserUsageRow 是 GUI「用户调用总览」的一行（8 列），与 Python 版 Treeview 一致。
type UserUsageRow struct {
	UserID           string `json:"user_id"`
	Requests         int64  `json:"requests"`
	TotalTokens      int64  `json:"total_tokens"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	SysPaidTokens    int64  `json:"sys_paid_tokens"`
	SelfPaidTokens   int64  `json:"self_paid_tokens"`
	Errors           int64  `json:"errors"`
}

// ModelUsageRow 是「用户详情」按模型聚合的一行（8 列）。
type ModelUsageRow struct {
	Platform         string `json:"platform"`
	Model            string `json:"model"`
	Requests         int64  `json:"requests"`
	TotalTokens      int64  `json:"total_tokens"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	Success          int64  `json:"success"`
	Errors           int64  `json:"errors"`
}

// TimelinePoint 是按时间桶聚合的用量点。
type TimelinePoint struct {
	Bucket   string `json:"bucket"`
	Tokens   int64  `json:"tokens"`
	Requests int64  `json:"requests"`
	Errors   int64  `json:"errors"`
}

// RecordUsage 追加一条用量日志。真实上游 usage 优先，缺失时由调用方估算，
// UsageSource 标记来源（upstream | mixed | estimated）。
func (m *Manager) RecordUsage(e UsageLog) (UsageLog, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return UsageLog{}, err
	}
	if e.TotalTokens == 0 {
		e.TotalTokens = e.PromptTokens + e.CompletionTokens
	}
	if e.UsageSource == "" {
		e.UsageSource = "estimated"
	}
	if e.QuotaScope == "" {
		e.QuotaScope = "self_paid"
	}
	if e.UserID == "" {
		e.UserID = SystemUserID
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = m.now()
	}
	e.ID = m.nextID()
	m.snap.UsageLogs = append(m.snap.UsageLogs, e)
	return e, m.persist()
}

// UsageLogs 返回用户的用量日志副本（按时间倒序，可分页）。
func (m *Manager) UsageLogs(userID string, limit, offset int) []UsageLog {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]UsageLog, 0)
	for _, e := range m.snap.UsageLogs {
		if userID == "" || e.UserID == userID {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if offset > len(out) {
		return nil
	}
	out = out[offset:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// UsageStats 汇总一个时间区间内的用量；零值 since/until 表示不限。
func (m *Manager) UsageStats(userID string, since, until time.Time) Totals {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var t Totals
	for _, e := range m.snap.UsageLogs {
		if userID != "" && e.UserID != userID {
			continue
		}
		if !since.IsZero() && e.CreatedAt.Before(since) {
			continue
		}
		if !until.IsZero() && e.CreatedAt.After(until) {
			continue
		}
		t.Requests++
		t.Tokens += e.TotalTokens
		if !e.Success {
			t.Errors++
		}
	}
	return t
}

// UsageLast24h / Week / Month / Total 对应 usage_services 的便捷方法。
func (m *Manager) UsageLast24h(userID string) Totals {
	return m.UsageStats(userID, m.now().Add(-24*time.Hour), time.Time{})
}
func (m *Manager) UsageLastWeek(userID string) Totals {
	return m.UsageStats(userID, m.now().Add(-7*24*time.Hour), time.Time{})
}
func (m *Manager) UsageLastMonth(userID string) Totals {
	return m.UsageStats(userID, m.now().Add(-30*24*time.Hour), time.Time{})
}
func (m *Manager) UsageTotal(userID string) Totals {
	return m.UsageStats(userID, time.Time{}, time.Time{})
}

// UsersUsageOverview 返回全部用户的 8 列总览。
func (m *Manager) UsersUsageOverview() []UserUsageRow {
	m.mu.RLock()
	defer m.mu.RUnlock()
	byUser := map[string]*UserUsageRow{}
	for _, e := range m.snap.UsageLogs {
		row := byUser[e.UserID]
		if row == nil {
			row = &UserUsageRow{UserID: e.UserID}
			byUser[e.UserID] = row
		}
		row.Requests++
		row.TotalTokens += e.TotalTokens
		row.PromptTokens += e.PromptTokens
		row.CompletionTokens += e.CompletionTokens
		if e.QuotaScope == "sys_paid" {
			row.SysPaidTokens += e.TotalTokens
		} else {
			row.SelfPaidTokens += e.TotalTokens
		}
		if !e.Success {
			row.Errors++
		}
	}
	out := make([]UserUsageRow, 0, len(byUser))
	for _, row := range byUser {
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	return out
}

// UsageByModel 是用户详情里的按模型明细。
func (m *Manager) UsageByModel(userID string) []ModelUsageRow {
	m.mu.RLock()
	defer m.mu.RUnlock()
	type key struct{ platform, model string }
	agg := map[key]*ModelUsageRow{}
	platformName := map[int64]string{}
	for _, p := range m.snap.Platforms {
		platformName[p.ID] = p.Name
	}
	modelName := map[int64]struct {
		pid  int64
		name string
	}{}
	for _, mod := range m.snap.Models {
		modelName[mod.ID] = struct {
			pid  int64
			name string
		}{mod.PlatformID, mod.EffectiveDisplayName()}
	}
	for _, e := range m.snap.UsageLogs {
		if userID != "" && e.UserID != userID {
			continue
		}
		info := modelName[e.ModelID]
		k := key{platform: platformName[info.pid], model: info.name}
		if k.platform == "" {
			k.platform = "-"
		}
		if k.model == "" {
			k.model = fmt.Sprintf("model#%d", e.ModelID)
		}
		row := agg[k]
		if row == nil {
			row = &ModelUsageRow{Platform: k.platform, Model: k.model}
			agg[k] = row
		}
		row.Requests++
		row.TotalTokens += e.TotalTokens
		row.PromptTokens += e.PromptTokens
		row.CompletionTokens += e.CompletionTokens
		if e.Success {
			row.Success++
		} else {
			row.Errors++
		}
	}
	out := make([]ModelUsageRow, 0, len(agg))
	for _, row := range agg {
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Platform != out[j].Platform {
			return out[i].Platform < out[j].Platform
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// UsageByAgent 按 agent_name 聚合。
func (m *Manager) UsageByAgent(userID string) map[string]Totals {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]Totals{}
	for _, e := range m.snap.UsageLogs {
		if userID != "" && e.UserID != userID {
			continue
		}
		t := out[e.AgentName]
		t.Requests++
		t.Tokens += e.TotalTokens
		if !e.Success {
			t.Errors++
		}
		out[e.AgentName] = t
	}
	return out
}

// UsageTimeline 按小时/天分桶。
func (m *Manager) UsageTimeline(userID string, byDay bool, buckets int) []TimelinePoint {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if buckets <= 0 {
		buckets = 24
	}
	layout := "2006-01-02 15"
	step := time.Hour
	if byDay {
		layout, step = "2006-01-02", 24*time.Hour
	}
	start := m.now().Add(-time.Duration(buckets) * step)
	byBucket := map[string]*TimelinePoint{}
	for i := 0; i < buckets; i++ {
		label := start.Add(time.Duration(i) * step).Format(layout)
		byBucket[label] = &TimelinePoint{Bucket: label}
	}
	for _, e := range m.snap.UsageLogs {
		if userID != "" && e.UserID != userID {
			continue
		}
		label := e.CreatedAt.Format(layout)
		p := byBucket[label]
		if p == nil {
			continue
		}
		p.Requests++
		p.Tokens += e.TotalTokens
		if !e.Success {
			p.Errors++
		}
	}
	out := make([]TimelinePoint, 0, len(byBucket))
	for _, p := range byBucket {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bucket < out[j].Bucket })
	return out
}

// PurgeOldLogs 清理过期日志，返回删除条数。
func (m *Manager) PurgeOldLogs(before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return 0, err
	}
	out := m.snap.UsageLogs[:0]
	removed := 0
	for _, e := range m.snap.UsageLogs {
		if e.CreatedAt.Before(before) {
			removed++
			continue
		}
		out = append(out, e)
	}
	m.snap.UsageLogs = out
	return removed, m.persist()
}

// ---------------------------------------------------------------- 配额

// QuotaPolicyFor 返回用户配额策略（缺省为零值=不限制）。
func (m *Manager) QuotaPolicyFor(userID string) QuotaPolicy {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, p := range m.snap.QuotaPolicies {
		if p.UserID == userID {
			return p
		}
	}
	return QuotaPolicy{UserID: userID}
}

// SaveQuotaPolicy 保存配额策略；窗口小时数必须 >=1，其余字段 >=0，nil 表示不限制。
func (m *Manager) SaveQuotaPolicy(p QuotaPolicy) (QuotaPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return QuotaPolicy{}, err
	}
	if p.UserID == "" {
		return QuotaPolicy{}, fmt.Errorf("用户 ID 不能为空")
	}
	checks := []struct {
		name string
		v    *int64
		min  int64
	}{
		{"sys_paid_window_hours", p.SysPaidWindowHours, 1},
		{"sys_paid_window_token_limit", p.SysPaidWindowTokenLimit, 0},
		{"sys_paid_window_request_limit", p.SysPaidWindowRequestLimit, 0},
		{"sys_paid_total_token_limit", p.SysPaidTotalTokenLimit, 0},
		{"sys_paid_total_request_limit", p.SysPaidTotalRequestLimit, 0},
		{"self_paid_window_hours", p.SelfPaidWindowHours, 1},
		{"self_paid_window_token_limit", p.SelfPaidWindowTokenLimit, 0},
		{"self_paid_window_request_limit", p.SelfPaidWindowRequestLimit, 0},
		{"self_paid_total_token_limit", p.SelfPaidTotalTokenLimit, 0},
		{"self_paid_total_request_limit", p.SelfPaidTotalRequestLimit, 0},
	}
	for _, c := range checks {
		if c.v != nil && *c.v < c.min {
			return QuotaPolicy{}, fmt.Errorf("%s 必须 >= %d", c.name, c.min)
		}
	}
	p.UpdatedAt = m.now()
	for i := range m.snap.QuotaPolicies {
		if m.snap.QuotaPolicies[i].UserID == p.UserID {
			m.snap.QuotaPolicies[i] = p
			return p, m.persist()
		}
	}
	m.snap.QuotaPolicies = append(m.snap.QuotaPolicies, p)
	return p, m.persist()
}

// ClearQuotaPolicy 清空用户配额（恢复不限制）。
func (m *Manager) ClearQuotaPolicy(userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refresh(); err != nil {
		return err
	}
	out := m.snap.QuotaPolicies[:0]
	for _, p := range m.snap.QuotaPolicies {
		if p.UserID != userID {
			out = append(out, p)
		}
	}
	m.snap.QuotaPolicies = out
	return m.persist()
}

// QuotaStatusFor 返回 10 字段策略 + sys_paid/self_paid 的窗口与总量状态。
func (m *Manager) QuotaStatusFor(userID string) QuotaStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	policy := m.quotaPolicyLocked(userID)
	status := QuotaStatus{
		Policy:   policy,
		SysPaid:  m.scopeStatusLocked(userID, "sys_paid", policy, true),
		SelfPaid: m.scopeStatusLocked(userID, "self_paid", policy, false),
		Total:    m.totalsLocked(userID, ""),
	}
	return status
}

func (m *Manager) quotaPolicyLocked(userID string) QuotaPolicy {
	for _, p := range m.snap.QuotaPolicies {
		if p.UserID == userID {
			return p
		}
	}
	return QuotaPolicy{UserID: userID}
}

func (m *Manager) totalsLocked(userID, scope string) Totals {
	var t Totals
	for _, e := range m.snap.UsageLogs {
		if e.UserID != userID || (scope != "" && e.QuotaScope != scope) {
			continue
		}
		t.Requests++
		t.Tokens += e.TotalTokens
		if !e.Success {
			t.Errors++
		}
	}
	return t
}

func (m *Manager) scopeStatusLocked(userID, scope string, p QuotaPolicy, sys bool) QuotaScopeStatus {
	var windowHours *int64
	var wToken, wRequest, tToken, tRequest *int64
	if sys {
		windowHours, wToken, wRequest = p.SysPaidWindowHours, p.SysPaidWindowTokenLimit, p.SysPaidWindowRequestLimit
		tToken, tRequest = p.SysPaidTotalTokenLimit, p.SysPaidTotalRequestLimit
	} else {
		windowHours, wToken, wRequest = p.SelfPaidWindowHours, p.SelfPaidWindowTokenLimit, p.SelfPaidWindowRequestLimit
		tToken, tRequest = p.SelfPaidTotalTokenLimit, p.SelfPaidTotalRequestLimit
	}
	hours := int64(24)
	if windowHours != nil {
		hours = *windowHours
	}
	since := m.now().Add(-time.Duration(hours) * time.Hour)
	var windowTotals, totalTotals Totals
	for _, e := range m.snap.UsageLogs {
		if e.UserID != userID || e.QuotaScope != scope {
			continue
		}
		totalTotals.Requests++
		totalTotals.Tokens += e.TotalTokens
		if !e.Success {
			totalTotals.Errors++
		}
		if !e.CreatedAt.Before(since) {
			windowTotals.Requests++
			windowTotals.Tokens += e.TotalTokens
			if !e.Success {
				windowTotals.Errors++
			}
		}
	}
	return QuotaScopeStatus{
		Scope:       scope,
		WindowHours: hours,
		Window:      quotaWindow(wToken, wRequest, windowTotals),
		Total:       quotaWindow(tToken, tRequest, totalTotals),
	}
}

func quotaWindow(tokenLimit, requestLimit *int64, usage Totals) QuotaWindow {
	w := QuotaWindow{TokenLimit: tokenLimit, RequestLimit: requestLimit, Usage: usage}
	if tokenLimit != nil {
		remaining := *tokenLimit - usage.Tokens
		w.TokenRemaining = new(remaining)
		w.TokenExceeded = remaining <= 0
	}
	if requestLimit != nil {
		remaining := *requestLimit - usage.Requests
		w.RequestRemaining = new(remaining)
		w.RequestExceeded = remaining <= 0
	}
	return w
}

// EnforceQuota 调用前拦截：任何窗口/总量维度触顶即拒绝。
func (m *Manager) EnforceQuota(userID, scope string, estimateTokens int64) error {
	status := m.QuotaStatusFor(userID)
	var target QuotaScopeStatus
	if scope == "sys_paid" {
		target = status.SysPaid
	} else {
		target = status.SelfPaid
	}
	check := func(w QuotaWindow, label string) error {
		if w.TokenLimit != nil && w.Usage.Tokens+estimateTokens > *w.TokenLimit {
			return fmt.Errorf("%w: %s token 上限 %d，已用 %d，本次预估 %d", ErrQuotaExceeded, label, *w.TokenLimit, w.Usage.Tokens, estimateTokens)
		}
		if w.RequestLimit != nil && w.Usage.Requests+1 > *w.RequestLimit {
			return fmt.Errorf("%w: %s 请求上限 %d，已用 %d", ErrQuotaExceeded, label, *w.RequestLimit, w.Usage.Requests)
		}
		return nil
	}
	if err := check(target.Window, target.Scope+" 窗口"); err != nil {
		return err
	}
	return check(target.Total, target.Scope+" 总量")
}
