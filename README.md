# LUI-for-All 后端 · Go 1.27 完整实现

仓库根目录是 Python 后端在 **Go 1.27** 上的完整重实现（历史在同一 Git 仓库中保留）。
前端源码在 `frontend/`（Vue/TypeScript），编译产物不入仓，由 `make assets` 生成到
`internal/webui/static/` 后编入二进制；Python 时代工程收纳于本地 `legacy/python/`（已忽略，不入库）。

- 版本特性与性能基线：[`GO_1_24_TO_1_27_BASELINE.md`](GO_1_24_TO_1_27_BASELINE.md)
- 架构与不变量：[`ARCHITECTURE.md`](ARCHITECTURE.md)

---

## 1. 快速开始

```bash
# 前端产物不入仓，首次构建前先生成内嵌静态资源
make assets                              # frontend/ -> internal/webui/static/

# 单体 exe（后端 + 前端界面，一个文件即可发布）
make exe                                 # -> bin/lui-for-all.exe（约 25 MB）

# 服务（默认 :6689）
go run ./cmd/server serve

# 其他子命令
go run ./cmd/server healthcheck          # 容器健康检查（不再依赖容器内 python）
go run ./cmd/server probe URL            # 探测目标连通性
go run ./cmd/server routes               # 导出 90 条端点契约
go run ./cmd/server version

# Fyne 桌面管理台（独立构建，带 gui tag）
make gui                                 # -> bin/matchbox-gui.exe
./bin/matchbox-gui --home ./workspace/agent_matchbox
```

环境变量（与 Python 版同名）：`LUI_WORKSPACE_DIR`、`PORT`、`LUI_JWT_SECRET`、
`LUI_MCP_API_TOKEN`、`LUI_SAFETY_DEFAULT_ACTION`、`LUI_DEMO_MODE`、`LUI_OTLP_ENDPOINT`、
`LLM_KEY`、`AGENT_MATCHBOX_HOME`。示例见 `.env.example`。

---

## 2. 本机工具链（已全局安装）

| 工具 | 版本 | 位置 |
|---|---|---|
| Go | 1.27.3 | `C:\Users\AIDEA\AppData\Local\Programs\Go\1.27.3` |
| gopls / dlv / golangci-lint | 最新 / 2.15.0 | `C:\Users\AIDEA\go\bin` |
| MinGW-w64 gcc | 16.2.0 | `…\Programs\mingw-toolchain\mingw64\bin`（`-race` 与 Fyne cgo 需要） |
| Fyne | v2.8.2 | Go 模块依赖 |

`go.mod` 声明 `go 1.27`，`default.pgo` 位于模块根，构建时由 `-pgo=auto` 自动应用。
不设置 `GOMAXPROCS`，以保留 Go 1.25 起的容器感知与动态更新收益。

---

## 3. 目录结构

```
cmd/
  server/          HTTP/SSE 服务入口（生产装配 matchbox + LLM + Agentic Loop）
  matchbox-gui/    Fyne 桌面管理台（//go:build gui）
  mcpverify/       MCP 协议自检
  migrate/         Python SQLite → Go WAL 迁移工具
internal/
  contract/        版本化数据契约、8 类失败、策略矩阵、UI Block 白名单、事件
  store/           WAL 事实来源 + 可替换内存索引（Store/Engine 接口）
  matchbox/        LLM 配置域唯一写入点：平台/模型/用途/配额/用量/密钥/YAML
  llm/             OpenAI 兼容客户端：流式、reasoning、重试、用量、探测、测速
  agent/           Eino 图编排：ChatModel 节点 + ToolsNode + 分支循环 + 检查点 + 中断恢复
  build/           OpenAPI 全量摄取、6 派系结构化语法扫描器、include 递归、能力分析
  execution/       唯一执行门面：身份→绑定→策略→审批→幂等→传输→落账
  runtime/         TaskRun 状态机、事件序号去重、显式编排管线
  app/             单一应用服务（HTTP/Chat/MCP/SSE 共用）
  httpserver/      90 条端点、中间件、SSE、SPA 回退
  webui/           前端产物内嵌（go:embed）与静态资源服务：缓存策略、ETag、gzip 协商
  mcp/             5 个 MCP tools
  policy/          安全等级判定、权限校验、8 条字段脱敏规则
  probe/           角色画像权限探测
  audit/           三类审计落账
  config/ clock/ redact/ observability/
```

依赖方向严格单向：`httpserver → app → {agent, matchbox, build, execution, runtime} → store/contract`。
`llm` 不依赖 `matchbox`，`matchbox` 不依赖 `app`，因此 GUI 与 HTTP 可共用 Manager 而无环。

---

## 4. 与原版的功能对照

| 域 | 原版 Python | 本实现 | 说明 |
|---|---|---|---|
| HTTP 端点 | 86（代码，83 业务 + health + 2 SPA） | **90**（87 业务 + 3 文档），逐端点真实业务逻辑 | 20 个 llm-status、11 个 legacy sessions、SPA 回退全实现 |
| 认证鉴权 | JWT 双通道、password.txt、MCP Bearer | 等价 + User JWT 按前缀放行（chat/sessions 全方法 + 自己项目只读契约） | 白名单/query token/项目边界注入完整；demo 签 admin+demo_mode 失效 |
| 建图 | OpenAPI + 6 派系 tree-sitter 适配器 | OpenAPI 全量解析（$ref/allOf/参数合并/SSE/security/deprecated）+ 6 派系**结构化语法扫描器**（完整声明块、类/路由前缀、include 递归）+ 源码 body 字段推断 | 纯 Go 复刻 tree-sitter query 的输出，不引 cgo；见下方专节 |
| 建图 | OpenAPI + 6 派系 tree-sitter 适配器 | OpenAPI 全量解析（$ref/allOf/参数合并/SSE/security/deprecated）+ 6 派系**结构化语法扫描器**（完整声明块、类/路由前缀、include 递归）+ 源码 body 字段推断 | 纯 Go 复刻 tree-sitter query 的输出，不引 cgo；见下方专节 |
| 能力图谱 | LLM 并行 + 规则兜底 | 32K 分块、并发 8、严格 JSON 修复、编造 route_id 拒绝、置信度 0.85/0.3、项目上下文 | LLM 原始输出改为可注入 RawSink，不再无界落盘 |
| 执行 | LangGraph Agentic Loop（JSON 决策 + 手写循环） | **CloudWeGo Eino 图**：`AddChatModelNode` + `ToolsNode` + `GraphBranch` 有界循环 + `WithGenLocalState` + `WithCheckPointStore` + `StatefulInterrupt`/`BatchResumeWithData` + `callbacks.Handler` | 动作空间改为原生工具调用；检查点落 WAL，可跨进程恢复；MAX_ITERATIONS=10、服务端安全裁定、参数 location 优先级、批量审批、401 重登全部保留 |
| 流式采集 | SSE 3 模式 + 分页 | 等价，硬上限 60s/500 事件/4096B/32000B + 均匀采样 + 字段统计 | — |
| 策略/脱敏 | 5 级安全 + 8 条规则 | 等价，5 级安全/5 级权限逐字对齐，冲突矩阵统一为 CONFIRM | soft/hard/critical 统一审批，CRITICAL 不 BLOCK |
| 运行时 | TaskRun / TaskEvent / checkpoint | 等价 + WAL 持久化 + 事件单调序号与去重 + 四态恢复 | 修掉原版「TaskEvent 全库零写入」；补 user_message/error/trace_id/completed_at/actor 落账 |
| LLM 网关 | agent_matchbox 15k 行 | 运行时必需子集全量：平台/模型/用途/Embedding/模态/配额/用量/密钥轮换/Fernet 兼容/YAML 双向 | GUI/HTTP 共用单一 Manager |
| 管理 GUI | Tkinter 管理台 | **Fyne v2.8.2**，40 项功能全复刻 + 主题切换 | 不再直连 DB，消除双写漂移 |
| 前端宿主 | 另起静态服务 / 挂载 `frontend_dist` | **产物编入二进制**，单体 exe 自带界面 | 7.83 MB / 188 文件；内容指纹长缓存 + 入口 no-cache + gzip 协商 |
| 运营/生图 | 生图 6 协议、兑换码、点数账户、额度发放 | **已实现 business 包并挂载**（credits/redeem/grants/imagegen/users 全套，`BusinessRoutes()` 已注册进 `Handler()`，`InitBusiness()` 在路由构建时调用，`sys_paid` 用量在 `OnUsage` 中按单价扣费） | 生图六协议真实实现已接线；`llm.CreditLedger` 的硬编码单价仅测试子集，生产扣费走 `business.Charge` 定点单价 |

### 明确边界（接口已留，未接外部系统）
- 生图执行：`business/imagegen.go` 为六协议真实实现并已挂载至 `/api/business/image/generate`；
  未配置模型生图协议时返回明确错误，不伪造成功。
- tree-sitter **cgo 绑定本身**未引入（架构取舍，见下）；语法发现用纯 Go 复刻其输出，功能等价。
- 真实 tokenizer：`llm.Tokenizer` 接口 + 多模型族估算器；上游真实 usage 优先，估算仅兜底。
- Postgres/Redis 引擎：`store.Engine` 接口可替换；当前 WAL + 内存索引。
- OTel exporter：配置项保留，未接远端 collector。
- `sample-fastapi` 夹具仍为 Python 服务，由 compose 单独启动，不迁移。

### AST / 语法发现层是怎么迁移的

Python 版 `discovery/adapters/` 用 tree-sitter 的 S 表达式 Query 抓语法节点
（`decorated_definition`、`method_declaration`、`call_expression`…），
再由 6 个适配器把 captures 还原成 `RouteSnippet{file, start_line, end_line, code, method, path}`。
**Go 版没有把 tree-sitter 的 cgo 绑定搬过来**，原因是它会破坏「单体 exe 免 C 运行时、
可交叉编译、容器无需 gcc」这条交付约束；改为在 `internal/build/syntax.go` 里用纯 Go
复刻**同一份输出**，而不是逐行正则：

| Python tree-sitter 能力 | Go 实现 |
|---|---|
| 完整语法节点（装饰器 + 签名 + 函数体） | 缩进块 / 花括号平衡 / 圆括号平衡，忽略字符串与注释里的括号 |
| 类级 `@RequestMapping`、`[Route]`、`APIRouter(prefix=)`、`.Group()`、`app.use()` | `collectPrefixes` 前缀表，按路由变量名查表 |
| Django `walk_urlconf` 跨文件 `include()` 递归 | `ProjectAdapter` 扩展点 + 模块名解析 + 环检测 + view 函数体回填 |
| `normalize_path` / `path_matches` | 参数风格归一（`:id`、`<int:id>`、`(?P<id>…)`）+ 后缀模糊匹配 |
| `code` 字段喂给 32K 分块能力分析 | 片段直接进 `CapabilityAnalyzer`，并驱动 `InferBodyFields` |
| Go handler 的函数声明索引 | `attachGoHandlers` 把 `r.GET("/x", h)` 指向的 `func h` 并进片段 |

本轮同时接通了两处此前**写了但没接线**的链路：`InferBodyFields` 与
`CapabilityAnalyzer` 从未被 `Service.Discover` 调用；`OpenAPI` 与 `SourcePath`
曾是 if/else 二选一，导致有 OpenAPI 时整条代码证据链被丢弃。现在双输入时用
`pathMatches` 对齐路由，补请求体字段与 `code_scan` 证据，并按新内容重算版本 hash。
LLM 只提供描述性候选（摘要/领域/响应模式），安全等级、权限、审批仍由服务端规则表唯一决定，
`TestAnalyzerCannotOverrideSafety` 会阻止 LLM 把写操作自报成只读。

**仍然存在的边界**：这是结构化扫描而非真语法树，无法做到 tree-sitter 那种
「任意嵌套语法节点的精确 capture」（例如 JSX 内嵌箭头函数链、宏展开后的 Java 注解）。
需要真 AST 时，实现一个 `build.FrameAdapter` 注册即可，其余链路（语义解释、
能力分析、契约发布、执行）完全不用改；届时在 Dockerfile 打开 CGO 即可。

---

## 5. Go 1.24→1.27 落地要点

完整清单见 `GO_1_24_TO_1_27_BASELINE.md`。要点：

- **语法 6 项全部使用**：泛型类型别名、`new(expr)`、自引用泛型约束、
  泛型方法（`Manager.ListOf/ByID`、`Client.Structured[T]`）、struct literal key 放宽、函数类型推断泛化。
- **默认自动获得的性能**：Green Tea GC（-10~40% GC 开销）、cgo 调用 -30%、
  size-specialized malloc（<80B 分配最多 -30%）、Swiss Table map、容器感知 GOMAXPROCS、
  `encoding/json/v2` 解码、`io.ReadAll` 2×、HTTP/1 body drain、flate。
- **主动启用**：`default.pgo`（PGO）、可选 `GOAMD64=v3`（`make build-v3`）、
  `encoding/json/v2`/`jsontext`、标准库 `uuid`、`errors.AsType`、`URL.Clone`、`CutLast`、
  `hash/maphash.Hasher`、`strings.Lines`、`sync.WaitGroup.Go`、`testing/synctest`、
  `testing.B.Loop`、`T.Context`、`os.Root`、`runtime.AddCleanup` 预留、goroutineleak profile。
- **兼容性护栏**：`json/v2` 默认拒绝重复键/非法 UTF-8，对外部脏 JSON 走宽松回放；
  LLM 输出用 v1 宽松解析；Fernet 密文支持带 padding 与多层 `ENC:` 解包。
- **JSON 双轨制（`internal/jsonx`）**：编码统一 `encoding/json/v2` + `Deterministic`；
  解码分两档——自有字节走严格 v2，第三方上游字节走「v2 快路径 + v1 兜底」。
  本机实测：单帧流式分片解码 −24%、1.5 KB 对象解码 −52%、编码 −21%。
  细节与取舍见 `ARCHITECTURE.md` §2.2。
- **编排层用 Eino v0.9.22**：图、工具、状态、检查点、中断、回调全部走框架原生 API，
  不用 JSON 决策协议打补丁。Eino 依赖的 `sonic` 曾因只支持到 Go 1.26 而打印
  「fallback to encoding/json」并退回标准库；已升到 **sonic v1.15.5**（支持 1.27），
  SIMD 汇编路径恢复生效，该警告消失。

---

## 6. 验证

```bash
make verify          # fmt + vet + lint + test + race + cover + build + gui
make race            # CGO_ENABLED=1 go test -race ./...
make cover
make pgo             # 重新生成 default.pgo
make gui             # Fyne 管理台
make modernize       # go fix -diff 现代性检查
```

CI（`.gitea/workflows/go-ci.yml`）把 `go test -race`、覆盖率、lint、`go fix`、
87 端点数校验、GOAMD64=v3 构建、容器镜像构建与 Fyne GUI 构建全部设为硬门禁。
`Makefile` 的 `gui` 目标需要本机 gcc；Linux CI 会安装 `libgl1-mesa-dev xorg-dev`。

---

## 7. 数据目录

```
workspace/
  lui-go.wal                        # 主事实来源（事件溯源式追加 + fsync + 重放）
  .env                              # JWT 密钥、配置（不入镜像）
  password.txt                      # salt + SHA256 管理员密码
  agent_matchbox/
    matchbox_snapshot.json          # 配置域快照（替代原 16 张 SQLite 表）
    matchbox_cfg.yaml               # 可被 Python 版直接读取
    matchbox_key.yaml               # 仅密文，务必加入 .gitignore
    matchbox_state.json
    .env                            # LLM_KEY 主密钥
```

GUI 与服务指向同一 `AGENT_MATCHBOX_HOME` 时，Manager 会用 mtime/size 感知外部写入并自动重载。
建议同一时间只有一个写入者；两者同时运行用于查看是安全的。

---

## 8. 前端与单体 exe

前端产物（Vue 3 + Vite）由 `internal/webui` 通过 `go:embed all:static` 编入二进制，
交付物是**一个 exe**：拷走即可运行，不需要旁挂静态目录、不需要前置 nginx。

```bash
make assets          # 从主项目 frontend 重建产物到 internal/webui/static（源码零改动）
make static-verify   # 体积预算 + 无 sourcemap + bundler 契约自检
make exe             # -> bin/lui-for-all.exe
```

构建约定：

- `--sourcemap=false` 是硬要求。原始产物 33 MB 中有 24 MB 是 `.map`，
  去掉后 7.8 MB 才装得进 20 MB 预算；`TestEmbeddedProductWithinBudget` 会在超预算时让 CI 失败。
- `go:embed all:static` 的 `all:` 不能省：Vite 会产出以下划线开头的 chunk
  （`_plugin-vue_export-helper-*.js`），漏掉会白屏。
- 运行期 `LUI_FRONTEND_DIST` 指向含 `index.html` 的目录时优先用该目录（热替换 UI 不必重编译），
  否则用内嵌产物；启动日志会打印 `前端资源已就绪 source=… files=… mb=…`。

服务侧行为：

| 路径 | 行为 |
|---|---|
| `/assets/<name>-<hash>.*` | `Cache-Control: immutable`（一年），内容指纹变化才换 URL |
| `/index.html`、`/favicon.svg` | `no-cache` + 强 ETag，发版后刷新立即生效 |
| 前端路由（如 `/projects/p1/chat`） | 回退 `index.html` |
| 带扩展名但不存在 | 404，绝不返回 HTML 顶替脚本 |
| `/api/*` 未知路径 | 404 JSON，不被前端吞掉 |

可选传输优化：`Accept-Encoding: gzip` 时对可压缩类型下发 gzip（首次命中压缩并常驻内存，
压缩后不小于原文则不下发）；`Vary: Accept-Encoding` 与按表示分别计算的 ETag 保证缓存正确。

已知外部依赖：`index.html` 里字体与 highlight.js 走公网 CDN，离线环境会退化为系统字体，
不影响功能——这是原前端既有行为，未作修改。

---

## 9. 端点可用性与契约对齐

对 `Routes()` 声明的 90 条端点做了真进程巡检（admin token + 真实项目/契约/平台/会话 ID）。
最终分布：**64 条 2xx**；其余是有明确原因的非成功响应，无 501 / 500 / 401 / 405 / 意外重定向。

| 状态 | 原因 |
|---|---|
| 404 / 409 | 数据依赖：画像、审批单、任务、消息不存在；端点本身正常 |
| 400 | 仅剩刻意校验：重复平台名、无审批单的 `/chat/resume`、非法字段类型 |
| 403 | 演示模式未开启、项目未开放用户登录（均有明确 `detail` 文案） |
| 502 | 主动探测一个故意不可达的上游地址（`127.0.0.1:9`），符合预期 |
| 挂起 | SSE 长连接 `/api/sessions/{id}/events/stream`，由专项用例覆盖 |

本轮按 `API_REFERENCE.md` 的既有定义修掉的契约偏差（**文档无需改动，是实现向文档对齐**）：

| 端点 | 原问题 | 现在 |
|---|---|---|
| `PUT /api/llm-status/main`、`/usage/{key}` | 空 `llm_model_id` 直接 400，导致设置页保存演示模式时并发请求整体失败 | 沿用现有绑定或未配置时 no-op，返回 200；同时同步 `extra_body` |
| `GET/PUT /api/settings` | 返回 `store.Setting` 包装 `{key,value,updated_at}`，前端读不到三个字段；PUT 不更新运行时配置 | 扁平三字段契约；写 `.env` + WAL + 原子替换运行时设置，同进程立即生效 |
| `GET /api/auth/status` | 只有 `initialized`，缺契约里的 `password_set` | 两个字段都给，演示自动登录可触发 |
| `POST /api/auth/demo-login` | 切换演示模式后仍读启动快照，永远 403 | 读运行时设置，切换后立即可登录 |
| `PATCH /api/projects/{id}/capabilities/{cap_id}` | 一律 409「契约不可变」，前端权限下拉框完全不可用 | 真实修改，用运行时覆盖层落在 WAL；已发布契约仍不可变 |
| `GET /api/projects/{id}/capabilities` | 只有 `permission`，前端读 `permission_level` | 按契约投影，并做 `none ↔ anonymous` 映射 |
| `POST /api/auth/user-login` | 只认 `project_id`、不校验密码、响应缺三个字段 | 按 `project_slug` 找项目 → 目标系统校验凭据 → 匹配角色画像 → 完整响应 |
| `GET /api/auth/forgot-password-hint` | 缺 `file_path` | 补齐 |
| `POST /api/chat/resume` | 不读契约里的 `action`，且 400 响应带 SSE 头 | 支持 `approve`/`reject`，校验前置到 SSE 切换之前 |

**刻意保留的 400**：`PUT /api/settings {"safety_default_action":"allow"}` 仍被拒绝——
AGENTS.md 2.3/2.5 禁止任何运行时开关整体跳过审批，策略矩阵是唯一判定来源。

常驻门禁：`TestEveryDeclaredEndpointIsWiredAndDoesNotCrash` 遍历全部声明路由，
禁止 501/500/401/405/重定向；新增端点忘记接实现会直接让 CI 失败。
`go test -race ./...` 已包含它，无需额外配置。

---

## 10. 容器

`Dockerfile` 为 Go 1.27 alpine 三阶段外的两阶段静态构建，`CGO_ENABLED=0`，
复制 `default.pgo` 以启用 PGO；健康检查改用 `lui-server healthcheck`，
不再依赖容器内 `python`。GUI 不进镜像（默认构建不含 `gui` tag）。
