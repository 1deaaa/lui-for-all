from types import SimpleNamespace

import pytest

from app.api import auth


def test_auth_rate_limit_rejects_excessive_attempts(monkeypatch):
    auth._auth_attempts.clear()
    monkeypatch.setattr(auth, "_AUTH_MAX_ATTEMPTS", 2)
    request = SimpleNamespace(client=SimpleNamespace(host="127.0.0.1"))

    auth._check_auth_rate_limit(request, "admin-login")
    auth._check_auth_rate_limit(request, "admin-login")
    with pytest.raises(Exception) as error:
        auth._check_auth_rate_limit(request, "admin-login")

    assert getattr(error.value, "status_code", None) == 429
