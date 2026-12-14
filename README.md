# LUI-for-All

简体中文 | [English](README.en-US.md) | [日本語](README.ja-JP.md)

**为既有 HTTP 业务系统快速构建可控的自然语言交互层（Language User Interface）。**

LUI-for-All 不要求改造原业务后端。只需导入目标系统的 OpenAPI 规范或源码目录，系统即可自动发现路由并构建版本化的能力图谱（`RouteMap` + `CapabilityGraph`），随后通过**内置 Web 控制台**、**`/api/chat/*` 流式协议**以及 **MCP（Model Context Protocol）**，让人类用户和外部 AI Agent 在服务端权限、安全策略、写操作人工审批、幂等防重与完整审计的约束下，安全地操作你的业务系统。

---

## 核心特性

- **双轨能力发现（OpenAPI + 多语言源码扫描）**
  - 支持直接抓取 OpenAPI 规范，也内置 6 类纯 Go 结构化源码路由适配器：Python 装饰器（FastAPI / Flask 等）、Django URLConf、Java Spring、ASP.NET Core、Node.js / TypeScript（Express / NestJS / Fastify 等）与 Go Web（Gin / Echo / Fiber / Chi / `net/http`）。
  - 结合 LLM 自动生成面向自然语言的业务能力描述与安全分级；未配置 LLM 时自动回退到确定性规则，不阻塞建图。
- **可控、可中断、可审计的执行闭环**
  - 基于 **CloudWeGo Eino** 编排 Agentic Loop，支持多轮工具调用与检查点中断/恢复（`StatefulInterrupt`）。
  - LLM 仅产出候选计划与参数，所有外部调用必须经由服务端统一执行门面完成**身份与角色可达性校验 → 安全策略判定 → 高危/写操作人工审批 → 幂等键防重 → HTTP 调用 → 响应脱敏与审计落账**。
  - 所有任务运行、事件流、审批决定与 HTTP 执行记录均落盘保存，支持事件回放与全链路审计。
- **三种接入方式**
  1. **内置 Web UI**：开箱即用，包含管理员控制台（项目管理、角色画像、审批、审计、LLM 与系统设置）及面向终端用户的项目对话页（`/:slug`），支持 Admin / User 双通道 JWT 鉴权。
  2. **自定义前端接入（`/api/chat/*`）**：提供统一的 SSE 流式对话、审批恢复与白名单 **UI Block**（文本、指标卡、数据表、ECharts 图表、确认面板、筛选表单、时间线、对比卡、受控 A2UI）协议，严格禁止任意 HTML/脚本注入。
  3. **外部 Agent 接入（`/mcp`）**：提供 Streamable HTTP JSON-RPC（`/mcp`）与 `/mcp/sse` 通知通道，暴露 `list_projects`、`get_project_capabilities`、`chat`、`get_task_run_result`、`get_session_history` 5 个工具，支持外部 AI 客户端直接联动业务系统。
- **单二进制极简交付**
  - Go 1.27 后端通过 `go:embed` 内嵌 Vue 3 前端产物，搭配本地 WAL 持久化引擎（`workspace/lui-go.wal`），**一个二进制 + 一个 `workspace` 目录即可运行**，无需外部数据库或反向代理。
  - 内置 `matchbox` LLM 配置与用量中心，支持在 Web 端管理多平台/多模型密钥与配额，也提供独立桌面配置台 `cmd/matchbox-gui`（Fyne 实现）。

---

## 架构速览

LUI-for-All 严格分离**建图阶段**与**执行阶段**，二者只通过版本化契约连接：

```text
[建图阶段 internal/build]
  OpenAPI / 业务源码 ──▶ 语法适配器 + 语义分析 ──▶ 版本化 RouteMap & CapabilityGraph (WAL)
                                                               │
                                                               ▼
[执行阶段 internal/agent + internal/execution]
  Web UI / /api/chat/* / MCP
       │
       ▼
  app.Service ──▶ Eino Agentic Loop（产出候选调用，无 LLM 时降级规则编排）
                       │
                       ▼
  execution.Facade（不可绕过）：契约绑定 ─▶ 权限/策略 ─▶ 审批门 ─▶ 幂等占用 ─▶ HTTP 传输 ─▶ 脱敏/事件/审计
```

---

## 快速开始

### 方式一：Docker Compose 一键体验（推荐）

仓库内置 `docker-compose.yml`，会同时拉起 LUI-for-All 主服务以及用于体验的 FastAPI / Node.js 示例业务后端：

```bash
docker compose up -d --build
```

启动后访问 `http://localhost:6689`：
1. 首次进入完成管理员初始化并登录；
2. 在「设置 / LLM 管理」中配置模型平台与 API Key；
3. 在「项目」中导入内置示例服务（`http://sample-fastapi:8010` 或 `http://sample-node:8020`）或你自己的业务后端，触发能力发现即可开始对话操作。

### 方式二：从源码本地运行

环境要求：**Go 1.27+**、**Node.js 20.19+ / 22.12+**、**pnpm 10+**。

```bash
# 1. 安装前端依赖并构建内嵌静态资源（输出至 internal/webui/static）
cd frontend && pnpm install && cd ..
make assets

# 2. 启动后端服务（默认监听 :6689，数据目录 workspace/）
make run
```

如需单文件发布（含内嵌前端与 PGO 优化）：

```bash
make assets
make exe        # 生成 bin/lui-for-all.exe
# 或 Linux/macOS：
make build      # 生成 bin/lui-server、bin/lui-mcpverify、bin/lui-migrate
```

如需构建可选的 Fyne 桌面 LLM 配置台（需本机 CGO 与图形库支持）：

```bash
make gui        # 生成 bin/matchbox-gui（-tags gui）
```

> 提示：如果不重新编译 Go 二进制而想临时替换前端界面，可通过 `LUI_FRONTEND_DIST` 指向含 `index.html` 的目录，或直接运行 `cd frontend && pnpm dev` 进行前端开发调试。

---

## 常用配置

配置可通过进程环境变量或 `workspace/.env` 提供（环境变量优先；缺省 `LUI_JWT_SECRET` 会在首次启动时自动生成并写回 `workspace/.env`）：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `PORT` | `6689` | HTTP 服务监听端口 |
| `LUI_WORKSPACE_DIR` | `workspace` | 工作目录，存放 `.env`、WAL 与配置状态 |
| `LUI_DB_PATH` | `workspace/lui.db` | 决定 WAL 文件所在目录（实际落盘为同目录 `lui-go.wal`） |
| `LUI_JWT_SECRET` | 自动生成 | Admin / User JWT 签名密钥 |
| `LUI_MCP_API_TOKEN` | 空（禁用） | MCP 接入认证 Token，未设置时拒绝外部 MCP 请求 |
| `LUI_SAFETY_DEFAULT_ACTION` | `confirm` | 写操作默认安全策略动作（可在管理台热更新） |
| `LUI_DEMO_MODE` | `false` | 是否启用演示登录模式 |
| `LLM_KEY` | — | LLM 平台 API Key 加密主密钥 |
| `AGENT_MATCHBOX_HOME` | `workspace/agent_matchbox` | LLM 配置中心数据目录（与 `matchbox-gui` 共享） |
| `LUI_OTLP_ENDPOINT` | 空（关闭） | OpenTelemetry OTLP 导出地址 |
| `LUI_FRONTEND_DIST` | `frontend_dist` | 可选外置前端产物目录，存在 `index.html` 时覆盖内嵌 UI |

完整示例见 [.env.example](.env.example)。

---

## MCP 接入

配置 `LUI_MCP_API_TOKEN` 后，外部 AI 客户端可通过 Streamable HTTP 接入：

- **JSON-RPC 端点**：`POST http://<host>:6689/mcp/`（Header：`Authorization: Bearer <LUI_MCP_API_TOKEN>`）
- **SSE 通知通道**：`GET http://<host>:6689/mcp/sse`
- **可用工具**：
  - `list_projects`：列出已导入的业务项目
  - `get_project_capabilities`：按领域、安全等级或关键词查询项目能力
  - `chat`：向指定项目发送自然语言操作指令（支持传入 `session_id` 维持多轮上下文）
  - `get_task_run_result`：查询历史任务执行详情与产物
  - `get_session_history`：回看会话历史消息

本地可使用 `make mcp-verify` 验证 MCP 协议链路。

---

## 仓库结构与文档

```text
cmd/
  server/            主服务入口（serve / healthcheck / probe / routes / version）
  matchbox-gui/      可选 Fyne 桌面 LLM 配置台（-tags gui）
  mcpverify/         MCP 协议验证工具
  migrate/           历史数据迁移至 WAL 工具
internal/            Go 后端核心包（build / contract / agent / execution / app / store / httpserver / mcp / webui ...）
frontend/            Vue 3 + TypeScript + Vite 前端源码
backend_for_test/    多语言示例业务后端（用于回归测试与演示）
legacy/python/       早期 Python 版本只读归档（不参与主线构建）
```

- **接口契约（唯一事实来源）**：[API_REFERENCE.md](API_REFERENCE.md)（服务运行后也可直接访问 `/docs`、`/redoc`、`/openapi.json`）
- **架构不变量与 AI 协作规范**：[AGENTS.md](AGENTS.md)
- **贡献指南**：[CONTRIBUTING.md](CONTRIBUTING.md)

---

## 开源协议

本项目基于 [Apache License 2.0](LICENSE) 开源。
