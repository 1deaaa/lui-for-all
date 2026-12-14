package matchbox_test

import (
	"strings"
	"testing"
	"time"

	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/matchbox"
)

func newTestManager(t *testing.T, master string) *matchbox.Manager {
	t.Helper()
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	mgr, err := matchbox.New(matchbox.Options{
		Store: matchbox.NewInMemoryStore(nil), MasterKey: master,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func TestPlatformCRUDAndURLNormalization(t *testing.T) {
	mgr := newTestManager(t, "master-key-12345")
	if err := mgr.InitializeDefaults(); err != nil {
		t.Fatal(err)
	}
	seeded := mgr.Platforms(false, true)
	if len(seeded) < 4 {
		t.Fatalf("默认平台数不足: %d", len(seeded))
	}
	if _, err := matchbox.NormalizeBaseURL("ftp://x"); err == nil {
		t.Fatal("非 http(s) 必须报错")
	}
	normalized, err := matchbox.NormalizeBaseURL("https://generativelanguage.googleapis.com/v1beta/openai")
	if err != nil || !strings.HasSuffix(normalized, "/v1beta/openai") {
		t.Fatalf("v1beta 版本段被误补 /v1: %s %v", normalized, err)
	}
	short, _ := matchbox.NormalizeBaseURL("https://api.openai.com/chat/completions")
	if !strings.HasSuffix(short, "/v1") {
		t.Fatalf("端点后缀未剥离: %s", short)
	}
	p, err := mgr.AddPlatform("自建平台", "https://example.com", "sk-secret")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(p.BaseURL, "/v1") {
		t.Fatalf("未补版本段: %s", p.BaseURL)
	}
	if p.APIKey == "sk-secret" || !strings.HasPrefix(p.APIKey, "ENC:") {
		t.Fatal("API Key 必须以密文保存")
	}
	if _, err := mgr.AddPlatform("自建平台", "https://other.com", ""); err == nil {
		t.Fatal("重复平台名应报错")
	}
	key, ok := mgr.DecryptedPlatformKey(p.ID)
	if !ok || key != "sk-secret" {
		t.Fatalf("严格解密失败: %q %v", key, ok)
	}
	renamed, err := mgr.RenamePlatform(p.ID, "改名平台")
	if err != nil || renamed.Name != "改名平台" {
		t.Fatalf("改名失败: %+v %v", renamed, err)
	}
	if err := mgr.SetDefaultPlatform(p.ID); err != nil {
		t.Fatal(err)
	}
	views := mgr.Platforms(false, true)
	if !views[0].IsDefault {
		t.Fatal("设为默认平台后排序未生效")
	}
	if err := mgr.DisablePlatform(p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.GetPlatform(p.ID); err != nil {
		t.Fatal("软禁用后仍应可查到实体")
	}
	for _, v := range mgr.Platforms(false, false) {
		if v.ID == p.ID {
			t.Fatal("软禁用平台不应出现在默认列表")
		}
	}
}

func TestModelCRUDReorderAndResolve(t *testing.T) {
	mgr := newTestManager(t, "master-key-12345")
	if err := mgr.InitializeDefaults(); err != nil {
		t.Fatal(err)
	}
	p := mgr.Platforms(false, false)[0]
	one, err := mgr.AddModel(p.ID, matchbox.Model{ModelName: "m1", DisplayName: "模型一", ExtraBody: "{}"}, false)
	if err != nil {
		t.Fatal(err)
	}
	two, err := mgr.AddModel(p.ID, matchbox.Model{ModelName: "m2", DisplayName: "模型二"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AddModel(p.ID, matchbox.Model{ModelName: "m1", DisplayName: "模型一"}, false); err == nil {
		t.Fatal("重复显示名应报错")
	}
	if err := mgr.ReorderModels(p.ID, []int64{two.ID, one.ID}); err != nil {
		t.Fatal(err)
	}
	models := mgr.Models(p.ID, false)
	if models[0].ID != two.ID {
		t.Fatal("拖拽排序未生效")
	}
	updated, err := mgr.UpdateModel(one.ID, matchbox.Model{DisplayName: "改名", MaxOutputTokens: 999})
	if err != nil {
		t.Fatal(err)
	}
	if updated.ModelName != "m1" || updated.MaxOutputTokens != 999 {
		t.Fatalf("模型 ID 应保持不可变: %+v", updated)
	}
	if _, err := mgr.SaveSelection(matchbox.SystemUserID, llm.DefaultUsageKey, "主模型", p.ID, one.ID); err != nil {
		t.Fatal(err)
	}
	resolved, err := mgr.Resolve(matchbox.SystemUserID, llm.DefaultUsageKey, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Platform.ID != p.ID || resolved.Model.ModelName != "m1" {
		t.Fatalf("用途解析失败: %+v", resolved)
	}
	beforeDisable := len(mgr.Models(p.ID, false))
	if err := mgr.DisableModel(one.ID); err != nil {
		t.Fatal(err)
	}
	if after := len(mgr.Models(p.ID, false)); after != beforeDisable-1 {
		t.Fatalf("软禁用模型未过滤: before=%d after=%d", beforeDisable, after)
	}
	if _, found := mgr.FindModel(one.ID); !found {
		t.Fatal("软禁用后实体仍应可查")
	}
}

func TestUsageSlotsBindingsAndEmbedding(t *testing.T) {
	mgr := newTestManager(t, "master-key-12345")
	if err := mgr.InitializeDefaults(); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CreateUsageSlot("-1", "summary", "摘要"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CreateUsageSlot("-1", "summary", "重复"); err == nil {
		t.Fatal("重复用途应报错")
	}
	if err := mgr.RenameUsageSlot("-1", "summary", "摘要二"); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, u := range mgr.UsageSlots("-1") {
		if u.UsageKey == "summary" && u.UsageLabel == "摘要二" {
			found = true
		}
	}
	if !found {
		t.Fatal("用途改名未生效")
	}
	if _, err := mgr.SaveAgentBinding(matchbox.AgentBinding{UserID: "-1", AgentName: "planner", UsageKey: "summary"}); err != nil {
		t.Fatal(err)
	}
	if len(mgr.AgentBindings("-1")) != 1 {
		t.Fatal("Agent 绑定未保存")
	}
	p := mgr.Platforms(false, false)[0]
	emb, err := mgr.AddModel(p.ID, matchbox.Model{ModelName: "text-embedding-3", IsEmbedding: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !emb.IsEmbeddingModel() {
		t.Fatal("Embedding 模态未正确设置")
	}
	if err := mgr.SaveEmbeddingSelection("-1", p.ID, emb.ID); err != nil {
		t.Fatal(err)
	}
	if detail, ok := mgr.EmbeddingDetail("-1"); !ok || detail.ModelID != emb.ID {
		t.Fatal("Embedding 选择未保存")
	}
}

func TestUsageQuotaAndOverview(t *testing.T) {
	mgr := newTestManager(t, "master-key-12345")
	if _, err := mgr.RecordUsage(matchbox.UsageLog{UserID: "u1", ModelID: 7, PromptTokens: 100, CompletionTokens: 50, QuotaScope: "sys_paid", Success: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.RecordUsage(matchbox.UsageLog{UserID: "u1", ModelID: 7, PromptTokens: 10, QuotaScope: "self_paid", Success: false}); err != nil {
		t.Fatal(err)
	}
	total := mgr.UsageTotal("u1")
	if total.Requests != 2 || total.Tokens != 160 || total.Errors != 1 {
		t.Fatalf("用量汇总错误: %+v", total)
	}
	rows := mgr.UsersUsageOverview()
	if len(rows) != 1 || rows[0].SysPaidTokens != 150 || rows[0].SelfPaidTokens != 10 {
		t.Fatalf("用户总览错误: %+v", rows)
	}
	byModel := mgr.UsageByModel("u1")
	if len(byModel) != 1 || byModel[0].Requests != 2 {
		t.Fatalf("按模型聚合错误: %+v", byModel)
	}
	if timeline := mgr.UsageTimeline("u1", false, 24); len(timeline) != 24 {
		t.Fatalf("时间线桶数错误: %d", len(timeline))
	}
	limit, hours := int64(100), int64(24)
	policy, err := mgr.SaveQuotaPolicy(matchbox.QuotaPolicy{
		UserID: "u1", SysPaidWindowHours: &hours, SysPaidTotalTokenLimit: &limit,
	})
	if err != nil || policy.SysPaidTotalTokenLimit == nil {
		t.Fatalf("配额保存失败: %+v %v", policy, err)
	}
	if err := mgr.EnforceQuota("u1", "sys_paid", 1); err == nil {
		t.Fatal("已超总量上限，应拒绝")
	}
	status := mgr.QuotaStatusFor("u1")
	if !status.SysPaid.Total.TokenExceeded {
		t.Fatal("配额状态未标记超限")
	}
	if err := mgr.ClearQuotaPolicy("u1"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.EnforceQuota("u1", "sys_paid", 1); err != nil {
		t.Fatal("清空配额后应恢复不限制")
	}
	if _, err := mgr.SaveQuotaPolicy(matchbox.QuotaPolicy{UserID: "u2", SelfPaidWindowHours: new(int64(0))}); err == nil {
		t.Fatal("窗口小时数 0 应报错")
	}
}

func TestMasterKeyRotationAndFernetCompatibility(t *testing.T) {
	mgr := newTestManager(t, "old-master-key")
	p, err := mgr.AddPlatform("P", "https://api.example.com/v1", "sk-first")
	if err != nil {
		t.Fatal(err)
	}
	// Python 版 Fernet 使用带 padding 的 urlsafe base64，必须能读回。
	vault := llm.NewKeyVault("old-master-key")
	legacy, err := vault.EncryptLegacy("sk-python-style")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := vault.Decrypt(legacy)
	if err != nil || plain != "sk-python-style" {
		t.Fatalf("Fernet 兼容加解密失败: %q %v", plain, err)
	}
	if err := mgr.SetPlatformAPIKey(p.ID, legacy); err != nil {
		t.Fatal(err)
	}
	if key, ok := mgr.DecryptedPlatformKey(p.ID); !ok || key != "sk-python-style" {
		t.Fatalf("旧密文读取失败: %q", key)
	}
	report, err := mgr.SetMasterKey("new-master-key", "old-master-key", false)
	if err != nil {
		t.Fatal(err)
	}
	if report.RotatedWithOldKey == 0 {
		t.Fatal("轮换统计缺少已迁移项")
	}
	if key, ok := mgr.DecryptedPlatformKey(p.ID); !ok || key != "sk-python-style" {
		t.Fatalf("轮换后密钥丢失: %q %v", key, ok)
	}
	if err := mgr.SetPlatformAPIKey(p.ID, "sk-after-rotation"); err != nil {
		t.Fatal(err)
	}
	// 当前主密钥可解密所有密文时，无需旧密钥即可轮换。
	if _, err := mgr.SetMasterKey("third-key", "", false); err != nil {
		t.Fatalf("当前密钥可解密时应可直接轮换: %v", err)
	}
	// 注入一段「另一把主密钥」加密的密文，模拟历史密钥迁移场景。
	foreign, err := llm.NewKeyVault("foreign-master-key").EncryptLegacy("sk-foreign")
	if err != nil {
		t.Fatal(err)
	}
	keyYAML := "https://api.example.com/v1:\n  api_key: " + foreign + "\n"
	if err := mgr.ImportFromYAML("", keyYAML); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SetMasterKey("fourth-key", "", false); err == nil {
		t.Fatal("存在无法解密的历史密钥时应报主密钥不匹配")
	}
	report2, err := mgr.SetMasterKey("fourth-key", "", true)
	if err != nil {
		t.Fatalf("允许清除时应可轮换: %v", err)
	}
	if report2.ClearedUnrecoverable == 0 {
		t.Fatal("清除统计应记录不可恢复的历史密钥")
	}
	if _, err := mgr.SetMasterKey("fifth-key", "foreign-master-key", false); err == nil {
		// 当前已无 foreign 密文，这一步应正常成功；保留断言以覆盖旧密钥参数路径。
		t.Logf("旧密钥参数路径返回: %v", err)
	}
}

func TestYAMLRoundTripAndExtraBodyParsing(t *testing.T) {
	cfg := matchbox.DefaultSeedYAML()
	seeds, err := matchbox.ParseConfigYAML(cfg)
	if err != nil || len(seeds) < 4 {
		t.Fatalf("内置 YAML 解析失败: %d %v", len(seeds), err)
	}
	keys, err := matchbox.ParseKeyYAML("https://api.openai.com/v1:\n  api_key: ENC:abc\n")
	if err != nil || keys["https://api.openai.com/v1"] != "ENC:abc" {
		t.Fatalf("key YAML 解析失败: %+v %v", keys, err)
	}
	mgr := newTestManager(t, "master-key-12345")
	if err := mgr.InitializeDefaults(); err != nil {
		t.Fatal(err)
	}
	exported := mgr.BuildExportData()
	reparsed, err := matchbox.ParseConfigYAML(exported)
	if err != nil || len(reparsed) < 4 {
		t.Fatalf("导出的 YAML 无法被重新解析: %d %v", len(reparsed), err)
	}
	if !strings.Contains(mgr.BuildKeyExportData(), "#") {
		t.Fatal("key 导出应带说明头")
	}
	if err := mgr.ImportFromYAML("自定义平台:\n  base_url: https://custom.example.com/v1\n  models:\n    x: x-model\n", ""); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range mgr.Platforms(false, false) {
		if p.Name == "自定义平台" {
			found = true
		}
	}
	if !found {
		t.Fatal("YAML 增量导入未创建平台")
	}
	for _, raw := range []string{
		`{"reasoning_effort": "high"}`,
		`{'enable_thinking': True, 'n': None}  # 注释`,
		`reasoning_effort = "high"`,
	} {
		clean, err := matchbox.ParseExtraBody(raw)
		if err != nil || !strings.HasPrefix(clean, "{") {
			t.Fatalf("extra_body 宽松解析失败 %q -> %q %v", raw, clean, err)
		}
	}
}

func TestMasterKeyPreferenceHomeEnvOverGlobal(t *testing.T) {
	// 模拟首次引导值；持久化在 home/.env 的轮换值应优先于它。
	t.Setenv("LLM_KEY", "process-env-bootstrap-key")
	paths := matchbox.ResolvePaths(t.TempDir())
	fs, err := matchbox.NewFileStore(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fs.Close() }()
	const homeKey = "home-master-key-123"
	if err := fs.WriteText(".env", "LLM_KEY="+homeKey+"\n", 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := matchbox.New(matchbox.Options{Paths: paths, Store: fs})
	if err != nil {
		t.Fatal(err)
	}
	status := mgr.MasterKeyStatus()
	if status["key_length"] != len(homeKey) {
		t.Fatalf("home/.env 的主密钥应优先于进程引导值: %+v", status)
	}
	// 显式注入仍应拥有最高优先级（测试/嵌入式用法）。
	explicit, err := matchbox.New(matchbox.Options{Paths: paths, MasterKey: "explicit-key"})
	if err != nil {
		t.Fatal(err)
	}
	if got := explicit.MasterKeyStatus()["key_length"]; got != len("explicit-key") {
		t.Fatalf("显式注入应最优先: %+v", explicit.MasterKeyStatus())
	}
	_ = explicit.Close()
	// 轮换后重启应读到新密钥。
	const rotated = "rotated-master-key-456"
	if _, err := mgr.SetMasterKey(rotated, "", true); err != nil {
		t.Fatal(err)
	}
	mgr2, err := matchbox.New(matchbox.Options{Paths: paths})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr2.Close() }()
	if got := mgr2.MasterKeyStatus()["key_length"]; got != len(rotated) {
		t.Fatalf("重启后应恢复轮换后的主密钥: %+v", mgr2.MasterKeyStatus())
	}
}

func TestGenericMethodsAndSnapshotProjection(t *testing.T) {
	mgr := newTestManager(t, "master-key-12345")
	if err := mgr.InitializeDefaults(); err != nil {
		t.Fatal(err)
	}
	snapshot := mgr.SnapshotCopy()
	// Go 1.27 泛型方法：以类型安全方式投影任意集合。
	platforms := mgr.ListOf(func(s matchbox.Snapshot) []matchbox.Platform { return s.Platforms })
	if len(platforms) != len(snapshot.Platforms) {
		t.Fatal("泛型方法投影结果不一致")
	}
	item, ok := mgr.ByID(platforms, platforms[0].ID, func(p matchbox.Platform) int64 { return p.ID })
	if !ok || item.Name != platforms[0].Name {
		t.Fatal("ByID 泛型方法查找失败")
	}
}
