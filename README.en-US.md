# LUI-for-All

[简体中文](README.md) | English | [日本語](README.ja-JP.md)

**Build a governed Language User Interface (LUI) over existing HTTP business backends without modifying them.**

Import an OpenAPI specification or point LUI-for-All at your backend source directory to automatically discover routes and construct a versioned `RouteMap` and `CapabilityGraph`. Human users and external AI agents can then operate your system through the **built-in Web UI**, the **`/api/chat/*` streaming protocol**, or **MCP (Model Context Protocol)** — all enforced by server-side authorization, safety policies, human-in-the-loop write approvals, idempotency, and full audit trails.

---

## Key Features

- **Dual-Track Capability Discovery (OpenAPI + Multi-Language Source Scanning)**
  - Fetches OpenAPI specs automatically and ships with 6 pure-Go structural route adapters: Python decorators (FastAPI / Flask, etc.), Django URLConf, Java Spring, ASP.NET Core, Node.js / TypeScript (Express / NestJS / Fastify, etc.), and Go Web (Gin / Echo / Fiber / Chi / `net/http`).
  - Uses an LLM to generate natural-language capability descriptions and safety classifications, falling back gracefully to deterministic rules when no LLM is configured.
- **Governed, Interruptible, Auditable Execution Loop**
  - Orchestrates multi-step tool calls via **CloudWeGo Eino** with checkpointed interrupts and resumption (`StatefulInterrupt`).
  - The LLM only proposes candidate plans and arguments. Every external call passes through a non-bypassable server-side execution facade: **identity & role-accessibility checks → safety policy verdict → human approval gate for write/high-risk actions → idempotency claim → HTTP transport → response redaction & audit logging**.
  - Task runs, event streams, approvals, and HTTP execution records are persisted for event replay and end-to-end auditing.
- **Three Integration Surfaces**
  1. **Built-in Web UI**: Ready-to-use admin console (projects, role profiles, approvals, audit logs, LLM and system settings) plus end-user chat pages (`/:slug`) with dual-channel Admin / User JWT authentication.
  2. **Custom Frontend Protocol (`/api/chat/*`)**: Unified SSE streaming, approval resumption, and a server-whitelisted **UI Block** protocol (text, metric cards, data tables, ECharts, confirmation panels, filter forms, timelines, diffs, controlled A2UI). Arbitrary HTML and scripts are strictly forbidden.
  3. **External Agent Integration (`/mcp`)**: Streamable HTTP JSON-RPC (`/mcp/`) and SSE notifications (`/mcp/sse`) exposing 5 tools (`list_projects`, `get_project_capabilities`, `chat`, `get_task_run_result`, `get_session_history`).
- **Single-Binary Deployment**
  - Go 1.27 backend with the Vue 3 frontend embedded via `go:embed` and a local WAL storage engine (`workspace/lui-go.wal`). Run with **one binary + one `workspace` directory** — no external database or reverse proxy required.
  - Built-in `matchbox` LLM configuration, key encryption, quota, and usage hub, manageable via the Web UI or the optional Fyne desktop app (`cmd/matchbox-gui`).

---

## Architecture Overview

LUI-for-All strictly decouples **build-time discovery** from **runtime execution** through versioned contracts:

```text
[Build Stage — internal/build]
  OpenAPI / Source Code ──▶ Syntax Adapters + Semantic Analysis ──▶ Versioned RouteMap & CapabilityGraph (WAL)
                                                                                 │
                                                                                 ▼
[Execution Stage — internal/agent + internal/execution]
  Web UI / /api/chat/* / MCP
       │
       ▼
  app.Service ──▶ Eino Agentic Loop (candidate calls; deterministic rule fallback without LLM)
                       │
                       ▼
  execution.Facade (non-bypassable):
    Contract Binding ─▶ Auth/Policy ─▶ Approval Gate ─▶ Idempotency Claim ─▶ HTTP Transport ─▶ Redact / Events / Audit
```

---

## Quick Start

### Option 1: Docker Compose (Recommended)

The bundled `docker-compose.yml` starts LUI-for-All alongside sample FastAPI and Node.js business backends:

```bash
docker compose up -d --build
```

Open `http://localhost:6689`:
1. Complete initial admin setup and sign in.
2. Configure an LLM provider and API key under **Settings / LLM Management**.
3. Import one of the bundled sample backends (`http://sample-fastapi:8010` or `http://sample-node:8020`) or your own service, run discovery, and start chatting.

### Option 2: Build and Run from Source

Requirements: **Go 1.27+**, **Node.js 20.19+ / 22.12+**, **pnpm 10+**.

```bash
# 1. Install frontend dependencies and build embedded static assets (to internal/webui/static)
cd frontend && pnpm install && cd ..
make assets

# 2. Run the server (default :6689, data in workspace/)
make run
```

Build standalone release binaries (with embedded frontend and PGO):

```bash
make assets
make exe        # Windows single binary: bin/lui-for-all.exe
# or on Linux/macOS:
make build      # bin/lui-server, bin/lui-mcpverify, bin/lui-migrate
```

Build the optional Fyne desktop LLM manager (requires local CGO and OpenGL/graphics libraries):

```bash
make gui        # bin/matchbox-gui (-tags gui)
```

> Tip: To hot-swap the frontend without recompiling Go, point `LUI_FRONTEND_DIST` to any directory containing `index.html`, or run `cd frontend && pnpm dev` during frontend development.

---

## Configuration

Settings can be provided via environment variables or `workspace/.env` (environment variables take precedence; if `LUI_JWT_SECRET` is omitted, a random secret is generated and written back to `workspace/.env` on first start):

| Variable | Default | Description |
|---|---|---|
| `PORT` | `6689` | HTTP listen port |
| `LUI_WORKSPACE_DIR` | `workspace` | Working directory for `.env`, WAL, and state files |
| `LUI_DB_PATH` | `workspace/lui.db` | Determines the WAL directory (stored as `lui-go.wal` in the same folder) |
| `LUI_JWT_SECRET` | Auto-generated | Signing secret for Admin / User JWTs |
| `LUI_MCP_API_TOKEN` | Empty (disabled) | Bearer token for MCP access; requests are rejected when unset |
| `LUI_SAFETY_DEFAULT_ACTION` | `confirm` | Default policy action for write operations (hot-reloadable via Settings) |
| `LUI_DEMO_MODE` | `false` | Enable demo login mode |
| `LLM_KEY` | — | Master encryption key for stored LLM API keys |
| `AGENT_MATCHBOX_HOME` | `workspace/agent_matchbox` | LLM configuration center directory (shared with `matchbox-gui`) |
| `LUI_OTLP_ENDPOINT` | Empty (disabled) | OpenTelemetry OTLP exporter endpoint |
| `LUI_FRONTEND_DIST` | `frontend_dist` | Optional external frontend directory overriding embedded assets |

See [.env.example](.env.example) for a full template.

---

## MCP Integration

Once `LUI_MCP_API_TOKEN` is set, external AI clients can connect over Streamable HTTP:

- **JSON-RPC endpoint**: `POST http://<host>:6689/mcp/` (`Authorization: Bearer <LUI_MCP_API_TOKEN>`)
- **SSE notification stream**: `GET http://<host>:6689/mcp/sse`
- **Exposed tools**:
  - `list_projects` — list imported target projects
  - `get_project_capabilities` — query capabilities by domain, safety level, or keyword
  - `chat` — send natural-language instructions to a project (pass `session_id` for multi-turn context)
  - `get_task_run_result` — inspect task execution status and artifacts
  - `get_session_history` — retrieve conversation history

Run `make mcp-verify` to verify the MCP protocol locally.

---

## Repository Layout & Docs

```text
cmd/
  server/            Main server CLI (serve / healthcheck / probe / routes / version)
  matchbox-gui/      Optional Fyne desktop LLM configuration tool (-tags gui)
  mcpverify/         MCP connectivity & contract verification CLI
  migrate/           Legacy data-to-WAL migration CLI
internal/            Go backend packages (build / contract / agent / execution / app / store / httpserver / mcp / webui ...)
frontend/            Vue 3 + TypeScript + Vite frontend
backend_for_test/    Multi-language sample backends for regression tests and demos
legacy/python/       Read-only historical Python archive (excluded from main build)
```

- **API Reference (Single Source of Truth)**: [API_REFERENCE.md](API_REFERENCE.md) (also served at `/docs`, `/redoc`, and `/openapi.json`)
- **Architecture Invariants & AI Guidelines**: [AGENTS.md](AGENTS.md)
- **Contributing Guide**: [CONTRIBUTING.md](CONTRIBUTING.md)

---

## License

Licensed under the [Apache License 2.0](LICENSE).
