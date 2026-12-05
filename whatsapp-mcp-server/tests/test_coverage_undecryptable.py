"""Unreadable deliveries are evidence alongside archive gaps, never messages."""

import json

import pytest

import whatsapp
from chat_policy import ChatPolicy, RuntimeChatPolicy
from tests.conftest import ALICE, BOB
from tests.test_coverage import IDENTITY_SPELLINGS
from tests.test_coverage import archive as archive
from tests.test_coverage import identity_archive as identity_archive


def create_entries(store, rows):
    with store.messages() as conn:
        conn.execute(
            "CREATE TABLE undecryptable_messages (id TEXT,chat_jid TEXT,timestamp TEXT,reason TEXT,"
            "requested_at TEXT,recovered_at TEXT,PRIMARY KEY(id,chat_jid))"
        )
        conn.executemany("INSERT INTO undecryptable_messages VALUES(?,?,?,?,?,?)", rows)


@pytest.fixture
def unreadable(archive):
    create_entries(
        archive,
        [
            ("failed", ALICE, "2026-07-25 12:00:00+00:00", "decrypt_failed", None, None),
            ("requested", BOB, "2026-08-10 12:00:00+00:00", "unavailable", "2026-08-10", None),
            ("recovered", ALICE, "2026-07-26", "decrypt_failed", None, "2026-07-27"),
            ("m1", ALICE, "2026-07-26", "decrypt_failed", None, None),
        ],
    )
    return archive


def test_unreadable_scope_time_reason_and_requested(unreadable):
    result = whatsapp.coverage()
    block = result["undecryptable"]
    assert block["messages"] == 2
    assert block["requested"] == 1
    assert block["by_reason"] == {
        "unavailable": 1,
        "unavailable_view_once": 0,
        "decrypt_failed": 1,
        "decrypt_failed_hidden": 0,
    }
    assert block["first_time"].startswith("2026-07-25")
    assert block["last_time"].startswith("2026-08-10")
    assert block["by_chat"] == {ALICE: 1, BOB: 1}
    assert whatsapp.coverage(after="2026-07-01", before="2026-08-01")["undecryptable"]["messages"] == 1
    assert whatsapp.coverage(chat_jid=BOB)["undecryptable"]["requested"] == 1
    assert whatsapp.coverage(after="2026-08-11")["undecryptable"]["messages"] == 0
    assert "phone was asked for 1" in result["hint"]
    assert "stored at its original time" in result["hint"]


def test_unreadable_gaps_and_chat_sum(unreadable):
    result = whatsapp.coverage(after="2026-07-22", before="2026-08-11")
    containing = next(gap for gap in result["gaps"] if gap["from"].startswith("2026-07-22 08"))
    assert containing["undecryptable"] == 1
    assert sum(gap["undecryptable"] for gap in result["gaps"]) == 2
    items = []
    cursor = None
    while True:
        page = whatsapp.coverage(by_chat=True, limit=1, cursor=cursor)
        items.extend(page["items"])
        cursor = page["next_cursor"]
        if cursor is None:
            break
    assert sum(item["undecryptable"] for item in items) == whatsapp.coverage()["undecryptable"]["messages"]


def test_unreadable_policy_never_names_hidden_chat(unreadable, monkeypatch):
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([ALICE]))
    for by_chat in (False, True):
        result = whatsapp.coverage(by_chat=by_chat)
        assert result["undecryptable"]["messages"] == 1
        assert result["undecryptable"]["requested"] == 0
        assert BOB not in json.dumps(result)


def test_unreadable_runtime_policy(unreadable, monkeypatch):
    with unreadable.messages() as conn:
        conn.execute("CREATE TABLE runtime_settings(key TEXT PRIMARY KEY,value TEXT,updated_at TEXT,version INTEGER)")
        conn.execute("INSERT INTO runtime_settings VALUES('chats.allowed',?,'2026-09-01',1)", (json.dumps([ALICE]),))
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", RuntimeChatPolicy(ChatPolicy.unrestricted()))
    assert whatsapp.coverage()["undecryptable"]["by_chat"] == {ALICE: 1}


def test_unreadable_gap_counts_use_one_grouped_query(unreadable, monkeypatch):
    connect = whatsapp._connect_messages_db
    statements = []

    def traced():
        conn = connect()
        conn.set_trace_callback(statements.append)
        return conn

    monkeypatch.setattr(whatsapp, "_connect_messages_db", traced)
    assert len(whatsapp.coverage(gap_hours=1)["gaps"]) > 1
    assert sum("SELECT g.n,COUNT(u.id)" in sql for sql in statements) == 1


def test_unreadable_old_bridge_zero_shape_and_hint(archive):
    result = whatsapp.coverage()
    block = result["undecryptable"]
    assert block["messages"] == block["requested"] == 0
    assert block["first_time"] is block["last_time"] is None
    assert set(block["by_reason"].values()) == {0}
    assert block["by_chat"] == {}
    assert block["truncated"] is False
    assert all(gap["undecryptable"] == 0 for gap in result["gaps"])
    assert "could not be decrypted here" not in result["hint"]
    assert all(item["undecryptable"] == 0 for item in whatsapp.coverage(by_chat=True)["items"])


def test_unreadable_chat_breakdown_is_capped_and_omitted_on_pages(archive):
    limit = whatsapp.COVERAGE_DIAGNOSTIC_CHAT_LIMIT
    chats = [f"{120363000000000001 + i}@g.us" for i in range(limit + 1)]
    create_entries(
        archive,
        [("one", chat, "2026-07-25", "decrypt_failed", None, None) for chat in chats]
        + [("two", chats[0], "2026-07-25", "decrypt_failed", None, None)],
    )
    block = whatsapp.coverage()["undecryptable"]
    assert block["messages"] == limit + 2
    assert list(block["by_chat"]) == chats[:limit]
    assert block["by_chat"][chats[0]] == 2
    assert block["truncated"] is True
    items = []
    cursor = None
    while True:
        page = whatsapp.coverage(by_chat=True, limit=10, cursor=cursor)
        assert "by_chat" not in page["undecryptable"]
        assert "truncated" not in page["undecryptable"]
        items.extend(page["items"])
        cursor = page["next_cursor"]
        if cursor is None:
            break
    assert sum(item["undecryptable"] for item in items) == limit + 2


def test_unreadable_twins_deduplicate_and_page_once(identity_archive):
    create_entries(
        identity_archive,
        [
            ("same", jid, "2026-07-25", "decrypt_failed", "2026-07-26" if i else None, None)
            for i, jid in enumerate(IDENTITY_SPELLINGS)
        ],
    )
    for jid in IDENTITY_SPELLINGS:
        assert whatsapp.coverage(chat_jid=jid)["undecryptable"]["messages"] == 1
    assert whatsapp.coverage()["undecryptable"]["requested"] == 1
    items = whatsapp.coverage(by_chat=True)["items"]
    assert sum(row["undecryptable"] for row in items) == 1


@pytest.mark.parametrize("live_chat", IDENTITY_SPELLINGS)
def test_unreadable_restored_under_any_alias_is_not_counted(identity_archive, live_chat):
    create_entries(identity_archive, [("healed", IDENTITY_SPELLINGS[2], "2026-07-25", "decrypt_failed", None, None)])
    with identity_archive.messages() as conn:
        conn.execute("INSERT INTO messages(id,chat_jid,timestamp) VALUES('healed',?,'2026-07-25')", (live_chat,))
    assert whatsapp.coverage()["undecryptable"]["messages"] == 0


def test_unreadable_identity_uses_migration_ledger(identity_archive):
    lid, phone = IDENTITY_SPELLINGS[2], ALICE
    with identity_archive.whatsmeow() as conn:
        conn.execute("DELETE FROM whatsmeow_lid_map")
    with identity_archive.messages() as conn:
        conn.execute("CREATE TABLE lid_chat_migrations(lid_jid TEXT PRIMARY KEY,phone_jid TEXT)")
        conn.execute("INSERT INTO lid_chat_migrations VALUES (?,?)", (lid, phone))
    create_entries(
        identity_archive, [("same", jid, "2026-07-25", "decrypt_failed", None, None) for jid in (lid, phone)]
    )
    assert whatsapp.coverage()["undecryptable"]["messages"] == 1
    for jid in (lid, phone):
        assert sum(row["undecryptable"] for row in whatsapp.coverage(by_chat=True, chat_jid=jid)["items"]) == 1


def test_unreadable_only_chat_is_listed_without_database_writes(archive):
    chat = "5511777777777@s.whatsapp.net"
    create_entries(archive, [("only-evidence", chat, "2026-07-25", "decrypt_failed", None, None)])
    with archive.messages() as conn:
        before = conn.execute("SELECT COUNT(*) FROM chats").fetchone()[0]
        raw = conn.execute("SELECT * FROM undecryptable_messages").fetchall()
    items = whatsapp.coverage(by_chat=True)["items"]
    item = next(row for row in items if row["chat_jid"] == chat)
    assert item["messages"] == 0 and item["undecryptable"] == 1
    assert sum(row["undecryptable"] for row in items) == whatsapp.coverage()["undecryptable"]["messages"]
    with archive.messages() as conn:
        assert conn.execute("SELECT COUNT(*) FROM chats").fetchone()[0] == before
        assert conn.execute("SELECT * FROM undecryptable_messages").fetchall() == raw
