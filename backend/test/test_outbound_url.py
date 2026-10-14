import pytest

from app.services.outbound_url import UnsafeOutboundUrl, validate_outbound_url


def test_rejects_loopback_and_private_literal_targets():
    with pytest.raises(UnsafeOutboundUrl):
        validate_outbound_url("http://127.0.0.1:8080/health")
    with pytest.raises(UnsafeOutboundUrl):
        validate_outbound_url("http://169.254.169.254/latest/meta-data/")


def test_allows_public_literal_target():
    assert validate_outbound_url("https://8.8.8.8/health") == "https://8.8.8.8/health"


def test_allowlist_can_enable_explicit_internal_target(monkeypatch):
    from app.config import settings

    monkeypatch.setattr(settings, "outbound_host_allowlist", "localhost")
    assert validate_outbound_url("http://localhost:8080/health") == "http://localhost:8080/health"
