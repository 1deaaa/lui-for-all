package business

import (
	"context"
	"fmt"
	"sort"
	"time"

	"lui-for-all/backend/internal/contract"
)

// GrantScope 常量：current_users=创建时立即向现有用户发放；future_users=向之后注册用户自动发放。
const (
	GrantScopeCurrent = "current_users"
	GrantScopeFuture  = "future_users"
)

// Campaign 额度发放活动。
//   - CreditAmountMicro：每人发放面额（微点）。
//   - PerUserLimit：限领，单用户在该活动最多领取次数（>=1，默认 1）。
//   - MaxRecipients：总限领人数（0=不限）。
//   - ValidFrom / ValidUntil：有效期窗口（零值=不限）；领取必须落在窗口内。
//   - Status：active=生效、completed=即时发放已完成、revoked=已停止。
type Campaign struct {
	ID                string     `json:"id"`
	CreditAmountMicro int64      `json:"credit_amount_micro"`
	GrantScope        string     `json:"grant_scope"`
	Status            string     `json:"status"`
	PerUserLimit      int64      `json:"per_user_limit"`
	MaxRecipients     int64      `json:"max_recipients"`
	ValidFrom         time.Time  `json:"valid_from"`
	ValidUntil        time.Time  `json:"valid_until"`
	CreatedBy         string     `json:"created_by"`
	Remark            string     `json:"remark"`
	CreatedAt         time.Time  `json:"created_at"`
	RevokedAt         *time.Time `json:"revoked_at"`
}

// Recipient 领取记录，用于审计与幂等保护（campaign+user 维度计数实现限领）。
type Recipient struct {
	ID                string    `json:"id"`
	CampaignID        string    `json:"campaign_id"`
	UserID            string    `json:"user_id"`
	DeltaMicro        int64     `json:"delta_micro"`
	BalanceAfterMicro int64     `json:"balance_after_micro"`
	GrantedAt         time.Time `json:"granted_at"`
}

// GrantOutcome 是一次成功发放的结果摘要。
type GrantOutcome struct {
	CampaignID        string `json:"campaign_id"`
	UserID            string `json:"user_id"`
	CreditAmountMicro int64  `json:"credit_amount_micro"`
	CreditAmountText  string `json:"credit_amount_text"`
	BalanceAfterMicro int64  `json:"balance_after_micro"`
}

// withinValidity 判断 now 是否落在 [from, until] 窗口内；零值端点表示不限制该侧。
func withinValidity(now, from, until time.Time) bool {
	if !from.IsZero() && now.Before(from) {
		return false
	}
	if !until.IsZero() && now.After(until) {
		return false
	}
	return true
}

func countRecipients(st *state, campaignID, userID string) int64 {
	var n int64
	for _, r := range st.Recipients {
		if r.CampaignID == campaignID && (userID == "" || r.UserID == userID) {
			n++
		}
	}
	return n
}

// grantCampaignToUser 是「领取/发放」核心：校验有效期、限领、总人数与账户状态，
// 然后入账、记流水、记领取记录。全部在调用方的一次 mutate 内完成，天然幂等
// （campaign+user 已达限领时拒绝，重复请求不会重复入账）。
func grantCampaignToUser(st *state, c *Campaign, userID, scope, operator string, now time.Time) (GrantOutcome, error) {
	if c.Status != StatusActive {
		return GrantOutcome{}, fmt.Errorf("活动 %q 状态为 %q，不可领取", c.ID, c.Status)
	}
	if !withinValidity(now, c.ValidFrom, c.ValidUntil) {
		return GrantOutcome{}, fmt.Errorf("活动 %q 不在有效期内", c.ID)
	}
	if countRecipients(st, c.ID, userID) >= c.PerUserLimit {
		return GrantOutcome{}, fmt.Errorf("用户 %q 已达到活动 %q 的限领次数 %d", userID, c.ID, c.PerUserLimit)
	}
	if c.MaxRecipients > 0 && countRecipients(st, c.ID, "") >= c.MaxRecipients {
		return GrantOutcome{}, fmt.Errorf("活动 %q 总领取人数已达上限 %d", c.ID, c.MaxRecipients)
	}
	a := getOrCreateAccount(st, userID, scope, now)
	if a.Status != StatusActive {
		return GrantOutcome{}, fmt.Errorf("用户 %q 点数账户状态为 %q，不允许入账", userID, a.Status)
	}
	a.BalanceMicro += c.CreditAmountMicro
	a.TotalGrantedMicro += c.CreditAmountMicro
	a.UpdatedAt = now

	appendLedger(st, &LedgerEntry{
		UserID: userID, BillingScope: a.BillingScope,
		DeltaMicro: c.CreditAmountMicro, BalanceAfterMicro: a.BalanceMicro,
		FrozenAfterMicro: a.FrozenMicro, ReasonType: ReasonCreditGrant,
		Operator: operator, Remark: fmt.Sprintf("额度发放活动 %s: %s", c.ID, c.Remark),
	}, now)
	rec := &Recipient{
		ID: contract.NewID(), CampaignID: c.ID, UserID: userID,
		DeltaMicro: c.CreditAmountMicro, BalanceAfterMicro: a.BalanceMicro, GrantedAt: now,
	}
	st.Recipients = append(st.Recipients, rec)
	return GrantOutcome{
		CampaignID: c.ID, UserID: userID,
		CreditAmountMicro: c.CreditAmountMicro,
		CreditAmountText:  formatPoints(c.CreditAmountMicro),
		BalanceAfterMicro: a.BalanceMicro,
	}, nil
}

// grantFutureSignupCampaigns 把全部生效中的 future_users 活动补发给新用户。
// 由 CreateUser 与 GrantFutureSignups 共用；已达限领或不在有效期的活动被跳过，
// 不会让单个异常活动阻断其余发放。
func grantFutureSignupCampaigns(st *state, userID, scope string, now time.Time) []GrantOutcome {
	active := make([]*Campaign, 0)
	for _, c := range st.Campaigns {
		if c.GrantScope == GrantScopeFuture && c.Status == StatusActive {
			active = append(active, c)
		}
	}
	sort.Slice(active, func(i, j int) bool {
		if active[i].CreatedAt.Equal(active[j].CreatedAt) {
			return active[i].ID < active[j].ID
		}
		return active[i].CreatedAt.Before(active[j].CreatedAt)
	})
	out := make([]GrantOutcome, 0, len(active))
	for _, c := range active {
		o, err := grantCampaignToUser(st, c, userID, scope, "", now)
		if err != nil {
			continue
		}
		out = append(out, o)
	}
	return out
}

// CreateCampaignRequest 创建额度发放活动请求。
type CreateCampaignRequest struct {
	CreditAmountMicro  int64     `json:"credit_amount_micro"`
	CreditAmountPoints int64     `json:"credit_amount_points"`
	GrantScope         string    `json:"grant_scope"`
	PerUserLimit       int64     `json:"per_user_limit"`
	MaxRecipients      int64     `json:"max_recipients"`
	ValidFrom          time.Time `json:"valid_from"`
	ValidUntil         time.Time `json:"valid_until"`
	UserIDs            []string  `json:"user_ids"` // current_users 时立即发放的对象；为空则全体启用用户
	CreatedBy          string    `json:"created_by"`
	Remark             string    `json:"remark"`
	IdempotencyKey     string    `json:"idempotency_key"`
}

// CampaignCreated 创建结果，附带即时发放摘要。
type CampaignCreated struct {
	Campaign     Campaign       `json:"campaign"`
	GrantedCount int            `json:"granted_count"`
	Grants       []GrantOutcome `json:"grants"`
}

// CreateCampaign 创建活动。current_users 活动会在同一次事务内立即向现有用户发放并置为 completed；
// future_users 活动保持 active，供之后注册的用户自动领取。
func (s *Service) CreateCampaign(ctx context.Context, req CreateCampaignRequest) (CampaignCreated, error) {
	amount := normalizeAmount(req.CreditAmountMicro, req.CreditAmountPoints)
	if amount <= 0 {
		return CampaignCreated{}, fmt.Errorf("发放面额必须大于 0")
	}
	if req.GrantScope != GrantScopeCurrent && req.GrantScope != GrantScopeFuture {
		return CampaignCreated{}, fmt.Errorf("grant_scope 仅支持 current_users / future_users")
	}
	perUser := req.PerUserLimit
	if perUser <= 0 {
		perUser = 1
	}
	if req.MaxRecipients < 0 {
		return CampaignCreated{}, fmt.Errorf("max_recipients 不能为负")
	}
	if !req.ValidFrom.IsZero() && !req.ValidUntil.IsZero() && req.ValidUntil.Before(req.ValidFrom) {
		return CampaignCreated{}, fmt.Errorf("有效期结束时间早于开始时间")
	}
	key := idemKey("campaign_create", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (CampaignCreated, error) {
		now := s.Now()
		c := &Campaign{
			ID: contract.NewID(), CreditAmountMicro: amount, GrantScope: req.GrantScope,
			Status: StatusActive, PerUserLimit: perUser, MaxRecipients: req.MaxRecipients,
			ValidFrom: req.ValidFrom, ValidUntil: req.ValidUntil,
			CreatedBy: req.CreatedBy, Remark: req.Remark, CreatedAt: now,
		}
		st.Campaigns[c.ID] = c
		grants := make([]GrantOutcome, 0)
		if req.GrantScope == GrantScopeCurrent {
			targets := req.UserIDs
			if len(targets) == 0 {
				for id, u := range st.Users {
					if u.Status == StatusActive {
						targets = append(targets, id)
					}
				}
				sort.Strings(targets)
			}
			for _, uid := range targets {
				u, ok := st.Users[uid]
				if !ok || u.Status != StatusActive {
					continue
				}
				o, err := grantCampaignToUser(st, c, uid, u.BillingScope, req.CreatedBy, now)
				if err != nil {
					continue
				}
				grants = append(grants, o)
			}
			c.Status = StatusCompleted
		}
		return CampaignCreated{Campaign: clone(*c), GrantedCount: len(grants), Grants: grants}, nil
	})
}

// ClaimRequest 用户主动领取活动请求。
type ClaimRequest struct {
	CampaignID     string `json:"campaign_id"`
	UserID         string `json:"user_id"`
	Operator       string `json:"operator"`
	IdempotencyKey string `json:"idempotency_key"`
}

// ClaimCampaign 用户领取活动：校验用户启用、活动生效、有效期、限领与总人数后入账。
func (s *Service) ClaimCampaign(ctx context.Context, req ClaimRequest) (GrantOutcome, error) {
	if req.CampaignID == "" || req.UserID == "" {
		return GrantOutcome{}, fmt.Errorf("campaign_id 与 user_id 均不能为空")
	}
	key := idemKey("campaign_claim", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (GrantOutcome, error) {
		if _, err := assertUserUsable(st, req.UserID); err != nil {
			return GrantOutcome{}, err
		}
		c, ok := st.Campaigns[req.CampaignID]
		if !ok {
			return GrantOutcome{}, fmt.Errorf("活动 %q 不存在", req.CampaignID)
		}
		u := st.Users[req.UserID]
		return grantCampaignToUser(st, c, req.UserID, u.BillingScope, req.Operator, s.Now())
	})
}

// GrantFutureSignups 向指定用户补发全部生效中的未来注册活动（重复调用不重复入账）。
func (s *Service) GrantFutureSignups(ctx context.Context, userID string) ([]GrantOutcome, error) {
	if userID == "" {
		return nil, fmt.Errorf("user_id 不能为空")
	}
	key := idemKey("grant_future", "")
	return mutate(s, ctx, key, func(st *state) ([]GrantOutcome, error) {
		scope := ScopeSysPaid
		if u, ok := st.Users[userID]; ok && u.BillingScope != "" {
			scope = u.BillingScope
		}
		return grantFutureSignupCampaigns(st, userID, scope, s.Now()), nil
	})
}

// GetCampaign 读取活动（附带已领取人数）。
type CampaignView struct {
	Campaign
	RecipientCount int64 `json:"recipient_count"`
}

func campaignView(st *state, c *Campaign) CampaignView {
	return CampaignView{Campaign: clone(*c), RecipientCount: countRecipients(st, c.ID, "")}
}

// GetCampaign 按 ID 读取活动。
func (s *Service) GetCampaign(ctx context.Context, id string) (CampaignView, error) {
	return view(s, ctx, func(st *state) (CampaignView, error) {
		c, ok := st.Campaigns[id]
		if !ok {
			return CampaignView{}, fmt.Errorf("活动 %q 不存在", id)
		}
		return campaignView(st, c), nil
	})
}

// ListCampaigns 列出活动，按创建时间倒序，附带已领取人数。
func (s *Service) ListCampaigns(ctx context.Context, limit int) ([]CampaignView, error) {
	return view(s, ctx, func(st *state) ([]CampaignView, error) {
		rows := make([]*Campaign, 0, len(st.Campaigns))
		for _, c := range st.Campaigns {
			rows = append(rows, c)
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
				return rows[i].ID > rows[j].ID
			}
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		})
		if limit <= 0 {
			limit = 100
		}
		if limit > 500 {
			limit = 500
		}
		out := make([]CampaignView, 0, len(rows))
		for _, c := range rows {
			if len(out) >= limit {
				break
			}
			out = append(out, campaignView(st, c))
		}
		return out, nil
	})
}

// RevokeCampaign 停止生效中的 future_users 活动；已发额度不回收。
func (s *Service) RevokeCampaign(ctx context.Context, id, idem string) (CampaignView, error) {
	key := idemKey("campaign_revoke", idem)
	return mutate(s, ctx, key, func(st *state) (CampaignView, error) {
		c, ok := st.Campaigns[id]
		if !ok {
			return CampaignView{}, fmt.Errorf("活动 %q 不存在", id)
		}
		if c.GrantScope != GrantScopeFuture || c.Status != StatusActive {
			return CampaignView{}, fmt.Errorf("仅可停止生效中的新用户自动发放活动")
		}
		now := s.Now()
		c.Status = StatusRevoked
		c.RevokedAt = &now
		return campaignView(st, c), nil
	})
}

// ListRecipients 列出活动领取记录，按发放时间倒序。
func (s *Service) ListRecipients(ctx context.Context, campaignID string) ([]Recipient, error) {
	return view(s, ctx, func(st *state) ([]Recipient, error) {
		rows := make([]*Recipient, 0)
		for _, r := range st.Recipients {
			if campaignID == "" || r.CampaignID == campaignID {
				rows = append(rows, r)
			}
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].GrantedAt.Equal(rows[j].GrantedAt) {
				return rows[i].ID > rows[j].ID
			}
			return rows[i].GrantedAt.After(rows[j].GrantedAt)
		})
		out := make([]Recipient, 0, len(rows))
		for _, r := range rows {
			out = append(out, clone(*r))
		}
		return out, nil
	})
}
