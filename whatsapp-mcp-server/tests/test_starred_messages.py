"""Tests for starred messages reads, starred_only filtering, twin resolution and star_message."""

from __future__ import annotations

import json
import sqlite3

import pytest

import export
import main
import tool_policy
import whatsapp
from chat_policy import ChatPolicy
from strict_args import declared_arguments
from tests.conftest import MESSAGES_SCHEMA
from tool_policy import ToolPolicy

ALICE = "5511999999999@s.whatsapp.net"
ALICE_LID = "100000000000001@lid"
ALICE_LID_2 = "100000000000002@lid"
BOB = "5511888888888@s.whatsapp.net"
CAROL_9 = "5511988887777@s.whatsapp.net"
CAROL_8 = "551188887777@s.whatsapp.net"
CAROL_LID_9 = "100000000000003@lid"
CAROL_LID_8 = "100000000000004@lid"
GROUP = "120363000000000001@g.us"

STARRED_SCHEMA = """
CREATE TABLE IF NOT EXISTS starred_messages (
    chat_jid TEXT NOT NULL,
    message_id TEXT NOT NULL,
    starred INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chat_jid, message_id)
);
CREATE INDEX IF NOT EXISTS idx_starred_messages_starred
    ON starred_messages(starred, chat_jid, message_id);
"""


@pytest.fixture
def starred_db(tmp_path, monkeypatch):
    msg_path = tmp_path / "messages.db"
    wa_path = tmp_path / "whatsapp.db"
    with sqlite3.connect(msg_path) as conn:
        conn.executescript(MESSAGES_SCHEMA)
        conn.execute("ALTER TABLE chats ADD COLUMN last_read_time TIMESTAMP")
        conn.executescript(STARRED_SCHEMA)
        conn.executemany(
            "INSERT INTO chats (jid, name, last_message_time, last_read_time) VALUES (?, ?, ?, ?)",
            [
                (ALICE, "Alice", "2026-09-04 12:04:00+00:00", "2026-09-04 12:01:00+00:00"),
                (BOB, "Bob", "2026-09-04 11:02:00+00:00", None),
                (CAROL_8, "Carol", "2026-09-04 10:00:00+00:00", None),
                (GROUP, "Team", "2026-09-04 09:00:00+00:00", None),
            ],
        )
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, sender_server, content, timestamp, is_from_me) "
            "VALUES (?, ?, ?, 's.whatsapp.net', ?, ?, ?)",
            [
                ("a1", ALICE, "5511999999999", "alpha context before", "2026-09-04 12:00:00+00:00", 0),
                ("a2", ALICE, "5511999999999", "important invoice starred", "2026-09-04 12:01:00+00:00", 0),
                ("a3", ALICE, "5511999999999", "unstarred after review", "2026-09-04 12:02:00+00:00", 0),
                ("a4", ALICE, "5511999999999", "latest unread starred", "2026-09-04 12:04:00+00:00", 0),
                ("b1", BOB, "5511888888888", "bob plain message", "2026-09-04 11:00:00+00:00", 0),
                ("b2", BOB, "5511888888888", "bob starred invoice", "2026-09-04 11:02:00+00:00", 1),
                ("c1", CAROL_8, "551188887777", "carol nine digit star", "2026-09-04 10:00:00+00:00", 0),
                ("g1", GROUP, "5511999999999", "team starred decision", "2026-09-04 09:00:00+00:00", 0),
            ],
        )
        conn.executemany(
            "INSERT INTO starred_messages (chat_jid, message_id, starred, updated_at) VALUES (?, ?, ?, ?)",
            [
                (ALICE, "a2", 1, 1000),
                (ALICE, "a3", 0, 2000),  # explicit unstar tombstone
                (ALICE, "a4", 1, 3000),
                (BOB, "b2", 1, 1500),
                (CAROL_9, "c1", 1, 1600),  # starred under 9th-digit alternate spelling
                (GROUP, "g1", 1, 1700),
                (ALICE, "not-synced-yet", 1, 1800),  # orphan star without message row
            ],
        )
    with sqlite3.connect(wa_path) as wconn:
        wconn.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT NOT NULL)")
        wconn.execute("INSERT INTO whatsmeow_lid_map VALUES ('100000000000001', '5511999999999')")
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(msg_path))
    monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(wa_path))
    monkeypatch.setenv("WHATSAPP_EXPORT_DIR", str(tmp_path / "exports"))
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()
    yield msg_path, wa_path
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()


def test_starred_field_across_all_message_tools(starred_db):
    # list_messages
    page = main.list_messages(chat_jid=ALICE, include_context=False, sort_by="oldest")
    by_id = {row["id"]: row["starred"] for row in page["items"]}
    assert by_id == {"a1": False, "a2": True, "a3": False, "a4": True}

    # fields projection and omit_nulls
    projected = main.list_messages(
        chat_jid=ALICE, include_context=False, sort_by="oldest", fields=["id", "starred"], omit_nulls=True
    )["items"]
    assert projected == [{"id": "a1"}, {"id": "a2", "starred": True}, {"id": "a3"}, {"id": "a4", "starred": True}]

    # get_message_context (anchor + before + after)
    ctx = main.get_message_context(chat_jid=ALICE, message_id="a2", before=1, after=2)
    assert ctx["message"]["starred"] is True
    assert [m["starred"] for m in ctx["before"]] == [False]
    assert [m["starred"] for m in ctx["after"]] == [False, True]

    # get_last_interaction
    last = main.get_last_interaction(ALICE)
    assert last["id"] == "a4" and last["starred"] is True

    # list_unread
    unread = main.list_unread(chat_jid=ALICE)
    unread_by_id = {m["id"]: m["starred"] for m in unread["chats"][0]["messages"]}
    assert unread_by_id == {"a3": False, "a4": True}

    # export_messages (including multi-batch streaming without fetchall)
    summary = export.export_messages(chat_jid=ALICE, fields=["id", "starred"], out_path="alice-stars.ndjson")
    assert summary["count"] == 4
    with open(summary["path"], encoding="utf-8") as fh:
        exported = [json.loads(line) for line in fh]
    assert exported == [
        {"id": "a1", "starred": False},
        {"id": "a2", "starred": True},
        {"id": "a3", "starred": False},
        {"id": "a4", "starred": True},
    ]


def test_export_messages_streams_multi_batch_with_stars(starred_db, monkeypatch):
    msg_path, _wa_path = starred_db

    class _NoFetchallCursor(sqlite3.Cursor):
        def fetchall(self):
            raise AssertionError("export must stream without fetchall()")

    class _StreamingConnection(sqlite3.Connection):
        def cursor(self, factory=_NoFetchallCursor):  # type: ignore[override]
            return super().cursor(factory)

    monkeypatch.setattr(
        whatsapp, "_connect_messages_db", lambda: sqlite3.connect(str(msg_path), factory=_StreamingConnection)
    )
    monkeypatch.setattr(export, "EXPORT_BATCH", 2)
    summary = export.export_messages(chat_jid=ALICE, fields=["id", "starred"], out_path="alice-streamed.ndjson")
    assert summary["count"] == 4
    with open(summary["path"], encoding="utf-8") as fh:
        exported = [json.loads(line) for line in fh]
    assert exported == [
        {"id": "a1", "starred": False},
        {"id": "a2", "starred": True},
        {"id": "a3", "starred": False},
        {"id": "a4", "starred": True},
    ]


def test_list_messages_starred_only_filters_paging_and_context(starred_db):
    # count_only + starred_only
    assert main.list_messages(starred_only=True, count_only=True) == {"count": 5}
    assert main.list_messages(starred_only=True, chat_jid=ALICE, count_only=True) == {"count": 2}
    assert main.list_messages(starred_only=True, query="invoice", count_only=True) == {"count": 2}

    # Keyset cursor pagination over starred_only=True
    seen_ids: list[str] = []
    cursor = None
    while True:
        page = main.list_messages(starred_only=True, include_context=False, limit=2, cursor=cursor, sort_by="newest")
        seen_ids.extend(item["id"] for item in page["items"])
        assert all(item["starred"] is True for item in page["items"])
        if not page["has_more"]:
            assert page["next_cursor"] is None
            break
        cursor = page["next_cursor"]
        assert cursor is not None
    assert seen_ids == ["a4", "a2", "b2", "c1", "g1"]

    # Offset page pagination
    p1 = main.list_messages(starred_only=True, include_context=False, limit=2, page=1, sort_by="newest")
    assert [item["id"] for item in p1["items"]] == ["b2", "c1"]

    # query + starred_only
    q_items = main.list_messages(starred_only=True, query="invoice", include_context=False)["items"]
    assert [item["id"] for item in q_items] == ["a2", "b2"]

    # include_context=True keeps unstarred neighbours marked is_context=True with accurate starred=False
    with_ctx = main.list_messages(
        chat_jid=ALICE, starred_only=True, include_context=True, context_before=1, context_after=1, sort_by="oldest"
    )["items"]
    by_id = {row["id"]: (row["starred"], row.get("is_context", False)) for row in with_ctx}
    assert by_id == {
        "a1": (False, True),
        "a2": (True, False),
        "a3": (False, True),
        "a4": (True, False),
    }

    # Strict boolean validation
    assert main.list_messages(starred_only="yes")["error"]["code"] == "invalid_argument"  # type: ignore[arg-type]
    assert main.list_messages(starred_only=1)["error"]["code"] == "invalid_argument"  # type: ignore[arg-type]


def test_starred_twin_resolution_monotonic_and_policy(starred_db, monkeypatch):
    msg_path, _wa_path = starred_db
    with sqlite3.connect(msg_path) as conn:
        # 1) Star recorded ONLY on Alice's LID twin -> shows up on Alice's phone-JID message a1.
        conn.execute("INSERT INTO starred_messages VALUES (?, 'a1', 1, 5000)", (ALICE_LID,))
        # 2) Newer unstar on Alice's LID twin beats older star on phone JID for a2.
        conn.execute("INSERT INTO starred_messages VALUES (?, 'a2', 0, 5000)", (ALICE_LID,))
        # 3) Tied-timestamp unstar on Alice's LID twin beats tied star on phone JID for a4 (both ts=3000).
        conn.execute("INSERT INTO starred_messages VALUES (?, 'a4', 0, 3000)", (ALICE_LID,))
        conn.commit()

    page = main.list_messages(chat_jid=ALICE, include_context=False, sort_by="oldest")
    assert {r["id"]: r["starred"] for r in page["items"]} == {
        "a1": True,
        "a2": False,
        "a3": False,
        "a4": False,
    }
    starred = main.list_messages(chat_jid=ALICE, starred_only=True, include_context=False)["items"]
    assert [r["id"] for r in starred] == ["a1"]
    assert main.list_messages(chat_jid=ALICE, starred_only=True, count_only=True) == {"count": 1}

    # WHATSAPP_ALLOWED_CHATS admitting ONLY ALICE (not ALICE_LID):
    # twin rows on ALICE_LID must NOT fold into ALICE.
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([ALICE]))
    restricted = main.list_messages(chat_jid=ALICE, include_context=False, sort_by="oldest")["items"]
    assert {r["id"]: r["starred"] for r in restricted} == {
        "a1": False,
        "a2": True,
        "a3": False,
        "a4": True,
    }
    restricted_starred = main.list_messages(starred_only=True, include_context=False)["items"]
    assert [r["id"] for r in restricted_starred] == ["a4", "a2"]
    assert main.list_messages(starred_only=True, count_only=True) == {"count": 2}


def test_starred_multiple_lids_per_phone_and_br_alternates(starred_db, monkeypatch):
    msg_path, wa_path = starred_db
    with sqlite3.connect(wa_path) as wconn:
        # Second LID mapped to Alice's phone, plus LIDs on both BR 8/9-digit spellings for Carol.
        wconn.execute("INSERT INTO whatsmeow_lid_map VALUES ('100000000000002', '5511999999999')")
        wconn.execute("INSERT INTO whatsmeow_lid_map VALUES ('100000000000003', '5511988887777')")
        wconn.execute("INSERT INTO whatsmeow_lid_map VALUES ('100000000000004', '551188887777')")
        wconn.commit()

    with sqlite3.connect(msg_path) as conn:
        # 1) Star only on Alice's second LID -> surfaces on Alice's phone-JID message a1.
        conn.execute("INSERT INTO starred_messages VALUES (?, 'a1', 1, 5000)", (ALICE_LID_2,))
        # 2) Older star on Alice's first LID (2000) + phone (1000), newer unstar on second LID (6000) -> False.
        conn.execute("INSERT INTO starred_messages VALUES (?, 'a2', 1, 2000)", (ALICE_LID,))
        conn.execute("INSERT INTO starred_messages VALUES (?, 'a2', 0, 6000)", (ALICE_LID_2,))
        # 3) Tied-timestamp unstar on second LID (3000) beats tied stars on phone (3000) and first LID (3000).
        conn.execute("INSERT INTO starred_messages VALUES (?, 'a4', 1, 3000)", (ALICE_LID,))
        conn.execute("INSERT INTO starred_messages VALUES (?, 'a4', 0, 3000)", (ALICE_LID_2,))
        # 4) Carol's BR 8-digit message c1 (starred on CAROL_9 at 1600) unstarred via CAROL_LID_8 at 5000 -> False.
        conn.execute("INSERT INTO starred_messages VALUES (?, 'c1', 0, 5000)", (CAROL_LID_8,))
        conn.commit()

    alice_page = main.list_messages(chat_jid=ALICE, include_context=False, sort_by="oldest")["items"]
    assert {r["id"]: r["starred"] for r in alice_page} == {
        "a1": True,
        "a2": False,
        "a3": False,
        "a4": False,
    }
    assert [r["id"] for r in main.list_messages(chat_jid=ALICE, starred_only=True, include_context=False)["items"]] == [
        "a1"
    ]
    assert main.list_messages(chat_jid=ALICE, starred_only=True, count_only=True) == {"count": 1}

    # Carol's c1 is unstarred after CAROL_LID_8's newer tombstone, then re-starred by CAROL_LID_9 at 7000.
    carol_items = main.list_messages(chat_jid=CAROL_8, include_context=False)["items"]
    assert [r["starred"] for r in carol_items] == [False]
    assert main.list_messages(chat_jid=CAROL_8, starred_only=True, count_only=True) == {"count": 0}

    with sqlite3.connect(msg_path) as conn:
        conn.execute("INSERT INTO starred_messages VALUES (?, 'c1', 1, 7000)", (CAROL_LID_9,))
        conn.commit()
    assert [r["starred"] for r in main.list_messages(chat_jid=CAROL_8, include_context=False)["items"]] == [True]
    assert [
        r["id"] for r in main.list_messages(chat_jid=CAROL_8, starred_only=True, include_context=False)["items"]
    ] == ["c1"]

    # Allow-list admitting ALICE and ALICE_LID (excluding ALICE_LID_2) must not fold ALICE_LID_2 rows.
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([ALICE, ALICE_LID]))
    restricted = main.list_messages(chat_jid=ALICE, include_context=False, sort_by="oldest")["items"]
    assert {r["id"]: r["starred"] for r in restricted} == {
        "a1": False,
        "a2": True,
        "a3": False,
        "a4": True,
    }
    assert [r["id"] for r in main.list_messages(starred_only=True, include_context=False)["items"]] == ["a4", "a2"]
    assert main.list_messages(starred_only=True, count_only=True) == {"count": 2}


def test_older_database_without_starred_messages_table(tmp_path, monkeypatch):
    msg_path = tmp_path / "legacy.db"
    with sqlite3.connect(msg_path) as conn:
        conn.executescript(MESSAGES_SCHEMA)
        conn.execute(
            "INSERT INTO chats (jid, name, last_message_time) VALUES (?, 'Alice', '2026-09-04 12:00:00+00:00')",
            (ALICE,),
        )
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) "
            "VALUES ('m1', ?, '5511999999999', 'hello', '2026-09-04 12:00:00+00:00', 0)",
            (ALICE,),
        )
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(msg_path))
    monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(tmp_path / "missing.db"))
    monkeypatch.setenv("WHATSAPP_EXPORT_DIR", str(tmp_path / "exports"))
    whatsapp._reset_schema_cache()

    try:
        items = main.list_messages(chat_jid=ALICE, include_context=False)["items"]
        assert len(items) == 1 and items[0]["starred"] is False
        assert main.list_messages(starred_only=True, include_context=False) == {
            "items": [],
            "next_cursor": None,
            "has_more": False,
        }
        assert main.list_messages(starred_only=True, count_only=True) == {"count": 0}
        assert (
            main.get_message_context(chat_jid=ALICE, message_id="m1", before=0, after=0)["message"]["starred"] is False
        )
        assert main.get_last_interaction(ALICE)["starred"] is False
        assert main.list_unread(chat_jid=ALICE)["chats"][0]["messages"][0]["starred"] is False
        summary = export.export_messages(chat_jid=ALICE, fields=["id", "starred"], out_path="legacy.ndjson")
        with open(summary["path"], encoding="utf-8") as fh:
            assert json.loads(fh.readline()) == {"id": "m1", "starred": False}

        # Live bridge upgrade adding starred_messages bumps schema_version and invalidates memo.
        with sqlite3.connect(msg_path) as conn:
            conn.executescript(STARRED_SCHEMA)
            conn.execute("INSERT INTO starred_messages VALUES (?, 'm1', 1, 100)", (ALICE,))
        upgraded = main.list_messages(starred_only=True, include_context=False)["items"]
        assert len(upgraded) == 1 and upgraded[0]["id"] == "m1" and upgraded[0]["starred"] is True
    finally:
        whatsapp._reset_schema_cache()


@pytest.mark.parametrize("starred", [True, False])
def test_star_message_payload(monkeypatch, auth_runtime_store, starred):
    seen = []

    class Response:
        status_code = 200

        def json(self):
            return {
                "success": True,
                "sent": True,
                "confirmed": False,
                "chat_jid": ALICE,
                "message_id": "M1",
                "starred": starred,
            }

    monkeypatch.setattr(whatsapp, "_read_bridge_token", lambda: "t" * 32)
    monkeypatch.setattr(whatsapp.bridge_http, "post", lambda url, **kw: seen.append((url, kw)) or Response())
    result = main.star_message(" " + ALICE + " ", " M1 ", starred)
    assert result == {
        "success": True,
        "sent": True,
        "confirmed": False,
        "chat_jid": ALICE,
        "message_id": "M1",
        "starred": starred,
    }
    assert seen[0][0].endswith("/api/star")
    assert seen[0][1]["json"] == {"chat_jid": ALICE, "message_id": "M1", "starred": starred}
    assert seen[0][1]["headers"]["Authorization"] == "Bearer " + "t" * 32


@pytest.mark.parametrize(
    "policy",
    [
        ToolPolicy(read_only=True),
        ToolPolicy(allow=frozenset({"send_message"})),
        ToolPolicy(deny=frozenset({"star_message"})),
    ],
)
def test_star_message_tool_policy_refusals(monkeypatch, auth_runtime_store, policy):
    monkeypatch.setattr(tool_policy, "_active", policy)
    monkeypatch.setattr(whatsapp.bridge_http, "post", lambda *a, **kw: pytest.fail("bridge called"))
    assert main.star_message(ALICE, "M1")["error"]["code"] == "denied"


def test_star_message_chat_policy_and_validation(monkeypatch, auth_runtime_store):
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BOB]))
    monkeypatch.setattr(whatsapp.bridge_http, "post", lambda *a, **kw: pytest.fail("bridge called"))
    assert main.star_message(ALICE, "M1")["error"]["code"] == "denied"
    assert main.star_message("", "M1")["error"]["code"] == "invalid_argument"
    assert main.star_message("5511999999999", "M1")["error"]["code"] == "invalid_argument"
    assert main.star_message(BOB, "   ")["error"]["code"] == "invalid_argument"
    assert main.star_message(BOB, "M1", starred="yes")["error"]["code"] == "invalid_argument"  # type: ignore[arg-type]


@pytest.mark.parametrize(
    "status,code",
    [(404, "not_found"), (422, "invalid_argument"), (408, "bridge_unavailable"), (503, "bridge_unavailable")],
)
def test_star_message_bridge_errors(monkeypatch, auth_runtime_store, status, code):
    class Response:
        status_code = status
        text = ""

        def json(self):
            return {"success": False, "error": {"code": code, "message": "star refused"}}

    monkeypatch.setattr(whatsapp, "_read_bridge_token", lambda: "t" * 32)
    monkeypatch.setattr(whatsapp.bridge_http, "post", lambda *a, **kw: Response())
    assert main.star_message(ALICE, "M1")["error"]["code"] == code


def test_star_message_confirmation_warning_passes_through(monkeypatch, auth_runtime_store):
    payload = {
        "success": True,
        "sent": True,
        "confirmed": False,
        "chat_jid": ALICE,
        "message_id": "M1",
        "starred": True,
        "warning": "Patch accepted; app-state confirmation failed. Do not retry automatically.",
    }

    class Response:
        status_code = 200

        def json(self):
            return payload

    monkeypatch.setattr(whatsapp, "_read_bridge_token", lambda: "t" * 32)
    monkeypatch.setattr(whatsapp.bridge_http, "post", lambda *a, **kw: Response())
    assert main.star_message(ALICE, "M1", True) == payload


def test_star_message_annotations_and_declared_args():
    tool = main.mcp._tool_manager.get_tool("star_message")
    assert tool is not None
    assert tool.annotations is not None
    assert tool.annotations.read_only_hint is False
    assert tool.annotations.destructive_hint is False
    assert tool.annotations.idempotent_hint is True
    assert tool.annotations.open_world_hint is True
    assert declared_arguments(tool) == {"chat_jid", "message_id", "starred"}

    list_tool = main.mcp._tool_manager.get_tool("list_messages")
    assert list_tool is not None
    assert "starred_only" in declared_arguments(list_tool)
