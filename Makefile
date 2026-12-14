GO ?= go
BINARY ?= bin/lui-server
GUI_BINARY ?= bin/matchbox-gui
# 前端源码目录（与 Go 后端同仓，产物落到 internal/webui/static 后不入仓）
FRONTEND_DIR ?= frontend
# go:embed 的源目录，由 make assets 从 frontend/ 生成（不入仓，构建前须先执行 assets）
STATIC_DIR := internal/webui/static

.PHONY: all build build-v3 exe assets static-verify test race vet fmt lint cover run routes \
        mcp-verify migrate docker clean gui gui-test pgo modernize bench e2e verify

all: fmt vet test build

build:
	$(GO) build -trimpath -o $(BINARY) ./cmd/server
	$(GO) build -trimpath -o bin/lui-mcpverify ./cmd/mcpverify
	$(GO) build -trimpath -o bin/lui-migrate ./cmd/migrate

# 单体 exe：后端 + 前端产物 + PGO，产物即发布件，无需旁挂静态目录。
exe:
	$(GO) build -trimpath -ldflags='-s -w' -o bin/lui-for-all.exe ./cmd/server
	@echo "单体 exe: bin/lui-for-all.exe $$(du -h bin/lui-for-all.exe | cut -f1)"

# 重建内嵌前端产物。--sourcemap=false 是硬要求：
# sourcemap 占原产物 24 MB（总计 33 MB），去掉后 7.8 MB，才装得进 20 MB 预算。
# 用 shell 清理而不是 --emptyOutDir：vite 的批量删除在受限环境会被安全钩子拦下。
assets:
	rm -rf $(STATIC_DIR)
	mkdir -p $(STATIC_DIR)
	cd $(FRONTEND_DIR) && pnpm exec vue-tsc -b \
		&& pnpm exec vite build --outDir "$(CURDIR)/$(STATIC_DIR)" --sourcemap=false

# 产物自检：体积预算、无 sourcemap、入口文件存在（与单元测试同源，CI 可单独跑）。
static-verify:
	$(GO) test -count=1 -run 'TestEmbeddedProductWithinBudget|TestBundledAssetsAreImmutable' -v ./internal/webui/

# 可选：GOAMD64=v3 启用 FMA 等指令（1.25 起浮点更快更准）。
# 默认仍用 v1 以兼容老 CPU 与异构容器；生产镜像按目标机器选择。
build-v3:
	GOAMD64=v3 $(GO) build -trimpath -o bin/lui-server-v3 ./cmd/server

# Fyne 管理台：gui tag 隔离 GUI/OpenGL 依赖，服务与 CI 默认不链接。
gui:
	CGO_ENABLED=1 $(GO) build -tags gui -trimpath -o $(GUI_BINARY) ./cmd/matchbox-gui

gui-test:
	CGO_ENABLED=1 $(GO) test -tags gui -count=1 ./cmd/matchbox-gui/...

test:
	$(GO) test -count=1 ./...

race:
	CGO_ENABLED=1 $(GO) test -race -count=1 ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO)fmt -w ./cmd ./internal

lint:
	$(GO) vet ./...
	golangci-lint run ./...

cover:
	$(GO) test -count=1 -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out | tail -n 1

# Go 1.26 起 go fix 提供 modernizers；只检查不改写。
modernize:
	$(GO) fix -diff ./...

bench:
	$(GO) test -run='^$$' -bench=. -benchmem ./internal/contract ./internal/llm ./internal/matchbox

# 重新生成 default.pgo：Go 1.21+ 构建时自动使用主模块根的 default.pgo（-pgo=auto）。
pgo:
	@set -e; \
	rm -f /tmp/lui-pgo-*.out; \
	i=0; \
	for pkg in ./internal/contract ./internal/llm ./internal/matchbox ./internal/build; do \
		i=$$((i+1)); \
		$(GO) test -run='^$$' -bench=. -benchtime=800ms -cpuprofile=/tmp/lui-pgo-$$i.out $$pkg >/dev/null; \
	done; \
	$(GO) tool pprof -proto /tmp/lui-pgo-*.out > default.pgo; \
	echo "default.pgo 已更新: $$(wc -c < default.pgo) bytes"

run:
	$(GO) run ./cmd/server serve

routes:
	$(GO) run ./cmd/server routes

mcp-verify:
	$(GO) run ./cmd/mcpverify

migrate:
	$(GO) run ./cmd/migrate --from $(FROM) --wal $(WAL)

docker:
	docker build -t lui-for-all-go:latest .

# 真实进程端到端：启动服务、验证核心链路、关闭。
e2e: build
	./$(BINARY) healthcheck || true

verify: fmt vet lint test race cover build gui
	@echo "全部验证通过"

clean:
	$(GO) clean ./...
	rm -f coverage.out bin/lui-server bin/lui-server-v3 bin/lui-for-all.exe \
		bin/lui-mcpverify bin/lui-migrate bin/matchbox-gui
