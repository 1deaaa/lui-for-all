package business

import (
	"context"
	"crypto/rand"
	"fmt"
	"sort"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
)

// 兑换码类型常量。
//   - single：一次性，全局仅可成功核销 1 次。
//   - limited：全局总次数受 MaxRedemptions 限制，且每个用户最多领取 PerUserLimit 次。
//   - per_user：不限全局总次数，但每个用户最多领取 PerUserLimit 次（默认 1）。
const (
	CodeTypeSingle  = "single"
	CodeTypeLimited = "limited"
	CodeTypePerUser = "per_user"
)

const (
	codeLength = 20
	// codeChars 去掉大写 I/O、小写 l/o 的 58 字符集，避免人工抄录混淆。
	codeChars = "ABCDEFGHJKLMNPQRSTUVWXYZ" + "abcdefghijkmnpqrstuvwxyz" + "0123456789"
)

// RedeemBatch 兑换码批次。一次生成操作产出的所有码共享面额、有效期与限领策略。
//   - DenominationMicro：面额（微点）。
//   - MaxRedemptions：单码全局最大核销次数（0=不限；single 强制为 1）。
//   - PerUserLimit：限领，单用户对单码最多核销次数（>=1，默认 1）。
//   - ValidFrom / ValidUntil：有效期窗口（零值=不限）。
type RedeemBatch struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	DenominationMicro int64     `json:"denomination_micro"`
	CodeType          string    `json:"code_type"`
	MaxRedemptions    int64     `json:"max_redemptions"`
	PerUserLimit      int64     `json:"per_user_limit"`
	ValidFrom         time.Time `json:"valid_from"`
	ValidUntil        time.Time `json:"valid_until"`
	Remark            string    `json:"remark"`
	CreatedBy         string    `json:"created_by"`
	CreatedAt         time.Time `json:"created_at"`
	CodeCount         int       `json:"code_count"`
}

// RedeemCode 兑换码实体。金额单位为微点。
//   - Status：active=生效、revoked=已作废、exhausted=次数耗尽。
//   - RedemptionCount：已成功占用（核销）的次数。
type RedeemCode struct {
	ID                string     `json:"id"`
	BatchID           string     `json:"batch_id"`
	Code              string     `json:"code"`
	CodeType          string     `json:"code_type"`
	DenominationMicro int64      `json:"denomination_micro"`
	MaxRedemptions    int64      `json:"max_redemptions"`
	RedemptionCount   int64      `json:"redemption_count"`
	PerUserLimit      int64      `json:"per_user_limit"`
	ValidFrom         time.Time  `json:"valid_from"`
	ValidUntil        time.Time  `json:"valid_until"`
	Status            string     `json:"status"`
	CreatedBy         string     `json:"created_by"`
	Remark            string     `json:"remark"`
	CreatedAt         time.Time  `json:"created_at"`
	RevokedAt         *time.Time `json:"revoked_at"`
}

// RedeemUsage 兑换码核销（使用）记录，用于审计与「同一码/同一用户」去重。
type RedeemUsage struct {
	ID                string    `json:"id"`
	CodeID            string    `json:"code_id"`
	Code              string    `json:"code"`
	UserID            string    `json:"user_id"`
	DeltaMicro        int64     `json:"delta_micro"`
	BalanceAfterMicro int64     `json:"balance_after_micro"`
	UsedAt            time.Time `json:"used_at"`
	IdempotencyKey    string    `json:"idempotency_key"`
}

// randomCode 用 crypto/rand 生成 20 位随机兑换码。
func randomCode() (string, error) {
	buf := make([]byte, codeLength)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成随机兑换码失败: %w", err)
	}
	out := make([]byte, codeLength)
	for i, v := range buf {
		out[i] = codeChars[int(v)%len(codeChars)]
	}
	return string(out), nil
}

func findCodeByString(st *state, code string) (*RedeemCode, bool) {
	for _, rc := range st.Codes {
		if rc.Code == code {
			return rc, true
		}
	}
	return nil, false
}

func countCodeUsages(st *state, codeID, userID string) int64 {
	var n int64
	for _, u := range st.Usages {
		if u.CodeID == codeID && (userID == "" || u.UserID == userID) {
			n++
		}
	}
	return n
}

func validateCodeType(t string) error {
	switch t {
	case CodeTypeSingle, CodeTypeLimited, CodeTypePerUser:
		return nil
	default:
		return fmt.Errorf("code_type 仅支持 single / limited / per_user")
	}
}

// effectiveMaxRedemptions 按类型推导单码全局上限：single=1；limited 用给定值；per_user=0（不限）。
func effectiveMaxRedemptions(codeType string, requested int64) (int64, error) {
	switch codeType {
	case CodeTypeSingle:
		return 1, nil
	case CodeTypeLimited:
		if requested < 1 {
			return 0, fmt.Errorf("limited 类型 max_redemptions 必须大于 0")
		}
		return requested, nil
	default: // per_user
		return 0, nil
	}
}

// CreateRedeemBatchRequest 创建批次请求。
type CreateRedeemBatchRequest struct {
	Name               string    `json:"name"`
	DenominationMicro  int64     `json:"denomination_micro"`
	DenominationPoints int64     `json:"denomination_points"`
	CodeType           string    `json:"code_type"`
	MaxRedemptions     int64     `json:"max_redemptions"`
	PerUserLimit       int64     `json:"per_user_limit"`
	ValidFrom          time.Time `json:"valid_from"`
	ValidUntil         time.Time `json:"valid_until"`
	Remark             string    `json:"remark"`
	CreatedBy          string    `json:"created_by"`
	IdempotencyKey     string    `json:"idempotency_key"`
}

func normalizeBatchParams(in *CreateRedeemBatchRequest) (int64, int64, int64, error) {
	amount := normalizeAmount(in.DenominationMicro, in.DenominationPoints)
	if amount <= 0 {
		return 0, 0, 0, fmt.Errorf("兑换码面额必须大于 0")
	}
	ct := in.CodeType
	if ct == "" {
		ct = CodeTypeSingle
	}
	if err := validateCodeType(ct); err != nil {
		return 0, 0, 0, err
	}
	maxRed, err := effectiveMaxRedemptions(ct, in.MaxRedemptions)
	if err != nil {
		return 0, 0, 0, err
	}
	perUser := in.PerUserLimit
	if perUser <= 0 {
		perUser = 1
	}
	if !in.ValidFrom.IsZero() && !in.ValidUntil.IsZero() && in.ValidUntil.Before(in.ValidFrom) {
		return 0, 0, 0, fmt.Errorf("有效期结束时间早于开始时间")
	}
	return amount, maxRed, perUser, nil
}

// CreateRedeemBatch 单独创建一个兑换码批次（随后可用 GenerateRedeemCodes 往里批量加码）。
func (s *Service) CreateRedeemBatch(ctx context.Context, req CreateRedeemBatchRequest) (RedeemBatch, error) {
	amount, maxRed, perUser, err := normalizeBatchParams(&req)
	if err != nil {
		return RedeemBatch{}, err
	}
	ct := req.CodeType
	if ct == "" {
		ct = CodeTypeSingle
	}
	key := idemKey("redeem_batch_create", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (RedeemBatch, error) {
		now := s.Now()
		b := &RedeemBatch{
			ID: contract.NewID(), Name: req.Name, DenominationMicro: amount,
			CodeType: ct, MaxRedemptions: maxRed, PerUserLimit: perUser,
			ValidFrom: req.ValidFrom, ValidUntil: req.ValidUntil,
			Remark: req.Remark, CreatedBy: req.CreatedBy, CreatedAt: now,
		}
		if b.Name == "" {
			b.Name = "批次-" + b.ID[:8]
		}
		st.Batches[b.ID] = b
		return clone(*b), nil
	})
}

// GenerateCodesRequest 生成兑换码请求。
//   - BatchID 指定已有批次（批次/面额/有效期/限领均从批次继承）；为空时按内联参数新建批次。
//   - Count 生成数量；CustomCodes 非空时按给定字符串生成（会做唯一性校验）。
type GenerateCodesRequest struct {
	BatchID            string    `json:"batch_id"`
	BatchName          string    `json:"batch_name"`
	DenominationMicro  int64     `json:"denomination_micro"`
	DenominationPoints int64     `json:"denomination_points"`
	CodeType           string    `json:"code_type"`
	MaxRedemptions     int64     `json:"max_redemptions"`
	PerUserLimit       int64     `json:"per_user_limit"`
	ValidFrom          time.Time `json:"valid_from"`
	ValidUntil         time.Time `json:"valid_until"`
	Count              int       `json:"count"`
	CustomCodes        []string  `json:"custom_codes"`
	Remark             string    `json:"remark"`
	CreatedBy          string    `json:"created_by"`
	IdempotencyKey     string    `json:"idempotency_key"`
}

// GeneratedCodes 生成结果。
type GeneratedCodes struct {
	Batch RedeemBatch  `json:"batch"`
	Codes []RedeemCode `json:"codes"`
}

// GenerateRedeemCodes 批量生成兑换码。可指定批次，或内联面额/有效期/限领参数新建批次。
func (s *Service) GenerateRedeemCodes(ctx context.Context, req GenerateCodesRequest) (GeneratedCodes, error) {
	count := req.Count
	if len(req.CustomCodes) > 0 {
		count = len(req.CustomCodes)
	}
	if count < 1 {
		count = 1
	}
	if count > 1000 {
		return GeneratedCodes{}, fmt.Errorf("单次生成数量不能超过 1000")
	}
	key := idemKey("redeem_generate", req.IdempotencyKey)
	return mutate(s, ctx, key, func(st *state) (GeneratedCodes, error) {
		now := s.Now()
		var b *RedeemBatch
		if req.BatchID != "" {
			existing, ok := st.Batches[req.BatchID]
			if !ok {
				return GeneratedCodes{}, fmt.Errorf("批次 %q 不存在", req.BatchID)
			}
			b = existing
		} else {
			inline := &CreateRedeemBatchRequest{
				Name: req.BatchName, DenominationMicro: req.DenominationMicro,
				DenominationPoints: req.DenominationPoints, CodeType: req.CodeType,
				MaxRedemptions: req.MaxRedemptions, PerUserLimit: req.PerUserLimit,
				ValidFrom: req.ValidFrom, ValidUntil: req.ValidUntil,
				Remark: req.Remark, CreatedBy: req.CreatedBy,
			}
			amount, maxRed, perUser, err := normalizeBatchParams(inline)
			if err != nil {
				return GeneratedCodes{}, err
			}
			ct := req.CodeType
			if ct == "" {
				ct = CodeTypeSingle
			}
			b = &RedeemBatch{
				ID: contract.NewID(), Name: req.BatchName, DenominationMicro: amount,
				CodeType: ct, MaxRedemptions: maxRed, PerUserLimit: perUser,
				ValidFrom: req.ValidFrom, ValidUntil: req.ValidUntil,
				Remark: req.Remark, CreatedBy: req.CreatedBy, CreatedAt: now,
			}
			if b.Name == "" {
				b.Name = "批次-" + b.ID[:8]
			}
			st.Batches[b.ID] = b
		}

		codes := make([]RedeemCode, 0, count)
		for i := 0; i < count; i++ {
			var codeStr string
			if len(req.CustomCodes) > 0 {
				codeStr = strings.TrimSpace(req.CustomCodes[i])
				if codeStr == "" {
					return GeneratedCodes{}, fmt.Errorf("自定义兑换码不能为空")
				}
				if _, exists := findCodeByString(st, codeStr); exists {
					return GeneratedCodes{}, fmt.Errorf("兑换码 %q 已存在", codeStr)
				}
			} else {
				// 随机码碰撞时重试，保证同一状态内码唯一。
				unique := false
				for attempt := 0; attempt < 10; attempt++ {
					c, err := randomCode()
					if err != nil {
						return GeneratedCodes{}, err
					}
					if _, exists := findCodeByString(st, c); !exists {
						codeStr, unique = c, true
						break
					}
				}
				if !unique {
					return GeneratedCodes{}, fmt.Errorf("生成唯一兑换码失败，请重试")
				}
			}
			rc := &RedeemCode{
				ID: contract.NewID(), BatchID: b.ID, Code: codeStr,
				CodeType: b.CodeType, DenominationMicro: b.DenominationMicro,
				MaxRedemptions: b.MaxRedemptions, PerUserLimit: b.PerUserLimit,
				ValidFrom: b.ValidFrom, ValidUntil: b.ValidUntil,
				Status: StatusActive, CreatedBy: req.CreatedBy, Remark: req.Remark, CreatedAt: now,
			}
			st.Codes[rc.ID] = rc
			codes = append(codes, clone(*rc))
		}
		b.CodeCount += len(codes)
		return GeneratedCodes{Batch: clone(*b), Codes: codes}, nil
	})
}

// ValidateResult 兑换码校验结果。
type ValidateResult struct {
	Redeemable       bool        `json:"redeemable"`
	Reason           string      `json:"reason"`
	Code             *RedeemCode `json:"code,omitempty"`
	Remaining        int64       `json:"remaining"`         // 剩余全局可核销次数，-1 表示不限
	UserClaimed      int64       `json:"user_claimed"`      // 该用户已核销次数
	UserLimit        int64       `json:"user_limit"`        // 限领次数
	DenominationText string      `json:"denomination_text"` // 面额（点，定点字符串）
}

// validateCode 纯校验（不改动状态），核销与查询共用。
func validateCode(st *state, rc *RedeemCode, userID string, now time.Time) ValidateResult {
	res := ValidateResult{
		Code: clone(rc), UserLimit: rc.PerUserLimit,
		DenominationText: formatPoints(rc.DenominationMicro),
		Remaining:        -1,
	}
	res.UserClaimed = countCodeUsages(st, rc.ID, userID)
	if rc.MaxRedemptions > 0 {
		res.Remaining = rc.MaxRedemptions - rc.RedemptionCount
		if res.Remaining < 0 {
			res.Remaining = 0
		}
	}
	switch {
	case rc.Status == StatusRevoked:
		res.Reason = "兑换码已作废"
	case rc.Status == StatusExhausted:
		res.Reason = "兑换码次数已耗尽"
	case rc.Status != StatusActive:
		res.Reason = "兑换码状态不可用"
	case !withinValidity(now, rc.ValidFrom, rc.ValidUntil):
		res.Reason = "兑换码不在有效期内"
	case rc.MaxRedemptions > 0 && rc.RedemptionCount >= rc.MaxRedemptions:
		res.Reason = "兑换码次数已耗尽"
	case res.UserClaimed >= rc.PerUserLimit:
		res.Reason = fmt.Sprintf("您已兑换过此兑换码（限领 %d 次）", rc.PerUserLimit)
	default:
		res.Redeemable = true
		res.Reason = "可兑换"
	}
	return res
}

// ValidateRedeemCode 校验一枚兑换码对指定用户当前是否可核销（不产生任何写入）。
func (s *Service) ValidateRedeemCode(ctx context.Context, userID, code string) (ValidateResult, error) {
	return view(s, ctx, func(st *state) (ValidateResult, error) {
		rc, ok := findCodeByString(st, strings.TrimSpace(code))
		if !ok {
			return ValidateResult{Redeemable: false, Reason: "兑换码不存在或已失效"}, nil
		}
		return validateCode(st, rc, userID, s.Now()), nil
	})
}

// RedeemRequest 核销请求。
type RedeemRequest struct {
	UserID         string `json:"user_id"`
	Code           string `json:"code"`
	Operator       string `json:"operator"`
	IdempotencyKey string `json:"idempotency_key"`
}

// RedeemResult 核销结果。
type RedeemResult struct {
	Success           bool   `json:"success"`
	CodeID            string `json:"code_id"`
	Code              string `json:"code"`
	CodeType          string `json:"code_type"`
	CreditAmountMicro int64  `json:"credit_amount_micro"`
	CreditAmountText  string `json:"credit_amount_text"`
	NewBalanceMicro   int64  `json:"new_balance_micro"`
	BalanceText       string `json:"balance_text"`
	UsageID           string `json:"usage_id"`
}

// Redeem 核销兑换码：同一码（对同一用户）重复请求只能成功入账一次。
//
// 幂等分两层：
//  1. 未提供显式幂等键时，用 DeterministicID(code,userID) 派生确定性键；
//     重复请求命中 mutate 的幂等记录，直接返回首次结果快照，不再执行入账。
//  2. fn 内再做「(code,user) 使用记录唯一 + 全局次数上限」校验，
//     即使调用方换了幂等键，也不会重复入账（返回已兑换错误）。
func (s *Service) Redeem(ctx context.Context, req RedeemRequest) (RedeemResult, error) {
	if req.UserID == "" {
		return RedeemResult{}, fmt.Errorf("user_id 不能为空")
	}
	code := strings.TrimSpace(req.Code)
	if code == "" {
		return RedeemResult{}, fmt.Errorf("兑换码不能为空")
	}
	provided := req.IdempotencyKey
	if provided == "" {
		provided = contract.DeterministicID("redeem", code, req.UserID)
	}
	key := "redeem:" + provided
	return mutate(s, ctx, key, func(st *state) (RedeemResult, error) {
		now := s.Now()
		u, err := assertUserUsable(st, req.UserID)
		if err != nil {
			return RedeemResult{}, err
		}
		rc, ok := findCodeByString(st, code)
		if !ok {
			return RedeemResult{}, fmt.Errorf("兑换码不存在或已失效")
		}
		v := validateCode(st, rc, req.UserID, now)
		if !v.Redeemable {
			return RedeemResult{}, fmt.Errorf("%s", v.Reason)
		}

		// 原子占用一次全局次数。
		if rc.MaxRedemptions > 0 && rc.RedemptionCount >= rc.MaxRedemptions {
			return RedeemResult{}, fmt.Errorf("兑换码次数已耗尽")
		}
		rc.RedemptionCount++

		// 充值点数到用户账户。
		a := getOrCreateAccount(st, req.UserID, u.BillingScope, now)
		if a.Status != StatusActive {
			return RedeemResult{}, fmt.Errorf("用户点数账户状态为 %q，不允许入账", a.Status)
		}
		delta := rc.DenominationMicro
		a.BalanceMicro += delta
		a.TotalGrantedMicro += delta
		a.UpdatedAt = now

		appendLedger(st, &LedgerEntry{
			UserID: req.UserID, BillingScope: a.BillingScope,
			DeltaMicro: delta, BalanceAfterMicro: a.BalanceMicro,
			FrozenAfterMicro: a.FrozenMicro, ReasonType: ReasonRedeemCode,
			Operator: req.Operator, Remark: fmt.Sprintf("兑换码: %s", rc.Code),
		}, now)
		usage := &RedeemUsage{
			ID: contract.NewID(), CodeID: rc.ID, Code: rc.Code, UserID: req.UserID,
			DeltaMicro: delta, BalanceAfterMicro: a.BalanceMicro,
			UsedAt: now, IdempotencyKey: provided,
		}
		st.Usages = append(st.Usages, usage)

		if rc.MaxRedemptions > 0 && rc.RedemptionCount >= rc.MaxRedemptions {
			rc.Status = StatusExhausted
		}
		return RedeemResult{
			Success: true, CodeID: rc.ID, Code: rc.Code, CodeType: rc.CodeType,
			CreditAmountMicro: delta, CreditAmountText: formatPoints(delta),
			NewBalanceMicro: a.BalanceMicro, BalanceText: formatPoints(a.BalanceMicro),
			UsageID: usage.ID,
		}, nil
	})
}

// RedeemCodeQuery 兑换码列表查询条件。
type RedeemCodeQuery struct {
	BatchID  string `json:"batch_id"`
	Status   string `json:"status"`
	CodeType string `json:"code_type"`
	Limit    int    `json:"limit"`
	Offset   int    `json:"offset"`
}

// RedeemCodeView 列表项，附带使用记录数与面额展示值。
type RedeemCodeView struct {
	RedeemCode
	UsageCount       int64  `json:"usage_count"`
	DenominationText string `json:"denomination_text"`
	Remaining        int64  `json:"remaining"` // -1 表示不限
}

func redeemCodeView(st *state, rc *RedeemCode) RedeemCodeView {
	v := RedeemCodeView{
		RedeemCode:       clone(*rc),
		UsageCount:       countCodeUsages(st, rc.ID, ""),
		DenominationText: formatPoints(rc.DenominationMicro),
		Remaining:        -1,
	}
	if rc.MaxRedemptions > 0 {
		v.Remaining = rc.MaxRedemptions - rc.RedemptionCount
		if v.Remaining < 0 {
			v.Remaining = 0
		}
	}
	return v
}

// ListRedeemCodes 列出兑换码，按创建时间倒序。
func (s *Service) ListRedeemCodes(ctx context.Context, q RedeemCodeQuery) ([]RedeemCodeView, error) {
	return view(s, ctx, func(st *state) ([]RedeemCodeView, error) {
		rows := make([]*RedeemCode, 0, len(st.Codes))
		for _, rc := range st.Codes {
			if q.BatchID != "" && rc.BatchID != q.BatchID {
				continue
			}
			if q.Status != "" && rc.Status != q.Status {
				continue
			}
			if q.CodeType != "" && rc.CodeType != q.CodeType {
				continue
			}
			rows = append(rows, rc)
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
				return rows[i].ID > rows[j].ID
			}
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		})
		if q.Offset > 0 {
			if q.Offset >= len(rows) {
				return []RedeemCodeView{}, nil
			}
			rows = rows[q.Offset:]
		}
		limit := q.Limit
		if limit <= 0 {
			limit = 100
		}
		if limit > 500 {
			limit = 500
		}
		out := make([]RedeemCodeView, 0, len(rows))
		for _, rc := range rows {
			if len(out) >= limit {
				break
			}
			out = append(out, redeemCodeView(st, rc))
		}
		return out, nil
	})
}

// RedeemCodeDetail 兑换码详情（含使用记录）。
type RedeemCodeDetail struct {
	RedeemCodeView
	Usages []RedeemUsage `json:"usages"`
}

// GetRedeemCodeDetail 按 ID 或码字符串读取详情。
func (s *Service) GetRedeemCodeDetail(ctx context.Context, idOrCode string) (RedeemCodeDetail, error) {
	return view(s, ctx, func(st *state) (RedeemCodeDetail, error) {
		rc, ok := st.Codes[idOrCode]
		if !ok {
			rc, ok = findCodeByString(st, idOrCode)
		}
		if !ok {
			return RedeemCodeDetail{}, fmt.Errorf("兑换码 %q 不存在", idOrCode)
		}
		usages := make([]RedeemUsage, 0)
		for _, u := range st.Usages {
			if u.CodeID == rc.ID {
				usages = append(usages, clone(*u))
			}
		}
		sort.Slice(usages, func(i, j int) bool { return usages[i].UsedAt.After(usages[j].UsedAt) })
		return RedeemCodeDetail{RedeemCodeView: redeemCodeView(st, rc), Usages: usages}, nil
	})
}

// RevokeRedeemCode 作废兑换码（已核销记录保留，不回滚余额）。
func (s *Service) RevokeRedeemCode(ctx context.Context, id, operator, idem string) (RedeemCodeView, error) {
	key := idemKey("redeem_revoke", idem)
	return mutate(s, ctx, key, func(st *state) (RedeemCodeView, error) {
		rc, ok := st.Codes[id]
		if !ok {
			return RedeemCodeView{}, fmt.Errorf("兑换码 %q 不存在", id)
		}
		now := s.Now()
		rc.Status = StatusRevoked
		rc.RevokedAt = &now
		if operator != "" {
			rc.Remark += fmt.Sprintf("（作废操作者 %s）", operator)
		}
		return redeemCodeView(st, rc), nil
	})
}

// ListBatches 列出批次，按创建时间倒序。
func (s *Service) ListBatches(ctx context.Context) ([]RedeemBatch, error) {
	return view(s, ctx, func(st *state) ([]RedeemBatch, error) {
		rows := make([]*RedeemBatch, 0, len(st.Batches))
		for _, b := range st.Batches {
			rows = append(rows, b)
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
				return rows[i].ID > rows[j].ID
			}
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		})
		out := make([]RedeemBatch, 0, len(rows))
		for _, b := range rows {
			out = append(out, clone(*b))
		}
		return out, nil
	})
}

// GetBatch 读取批次。
func (s *Service) GetBatch(ctx context.Context, id string) (RedeemBatch, error) {
	return view(s, ctx, func(st *state) (RedeemBatch, error) {
		b, ok := st.Batches[id]
		if !ok {
			return RedeemBatch{}, fmt.Errorf("批次 %q 不存在", id)
		}
		return clone(*b), nil
	})
}

// RedeemUsageQuery 使用记录查询条件。
type RedeemUsageQuery struct {
	CodeID string `json:"code_id"`
	UserID string `json:"user_id"`
	Limit  int    `json:"limit"`
}

// ListRedeemUsages 列出核销使用记录，按时间倒序。
func (s *Service) ListRedeemUsages(ctx context.Context, q RedeemUsageQuery) ([]RedeemUsage, error) {
	return view(s, ctx, func(st *state) ([]RedeemUsage, error) {
		rows := make([]*RedeemUsage, 0)
		for _, u := range st.Usages {
			if q.CodeID != "" && u.CodeID != q.CodeID {
				continue
			}
			if q.UserID != "" && u.UserID != q.UserID {
				continue
			}
			rows = append(rows, u)
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].UsedAt.Equal(rows[j].UsedAt) {
				return rows[i].ID > rows[j].ID
			}
			return rows[i].UsedAt.After(rows[j].UsedAt)
		})
		limit := q.Limit
		if limit <= 0 {
			limit = 100
		}
		if limit > 500 {
			limit = 500
		}
		out := make([]RedeemUsage, 0, len(rows))
		for _, u := range rows {
			if len(out) >= limit {
				break
			}
			out = append(out, clone(*u))
		}
		return out, nil
	})
}
