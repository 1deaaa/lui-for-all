"""出站 URL 校验，阻止 SSRF 和危险重定向。"""

import ipaddress
import socket
from urllib.parse import urlparse

from app.config import settings


class UnsafeOutboundUrl(ValueError):
    """目标 URL 不符合出站安全策略。"""


def _allowlisted(host: str) -> bool:
    configured = {
        item.strip().lower().rstrip(".")
        for item in str(settings.outbound_host_allowlist or "").split(",")
        if item.strip()
    }
    return host.lower().rstrip(".") in configured


def validate_outbound_url(url: str) -> str:
    """校验并返回原 URL；默认拒绝解析到内网或特殊地址的主机。"""
    parsed = urlparse(str(url).strip())
    if parsed.scheme not in {"http", "https"}:
        raise UnsafeOutboundUrl("仅允许 http 或 https 出站请求")
    if parsed.username or parsed.password:
        raise UnsafeOutboundUrl("出站 URL 不允许携带用户名或密码")
    host = parsed.hostname
    if not host:
        raise UnsafeOutboundUrl("出站 URL 缺少主机名")
    host = host.rstrip(".").lower()
    if _allowlisted(host):
        return str(url)

    try:
        literal = ipaddress.ip_address(host)
        addresses = {literal}
    except ValueError:
        try:
            addresses = {
                ipaddress.ip_address(item[4][0])
                for item in socket.getaddrinfo(host, parsed.port or (443 if parsed.scheme == "https" else 80), type=socket.SOCK_STREAM)
            }
        except (OSError, ValueError):
            raise UnsafeOutboundUrl("无法安全解析出站目标主机")

    for address in addresses:
        if (
            address.is_private
            or address.is_loopback
            or address.is_link_local
            or address.is_reserved
            or address.is_unspecified
            or address.is_multicast
        ):
            raise UnsafeOutboundUrl("出站目标解析到受限制的内部或特殊地址")
    return str(url)
