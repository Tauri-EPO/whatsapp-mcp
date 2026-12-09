"""Read and synthetic-test tools cannot configure or redirect the receiver."""

import json

import httpx
import pytest
from mcp.server.auth.middleware.auth_context import auth_context_var
from mcp.server.auth.middleware.bearer_auth import AuthenticatedUser
from mcp.server.auth.provider import AccessToken

import main
import tool_policy
import whatsapp
from http_oauth import load_oauth_config, required_tool_scope
from tests.test_bridge_status_webhook import COMPACT_FIELDS, STATES
from tool_policy import ToolPolicy

pytestmark = pytest.mark.usefixtures("auth_runtime_store")

VIEW = {
    **STATES[2],
    "events": ["message.received"],
    "forward_self": False,
    "forward_channels": False,
    "forward_broadcasts": False,
    "authorization_set": True,
}


@pytest.fixture(autouse=True)
def isolated(monkeypatch):
    monkeypatch.setattr(tool_policy, "_active", ToolPolicy())
    monkeypatch.setattr(tool_policy, "_runtime", False)
    monkeypatch.delenv(main.STATUS_DETAIL_ENV, raising=False)
    monkeypatch.setenv("WHATSAPP_BRIDGE_TOKEN", "fake-bridge-token-issue-834")
    monkeypatch.setenv("WHATSAPP_OPERATOR_TOKEN", "fake-operator-token-never-forwarded")


def response(monkeypatch, method, path, status, payload):
    calls = []

    def fake(url, **kwargs):
        assert url == whatsapp.WHATSAPP_API_BASE_URL + path
        bridge_credential = kwargs["headers"]["Authorization"] == "Bearer fake-bridge-token-issue-834"
        assert bridge_credential, "webhook request did not use the bridge credential"
        assert "/operator/" not in url
        calls.append((method, path))
        return httpx.Response(status, json=payload)

    monkeypatch.setattr(whatsapp.bridge_http, method.lower(), fake)
    return calls


def test_get_webhook_same_sanitized_view(monkeypatch):
    calls = response(
        monkeypatch,
        "GET",
        "/webhook",
        200,
        {
            **VIEW,
            "secret": "fake-secret",
            "secret_fingerprint": "fake-fingerprint",
            "authorization": "Bearer fake-auth",
        },
    )
    result = main.get_webhook()
    assert result == VIEW
    assert calls == [("GET", "/webhook")]
    serialized = json.dumps(result)
    assert all(value not in serialized for value in ("fake-secret", "fake-fingerprint", "Bearer fake-auth"))


def test_get_webhook_without_destination(monkeypatch):
    absent = {**VIEW, **STATES[1], "events": [], "authorization_set": False}
    response(monkeypatch, "GET", "/webhook", 200, absent)
    assert main.get_webhook() == absent


def test_detail_status_and_get_share_the_sanitized_view(monkeypatch):
    def fake(url, **_kwargs):
        if url.endswith("/health"):
            return httpx.Response(200, json={"paired": True, "connected": True, "webhook": VIEW})
        if url.endswith("/webhook"):
            return httpx.Response(200, json=VIEW)
        return httpx.Response(503, json={})

    monkeypatch.setattr(whatsapp.bridge_http, "get", fake)
    monkeypatch.setenv(main.STATUS_DETAIL_ENV, "true")
    assert main.bridge_status(detail=True)["webhook"] == main.get_webhook() == VIEW


@pytest.mark.parametrize(
    "delivered,reason",
    [
        (True, ""),
        (False, "http_403"),
        (False, "receiver_refused"),
        (False, "delivery_failed"),
        (False, "http_600"),
        (False, "http_999"),
    ],
)
def test_synthetic_result(monkeypatch, delivered, reason):
    result = {"delivered": delivered, "reason": reason, "event_id": "fake-event-id"}
    calls = response(monkeypatch, "POST", "/webhook/test", 200, result)
    assert main.test_webhook() == result
    assert calls == [("POST", "/webhook/test")]


@pytest.mark.parametrize(
    "tool,method,path", [(main.get_webhook, "GET", "/webhook"), (main.test_webhook, "POST", "/webhook/test")]
)
@pytest.mark.parametrize(
    "status,code,text",
    [
        (404, "not_found", "Runtime webhook is disabled"),
        (409, "webhook_not_ready", "only the operator"),
        (401, "internal", "credential"),
        (400, "invalid_argument", "failed"),
        (422, "invalid_argument", "failed"),
        (408, "bridge_unavailable", "failed"),
        (429, "rate_limited", "failed"),
        (503, "bridge_unavailable", "failed"),
        (403, "denied", "denied"),
        (500, "bridge_unavailable", "failed"),
    ],
)
def test_clear_safe_error_envelopes(monkeypatch, tool, method, path, status, code, text):
    response(monkeypatch, method, path, status, {"message": "fake-private-credential"})
    result = tool()
    assert result["error"]["code"] == code
    assert text in result["error"]["message"]
    assert "fake-private-credential" not in json.dumps(result)


def test_synthetic_reason_cannot_echo_private_text(monkeypatch):
    response(
        monkeypatch,
        "POST",
        "/webhook/test",
        200,
        {"delivered": False, "reason": "fake-private-credential", "event_id": "fake-event-id"},
    )
    result = main.test_webhook()
    assert result["reason"] == "runtime webhook reason unavailable"
    assert "fake-private-credential" not in json.dumps(result)


@pytest.mark.asyncio
@pytest.mark.parametrize("name", ["get_webhook", "test_webhook"])
@pytest.mark.parametrize(
    "policy",
    [ToolPolicy(deny=frozenset({"get_webhook", "test_webhook"})), ToolPolicy(allow=frozenset({"bridge_status"}))],
)
async def test_policy_hides_and_refuses_tools(monkeypatch, name, policy):
    monkeypatch.setattr(tool_policy, "_active", policy)
    monkeypatch.setattr(main.mcp, "runtime_tool_policy", True)
    assert name not in {tool.name for tool in await main.mcp.list_tools()}
    result = await main.mcp.call_tool(name, {})
    assert result.is_error and result.structured_content["error"]["code"] == "denied"


@pytest.mark.asyncio
async def test_read_only_hides_and_refuses_synthetic_test(monkeypatch):
    monkeypatch.setattr(tool_policy, "_active", ToolPolicy(read_only=True))
    monkeypatch.setattr(main.mcp, "runtime_tool_policy", True)
    names = {tool.name for tool in await main.mcp.list_tools()}
    assert "get_webhook" in names and "test_webhook" not in names
    assert main.test_webhook()["error"]["code"] == "denied"
    result = await main.mcp.call_tool("test_webhook", {})
    assert result.is_error and result.structured_content["error"]["code"] == "denied"
    response(monkeypatch, "GET", "/webhook", 200, VIEW)
    assert main.get_webhook() == VIEW


@pytest.mark.asyncio
@pytest.mark.parametrize("scope", ["whatsapp:read", "whatsapp:send"])
async def test_oauth_read_and_send_scopes(monkeypatch, scope):
    config = load_oauth_config(
        {
            "WHATSAPP_MCP_OAUTH_ISSUER": "https://example.com",
            "WHATSAPP_MCP_OAUTH_AUDIENCE": "https://example.ts.net/mcp",
        }
    )
    assert required_tool_scope(config, "get_webhook") == "whatsapp:read"
    assert required_tool_scope(config, "test_webhook") == "whatsapp:send"
    response(monkeypatch, "GET", "/webhook", 200, VIEW)
    sent = {"delivered": True, "reason": "", "event_id": "fake-event-id"}
    response(monkeypatch, "POST", "/webhook/test", 200, sent)
    allowed_name, denied_name, expected = (
        ("get_webhook", "test_webhook", VIEW) if scope == "whatsapp:read" else ("test_webhook", "get_webhook", sent)
    )
    token = AccessToken(
        token="fake",
        client_id="fake",
        subject="Alice",
        scopes=[scope],
        claims={"read_scope": "whatsapp:read", "send_scope": "whatsapp:send"},
    )
    context = auth_context_var.set(AuthenticatedUser(token))
    try:
        assert denied_name not in {tool.name for tool in await main.mcp.list_tools()}
        denied = await main.mcp.call_tool(denied_name, {})
        assert denied.is_error and denied.structured_content["error"]["code"] == "denied"
        allowed = await main.mcp.call_tool(allowed_name, {})
        assert not allowed.is_error and allowed.structured_content == expected
    finally:
        auth_context_var.reset(context)


def test_no_configuration_tool_exists():
    names = tool_policy.registered_tool_names(main.mcp)
    assert "set_webhook" not in names and "delete_webhook" not in names


def test_hosting_detail_refusal_keeps_get_compact(monkeypatch):
    response(monkeypatch, "GET", "/webhook", 200, VIEW)
    monkeypatch.setenv(main.STATUS_DETAIL_ENV, "false")
    assert main.get_webhook() == {key: VIEW[key] for key in COMPACT_FIELDS}


@pytest.mark.parametrize("status", [403, 404, 500, 503])
def test_detail_status_falls_back_when_protected_read_is_unavailable(monkeypatch, status):
    compact = {key: VIEW[key] for key in COMPACT_FIELDS}

    def fake(url, **_kwargs):
        if url.endswith("/health"):
            # Even an older bridge incorrectly returning detail cannot reopen it.
            return httpx.Response(200, json={"paired": True, "connected": True, "webhook": VIEW})
        if url.endswith("/webhook"):
            return httpx.Response(status, json={"error": {"message": "fake-private-credential"}})
        return httpx.Response(503, json={})

    monkeypatch.setattr(whatsapp.bridge_http, "get", fake)
    out = main.bridge_status(detail=True)
    assert out["ok"] is True and out["webhook"] == compact
    assert "error" not in out


def test_detail_status_respects_python_tool_denial(monkeypatch):
    monkeypatch.setattr(tool_policy, "_active", ToolPolicy(deny=frozenset({"get_webhook"})))

    def fake(url, **_kwargs):
        assert not url.endswith("/webhook"), "denied detail tool was implicitly called"
        if url.endswith("/health"):
            return httpx.Response(200, json={"paired": True, "connected": True, "webhook": VIEW})
        return httpx.Response(503, json={})

    monkeypatch.setattr(whatsapp.bridge_http, "get", fake)
    assert main.bridge_status(detail=True)["webhook"] == {key: VIEW[key] for key in COMPACT_FIELDS}


@pytest.mark.parametrize(
    "case", ["status600", "status999", "status000", "auth_rejected", "private_url", "private_auth", "missing"]
)
def test_stored_reason_is_sanitized_in_every_shape(monkeypatch, case):
    reason = {
        "status600": "http_600",
        "status999": "http_999",
        "status000": "http_000",
        "auth_rejected": "auth_rejected",
        "private_url": "https://example.com/private-path?private-query",
        "private_auth": "Bearer fake-private-credential",
        "missing": None,
    }[case]
    expected = reason if case.startswith("status") or case == "auth_rejected" else "runtime webhook reason unavailable"
    view = {**VIEW, "reason": reason, "forward_status": True}

    def fake(url, **_kwargs):
        if url.endswith("/health"):
            return httpx.Response(200, json={"paired": True, "connected": True, "webhook": view})
        if url.endswith("/webhook"):
            return httpx.Response(200, json=view)
        return httpx.Response(503, json={})

    monkeypatch.setattr(whatsapp.bridge_http, "get", fake)
    for detail in (False, True):
        safe_reason = main.bridge_status(detail=detail)["webhook"]["reason"] == expected
        assert safe_reason, "stored reason escaped sanitization in bridge_status"
    safe_reason = main.get_webhook()["reason"] == expected
    assert safe_reason, "stored reason escaped sanitization in get_webhook"
    assert main.get_webhook()["forward_status"] is True
    monkeypatch.setenv(main.STATUS_DETAIL_ENV, "false")
    compact = main.get_webhook()
    safe_reason = compact["reason"] == expected
    assert safe_reason and set(compact) == set(COMPACT_FIELDS), "compact reason or shape is unsafe"


def test_transport_error_does_not_echo_private_text(monkeypatch, caplog):
    def fail(*_args, **_kwargs):
        raise whatsapp.ToolError("bridge_unavailable", "fake-private-credential")

    monkeypatch.setattr(whatsapp, "_bridge_request", fail)
    for tool in (main.get_webhook, main.test_webhook):
        result = tool()
        assert result["error"]["code"] == "bridge_unavailable"
        assert "fake-private-credential" not in json.dumps(result)
    assert "fake-private-credential" not in caplog.text


@pytest.mark.parametrize("failure", [httpx.ConnectError, httpx.ReadError])
def test_http_transport_errors_are_not_logged_or_returned(monkeypatch, caplog, failure):
    private = "Bearer fake-private-credential https://example.com/private-path?private-query"

    def fail(*_args, **_kwargs):
        raise failure(private)

    monkeypatch.setattr(whatsapp.bridge_http, "get", fail)
    monkeypatch.setattr(whatsapp.bridge_http, "post", fail)
    monkeypatch.setattr(whatsapp.time, "sleep", lambda _: None)
    for tool in (main.get_webhook, main.test_webhook):
        result = tool()
        assert result["error"]["code"] == "bridge_unavailable"
        safe_result = private not in json.dumps(result)
        assert safe_result, "HTTP transport diagnostic leaked in a tool result"
    safe_log = private not in caplog.text
    assert safe_log, "HTTP transport diagnostic leaked in logs"


@pytest.mark.asyncio
@pytest.mark.parametrize("name", ["get_webhook", "test_webhook"])
async def test_tools_accept_no_destination_argument(name):
    result = await main.mcp.call_tool(name, {"url": "https://example.com"})
    assert result.is_error and result.structured_content["error"]["code"] == "invalid_argument"


@pytest.mark.parametrize(
    "period,expected",
    [
        (
            {"failing_since": None, "last_failure_at": None, "last_failure_status": None},
            {"failing_since": None, "last_failure_at": None, "last_failure_status": None},
        ),
        (
            {
                "failing_since": "2026-12-09T12:00:00Z",
                "last_failure_at": "2026-12-09T12:05:00.123456789Z",
                "last_failure_status": 401,
            },
            {
                "failing_since": "2026-12-09T12:00:00Z",
                "last_failure_at": "2026-12-09T12:05:00.123456789Z",
                "last_failure_status": 401,
            },
        ),
        (
            {
                "failing_since": "2026-12-09T09:00:00-03:00",
                "last_failure_at": "2026-12-09T10:00:00+00:00",
                "last_failure_status": 503,
            },
            {
                "failing_since": "2026-12-09T09:00:00-03:00",
                "last_failure_at": "2026-12-09T10:00:00+00:00",
                "last_failure_status": 503,
            },
        ),
        (
            {
                "failing_since": "https://example.com/private-path",
                "last_failure_at": "2026-12-09",
                "last_failure_status": True,
            },
            {},
        ),
        (
            {"failing_since": "", "last_failure_at": 12345, "last_failure_status": "503"},
            {},
        ),
        (
            {"failing_since": True, "last_failure_at": [], "last_failure_status": 99},
            {},
        ),
        (
            {"failing_since": "not-a-timestamp", "last_failure_at": "Bearer secret", "last_failure_status": 600},
            {},
        ),
        (
            {"last_failure_status": -1},
            {},
        ),
        (
            {
                "failing_since": "2026-12-09t12:00:00z",
                "last_failure_at": "2026-12-09T12:00:00.5+23:59",
            },
            {
                "failing_since": "2026-12-09t12:00:00z",
                "last_failure_at": "2026-12-09T12:00:00.5+23:59",
            },
        ),
        (
            {"failing_since": "2026-12-09\n12:00:00Z", "last_failure_at": "2026-12-09\r12:00:00Z"},
            {},
        ),
        (
            {"failing_since": "2026-12-09\x0012:00:00Z", "last_failure_at": "2026-12-09\x1b12:00:00Z"},
            {},
        ),
        (
            {"failing_since": "2026-12-09\u202e12:00:00Z", "last_failure_at": "2026-12-09!12:00:00Z"},
            {},
        ),
        (
            {"failing_since": "2026-W50-3T12:00:00Z", "last_failure_at": "20261209T120000Z"},
            {},
        ),
        (
            {"failing_since": "2026-12-09T12Z", "last_failure_at": "2026-12-09T12:00:00+00:60"},
            {},
        ),
        (
            {"failing_since": "2026-12-09T12:00:00+24:00", "last_failure_at": "2026-02-30T12:00:00Z"},
            {},
        ),
        (
            {"failing_since": "٢٠٢٦-١٢-٠٩T12:00:00Z"},
            {},
        ),
    ],
)
def test_failure_period_fields_validated_and_optional(monkeypatch, period, expected):
    payload = {**VIEW, **period}

    def fake(url, **_kwargs):
        if url.endswith("/health"):
            return httpx.Response(200, json={"paired": True, "connected": True, "webhook": payload})
        if url.endswith("/webhook"):
            return httpx.Response(200, json=payload)
        return httpx.Response(503, json={})

    monkeypatch.setattr(whatsapp.bridge_http, "get", fake)
    monkeypatch.setenv(main.STATUS_DETAIL_ENV, "true")
    for view in (main.get_webhook(), main.bridge_status(detail=True)["webhook"]):
        assert view == {**VIEW, **expected}
        serialized = json.dumps(view)
        assert "private-path" not in serialized and "Bearer secret" not in serialized


def test_compact_views_omit_failure_period_fields(monkeypatch):
    payload = {
        **VIEW,
        "reason": "auth_rejected",
        "failing_since": "2026-12-09T12:00:00Z",
        "last_failure_at": "2026-12-09T12:05:00Z",
        "last_failure_status": 401,
    }

    def fake(url, **_kwargs):
        if url.endswith("/health"):
            return httpx.Response(200, json={"paired": True, "connected": True, "webhook": payload})
        if url.endswith("/webhook"):
            return httpx.Response(200, json=payload)
        return httpx.Response(503, json={})

    monkeypatch.setattr(whatsapp.bridge_http, "get", fake)
    compact_minimal = main.bridge_status(detail=False)["webhook"]
    assert set(compact_minimal) == set(COMPACT_FIELDS)
    assert compact_minimal["reason"] == "auth_rejected"
    monkeypatch.setenv(main.STATUS_DETAIL_ENV, "false")
    for compact in (main.get_webhook(), main.bridge_status(detail=True)["webhook"]):
        assert set(compact) == set(COMPACT_FIELDS)
        assert compact["reason"] == "auth_rejected"
