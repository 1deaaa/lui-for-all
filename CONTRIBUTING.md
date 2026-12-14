# 贡献指南

感谢参与 `LUI-for-All`。提交代码前请先阅读 [AGENTS.md](AGENTS.md)，了解当前 Go 主线的分层边界与架构不变量。

> **主线说明**：当前活跃开发主线为根目录的 **Go 1.27 后端**（`cmd/` + `internal/`）与 **Vue 3 / TypeScript 前端**（`frontend/`）。`legacy/python/` 为早期历史归档，不再接受新功能或修复。

---

## 1. 开发环境准备

- **Go**：1.27+
- **Node.js / pnpm**（涉及前端时）：Node.js `^20.19.0 || >=22.12.0`，`pnpm` 10+
- **golangci-lint**（可选，推荐）：用于运行 `make lint`
- **CGO / 图形库**（仅修改 `cmd/matchbox-gui` 时需要）

常用本地验证命令：

```bash
make fmt            # 格式化 ./cmd 与 ./internal
make vet            # go vet ./...
make lint           # go vet + golangci-lint run ./...
make test           # 全量单元测试
make race           # 竞态检测（需 CGO_ENABLED=1）
make assets         # 构建前端并输出到 internal/webui/static
make static-verify  # 校验内嵌前端体积预算与不可变契约
```

---

## 2. 推荐贡献方向

### 2.1 新增或增强源码路由适配器（最高优先级）

当前 `internal/build/adapters.go` 通过 6 类纯 Go 适配器覆盖主流后端框架：

| 适配器名 | 覆盖语言与框架/风格 | 对应示例（`backend_for_test/`） |
|---|---|---|
| `python_decorator` | Python 装饰器路由（FastAPI、Flask 等） | `fastapi_sample` |
| `django_urlconf` | Django `urlpatterns` / `include()` 跨文件路由 | `django_sample` |
| `java_spring` | Java Spring Boot / Spring MVC 注解路由 | `springboot_sample` |
| `aspnet_core` | C# ASP.NET Core Attribute Controller / Minimal API | `aspnetcore_sample` |
| `nodejs_typescript` | Express / Fastify / NestJS 等 JS/TS 路由 | `node_sample`、`node_native_sample` |
| `go_web` | Gin / Echo / Fiber / Chi / `net/http` | `go_gin_sample` |

**待扩展方向**：Ruby（Rails / Sinatra）、PHP（Laravel / Slim）、Rust（Axum / Actix）、Java（Quarkus / Micronaut）、以及现有框架在跨文件前缀拼接、嵌套路由与复杂参数绑定上的精度提升。

**新增适配器步骤**：
1. 在 `internal/build/` 中实现 `FrameAdapter` 接口（定义见 `internal/build/adapter.go`）：
   - `Name() string`
   - `CanHandle(ctx context.Context, file SourceFile) bool`
   - `Extract(ctx context.Context, files []SourceFile) ([]RouteSnippet, error)`
   - 若框架存在跨文件路由拼接（如 Django `include()`），可额外实现 `ProjectAdapter` 接口的 `ExtractProject(ctx context.Context, src SourceRef) ([]RouteSnippet, error)`。
2. 在 `internal/build/adapters.go` 的 `DefaultRegistry()` 中注册新适配器；若引入新语言扩展名，同步更新 `sourceExts`。保持**纯 Go、无 CGO 依赖**。
3. 适配器只负责**语法定位**（提取方法、路径、行范围、完整代码块与证据），不要在适配器内耦合 LLM 或执行逻辑。
4. 在 `backend_for_test/` 新增或复用代表样例，并在 `internal/build/` 补充提取与回归测试。
5. 运行验证：

```bash
go test -count=1 -v ./internal/build/...
```

### 2.2 其他高价值方向

- **OpenAPI 与源码片段对齐**：提升路径参数风格归一化、前缀合并与 `route_id` 匹配准确率。
- **前端与受控 UI Block**：改进 `frontend/` 交互体验，或扩展白名单 UI Block（须同步更新 `internal/contract/uiblock.go`、前端受控渲染组件及 `API_REFERENCE.md`，严禁 `v-html` 或任意脚本渲染）。
- **执行与安全边界测试**：补充权限、策略分级、审批中断/恢复、幂等去重、脱敏与 WAL 故障恢复测试。
- **桌面配置台 `cmd/matchbox-gui`**：改进 Fyne 界面体验（必须保留 `//go:build gui` 标签，并用 `make gui && make gui-test` 验证）。

---

## 3. 提交 PR 前自检清单

- [ ] **范围清晰**：单个 PR 只解决一个明确问题，不混入无关重构或格式化噪声。
- [ ] **遵守架构不变量**：未破坏建图/执行解耦、未绕过 `execution.Facade`、未绕过 `store.Facade` 写 WAL。
- [ ] **同步接口文档**：若增删改了任意 HTTP 路由、MCP 工具、请求/响应字段、SSE 事件或 UI Block，已在同一 PR 中同步更新 [API_REFERENCE.md](API_REFERENCE.md) 与 `internal/httpserver/router.go` 中的 `Routes()`。
- [ ] **前端产物校验**：若修改了 `frontend/`，已执行 `make assets && make static-verify` 通过体积预算与契约检查（注意 `internal/webui/static/` 不入仓）。
- [ ] **测试与规范**：新增代码注释使用简体中文；新增或修改的逻辑均附带验证真实行为的测试，且 `make fmt && make vet && make test` 全部通过；未破坏 `CGO_ENABLED=0` 主服务构建。
