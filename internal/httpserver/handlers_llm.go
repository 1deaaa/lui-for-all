package httpserver

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/matchbox"
)

// 本文件实现原版 api/llm_status.py 的全部 20 个端点。
// 与 Python 版一致：所有管理能力都走同一个 Manager；Go 版进一步让 Fyne GUI
// 也复用该 Manager，消除了原版「GUI 直连 DB / REST 走 AIManager」的双写漂移。

func (s *Server) requireMatchbox(w http.ResponseWriter) (*matchbox.Manager, bool) {
	if s.Matchbox == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "LLM 配置中心未初始化"})
		return nil, false
	}
	return s.Matchbox, true
}

func (s *Server) llmHTTPClient() *http.Client {
	if s.HTTPClient != nil {
		return s.HTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// llmTestPayload 是探测 / 连通测试 / 测速共用的请求体。
// 前后端契约（API_REFERENCE 的 TestPayload）使用 llm_* 前缀字段，
// 同时兼容旧字段名 base_url / api_key / model_id，避免字段名不一致时
// 后端静默忽略用户填的 Key、向上游发出无鉴权请求并误报 502。
type llmTestPayload struct {
	BaseURL   string `json:"llm_api_base"`
	BaseURL2  string `json:"base_url"`
	APIKey    string `json:"llm_api_key"`
	APIKey2   string `json:"api_key"`
	Model     string `json:"llm_model_id"`
	Model2    string `json:"model_id"`
	ExtraBody string `json:"llm_extra_body"`
	Embedding bool   `json:"embedding"`
	Plain     bool   `json:"use_plain_key"`
}

// normalized 归一化双字段：优先取 llm_* 前缀字段，空时回退旧字段名。
func (p llmTestPayload) normalized() (baseURL, apiKey, model string) {
	baseURL = p.BaseURL
	if baseURL == "" {
		baseURL = p.BaseURL2
	}
	apiKey = p.APIKey
	if apiKey == "" {
		apiKey = p.APIKey2
	}
	model = p.Model
	if model == "" {
		model = p.Model2
	}
	return baseURL, apiKey, model
}

func parseID(raw string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("非法的数字 ID %q", raw)
	}
	return id, nil
}

// llmStatus 是 20 个 llm-status 端点的统一分发器，逐个给出真实业务逻辑。
func (s *Server) llmStatus(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mgr, ok := s.requireMatchbox(w)
		if !ok {
			return
		}
		switch name {
		case "llm_main_get":
			s.llmMainGet(w, r, mgr)
		case "llm_main_put":
			s.llmMainPut(w, r, mgr)
		case "llm_usage_get":
			s.llmUsageGet(w, r, mgr)
		case "llm_usage_put":
			s.llmUsagePut(w, r, mgr)
		case "llm_usage_list":
			s.llmUsageList(w, r, mgr)
		case "llm_manager", "llm_manager_main_selection", "llm_manager_usage_selection":
			s.llmManager(w, r, mgr, name)
		case "llm_platform_create":
			s.llmPlatformCreate(w, r, mgr)
		case "llm_platform_update":
			s.llmPlatformUpdate(w, r, mgr)
		case "llm_platform_delete":
			s.llmPlatformDelete(w, r, mgr)
		case "llm_model_create":
			s.llmModelCreate(w, r, mgr)
		case "llm_model_update":
			s.llmModelUpdate(w, r, mgr)
		case "llm_model_delete":
			s.llmModelDelete(w, r, mgr)
		case "llm_platform_probe_sync":
			s.llmProbeAndSync(w, r, mgr)
		case "llm_probe":
			s.llmProbe(w, r, mgr)
		case "llm_test":
			s.llmTest(w, r, mgr)
		case "llm_key_status":
			writeJSON(w, http.StatusOK, mgr.MasterKeyStatus())
		case "llm_set_key":
			s.llmSetKey(w, r, mgr)
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "未知的 llm-status 端点 " + name})
		}
	}
}

// resolveUsageConfig 生成用途的 REST 视图（含解密后的 Key，仅管理端可见）。
func resolveUsageConfig(mgr *matchbox.Manager, usageKey string) map[string]any {
	slotFound := false
	var slot matchbox.UsageSlot
	for _, u := range mgr.UsageSlots(matchbox.SystemUserID) {
		if u.UsageKey == usageKey {
			slot, slotFound = u, true
			break
		}
	}
	base := map[string]any{
		"usage_key": usageKey, "usage_label": usageKey,
		"platform_id": 0, "model_id": 0,
		"llm_api_base": "", "llm_api_key": "", "llm_model_id": "", "llm_extra_body": "{}",
		"configured": slotFound && slot.PlatformID > 0 && slot.ModelID > 0,
	}
	if slotFound {
		base["usage_label"] = slot.UsageLabel
		base["platform_id"], base["model_id"] = slot.PlatformID, slot.ModelID
	}
	if !base["configured"].(bool) {
		return base
	}
	if p, err := mgr.GetPlatform(slot.PlatformID); err == nil {
		base["llm_api_base"] = p.BaseURL
		if key, ok := mgr.DecryptedPlatformKey(p.ID); ok {
			base["llm_api_key"] = key
		}
	}
	if mod, ok := mgr.FindModel(slot.ModelID); ok {
		base["llm_model_id"] = mod.ModelName
		base["llm_extra_body"] = mod.ExtraBody
		base["max_context_tokens"] = mod.MaxContextTokens
		base["max_output_tokens"] = mod.MaxOutputTokens
	}
	return base
}

func (s *Server) llmMainGet(w http.ResponseWriter, _ *http.Request, mgr *matchbox.Manager) {
	writeJSON(w, http.StatusOK, resolveUsageConfig(mgr, llm.DefaultUsageKey))
}

func (s *Server) llmMainPut(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	var body struct {
		BaseURL   string `json:"llm_api_base"`
		APIKey    string `json:"llm_api_key"`
		ModelID   string `json:"llm_model_id"`
		Model     string `json:"model"` // 兼容旧前端字段
		ExtraBody string `json:"llm_extra_body"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	modelID := body.ModelID
	if modelID == "" {
		modelID = body.Model
	}
	resp, err := s.applyUsageConfig(mgr, llm.DefaultUsageKey, "主模型", body.BaseURL, body.APIKey, modelID, body.ExtraBody, 0, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// applyUsageConfig 是 PUT /main 与 PUT /usage/{key} 共用的真实写入逻辑：
// 平台不存在则创建、模型不存在则创建、用途绑定落库、Key 加密保存。
func (s *Server) applyUsageConfig(mgr *matchbox.Manager, key, label, baseURL, apiKey, modelID, extraBody string, explicitPlatformID, explicitModelID int64) (map[string]any, error) {
	platformID, modelIDNum := explicitPlatformID, explicitModelID

	// 原版 MainModelConfig.llm_model_id 默认就是空串，PUT /main 允许只保存
	// api_key / extra_body，甚至什么都不填。设置页保存时是 Promise.all 并发提交
	// /api/settings 与 /api/llm-status/main，任何一个 400 都会让"切换演示模式"
	// 整体失败。这里沿用当前用途绑定；完全未配置则视为无操作并返回当前状态。
	if strings.TrimSpace(modelID) == "" {
		if platformID <= 0 || modelIDNum <= 0 {
			for _, u := range mgr.UsageSlots(matchbox.SystemUserID) {
				if u.UsageKey == key && u.PlatformID > 0 && u.ModelID > 0 {
					platformID, modelIDNum = u.PlatformID, u.ModelID
					break
				}
			}
		}
		if platformID <= 0 || modelIDNum <= 0 {
			return resolveUsageConfig(mgr, key), nil
		}
		if mod, ok := mgr.FindModel(modelIDNum); ok {
			modelID = mod.ModelName
		}
	}

	if platformID <= 0 && strings.TrimSpace(baseURL) != "" {
		normalized, err := matchbox.NormalizeBaseURL(baseURL)
		if err != nil {
			return nil, err
		}
		found := false
		for _, p := range mgr.Platforms(false, false) {
			if strings.EqualFold(p.BaseURL, normalized) {
				platformID, found = p.ID, true
				break
			}
		}
		if !found {
			p, err := mgr.AddPlatform("平台-"+strconv.FormatInt(time.Now().UnixNano()%100000, 10), normalized, "")
			if err != nil {
				return nil, err
			}
			platformID = p.ID
		}
	}
	if platformID <= 0 {
		return nil, fmt.Errorf("缺少可用的平台配置")
	}
	if apiKey != "" {
		if err := mgr.SetPlatformAPIKey(platformID, apiKey); err != nil {
			return nil, err
		}
	}
	cleanExtra := "{}"
	if strings.TrimSpace(extraBody) != "" {
		parsed, err := matchbox.ParseExtraBody(extraBody)
		if err != nil {
			return nil, err
		}
		cleanExtra = parsed
	}
	if modelIDNum <= 0 {
		for _, m := range mgr.Models(platformID, false) {
			if m.ModelName == modelID {
				modelIDNum = m.ID
				break
			}
		}
	}
	if modelIDNum <= 0 {
		mod, err := mgr.AddModel(platformID, matchbox.Model{
			ModelName: modelID, DisplayName: modelID, ExtraBody: cleanExtra,
		}, true)
		if err != nil {
			return nil, err
		}
		modelIDNum = mod.ID
	} else if cur, ok := mgr.FindModel(modelIDNum); ok && cur.ExtraBody != cleanExtra {
		// 原版 update_main_model_config 会把 extra_body 同步回既有模型记录；
		// 少了这一步，设置页里改 Extra Body 会看似保存成功却不生效。
		cur.ExtraBody = cleanExtra
		if _, err := mgr.UpdateModel(modelIDNum, cur); err != nil {
			return nil, err
		}
	}
	if _, err := mgr.SaveSelection(matchbox.SystemUserID, key, label, platformID, modelIDNum); err != nil {
		return nil, err
	}
	return resolveUsageConfig(mgr, key), nil
}

func (s *Server) llmUsageGet(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	key := normalizeUsageKey(r.PathValue("key"))
	writeJSON(w, http.StatusOK, resolveUsageConfig(mgr, key))
}

func (s *Server) llmUsagePut(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	key := normalizeUsageKey(r.PathValue("key"))
	var body struct {
		BaseURL    string `json:"llm_api_base"`
		APIKey     string `json:"llm_api_key"`
		ModelID    string `json:"llm_model_id"`
		ExtraBody  string `json:"llm_extra_body"`
		UsageLabel string `json:"usage_label"`
		PlatformID int64  `json:"platform_id"`
		ModelIDNum int64  `json:"model_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	label := body.UsageLabel
	if label == "" {
		label = key
	}
	resp, err := s.applyUsageConfig(mgr, key, label, body.BaseURL, body.APIKey, body.ModelID, body.ExtraBody, body.PlatformID, body.ModelIDNum)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func normalizeUsageKey(key string) string {
	if key == "" || key == "main" {
		return llm.DefaultUsageKey
	}
	if key == "reason" {
		return llm.DirectorUsageKey
	}
	return key
}

func (s *Server) llmUsageList(w http.ResponseWriter, _ *http.Request, mgr *matchbox.Manager) {
	out := map[string]any{}
	for _, key := range []string{llm.DefaultUsageKey, llm.DirectorUsageKey} {
		out[key] = map[string]any{
			"last_24h": mgr.UsageLast24h(matchbox.SystemUserID),
			"last_7d":  mgr.UsageLastWeek(matchbox.SystemUserID),
			"total":    mgr.UsageTotal(matchbox.SystemUserID),
			"config":   resolveUsageConfig(mgr, key),
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"usage": out})
}

// managerSnapshot 是 GET /manager 的响应体，也是平台增删改、用途切换、探测同步
// 成功后回传的统一快照。前端设置页以平台为管理单位：平台列表 + 平台下模型 + 用途绑定
// 必须在一次响应里齐全，否则前端只能各自猜测并出现「选了平台却没有主模型」之类断裂。
func (s *Server) managerSnapshot(mgr *matchbox.Manager) map[string]any {
	platforms := mgr.Platforms(false, true)
	models := map[string][]matchbox.Model{}
	for _, p := range platforms {
		list := mgr.Models(p.ID, false)
		if list == nil {
			list = []matchbox.Model{}
		}
		models[strconv.FormatInt(p.ID, 10)] = list
	}
	slots := mgr.UsageSlots(matchbox.SystemUserID)
	var selectedPlatformID, selectedModelID int64
	for _, slot := range slots {
		if slot.UsageKey == llm.DefaultUsageKey {
			selectedPlatformID = slot.PlatformID
			selectedModelID = slot.ModelID
			break
		}
	}
	// 未绑定主模型时默认选中首个平台，便于前端直接展示该平台的模型列表。
	if selectedPlatformID <= 0 && len(platforms) > 0 {
		selectedPlatformID = platforms[0].ID
	}
	return map[string]any{
		"platforms":            platforms,
		"models":               models,
		"usage_slots":          slots,
		"selected_platform_id": selectedPlatformID,
		"selected_model_id":    selectedModelID,
		"agent_bindings":       mgr.AgentBindings(matchbox.SystemUserID),
		"state":                mgr.State(),
		"master_key":           mgr.MasterKeyStatus(),
		"export_cfg_yaml":      mgr.BuildExportData(),
		"export_key_yaml":      mgr.BuildKeyExportData(),
	}
}

func (s *Server) llmManager(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager, name string) {
	if name != "llm_manager" {
		var body struct {
			UsageKey   string `json:"usage_key"`
			PlatformID int64  `json:"platform_id"`
			ModelID    int64  `json:"model_id"`
			UsageLabel string `json:"usage_label"`
		}
		if err := decodeBody(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		key := normalizeUsageKey(body.UsageKey)
		if name == "llm_manager_main_selection" {
			key = llm.DefaultUsageKey
		}
		if body.PlatformID <= 0 || body.ModelID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "platform_id 与 model_id 必填"})
			return
		}
		if _, err := mgr.SaveSelection(matchbox.SystemUserID, key, body.UsageLabel, body.PlatformID, body.ModelID); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "detail": err.Error()})
			return
		}
		// 回传完整快照而非仅 updated，前端可直接刷新平台/模型/绑定三者，
		// 不必再额外请求 GET /manager，也不会出现「已保存却界面未更新」。
		snap := s.managerSnapshot(mgr)
		snap["updated"] = true
		snap["usage_key"] = key
		writeJSON(w, http.StatusOK, snap)
		return
	}
	writeJSON(w, http.StatusOK, s.managerSnapshot(mgr))
}

func (s *Server) llmPlatformCreate(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	var body struct {
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	p, err := mgr.AddPlatform(body.Name, body.BaseURL, body.APIKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	snap := s.managerSnapshot(mgr)
	snap["platform"] = p
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) llmPlatformUpdate(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var body struct {
		Name        *string `json:"name"`
		BaseURL     *string `json:"base_url"`
		RechargeURL *string `json:"recharge_url"`
		APIKey      *string `json:"api_key"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	p, err := mgr.UpdatePlatform(id, matchbox.PlatformPatch{
		Name: body.Name, BaseURL: body.BaseURL, RechargeURL: body.RechargeURL,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	if body.APIKey != nil {
		if err := mgr.SetPlatformAPIKey(id, *body.APIKey); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "detail": err.Error()})
			return
		}
		p, _ = mgr.GetPlatform(id)
	}
	snap := s.managerSnapshot(mgr)
	snap["platform"] = p
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) llmPlatformDelete(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := mgr.DisablePlatform(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	snap := s.managerSnapshot(mgr)
	snap["deleted"] = true
	writeJSON(w, http.StatusOK, snap)
}

func decodeModelPayload(r *http.Request) (matchbox.Model, error) {
	var body struct {
		DisplayName      string   `json:"display_name"`
		ModelName        string   `json:"model_name"`
		ModelID          string   `json:"model_id"`
		Embedding        bool     `json:"is_embedding"`
		Temperature      *float64 `json:"temperature"`
		MaxContextTokens int      `json:"max_context_tokens"`
		MaxOutputTokens  int      `json:"max_output_tokens"`
		ExtraBody        string   `json:"extra_body"`
		InputPrice       float64  `json:"sys_credit_input_price_per_million"`
		CachedInputPrice float64  `json:"sys_credit_cached_input_price_per_million"`
		OutputPrice      float64  `json:"sys_credit_output_price_per_million"`
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
	}
	if err := decodeBody(r, &body); err != nil {
		return matchbox.Model{}, err
	}
	name := body.ModelName
	if name == "" {
		name = body.ModelID
	}
	if name == "" {
		return matchbox.Model{}, fmt.Errorf("model_name / model_id 必填")
	}
	if body.Temperature != nil && (*body.Temperature < 0.3 || *body.Temperature > 1.5) {
		return matchbox.Model{}, fmt.Errorf("temperature 必须在 0.3~1.5 之间，或不启用")
	}
	cleanExtra := "{}"
	if strings.TrimSpace(body.ExtraBody) != "" {
		parsed, err := matchbox.ParseExtraBody(body.ExtraBody)
		if err != nil {
			return matchbox.Model{}, err
		}
		cleanExtra = parsed
	}
	inModal := body.InputModalities
	outModal := body.OutputModalities
	if body.Embedding {
		outModal = []string{string(matchbox.ModalityEmbedding)}
	}
	return matchbox.Model{
		DisplayName: body.DisplayName, ModelName: name, ExtraBody: cleanExtra,
		Temperature: body.Temperature, IsEmbedding: body.Embedding,
		MaxContextTokens: body.MaxContextTokens, MaxOutputTokens: body.MaxOutputTokens,
		InputPricePerMillion: body.InputPrice, CachedInputPricePerMillion: body.CachedInputPrice,
		OutputPricePerMillion: body.OutputPrice,
		InputModalities:       inModal, OutputModalities: outModal,
	}, nil
}

func (s *Server) llmModelCreate(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	pid, err := parseID(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	in, err := decodeModelPayload(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	mod, err := mgr.AddModel(pid, in, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	snap := s.managerSnapshot(mgr)
	snap["model"] = mod
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) llmModelUpdate(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	in, err := decodeModelPayload(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	mod, err := mgr.UpdateModel(id, in)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	snap := s.managerSnapshot(mgr)
	snap["model"] = mod
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) llmModelDelete(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := mgr.DisableModel(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	snap := s.managerSnapshot(mgr)
	snap["deleted"] = true
	writeJSON(w, http.StatusOK, snap)
}

// llmProbeAndSync 探测平台 /models 并增量创建模型（token 上限一并带入）。
func (s *Server) llmProbeAndSync(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	pid, err := parseID(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	p, err := mgr.GetPlatform(pid)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	key, _ := mgr.DecryptedPlatformKey(pid)
	models, err := llm.ProbeModels(r.Context(), s.llmHTTPClient(), p.BaseURL, key, 8*time.Second)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	seeds := make([]matchbox.ModelSeed, 0, len(models))
	for _, m := range models {
		mod := matchbox.Model{
			ModelName: m.ID, DisplayName: m.ID, IsEmbedding: m.IsEmbedding,
			MaxContextTokens: m.MaxContextTokens, MaxOutputTokens: m.MaxOutputTokens,
			ExtraBody: "{}",
		}
		if m.IsEmbedding {
			mod.OutputModalities = []string{string(matchbox.ModalityEmbedding)}
		}
		seeds = append(seeds, matchbox.ModelSeed{DisplayName: m.ID, Model: mod})
	}
	created, err := mgr.SyncModels(pid, seeds)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	// 回传完整快照（含同步后的平台模型列表），前端无需再猜测选中模型。
	snap := s.managerSnapshot(mgr)
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot": snap,
		"probed":   len(models), "synced": len(created), "created": len(created), "models": created,
	})
}

// defaultLLMConfig 在请求未显式给出 base_url 时使用首个可用平台的配置，
// 让「探测当前平台」这类调用无需重复填写地址。
func defaultLLMConfig(mgr *matchbox.Manager) (string, string) {
	for _, p := range mgr.Platforms(false, false) {
		key, _ := mgr.DecryptedPlatformKey(p.ID)
		return p.BaseURL, key
	}
	return "", ""
}

func (s *Server) llmProbe(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	var body llmTestPayload
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	baseURL, apiKey, _ := body.normalized()
	if baseURL == "" {
		baseURL, apiKey = defaultLLMConfig(mgr)
	}
	if apiKey == "" && !body.Plain {
		if key, ok := mgr.DecryptedPlatformKey(platformIDByURL(mgr, baseURL)); ok {
			apiKey = key
		}
	}
	if baseURL == "" {
		writeJSON(w, http.StatusOK, map[string]any{"models": []any{}, "count": 0, "detail": "尚未配置任何平台"})
		return
	}
	models, err := llm.ProbeModels(r.Context(), s.llmHTTPClient(), baseURL, apiKey, 8*time.Second)
	if err != nil {
		// 保留 502 状态码兼容既有前端拦截逻辑，但必须同时回 detail，
		// 否则前端只会显示「Request failed with status code 502」而看不到真实原因。
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models, "count": len(models)})
}

func platformIDByURL(mgr *matchbox.Manager, base string) int64 {
	for _, p := range mgr.Platforms(false, false) {
		if strings.EqualFold(p.BaseURL, base) {
			return p.ID
		}
	}
	return 0
}

func (s *Server) llmTest(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	var body llmTestPayload
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	baseURL, apiKey, model := body.normalized()
	if baseURL == "" {
		baseURL, apiKey = defaultLLMConfig(mgr)
	}
	if apiKey == "" && !body.Plain {
		if key, ok := mgr.DecryptedPlatformKey(platformIDByURL(mgr, baseURL)); ok {
			apiKey = key
		}
	}
	if model == "" {
		if resolved, err := mgr.Resolve(matchbox.SystemUserID, llm.DefaultUsageKey, 0, 0); err == nil {
			baseURL, apiKey, model = resolved.BaseURL, resolved.APIKey, resolved.Model.ModelName
		}
	}
	if baseURL == "" || model == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": "尚未配置可测试的模型"})
		return
	}
	if body.Embedding {
		res, err := llm.TestEmbedding(r.Context(), s.llmHTTPClient(), baseURL, apiKey, model)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": err.Error(), "result": res})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
		return
	}
	res, err := llm.TestChat(r.Context(), s.llmHTTPClient(), baseURL, apiKey, model)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

// llmSpeedTest 真实消费上游 SSE，逐帧推送 first_token / update / final。
func (s *Server) llmSpeedTest(w http.ResponseWriter, r *http.Request) {
	if s.Matchbox == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "LLM 配置中心未初始化"})
		return
	}
	var body llmTestPayload
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	baseURL, apiKey, model := body.normalized()
	if baseURL == "" {
		baseURL, apiKey = defaultLLMConfig(s.Matchbox)
	}
	if apiKey == "" && !body.Plain {
		if key, ok := s.Matchbox.DecryptedPlatformKey(platformIDByURL(s.Matchbox, baseURL)); ok {
			apiKey = key
		}
	}
	if model == "" {
		resolved, err := s.Matchbox.Resolve(matchbox.SystemUserID, llm.DefaultUsageKey, 0, 0)
		if err == nil {
			baseURL, apiKey, model = resolved.BaseURL, resolved.APIKey, resolved.Model.ModelName
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "不支持 SSE", http.StatusInternalServerError)
		return
	}
	send := func(frame map[string]any) {
		raw, _ := contract.Marshal(frame)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		flusher.Flush()
	}
	firstSent := false
	_, err := llm.SpeedTest(r.Context(), s.llmHTTPClient(), baseURL, apiKey, model, func(sample llm.SpeedSample) {
		frame := map[string]any{
			"type": sample.Phase, "elapsed_ms": sample.ElapsedMS,
			"first_token_ms": sample.FirstTokenMS, "total_tokens": sample.TotalTokens,
			"content_tokens": sample.ContentTokens, "reasoning_tokens": sample.ReasoningTokens,
			"tokens_per_second": sample.TokensPerSecond,
		}
		if !firstSent && sample.FirstTokenMS > 0 {
			firstSent = true
			send(map[string]any{"type": "first_token", "latency_ms": sample.FirstTokenMS})
		}
		send(frame)
	})
	if err != nil {
		send(map[string]any{"type": "error", "message": err.Error()})
	}
}

func (s *Server) llmSetKey(w http.ResponseWriter, r *http.Request, mgr *matchbox.Manager) {
	var body struct {
		Key        string `json:"key"`
		OldKey     string `json:"old_key"`
		AllowClear bool   `json:"allow_clear_unrecoverable"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if len(body.Key) < matchbox.MinMasterKeyLength {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("LLM_KEY 长度必须 >= %d", matchbox.MinMasterKeyLength)})
		return
	}
	report, err := mgr.SetMasterKey(body.Key, body.OldKey, body.AllowClear)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": true, "rotation": report, "status": mgr.MasterKeyStatus()})
}

// 兼容原版 POST /test 的 return_json 语义：错误时也返回原始响应体。
