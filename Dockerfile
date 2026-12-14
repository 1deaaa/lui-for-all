# syntax=docker/dockerfile:1.7
# 构建上下文为仓库根目录（Go 主线）：
#   docker build .
#
# GUI（cmd/matchbox-gui）带 //go:build gui 标签，默认不参与本镜像构建，
# 因此无需 X11/OpenGL 开发库；GUI 二进制由 `make gui` 在本机单独产出。
FROM golang:1.27-alpine AS builder

WORKDIR /src
ENV GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=linux
# 可选：按目标机器选择 GOAMD64=v3（启用 FMA 等指令，1.25 起浮点更快）。
ARG GOAMD64=v1
ENV GOAMD64=${GOAMD64}

COPY go.mod go.sum ./
RUN go mod download
# default.pgo 让 go build 的 -pgo=auto 自动应用 profile-guided optimization。
COPY default.pgo ./
COPY cmd/ ./cmd/
# internal/webui/static 是 go:embed 的源目录，缺失会直接构建失败（而非产出无界面二进制）。
COPY internal/ ./internal/
RUN go build -trimpath -ldflags='-s -w' -o /out/lui-server ./cmd/server \
 && go build -trimpath -ldflags='-s -w' -o /out/lui-mcpverify ./cmd/mcpverify \
 && go build -trimpath -ldflags='-s -w' -o /out/lui-migrate ./cmd/migrate

FROM alpine:3.21 AS runtime
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -u 10001 lui
WORKDIR /app
COPY --from=builder /out/ /app/
# 前端产物已由 internal/webui 通过 go:embed 编入二进制，镜像内无需静态目录。
# /app/frontend_dist 仅作为可选的覆盖位：挂载含 index.html 的目录即可替换 UI。
RUN mkdir -p /app/workspace && chown -R lui:lui /app
USER 10001
# 不设置 GOMAXPROCS：Go 1.25 起的容器感知 + 动态更新会读取 cgroup CPU 限额。
ENV LUI_WORKSPACE_DIR=/app/workspace \
    PORT=6689 \
    AGENT_MATCHBOX_HOME=/app/workspace/agent_matchbox
EXPOSE 6689
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=15s --timeout=5s --retries=5 --start-period=20s \
    CMD ["/app/lui-server", "healthcheck"]
ENTRYPOINT ["/app/lui-server"]
CMD ["serve"]
