# AGENTS.md — 工程架构与 AI 协作规范

本文档定义 `LUI-for-All` 当前主线代码库的真实边界、架构不变量、变更检查清单与验证要求。所有在本仓库中修改代码、重构架构或新增功能的 AI 与开发者必须遵守。

---

## 1. 仓库定位与主线范围

- **当前主线**：Go 1.27 单体后端（`cmd/` + `internal/`）+ Vue 3 / TypeScript 前端（`frontend/`，构建后通过 `go:embed` 编入 `internal/webui/static`）。
- **可选桌面端**：`cmd/matchbox-gui`（Fyne v2），使用 `//go:build gui` 标签与主服务隔离。默认构建与 CI **不得**引入 CGO / OpenGL / GUI 依赖。
- **历史归档**：`legacy/python/` 为早期 Python 版本，仅作行为对照的只读参考。**禁止**在 `legacy/` 中开发新功能或将其接入主线构建。
- **示例目标系统**：`backend_for_test/` 存放多语言样例后端（FastAPI / Django / Express / Node Native / Spring Boot / ASP.NET Core / Go Gin），用于回归测试与 Docker 演示。

---

## 2. 目录地图与包职责

修改代码前先定位归属包，禁止跨层堆砌逻辑：

| 路径 | 职责 |
|---|---|
| `cmd/server` | 主服务入口，提供 `serve / healthcheck / probe / routes / version` 子命令与全部依赖装配 |
| `cmd/matchbox-gui` | LLM 配置桌面管理台（`-tags gui`），与 `cmd/server` 共享 `internal/matchbox` |
| `cmd/mcpverify` | MCP 协议连通性与工具契约验证 CLI |
| `cmd/migrate` | 历史数据迁移至 WAL 的 CLI 工具 |
| `internal/contract` | **跨阶段版本化数据契约**：`RouteMap`、`CapabilityGraph`、`TaskRun`、`TaskEvent`、`Approval`、`Policy`、`Failure`、稳定 ID/版本规则与 UI Block 白名单校验 |
| `internal/build` | **建图阶段**：OpenAPI 抓取/解析、6 类纯 Go 源码路由适配器（`adapters.go`）、语义分析（LLM + 确定性规则兜底）与项目上下文生成 |
| `internal/agent` | **执行编排主线**：基于 `github.com/cloudwego/eino` 的 Agentic Loop（`seed → director/rule_plan → gate → tools → observe → finalize`）、检查点中断与恢复 |
| `internal/runtime` | 离线/无 LLM 时的确定性规则编排器（`Orchestrator` / `RulePlanner`）、`TaskRunManager` 与事件发射器 |
| `internal/execution` | **统一执行门面（`Facade`）**：契约与参数绑定、权限与策略判定（`PolicyFacade`）、审批门（`ApprovalGate`）、幂等去重、传输适配器（`HTTPTransport`）、响应脱敏与落账 |
| `internal/policy` | 安全等级分类器（只读/软写/硬写/高危） |
| `internal/app` | **单一应用服务（`Service`）与双通道鉴权（`AuthService`）**：统一协调建图、执行、会话、项目、角色画像与审批 |
| `internal/store` | **单一持久化门面（`Facade`）**：所有状态变更经 `Apply(Command)` 写入；`store/wal` 为生产 WAL 引擎，`store/memory` 为测试引擎 |
| `internal/httpserver` | HTTP / SSE 入口薄适配层（管理 API、`/api/chat/*`、`/api/sessions/*` 兼容层、`/docs` / `/openapi.json`、SPA 挂载） |
| `internal/mcp` | MCP Streamable HTTP 入口（`/mcp`、`/mcp/`、`/mcp/sse`）及 5 个标准工具，复用 `app.Service` |
| `internal/llm` | LLM HTTP 客户端、模型兼容层、探测、密钥加解密、Token 统计与用量回调 |
| `internal/matchbox` | LLM 平台/模型/配额/用量配置中心（HTTP API 与 `matchbox-gui` 共享同一存储与 `Manager`） |
| `internal/business` | 业务用户、点数扣费、授权与兑换逻辑（由 `cmd/server` 用量回调接入） |
| `internal/webui` | `//go:embed all:static` 静态资源服务（含 `LUI_FRONTEND_DIST` 外置目录热覆盖、按需 gzip、ETag 与缓存策略） |
| `internal/audit` / `internal/probe` / `internal/redact` / `internal/observability` / `internal/config` / `internal/jsonx` / `internal/clock` | 审计查询、目标接口可达性探测、敏感信息脱敏、OpenTelemetry/slog、环境变量与 `.env` 热加载、确定性 JSON 序列化、时钟抽象 |
| `frontend/` | Vue 3.5 + TypeScript + Vite 8 + Pinia + Element Plus + ECharts + vue-i18n 前端工程（`pnpm`） |

---

## 3. 核心架构不变量（Hard Invariants）

改动任何功能或重构时，以下红线不可破坏：

### 3.1 建图阶段与执行阶段严格解耦

```text
OpenAPI / 源码扫描 ──▶ internal/build ──▶ 版本化契约 (internal/contract) ──▶ internal/agent + internal/execution
```

- **执行层只认契约**：`internal/agent`、`internal/runtime`、`internal/execution`、`internal/app` 只能读取已发布或指定版本的 `RouteMap` 与 `CapabilityGraph`，**禁止**直接读取目标项目源码、扫描目录或耦合 `internal/build` 内部结构。
- **语法定位与语义解释分离**：`internal/build` 中的框架适配器只负责定位路由与代码片段；语义补全走 `CapabilityAnalyzer`（有 LLM 时增强，无 LLM 或调用失败时必须平滑回退到确定性规则，不得阻塞建图）。
- **标识与版本稳定**：`route_id`、`capability_id`、契约版本 ID 必须通过 `internal/contract` 的确定性规则生成；图产物保存与发布必须通过 `store.OpCommitGraph` / `store.OpSaveGraph` / `store.OpPublishGraph` 保持完整元数据，禁止只落摘要字段。

### 3.2 不可绕过的执行门面

所有面向目标业务系统的外部调用，无论读操作还是写操作，都必须经过 `internal/execution.Facade.Execute`，严格按以下顺序执行：

```text
候选调用 ──▶ 契约/参数绑定 ──▶ 身份与可达性校验 ──▶ PolicyFacade ──▶ ApprovalGate ──▶ 幂等占用(Claim) ──▶ Transport.Do ──▶ 脱敏/事件/审计落账
```

- **LLM 不可信原则**：LLM（`internal/agent`）只能产出候选意图、候选工具调用与候选参数。LLM 返回的安全等级、前端/MCP 传入的“已批准”标记，均不能替代服务端的身份认证、项目边界校验、策略判定与审批检查。
- **传输适配器纯粹性**：`execution.Transport` 实现（当前为 `HTTPTransport`）只做协议编码、网络传输与错误映射，不得掺杂策略判断、审批恢复、数据库写入或 UI 拼装。
- **幂等与失败分类**：执行前必须通过 `Store.Claim` 占用幂等键，防止重试、SSE 重连或 Eino 中断恢复重复触发外部副作用；失败必须归类为 `contract.FailureKind`（参数错误、策略拒绝、审批拒绝、传输失败、上游错误、超时、取消、持久化失败），禁止用裸 `bool` 掩盖错误语义。

### 3.3 单一编排主线、单一应用服务、单一持久化入口

- **编排主线**：生产环境由 `internal/agent.Runner`（CloudWeGo Eino 图）驱动，支持 `StatefulInterrupt` + `BatchResumeWithData` 审批挂起与恢复；未注入 LLM 时退化到 `internal/runtime.Orchestrator` / `rule_plan`。**禁止**引入第二套图编排框架，也**禁止**把新业务逻辑塞进只用于降级的 `RulePlanner`。
- **入口薄化**：`internal/httpserver`（含 `/api/chat/*` 与 `/api/sessions/*` 兼容层）和 `internal/mcp` 都只是协议适配层，必须共用 `internal/app.Service`，禁止各入口自行实现任务状态机、审批流转或事件落账。
- **持久化单一写入口**：所有核心状态变更必须走 `store.Facade` 对应的强类型方法 → `Engine.Apply(Command)` 写入 WAL。内存结构只是 WAL 的只读投影，不能当作跨重启事实来源。
- **确定性去重**：事件 `DedupKey` 依赖稳定序列化，涉及指纹/去重键计算必须使用 `internal/jsonx.Marshal`（确定性键序），不得混用键序不稳定的序列化方式。
- **共享配置域**：`internal/matchbox` 的配置与密钥由 `cmd/server` 与 `cmd/matchbox-gui` 共用同一个 `matchbox.Manager`；运行时可热修改的全局设置通过 `config.Config.Runtime()` / `ApplyRuntime()` 原子读写并同步写回 `workspace/.env`，避免数据竞争。

### 3.4 安全与白名单输出

- **UI Block 严格白名单**：所有输出到前端或 MCP 的 UI Block 必须通过 `internal/contract.ParseUIBlock` / `ValidateUIBlock`（当前仅允许 9 类 `BlockType` 与 6 类受控 A2UI 组件）。严禁输出或渲染任意 HTML、`script`、`javascript:`、`onclick`、`v-html`、`eval` 或 `dangerouslySetInnerHTML`。
- **最小披露**：日志、事件、审计、模型调用记录与执行 artifact 必须经过 `internal/redact` 脱敏，禁止明文记录 Token、密码、Cookie、API Key 或未脱敏的敏感载荷。

---

## 4. API 契约同步规范（强制）

`API_REFERENCE.md` 是本项目**所有对外 HTTP 端点、SSE 事件、UI Block 白名单与 MCP 协议的唯一事实来源**（英文单一文档，通过 banner 分隔 **Part A — Chat Endpoints** `/api/chat/*` 与 **Part B — Management Endpoints** 其余 `/api/*`、`/mcp`、`/health`）。

> **强制规则：只要对任意 HTTP 路由、MCP 工具、请求/响应字段、状态码、SSE 事件或 UI Block 白名单进行了增删改，必须在同一次变更中同步更新 `API_REFERENCE.md`，无例外。**

变更自检清单：
1. 路由有变化时，同步更新 `internal/httpserver/router.go` 中的 `Routes()` 清单（可通过 `make routes` 导出核对）。
2. 在 `API_REFERENCE.md` 中定位 Part A 或 Part B，更新对应的「Endpoint Overview」表、「Detailed Endpoint Description」小节及「Request/Response Models」。
3. 若涉及 SSE 事件或 UI Block，同步更新 Part A 第 4 / 第 5 节以及前端渲染器。
4. 若涉及 MCP 工具，同步更新 Part B 第 9 节与 `internal/mcp/`。
5. **禁止**新建其他 API 文档替代 `API_REFERENCE.md`，**禁止**将其拆分为多语言或多份文件，**禁止**删除 Part A / Part B 的 banner 分隔注释。

---

## 5. 常见变更操作手册

### 5.1 新增或修改 HTTP 端点 / MCP 工具
1. 业务逻辑写在 `internal/app`（或对应的领域包），不要写在 handler 里。
2. 在 `internal/httpserver/router.go` 注册路由并同步更新 `Routes()`；或在 `internal/mcp/` 注册工具。
3. 补充单元/集成测试（覆盖鉴权、项目边界、参数错误与正常返回）。
4. 按第 4 节要求同步更新 `API_REFERENCE.md`。

### 5.2 新增建图框架适配器
1. 在 `internal/build/adapters.go` 中实现 `FrameAdapter` 并在 `DefaultRegistry()` 注册（保持纯 Go、无 CGO 依赖）。
2. 在 `backend_for_test/` 补充或复用对应语言的代表样例。
3. 在 `internal/build/` 增加适配器提取与路径前缀合并测试，验证无误提/漏提。

### 5.3 新增 UI Block 类型
1. 在 `internal/contract/uiblock.go` 更新白名单与校验规则，并补充恶意载荷拒绝测试。
2. 在 `internal/agent/blocks.go` 补充生成逻辑（如需要）。
3. 在 `frontend/src/` 补充对应受控渲染组件（禁止 `v-html` / 动态脚本）。
4. 同步更新 `API_REFERENCE.md` Part A 第 5 节。

### 5.4 修改前端、国际化与内嵌产物
- **禁止硬编码文案**：修改 `frontend/` 时，严禁在组件或脚本中硬编码面向用户的可见文本（按钮、标题、占位符、状态提示、错误文案等）；必须统一走 `vue-i18n`，并同步更新 `frontend/src/i18n/messages/` 下的 `zh-CN.ts`、`en-US.ts`、`ja-JP.ts` 三个语言包，保持键集合一致。
- 前端产物由 `make assets` 从 `frontend/` 构建至 `internal/webui/static/`（**不入仓**，构建单体二进制前必须执行）。
- `make assets` 强制关闭 sourcemap（`--sourcemap=false`），以将内嵌产物体积控制在 20 MB 预算内；且 `internal/webui/webui.go` 使用 `//go:embed all:static`（保留 `all:` 前缀，否则以下划线开头的 Vite chunk 会丢失导致线上白屏）。
- 改完前端后必须跑 `make assets && make static-verify`，校验体积预算、无 sourcemap 与不可变资源指纹契约。

### 5.5 修改桌面端 `matchbox-gui`
- 所有涉及 Fyne 的源码必须保留 `//go:build gui` 标签。
- 使用 `make gui` 与 `make gui-test`（需 `CGO_ENABLED=1`）单独构建与验证，确保 `go test ./...` 与 `docker build .` 仍能在 `CGO_ENABLED=0` 下无 GUI 依赖通过。

---

## 6. 构建、验证与编码规范

### 6.1 常用验证命令（详见 `Makefile`）

```bash
make fmt            # gofmt 格式化 ./cmd 与 ./internal
make vet            # go vet ./...
make lint           # go vet + golangci-lint run ./...（遵循 .golangci.yml）
make test           # go test -count=1 ./...
make race           # CGO_ENABLED=1 go test -race -count=1 ./...
make assets         # vue-tsc + vite build 输出到 internal/webui/static
make static-verify  # 校验内嵌前端产物预算与不可变契约
make build          # 构建 server / mcpverify / migrate
make gui            # 构建 matchbox-gui（-tags gui）
make routes         # 导出所有已注册 HTTP 路由 JSON
```

### 6.2 编码、文档与测试要求
- **语言与国际化规范**：
  - 新增或修改的代码注释、文档字符串使用**简体中文**；标识符、官方 API 名称与 `API_REFERENCE.md` 保持英文。
  - 前端可见文案严禁硬编码，必须同步维护 `zh-CN.ts` / `en-US.ts` / `ja-JP.ts` 三语词条。
  - 修改自述文件时，必须同步更新 `README.md`（简体中文）、`README.en-US.md`（英文）与 `README.ja-JP.md`（日文）三个版本，保持信息口径一致（`API_REFERENCE.md` 除外，始终保持单一英文文档）。
  - 本文件 `AGENTS.md` 自身须保持精炼，总大小**严格不超过 32 KB（32,768 字节）**，避免被部分 AI Agent 截断或舍弃。
- **禁止静默吞错**：外部调用、计费、上下文生成、持久化等失败路径必须显式返回或记录结构化日志，禁止静默忽略关键错误。
- **测试要求**：测试必须验证真实行为（契约完整性、策略与审批分支、幂等与中断恢复去重、事件落账、传输边界、白名单拦截），不得用无断言的“能编译/能导入”测试敷衍。
- **依赖克制**：优先使用 Go 1.27 标准库与现有依赖；引入新第三方库前必须确认不可替代且不破坏 `CGO_ENABLED=0` 主服务构建。
- **现状与规划分离**：文档与注释中只把当前代码已实现的能力写成事实，不得将尚未实现的传输协议（如 TCP/本地函数调用）、反编译或分布式存储写成已具备功能。
