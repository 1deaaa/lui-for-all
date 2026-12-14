// Command server 是 Go 后端入口：serve / healthcheck / probe / routes / version。
package main

import (
	"context"
	jsonv1 "encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"syscall"
	"time"

	"lui-for-all/backend/internal/agent"
	"lui-for-all/backend/internal/app"
	"lui-for-all/backend/internal/build"
	"lui-for-all/backend/internal/business"
	"lui-for-all/backend/internal/clock"
	"lui-for-all/backend/internal/config"
	"lui-for-all/backend/internal/contract"
	"lui-for-all/backend/internal/execution"
	"lui-for-all/backend/internal/httpserver"
	"lui-for-all/backend/internal/jsonx"
	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/matchbox"
	"lui-for-all/backend/internal/mcp"
	"lui-for-all/backend/internal/observability"
	"lui-for-all/backend/internal/redact"
	"lui-for-all/backend/internal/store"
	"lui-for-all/backend/internal/store/wal"
)

const version = "1.0.0"

func main() {
	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	var err error
	switch command {
	case "serve":
		err = serve()
	case "healthcheck":
		err = healthcheck()
	case "probe":
		err = probe(os.Args[2:])
	case "routes":
		err = printRoutes()
	case "version":
		fmt.Println("lui-for-all backend", version, "(Go 1.27)")
	default:
		err = fmt.Errorf("未知子命令 %q，可用: serve | healthcheck | probe | routes | version", command)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func workspaceDir() string {
	if v := os.Getenv("LUI_WORKSPACE_DIR"); v != "" {
		return v
	}
	return "workspace"
}

func serve() error {
	cfg, err := config.Load(workspaceDir())
	if err != nil {
		return err
	}
	// 可观测性装配：未配置 OTLP 端点时 Setup 安装 no-op 并返回 ErrTelemetryDisabled，
	// 必须显式调用（此前零调用，tracer/meter 永远为 no-op）。
	shutdownTelemetry, teleErr := observability.Setup(context.Background(), cfg.OTLPEndpoint, cfg.AppName, version, true)
	if teleErr != nil && teleErr != observability.ErrTelemetryDisabled {
		return fmt.Errorf("可观测性初始化失败: %w", teleErr)
	}
	defer func() { _ = shutdownTelemetry(context.Background()) }()

	// DBPath 真实生效：WAL 文件放在 DBPath 同目录，文件名保持历史 lui-go.wal
	// 以免孤立既有数据（此前 walPath 固定 workspace/lui-go.wal，改配置的
	// lui.db 路径只决定目录、不决定文件名，属于部分假生效，现固定为真实路径）。
	// CheckpointDBPath 仅用于配置校验（检查点已统一进同一 WAL），本函数不再宣称独立落盘；
	// 如需独立检查点存储，须先扩展 store.checkpoint 的存储接口。
	walPath := filepath.Join(cfg.WorkspaceDir, "lui-go.wal")
	if cfg.DBPath != "" {
		walPath = filepath.Join(filepath.Dir(cfg.DBPath), "lui-go.wal")
	}
	engine, err := wal.Open(walPath)
	if err != nil {
		return err
	}
	defer func() { _ = engine.Close() }()
	facade := store.New(engine)
	c := clock.Real{}
	transport := execution.NewHTTPTransport(30 * time.Second)
	appSvc := app.NewService(facade, c, transport)
	authSvc := &app.AuthService{Config: cfg, Store: facade, Clock: c}
	mcpSrv := &mcp.Server{
		App: appSvc, Token: cfg.MCPAPIToken, Clock: c,
		Logger: observability.NewLogger(cfg.Debug),
		// /api/settings 修改 LUI_MCP_API_TOKEN 后立即对新的 MCP 请求生效。
		TokenFn: func() string { return cfg.Runtime().MCPAPIToken },
	}

	// 生产装配：matchbox 配置中心 → LLM 客户端 → Agentic Loop。
	// 三者与 HTTP/GUI 共用同一份持久化状态，杜绝双写漂移。
	// 不显式传 MasterKey：由 Manager 按「配置域 .env > 进程环境」解析，
	// 避免全局 workspace/.env 的引导值覆盖 GUI/REST 已轮换的主密钥。
	mgr, err := matchbox.New(matchbox.Options{
		Paths: matchbox.ResolvePaths(cfg.MatchboxHome),
	})
	if err != nil {
		return err
	}
	defer func() { _ = mgr.Close() }()
	if err := mgr.InitializeDefaults(); err != nil {
		return err
	}
	_ = mgr.SaveStateFile()

	sharedHTTP := &http.Client{Timeout: 90 * time.Second}
	llmClient := llm.NewClient()
	llmClient.HTTP = sharedHTTP
	llmClient.OnUsage = func(ctx context.Context, rec llm.UsageRecord) {
		_, _ = mgr.RecordUsage(matchbox.UsageLog{
			UserID: rec.UserID, UsageKey: rec.UsageKey, AgentName: rec.AgentName,
			ContextKey: rec.ContextKey, QuotaScope: rec.QuotaScope,
			PromptTokens: rec.PromptTokens, CompletionTokens: rec.CompletionTokens,
			TotalTokens: rec.TotalTokens, CachedPromptTokens: rec.CachedTokens,
			UsageSource: rec.Source, CacheSource: rec.CacheSource, Success: rec.Success,
		})
		// 计费闭环：sys_paid 调用按模型单价从业务账户扣费（此前只记用量不扣费，
		// 余额恒不变）。扣费失败（未登记单价/余额不足）只记日志，不阻断已完成
		// 的模型调用；self_paid 按契约只统计不扣费。
		chargeUsage(ctx, mgr, facade, rec)
	}
	resolver := func(ctx context.Context, usageKey string) (llm.ChatRequest, error) {
		resolved, err := mgr.Resolve(matchbox.SystemUserID, usageKey, 0, 0)
		if err != nil {
			return llm.ChatRequest{}, err
		}
		if err := mgr.EnforceQuota(matchbox.SystemUserID, resolved.QuotaScope, 1024); err != nil {
			return llm.ChatRequest{}, err
		}
		var extra map[string]any
		if resolved.Model.ExtraBody != "" {
			// ExtraBody 是用户手写配置，可能带重复键或非常规字段；宽松语义
			// 保证一个手误不会让整段额外参数失效。
			_ = jsonx.UnmarshalLax([]byte(resolved.Model.ExtraBody), &extra)
		}
		return llm.ChatRequest{
			BaseURL: resolved.BaseURL, APIKey: resolved.APIKey,
			Model: resolved.Model.ModelName, ExtraBody: extra,
			MaxTokens: resolved.MaxOutput, UsageKey: usageKey,
			UserID: matchbox.SystemUserID, QuotaScope: resolved.QuotaScope,
		}, nil
	}
	emit := func(ctx context.Context, typ contract.EventType, payload map[string]any) {
		meta, ok := agent.RunMetaFrom(ctx)
		if !ok {
			return
		}
		// DedupKey 直接由序列化结果派生，键序必须稳定，否则同一事件在重试时
		// 会算出不同指纹并重复落账——jsonx.Marshal 默认 Deterministic 正是为此。
		canonical, _ := jsonx.Marshal(payload)
		_, _ = facade.AppendEvent(ctx, contract.TaskEvent{
			TaskRunID: meta.TaskRunID, SessionID: meta.SessionID,
			ProjectID: meta.ProjectID, TraceID: meta.TraceID,
			// 事件载荷走 MapEvent（透传 token 分片与信封标识），通用 Map 是目标系统响应的严格策略。
			Type: typ, Payload: redact.MapEvent(payload),
			DedupKey:   contract.DeterministicID("agent-event", meta.TaskRunID, string(typ), string(canonical)),
			OccurredAt: time.Now().UTC(),
		})
	}
	loop := agent.NewRunner(llmClient, execution.NewFacade(facade, c, transport), facade, resolver, emit)
	appSvc.Agent = loop

	// 建图阶段的能力分析：32K 分块 + LLM 候选 + 规则兜底。
	// 未配置 LLM 时 resolver 立刻返回错误，Analyze 逐条回落到规则表，
	// 既不外呼空地址也不阻塞建图（此前这段代码从未接进 Discover 链路）。
	analyzerResolver := func(ctx context.Context, usageKey string) (llm.ChatRequest, error) {
		req, err := resolver(ctx, usageKey)
		if err != nil {
			return req, err
		}
		if req.BaseURL == "" || req.Model == "" {
			return llm.ChatRequest{}, fmt.Errorf("LLM 未配置，能力分析走规则兜底")
		}
		return req, nil
	}
	appSvc.Build.Analyzer = build.NewCapabilityAnalyzer(llmClient, analyzerResolver)
	// 建图自动拉取 OpenAPI：复用共享 HTTP 客户端（禁止在建图层裸奔无超时请求）。
	appSvc.Build.HTTPClient = sharedHTTP
	// 项目上下文生成：扫描自述文件 + LLM 概述，失败显式记日志（不静默）。
	appSvc.Build.ContextGenerator = func(ctx context.Context, sourcePath string) (string, error) {
		return build.GenerateProjectContextFromSource(ctx, llmClient, analyzerResolver, sourcePath)
	}
	appSvc.Build.OnContextError = func(err error) {
		observability.NewLogger(cfg.Debug).Warn("项目上下文生成失败，已回退确定性摘要", "error", err)
	}

	httpSrv := httpserver.NewServer(appSvc, authSvc, cfg, mcpSrv, c).WithLLM(mgr, llmClient, sharedHTTP, loop)
	diagnostics := http.NewServeMux()
	// Go 1.27：goroutineleak profile 已 GA，未采集时零开销。
	diagnostics.HandleFunc("/debug/pprof/goroutineleak", func(w http.ResponseWriter, _ *http.Request) {
		p := pprof.Lookup("goroutineleak")
		if p == nil {
			http.Error(w, "goroutineleak profile 不可用", http.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_ = p.WriteTo(w, 1)
	})
	diagnostics.Handle("/", httpSrv.Handler())
	server := &http.Server{
		Addr:                cfg.Addr(),
		Handler:             diagnostics,
		ReadHeaderTimeout:   10 * time.Second,
		IdleTimeout:         120 * time.Second,
		MaxHeaderValueCount: 100, // Go 1.27 新字段：限制 header value 数量
	}
	logger := observability.NewLogger(cfg.Debug)
	go func() {
		logger.Info("后端已启动", "addr", cfg.Addr(), "wal", walPath, "version", version)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("服务异常退出", "error", err)
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	logger.Info("正在优雅关闭")
	return server.Shutdown(ctx)
}

// chargeUsage 把一次成功调用的用量按模型单价扣费到业务账户。
// 仅 sys_paid 扣费；模型未登记单价或余额不足时只记警告日志（用量已落账，
// 扣费失败不回滚已完成的模型调用），绝不静默吞掉。
func chargeUsage(ctx context.Context, mgr *matchbox.Manager, facade *store.Facade, rec llm.UsageRecord) {
	if !rec.Success || rec.QuotaScope != business.ScopeSysPaid {
		return
	}
	userID := rec.UserID
	if userID == "" {
		userID = matchbox.SystemUserID
	}
	if userID == matchbox.SystemUserID {
		// 系统账户无业务点数账户：解析其模型登记为权威单价，但无账户可扣，
		// 仍按模型单价结算到系统租户账户（Charge 自动建账），保证账目可查。
	}
	resolved, err := mgr.Resolve(userID, rec.UsageKey, 0, 0)
	if err != nil || resolved.Model.ID <= 0 {
		observability.NewLogger(false).Warn("计费跳过：无法解析模型单价", "error", err, "model", rec.Model)
		return
	}
	svc := business.New(facade, businessPriceProvider{mgr: mgr})
	_, err = svc.Charge(ctx, business.ChargeRequest{
		UserID: userID, BillingScope: business.ScopeSysPaid, ModelID: resolved.Model.ID,
		Usage: business.TokenUsage{
			InputTokens:  rec.PromptTokens,
			CachedTokens: rec.CachedTokens,
			OutputTokens: rec.CompletionTokens,
		},
		Operator: "system", Remark: "LLM 调用自动扣费",
		IdempotencyKey: contract.DeterministicID("usage-charge", userID, rec.ContextKey, rec.Model, fmt.Sprint(rec.TotalTokens)),
	})
	if err != nil {
		observability.NewLogger(false).Warn("LLM 用量扣费失败", "error", err, "model_id", resolved.Model.ID)
	}
}

// businessPriceProvider 把 business.PriceProvider 适配到 matchbox 模型单价。
type businessPriceProvider struct{ mgr *matchbox.Manager }

func (p businessPriceProvider) ResolvePrice(modelID int64) (business.Price, bool) {
	if p.mgr == nil {
		return business.Price{}, false
	}
	m, ok := p.mgr.FindModel(modelID)
	if !ok {
		return business.Price{}, false
	}
	return business.PriceFromConfig(m.InputPricePerMillion, m.CachedInputPricePerMillion, m.OutputPricePerMillion), true
}

func healthcheck() error {
	port := os.Getenv("PORT")
	if port == "" {
		port = "6689"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/health 返回 %d", resp.StatusCode)
	}
	var body struct {
		Status string `json:"status"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return err
	}
	if err := jsonx.UnmarshalLax(raw, &body); err != nil {
		return err
	}
	if body.Status != "healthy" {
		return fmt.Errorf("/health 状态异常: %q", body.Status)
	}
	return nil
}

func probe(urls []string) error {
	if len(urls) == 0 {
		port := os.Getenv("PORT")
		if port == "" {
			port = "6689"
		}
		urls = []string{
			"http://127.0.0.1:" + port + "/health",
			"http://sample-fastapi:8010/health",
			"http://sample-fastapi:8010/openapi.json",
			"http://sample-node:8020/health",
			"http://sample-node:8020/openapi.json",
		}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, u := range urls {
		resp, err := client.Get(u)
		if err != nil {
			return fmt.Errorf("探测 %s 失败: %w", u, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 400 {
			return fmt.Errorf("探测 %s 返回 %d", u, resp.StatusCode)
		}
		fmt.Println("OK", u, resp.StatusCode)
	}
	return nil
}

func printRoutes() error {
	// 人类可读输出，保留 v1 的 MarshalIndent（v2 没有缩进封装，改造成本高于收益）。
	raw, err := jsonv1.MarshalIndent(httpserver.Routes(), "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	return nil
}
