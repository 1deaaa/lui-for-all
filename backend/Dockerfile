# syntax=docker/dockerfile:1.7

FROM node:22-alpine AS frontend-builder

WORKDIR /app/frontend
ENV PNPM_HOME=/pnpm
ENV PATH=${PNPM_HOME}:${PATH}

# 锁定 pnpm 大版本，避免 corepack 拉取最新 pnpm11 导致与 Node 不兼容
# （pnpm11 要求 Node>=22.13 且依赖 node:sqlite，Node20 会报 ERR_UNKNOWN_BUILTIN_MODULE；
# 本地已验证 pnpm@10.33.0 可用，故此处锁定同一版本）
RUN corepack enable && corepack prepare pnpm@10.33.0 --activate

# 先复制锁文件，确保依赖缓存层可复用；依赖变化时自动失效并重装
COPY frontend/package.json frontend/pnpm-lock.yaml ./
RUN --mount=type=cache,id=lui-pnpm-store,target=/pnpm/store \
    pnpm install --frozen-lockfile

# 再复制源码，源码变化仅触发 build，不触发依赖重装
COPY frontend/ ./
RUN pnpm run build


FROM python:3.13-slim AS backend-runtime

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    AGENT_MATCHBOX_HOME=/app/workspace/agent_matchbox

WORKDIR /app/backend

# requirements.txt 不变时复用 pip 缓存；变化时自动重解依赖
COPY backend/requirements.txt ./requirements.txt
RUN --mount=type=cache,id=lui-pip-cache,target=/root/.cache/pip \
    pip install -r requirements.txt

COPY backend/ ./
COPY backend_for_test /app/backend_for_test
COPY --from=frontend-builder /app/frontend/dist ./frontend_dist

RUN mkdir -p /app/workspace

# 运行时使用非 root 用户，避免 API 服务进程直接拥有容器内全部权限。
RUN groupadd --system --gid 10001 lui && \
    useradd --system --uid 10001 --gid 10001 --home-dir /app --no-create-home lui && \
    chown -R lui:lui /app/workspace
USER lui

EXPOSE 6689

CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "6689"]
