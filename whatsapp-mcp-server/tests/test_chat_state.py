"""Tests for phone chat state (archived, muted, muted_until, marked_unread) in MCP chat tools."""

from __future__ import annotations

import sqlite3
import time
from datetime import UTC, datetime

import pytest

import main
import whatsapp
from errors import ToolError
from tests.conftest import MESSAGES_SCHEMA

ALICE = "5511999999999@s.whatsapp.net"
BOB = "5511888888888@s.whatsapp.net"
CAROL = "5511777777777@s.whatsapp.net"
DAVE = "5511666666666@s.whatsapp.net"
GROUP = "120363000000000001@g.us"
BOB_LID = "100000000000001@lid"

CHAT_STATE_ALTER = """
ALTER TABLE chats ADD COLUMN last_read_time TIMESTAMP;
ALTER TABLE chats ADD COLUMN archived BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE chats ADD COLUMN archived_updated_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chats ADD COLUMN muted_until INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chats ADD COLUMN muted_updated_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chats ADD COLUMN marked_unread BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE chats ADD COLUMN marked_unread_updated_at INTEGER NOT NULL DEFAULT 0;
"""


@pytest.fixture
def chat_state_db(tmp_path, monkeypatch):
    path = tmp_path / "messages.db"
    future_ts = int(time.time()) + 7200
    expired_ts = int(time.time()) - 7200
    with sqlite3.connect(path) as conn:
        conn.executescript(MESSAGES_SCHEMA)
        conn.executescript(CHAT_STATE_ALTER)
        conn.executemany(
            """
            INSERT INTO chats (
                jid, name, last_message_time, last_read_time,
                archived, archived_updated_at,
                muted_until, muted_updated_at,
                marked_unread, marked_unread_updated_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            """,
            [
                # Active, unmuted, explicitly marked unread
                (ALICE, "Alice", "2026-09-04 12:00:00+00:00", "2026-09-04 12:00:00+00:00", 0, 100, 0, 100, 1, 200),
                # Archived, muted indefinitely (-1)
                (BOB, "Bob", "2026-09-04 11:00:00+00:00", "2026-09-04 11:00:00+00:00", 1, 300, -1, 300, 0, 0),
                # Active, muted until finite future timestamp
                (CAROL, "Carol", "2026-09-04 10:00:00+00:00", None, 0, 0, future_ts, 400, 0, 0),
                # Archived, expired mute timestamp (must report muted=False, muted_until=None)
                (DAVE, "Dave", "2026-09-04 09:00:00+00:00", None, 1, 500, expired_ts, 500, 1, 500),
                # Group, active, muted indefinitely
                (GROUP, "Team", "2026-09-04 08:00:00+00:00", None, 0, 0, -1, 600, 0, 0),
            ],
        )
        conn.executemany(
            """
            INSERT INTO messages (id, chat_jid, sender, sender_server, content, timestamp, is_from_me)
            VALUES (?, ?, ?, 's.whatsapp.net', ?, ?, 0)
            """,
            [
                ("m1", ALICE, "5511999999999", "hi from alice", "2026-09-04 12:00:00+00:00"),
                ("m2", BOB, "5511888888888", "hi from bob", "2026-09-04 11:00:00+00:00"),
                ("m3", CAROL, "5511777777777", "hi from carol", "2026-09-04 10:00:00+00:00"),
                ("m4", DAVE, "5511666666666", "hi from dave", "2026-09-04 09:00:00+00:00"),
                ("m5", GROUP, "5511999999999", "hi from team", "2026-09-04 08:00:00+00:00"),
            ],
        )
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(path))
    monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(tmp_path / "missing-whatsapp.db"))
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()
    yield path, future_ts
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()


def test_chat_state_fields_across_all_chat_tools(chat_state_db):
    _path, future_ts = chat_state_db
    expected_future_iso = datetime.fromtimestamp(future_ts, UTC).isoformat()

    rows = {row["jid"]: row for row in whatsapp.list_chats(limit=20)}
    assert rows[ALICE]["archived"] is False
    assert rows[ALICE]["muted"] is False
    assert rows[ALICE]["muted_until"] is None
    assert rows[ALICE]["marked_unread"] is True

    assert rows[BOB]["archived"] is True
    assert rows[BOB]["muted"] is True
    assert rows[BOB]["muted_until"] is None
    assert rows[BOB]["marked_unread"] is False

    assert rows[CAROL]["archived"] is False
    assert rows[CAROL]["muted"] is True
    assert rows[CAROL]["muted_until"] == expected_future_iso
    assert rows[CAROL]["marked_unread"] is False

    assert rows[DAVE]["archived"] is True
    assert rows[DAVE]["muted"] is False
    assert rows[DAVE]["muted_until"] is None
    assert rows[DAVE]["marked_unread"] is True

    # get_chat returns the same state fields.
    bob = main.get_chat(BOB)
    assert (
        bob["archived"] is True
        and bob["muted"] is True
        and bob["muted_until"] is None
        and bob["marked_unread"] is False
    )

    # get_direct_chat_by_contact returns the same state fields.
    carol = main.get_direct_chat_by_contact("5511777777777")
    assert carol["archived"] is False and carol["muted"] is True and carol["muted_until"] == expected_future_iso

    # get_contact_chats returns state fields for both direct chat and shared group.
    alice_chats = {row["jid"]: row for row in main.get_contact_chats(ALICE)["items"]}
    assert alice_chats[ALICE]["marked_unread"] is True
    assert alice_chats[GROUP]["muted"] is True and alice_chats[GROUP]["muted_until"] is None

    # list_unanswered exposes the same state fields on chat rows.
    unanswered = {row["jid"]: row for row in main.list_unanswered(limit=20)["items"]}
    assert unanswered[BOB]["archived"] is True and unanswered[BOB]["muted"] is True
    assert unanswered[CAROL]["muted_until"] == expected_future_iso
    assert unanswered[ALICE]["marked_unread"] is True


def test_list_chats_archived_filter_pagination_and_count(chat_state_db):
    # Default (archived=None) preserves backward compatibility and returns all chats.
    all_chats = main.list_chats(limit=20)
    assert [c["jid"] for c in all_chats["items"]] == [ALICE, BOB, CAROL, DAVE, GROUP]
    assert main.list_chats(count_only=True) == {"count": 5}

    # archived=False hides archived chats.
    active = main.list_chats(limit=20, archived=False)
    assert [c["jid"] for c in active["items"]] == [ALICE, CAROL, GROUP]
    assert main.list_chats(count_only=True, archived=False) == {"count": 3}

    # archived=True returns only archived chats.
    archived = main.list_chats(limit=20, archived=True)
    assert [c["jid"] for c in archived["items"]] == [BOB, DAVE]
    assert main.list_chats(count_only=True, archived=True) == {"count": 2}

    # Cursor pagination composes cleanly with archived filter.
    p1 = main.list_chats(limit=1, archived=True)
    assert [c["jid"] for c in p1["items"]] == [BOB] and p1["has_more"] is True
    p2 = main.list_chats(limit=1, archived=True, cursor=p1["next_cursor"])
    assert [c["jid"] for c in p2["items"]] == [DAVE] and p2["has_more"] is False

    # Compact reads: fields projection + omit_nulls work on the new keys.
    projected = main.list_chats(
        limit=20,
        archived=True,
        fields=["jid", "archived", "muted", "muted_until", "marked_unread"],
        omit_nulls=True,
    )["items"]
    assert projected == [
        {"jid": BOB, "archived": True, "muted": True},
        {"jid": DAVE, "archived": True, "marked_unread": True},
    ]

    # Non-boolean archived raises invalid_argument in whatsapp layer.
    with pytest.raises(ToolError) as exc_info:
        whatsapp.list_chats(archived="yes")  # type: ignore[arg-type]
    assert exc_info.value.code == "invalid_argument"


def test_older_schema_without_chat_state_columns(tmp_path, monkeypatch):
    path = tmp_path / "legacy-messages.db"
    with sqlite3.connect(path) as conn:
        conn.executescript(MESSAGES_SCHEMA)
        conn.execute(
            "INSERT INTO chats (jid, name, last_message_time) VALUES (?, 'Alice', '2026-09-04 10:00:00')", (ALICE,)
        )
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES ('m1', ?, '5511999999999', 'hi', '2026-09-04 10:00:00', 0)",
            (ALICE,),
        )
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(path))
    monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(tmp_path / "missing-whatsapp.db"))
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()

    try:
        rows = main.list_chats(limit=10)["items"]
        assert len(rows) == 1
        row = rows[0]
        assert row["archived"] is False
        assert row["muted"] is False
        assert row["muted_until"] is None
        assert row["marked_unread"] is False

        assert main.list_chats(archived=False)["items"][0]["jid"] == ALICE
        assert main.list_chats(archived=True)["items"] == []
        assert main.list_chats(count_only=True, archived=False) == {"count": 1}
        assert main.list_chats(count_only=True, archived=True) == {"count": 0}

        direct = main.get_direct_chat_by_contact("5511999999999")
        assert direct["archived"] is False and direct["muted"] is False and direct["marked_unread"] is False
        contact_chats = main.get_contact_chats(ALICE)["items"]
        assert contact_chats[0]["archived"] is False and contact_chats[0]["muted"] is False
        single = main.get_chat(ALICE)
        assert single["archived"] is False and single["muted"] is False
    finally:
        whatsapp._reset_schema_cache()
        whatsapp._reset_name_cache()


def test_chat_twins_merge_state_and_archived_filter(tmp_path, monkeypatch):
    mdb = tmp_path / "messages.db"
    wdb = tmp_path / "whatsapp.db"
    with sqlite3.connect(wdb) as conn:
        conn.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT)")
        conn.execute(
            "CREATE TABLE whatsmeow_contacts (their_jid TEXT PRIMARY KEY, first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT)"
        )
        conn.execute("INSERT INTO whatsmeow_lid_map VALUES ('100000000000001', '5511888888888')")
    with sqlite3.connect(mdb) as conn:
        conn.executescript(MESSAGES_SCHEMA)
        conn.executescript(CHAT_STATE_ALTER)
        conn.executemany(
            """
            INSERT INTO chats (
                jid, name, last_message_time,
                archived, archived_updated_at,
                muted_until, muted_updated_at,
                marked_unread, marked_unread_updated_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
            """,
            [
                # Listed phone row has newer message, older unarchived state, newer muted state
                (BOB, "Bob", "2026-09-04 12:00:00+00:00", 0, 100, -1, 500, 0, 100),
                # Hidden LID twin has newer archived=1 and marked_unread=1, older unmuted state
                (BOB_LID, "Bob", "2026-09-04 11:00:00+00:00", 1, 400, 0, 200, 1, 400),
                # Unrelated active chat
                (ALICE, "Alice", "2026-09-04 10:00:00+00:00", 0, 0, 0, 0, 0, 0),
            ],
        )
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, 'hi', ?, 0)",
            [
                ("m1", BOB, "5511888888888", "2026-09-04 12:00:00+00:00"),
                ("m2", BOB_LID, "100000000000001", "2026-09-04 11:00:00+00:00"),
                ("m3", ALICE, "5511999999999", "2026-09-04 10:00:00+00:00"),
            ],
        )

    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(mdb))
    monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(wdb))
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()

    try:
        merged = main.get_chat(BOB)
        assert merged["archived"] is True
        assert merged["muted"] is True
        assert merged["muted_until"] is None
        assert merged["marked_unread"] is True

        # list_chats(archived=...) and count_only honor the merged twin state.
        assert [c["jid"] for c in main.list_chats(archived=True)["items"]] == [BOB]
        assert main.list_chats(count_only=True, archived=True) == {"count": 1}
        assert [c["jid"] for c in main.list_chats(archived=False)["items"]] == [ALICE]
        assert main.list_chats(count_only=True, archived=False) == {"count": 1}
    finally:
        whatsapp._reset_schema_cache()
        whatsapp._reset_name_cache()


def test_wal_chat_state_migration_becomes_visible(tmp_path, monkeypatch):
    path = tmp_path / "wal-messages.db"
    writer = sqlite3.connect(path)
    try:
        writer.executescript(MESSAGES_SCHEMA)
        writer.execute("PRAGMA journal_mode=WAL")
        writer.execute("PRAGMA wal_autocheckpoint=0")
        writer.execute(
            "INSERT INTO chats (jid, name, last_message_time) VALUES (?, 'Alice', '2026-09-04 10:00:00')", (ALICE,)
        )
        writer.commit()
        writer.execute("PRAGMA wal_checkpoint(TRUNCATE)")

        monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(path))
        monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(tmp_path / "missing-whatsapp.db"))
        whatsapp._reset_schema_cache()
        whatsapp._reset_name_cache()

        before = main.get_chat(ALICE)
        assert before["archived"] is False and before["muted"] is False and before["marked_unread"] is False

        writer.executescript(CHAT_STATE_ALTER)
        writer.execute(
            "UPDATE chats SET archived = 1, archived_updated_at = 100, muted_until = -1, muted_updated_at = 100, marked_unread = 1, marked_unread_updated_at = 100 WHERE jid = ?",
            (ALICE,),
        )
        writer.commit()

        after = main.get_chat(ALICE)
        assert after["archived"] is True
        assert after["muted"] is True
        assert after["muted_until"] is None
        assert after["marked_unread"] is True
    finally:
        writer.close()
        whatsapp._reset_schema_cache()
        whatsapp._reset_name_cache()


def test_list_chats_archived_sort_by_name_under_sqlite_999_variable_limit(tmp_path, monkeypatch):
    mdb = tmp_path / "messages.db"
    wdb = tmp_path / "whatsapp.db"
    pair_count = 150
    with sqlite3.connect(wdb) as conn:
        conn.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT)")
        conn.execute(
            "CREATE TABLE whatsmeow_contacts (their_jid TEXT PRIMARY KEY, first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT)"
        )
        conn.executemany(
            "INSERT INTO whatsmeow_lid_map VALUES (?, ?)",
            [(str(100000000000100 + idx), f"5511{60000000 + idx:08d}") for idx in range(pair_count)],
        )
    with sqlite3.connect(mdb) as conn:
        conn.executescript(MESSAGES_SCHEMA)
        conn.executescript(CHAT_STATE_ALTER)
        chat_rows = []
        msg_rows = []
        for idx in range(pair_count):
            phone = f"5511{60000000 + idx:08d}"
            phone_jid = f"{phone}@s.whatsapp.net"
            lid = str(100000000000100 + idx)
            lid_jid = f"{lid}@lid"
            ts_phone = f"2026-09-04 12:{idx // 60:02d}:{idx % 60:02d}+00:00"
            ts_lid = f"2026-09-04 11:{idx // 60:02d}:{idx % 60:02d}+00:00"
            # Alternate flipped archived overrides so both include and exclude lists are large.
            if idx % 2 == 0:
                # Listed phone row unarchived (older), hidden LID twin archived (newer) -> merged archived=True
                chat_rows.append((phone_jid, f"Contact {idx:03d}", ts_phone, 0, 100, 0, 0, 0, 0))
                chat_rows.append((lid_jid, f"Contact {idx:03d}", ts_lid, 1, 400, 0, 0, 0, 0))
            else:
                # Listed phone row archived (older), hidden LID twin unarchived (newer) -> merged archived=False
                chat_rows.append((phone_jid, f"Contact {idx:03d}", ts_phone, 1, 100, 0, 0, 0, 0))
                chat_rows.append((lid_jid, f"Contact {idx:03d}", ts_lid, 0, 400, 0, 0, 0, 0))
            msg_rows.append((f"mp-{idx}", phone_jid, phone, "hi", ts_phone, 0))
            msg_rows.append((f"ml-{idx}", lid_jid, lid, "hi", ts_lid, 0))
        conn.executemany(
            """
            INSERT INTO chats (
                jid, name, last_message_time,
                archived, archived_updated_at,
                muted_until, muted_updated_at,
                marked_unread, marked_unread_updated_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
            """,
            chat_rows,
        )
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, ?, ?, ?)",
            msg_rows,
        )

    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(mdb))
    monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(wdb))
    original_connect = whatsapp._connect_messages_db

    def connect_with_999_limit():
        conn = original_connect()
        conn.setlimit(sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, 999)
        return conn

    monkeypatch.setattr(whatsapp, "_connect_messages_db", connect_with_999_limit)
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()

    try:
        for query in (None, "Contact"):
            for want_archived in (True, False):
                found = []
                cursor = None
                while True:
                    page = whatsapp.list_chats_page(
                        sort_by="name",
                        archived=want_archived,
                        query=query,
                        limit=60,
                        cursor=cursor,
                    )
                    found.extend(page.items)
                    if not page.has_more:
                        break
                    cursor = page.next_cursor
                assert found
                assert all(row["archived"] is want_archived for row in found)
                assert whatsapp.count_chats(query=query, archived=want_archived) == len(found)
    finally:
        whatsapp._reset_schema_cache()
        whatsapp._reset_name_cache()


def test_chat_twins_mute_tie_breaking_indefinite_beats_finite(tmp_path, monkeypatch):
    future_early = int(time.time()) + 3600
    future_late = int(time.time()) + 7200
    expired = int(time.time()) - 3600

    # Unit check of _merge_mute_state tie-breaking semantics.
    assert whatsapp._merge_mute_state(future_late, 0, -1, 0) == (-1, 0)
    assert whatsapp._merge_mute_state(-1, 0, future_late, 0) == (-1, 0)
    assert whatsapp._merge_mute_state(expired, 500, -1, 500) == (-1, 500)
    assert whatsapp._merge_mute_state(future_early, 500, future_late, 500) == (future_late, 500)
    assert whatsapp._merge_mute_state(expired, 0, future_early, 0) == (future_early, 0)
    assert whatsapp._merge_mute_state(0, 0, future_early, 0) == (future_early, 0)
    assert whatsapp._merge_mute_state(-1, 500, 0, 900) == (0, 900)

    # End-to-end twin merging on tied/zero muted_updated_at.
    mdb = tmp_path / "messages.db"
    wdb = tmp_path / "whatsapp.db"
    carol_lid = "100000000000002@lid"
    dave_lid = "100000000000003@lid"
    with sqlite3.connect(wdb) as conn:
        conn.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT)")
        conn.execute(
            "CREATE TABLE whatsmeow_contacts (their_jid TEXT PRIMARY KEY, first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT)"
        )
        conn.executemany(
            "INSERT INTO whatsmeow_lid_map VALUES (?, ?)",
            [
                ("100000000000001", "5511888888888"),
                ("100000000000002", "5511777777777"),
                ("100000000000003", "5511666666666"),
            ],
        )
    with sqlite3.connect(mdb) as conn:
        conn.executescript(MESSAGES_SCHEMA)
        conn.executescript(CHAT_STATE_ALTER)
        conn.executemany(
            """
            INSERT INTO chats (
                jid, name, last_message_time,
                archived, archived_updated_at,
                muted_until, muted_updated_at,
                marked_unread, marked_unread_updated_at
            ) VALUES (?, ?, ?, 0, 0, ?, ?, 0, 0)
            """,
            [
                # Bob: listed phone has finite mute, hidden LID has indefinite (-1) at tied ts=0 -> indefinite wins.
                (BOB, "Bob", "2026-09-04 12:00:00+00:00", future_late, 0),
                (BOB_LID, "Bob", "2026-09-04 11:00:00+00:00", -1, 0),
                # Carol: listed phone has expired mute, hidden LID has future mute at tied ts=500 -> future wins.
                (CAROL, "Carol", "2026-09-04 12:00:00+00:00", expired, 500),
                (carol_lid, "Carol", "2026-09-04 11:00:00+00:00", future_late, 500),
                # Dave: listed phone has newer unmute (ts=900), hidden LID has older indefinite (-1, ts=500) -> unmuted wins.
                (DAVE, "Dave", "2026-09-04 12:00:00+00:00", 0, 900),
                (dave_lid, "Dave", "2026-09-04 11:00:00+00:00", -1, 500),
            ],
        )
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, 'hi', ?, 0)",
            [
                ("mb1", BOB, "5511888888888", "2026-09-04 12:00:00+00:00"),
                ("mb2", BOB_LID, "100000000000001", "2026-09-04 11:00:00+00:00"),
                ("mc1", CAROL, "5511777777777", "2026-09-04 12:00:00+00:00"),
                ("mc2", carol_lid, "100000000000002", "2026-09-04 11:00:00+00:00"),
                ("md1", DAVE, "5511666666666", "2026-09-04 12:00:00+00:00"),
                ("md2", dave_lid, "100000000000003", "2026-09-04 11:00:00+00:00"),
            ],
        )

    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(mdb))
    monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(wdb))
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()

    try:
        bob = main.get_chat(BOB)
        assert bob["muted"] is True and bob["muted_until"] is None

        carol = main.get_chat(CAROL)
        assert carol["muted"] is True and carol["muted_until"] == datetime.fromtimestamp(future_late, UTC).isoformat()

        dave = main.get_chat(DAVE)
        assert dave["muted"] is False and dave["muted_until"] is None
    finally:
        whatsapp._reset_schema_cache()
        whatsapp._reset_name_cache()
