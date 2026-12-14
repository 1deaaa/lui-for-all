# 架构设计 · Go 1.27 后端

## 1. 设计目标

1. **功能不弱于 Python 原版**（运营/生图模块按用户要求豁免）。
2. **架构优于原版**：把原版散落在 8 处进程内字典/缓存的正确性收敛到持久化状态；
   把 4 套互不兼容的审批协议收敛为唯一状态机；把 GUI 直连 DB 与 REST 双写收敛为单一 Manager。
3. **后续维护友好**：接口分层、依赖单向、扩展点显式、契约可机器校验、测试可注入。
4. **全局符合 Go 1.27 语法并吃满 1.24→1.27 默认性能收益**（见 `GO_1_24_TO_1_27_BASELINE.md`）。

---

## 2. 分层与依赖方向

```
                       ┌──────────────────────────┐
                       │  cmd/server  cmd/mcpverify│
                       │  cmd/migrate cmd/matchbox-gui (gui tag) │
                       └────────────┬─────────────┘
                                    │
        ┌───────────────────────────┼────────────────────────────┐
        │                           │                            │
   httpserver                  Fyne GUI ─────────────┐           │
   (87 端点 / SSE / SPA)                            │           │
        │                                            │           │
     webui (内嵌产物 / 缓存策略 / gzip)              │           │
        │                                          │           │
      app.Service ◄──── 单一应用服务 ───────────────┘           │
        │                                    (共用 matchbox.Manager)
   ┌────┼──────────┬─────────────┬───────────────┐
   │    │          │             │               │
 agent  build   execution     runtime        matchbox
   │    │          │             │               │
   └────┴────┬─────┴──────┬──────┴───────┬───────┘
             │            │              │
          contract     store(WAL)      llm (不依赖 matchbox)
             │            │
        policy/probe/audit/redact/config/clock/observability
```

**硬性规则**
- `contract` 不依赖任何业务包；执行阶段只能依赖建图产出的版本化契约。
- `llm` 不依赖 `matchbox`，`matchbox` 不依赖 `app`；因此 GUI 与 HTTP 共用 Manager 无环。
- `httpserver` 只是薄适配，禁止自己实现落账、审批或图调用语义。
- GUI 代码带 `//go:build gui`，默认构建/CI/容器不链接 Fyne 与 OpenGL。
- `webui` 只管"把字节按 HTTP 语义发出去"，不认识任何业务概念；
  它不依赖 `app`，`httpserver` 也不替它做缓存或压缩决策。

### 2.1 前端宿主（internal/webui）

前端产物经 `go:embed all:static` 编入二进制，交付物是单一可执行文件。四条约束保证
"打了就带界面、换了就生效、发错能定位"：

| 约束 | 实现 | 代价 |
|---|---|---|
| 产物必须能进二进制 | `--sourcemap=false` + 20 MB 预算测试 | 无（`.map` 只是调试产物） |
| 发版必须立即生效 | 入口 `no-cache` + 强 ETag（按实际编码的字节计算） | 每次首屏多一次 304 往返 |
| 静态资源必须零回源 | `assets/` 长缓存 `immutable`（一年） | 依赖 URL 指纹，改名规则变化需重判 |
| 缺资源必须显式失败 | 带扩展名未命中一律 404 | 无（避免 HTML 冒充脚本） |

为什么不解析文件名来判断指纹：Vite 的 hash 本身可能含 `-`
（`AuditPage-Br7Q1-Je.css`），与普通文件名无法区分；因此改为依据
"`assets/` 即 bundler 产物"这一构建契约，并用真实产物逐文件校验
（`TestBundledAssetsAreImmutable`）——构建器改名规则会让测试失败，而不是静默缓存一年。

外置覆盖：`LUI_FRONTEND_DIST` 指向含 `index.html` 的目录时优先该目录，
用于现场换 UI 或前端联调；内嵌产物始终作为兜底，因此"外置目录被清空"不会导致白屏。

### 2.2 JSON 编解码策略（internal/jsonx）

Go 1.27 把 `encoding/json/v2` 转正，但它与 v1 有三处语义差异，直接全量替换会引入回归。
因此编解码收敛到 `internal/jsonx` 的三个入口，调用点不再各自 import 两个 json 包：

| 入口 | 语义 | 用在哪 |
|---|---|---|
| `Marshal` | v2 + `Deterministic(true)` | 全部编码（WAL、SSE、HTTP 响应、上游请求体） |
| `Unmarshal` | 严格 v2 | 自有字节：契约、快照回放 |
| `UnmarshalLax` | v2 快路径，失败回落 v1 | 第三方字节：LLM 上游、目标系统、登录响应 |

三处差异与对策：

1. **拒绝重复键** —— 上游偶发重名键会让整条流式中断 → `UnmarshalLax` 兜底。
2. **拒绝非法 UTF-8** —— 上游把多字节字符截断在不同分片时会出现 → 同上，v1 替换为 U+FFFD。
3. **map 键序不保证** —— 从 map 派生去重键/幂等键会算出不稳定指纹 → `Marshal` 默认
   `Deterministic`，与 v1 的键序行为对齐。事件 `DedupKey` 正是由序列化结果派生，
   去掉这一点会让重试时重复落账。

`UnmarshalLax` 的快路径是 v2：只有脏数据才付第二次解析的代价，正常流量不因"宽容"变慢；
回落写入独立临时变量，避免 v2 半写入状态与 v1 结果混合。

实测（Ryzen 9 7950X，`go test -bench`）：

| 场景 | v1 | v2 | 变化 |
|---|---|---|---|
| 流式分片解码（~200 B） | 726 ns | 554 ns | −24% |
| 列表对象解码（~1.5 KB → map） | 26.5 µs | 12.7 µs | −52% |
| 列表对象编码（~1.5 KB） | 7.18 µs | 5.69 µs | −21% |

基准与语义差异的固化用例：`internal/contract/json_bench_test.go`（对比）、
`internal/jsonx/jsonx_test.go`（策略与失败原子性）。

### 2.3 配置与能力的运行时覆盖

`config.Config` 的导出字段是**启动时的 `.env` 快照**；`/api/settings` 修改的三个值
（`LUI_MCP_API_TOKEN` / `LUI_SAFETY_DEFAULT_ACTION` / `LUI_DEMO_MODE`）通过
`atomic.Pointer[RuntimeSettings]` 原子替换，读侧统一走 `Config.Runtime()`。
这样既让改动同进程立即生效，又避免 `settingsPut` 与并发请求产生数据竞争；
写回 `.env` 用 `SetEnvFileKeys` 一次加锁完成三个键，防止并发"读-改-写"互相覆盖。
MCP 服务的 token 走 `TokenFn` 动态取值，不重启即可生效。

能力权限的 PATCH 是第二个覆盖层：已发布契约不可变（§3 不变量），
修改以 `capability_permissions:<projectID>` 设置项落 WAL，由
`store.Facade.ActiveGraph` 在**每次读取时复制切片后叠加**。放在门面层而不是
HTTP handler，是为了让 HTTP、执行、MCP 三条入口看到同一份权限；
复制切片是必须的，否则就地修改会污染引擎内存索引里的契约对象。

### 2.4 语法发现层（internal/build）

不引 tree-sitter cgo 是有意的架构取舍：单体 exe 要保持免 C 运行时、可交叉编译、容器无 gcc。
代价是不能照搬 S 表达式 Query，因此改为「复刻输出」而非「复刻机制」——
`syntax.go` 用行视图 + 括号/缩进平衡产出与 `decorated_definition` / `method_declaration`
等价的 `RouteSnippet`（完整声明块、真实行范围、归一化路径），
`adapters.go` 的 6 个派系只声明匹配规则与块风格，`project.go` 处理 Django 的跨文件 include 图。

三条不变量：

1. **匹配锚定在命中的第一行**。早期用 3 行窗口直接 `FindStringSubmatch`，
   `urlpatterns = [` 会因为下一行有 `path(...)` 被误判成路由，还会把上一个函数体的
   `return` 并进片段；现在要求匹配起点落在首行内。
2. **向上只收紧邻注解行**。放宽到「括号续行」会把赋值语句与上一方法体吞进来。
3. **语法与语义严格分离**。扫描器不判断安全等级；`CapabilityAnalyzer` 的 LLM 候选只能改
   摘要/领域/响应模式，`Safety`/`Permission`/`RequiresConfirmation` 由 `RuleSemanticProvider`
   唯一决定（§3、AGENTS.md 2.3）。

接线：`Service.Discover` 中 `OpenAPI` 与 `SourcePath` 不再二选一——双输入时以 OpenAPI 定结构、
用 `pathMatches` 对齐源码片段补 `RequestBodyFields` 与 `code_scan` 证据，
并按新内容重算版本 hash（否则同一 hash 会对应两份不同契约）。
`InferBodyFields` 与 32K 分块能力分析在一次建图里都会执行；
此前两者虽已实现却从未被 `Discover` 调用。

顺带修掉的隐藏缺陷：`truncate` 按字节截断中文 Summary 会产出半个字符，
`encoding/json/v2` 严格拒绝非法 UTF-8，导致契约版本计算整体失败；现按 rune 边界截断。

---

## 3. 单一事实来源与不变量

| # | 不变量 | 落地位置 |
|---|---|---|
| A1 | 契约冻结：RouteMap + CapabilityGraph 同事务发布 | `store.Facade.SaveGraph/CommitGraph/PublishGraph` |
| A2 | 版本由内容哈希生成，route_id / capability_id 稳定 | `contract.ComputeVersion` / `StableCapabilityID` |
| A3 | 语法定位与语义解释分离 | `build.FrameAdapter` vs `build.CapabilityAnalyzer` |
| A4 | 执行阶段不得读源码/AST | `execution.Facade` 只收 `ExecutionRequest` |
| A5 | 服务端不信任 LLM 自报安全等级 | `agent.EffectiveSafety` + `execution.PolicyFacade` |
| A6 | 唯一执行矩阵，无全局跳过审批开关 | `contract.ExecutionMatrix`；`/api/settings` 显式拒绝 `allow` |
| A7 | 8 类互斥失败，禁止布尔 success 代替 | `contract.FailureKind` |
| A8 | TaskEvent 先持久化再投影 SSE | `runtime.Emitter` + `store.AppendEvent` |
| A9 | 事件单调序号 + 稳定去重键 | `store.AppendEvent` / `runtime.EventDedupKey` |
| A10 | 幂等键贯穿到 HTTP 头 | `execution.Facade.Claim/Complete` → `TransportRequest.IdempotencyKey` |
| A11 | 单一审批状态机（批准/拒绝/过期/恢复） | `execution.ApprovalGate` |
| A12 | 所有输出 UI Block 经白名单校验 | `contract.ParseUIBlock` / `agent.GenerateUIBlocks` |
| A13 | 凭据不进日志/artifact/审计 | `redact` + `audit.Service` + `Res` 的 `json:"-"` |
| A14 | 进程重启可恢复四态 | `TaskRun.Recover()` + WAL 重放 |
| A15 | 用户态路由可达集 fail-closed | `agent.BuildCapabilityList` + `execution.PolicyFacade` |
| A16 | 登录类接口不暴露给 LLM | `agent.isLoginRoute` |
| A17 | 配置域单写者，GUI/HTTP 共用 Manager | `matchbox.Manager` |
| A18 | API Key 恒以密文落盘 | `KeyVault.EncryptLegacy` / `Manager.SetPlatformAPIKey` |
| A19 | 外部脏 JSON 兼容回放 | `matchbox.jsonv2UnmarshalCompat`；LLM 输出用 v1 宽松解析 |
| A20 | 去重/指纹确定性，恢复时不变化 | `agent.WriteFingerprint` / `BatchID` |
| A21 | 主密钥轮换可迁移/可清除且可审计 | `Manager.SetMasterKey` + `RotationReport` |
| A22 | 端点清单机器可校验 | `httpserver.Routes()` + CI 数量门禁 |

---

## 4. 执行门面（不可绕过）

`execution.Facade.Execute` 的固定顺序：

```
请求校验(幂等键/任务/能力/主体)
  → 加载指定版本契约（能力必须绑定该 RouteMap 版本）
  → 参数绑定（必填、路径模板、location 优先级、header/cookie）
  → 策略门面（身份 / 项目边界 / 可达集 / 唯一矩阵）
  → 审批门（已批准则 MarkResumed 放行；否则建单并挂起）
  → 幂等 Claim（in_progress 拒绝重复副作用；completed 复用结果）
  → 薄传输适配器（超时/幂等头/trace 头/响应脱敏）
  → 结果 / 事件 / 审计 / 幂等 Complete
```

参数 location 优先级与原版一致：写方法 `body>query>header>cookie>path`，
读方法 `query>path>header>cookie>body`；支持 `name@location` 显式键；无 hint 按方法默认。

`Execute` 与 `Collect` 共用同一个 `admit()`（身份 → 契约 → 参数 → 策略 → 审批），
因此 SSE / 分页这类长连接能力也走同一道门：`Collect` 只替换 I/O 回调，
幂等 Claim/Complete、artifact、事件与审计完全一致，适配器无法旁路策略。

---

## 5. Agentic 编排（CloudWeGo Eino 图）

编排层**整体是 Eino 图**，不是「手写循环 + 局部调用 Eino」。图由 `internal/agent/graph.go`
构建，`compile()` 每次运行按当前已发布契约重新装配，节点与边如下：

```
START → seed(写入本地状态)
      → 分支一(有可用模型?) → director(ChatModel 节点) / rule_plan(确定性降级)
      → 分支二(有工具调用?) → gate → tools(ToolsNode) → observe → 回到 director
                            ↘ finalize(摘要 + UI Block) → END
```

用到的 Eino 能力与用途一一对应：

| Eino 机制 | 本项目的用法 |
|---|---|
| `compose.NewGraph[[]*schema.Message, *schema.Message]` | 编排唯一入口，输入是对话历史，输出是最终答复 |
| `AddChatModelNode` + 自定义 `model.ToolCallingChatModel` | `internal/agent/model.go` 把 OpenAI 兼容客户端接入图，支持 `Generate`/`Stream`/`WithTools`，完整保留 `tool_calls`/`tool_call_id` |
| `AddToolsNode` + `compose.NewToolNode` | 每个已发布能力注册成一个 `tool.InvokableTool`，`UnknownToolsHandler` 兜住模型幻觉工具名 |
| `NewGraphBranch` | 两个分支：模型可用性、是否存在工具调用；`observe → director` 构成有界循环 |
| `WithGenLocalState` + `ProcessState` | `runState` 保存历史、迭代计数、artifact/审批/决策投影；并发工具通过状态锁串行写入 |
| `WithCheckPointStore` | 检查点写进 WAL（`store.OpPutCheckpoint`），进程重启后可继续被中断的图 |
| `StatefulInterrupt` + `BatchResumeWithData` | 写操作挂起唯一审批门；恢复时精确定位中断点，不重放已完成的工具调用 |
| `callbacks.Handler` | 节点生命周期投影为 `task_progress`/`node_completed` 事件（只观测，不参与决策） |
| `WithMaxRunSteps` | 迭代上限硬约束，防止有界循环被模型拖成死循环 |

**动作空间 = 工具集**：工具由 `RouteMap` + `CapabilityGraph` 生成，名称由 `route_id`
规范化得到（`GET:/items/{id}` → `get_items_id`），描述里带安全等级、响应模式与参数清单，
参数 schema 由契约的参数/请求体字段生成。登录类能力与用户不可达路由一律不注册（fail-closed）。

**分层不变量没有被 Eino 打破**：工具只负责「描述动作 + 发起执行」，所有身份、契约绑定、
参数绑定、权限、策略、审批、幂等、超时、脱敏、artifact、事件与审计仍然只在
`execution.Facade` 里发生（见第 4 节）。模型自报的安全等级仍被忽略。

**失败降级是适配层属性**：`chatModel.Generate` 遇到 401/429/5xx/网络错误时调用
`graphCtx.onModelFailure` 返回确定性规则决策（并置 `LLMUsable=false`，摘要阶段同步降级），
因此离线、无 Key、配额耗尽场景仍能完成只读任务，且不会把错误伪装成成功。
用途槽位优先 `reason`，未配置时回退 `main`，避免「只配了 main 却静默降级」。

**审批协议唯一化**：`PendingWrite.WriteID` 直接使用幂等键，与审批单 `write_id` 同源，
审批人回传的值与执行门面判定完全一致；同一轮多个写操作共享一个 `batch_id`。
恢复时 `Runner.Resume` 会把该任务所有审批结论一次性传入，已批准的写入按同一幂等键继续，
已拒绝的写入直接把「拒绝」回灌给模型继续对话，未决的写入重新挂起等待审批。

**401 接力**：`agent.TokenManager` 每项目一把锁、双重检查自动登录；
Bearer 模式注入 6 个等价头，Cookie 模式注入会话 Cookie；401 清缓存重登后用同一幂等键重试一次。

**与旧实现的差别**：旧版是「LLM 输出 JSON 决策 + 手写 for 循环 + 进程内决策缓存」，
审批恢复依赖把 `ResumeDecisions` 原样传回，跨进程不可恢复。现在决策由原生工具调用表达，
恢复由检查点驱动，`Runner.Resume` 在没有检查点时直接拒绝执行，避免「恢复」退化成重放。

---

## 6. matchbox 配置域

原版：Tkinter GUI 直接操作 SQLite `llm_config.db`（16 张表），REST 走 `AIManager`，
两条路径共享表但各自缓存 → 双写漂移。

本实现：`matchbox.Manager` 是唯一写入点，HTTP 与 Fyne GUI 都只经由它。
持久化抽象为 `Store` 接口：

- `FileStore`：`os.Root`（Go 1.24）限制目录、临时文件 + `Rename` 原子替换、
  `ReloadIfChanged` 用 mtime/size 感知外部写入。
- `InMemoryStore`：测试、GUI 离线预览、无磁盘权限场景。
- 未来换 Postgres/Redis 只需实现 `Store`，Manager 与两个入口都不改。

配置格式与 Python 版双向兼容：`matchbox_cfg.yaml`（简写字符串 / dict 两种模型写法）、
`matchbox_key.yaml`（密文表）、`.env`（`LLM_KEY`）、`matchbox_state.json`。
`KeyVault` 生成的 `ENC:` Fernet 密文可被 Python `cryptography.fernet` 直接解开，
也能读回带 padding 的历史密文与多层嵌套 `ENC:`。

---

## 7. Fyne 管理台

`cmd/matchbox-gui` 复刻原 Tkinter 管理台 40 项功能：

| 分区 | 功能 |
|---|---|
| 启动 | 主密钥缺失强制设置、轮换/旧密钥迁移/清除历史密钥、窗口 1360×820 居中 |
| 平台配置 | 下拉切换、新增/删除/改名/改 URL/设默认、URL 规范化校验、Key 掩码输入与严格解密 |
| 已配置模型 | 新增/编辑/删除、上移/下移排序、探测值自动填入 token 上限、Temperature 范围校验、Extra Body 宽松解析 |
| 模型探测 | GET /models、缓存（平台::URL::Key）、实时筛选、添加选中/自定义名称、切换平台自动探测 |
| 测试 | 连通性测试、Embedding 向量校验、5 秒流式测速（首字延迟/每秒进度/token-s） |
| 用途 | 系统用途槽位 CRUD、平台/模型联动绑定 |
| 用户 | 8 列调用总览、列头排序、用户详情 8 列明细、10 字段配额策略 + 状态 JSON、加载/保存/清空 |
| 配置 | 刷新、从 YAML 重置、导出到 YAML、彩色操作日志、状态栏 |
| 增强 | 浅色/深色主题切换（原版无） |

所有耗时操作在后台 goroutine 执行，UI 更新统一经 `fyne.Do`（Go 1.25+ 的线程安全入口）。

---

## 8. 扩展点

| 扩展点 | 接口 | 当前实现 | 替换代价 |
|---|---|---|---|
| 持久化引擎 | `store.Engine` / `matchbox.Store` | WAL + 内存索引 / JSON 快照 | 实现接口，改装配 |
| LLM Provider | `llm.Provider` | OpenAI 兼容 | 实现接口 |
| 精确分词器 | `llm.Tokenizer` | 多模型族启发式估算 | `SetTokenizer` |
| AST 适配器 | `build.FrameAdapter` / `ProjectAdapter` | 6 派系纯 Go 结构化扫描器（含 include 递归） | 新增适配器并注册；换真 tree-sitter 才需开 CGO |
| 能力语义 | `build.CapabilityAnalyzer` / `SemanticProvider` | LLM 并行 + 规则兜底 | 换 Resolver |
| 传输协议 | `execution.Transport` | HTTPTransport / FakeTransport | 实现 `Do` |
| Agent 编排 | `app.AgentRunner` | `agent.Runner`（Eino 图） | 注入替换；未注入走确定性规则编排器 |
| 图节点 / 分支 | `compose.Graph` 节点与 `GraphBranch` | 见第 5 节 | 在 `graph.go` 增删节点，契约与门面不变 |
| 检查点存储 | `compose.CheckPointStore` | WAL（`store.Facade`） | 实现 `Get`/`Set`(+`Delete`) 即可换 Redis/PG |
| 图状态 | `runState`（`WithGenLocalState`） | 历史/迭代/投影，复合结构用 JSON 字节 | 加字段需保持 gob 可序列化 |

---

## 9. 与原版相比修掉的系统性缺陷

1. `TaskEvent` 全库零写入 → 事件先持久化再 SSE 投影。
2. checkpointer 为纯内存 `MemorySaver` → WAL + 四态恢复。
3. `policy/**` 与 `ExecutionService` 零调用 → 唯一执行门面强制经过策略。
4. 8 处进程内字典/锁承担正确性 → 状态外置 + 确定性 ID。
5. 4 套互不兼容审批协议 → 单一状态机 + 决策缓存。
6. 两套冲突 `ExecutionMatrix` / 两套 `PermissionLevel` → 唯一定义。
7. 401 重试会重复执行写入 → 幂等键贯穿 + Claim/Complete。
8. A2UI 白名单只在输入侧 → 生成与输出侧共用 `ValidateUIBlock`。
9. `DiscoveryService.get_route_map` 回读丢字段 → 契约完整保存与回读。
10. GUI 直连 DB 双写漂移 → HTTP/GUI 共用 Manager。
11. `matchbox_key.yaml` 未忽略 → `.gitignore`/`.dockerignore` 明确排除。
12. Dockerfile 把 `.env` 打进镜像 → `.dockerignore` 排除。
13. CI 从不跑测试 → 竞态/覆盖率/lint/GUI/端点数全为硬门禁。
14. 容器内 `python` 健康检查 → 原生 `healthcheck` 子命令。
15. 审批 `write_id` 与客户端看到的 `write_id` 不同源 → 统一为幂等键，审批回传值可直接使用。
16. 同一次调用重复投影 artifact → 按 `ArtifactID` 去重，返回真实调用次数。
17. 「恢复」可能退化成全新执行 → 无检查点时 `Resume` 直接拒绝，杜绝重放副作用。
18. 只配 `main` 槽位时编排静默降级 → `reason` 缺省回退 `main`，并在事件里显式标记降级。

---

## 10. 边界与诚实说明

**已实现并测试**：上述全部核心链路、87 端点、Fyne GUI、前端产物内嵌（单体 exe）、
Go 1.27 特性验收、竞态/覆盖率/真实进程 E2E。

**接口已留、未接外部系统**：tree-sitter **cgo 绑定**（当前用纯 Go 结构化扫描器复刻其输出，
见 §2.4）、真实 tokenizer（上游 usage 优先 + 估算兜底）、Postgres/Redis 引擎、OTel exporter、
真实远端 LLM 计划/摘要（本地可注入 Resolver，未配置远端 Key 时走规则降级）。

**按用户要求不迁移**：在线生图、兑换码、点数账户/流水、额度发放活动、GUI 冗余副本。
这些不影响运行时主链路，且从 Go 侧的 import 耦合中彻底移除。

**`sample-fastapi` 夹具**继续保留 Python（compose 中独立服务），属于测试目标系统而非后端本体。

**JSON 依赖**：Eino 依赖 `bytedance/sonic` 做 JSON 加速，已锁 v1.15.5（支持 Go 1.27），
SIMD 汇编路径生效，不再打印 fallback 警告。项目自身的 JSON 处理走 `internal/jsonx`
（编码 v2 + Deterministic / 解码 v2 快路径 + v1 兜底），见 §2.2。

**检查点体积**：检查点保存对话历史与投影（artifact/审批/决策），体量与单次任务的工具调用数成正比；
任务进入终态后立即删除，避免 WAL 无限增长。
