from app.graph.nodes_agentic import (
    _find_registered_route,
    _resolve_effective_safety,
)


def test_unregistered_route_has_no_registered_definition():
    capabilities = [{
        "capability_id": "users",
        "safety_level": "readonly_safe",
        "backed_by_routes": [{
            "route_id": "GET:/api/users/{id}",
            "method": "GET",
            "path": "/api/users/{id}",
        }],
    }]

    assert _find_registered_route(capabilities, "DELETE:/api/users/1") is None


def test_capability_route_resolves_to_server_definition():
    route = {
        "route_id": "GET:/api/users/{id}",
        "method": "GET",
        "path": "/api/users/{id}",
    }
    capabilities = [{"capability_id": "users", "backed_by_routes": [route]}]

    assert _find_registered_route(capabilities, "GET:/api/users/{id}") == route
    assert _find_registered_route(capabilities, "users") == route


def test_unknown_route_cannot_inherit_llm_readonly_claim():
    assert _resolve_effective_safety([], "DELETE:/api/users/1", "readonly_safe") == "critical"
