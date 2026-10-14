"""
Agentic Loop 核心节点
实现 ReAct 多轮工具调用循环：Think → Call → Observe → Think → ... → Finish
"""

import asyncio
import json
import logging
import re
import uuid
from typing import Any
from urllib.parse import quote

from langchain_core.runnables.config import RunnableConfig
from langgraph.types import interrupt

# 全局内存缓存：专门对抗 LangGraph interrupt 的恢复重跑机制，拦截重复副作用
_task_run_llm_cache = {}

from app.graph.llm_client import llm_client
from app.graph.state import GraphState
from app.llm.prompts import AGENTIC_LOOP_SYSTEM_PROMPT
from app.runtime import get_runtime_emitter
from app.services.execution_service import ExecutionService
from app.config import settings

logger = logging.getLogger(__name__)

# 最大循环轮次，防止失控
MAX_ITERATIONS = 10

# 只读安全等级
READ_ONLY_SAFETY = {"readonly_safe", "readonly_sensitive"}
# 写入安全等级（需要审批）
WRITE_SAFETY = {"soft_write", "hard_write", "critical"}

# 项目级认证缓存：{ project_id: {token, auth_mode, cookie_name} }
# 进程内持久化，同一个项目的所有会话共享，无需每轮重新登录
_project_token_cache: dict[str, dict] = {}
# 每个项目的登录锁，防止并发竞态导致重复登录
_project_login_locks: dict[str, asyncio.Lock] = {}


async def _ensure_project_token(state: GraphState) -> str | None:
    """
    确保当前项目已登录并持有有效 token。
    优先使用终端用户的 user_target_token，无用户 token 时回退到管理员凭据自动登录。
    使用每项目锁防止并发竞态导致重复登录。
    """
    project_id = state.get("project_id", "")

    # 优先使用终端用户 token
    user_target_token = state.get("user_target_token")
    if user_target_token and isinstance(user_target_token, dict):
        logger.info(f"[token_cache] project={project_id} 使用终端用户 token")
        return user_target_token.get("token")
    if project_id in _project_token_cache:
        return _project_token_cache[project_id].get("token")

    login_route_id = state.get("project_login_route_id")
    username = state.get("project_username") or ""
    password = state.get("project_password") or ""
    if not (login_route_id and username):
        logger.info(f"[token_cache] project={project_id} 未配置登录路由或用户名，跳过自动登录")
        return None

    # 获取或创建该项目的登录锁
    if project_id not in _project_login_locks:
        _project_login_locks[project_id] = asyncio.Lock()
    async with _project_login_locks[project_id]:
        # double-check：锁内再次检查，避免多个协程串行重复登录
        if project_id in _project_token_cache:
            return _project_token_cache[project_id].get("token")

        user_field = state.get("project_login_field_username") or "username"
        pass_field = state.get("project_login_field_password") or "password"

        logger.info(f"[token_cache] project={project_id} 开始自动登录 route={login_route_id} user_field={user_field}")
        result = await _execute_http(
            route_id=login_route_id,
            parameters={user_field: username, pass_field: password},
            state=state,
            bearer_token=None,
        )
        token = result.get("captured_token")
        auth_mode = result.get("captured_auth_mode", "bearer")
        cookie_name = result.get("captured_cookie_name")
        if token:
            _project_token_cache[project_id] = {
                "token": token,
                "auth_mode": auth_mode,
                "cookie_name": cookie_name,
            }
            logger.info(
                f"[token_cache] project={project_id} 登录成功 "
                f"auth_mode={auth_mode} cookie_name={cookie_name} "
                f"token={token[:8]}..."
            )
        else:
            logger.warning(
                f"[token_cache] project={project_id} 登录失败，"
                f"状态码={result.get('status_code')} "
                f"响应体={str(result.get('response_body', ''))[:200]}"
            )
        return token


def _emit(event: str, **payload: Any):
    """向 LangGraph 自定义流通道发送运行时事件"""
    get_runtime_emitter().emit(event, **payload)


def _format_parameter_hints(parameter_hints: dict[str, Any], max_items: int = 12) -> str:
    """将 parameter_hints 压缩成易读文本，注入系统提示。"""
    if not parameter_hints:
        return "无"

    items: list[str] = []
    for _, hint in list(parameter_hints.items())[:max_items]:
        if not isinstance(hint, dict):
            continue
        name = hint.get("name") or "unknown"
        location = hint.get("location") or "unknown"
        required = "必填" if hint.get("required") else "可选"
        type_hint = hint.get("type") or "str"
        items.append(f"{name}({location},{required},{type_hint})")

    if len(parameter_hints) > max_items:
        items.append(f"... 另有 {len(parameter_hints) - max_items} 个参数")

    return "，".join(items) if items else "无"


def _find_route_parameter_hints(state: GraphState, route_id: str) -> dict[str, Any]:
    """从可用能力中按 route_id 反查参数提示。"""
    route_hint_map = state.get("route_hints_by_route_id") or {}
    if isinstance(route_hint_map, dict):
        route_level_hints = route_hint_map.get(route_id)
        if isinstance(route_level_hints, dict) and route_level_hints:
            return route_level_hints

    for cap in state.get("available_capabilities", []):
        routes = cap.get("backed_by_routes") or []
        if any(isinstance(r, dict) and r.get("route_id") == route_id for r in routes):
            return cap.get("parameter_hints") or {}

    for cap in state.get("available_capabilities", []):
        if cap.get("capability_id") == route_id:
            return cap.get("parameter_hints") or {}
    return {}


def _resolve_param_hint(route_hints: dict[str, Any], key: str, method: str) -> dict[str, Any] | None:
    """根据参数名解析最匹配的提示，兼容 name@location 与同名多位置。"""
    direct = route_hints.get(key)
    if isinstance(direct, dict):
        return direct

    candidates: list[dict[str, Any]] = []
    for hint_key, hint_val in route_hints.items():
        if not isinstance(hint_val, dict):
            continue
        base_name = str(hint_val.get("name") or str(hint_key).split("@", 1)[0])
        if base_name == key:
            candidates.append(hint_val)

    if not candidates:
        return None
    if len(candidates) == 1:
        return candidates[0]

    # 同名冲突时按方法优先级选择，避免 query/body 错位导致 422。
    if method in ("POST", "PUT", "PATCH"):
        location_order = ("body", "query", "header", "cookie", "path")
    else:
        location_order = ("query", "path", "header", "cookie", "body")

    for location in location_order:
        matched = next(
            (
                item
                for item in candidates
                if str(item.get("location") or "").lower() == location
            ),
            None,
        )
        if matched is not None:
            return matched

    return candidates[0]


def _capability_safety_lookup(available_capabilities: list[dict]) -> dict[str, str]:
    """按 route_id 建立服务端安全等级表（执行层回查用，不信任 LLM 自报等级）。"""
    lookup: dict[str, str] = {}
    for cap in available_capabilities or []:
        safety = str(cap.get("safety_level") or "readonly_safe")
        for route in cap.get("backed_by_routes") or []:
            if isinstance(route, dict) and route.get("route_id"):
                lookup[str(route.get("route_id"))] = safety
    return lookup


def _resolve_effective_safety(
    available_capabilities: list[dict],
    route_id: str,
    claimed: str | None,
) -> str:
    """解析有效安全等级：服务端能力表优先，缺失时回退 LLM 自报（并记录告警）。

    防止坏提示把 hard_write 谎报为 readonly_safe 从而绕过审批门。
    """
    lookup = _capability_safety_lookup(available_capabilities)
    server_safety = lookup.get(route_id)
    if server_safety:
        if claimed and claimed != server_safety:
            logger.warning(
                "[safety] route=%s 自报 %s 与服务端 %s 不一致，已按服务端裁定",
                route_id, claimed, server_safety,
            )
        return server_safety
    return "critical"


def _build_capability_list(available_capabilities: list[dict]) -> str:
    """构建接口列表文本（含参数清单），注入 Agentic System Prompt。"""
    lines = []
    for cap in available_capabilities:
        cap_id = cap.get("capability_id", "")
        safety = cap.get("safety_level", "readonly_safe")
        name = cap.get("name") or ""
        desc = cap.get("description") or ""
        parameter_hints = cap.get("parameter_hints") or {}
        routes = cap.get("backed_by_routes", [])
        # 响应模式标记
        response_mode = cap.get("response_mode", "instant")
        mode_tag = ""
        if response_mode == "streaming":
            mode_tag = " 📡SSE流式"
        elif response_mode == "paginated":
            mode_tag = " 📄分页追加"
        # 取第一个路由作为 route_id 示例
        route_id = ""
        if routes and isinstance(routes, list):
            first = routes[0]
            if isinstance(first, dict):
                route_id = first.get("route_id", "")
        line = f"- {route_id or cap_id} | {safety}{mode_tag} | {name}：{desc}"
        line += f"\n  参数: {_format_parameter_hints(parameter_hints)}"
        lines.append(line)
    return "\n".join(lines) if lines else "（无可用接口）"


def _build_messages(state: GraphState) -> list[dict]:
    """构建本轮 LLM 消息列表"""
    login_route = state.get("project_login_route_id") or ""
    caps = [
        c for c in state.get("available_capabilities", [])
        if not login_route or not any(
            isinstance(r, dict) and r.get("route_id") == login_route
            for r in c.get("backed_by_routes", [])
        )
    ]
    system_prompt = AGENTIC_LOOP_SYSTEM_PROMPT.format(
        project_description=state.get("project_description") or "未知",
        capability_list=_build_capability_list(caps),
        response_language=state.get("response_language") or "简体中文",
    )

    messages: list[dict] = [{"role": "system", "content": system_prompt}]

    # 历史多轮对话上下文（非 Agentic 循环的外部对话历史）
    for msg in state.get("chat_history", []):
        messages.append({"role": msg["role"], "content": msg["content"]})

    # 本次任务：进入真正的流式调度
    messages.append({"role": "user", "content": state["user_message"]})

    # 后续轮：加入历史记录（AI 的决策 + 工具执行结果）
    for entry in state.get("agentic_history", []):
        role = entry.get("role", "assistant")
        content = entry.get("content", "")
        messages.append({"role": role, "content": content})

    return messages


def _parse_route(route_id: str) -> tuple[str, str]:
    """将 route_id 解析为 (method, path)"""
    parts = route_id.split(":", 1)
    if len(parts) == 2:
        return parts[0].strip().upper(), parts[1].strip()
    return "GET", route_id


def _find_registered_route(available_capabilities: list[dict], route_id: str) -> dict[str, Any] | None:
    """只从服务端能力表解析路由，拒绝 LLM 临时拼接的 route_id。"""
    for capability in available_capabilities or []:
        for route in capability.get("backed_by_routes") or []:
            if isinstance(route, dict) and str(route.get("route_id") or "") == route_id:
                return route
        if str(capability.get("capability_id") or "") == route_id:
            return next(
                (route for route in capability.get("backed_by_routes") or [] if isinstance(route, dict)),
                None,
            )
    return None


async def _execute_http(
    route_id: str,
    parameters: dict,
    state: GraphState,
    bearer_token: str | None,
    auth_mode: str = "bearer",
    cookie_name: str | None = None,
) -> dict:
    """底层 HTTP 执行，返回 {status_code, response_body, duration_ms, captured_token}"""
    from app.executor.http_executor import HTTPExecutor
    from app.services.auth_session_service import AuthSessionService

    registered_route = _find_registered_route(state.get("available_capabilities", []), route_id)
    if not registered_route:
        raise ValueError(f"路由未登记或已失效: {route_id}")

    parsed_method, parsed_path = _parse_route(route_id)
    method = str(registered_route.get("method") or parsed_method).upper()
    path = str(registered_route.get("path") or parsed_path)
    if method not in {"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}:
        raise ValueError(f"路由方法不受支持: {method}")
    route_hints = _find_route_parameter_hints(state, route_id)

    # 替换路径模板变量
    path_param_keys = re.findall(r"\{([^{}]+)\}", path)
    remaining = dict(parameters)
    for key in path_param_keys:
        if key in remaining:
            path = path.replace(f'{{{key}}}', quote(str(remaining.pop(key)), safe=""))
    parameters = remaining

    # 按参数声明位置拆分，避免将 query/header/cookie 错塞进 body 导致 422
    query_params: dict[str, Any] = {}
    body_params: dict[str, Any] = {}
    header_params: dict[str, str] = {}
    cookie_params: dict[str, str] = {}

    for key, value in parameters.items():
        key_str = str(key)
        hint = _resolve_param_hint(route_hints, key_str, method)
        location = str((hint or {}).get("location", "")).lower()
        if location == "query":
            query_params[key_str] = value
        elif location == "header":
            header_params[key_str] = str(value)
        elif location == "cookie":
            cookie_params[key_str] = str(value)
        elif location == "body":
            body_params[key_str] = value
        elif location == "path":
            placeholder = f"{{{key_str}}}"
            if placeholder in path:
                path = path.replace(placeholder, quote(str(value), safe=""))
            else:
                query_params[key_str] = value
        else:
            if method in ("POST", "PUT", "PATCH"):
                body_params[key_str] = value
            else:
                query_params[key_str] = value

    base_url = state.get("project_base_url", "http://localhost:6689").rstrip("/")
    auth = AuthSessionService()
    if bearer_token:
        auth._token = bearer_token
        auth._auth_mode = auth_mode
        auth._cookie_name = cookie_name
    headers = auth.build_headers({"Content-Type": "application/json"})

    if header_params:
        headers.update(header_params)

    if cookie_params:
        cookie_str = "; ".join(f"{k}={v}" for k, v in cookie_params.items())
        if headers.get("Cookie"):
            headers["Cookie"] = f"{headers['Cookie']}; {cookie_str}"
        else:
            headers["Cookie"] = cookie_str

    executor = HTTPExecutor(base_url=base_url, trace_id=state.get("trace_id"))
    norm_path = path if path.startswith("/") else f"/{path}"
    full_url = f"{base_url}{norm_path}"

    logger.info(
        f"[http] {method} {full_url} | "
        f"has_token={bool(bearer_token)} | "
        f"query={list(query_params.keys()) if query_params else []} | "
        f"body={list(body_params.keys()) if body_params else []} | "
        f"header={list(header_params.keys()) if header_params else []} | "
        f"cookie={list(cookie_params.keys()) if cookie_params else []}"
    )

    # 只读敏感接口默认脱敏（服务端裁定，不信任 LLM 自报）
    effective_safety = _resolve_effective_safety(
        state.get("available_capabilities", []), route_id, None,
    )
    status_code, response_body, duration_ms = await executor.execute(
        method=method,
        path=norm_path,
        headers=headers,
        params=query_params or None,
        body=body_params if method in ("POST", "PUT", "PATCH") else None,
        redact_response=(effective_safety == "readonly_sensitive"),
    )

    # 先尝试从响应体捕获 token（Bearer 模式）
    auth.capture_token(response_body)
    # 再尝试从响应 cookies 捕获（Cookie/Session 模式）
    auth.capture_from_cookies(executor.last_response_cookies)

    logger.info(
        f"[http] {method} {full_url} → {status_code} ({duration_ms}ms) | "
        f"resp_cookies={list(executor.last_response_cookies.keys())} | "
        f"captured_token={bool(auth.token)} | auth_mode={auth.auth_mode}"
    )
    if status_code == 401:
        logger.warning(
            f"[http] 401 详情 | url={full_url} | "
            f"sent_token={bearer_token[:8] + '...' if bearer_token else 'None'} | "
            f"resp_body={str(response_body)[:200]} | "
            f"resp_cookies={executor.last_response_cookies} | "
            f"resp_headers_auth={executor.last_response_headers.get('www-authenticate', 'N/A')}"
        )

    return {
        "status_code": status_code,
        "response_body": response_body,
        "duration_ms": duration_ms,
        "captured_token": auth.token,
        "captured_auth_mode": auth.auth_mode,
        "captured_cookie_name": auth.cookie_name,
        "url": full_url,
        "method": method,
        "parameters": {
            "query": query_params,
            "body": body_params,
            "header": header_params,
            "cookie": cookie_params,
        },
    }


async def _execute_read_call(
    call: dict,
    state: GraphState,
    current_token: str | None = None,
) -> dict:
    """执行一个接口调用，自动处理项目级 token 缓存，返回结果摘要"""
    route_id = call.get("route_id", "")
    parameters = call.get("parameters", {})
    call_id = call.get("call_id", str(uuid.uuid4()))
    step_id = str(uuid.uuid4())

    # 终端用户可达路由检查（Fail-Closed：用户上下文无可达集时拒绝执行）
    accessible_ids = state.get("user_accessible_route_ids") or []
    is_user_mode = bool(state.get("user_role_profile_id"))
    if is_user_mode and route_id not in accessible_ids:
        logger.warning(f"[access-control] 用户无权访问路由 {route_id}，已拒绝执行")
        _emit(
            "tool_started",
            tool_name="http_request",
            title=f"调用 {route_id}",
            detail="权限不足",
            step_id=step_id,
            route_id=route_id,
        )
        _emit(
            "tool_completed",
            tool_name="http_request",
            title=f"✗ {route_id} → 权限不足",
            detail=f"当前角色无权访问该接口",
            step_id=step_id,
            route_id=route_id,
            status_code=403,
        )
        return {
            "call_id": call_id,
            "route_id": route_id,
            "status": "forbidden",
            "status_code": 403,
            "result": f"权限不足：当前角色无权访问 {route_id}",
            "duration_ms": 0,
        }

    _emit(
        "tool_started",
        tool_name="http_request",
        title=f"调用 {route_id}",
        detail=call.get("reasoning", ""),
        step_id=step_id,
        route_id=route_id,
    )

    # 服务端可达复核：执行前再次确认路由仍在用户可达集内（防 state 被篡改）
    # 注意：此处的 accessible_ids 来自服务端 _load_accessible_routes，不信任 LLM。
    # 从缓存取完整 auth 信息（token + mode + cookie_name）
    # 终端用户优先使用 user_target_token，避免使用管理员 token
    project_id = state.get("project_id", "")
    user_target_token = state.get("user_target_token")
    if user_target_token and isinstance(user_target_token, dict):
        token = current_token or user_target_token.get("token")
        auth_mode = user_target_token.get("auth_mode", "bearer")
        cookie_name = user_target_token.get("cookie_name")
    else:
        cached = _project_token_cache.get(project_id, {})
        token = current_token or cached.get("token")
        auth_mode = cached.get("auth_mode", "bearer")
        cookie_name = cached.get("cookie_name")

    # 无缓存时自动登录
    if not token:
        token = await _ensure_project_token(state)
        cached = _project_token_cache.get(project_id, {})
        auth_mode = cached.get("auth_mode", "bearer")
        cookie_name = cached.get("cookie_name")

    try:
        result = await _execute_http(
            route_id, parameters, state,
            bearer_token=token, auth_mode=auth_mode, cookie_name=cookie_name,
        )
        status_code = result["status_code"]
        response_body = result["response_body"]
        duration_ms = result["duration_ms"]

        # 若收到 401，清除缓存并重新登录后重试一次
        if status_code == 401:
            logger.warning(f"[exec] 401 收到，清除缓存重试 project={project_id}")
            _project_token_cache.pop(project_id, None)
            new_token = await _ensure_project_token(state)
            new_cached = _project_token_cache.get(project_id, {})
            if new_token and new_token != token:
                result = await _execute_http(
                    route_id, parameters, state,
                    bearer_token=new_token,
                    auth_mode=new_cached.get("auth_mode", "bearer"),
                    cookie_name=new_cached.get("cookie_name"),
                )
                status_code = result["status_code"]
                response_body = result["response_body"]
                duration_ms = result["duration_ms"]
                token = new_token

        # 若本次响应捕获到新 token，更新缓存（含 auth_mode 和 cookie_name）
        if result.get("captured_token") and result["captured_token"] != token:
            if project_id:
                _project_token_cache[project_id] = {
                    "token": result["captured_token"],
                    "auth_mode": result.get("captured_auth_mode", "bearer"),
                    "cookie_name": result.get("captured_cookie_name"),
                }

        _emit(
            "tool_completed",
            tool_name="http_request",
            title=f"✓ {route_id} → HTTP {status_code}",
            detail=f"耗时 {duration_ms}ms",
            step_id=step_id,
            route_id=route_id,
            status_code=status_code,
        )

        body_str = json.dumps(response_body, ensure_ascii=False)
        if len(body_str) > 32000:
            body_str = body_str[:32000] + "... [数据过长，已被系统从 32K 处截断]"

        return {
            "call_id": call_id,
            "route_id": route_id,
            "status": "success",
            "status_code": status_code,
            "result": body_str,
            "captured_token": result.get("captured_token"),
            "artifact": {
                "artifact_id": str(uuid.uuid4()),
                "step_id": step_id,
                "route_id": route_id,
                "method": result["method"],
                "url": result["url"],
                "request_body": result["parameters"],
                "status_code": status_code,
                "response_body": response_body if isinstance(response_body, dict) else {"text": str(response_body)},
                "duration_ms": duration_ms,
                "redacted": False,
                "error": None,
            }
        }

    except Exception as exc:
        _emit(
            "tool_completed",
            tool_name="http_request",
            title=f"✗ {route_id} 调用失败",
            detail=str(exc),
            step_id=step_id,
            route_id=route_id,
            status_code=0,
        )
        return {
            "call_id": call_id,
            "route_id": route_id,
            "status": "error",
            "status_code": 0,
            "result": f"调用失败: {exc}",
        }


def _find_response_mode(state: GraphState, route_id: str) -> str:
    """从 available_capabilities 中查找指定 route_id 的 response_mode"""
    for cap in state.get("available_capabilities", []):
        routes = cap.get("backed_by_routes") or []
        if any(isinstance(r, dict) and r.get("route_id") == route_id for r in routes):
            return cap.get("response_mode", "instant")
        if cap.get("capability_id") == route_id:
            return cap.get("response_mode", "instant")
    return "instant"


async def _execute_stream_call(
    call: dict,
    state: GraphState,
    current_token: str | None = None,
) -> dict:
    """执行流式采集调用，返回采集结果摘要"""
    from app.executor.stream_collector import StreamHTTPCollector

    route_id = call.get("route_id", "")
    parameters = call.get("parameters", {})
    call_id = call.get("call_id", str(uuid.uuid4()))
    strategy = call.get("collect_strategy", {"mode": "time_window", "duration_seconds": 10})
    step_id = str(uuid.uuid4())

    # 终端用户可达路由检查
    accessible_ids = state.get("user_accessible_route_ids") or []
    if accessible_ids and route_id not in accessible_ids:
        _emit("tool_started", tool_name="stream_collect", title=f"采集 {route_id}", detail="权限不足", step_id=step_id, route_id=route_id)
        _emit("tool_completed", tool_name="stream_collect", title=f"✗ {route_id} → 权限不足", detail="当前角色无权访问该接口", step_id=step_id, route_id=route_id, status_code=403)
        return {
            "call_id": call_id,
            "route_id": route_id,
            "status": "forbidden",
            "status_code": 403,
            "result": f"权限不足：当前角色无权访问 {route_id}",
            "duration_ms": 0,
        }

    _emit("tool_started", tool_name="stream_collect", title=f"采集 {route_id}", detail=call.get("reasoning", ""), step_id=step_id, route_id=route_id)

    # 构建认证信息（复用 _execute_read_call 的逻辑）
    project_id = state.get("project_id", "")
    user_target_token = state.get("user_target_token")
    if user_target_token and isinstance(user_target_token, dict):
        token = current_token or user_target_token.get("token")
        auth_mode = user_target_token.get("auth_mode", "bearer")
        cookie_name = user_target_token.get("cookie_name")
    else:
        cached = _project_token_cache.get(project_id, {})
        token = current_token or cached.get("token")
        auth_mode = cached.get("auth_mode", "bearer")
        cookie_name = cached.get("cookie_name")

    if not token:
        token = await _ensure_project_token(state)
        cached = _project_token_cache.get(project_id, {})
        auth_mode = cached.get("auth_mode", "bearer")
        cookie_name = cached.get("cookie_name")

    # 构建 URL 和 headers
    registered_route = _find_registered_route(state.get("available_capabilities", []), route_id)
    if not registered_route:
        raise ValueError(f"路由未登记或已失效: {route_id}")
    parsed_method, parsed_path = _parse_route(route_id)
    method = str(registered_route.get("method") or parsed_method).upper()
    path = str(registered_route.get("path") or parsed_path)
    route_hints = _find_route_parameter_hints(state, route_id)

    # 替换路径模板变量
    path_param_keys = re.findall(r"\{([^{}]+)\}", path)
    remaining = dict(parameters)
    for key in path_param_keys:
        if key in remaining:
            path = path.replace(f'{{{key}}}', quote(str(remaining.pop(key)), safe=""))
    parameters = remaining

    # 按参数位置拆分（仅 query 用于 SSE，query+body 用于分页）
    query_params: dict[str, Any] = {}
    for key, value in parameters.items():
        key_str = str(key)
        hint = _resolve_param_hint(route_hints, key_str, method)
        location = str((hint or {}).get("location", "")).lower()
        if location in ("query", "path", ""):
            query_params[key_str] = value

    base_url = state.get("project_base_url", "http://localhost:6689").rstrip("/")
    norm_path = path if path.startswith("/") else f"/{path}"
    full_url = f"{base_url}{norm_path}"

    from app.services.auth_session_service import AuthSessionService
    auth = AuthSessionService()
    if token:
        auth._token = token
        auth._auth_mode = auth_mode
        auth._cookie_name = cookie_name
    headers = auth.build_headers({"Content-Type": "application/json"})

    # 根据 response_mode 选择采集方式
    response_mode = _find_response_mode(state, route_id)
    collector = StreamHTTPCollector()

    try:
        if response_mode == "streaming":
            collect_result = await collector.collect_sse(
                url=full_url, headers=headers, strategy=strategy, params=query_params or None,
            )
        elif response_mode == "paginated":
            collect_result = await collector.collect_paginated(
                url=full_url, headers=headers, strategy=strategy, params=query_params or None,
            )
        else:
            # instant 模式不应走到这里，降级为普通 call
            logger.warning(f"[stream_call] route {route_id} 的 response_mode=instant，降级为普通 HTTP 调用")
            return await _execute_read_call(call, state, current_token=token)

        _emit(
            "tool_completed",
            tool_name="stream_collect",
            title=f"✓ {route_id} → 采集完成",
            detail=f"采集到 {collect_result.events_count} 个事件，耗时 {collect_result.duration_ms}ms，采样率 {collect_result.sample_ratio}",
            step_id=step_id,
            route_id=route_id,
            status_code=200,
        )

        # 构建结果文本
        result_text = (
            f"【流式采集结果】状态: {collect_result.status} | "
            f"事件数: {collect_result.events_count} | "
            f"耗时: {collect_result.duration_ms}ms | "
            f"采样率: {collect_result.sample_ratio}\n"
            f"【汇总统计】{json.dumps(collect_result.summary, ensure_ascii=False)}\n"
            f"【事件数据】\n{json.dumps(collect_result.events, ensure_ascii=False)}"
        )
        if len(result_text) > 32000:
            result_text = result_text[:32000] + "... [数据过长，已被系统截断]"

        return {
            "call_id": call_id,
            "route_id": route_id,
            "status": "success",
            "status_code": 200,
            "result": result_text,
            "duration_ms": collect_result.duration_ms,
            "captured_token": None,
            "artifact": {
                "artifact_id": str(uuid.uuid4()),
                "step_id": step_id,
                "route_id": route_id,
                "method": method,
                "url": full_url,
                "request_body": {"strategy": strategy, "params": query_params},
                "status_code": 200,
                "response_body": {
                    "collect_status": collect_result.status,
                    "events_count": collect_result.events_count,
                    "duration_ms": collect_result.duration_ms,
                    "sample_ratio": collect_result.sample_ratio,
                    "summary": collect_result.summary,
                    "events": collect_result.events,
                },
                "duration_ms": collect_result.duration_ms,
                "redacted": False,
                "error": None,
            },
        }

    except Exception as exc:
        _emit(
            "tool_completed",
            tool_name="stream_collect",
            title=f"✗ {route_id} 采集失败",
            detail=str(exc),
            step_id=step_id,
            route_id=route_id,
            status_code=0,
        )
        return {
            "call_id": call_id,
            "route_id": route_id,
            "status": "error",
            "status_code": 0,
            "result": f"流式采集失败: {exc}",
        }


async def agentic_loop_node(state: GraphState, config: RunnableConfig) -> dict[str, Any]:
    """
    Agentic Loop 核心节点（ReAct 模式）
    每次调用：
    1. 构建上下文（历史 + 系统提示 + 可用接口）
    2. 流式调用 LLM，解析决策 JSON
    3. action=call → 执行只读，排队写入（等审批）
    4. action=finish → 流式输出最终报告，结束循环
    """
    iterations = state.get("agentic_iterations", 0) + 1
    logger.debug(f"[agentic_loop] 第 {iterations} 轮开始")

    # 超限保护
    if iterations > MAX_ITERATIONS:
        logger.warning(f"[agentic_loop] 超过最大轮次 {MAX_ITERATIONS}，强制结束")
        return {
            "agentic_done": True,
            "agentic_iterations": iterations,
            "summary_text": f"执行超过最大轮次 {MAX_ITERATIONS} 轮，已强制终止。",
        }

    task_run_id = config.get("configurable", {}).get("thread_id", "")
    cache_key = f"{task_run_id}_{iterations}"

    if cache_key in _task_run_llm_cache:
        logger.info(f"[agentic_loop] 命中打断恢复缓存，跳过 LLM 重复调用: {cache_key}")
        cached = _task_run_llm_cache[cache_key]
        decision = cached.get("decision", {})
        full_text = cached.get("full_text", "")
        think_text = cached.get("think_text", "")
    else:
        # ── 正常情况执行 LLM 推理计算 ──
        # 发射轮次通知 (由于使用了防重放缓存，重跑节点时不会重复发送通知)
        _emit("agentic_iteration", iteration=iterations)
        _emit("task_progress", node_name="agentic_loop", progress=min(0.85, 0.1 + iterations * 0.12), message=f"第 {iterations} 轮推理中")

        # 构建消息
        messages = _build_messages(state)

        # 流式调用 LLM
        full_text = ""

        try:
            async for chunk_type, token in llm_client.stream_chat_completion(
                messages=messages,
                temperature=0.3,
            ):
                if chunk_type == "reasoning":
                    _emit("thought_emitted", token=token)
                else:
                    full_text += token

        except Exception as exc:
            logger.error(f"[agentic_loop] LLM 调用失败: {exc}", exc_info=True)
            return {
                "agentic_done": True,
                "agentic_iterations": iterations,
                "error": f"AI 决策失败: {exc}",
            }

        # 解析 JSON 决策
        try:
            import json_repair
            # 提取 JSON，LLM 可能包在 ```json ``` 内
            text_clean = full_text.strip()
            if text_clean.startswith("```"):
                text_clean = text_clean.split("```", 2)[1]
                if text_clean.startswith("json"):
                    text_clean = text_clean[4:]
                text_clean = text_clean.rsplit("```", 1)[0].strip()

            decision = json_repair.loads(text_clean)
            # 如果 text_clean 没提取好，json_repair 甚至能直接解析原始带有 markdown 的文本
            if not isinstance(decision, dict):
                decision = json_repair.loads(full_text)
                
            if not isinstance(decision, dict):
                raise ValueError("解析结果不是 JSON 对象")
                
        except Exception as exc:
            logger.error(f"[agentic_loop] JSON 解析失败: {exc}\n原文: {full_text[:500]}")
            return {
                "agentic_done": True,
                "agentic_iterations": iterations,
                "error": f"AI 输出格式错误，无法解析决策 JSON: {exc}",
            }

    is_first_run_of_this_iteration = cache_key not in _task_run_llm_cache

    if is_first_run_of_this_iteration:
        # 新产生的有效决策，写入防重放缓存
        _task_run_llm_cache[cache_key] = {
            "decision": decision,
            "full_text": full_text,
            "think_text": decision.get("think", ""),
        }
        
    action = decision.get("action", "finish")
    think_text = decision.get("think", "")

    # 首次执行时，发射本轮推理思考到前端
    if is_first_run_of_this_iteration and think_text:
        _emit("thought_emitted", token=f"\n**[第{iterations}轮]** {think_text}\n")

    # 追加 AI 本轮决策到历史
    history_entry_ai: dict[str, Any] = {
        "role": "assistant",
        "content": full_text,
        "think": think_text,
    }
    new_history: list[dict[str, Any]] = [history_entry_ai]
    new_artifacts: list[Any] = []

    existing_history: list[dict[str, Any]] = state.get("agentic_history") or []

    if action == "finish":
        # 完结此轮和缓存
        _task_run_llm_cache.pop(cache_key, None)
        logger.info(f"[agentic_loop] 正常完成任务。")
        final_answer = str(decision.get("final_answer") or "").strip()

        # finish 阶段不进行本地伪流式发射，避免将一次性内容模拟为实时输出。
        if final_answer:
            return {
                "agentic_done": True,
                "agentic_iterations": iterations,
                "agentic_history": existing_history + new_history,
                "execution_artifacts": new_artifacts,
                "final_answer_draft": final_answer,
            }

        logger.error("[agentic_loop] action=finish 缺少 final_answer，视为协议错误")
        return {
            "agentic_done": True,
            "agentic_iterations": iterations,
            "agentic_history": existing_history + new_history,
            "execution_artifacts": new_artifacts,
            "error": "AI 输出格式错误：finish 缺少 final_answer",
        }

    elif action == "call":
        calls: list[dict] = decision.get("calls", [])
        if not calls:
            logger.warning("[agentic_loop] action=call 但 calls 为空，视为 finish")
            return {
                "agentic_done": True,
                "agentic_iterations": iterations,
                "agentic_history": existing_history + new_history,
                "execution_artifacts": new_artifacts,
            }

        # 分流：只读立即执行，写入排队审批（以服务端能力表回查为准）
        available_caps = state.get("available_capabilities", [])
        rejected_calls = [
            c for c in calls
            if not _find_registered_route(available_caps, str(c.get("route_id") or ""))
        ]
        for rejected in rejected_calls:
            logger.warning("[route-guard] 拒绝未登记路由: %s", rejected.get("route_id"))

        calls = [
            c for c in calls
            if _find_registered_route(available_caps, str(c.get("route_id") or ""))
        ]
        read_calls = [
            c for c in calls
            if _resolve_effective_safety(
                available_caps, c.get("route_id", ""), c.get("safety_level"),
            ) in READ_ONLY_SAFETY
        ]
        write_calls = [
            c for c in calls
            if _resolve_effective_safety(
                available_caps, c.get("route_id", ""), c.get("safety_level"),
            ) in WRITE_SAFETY
        ]

        # 执行所有只读调用（token 由 _ensure_project_token 自动管理）
        tool_results_summary: list[str] = []
        for call in read_calls:
            result = await _execute_read_call(call, state)
            tool_results_summary.append(
                f'call_id={result["call_id"]} route={result["route_id"]} status={result["status_code"]}\n结果: {result["result"]}'
            )
            # 收集执行产物
            if result.get("artifact"):
                from app.schemas.task import ExecutionArtifact
                try:
                    artifact = ExecutionArtifact(**result["artifact"])
                    new_artifacts.append(artifact)
                except Exception as e:
                    logger.error(f"[agentic_loop] Failed to parse ExecutionArtifact: {e}", exc_info=True)

        # 处理写入调用——批量审批（带自动放行缓存）
        approved_write_results: list[str] = []

        # 准备自动放行缓存
        approved_cache = state.get("approved_writes_cache") or []
        new_approved_cache = list(approved_cache)

        if write_calls:
            items_to_approve = []

            for wc in write_calls:
                rid = wc.get("route_id", "")
                params = wc.get("parameters", {})
                m, p = _parse_route(rid)

                # 终端用户可达路由检查：不可达路由直接拒绝
                accessible_ids = state.get("user_accessible_route_ids") or []
                if accessible_ids and rid not in accessible_ids:
                    logger.warning(f"[access-control] write call 用户无权访问路由 {rid}，跳过")
                    approved_write_results.append(f'route={rid} → 权限不足：当前角色无权访问该接口')
                    continue

                # 生成指纹：route + params
                params_str = json.dumps(params, sort_keys=True)
                fingerprint = f"{rid}|{params_str}"

                # 1. 检查缓存是否已批准
                if fingerprint in approved_cache:
                    logger.info(f"[agentic_loop] 自动放行已批准过的请求: {fingerprint}")
                    write_result = await _execute_read_call(wc, state)
                    approved_write_results.append(
                        f'write_id=cached route={rid} status={write_result["status_code"]}\n(自动放行) 结果: {write_result["result"]}'
                    )
                    if write_result.get("artifact"):
                        from app.schemas.task import ExecutionArtifact
                        try:
                            artifact = ExecutionArtifact(**write_result["artifact"])
                            new_artifacts.append(artifact)
                        except Exception as e:
                            logger.error(f"[agentic_loop] Failed to parse ExecutionArtifact for cached write: {e}", exc_info=True)
                    continue

                import hashlib
                # 使用确定性的哈希值作为 write_id，防止 langgraph 恢复重新执行节点时 ID 变化
                deterministic_id = hashlib.md5(fingerprint.encode("utf-8")).hexdigest()
                
                # 2. 加入待审批列表
                items_to_approve.append({
                    "write_id": deterministic_id,
                    "fingerprint": fingerprint,
                    "route_id": rid,
                    "method": m,
                    "path": p,
                    "parameters": params,
                    "reasoning": wc.get("reasoning", ""),
                    "safety_level": _resolve_effective_safety(
                        state.get("available_capabilities", []),
                        rid, wc.get("safety_level"),
                    ),
                    "_wc": wc  # 暂存原始调用对象
                })

            if items_to_approve:
                import hashlib
                # batch_id 也必须是确定性的，以包含的所有 write_id 为基础计算签名的哈希
                all_ids = sorted([item["write_id"] for item in items_to_approve])
                batch_id = hashlib.md5("".join(all_ids).encode("utf-8")).hexdigest()
                
                serializable_items = [{k: v for k, v in it.items() if k not in ("_wc", "fingerprint")} for it in items_to_approve]

                if settings.safety_default_action == "allow":
                    logger.info("[agentic_loop] 命中安全配置 allow，跳过审批自动放行所有请求")
                    _emit("task_progress", node_name="agentic_loop", progress=min(0.85, 0.1 + iterations * 0.12), message="已开启全局默认允许，自动放行所有操作")
                    approved_ids = set(all_ids)
                else:
                    # 只有在这是该批次“第一次”被评估时，才向前端发射审批请求事件
                    # (langgraph 恢复重跑该节点时，无需重复发送事件)
                    _emit("write_approval_required", batch_id=batch_id, items=serializable_items)
    
                    # interrupt：暂停图执行，等待一次性批量审批
                    approval_response = interrupt({
                        "type": "batch_write_approval",
                        "batch_id": batch_id,
                        "items": serializable_items
                    })
    
                    approved_ids = set(approval_response.get("approved_ids", []))

                # 逐个执行被批准的项
                for item in items_to_approve:
                    wid = item["write_id"]
                    rid = item["route_id"]
                    wc = item["_wc"]

                    if wid in approved_ids:
                        # 加入缓存，防止本轮之后 AI 重试时重复弹出
                        if item["fingerprint"] not in new_approved_cache:
                            new_approved_cache.append(item["fingerprint"])

                        write_result = await _execute_read_call(wc, state)
                        approved_write_results.append(
                            f'write_id={wid} route={rid} status={write_result["status_code"]}\n结果: {write_result["result"]}'
                        )
                        if write_result.get("artifact"):
                            from app.schemas.task import ExecutionArtifact
                            try:
                                artifact = ExecutionArtifact(**write_result["artifact"])
                                new_artifacts.append(artifact)
                            except Exception as e:
                                logger.error(f"[agentic_loop] Failed to parse ExecutionArtifact for write: {e}", exc_info=True)
                    else:
                        approved_write_results.append(f'write_id={wid} route={rid} → 用户已拒绝')

        # 将本轮工具结果追加为 observation 消息
        rejected_summaries = [
            f'route={item.get("route_id", "")} → 路由未登记或已失效，已拒绝执行'
            for item in rejected_calls
        ]
        all_results = tool_results_summary + approved_write_results + rejected_summaries
        if all_results:
            observation_content = "【工具执行结果】\n" + "\n\n".join(all_results)
            new_history.append({
                "role": "user",
                "content": observation_content,
            })

        # 本轮结束，清理缓存
        _task_run_llm_cache.pop(cache_key, None)

        return {
            "agentic_done": False,
            "agentic_iterations": iterations,
            "agentic_history": existing_history + new_history,
            "execution_artifacts": new_artifacts,
            "approved_writes_cache": new_approved_cache[-20:]
        }

    elif action == "stream_call":
        # 流式采集调用：SSE / 分页追加
        call = decision.get("call", {})
        if not call:
            logger.warning("[agentic_loop] action=stream_call 但 call 为空，视为 finish")
            return {
                "agentic_done": True,
                "agentic_iterations": iterations,
                "agentic_history": existing_history + new_history,
                "execution_artifacts": new_artifacts,
            }

        # 安全等级分流（与 call 分支一致，以服务端能力表回查为准）
        if not _find_registered_route(state.get("available_capabilities", []), str(call.get("route_id") or "")):
            route_id = str(call.get("route_id") or "")
            logger.warning("[route-guard] 拒绝未登记流式路由: %s", route_id)
            new_history.append({
                "role": "user",
                "content": f"【工具执行结果】\nroute={route_id} → 路由未登记或已失效，已拒绝执行",
            })
            _task_run_llm_cache.pop(cache_key, None)
            return {
                "agentic_done": False,
                "agentic_iterations": iterations,
                "agentic_history": existing_history + new_history,
                "execution_artifacts": new_artifacts,
            }

        safety_level = _resolve_effective_safety(
            state.get("available_capabilities", []),
            call.get("route_id", ""),
            call.get("safety_level"),
        )
        if safety_level in WRITE_SAFETY:
            # 写入类接口不支持 stream_call，降级提示
            stream_result_summary = f'stream_call 不支持写入操作（safety_level={safety_level}），请改用 action=call'
            new_history.append({
                "role": "user",
                "content": f"【工具执行结果】\n{stream_result_summary}",
            })
            _task_run_llm_cache.pop(cache_key, None)
            return {
                "agentic_done": False,
                "agentic_iterations": iterations,
                "agentic_history": existing_history + new_history,
                "execution_artifacts": new_artifacts,
            }

        # 执行流式采集
        result = await _execute_stream_call(call, state)
        tool_results_summary = [
            f'call_id={result["call_id"]} route={result["route_id"]} status={result.get("status_code", "N/A")}\n结果: {result["result"]}'
        ]

        # 收集执行产物
        if result.get("artifact"):
            from app.schemas.task import ExecutionArtifact
            try:
                artifact = ExecutionArtifact(**result["artifact"])
                new_artifacts.append(artifact)
            except Exception as e:
                logger.error(f"[agentic_loop] Failed to parse ExecutionArtifact for stream_call: {e}", exc_info=True)

        # 将本轮工具结果追加为 observation 消息
        observation_content = "【工具执行结果】\n" + "\n\n".join(tool_results_summary)
        new_history.append({
            "role": "user",
            "content": observation_content,
        })

        # 本轮结束，清理缓存
        _task_run_llm_cache.pop(cache_key, None)

        return {
            "agentic_done": False,
            "agentic_iterations": iterations,
            "agentic_history": existing_history + new_history,
            "execution_artifacts": new_artifacts,
        }

    else:
        # 未知 action，强制结束
        logger.warning(f"[agentic_loop] 未知 action: {action}，强制结束")
        return {
            "agentic_done": True,
            "agentic_iterations": iterations,
            "agentic_history": existing_history + new_history,
            "summary_text": f"AI 输出了未知指令 action={action}，任务中止。",
        }
