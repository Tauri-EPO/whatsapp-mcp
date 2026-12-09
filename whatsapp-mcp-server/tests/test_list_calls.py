"""Tests for the read-only list_calls tool and whatsapp.list_calls query helper."""

from __future__ import annotations

import json
import sqlite3
from typing import Any

import pytest

import main
import tool_policy
import whatsapp
from chat_policy import ChatPolicy
from errors import ToolError
from tests.conftest import ALICE, BOB, BOB_LID, BOB_PN, FAMILY
from tool_policy import ToolPolicy
from untrusted import NAME_MAX_CHARS, OPEN_TAG, WRAP_ENV

CALLS_SCHEMA = """
CREATE TABLE calls (
    call_id TEXT,
    chat_jid TEXT,
    from_jid TEXT,
    timestamp TIMESTAMP,
    is_from_me BOOLEAN,
    call_type TEXT,
    is_group BOOLEAN,
    result TEXT,
    duration_sec INTEGER,
    ended_at TIMESTAMP,
    reason TEXT,
    source TEXT NOT NULL DEFAULT 'live',
    PRIMARY KEY (call_id, chat_jid)
);
"""

CALLS_SCHEMA_LEGACY = """
CREATE TABLE calls (
    call_id TEXT,
    chat_jid TEXT,
    from_jid TEXT,
    timestamp TIMESTAMP,
    is_from_me BOOLEAN,
    call_type TEXT,
    is_group BOOLEAN,
    result TEXT,
    duration_sec INTEGER,
    ended_at TIMESTAMP,
    reason TEXT,
    PRIMARY KEY (call_id, chat_jid)
);
"""

BOB_LID_JID = f"{BOB_LID}@lid"
CAROL_JID = "5521777777777@s.whatsapp.net"
UNKNOWN_JID = "5511777777777@s.whatsapp.net"
OTHER_GROUP = "120363000000000002@g.us"
BR_SHORT = "558877776666"
BR_LONG = "5588977776666"
BR_SHORT_JID = f"{BR_SHORT}@s.whatsapp.net"
BR_LONG_JID = f"{BR_LONG}@s.whatsapp.net"
BR_LID = "100000000000007"
BR_LID_JID = f"{BR_LID}@lid"


@pytest.fixture(autouse=True)
def _no_bridge_http(monkeypatch):
    monkeypatch.setattr(whatsapp.bridge_http, "get", lambda *a, **kw: pytest.fail("list_calls must not call bridge"))
    monkeypatch.setattr(whatsapp.bridge_http, "post", lambda *a, **kw: pytest.fail("list_calls must not call bridge"))


@pytest.fixture
def calls_db(paired_dbs):
    with paired_dbs.messages() as conn:
        conn.executescript(CALLS_SCHEMA)
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()
    return paired_dbs


def _insert_call(
    store,
    call_id: str,
    chat_jid: str,
    *,
    from_jid: str | None = None,
    timestamp: str | None = "2026-09-04 12:00:00+00:00",
    is_from_me: bool = False,
    call_type: str = "voice",
    is_group: bool = False,
    result: str = "ended",
    duration_sec: int | None = None,
    ended_at: str | None = None,
    reason: str | None = None,
    source: str | None = "live",
) -> None:
    with store.messages() as conn:
        if source is None:
            conn.execute(
                "INSERT INTO calls "
                "(call_id, chat_jid, from_jid, timestamp, is_from_me, call_type, is_group, "
                "result, duration_sec, ended_at, reason) "
                "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
                (
                    call_id,
                    chat_jid,
                    from_jid if from_jid is not None else chat_jid,
                    timestamp,
                    int(is_from_me),
                    call_type,
                    int(is_group),
                    result,
                    duration_sec,
                    ended_at,
                    reason,
                ),
            )
        else:
            conn.execute(
                "INSERT INTO calls "
                "(call_id, chat_jid, from_jid, timestamp, is_from_me, call_type, is_group, "
                "result, duration_sec, ended_at, reason, source) "
                "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
                (
                    call_id,
                    chat_jid,
                    from_jid if from_jid is not None else chat_jid,
                    timestamp,
                    int(is_from_me),
                    call_type,
                    int(is_group),
                    result,
                    duration_sec,
                    ended_at,
                    reason,
                    source,
                ),
            )


def _allow(monkeypatch, *entries: str) -> None:
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries(list(entries)))


class TestOrderingAndPagination:
    def test_newest_first_with_deterministic_tiebreak_and_pages(self, calls_db):
        _insert_call(calls_db, "c1", ALICE, timestamp="2026-09-04 09:00:00+00:00")
        _insert_call(calls_db, "c2", ALICE, timestamp="2026-09-04 11:00:00+00:00")
        _insert_call(calls_db, "c3", BOB, timestamp="2026-09-04 11:00:00+00:00")
        _insert_call(calls_db, "c4", ALICE, timestamp="2026-09-04 13:00:00+00:00")
        _insert_call(calls_db, "c0", ALICE, timestamp=None)

        p0 = main.list_calls(limit=2, page=0)
        assert [r["call_id"] for r in p0["items"]] == ["c4", "c3"]
        assert p0["has_more"] is True and p0["next_cursor"]

        p1 = main.list_calls(limit=2, page=1)
        assert [r["call_id"] for r in p1["items"]] == ["c2", "c1"]
        assert p1["has_more"] is True

        p2 = main.list_calls(limit=2, page=2)
        assert [r["call_id"] for r in p2["items"]] == ["c0"]
        assert p2["has_more"] is False and p2["next_cursor"] is None

    def test_cursor_walk_is_complete_and_survives_new_calls(self, calls_db):
        for i in range(7):
            _insert_call(calls_db, f"call-{i:02d}", ALICE, timestamp=f"2026-09-04 10:{i // 2:02d}:00+00:00")
        _insert_call(calls_db, "call-null-a", ALICE, timestamp=None)
        _insert_call(calls_db, "call-null-b", ALICE, timestamp=None)

        seen: list[str] = []
        cursor = None
        pages = 0
        while True:
            page = main.list_calls(limit=3, cursor=cursor)
            pages += 1
            if pages == 1:
                _insert_call(calls_db, "call-late", ALICE, timestamp="2026-09-05 00:00:00+00:00")
            seen.extend(row["call_id"] for row in page["items"])
            if not page["has_more"]:
                assert page["next_cursor"] is None
                break
            cursor = page["next_cursor"]
            assert pages < 20

        assert len(seen) == 9 and len(set(seen)) == 9
        assert "call-late" not in seen
        assert seen[-2:] == ["call-null-b", "call-null-a"]

    def test_limit_and_page_validation(self, calls_db):
        assert main.list_calls(limit=0)["error"]["code"] == "invalid_argument"
        assert main.list_calls(limit=-1)["error"]["code"] == "invalid_argument"
        assert main.list_calls(page=-1)["error"]["code"] == "invalid_argument"
        assert main.list_calls(cursor="not-a-cursor")["error"]["code"] == "invalid_argument"
        chats_cursor = whatsapp.list_chats_page(limit=1).next_cursor
        assert main.list_calls(cursor=chats_cursor)["error"]["code"] == "invalid_argument"
        # Oversized limit clamps to CALLS_MAX_LIMIT rather than failing.
        _insert_call(calls_db, "c1", ALICE)
        assert len(whatsapp.list_calls(limit=9999)) == 1


class TestSourceAndDurationSemantics:
    def test_call_log_exposes_talk_duration_and_live_omits_ring_time(self, calls_db):
        _insert_call(
            calls_db,
            "live-1",
            ALICE,
            from_jid=ALICE,
            timestamp="2026-09-04 10:00:00+00:00",
            is_from_me=False,
            call_type="voice",
            result="missed",
            duration_sec=28,
            ended_at="2026-09-04 10:00:28+00:00",
            reason="timeout",
            source="live",
        )
        _insert_call(
            calls_db,
            "log-1",
            ALICE,
            from_jid=ALICE,
            timestamp="2026-09-04 11:00:00+00:00",
            is_from_me=True,
            call_type="video",
            result="ended",
            duration_sec=185,
            ended_at="2026-09-04 11:03:05+00:00",
            reason="",
            source="call_log",
        )
        _insert_call(
            calls_db,
            "log-zero",
            ALICE,
            from_jid=ALICE,
            timestamp="2026-09-04 12:00:00+00:00",
            is_from_me=True,
            call_type="voice",
            result="unanswered",
            duration_sec=0,
            ended_at=None,
            source="call_log",
        )

        rows = {row["call_id"]: row for row in whatsapp.list_calls()}

        live = rows["live-1"]
        assert live["source"] == "live"
        assert live["duration_sec"] is None
        assert live["ended_at"] is None
        assert live["reason"] == "timeout"
        assert live["is_from_me"] is False
        assert live["call_type"] == "voice"
        assert live["timestamp"] == "2026-09-04T10:00:00+00:00"

        log = rows["log-1"]
        assert log["source"] == "call_log"
        assert log["duration_sec"] == 185
        assert log["ended_at"] == "2026-09-04T11:03:05+00:00"
        assert log["reason"] is None
        assert log["is_from_me"] is True
        assert log["call_type"] == "video"

        log_zero = rows["log-zero"]
        assert log_zero["source"] == "call_log"
        assert log_zero["duration_sec"] == 0
        assert log_zero["ended_at"] is None


class TestFilters:
    def test_jid_matches_phone_lid_twins_brazilian_ninth_digit_and_groups(self, calls_db):
        with calls_db.whatsmeow() as conn:
            conn.execute("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", (BR_LID, BR_SHORT))
        with calls_db.messages() as conn:
            conn.execute(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
                (BR_SHORT_JID, "Clinic", "2026-09-04 10:00:00"),
            )
        whatsapp._reset_name_cache()

        _insert_call(calls_db, "alice-1", ALICE, timestamp="2026-09-04 10:00:00+00:00")
        _insert_call(calls_db, "bob-phone", BOB, timestamp="2026-09-04 10:05:00+00:00")
        _insert_call(calls_db, "bob-lid", BOB_LID_JID, from_jid=BOB_LID_JID, timestamp="2026-09-04 10:10:00+00:00")
        _insert_call(
            calls_db,
            "grp-bob",
            FAMILY,
            from_jid=BOB_LID_JID,
            is_group=True,
            timestamp="2026-09-04 10:15:00+00:00",
        )
        _insert_call(calls_db, "br-short", BR_SHORT_JID, timestamp="2026-09-04 10:20:00+00:00")
        _insert_call(calls_db, "br-lid", BR_LID_JID, from_jid=BR_LID_JID, timestamp="2026-09-04 10:25:00+00:00")

        # Bare phone number matches Alice.
        assert [r["call_id"] for r in whatsapp.list_calls(jid="5511999999999")] == ["alice-1"]
        assert [r["call_id"] for r in whatsapp.list_calls(jid=ALICE)] == ["alice-1"]

        # Bob queried by bare number, phone JID, or LID JID finds phone, LID, and group-started calls.
        for asked in (BOB_PN, BOB, BOB_LID_JID):
            rows = whatsapp.list_calls(jid=asked)
            assert [r["call_id"] for r in rows] == ["grp-bob", "bob-lid", "bob-phone"], asked
            # LID-stored rows resolve to Bob's phone JID in output.
            by_id = {r["call_id"]: r for r in rows}
            assert by_id["bob-lid"]["chat_jid"] == BOB
            assert by_id["bob-lid"]["from_jid"] == BOB
            assert by_id["grp-bob"]["chat_jid"] == FAMILY
            assert by_id["grp-bob"]["from_jid"] == BOB

        # Brazilian mobile matches with or without ninth digit, and its LID twin.
        for asked in (BR_SHORT, BR_LONG, BR_SHORT_JID, BR_LONG_JID, BR_LID_JID):
            rows = whatsapp.list_calls(jid=asked)
            assert [r["call_id"] for r in rows] == ["br-lid", "br-short"], asked
            assert rows[0]["chat_jid"] == BR_SHORT_JID
            assert rows[0]["contact_name"] == "Clinic"

        # Group JID matches group calls only.
        grp_rows = whatsapp.list_calls(jid=FAMILY)
        assert [r["call_id"] for r in grp_rows] == ["grp-bob"]
        assert grp_rows[0]["is_group"] is True
        assert grp_rows[0]["contact_name"] == "Family"

        # Joined or malformed JIDs are rejected.
        assert main.list_calls(jid=f"{ALICE},{BOB}")["error"]["code"] == "invalid_argument"
        assert main.list_calls(jid=f"{ALICE}@lid")["error"]["code"] == "invalid_argument"

    def test_after_and_before_with_mixed_offsets_and_utc(self, calls_db):
        # 11:00-03:00 == 14:00Z (newest); 13:00+00:00 == 13:00Z; 14:00+02:00 == 12:00Z (oldest).
        _insert_call(calls_db, "t-minus3", ALICE, timestamp="2026-09-04 11:00:00-03:00")
        _insert_call(calls_db, "t-utc", ALICE, timestamp="2026-09-04 13:00:00+00:00")
        _insert_call(calls_db, "t-plus2", ALICE, timestamp="2026-09-04 14:00:00+02:00")

        # Sorted by real UTC instant, not wall-clock text.
        all_rows = whatsapp.list_calls()
        assert [r["call_id"] for r in all_rows] == ["t-minus3", "t-utc", "t-plus2"]
        assert [r["timestamp"] for r in all_rows] == [
            "2026-09-04T14:00:00+00:00",
            "2026-09-04T13:00:00+00:00",
            "2026-09-04T12:00:00+00:00",
        ]

        # Exclusive naive UTC bounds.
        assert [r["call_id"] for r in whatsapp.list_calls(after="2026-09-04T13:00:00")] == ["t-minus3"]
        assert [r["call_id"] for r in whatsapp.list_calls(before="2026-09-04T13:00:00")] == ["t-plus2"]
        # Offset-aware bound (09:30-03:00 == 12:30Z, 10:30-03:00 == 13:30Z).
        assert [
            r["call_id"]
            for r in whatsapp.list_calls(after="2026-09-04T09:30:00-03:00", before="2026-09-04T10:30:00-03:00")
        ] == ["t-utc"]

        assert main.list_calls(after="not-a-date")["error"]["code"] == "invalid_argument"
        assert main.list_calls(before="2026-99-99")["error"]["code"] == "invalid_argument"

    def test_result_and_call_type_filters(self, calls_db):
        _insert_call(
            calls_db, "v-missed", ALICE, call_type="voice", result="missed", timestamp="2026-09-04 10:00:00+00:00"
        )
        _insert_call(
            calls_db, "a-ended", ALICE, call_type="audio", result="ended", timestamp="2026-09-04 10:05:00+00:00"
        )
        _insert_call(
            calls_db, "vid-rej", ALICE, call_type="video", result="rejected", timestamp="2026-09-04 10:10:00+00:00"
        )

        assert [r["call_id"] for r in whatsapp.list_calls(result="missed")] == ["v-missed"]
        assert [r["call_id"] for r in whatsapp.list_calls(result="REJECTED")] == ["vid-rej"]
        assert [r["call_id"] for r in whatsapp.list_calls(call_type="video")] == ["vid-rej"]
        # Both "voice" and "audio" match voice/audio calls.
        assert [r["call_id"] for r in whatsapp.list_calls(call_type="voice")] == ["a-ended", "v-missed"]
        assert [r["call_id"] for r in whatsapp.list_calls(call_type="audio")] == ["a-ended", "v-missed"]

        assert main.list_calls(result="bogus")["error"]["code"] == "invalid_argument"
        assert main.list_calls(call_type="fax")["error"]["code"] == "invalid_argument"


class TestSchemaTolerance:
    def test_missing_calls_table_returns_empty_and_recovers_after_migration(self, paired_dbs):
        assert main.list_calls() == {"items": [], "next_cursor": None, "has_more": False}
        assert whatsapp.list_calls() == []

        with paired_dbs.messages() as conn:
            conn.executescript(CALLS_SCHEMA)
        _insert_call(
            paired_dbs, "after-ddl", ALICE, source="call_log", duration_sec=42, ended_at="2026-09-04 12:00:42+00:00"
        )

        rows = whatsapp.list_calls()
        assert len(rows) == 1
        assert rows[0]["call_id"] == "after-ddl"
        assert rows[0]["duration_sec"] == 42

    def test_legacy_calls_table_without_source_column(self, paired_dbs):
        with paired_dbs.messages() as conn:
            conn.executescript(CALLS_SCHEMA_LEGACY)
        _insert_call(
            paired_dbs,
            "legacy-1",
            ALICE,
            duration_sec=19,
            ended_at="2026-09-04 12:00:19+00:00",
            reason="timeout",
            source=None,
        )

        rows = whatsapp.list_calls()
        assert len(rows) == 1
        row = rows[0]
        assert row["call_id"] == "legacy-1"
        assert row["source"] == "live"
        assert row["duration_sec"] is None
        assert row["ended_at"] is None
        assert row["reason"] == "timeout"

        # Adding calls.source later invalidates the memoized schema probe.
        with paired_dbs.messages() as conn:
            conn.execute("ALTER TABLE calls ADD COLUMN source TEXT NOT NULL DEFAULT 'live'")
            conn.execute("UPDATE calls SET source = 'call_log' WHERE call_id = 'legacy-1'")

        upgraded = whatsapp.list_calls()[0]
        assert upgraded["source"] == "call_log"
        assert upgraded["duration_sec"] == 19
        assert upgraded["ended_at"] == "2026-09-04T12:00:19+00:00"

    def test_calls_only_db_without_chats_table(self, tmp_path, monkeypatch):
        path = tmp_path / "messages.db"
        with sqlite3.connect(path) as conn:
            conn.executescript(CALLS_SCHEMA)
            conn.execute(
                "INSERT INTO calls (call_id, chat_jid, from_jid, timestamp, is_from_me, call_type, is_group, result, source) "
                "VALUES ('solo', ?, ?, '2026-09-04 12:00:00+00:00', 0, 'voice', 0, 'missed', 'live')",
                (ALICE, ALICE),
            )
        monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(path))
        monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(tmp_path / "missing.db"))
        whatsapp._reset_schema_cache()
        whatsapp._reset_name_cache()
        row = whatsapp.list_calls()[0]
        assert row["call_id"] == "solo"
        assert row["contact_name"] is None

    def test_missing_messages_db_is_internal_error_not_empty(self, tmp_path, monkeypatch):
        missing = tmp_path / "absent" / "messages.db"
        monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(missing))
        out = main.list_calls()
        assert out["error"]["code"] == "internal"
        assert str(missing) in out["error"]["message"]
        assert not missing.exists()


class TestAllowedChatsPolicy:
    def test_unfiltered_and_filtered_enforce_allow_list_including_lid_twins(self, calls_db, monkeypatch):
        _insert_call(calls_db, "alice-1", ALICE, timestamp="2026-09-04 10:00:00+00:00")
        _insert_call(calls_db, "bob-phone", BOB, timestamp="2026-09-04 10:05:00+00:00")
        _insert_call(calls_db, "bob-lid", BOB_LID_JID, from_jid=BOB_LID_JID, timestamp="2026-09-04 10:10:00+00:00")
        _insert_call(calls_db, "grp-bob", FAMILY, from_jid=BOB, is_group=True, timestamp="2026-09-04 10:15:00+00:00")
        _insert_call(
            calls_db, "other-grp", OTHER_GROUP, from_jid=ALICE, is_group=True, timestamp="2026-09-04 10:20:00+00:00"
        )

        # Only Alice allowed: Bob phone, Bob LID, and both groups stay hidden.
        _allow(monkeypatch, ALICE)
        assert [r["call_id"] for r in whatsapp.list_calls()] == ["alice-1"]
        assert main.list_calls(jid=BOB)["error"]["code"] == "denied"
        assert main.list_calls(jid=BOB_LID_JID)["error"]["code"] == "denied"
        assert main.list_calls(jid=FAMILY)["error"]["code"] == "denied"
        assert [r["call_id"] for r in whatsapp.list_calls(jid=ALICE)] == ["alice-1"]

        # Only Bob's phone allowed: unlisted Bob LID and unlisted group started by Bob do NOT leak.
        _allow(monkeypatch, BOB)
        assert [r["call_id"] for r in whatsapp.list_calls()] == ["bob-phone"]
        assert [r["call_id"] for r in whatsapp.list_calls(jid=BOB)] == ["bob-phone"]
        assert main.list_calls(jid=BOB_LID_JID)["error"]["code"] == "denied"

        # Only Bob's LID allowed: LID call returns, chat_jid stays on the allowed LID (never rewritten to unlisted phone).
        _allow(monkeypatch, BOB_LID_JID)
        rows = whatsapp.list_calls()
        assert [r["call_id"] for r in rows] == ["bob-lid"]
        assert rows[0]["chat_jid"] == BOB_LID_JID
        assert rows[0]["from_jid"] == BOB_LID_JID

        # Both Bob phone and Bob LID allowed: both return and LID resolves to phone JID.
        _allow(monkeypatch, BOB, BOB_LID_JID)
        rows = whatsapp.list_calls(jid=BOB)
        assert [r["call_id"] for r in rows] == ["bob-lid", "bob-phone"]
        assert all(r["chat_jid"] == BOB for r in rows)

    def test_denied_jid_refused_even_when_calls_table_is_absent(self, paired_dbs, monkeypatch):
        _allow(monkeypatch, ALICE)
        assert main.list_calls(jid=BOB)["error"]["code"] == "denied"

    def test_brazilian_ninth_digit_allow_list_read_equivalence(self, calls_db, monkeypatch):
        _insert_call(calls_db, "short-row", BR_SHORT_JID, timestamp="2026-09-04 10:00:00+00:00")
        _insert_call(calls_db, "long-row", BR_LONG_JID, timestamp="2026-09-04 10:05:00+00:00")

        _allow(monkeypatch, BR_SHORT_JID)
        # Either spelling is accepted as jid, but only the allow-listed stored chat_jid is returned.
        for asked in (BR_SHORT, BR_LONG, BR_SHORT_JID, BR_LONG_JID):
            assert [r["call_id"] for r in whatsapp.list_calls(jid=asked)] == ["short-row"], asked

    def test_single_policy_snapshot_used_throughout_call(self, calls_db, monkeypatch):
        _insert_call(calls_db, "bob-lid", BOB_LID_JID, from_jid=BOB_LID_JID)

        class CountingPolicy:
            calls = 0

            def effective(self):
                self.calls += 1
                return (
                    ChatPolicy.from_entries([BOB, BOB_LID_JID]) if self.calls == 1 else ChatPolicy.from_entries([ALICE])
                )

            def __getattr__(self, name: str) -> Any:
                return getattr(self.effective(), name)

        policy = CountingPolicy()
        monkeypatch.setattr(whatsapp, "CHAT_POLICY", policy)
        rows = whatsapp.list_calls(jid=BOB)
        assert [r["call_id"] for r in rows] == ["bob-lid"]
        assert policy.calls == 1


class TestContactNamesAndUntrustedContent:
    def test_contact_name_resolution_and_sanitization(self, calls_db, monkeypatch):
        with calls_db.messages() as conn:
            conn.execute("UPDATE chats SET name = ? WHERE jid = ?", ("Ali\u202ec\x07e\nEvil", ALICE))
            conn.execute("UPDATE chats SET name = ? WHERE jid = ?", (BOB_PN, BOB))
        whatsapp._reset_name_cache()

        _insert_call(calls_db, "c-alice", ALICE, timestamp="2026-09-04 10:00:00+00:00")
        _insert_call(calls_db, "c-bob-lid", BOB_LID_JID, from_jid=BOB_LID_JID, timestamp="2026-09-04 10:05:00+00:00")
        _insert_call(calls_db, "c-carol", CAROL_JID, timestamp="2026-09-04 10:10:00+00:00")
        _insert_call(calls_db, "c-unknown", UNKNOWN_JID, timestamp="2026-09-04 10:15:00+00:00")

        for wrap in ("0", "1"):
            monkeypatch.setenv(WRAP_ENV, wrap)
            rows = {r["call_id"]: r for r in main.list_calls()["items"]}
            assert rows["c-alice"]["contact_name"] == "AliceEvil"
            assert OPEN_TAG not in rows["c-alice"]["contact_name"]
            # Placeholder chats.name falls back to whatsmeow_contacts.
            assert rows["c-bob-lid"]["contact_name"] == "Bob Silva"
            # Contact only in whatsmeow_contacts (business name) resolves cleanly.
            assert rows["c-carol"]["contact_name"] == "Carol Consultoria"
            # Unknown contact has None rather than echoing its JID.
            assert rows["c-unknown"]["contact_name"] is None

        # Direct whatsapp.list_calls also sanitizes hostile names and caps length.
        with calls_db.messages() as conn:
            conn.execute("UPDATE chats SET name = ? WHERE jid = ?", ("x" * 400, ALICE))
        whatsapp._reset_name_cache()
        alice_row = whatsapp.list_calls(jid=ALICE)[0]
        assert alice_row["contact_name"] is not None
        assert len(alice_row["contact_name"]) == NAME_MAX_CHARS


class TestMCPContract:
    async def test_sdk_call_and_strict_arguments(self, calls_db):
        _insert_call(
            calls_db,
            "sdk-1",
            ALICE,
            call_type="video",
            result="ended",
            duration_sec=90,
            ended_at="2026-09-04 12:01:30+00:00",
            source="call_log",
        )

        ok = await main.mcp.call_tool("list_calls", {"jid": ALICE, "call_type": "video"})
        assert ok.is_error is not True
        payload = json.loads(ok.content[0].text)
        assert payload["has_more"] is False
        assert len(payload["items"]) == 1
        assert payload["items"][0]["call_id"] == "sdk-1"
        assert payload["items"][0]["duration_sec"] == 90

        bad = await main.mcp.call_tool("list_calls", {"chat_jid": ALICE})
        assert bad.is_error is True
        err = json.loads(bad.content[0].text)["error"]
        assert err["code"] == "invalid_argument"
        assert "chat_jid" in err["message"] and "jid" in err["message"]

    def test_annotations_and_tool_policy(self):
        tool = main.mcp._tool_manager.get_tool("list_calls")
        assert tool is not None and tool.annotations is not None
        assert tool.annotations.title == "List calls"
        assert tool.annotations.read_only_hint is True
        assert tool.annotations.open_world_hint is False

        assert ToolPolicy(read_only=True).allows("list_calls") is True
        assert ToolPolicy(deny=frozenset({"list_calls"})).allows("list_calls") is False
        assert ToolPolicy(allow=frozenset({"list_chats"})).allows("list_calls") is False
        assert ToolPolicy(allow=frozenset({"list_calls"})).allows("list_calls") is True
        ToolPolicy(allow=frozenset({"list_calls"})).validate(tool_policy.registered_tool_names(main.mcp))

    def test_direct_whatsapp_helper_raises_tool_error_on_denied(self, calls_db, monkeypatch):
        _allow(monkeypatch, ALICE)
        with pytest.raises(ToolError) as exc:
            whatsapp.list_calls(jid=BOB)
        assert exc.value.code == "denied"


class TestReviewRegressions:
    def test_adhoc_multiparty_call_does_not_leak_unlisted_phone_in_from_jid(self, calls_db, monkeypatch):
        with calls_db.whatsmeow() as conn:
            conn.execute("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", (BR_LID, BR_SHORT))
        whatsapp._reset_name_cache()

        _insert_call(
            calls_db,
            "adhoc-self",
            BOB_LID_JID,
            from_jid=BOB_LID_JID,
            is_group=True,
            timestamp="2026-09-04 10:00:00+00:00",
        )
        _insert_call(
            calls_db,
            "adhoc-peer",
            BOB_LID_JID,
            from_jid=BR_LID_JID,
            is_group=True,
            timestamp="2026-09-04 10:05:00+00:00",
        )
        _insert_call(
            calls_db,
            "real-group",
            FAMILY,
            from_jid=BOB_LID_JID,
            is_group=True,
            timestamp="2026-09-04 10:10:00+00:00",
        )

        # Under LID-only policies, ad-hoc multi-party calls (is_group=1, non-@g.us) must not leak unlisted phone JIDs.
        for allowed in ([BOB_LID_JID], ["*@lid"]):
            _allow(monkeypatch, *allowed)
            rows = {r["call_id"]: r for r in whatsapp.list_calls()}
            assert set(rows) == {"adhoc-self", "adhoc-peer"}
            assert rows["adhoc-self"]["chat_jid"] == BOB_LID_JID
            assert rows["adhoc-self"]["from_jid"] == BOB_LID_JID
            assert rows["adhoc-peer"]["chat_jid"] == BOB_LID_JID
            assert rows["adhoc-peer"]["from_jid"] == BR_LID_JID

        # Genuine @g.us group calls still resolve caller LIDs inside an allowed group.
        _allow(monkeypatch, FAMILY)
        group_rows = whatsapp.list_calls()
        assert len(group_rows) == 1
        assert group_rows[0]["chat_jid"] == FAMILY
        assert group_rows[0]["from_jid"] == BOB

    def test_null_pk_columns_do_not_crash_or_break_cursor_pagination(self, calls_db, monkeypatch):
        ts = "2026-09-04 12:00:00+00:00"
        with calls_db.messages() as conn:
            conn.executemany(
                "INSERT INTO calls "
                "(call_id, chat_jid, from_jid, timestamp, is_from_me, call_type, is_group, result, source) "
                "VALUES (?, ?, ?, ?, 0, 'voice', 0, 'missed', 'live')",
                [
                    ("c2", ALICE, ALICE, ts),
                    ("c1", None, None, ts),
                    (None, ALICE, ALICE, ts),
                    (None, None, None, ts),
                ],
            )

        seen: list[tuple[str | None, str | None]] = []
        cursor = None
        pages = 0
        while True:
            page = main.list_calls(limit=1, cursor=cursor)
            assert "error" not in page, page
            pages += 1
            for row in page["items"]:
                seen.append((row["call_id"], row["chat_jid"]))
                if row["chat_jid"] is None:
                    assert row["contact_name"] is None
                else:
                    assert row["contact_name"] == "Alice"
            if not page["has_more"]:
                assert page["next_cursor"] is None
                break
            cursor = page["next_cursor"]
            assert pages < 10

        assert seen == [("c2", ALICE), ("c1", None), (None, ALICE), (None, None)]

        _allow(monkeypatch, ALICE)
        restricted = [(r["call_id"], r["chat_jid"]) for r in whatsapp.list_calls()]
        assert restricted == [("c2", ALICE), (None, ALICE)]

    def test_legacy_go_timestamps_subsecond_precision_and_low_years(self, calls_db):
        _insert_call(calls_db, "low-year", ALICE, timestamp="0999-01-02 03:04:05+00:00")
        _insert_call(calls_db, "whole-sec", ALICE, timestamp="2026-09-04 11:00:00+00:00")
        _insert_call(calls_db, "subsec", ALICE, timestamp="2026-09-04 11:00:00.500+00:00")
        _insert_call(calls_db, "go-utc", ALICE, timestamp="2026-09-04 12:00:00 +0000 UTC")
        _insert_call(
            calls_db,
            "go-mono-offset",
            ALICE,
            timestamp="2026-09-04 09:30:00.250000000 -0300 -03 m=+123.456",
        )

        expected_order = ["go-mono-offset", "go-utc", "subsec", "whole-sec", "low-year"]
        assert [r["call_id"] for r in whatsapp.list_calls()] == expected_order

        # Sub-second timestamp after whole-second bound is included, not truncated away.
        assert [r["call_id"] for r in whatsapp.list_calls(after="2026-09-04T11:00:00")] == [
            "go-mono-offset",
            "go-utc",
            "subsec",
        ]
        assert [
            r["call_id"] for r in whatsapp.list_calls(after="2026-09-04T12:00:00", before="2026-09-04T12:30:00.500")
        ] == ["go-mono-offset"]

        # Keyset cursor walk covers every timestamp format and low year cleanly.
        walked: list[str] = []
        cursor = None
        while True:
            page = main.list_calls(limit=2, cursor=cursor)
            walked.extend(r["call_id"] for r in page["items"])
            if not page["has_more"]:
                break
            cursor = page["next_cursor"]
        assert walked == expected_order

    def test_joined_jid_error_does_not_suggest_list(self, calls_db):
        for bad in (f"{ALICE},{BOB}", f"{ALICE} {BOB}", f"{ALICE};{BOB}"):
            res = main.list_calls(jid=bad)
            assert res["error"]["code"] == "invalid_argument"
            assert "single" in res["error"]["message"]
            assert "[" not in res["error"]["message"]

    @pytest.mark.parametrize(
        "payload",
        [
            {"k": "calls", "i": "c1", "c": ALICE},
            {"k": "calls", "t": None, "c": ALICE},
            {"k": "calls", "t": None, "i": "c1"},
            {"k": "calls", "t": "", "i": "c1", "c": ALICE},
            {"k": "calls", "t": "2026-09-04 12:00:00", "i": "c1", "c": ALICE},
            {"k": "calls", "t": "2026-99-99 00:00:00.000000", "i": "c1", "c": ALICE},
            {"k": "calls", "t": 123, "i": "c1", "c": ALICE},
            {"k": "calls", "t": None, "i": None, "c": ALICE},
            {"k": "calls", "t": None, "i": "c1", "c": None},
        ],
    )
    def test_malformed_and_tampered_cursors_are_rejected(self, calls_db, payload):
        bad_cursor = whatsapp.encode_cursor(payload)
        res = main.list_calls(cursor=bad_cursor)
        assert res["error"]["code"] == "invalid_argument"

    def test_reason_and_unparseable_timestamps_are_sanitized(self, calls_db):
        _insert_call(
            calls_db,
            "hostile-1",
            ALICE,
            timestamp="bad\u202ets\x07\n",
            ended_at="end\u202e\x07\n" + "z" * 400,
            reason="time\u202eout\x07\nforged",
            source="call_log",
            duration_sec=10,
        )
        _insert_call(
            calls_db,
            "hostile-2",
            ALICE,
            timestamp="2026-09-04 12:00:00+00:00",
            reason="\x07\u200b\n",
            source="live",
        )
        rows = {r["call_id"]: r for r in main.list_calls()["items"]}
        assert rows["hostile-1"]["reason"] == "timeoutforged"
        assert rows["hostile-1"]["timestamp"] == "badts"
        assert rows["hostile-1"]["ended_at"] is not None
        assert len(rows["hostile-1"]["ended_at"]) == NAME_MAX_CHARS
        assert "\u202e" not in rows["hostile-1"]["ended_at"] and "\x07" not in rows["hostile-1"]["ended_at"]
        assert rows["hostile-2"]["reason"] is None
