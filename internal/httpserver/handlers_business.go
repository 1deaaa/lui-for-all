package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"

	"lui-for-all/backend/internal/business"
	"lui-for-all/backend/internal/matchbox"
)

// BusinessRoute 是业务端点的一条对外契约（供主代理接线使用）。
type BusinessRoute struct {
	Method  string `json:"method"`
	Pattern string `json:"pattern"`
	Name    string `json:"name"`
	Auth    string `json:"auth"`
}

// BusinessRoutes 返回全部业务端点的接线清单。主代理把每条注册进路由分发，
// 并把 name 映射到 BusinessHandlers()[name]。所有端点均需 admin 令牌，
// 由 router 中间件统一保证；handler 内部只读取 principalFrom(r) 取得操作主体。
func BusinessRoutes() []BusinessRoute {
	add := func(m, p, n string) BusinessRoute {
		return BusinessRoute{Method: m, Pattern: p, Name: n, Auth: "admin"}
	}
	return []BusinessRoute{
		// 用户
		add("GET", "/api/business/users", "business_users_list"),
		add("POST", "/api/business/users", "business_users_create"),
		add("GET", "/api/business/users/{id}", "business_users_get"),
		add("PATCH", "/api/business/users/{id}", "business_users_update"),
		add("POST", "/api/business/users/{id}/status", "business_users_set_status"),
		add("DELETE", "/api/business/users/{id}", "business_users_delete"),
		// 点数账户与流水
		add("GET", "/api/business/credits/accounts", "business_credits_accounts"),
		add("GET", "/api/business/credits/accounts/{user_id}", "business_credits_account"),
		add("POST", "/api/business/credits/accounts/{user_id}/status", "business_credits_set_status"),
		add("GET", "/api/business/credits/ledger/{user_id}", "business_credits_ledger"),
		add("POST", "/api/business/credits/recharge", "business_credits_recharge"),
		add("POST", "/api/business/credits/adjust", "business_credits_adjust"),
		add("POST", "/api/business/credits/charge", "business_credits_charge"),
		add("POST", "/api/business/credits/freeze", "business_credits_freeze"),
		add("POST", "/api/business/credits/unfreeze", "business_credits_unfreeze"),
		add("POST", "/api/business/credits/confirm-freeze", "business_credits_confirm_freeze"),
		add("GET", "/api/business/credits/pricing/{model_id}", "business_credits_pricing"),
		// 兑换码
		add("POST", "/api/business/redeem/batches", "business_redeem_batches_create"),
		add("GET", "/api/business/redeem/batches", "business_redeem_batches_list"),
		add("POST", "/api/business/redeem/codes/generate", "business_redeem_codes_generate"),
		add("GET", "/api/business/redeem/codes", "business_redeem_codes_list"),
		add("GET", "/api/business/redeem/codes/{id}", "business_redeem_code_detail"),
		add("POST", "/api/business/redeem/validate", "business_redeem_validate"),
		add("POST", "/api/business/redeem/redeem", "business_redeem_redeem"),
		add("POST", "/api/business/redeem/codes/{id}/revoke", "business_redeem_revoke"),
		add("GET", "/api/business/redeem/usages", "business_redeem_usages"),
		// 额度发放活动
		add("POST", "/api/business/grants/campaigns", "business_grants_create"),
		add("GET", "/api/business/grants/campaigns", "business_grants_list"),
		add("GET", "/api/business/grants/campaigns/{id}", "business_grants_get"),
		add("POST", "/api/business/grants/claim", "business_grants_claim"),
		add("POST", "/api/business/grants/campaigns/{id}/revoke", "business_grants_revoke"),
		add("GET", "/api/business/grants/campaigns/{id}/recipients", "business_grants_recipients"),
		// 在线生图
		add("POST", "/api/business/image/generate", "business_image_generate"),
	}
}

// imageModelConfig 是从 matchbox 平台/模型配置解析出的生图调用参数。
type imageModelConfig struct {
	BaseURL   string
	APIKey    string
	ModelName string
	Protocol  string
}

// imageResolver 按 (platform_id, model_id) 解析模型配置里的生图协议参数。
type imageResolver func(platformID, modelID int64) (imageModelConfig, bool)

// matchboxPriceProvider 把业务包的单价查询适配到 *matchbox.Manager：
// 单价直接读 llm_platform_models 的 sys_credit_*_price_per_million 列，
// 业务包不保存、不硬编码任何单价。
type matchboxPriceProvider struct{ mgr *matchbox.Manager }

func (p matchboxPriceProvider) ResolvePrice(modelID int64) (business.Price, bool) {
	if p.mgr == nil {
		return business.Price{}, false
	}
	m, ok := p.mgr.FindModel(modelID)
	if !ok {
		return business.Price{}, false
	}
	return business.PriceFromConfig(
		m.InputPricePerMillion, m.CachedInputPricePerMillion, m.OutputPricePerMillion,
	), true
}

// parseImageProtocolFromExtraBody 从模型的 extra_body JSON 里读取生图协议适配器，
// 兼容 image_generation.adapter 与顶层 image_generation_adapter 两种写法。
func parseImageProtocolFromExtraBody(raw string) string {
	if raw == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return ""
	}
	if v, ok := m["image_generation_adapter"].(string); ok {
		return v
	}
	if sub, ok := m["image_generation"].(map[string]any); ok {
		if v, ok := sub["adapter"].(string); ok {
			return v
		}
	}
	return ""
}

// buildImageResolver 构造从 matchbox 解析生图配置的闭包。
func buildImageResolver(mgr *matchbox.Manager) imageResolver {
	return func(platformID, modelID int64) (imageModelConfig, bool) {
		if mgr == nil {
			return imageModelConfig{}, false
		}
		plat, err := mgr.GetPlatform(platformID)
		if err != nil {
			return imageModelConfig{}, false
		}
		mod, ok := mgr.FindModel(modelID)
		if !ok {
			return imageModelConfig{}, false
		}
		key, _ := mgr.DecryptedPlatformKey(platformID)
		return imageModelConfig{
			BaseURL: plat.BaseURL, APIKey: key, ModelName: mod.ModelName,
			Protocol: parseImageProtocolFromExtraBody(mod.ExtraBody),
		}, true
	}
}

// businessDeps 保存进程内唯一的业务服务、生图器与模型解析器。
// 服务持有互斥锁并共用同一份 WAL 门面，必须全局单例，避免并发写入各写各的。
var businessDeps = struct {
	sync.RWMutex
	svc     *business.Service
	gen     *business.Generator
	resolve imageResolver
}{}

// ConfigureBusiness 注入业务依赖（进程启动或测试时调用一次）。
// gen/resolve 为空时保留已注入值或由调用方自行构造。
func ConfigureBusiness(svc *business.Service, gen *business.Generator, resolve imageResolver) {
	businessDeps.Lock()
	defer businessDeps.Unlock()
	businessDeps.svc = svc
	if gen != nil {
		businessDeps.gen = gen
	}
	if resolve != nil {
		businessDeps.resolve = resolve
	}
}

// InitBusiness 是 Server 上的便捷接线入口：用应用共用的 WAL 门面与 matchbox
// 模型配置构造业务服务并注入。主代理在进程启动时（例如 Handler() 开头或
// cmd/server 构造 Server 之后）调用一次即可；重复调用会按当前依赖重建，安全。
func (s *Server) InitBusiness() {
	if s == nil || s.App == nil || s.App.Store == nil {
		return
	}
	svc := business.New(s.App.Store, matchboxPriceProvider{mgr: s.Matchbox})
	ConfigureBusiness(svc, business.NewGenerator(nil), buildImageResolver(s.Matchbox))
}

func businessService() *business.Service {
	businessDeps.RLock()
	defer businessDeps.RUnlock()
	return businessDeps.svc
}

func businessGenerator() *business.Generator {
	businessDeps.RLock()
	defer businessDeps.RUnlock()
	return businessDeps.gen
}

func businessResolver() imageResolver {
	businessDeps.RLock()
	defer businessDeps.RUnlock()
	return businessDeps.resolve
}

// ---------------------------------------------------------------- handler 公共辅助

func bizErr(w http.ResponseWriter, err error) {
	writeAPIError(w, http.StatusBadRequest, err.Error())
}

func bizService(w http.ResponseWriter) (*business.Service, bool) {
	svc := businessService()
	if svc == nil {
		writeAPIError(w, http.StatusServiceUnavailable,
			"业务服务未初始化：请在进程启动时调用 (*Server).InitBusiness 或 ConfigureBusiness")
		return nil, false
	}
	return svc, true
}

func bizDecode(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := decodeBody(r, out); err != nil {
		bizErr(w, err)
		return false
	}
	return true
}

// operatorOf 读取 router  middleware 写入的主体（admin 令牌已由中间件保证）。
func operatorOf(r *http.Request) string { return principalFrom(r).Subject }

// idemOf 读取幂等键：优先 X-Idempotency-Key 头，其次 query idempotency_key。
func idemOf(r *http.Request) string {
	if k := r.Header.Get("X-Idempotency-Key"); k != "" {
		return k
	}
	return r.URL.Query().Get("idempotency_key")
}

// fillIdem 在请求体未携带幂等键时，用 HTTP 头/query 补齐。
func fillIdem(r *http.Request, provided *string) {
	if *provided == "" {
		*provided = idemOf(r)
	}
}

func queryInt(r *http.Request, key string, def int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

// ---------------------------------------------------------------- 用户 handler

func hUsersList(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.ListUsers(r.Context(), business.UserQuery{
		Role: r.URL.Query().Get("role"), Status: r.URL.Query().Get("status"),
		Limit: queryInt(r, "limit", 100), Offset: queryInt(r, "offset", 0),
	})
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

func hUsersCreate(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.CreateUserRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	out, err := svc.CreateUser(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func hUsersGet(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.GetUser(r.Context(), r.PathValue("id"))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hUsersUpdate(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.UpdateUserRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	out, err := svc.UpdateUser(r.Context(), r.PathValue("id"), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hUsersSetStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.SetUserStatusRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.Operator == "" {
		req.Operator = operatorOf(r)
	}
	out, err := svc.SetUserStatus(r.Context(), r.PathValue("id"), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hUsersDelete(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.DeleteUser(r.Context(), r.PathValue("id"), idemOf(r))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------- 点数 handler

func hCreditsAccounts(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.ListAccounts(r.Context())
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

func hCreditsAccount(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.GetAccount(r.Context(), r.PathValue("user_id"), r.URL.Query().Get("billing_scope"))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hCreditsLedger(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.ListLedger(r.Context(), business.LedgerQuery{
		UserID: r.PathValue("user_id"), BillingScope: r.URL.Query().Get("billing_scope"),
		ReasonType: r.URL.Query().Get("reason_type"), Limit: queryInt(r, "limit", 50),
	})
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ledger": out})
}

func hCreditsRecharge(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.RechargeRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.Operator == "" {
		req.Operator = operatorOf(r)
	}
	out, err := svc.Recharge(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hCreditsAdjust(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.AdjustRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.Operator == "" {
		req.Operator = operatorOf(r)
	}
	out, err := svc.Adjust(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hCreditsCharge(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.ChargeRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.Operator == "" {
		req.Operator = operatorOf(r)
	}
	out, err := svc.Charge(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hCreditsFreeze(w http.ResponseWriter, r *http.Request, confirm, unfreeze bool) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.FreezeRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.Operator == "" {
		req.Operator = operatorOf(r)
	}
	var (
		out business.AccountView
		err error
	)
	switch {
	case confirm:
		out, err = svc.ConfirmFreeze(r.Context(), req)
	case unfreeze:
		out, err = svc.Unfreeze(r.Context(), req)
	default:
		out, err = svc.Freeze(r.Context(), req)
	}
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hCreditsSetStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.SetAccountStatusRequest
	if !bizDecode(w, r, &req) {
		return
	}
	// 路径 user_id 优先于 body。
	req.UserID = r.PathValue("user_id")
	fillIdem(r, &req.IdempotencyKey)
	if req.Operator == "" {
		req.Operator = operatorOf(r)
	}
	if req.BillingScope == "" {
		req.BillingScope = r.URL.Query().Get("billing_scope")
	}
	out, err := svc.SetAccountStatus(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hCreditsPricing(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	modelID, err := strconv.ParseInt(r.PathValue("model_id"), 10, 64)
	if err != nil {
		bizErr(w, err)
		return
	}
	price, ok := svc.PriceForModel(modelID)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "模型未登记价格")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"model_id": modelID, "price": price})
}

// ---------------------------------------------------------------- 兑换码 handler

func hRedeemBatchesCreate(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.CreateRedeemBatchRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.CreatedBy == "" {
		req.CreatedBy = operatorOf(r)
	}
	out, err := svc.CreateRedeemBatch(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func hRedeemBatchesList(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.ListBatches(r.Context())
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"batches": out})
}

func hRedeemCodesGenerate(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.GenerateCodesRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.CreatedBy == "" {
		req.CreatedBy = operatorOf(r)
	}
	out, err := svc.GenerateRedeemCodes(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func hRedeemCodesList(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.ListRedeemCodes(r.Context(), business.RedeemCodeQuery{
		BatchID: r.URL.Query().Get("batch_id"), Status: r.URL.Query().Get("status"),
		CodeType: r.URL.Query().Get("code_type"),
		Limit:    queryInt(r, "limit", 100), Offset: queryInt(r, "offset", 0),
	})
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": len(out), "items": out})
}

func hRedeemCodeDetail(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.GetRedeemCodeDetail(r.Context(), r.PathValue("id"))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hRedeemValidate(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var body struct {
		UserID string `json:"user_id"`
		Code   string `json:"code"`
	}
	if !bizDecode(w, r, &body) {
		return
	}
	out, err := svc.ValidateRedeemCode(r.Context(), body.UserID, body.Code)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hRedeemRedeem(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.RedeemRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.Operator == "" {
		req.Operator = operatorOf(r)
	}
	out, err := svc.Redeem(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hRedeemRevoke(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.RevokeRedeemCode(r.Context(), r.PathValue("id"), operatorOf(r), idemOf(r))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hRedeemUsages(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.ListRedeemUsages(r.Context(), business.RedeemUsageQuery{
		CodeID: r.URL.Query().Get("code_id"), UserID: r.URL.Query().Get("user_id"),
		Limit: queryInt(r, "limit", 100),
	})
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"usages": out})
}

// ---------------------------------------------------------------- 活动 handler

func hGrantsCreate(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.CreateCampaignRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.CreatedBy == "" {
		req.CreatedBy = operatorOf(r)
	}
	out, err := svc.CreateCampaign(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func hGrantsList(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.ListCampaigns(r.Context(), queryInt(r, "limit", 100))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"campaigns": out})
}

func hGrantsGet(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.GetCampaign(r.Context(), r.PathValue("id"))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hGrantsClaim(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	var req business.ClaimRequest
	if !bizDecode(w, r, &req) {
		return
	}
	fillIdem(r, &req.IdempotencyKey)
	if req.Operator == "" {
		req.Operator = operatorOf(r)
	}
	out, err := svc.ClaimCampaign(r.Context(), req)
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hGrantsRevoke(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.RevokeCampaign(r.Context(), r.PathValue("id"), idemOf(r))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func hGrantsRecipients(w http.ResponseWriter, r *http.Request) {
	svc, ok := bizService(w)
	if !ok {
		return
	}
	out, err := svc.ListRecipients(r.Context(), r.PathValue("id"))
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recipients": out})
}

// ---------------------------------------------------------------- 生图 handler

func hImageGenerate(w http.ResponseWriter, r *http.Request) {
	gen := businessGenerator()
	if gen == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "生图器未初始化：请调用 (*Server).InitBusiness")
		return
	}
	var body struct {
		BaseURL    string         `json:"base_url"`
		APIKey     string         `json:"api_key"`
		ModelName  string         `json:"model_name"`
		Protocol   string         `json:"protocol"`
		Extra      map[string]any `json:"extra"`
		ModelID    int64          `json:"model_id"`
		PlatformID int64          `json:"platform_id"`
		Prompt     string         `json:"prompt"`
		Size       string         `json:"size"`
		References []string       `json:"references"`
	}
	if !bizDecode(w, r, &body) {
		return
	}

	// 给出 platform_id/model_id 且未显式传配置时，从 matchbox 模型配置解析。
	if body.PlatformID > 0 && body.ModelID > 0 {
		if resolve := businessResolver(); resolve != nil {
			if cfg, ok := resolve(body.PlatformID, body.ModelID); ok {
				if body.BaseURL == "" {
					body.BaseURL = cfg.BaseURL
				}
				if body.APIKey == "" {
					body.APIKey = cfg.APIKey
				}
				if body.ModelName == "" {
					body.ModelName = cfg.ModelName
				}
				if body.Protocol == "" {
					body.Protocol = cfg.Protocol
				}
			}
		}
	}

	protocol := business.ImageProtocol(body.Protocol)
	if body.Protocol != "" {
		p, ok := business.NormalizeImageProtocol(body.Protocol)
		if !ok {
			bizErr(w, &business.ImageGenerationError{Op: "协议", Detail: "未识别的生图协议 " + body.Protocol})
			return
		}
		protocol = p
	}
	cfg := business.ImageConfig{
		BaseURL: body.BaseURL, APIKey: body.APIKey, ModelName: body.ModelName,
		Protocol: protocol, Extra: body.Extra,
		ModelID: body.ModelID, PlatformID: body.PlatformID,
	}
	out, err := gen.Generate(r.Context(), cfg, business.ImageRequest{
		Prompt: body.Prompt, Size: body.Size, RawReferences: body.References,
	})
	if err != nil {
		bizErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------- 端点表

var (
	businessHandlersOnce sync.Once
	businessHandlersMap  map[string]http.HandlerFunc
)

// BusinessHandlers 返回业务端点名 → HTTP handler 的映射，供主代理接进路由分发。
// 所有 handler 需要 admin 令牌的部分由 router 中间件统一保证；handler 内只读取
// principalFrom(r) 取得操作主体（见 operatorOf）。
func BusinessHandlers() map[string]http.HandlerFunc {
	businessHandlersOnce.Do(func() {
		m := map[string]http.HandlerFunc{
			"business_users_list":       hUsersList,
			"business_users_create":     hUsersCreate,
			"business_users_get":        hUsersGet,
			"business_users_update":     hUsersUpdate,
			"business_users_set_status": hUsersSetStatus,
			"business_users_delete":     hUsersDelete,

			"business_credits_accounts":       hCreditsAccounts,
			"business_credits_account":        hCreditsAccount,
			"business_credits_ledger":         hCreditsLedger,
			"business_credits_recharge":       hCreditsRecharge,
			"business_credits_adjust":         hCreditsAdjust,
			"business_credits_charge":         hCreditsCharge,
			"business_credits_freeze":         func(w http.ResponseWriter, r *http.Request) { hCreditsFreeze(w, r, false, false) },
			"business_credits_unfreeze":       func(w http.ResponseWriter, r *http.Request) { hCreditsFreeze(w, r, false, true) },
			"business_credits_confirm_freeze": func(w http.ResponseWriter, r *http.Request) { hCreditsFreeze(w, r, true, false) },
			"business_credits_set_status":     hCreditsSetStatus,
			"business_credits_pricing":        hCreditsPricing,

			"business_redeem_batches_create": hRedeemBatchesCreate,
			"business_redeem_batches_list":   hRedeemBatchesList,
			"business_redeem_codes_generate": hRedeemCodesGenerate,
			"business_redeem_codes_list":     hRedeemCodesList,
			"business_redeem_code_detail":    hRedeemCodeDetail,
			"business_redeem_validate":       hRedeemValidate,
			"business_redeem_redeem":         hRedeemRedeem,
			"business_redeem_revoke":         hRedeemRevoke,
			"business_redeem_usages":         hRedeemUsages,

			"business_grants_create":     hGrantsCreate,
			"business_grants_list":       hGrantsList,
			"business_grants_get":        hGrantsGet,
			"business_grants_claim":      hGrantsClaim,
			"business_grants_revoke":     hGrantsRevoke,
			"business_grants_recipients": hGrantsRecipients,

			"business_image_generate": hImageGenerate,
		}
		businessHandlersMap = m
	})
	return businessHandlersMap
}

// ValidateBusinessRoutes 校验接线清单里的每个 name 都有对应 handler，
// 防止路由表与实现漂移。主代理接线后可调用一次做自检。
func ValidateBusinessRoutes() error {
	handlers := BusinessHandlers()
	missing := make([]string, 0)
	for _, rt := range BusinessRoutes() {
		if _, ok := handlers[rt.Name]; !ok {
			missing = append(missing, rt.Name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("业务端点缺少 handler: %v", missing)
	}
	return nil
}
