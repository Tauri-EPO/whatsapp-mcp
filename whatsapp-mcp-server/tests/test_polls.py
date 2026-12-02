from datetime import datetime

import pytest

import main
import whatsapp
from chat_policy import ChatPolicy
from errors import ToolError
from whatsapp import Message, msg_to_dict

pytestmark = pytest.mark.usefixtures("auth_runtime_store")

CHAT = "120363000000000001@g.us"


class Resp:
    def __init__(self, status=200, payload=None):
        self.status_code = status
        self._payload = payload

    def json(self):
        if self._payload is None:
            raise ValueError("no json")
        return self._payload


def _msg(media_type, filename):
    return Message(
        timestamp=datetime(2024, 1, 1, 12, 0, 0),
        sender="111@s.whatsapp.net",
        content="x",
        is_from_me=False,
        chat_jid=CHAT,
        id="m1",
        media_type=media_type,
        filename=filename,
    )


def test_poll_vote_exposes_poll_message_id_not_filename():
    d = msg_to_dict(_msg("poll_vote", "POLL1"), include_sender_name=False)
    assert d["poll_message_id"] == "POLL1"
    assert d["filename"] is None
    assert d["reaction_to_message_id"] is None


def test_poll_creation_row_is_plain():
    d = msg_to_dict(_msg("poll", None), include_sender_name=False)
    assert d["media_type"] == "poll" and d["poll_message_id"] is None and d["filename"] is None


def test_get_poll_results_calls_bridge(monkeypatch):
    calls = []

    def fake_get(url, params=None, headers=None, timeout=None):
        calls.append((url, params))
        return Resp(payload={"success": True, "question": "Almoço?", "total_voters": 2, "options": [], "votes": []})

    monkeypatch.setattr(whatsapp.bridge_http, "get", fake_get)
    result = whatsapp.get_poll_results("POLL1", CHAT)
    assert result["success"] is True and result["question"] == "Almoço?"
    assert calls[0][0].endswith("/poll") and calls[0][1] == {"message_id": "POLL1", "chat_jid": CHAT}


def test_get_poll_results_errors(monkeypatch):
    monkeypatch.setattr(
        whatsapp.bridge_http, "get", lambda *a, **k: Resp(404, {"success": False, "message": "no poll"})
    )
    with pytest.raises(ToolError, match="no poll") as exc:
        whatsapp.get_poll_results("X", CHAT)
    assert exc.value.code == "not_found"
    monkeypatch.setattr(whatsapp.bridge_http, "get", lambda *a, **k: pytest.fail("bridge called"))
    with pytest.raises(ToolError) as exc:
        whatsapp.get_poll_results("", CHAT)
    assert exc.value.code == "invalid_argument"
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries(["5511999999999"]))
    with pytest.raises(ToolError, match="WHATSAPP_ALLOWED_CHATS") as exc:
        whatsapp.get_poll_results("POLL1", CHAT)
    assert exc.value.code == "denied"


def _sent_poll(payload=None):
    body = {
        "success": True,
        "message": "Message sent",
        "message_id": "POLL1",
        "chat_jid": CHAT,
        "timestamp": "2026-10-07T12:00:00Z",
    }
    if payload:
        body.update(payload)
    return Resp(payload=body)


def test_send_poll_posts_creation(monkeypatch):
    seen = {}

    def fake_post(url, **kwargs):
        seen["url"] = url
        seen["json"] = kwargs["json"]
        return _sent_poll()

    monkeypatch.setattr(whatsapp.bridge_http, "post", fake_post)
    result = whatsapp.send_poll(CHAT, " Almoço? ", [" Pizza ", "Sushi"], 2)
    assert result == {
        "success": True,
        "message": "Message sent",
        "message_id": "POLL1",
        "chat_jid": CHAT,
        "timestamp": "2026-10-07T12:00:00Z",
    }
    assert seen["url"].endswith("/poll/send")
    assert seen["json"] == {
        "chat_jid": CHAT,
        "question": "Almoço?",
        "options": ["Pizza", "Sushi"],
        "selectable_count": 2,
    }
    whatsapp.send_poll(CHAT, "Almoço?", ["Pizza", "Sushi"])
    assert seen["json"]["selectable_count"] == 1
    result = main.send_poll(CHAT, "Almoço?", ["Pizza", "Sushi"], 1)
    assert result["success"] is True and result["message_id"] == "POLL1"


def test_send_poll_normalizes_phone(monkeypatch):
    seen = {}

    def fake_post(url, **kwargs):
        seen["json"] = kwargs["json"]
        return _sent_poll({"chat_jid": "5511999999999"})

    monkeypatch.setattr(whatsapp.bridge_http, "post", fake_post)
    result = whatsapp.send_poll("+55 (11) 99999-9999", "Almoço?", ["Pizza", "Sushi"])
    assert seen["json"]["chat_jid"] == "5511999999999"
    assert result["chat_jid"] == "5511999999999"


@pytest.mark.parametrize(
    ("kwargs", "match"),
    [
        ({"options": ["Pizza"]}, "2 to 12"),
        ({"options": [f"opt{i}" for i in range(13)]}, "2 to 12"),
        ({"options": ["Pizza", " "]}, "must not be empty"),
        ({"options": ["Pizza", "Pizza"]}, "unique"),
        ({"options": ["Pizza", "Sushi"], "selectable_count": 0}, "selectable_count"),
        ({"options": ["Pizza", "Sushi"], "selectable_count": 3}, "selectable_count"),
        ({"options": ["Pizza", "Sushi"], "selectable_count": True}, "selectable_count"),
        ({"question": "  "}, "question"),
        ({"question": "a" * 256}, "255"),
        ({"options": ["Pizza", "b" * 101]}, "100"),
        ({"options": "Pizza"}, "list of"),
        ({"chat_jid": ""}, "chat_jid"),
    ],
)
def test_send_poll_rejects_invalid_input(monkeypatch, kwargs, match):
    monkeypatch.setattr(whatsapp.bridge_http, "post", lambda *args, **kw: pytest.fail("HTTP before validation"))
    call = {"chat_jid": CHAT, "question": "Almoço?", "options": ["Pizza", "Sushi"]}
    call.update(kwargs)
    with pytest.raises(ToolError, match=match) as exc:
        whatsapp.send_poll(**call)
    assert exc.value.code == "invalid_argument"


def test_send_poll_allow_list_before_http(monkeypatch):
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries(["5511999999999"]))
    monkeypatch.setattr(whatsapp.bridge_http, "post", lambda *args, **kw: pytest.fail("HTTP before denial"))
    with pytest.raises(ToolError, match="WHATSAPP_ALLOWED_CHATS") as exc:
        whatsapp.send_poll(CHAT, "Almoço?", ["Pizza", "Sushi"])
    assert exc.value.code == "denied"


def test_send_poll_maps_bridge_limits(monkeypatch):
    monkeypatch.setattr(
        whatsapp.bridge_http,
        "post",
        lambda *args, **kw: Resp(429, {"limit": "rate_per_minute", "retry_after_s": 30, "message": "limited"}),
    )
    with pytest.raises(ToolError) as exc:
        whatsapp.send_poll(CHAT, "Almoço?", ["Pizza", "Sushi"])
    assert exc.value.code == "rate_limited"
    monkeypatch.setattr(
        whatsapp.bridge_http,
        "post",
        lambda *args, **kw: Resp(
            403, {"message": "admins", "error": {"code": "group_admin_required", "message": "admins"}}
        ),
    )
    with pytest.raises(ToolError) as exc:
        whatsapp.send_poll(CHAT, "Almoço?", ["Pizza", "Sushi"])
    assert exc.value.code == "group_admin_required"


def test_target_message_id_preferred_over_legacy_filename():
    legacy = _msg("reaction", "OLD")
    assert msg_to_dict(legacy, include_sender_name=False)["reaction_to_message_id"] == "OLD"
    migrated = _msg("poll_vote", "OLD")
    migrated.target_message_id = "NEW"
    d = msg_to_dict(migrated, include_sender_name=False)
    assert d["poll_message_id"] == "NEW" and d["target_message_id"] == "NEW" and d["filename"] is None
    plain = _msg("image", "photo.jpg")
    d = msg_to_dict(plain, include_sender_name=False)
    assert d["filename"] == "photo.jpg" and d["target_message_id"] is None
