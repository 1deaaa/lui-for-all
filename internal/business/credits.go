package business

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"lui-for-all/backend/internal/contract"
)

// 计费范围与状态常量。时间与状态字段的中文语义见 store.go 包注释。
const (
	ScopeSysPaid  = "sys_paid"  // 系统托管调用，消耗站长点数
	ScopeSelfPaid = "self_paid" // 用户自有 Key，仅统计不做额度控制

	StatusActive    = "active"
	StatusFrozen    = "frozen"
	StatusDisabled  = "disabled"
	StatusRevoked   = "revoked"
	StatusExhausted = "exhausted"
	StatusCompleted = "completed"

	ReasonRecharge      = "recharge"       // 充值
	ReasonManualAdjust  = "manual_adjust"  // 管理员手工调整
	ReasonConsume       = "consume"        // 模型调用扣费
	ReasonFreeze        = "freeze"         // 冻结额度（可用→冻结）
	ReasonUnfreeze      = "unfreeze"       // 解冻额度（冻结→可用）
	ReasonConfirmFreeze = "confirm_freeze" // 确认冻结额并结算消耗
	ReasonRedeemCode    = "redeem_code"    // 兑换码入账
	ReasonCreditGrant   = "credit_grant"   // 发放活动入账
)

// Price 是一组定点化单价，单位「每百万 token 的微点数」。
// 三个字段分别对应未命中缓存输入、缓存命中输入、输出。
// 由 PriceFromConfig 从模型配置一次性转换，之后所有计费均为整数运算。
type Price struct {
	InputPerMillion       int64 `json:"input_per_million"`
	CachedInputPerMillion int64 `json:"cached_input_per_million"`
	OutputPerMillion      int64 `json:"output_per_million"`
}

// PriceFromConfig 把模型配置里的单价（float，每百万 token 的点数）定点化。
// 这是全包唯一一次把 float 引入金额计算的地方：仅做「配置边界」的一次性换算，
// 绝不参与余额累计。cached<=0 时回退到普通输入价（与 Python 版一致）。
func PriceFromConfig(input, cached, output float64) Price {
	toFixed := func(f float64) int64 {
		if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0
		}
		return int64(math.Round(f * float64(CreditScale)))
	}
	ip := toFixed(input)
	op := toFixed(output)
	cp := toFixed(cached)
	if cp == 0 {
		cp = ip
	}
	return Price{
		InputPerMillion:       ip,
		CachedInputPerMillion: cp,
		OutputPerMillion:      op,
	}
}

// Points 把整数「点」换算为「微点」，供 HTTP 层与测试构造金额。
// 负数值原样换算（用于扣减）。
func Points(p int64) int64 { return p * CreditScale }

// TokenUsage 是一次模型调用的 token 用量。
// InputTokens 为输入 token 总数（含缓存命中部分）；CachedTokens 为其中命中缓存的数量，
// 会被夹到 [0, InputTokens]；OutputTokens 为输出 token 数。
type TokenUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// CalculateCost 按未命中输入 / 缓存命中输入 / 输出三段单价精确计算消耗（微点）。
// 全程 int64：numerator = Σ(tokensᵢ × priceᵢ)，再除以 CreditScale 并四舍五入。
// 价格单位是「每百万 token 的微点数」，故除以 CreditScale(=1_000_000) 得到微点。
func CalculateCost(p Price, u TokenUsage) int64 {
	in, out, cached := u.InputTokens, u.OutputTokens, u.CachedTokens
	if in < 0 {
		in = 0
	}
	if out < 0 {
		out = 0
	}
	if cached < 0 {
		cached = 0
	}
	if cached > in {
		cached = in
	}
	uncached := in - cached
	if p.InputPerMillion < 0 {
		p.InputPerMillion = 0
	}
	if p.CachedInputPerMillion < 0 {
		p.CachedInputPerMillion = 0
	}
	if p.OutputPerMillion < 0 {
		p.OutputPerMillion = 0
	}
	numerator := uncached*p.InputPerMillion + cached*p.CachedInputPerMillion + out*p.OutputPerMillion
	return (numerator + CreditScale/2) / CreditScale
}

// PriceForModel 经注入的 PriceProvider 读取模型在配置里登记的单价，
// 业务包自身不保存、不硬编码任何单价。ok=false 表示模型未登记价格。
func (s *Service) PriceForModel(modelID int64) (Price, bool) {
	if s == nil || s.prices == nil {
		return Price{}, false
	}
	return s.prices.ResolvePrice(modelID)
}

// CreditAccount 用户点数账户。所有金额字段单位均为「微点」。
//   - BalanceMicro：可用余额。
//   - FrozenMicro：已冻结但尚未结算的额度（从可用余额搬入，尚未真正扣减）。
//   - TotalGrantedMicro：累计发放/充值。
//   - TotalUsedMicro：累计消耗。
//
// 账户总额恒等于 BalanceMicro + FrozenMicro；冻结只是把额度从可用搬到冻结，
// 确认冻结时再把冻结部分真正扣减。Status=frozen 表示账户级冻结，不允许任何支出。
type CreditAccount struct {
	ID                string    `json:"id"`
	UserID            string    `json:"user_id"`
	BillingScope      string    `json:"billing_scope"`
	BalanceMicro      int64     `json:"balance_micro"`
	FrozenMicro       int64     `json:"frozen_micro"`
	TotalGrantedMicro int64     `json:"total_granted_micro"`
	TotalUsedMicro    int64     `json:"total_used_micro"`
	Status            string    `json:"status"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// LedgerEntry 点数流水。DeltaMicro 为带符号变动（微点）；BalanceAfterMicro 与
// FrozenAfterMicro 为本次变动后的可用余额 / 冻结额快照。ReasonType 见常量。
type LedgerEntry struct {
	ID                string    `json:"id"`
	UserID            string    `json:"user_id"`
	BillingScope      string    `json:"billing_scope"`
	DeltaMicro        int64     `json:"delta_micro"`
	BalanceAfterMicro int64     `json:"balance_after_micro"`
	FrozenAfterMicro  int64     `json:"frozen_after_micro"`
	ReasonType        string    `json:"reason_type"`
	ModelID           int64     `json:"model_id"`
	InputTokens       int64     `json:"input_tokens"`
	CachedTokens      int64     `json:"cached_tokens"`
	OutputTokens      int64     `json:"output_tokens"`
	Operator          string    `json:"operator"`
	Remark            string    `json:"remark"`
	CreatedAt         time.Time `json:"created_at"`
}

// AccountView 是对外账户视图，附带以「点」为单位的十进制字符串展示值。
// 展示值由微点整数经定点格式化得到，全程不引入浮点，避免任何金额精度漂移。
type AccountView struct {
	CreditAccount
	BalanceText      string `json:"balance_text"`       // 可用余额，单位「点」，定点 6 位小数
	FrozenText       string `json:"frozen_text"`        // 冻结额，单位「点」
	TotalGrantedText string `json:"total_granted_text"` // 累计发放，单位「点」
	TotalUsedText    string `json:"total_used_text"`    // 累计消耗，单位「点」
}

// formatPoints 把微点整数格式化为十进制「点」字符串（定点 6 位小数）。
// 纯整数运算：整数部分 = micro/Scale，小数部分 = |micro|%Scale，补零到 6 位。
func formatPoints(micro int64) string {
	neg := micro < 0
	if neg {
		micro = -micro
	}
	intPart := micro / CreditScale
	frac := micro % CreditScale
	sign := ""
	if neg {
		sign = "-"
	}
	return fmt.Sprintf("%s%d.%06d", sign, intPart, frac)
}

func accountView(a *CreditAccount) AccountView {
	c := clone(*a)
	return AccountView{
		CreditAccount:    c,
		BalanceText:      formatPoints(a.BalanceMicro),
		FrozenText:       formatPoints(a.FrozenMicro),
		TotalGrantedText: formatPoints(a.TotalGrantedMicro),
		TotalUsedText:    formatPoints(a.TotalUsedMicro),
	}
}

func normalizeScope(scope string) string {
	if scope == "" {
		return ScopeSysPaid
	}
	return scope
}

func getOrCreateAccount(st *state, userID, scope string, now time.Time) *CreditAccount {
	scope = normalizeScope(scope)
	key := accountKey(userID, scope)
	if a, ok := st.Accounts[key]; ok {
		return a
	}
	a := &CreditAccount{
		ID: contract.NewID(), UserID: userID, BillingScope: scope,
		Status: StatusActive, CreatedAt: now, UpdatedAt: now,
	}
	st.Accounts[key] = a
	return a
}

func findAccount(st *state, userID, scope string) (*CreditAccount, bool) {
	a, ok := st.Accounts[accountKey(userID, normalizeScope(scope))]
	return a, ok
}

func appendLedger(st *state, e *LedgerEntry, now time.Time) {
	e.ID = contract.NewID()
	if e.CreatedAt.IsZero() {
		e.CreatedAt = now
	}
	st.Ledger = append(st.Ledger, e)
}

// normalizeAmount 统一金额入参：优先 AmountMicro（微点），否则把整数点换算成微点。
func normalizeAmount(amountMicro, amountPoints int64) int64 {
	if amountMicro != 0 {
		return amountMicro
	}
	return Points(amountPoints)
}

// RechargeRequest 充值 / 手工调整请求。金额为整数定点（微点或整数点）。
type RechargeRequest struct {
	UserID         string `json:"user_id"`
	BillingScope   string `json:"billing_scope"`
	AmountMicro    int64  `json:"amount_micro"`
	AmountPoints   int64  `json:"amount_points"`
	ReasonType     string `json:"reason_type"`
	Operator       string `json:"operator"`
	Remark         string `json:"remark"`
	IdempotencyKey string `json:"idempotency_key"`
}

// Recharge 充值：增加可用余额、累计发放，并记一条流水。
// 账户状态非 active 时拒绝；金额必须大于 0。
func (s *Service) Recharge(ctx context.Context, req RechargeRequest) (AccountView, error) {
	if req.UserID == "" {
		return AccountView{}, fmt.Errorf("user_id 不能为空")
	}
	amount := normalizeAmount(req.AmountMicro, req.AmountPoints)
	if amount <= 0 {
		return AccountView{}, fmt.Errorf("充值金额必须大于 0")
	}
	reason := req.ReasonType
	if reason == "" {
		reason = ReasonRecharge
	}
	key := idemKey("recharge", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (AccountView, error) {
		now := s.Now()
		a := getOrCreateAccount(st, req.UserID, req.BillingScope, now)
		if a.Status != StatusActive {
			return AccountView{}, fmt.Errorf("账户状态为 %q，不允许充值", a.Status)
		}
		a.BalanceMicro += amount
		a.TotalGrantedMicro += amount
		a.UpdatedAt = now
		appendLedger(st, &LedgerEntry{
			UserID: req.UserID, BillingScope: a.BillingScope,
			DeltaMicro: amount, BalanceAfterMicro: a.BalanceMicro, FrozenAfterMicro: a.FrozenMicro,
			ReasonType: reason, Operator: req.Operator, Remark: req.Remark,
		}, now)
		return accountView(a), nil
	})
}

// AdjustRequest 管理员手工增减点数（可正可负）。负值时余额不足会拒绝。
type AdjustRequest struct {
	UserID         string `json:"user_id"`
	BillingScope   string `json:"billing_scope"`
	DeltaMicro     int64  `json:"delta_micro"`
	DeltaPoints    int64  `json:"delta_points"`
	Operator       string `json:"operator"`
	Remark         string `json:"remark"`
	IdempotencyKey string `json:"idempotency_key"`
}

// Adjust 手工调整：delta>0 累加到 TotalGranted，delta<0 累加到 TotalUsed。
func (s *Service) Adjust(ctx context.Context, req AdjustRequest) (AccountView, error) {
	if req.UserID == "" {
		return AccountView{}, fmt.Errorf("user_id 不能为空")
	}
	delta := normalizeAmount(req.DeltaMicro, req.DeltaPoints)
	if delta == 0 {
		return AccountView{}, fmt.Errorf("调整金额不能为 0")
	}
	key := idemKey("adjust", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (AccountView, error) {
		now := s.Now()
		a := getOrCreateAccount(st, req.UserID, req.BillingScope, now)
		if a.BalanceMicro+delta < 0 {
			return AccountView{}, fmt.Errorf("余额不足：当前 %d 微点，无法扣减 %d 微点", a.BalanceMicro, -delta)
		}
		a.BalanceMicro += delta
		if delta > 0 {
			a.TotalGrantedMicro += delta
		} else {
			a.TotalUsedMicro += -delta
		}
		a.UpdatedAt = now
		appendLedger(st, &LedgerEntry{
			UserID: req.UserID, BillingScope: a.BillingScope,
			DeltaMicro: delta, BalanceAfterMicro: a.BalanceMicro, FrozenAfterMicro: a.FrozenMicro,
			ReasonType: ReasonManualAdjust, Operator: req.Operator, Remark: req.Remark,
		}, now)
		return accountView(a), nil
	})
}

// ChargeRequest 差异化计价扣费请求。单价从 PriceProvider（模型配置）读取，绝不硬编码。
type ChargeRequest struct {
	UserID         string     `json:"user_id"`
	BillingScope   string     `json:"billing_scope"`
	ModelID        int64      `json:"model_id"`
	Usage          TokenUsage `json:"usage"`
	Operator       string     `json:"operator"`
	Remark         string     `json:"remark"`
	IdempotencyKey string     `json:"idempotency_key"`
}

// ChargeResult 扣费结果。CostMicro 为本次消耗（微点），Price 为实际使用的定点化单价。
type ChargeResult struct {
	AccountView
	CostMicro int64  `json:"cost_micro"`
	CostText  string `json:"cost_text"` // 本次消耗，单位「点」，定点字符串
	Price     Price  `json:"price"`
}

// Charge 按 input / cached input / output 三段单价扣费。
// 流程：读模型配置单价 → 定点计算消耗 → 校验账户可用 → 预检余额 → 扣减并记流水。
func (s *Service) Charge(ctx context.Context, req ChargeRequest) (ChargeResult, error) {
	if req.UserID == "" {
		return ChargeResult{}, fmt.Errorf("user_id 不能为空")
	}
	if req.ModelID <= 0 {
		return ChargeResult{}, fmt.Errorf("model_id 必须大于 0")
	}
	price, ok := s.PriceForModel(req.ModelID)
	if !ok {
		return ChargeResult{}, fmt.Errorf("模型 %d 未登记价格，管理员需先在模型配置里设置单价", req.ModelID)
	}
	cost := CalculateCost(price, req.Usage)
	key := idemKey("charge", req.IdempotencyKey)
	result, err := mutate(s, ctx, key, func(st *state) (ChargeResult, error) {
		now := s.Now()
		a := getOrCreateAccount(st, req.UserID, req.BillingScope, now)
		if a.Status != StatusActive {
			return ChargeResult{}, fmt.Errorf("账户状态为 %q，不允许扣费", a.Status)
		}
		if a.BalanceMicro < cost {
			return ChargeResult{}, fmt.Errorf("点数余额不足：当前 %d 微点，需要 %d 微点", a.BalanceMicro, cost)
		}
		a.BalanceMicro -= cost
		a.TotalUsedMicro += cost
		a.UpdatedAt = now
		appendLedger(st, &LedgerEntry{
			UserID: req.UserID, BillingScope: a.BillingScope,
			DeltaMicro: -cost, BalanceAfterMicro: a.BalanceMicro, FrozenAfterMicro: a.FrozenMicro,
			ReasonType: ReasonConsume, ModelID: req.ModelID,
			InputTokens: req.Usage.InputTokens, CachedTokens: req.Usage.CachedTokens,
			OutputTokens: req.Usage.OutputTokens, Operator: req.Operator, Remark: req.Remark,
		}, now)
		return ChargeResult{
			AccountView: accountView(a),
			CostMicro:   cost,
			CostText:    formatPoints(cost),
			Price:       price,
		}, nil
	})
	return result, err
}

// FreezeRequest 冻结 / 解冻 / 确认冻结请求，金额单位为微点（或整数点）。
type FreezeRequest struct {
	UserID         string `json:"user_id"`
	BillingScope   string `json:"billing_scope"`
	AmountMicro    int64  `json:"amount_micro"`
	AmountPoints   int64  `json:"amount_points"`
	Operator       string `json:"operator"`
	Remark         string `json:"remark"`
	IdempotencyKey string `json:"idempotency_key"`
}

// Freeze 冻结额度：把 amount 从可用余额搬到冻结额（可用↓、冻结↑，账户总额不变）。
func (s *Service) Freeze(ctx context.Context, req FreezeRequest) (AccountView, error) {
	if req.UserID == "" {
		return AccountView{}, fmt.Errorf("user_id 不能为空")
	}
	amount := normalizeAmount(req.AmountMicro, req.AmountPoints)
	if amount <= 0 {
		return AccountView{}, fmt.Errorf("冻结金额必须大于 0")
	}
	key := idemKey("freeze", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (AccountView, error) {
		now := s.Now()
		a := getOrCreateAccount(st, req.UserID, req.BillingScope, now)
		if a.Status != StatusActive {
			return AccountView{}, fmt.Errorf("账户状态为 %q，不允许冻结", a.Status)
		}
		if a.BalanceMicro < amount {
			return AccountView{}, fmt.Errorf("可用余额不足：当前 %d 微点，无法冻结 %d 微点", a.BalanceMicro, amount)
		}
		a.BalanceMicro -= amount
		a.FrozenMicro += amount
		a.UpdatedAt = now
		appendLedger(st, &LedgerEntry{
			UserID: req.UserID, BillingScope: a.BillingScope,
			DeltaMicro: 0, BalanceAfterMicro: a.BalanceMicro, FrozenAfterMicro: a.FrozenMicro,
			ReasonType: ReasonFreeze, Operator: req.Operator, Remark: req.Remark,
		}, now)
		return accountView(a), nil
	})
}

// Unfreeze 解冻额度：把 amount 从冻结额搬回可用余额（撤销冻结）。
func (s *Service) Unfreeze(ctx context.Context, req FreezeRequest) (AccountView, error) {
	if req.UserID == "" {
		return AccountView{}, fmt.Errorf("user_id 不能为空")
	}
	amount := normalizeAmount(req.AmountMicro, req.AmountPoints)
	if amount <= 0 {
		return AccountView{}, fmt.Errorf("解冻金额必须大于 0")
	}
	key := idemKey("unfreeze", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (AccountView, error) {
		now := s.Now()
		a, ok := findAccount(st, req.UserID, req.BillingScope)
		if !ok {
			return AccountView{}, fmt.Errorf("账户不存在")
		}
		if a.FrozenMicro < amount {
			return AccountView{}, fmt.Errorf("冻结额不足：当前 %d 微点，无法解冻 %d 微点", a.FrozenMicro, amount)
		}
		a.FrozenMicro -= amount
		a.BalanceMicro += amount
		a.UpdatedAt = now
		appendLedger(st, &LedgerEntry{
			UserID: req.UserID, BillingScope: a.BillingScope,
			DeltaMicro: 0, BalanceAfterMicro: a.BalanceMicro, FrozenAfterMicro: a.FrozenMicro,
			ReasonType: ReasonUnfreeze, Operator: req.Operator, Remark: req.Remark,
		}, now)
		return accountView(a), nil
	})
}

// ConfirmFreeze 确认冻结额并结算消耗：冻结额↓、累计消耗↑，账户总额真正减少。
func (s *Service) ConfirmFreeze(ctx context.Context, req FreezeRequest) (AccountView, error) {
	if req.UserID == "" {
		return AccountView{}, fmt.Errorf("user_id 不能为空")
	}
	amount := normalizeAmount(req.AmountMicro, req.AmountPoints)
	if amount <= 0 {
		return AccountView{}, fmt.Errorf("结算金额必须大于 0")
	}
	key := idemKey("confirm_freeze", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (AccountView, error) {
		now := s.Now()
		a, ok := findAccount(st, req.UserID, req.BillingScope)
		if !ok {
			return AccountView{}, fmt.Errorf("账户不存在")
		}
		if a.FrozenMicro < amount {
			return AccountView{}, fmt.Errorf("冻结额不足：当前 %d 微点，无法结算 %d 微点", a.FrozenMicro, amount)
		}
		a.FrozenMicro -= amount
		a.TotalUsedMicro += amount
		a.UpdatedAt = now
		appendLedger(st, &LedgerEntry{
			UserID: req.UserID, BillingScope: a.BillingScope,
			DeltaMicro: -amount, BalanceAfterMicro: a.BalanceMicro, FrozenAfterMicro: a.FrozenMicro,
			ReasonType: ReasonConfirmFreeze, Operator: req.Operator, Remark: req.Remark,
		}, now)
		return accountView(a), nil
	})
}

// SetAccountStatusRequest 账户级启用 / 冻结 / 禁用。
type SetAccountStatusRequest struct {
	UserID         string `json:"user_id"`
	BillingScope   string `json:"billing_scope"`
	Status         string `json:"status"`
	Operator       string `json:"operator"`
	Remark         string `json:"remark"`
	IdempotencyKey string `json:"idempotency_key"`
}

// SetAccountStatus 切换账户状态。仅允许 active / frozen / disabled。
func (s *Service) SetAccountStatus(ctx context.Context, req SetAccountStatusRequest) (AccountView, error) {
	if req.UserID == "" {
		return AccountView{}, fmt.Errorf("user_id 不能为空")
	}
	switch req.Status {
	case StatusActive, StatusFrozen, StatusDisabled:
	default:
		return AccountView{}, fmt.Errorf("非法账户状态 %q，仅支持 active / frozen / disabled", req.Status)
	}
	key := idemKey("account_status", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (AccountView, error) {
		now := s.Now()
		a := getOrCreateAccount(st, req.UserID, req.BillingScope, now)
		a.Status = req.Status
		a.UpdatedAt = now
		return accountView(a), nil
	})
}

// GetAccount 读取账户（不存在时按 Python 语义返回零值活动账户视图，不落库）。
func (s *Service) GetAccount(ctx context.Context, userID, scope string) (AccountView, error) {
	if userID == "" {
		return AccountView{}, fmt.Errorf("user_id 不能为空")
	}
	return view(s, ctx, func(st *state) (AccountView, error) {
		a, ok := findAccount(st, userID, scope)
		if !ok {
			return accountView(&CreditAccount{
				UserID: userID, BillingScope: normalizeScope(scope), Status: StatusActive,
			}), nil
		}
		return accountView(a), nil
	})
}

// ListAccounts 列出全部账户，按 user_id 排序。
func (s *Service) ListAccounts(ctx context.Context) ([]AccountView, error) {
	return view(s, ctx, func(st *state) ([]AccountView, error) {
		out := make([]AccountView, 0, len(st.Accounts))
		for _, a := range st.Accounts {
			out = append(out, accountView(a))
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].UserID != out[j].UserID {
				return out[i].UserID < out[j].UserID
			}
			return out[i].BillingScope < out[j].BillingScope
		})
		return out, nil
	})
}

// LedgerQuery 流水查询条件。Limit<=0 时默认 50，最大 500。
type LedgerQuery struct {
	UserID       string `json:"user_id"`
	BillingScope string `json:"billing_scope"`
	ReasonType   string `json:"reason_type"`
	Limit        int    `json:"limit"`
}

// ListLedger 按时间倒序返回流水；可按用户 / 范围 / 原因过滤。
func (s *Service) ListLedger(ctx context.Context, q LedgerQuery) ([]LedgerEntry, error) {
	return view(s, ctx, func(st *state) ([]LedgerEntry, error) {
		limit := q.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 500 {
			limit = 500
		}
		scope := normalizeScope(q.BillingScope)
		rows := make([]*LedgerEntry, 0, len(st.Ledger))
		for _, e := range st.Ledger {
			if q.UserID != "" && e.UserID != q.UserID {
				continue
			}
			if q.BillingScope != "" && e.BillingScope != scope {
				continue
			}
			if q.ReasonType != "" && e.ReasonType != q.ReasonType {
				continue
			}
			rows = append(rows, e)
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
				return rows[i].ID > rows[j].ID
			}
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		})
		if len(rows) > limit {
			rows = rows[:limit]
		}
		out := make([]LedgerEntry, 0, len(rows))
		for _, e := range rows {
			out = append(out, clone(*e))
		}
		return out, nil
	})
}
