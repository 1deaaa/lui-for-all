# LUI-for-All

[简体中文](README.md) | [English](README.en-US.md) | 日本語

**既存の HTTP 業務バックエンドを改修することなく、制御可能な自然言語インターフェース層（LUI）を構築します。**

対象システムの OpenAPI 仕様書またはソースコードディレクトリを取り込むだけで、ルートを自動検出し、バージョン管理された `RouteMap` と `CapabilityGraph` を生成します。生成後は**内蔵 Web UI**、**`/api/chat/*` ストリーミング API**、および **MCP（Model Context Protocol）** を通じて、サーバー側の権限検証・安全ポリシー・書き込み操作の承認フロー・冪等性制御・完全な監査ログのもとで、人や外部 AI エージェントから安全に業務システムを操作できます。

---

## 主な特徴

- **デュアルトラック機能検出（OpenAPI + 多言語ソース解析）**
  - OpenAPI 仕様の自動取得に加え、6 種類の Pure Go 構造化ルートアダプターを内蔵しています：Python デコレーター（FastAPI / Flask 等）、Django URLConf、Java Spring、ASP.NET Core、Node.js / TypeScript（Express / NestJS / Fastify 等）、Go Web（Gin / Echo / Fiber / Chi / `net/http`）。
  - LLM を用いて自然言語向けの機能説明と安全レベルを補完し、LLM 未設定時やエラー時は決定論的ルールへ自動フォールバックするため、グラフ構築をブロックしません。
- **制御可能・中断可能・監査可能な実行ループ**
  - **CloudWeGo Eino** による Agentic Loop とチェックポイント中断・再開（`StatefulInterrupt`）を採用しています。
  - LLM は実行候補とパラメータの提案のみを行い、すべての外部呼び出しは迂回不能なサーバー側実行ファサードを通過します：**認証・ロール到達性検証 → 安全ポリシー判定 → 書き込み/高リスク操作の人手承認ゲート → 冪等キー確保 → HTTP 通信 → 機密マスク・監査記録**。
  - タスク実行履歴・イベントストリーム・承認決定・HTTP 実行記録を永続化し、イベントリプレイとエンドツーエンド監査に対応します。
- **3 つの連携インターフェース**
  1. **内蔵 Web UI**：管理者コンソール（プロジェクト管理、ロールプロファイル、承認、監査ログ、LLM・システム設定）とエンドユーザー向けチャット画面（`/:slug`）を標準搭載し、Admin / User デュアルチャネル JWT 認証に対応します。
  2. **カスタムフロントエンド向けプロトコル（`/api/chat/*`）**：統一された SSE ストリーミング、承認再開、およびサーバー側ホワイトリスト制の **UI Block**（テキスト、メトリクスカード、データテーブル、ECharts、確認パネル、フィルターフォーム、タイムライン、差分表示、制御済み A2UI）を提供し、任意 HTML やスクリプトの注入を厳禁しています。
  3. **外部エージェント連携（`/mcp`）**：Streamable HTTP JSON-RPC（`/mcp/`）と SSE 通知（`/mcp/sse`）により、`list_projects`、`get_project_capabilities`、`chat`、`get_task_run_result`、`get_session_history` の 5 ツールを公開します。
- **シングルバイナリ配信**
  - Go 1.27 バックエンドに Vue 3 フロントエンドを `go:embed` で埋め込み、ローカル WAL ストレージ（`workspace/lui-go.wal`）を採用。**バイナリ 1 つ + `workspace` ディレクトリ**だけで動作し、外部 DB やリバースプロキシは不要です。
  - LLM プラットフォーム・暗号化キー・クォータ・使用量を一元管理する `matchbox` を内蔵し、Web UI またはオプションの Fyne デスクトップ管理アプリ（`cmd/matchbox-gui`）から管理できます。

---

## アーキテクチャ概要

LUI-for-All は**構築フェーズ**と**実行フェーズ**をバージョン付きコントラクトで厳密に分離しています：

```text
[構築フェーズ — internal/build]
  OpenAPI / ソースコード ──▶ 構文アダプター + セマンティック解析 ──▶ バージョン付き RouteMap & CapabilityGraph (WAL)
                                                                                 │
                                                                                 ▼
[実行フェーズ — internal/agent + internal/execution]
  Web UI / /api/chat/* / MCP
       │
       ▼
  app.Service ──▶ Eino Agentic Loop（候補呼び出しを生成。LLM 未設定時はルール編排にフォールバック）
                       │
                       ▼
  execution.Facade（迂回不可）：
    コントラクト束縛 ─▶ 権限/ポリシー ─▶ 承認ゲート ─▶ 冪等確保 ─▶ HTTP 転送 ─▶ マスク / イベント / 監査
```

---

## クイックスタート

### 方法 1：Docker Compose で起動（推奨）

同梱の `docker-compose.yml` により、LUI-for-All 本体と動作確認用の FastAPI / Node.js サンプルバックエンドをまとめて起動できます：

```bash
docker compose up -d --build
```

起動後、`http://localhost:6689` にアクセスします：
1. 初回セットアップで管理者アカウントを作成してログインします。
2. 「設定 / LLM 管理」でモデルプラットフォームと API キーを設定します。
3. 「プロジェクト」から同梱サンプル（`http://sample-fastapi:8010` または `http://sample-node:8020`）あるいは任意の業務バックエンドを取り込み、機能検出を実行すると対話操作を開始できます。

### 方法 2：ソースからビルド・実行

動作要件：**Go 1.27+**、**Node.js 20.19+ / 22.12+**、**pnpm 10+**。

```bash
# 1. フロントエンド依存関係をインストールし、埋め込み用静的アセットをビルド（internal/webui/static へ出力）
cd frontend && pnpm install && cd ..
make assets

# 2. サーバーを起動（デフォルト :6689、データ保存先 workspace/）
make run
```

単体リリースバイナリのビルド（フロントエンド埋め込み + PGO 適用）：

```bash
make assets
make exe        # Windows 単体バイナリ: bin/lui-for-all.exe
# Linux/macOS の場合:
make build      # bin/lui-server, bin/lui-mcpverify, bin/lui-migrate
```

オプションの Fyne デスクトップ LLM 管理ツールをビルドする場合（ローカル CGO および OpenGL/グラフィックライブラリが必要）：

```bash
make gui        # bin/matchbox-gui (-tags gui)
```

> ヒント：Go バイナリを再ビルドせずにフロントエンドを差し替えたい場合は、`LUI_FRONTEND_DIST` に `index.html` を含むディレクトリを指定するか、`cd frontend && pnpm dev` でフロントエンド開発サーバーを利用できます。

---

## 主な環境変数

設定はプロセス環境変数または `workspace/.env` で指定します（環境変数が優先。`LUI_JWT_SECRET` 未設定時は初回起動時に自動生成され `workspace/.env` へ保存されます）：

| 変数名 | デフォルト値 | 説明 |
|---|---|---|
| `PORT` | `6689` | HTTP 待ち受けポート |
| `LUI_WORKSPACE_DIR` | `workspace` | `.env`・WAL・状態ファイルの保存ディレクトリ |
| `LUI_DB_PATH` | `workspace/lui.db` | WAL 保存先ディレクトリの基準パス（同階層に `lui-go.wal` を作成） |
| `LUI_JWT_SECRET` | 自動生成 | Admin / User JWT の署名シークレット |
| `LUI_MCP_API_TOKEN` | 空（無効） | MCP 認証用 Bearer トークン（未設定時は外部 MCP 呼び出しを拒否） |
| `LUI_SAFETY_DEFAULT_ACTION` | `confirm` | 書き込み操作のデフォルトポリシー動作（管理画面から動的変更可） |
| `LUI_DEMO_MODE` | `false` | デモログインモードの有効化 |
| `LLM_KEY` | — | LLM API キー暗号化用のマスターキー |
| `AGENT_MATCHBOX_HOME` | `workspace/agent_matchbox` | LLM 設定センターのデータディレクトリ（`matchbox-gui` と共有） |
| `LUI_OTLP_ENDPOINT` | 空（無効） | OpenTelemetry OTLP エクスポート先エンドポイント |
| `LUI_FRONTEND_DIST` | `frontend_dist` | 埋め込み UI を上書きする任意の外部フロントエンドディレクトリ |

テンプレート全体は [.env.example](.env.example) を参照してください。

---

## MCP 連携

`LUI_MCP_API_TOKEN` を設定すると、外部 AI クライアントから Streamable HTTP で接続できます：

- **JSON-RPC エンドポイント**：`POST http://<host>:6689/mcp/`（ヘッダー：`Authorization: Bearer <LUI_MCP_API_TOKEN>`）
- **SSE 通知チャネル**：`GET http://<host>:6689/mcp/sse`
- **公開ツール**：
  - `list_projects`：取り込み済みプロジェクト一覧を取得
  - `get_project_capabilities`：ドメイン・安全レベル・キーワードでプロジェクト機能を検索
  - `chat`：対象プロジェクトへ自然言語指示を送信（`session_id` 指定でマルチターン文脈を維持）
  - `get_task_run_result`：過去タスクの実行結果とアーティファクトを取得
  - `get_session_history`：セッションの会話履歴を取得

ローカル環境での MCP 疎通確認には `make mcp-verify` を使用できます。

---

## リポジトリ構成とドキュメント

```text
cmd/
  server/            メインサーバー CLI（serve / healthcheck / probe / routes / version）
  matchbox-gui/      オプションの Fyne デスクトップ LLM 設定ツール（-tags gui）
  mcpverify/         MCP 接続・コントラクト検証 CLI
  migrate/           旧データから WAL への移行 CLI
internal/            Go バックエンド各パッケージ（build / contract / agent / execution / app / store / httpserver / mcp / webui ...）
frontend/            Vue 3 + TypeScript + Vite フロントエンド
backend_for_test/    回帰テスト・デモ用の多言語サンプルバックエンド
legacy/python/       初期 Python 版の読み取り専用アーカイブ（メインビルド対象外）
```

- **API リファレンス（唯一の真実の情報源）**：[API_REFERENCE.md](API_REFERENCE.md)（起動後は `/docs`、`/redoc`、`/openapi.json` でも閲覧可能）
- **アーキテクチャ不変条件・AI 協業規約**：[AGENTS.md](AGENTS.md)
- **コントリビューションガイド**：[CONTRIBUTING.md](CONTRIBUTING.md)

---

## ライセンス

[Apache License 2.0](LICENSE) のもとで公開されています。
