from app.policy.redaction import default_redactor


def test_redacts_authentication_headers_and_nested_values():
    payload = {
        "Authorization": "Bearer secret-token",
        "Cookie": "session=secret-cookie",
        "nested": {"X-Api-Key": "secret-key"},
        "safe": "visible",
    }

    redacted = default_redactor.redact_response(payload)

    assert redacted["Authorization"] == "***REDACTED***"
    assert redacted["Cookie"] == "***REDACTED***"
    assert redacted["nested"]["X-Api-Key"] == "***REDACTED***"
    assert redacted["safe"] == "visible"
