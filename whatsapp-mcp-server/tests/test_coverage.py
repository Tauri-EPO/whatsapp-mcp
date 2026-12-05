"""coverage(): archive boundaries, per-month counts and sync gaps from messages.db."""

import os
import sqlite3
from pathlib import Path

import pytest

import media_inventory
import media_notes
import transcribe_worker
import whatsapp
from chat_policy import ChatPolicy
from errors import ToolError
from tests.conftest import ALICE, BOB, DECOY, FAMILY

# Dense June, then a 14-day hole (2026-07-22 -> 2026-08-05), then July/August
# again. DECOY has metadata but no message at all.
MESSAGES = [
    ("m1", ALICE, "2026-06-07 09:00:00"),
    ("m2", BOB, "2026-06-07 10:30:00"),
    ("m3", FAMILY, "2026-06-08 11:00:00"),
    ("m4", ALICE, "2026-07-22 08:00:00"),
    ("m5", BOB, "2026-08-05 08:00:00"),
    ("m6", ALICE, "2026-08-05 20:00:00"),
]


@pytest.fixture
def archive(paired_dbs):
    with paired_dbs.messages() as conn:
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, 'hi', ?, 0)",
            [(mid, chat, chat.split("@")[0], ts) for mid, chat, ts in MESSAGES],
        )
    return paired_dbs


def test_coverage_reports_boundaries_months_and_chats(archive):
    result = whatsapp.coverage()

    assert result["first_message_time"].startswith("2026-06-07 09:00:00")
    assert result["last_message_time"].startswith("2026-08-05 20:00:00")
    assert result["total_messages"] == 6
    assert result["chats_total"] == 4  # ALICE, BOB, FAMILY, DECOY
    assert result["chats_with_messages"] == 3
    assert result["chats_without_messages"] == 1
    assert result["messages_by_month"] == {"2026-06": 3, "2026-07": 1, "2026-08": 2}
    assert result["allow_list_applied"] is False
    assert "request_history" in result["hint"]


def test_coverage_finds_the_synthetic_hole(archive):
    result = whatsapp.coverage()

    assert result["gap_hours"] == 24.0
    assert result["gaps_truncated"] is False
    # Biggest first: the 44 days between June and July, the 14-day hole, then
    # the 24.5 h between the last June 7 message and June 8.
    assert [gap["from"][:10] for gap in result["gaps"]] == ["2026-06-08", "2026-07-22", "2026-06-07"]
    hole = result["gaps"][1]
    assert hole["from"].startswith("2026-07-22 08:00:00")
    assert hole["to"].startswith("2026-08-05 08:00:00")
    assert hole["hours"] == pytest.approx(336.0, abs=0.1)
    # The 1.5 h between the two June 7 messages, and the 12 h on August 5, are not gaps.
    assert all(gap["hours"] > 24 for gap in result["gaps"])


def test_coverage_gap_threshold_and_max_gaps(archive):
    hourly = whatsapp.coverage(gap_hours=1)
    assert len(hourly["gaps"]) == len(MESSAGES) - 1  # every consecutive pair is more than an hour apart
    assert hourly["gaps"][-1]["hours"] == pytest.approx(1.5, abs=0.01)

    capped = whatsapp.coverage(gap_hours=1, max_gaps=2)
    assert len(capped["gaps"]) == 2 and capped["gaps_truncated"] is True

    huge = whatsapp.coverage(gap_hours=24 * 365)
    assert huge["gaps"] == []


def test_coverage_honours_the_allow_list(archive, monkeypatch):
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([ALICE]))
    result = whatsapp.coverage()

    assert result["allow_list_applied"] is True
    assert result["total_messages"] == 3
    assert result["chats_total"] == 1 and result["chats_without_messages"] == 0
    assert result["messages_by_month"] == {"2026-06": 1, "2026-07": 1, "2026-08": 1}
    # Alice's own gaps, not the archive-wide ones.
    assert result["gaps"][0]["from"].startswith("2026-06-07")


def test_coverage_empty_archive(paired_dbs):
    result = whatsapp.coverage()

    assert result["first_message_time"] is None and result["last_message_time"] is None
    assert result["total_messages"] == 0
    assert result["chats_with_messages"] == 0 and result["chats_without_messages"] == 4
    assert result["messages_by_month"] == {} and result["gaps"] == []


def test_coverage_rejects_bad_arguments(paired_dbs):
    for bad in (0, -1, "soon"):
        with pytest.raises(ToolError) as exc:
            whatsapp.coverage(gap_hours=bad)  # type: ignore[arg-type]
        assert exc.value.code == "invalid_argument"
    with pytest.raises(ToolError):
        whatsapp.coverage(max_gaps="all")  # type: ignore[arg-type]


def test_coverage_window_scopes_counts_and_gaps(archive):
    result = whatsapp.coverage(after="2026-07-01")

    assert result["total_messages"] == 3  # m4, m5, m6
    assert result["first_message_time"].startswith("2026-07-22 08:00:00")
    assert result["last_message_time"].startswith("2026-08-05 20:00:00")
    assert result["messages_by_month"] == {"2026-07": 1, "2026-08": 2}
    # FAMILY and DECOY hold nothing inside the window, so they count as missing.
    assert result["chats_with_messages"] == 2 and result["chats_without_messages"] == 2
    # The June artefacts are outside the window; what is left is the 14-day
    # hole and the three empty weeks between the bound and the first message.
    assert [(gap["from"][:10], gap["to"][:10]) for gap in result["gaps"]] == [
        ("2026-07-01", "2026-07-22"),
        ("2026-07-22", "2026-08-05"),
    ]
    assert result["gaps"][1]["hours"] == pytest.approx(336.0, abs=0.1)
    assert result["scope"] == {"after": "2026-07-01 00:00:00+00:00", "before": None, "chat_jid": None}

    bounded = whatsapp.coverage(after="2026-07-01", before="2026-08-05 12:00:00")
    assert bounded["total_messages"] == 2 and bounded["messages_by_month"] == {"2026-07": 1, "2026-08": 1}


def test_coverage_window_inside_an_outage_reports_the_whole_window(archive):
    """A window with no message in it is one gap, not an empty gap list.

    Pairing stored messages alone can only see holes *between* two of them, so
    a window that falls entirely inside the 14-day outage would answer "no
    gaps" about a period holding nothing at all.
    """
    result = whatsapp.coverage(after="2026-07-23", before="2026-08-04")

    assert result["total_messages"] == 0
    assert len(result["gaps"]) == 1
    assert result["gaps"][0]["from"].startswith("2026-07-23")
    assert result["gaps"][0]["to"].startswith("2026-08-04")
    assert result["gaps"][0]["hours"] == pytest.approx(288.0, abs=0.1)


def test_coverage_gaps_are_unchanged_without_a_window(archive):
    """The bounds are the only new points: an unbounded scan still pairs messages only."""
    assert [gap["from"][:10] for gap in whatsapp.coverage()["gaps"]] == [
        "2026-06-08",
        "2026-07-22",
        "2026-06-07",
    ]


def test_coverage_hint_stops_claiming_never_synced_under_a_window(archive):
    """The unbounded reading of first_message_time is false once a bound is set."""
    unbounded = whatsapp.coverage()
    assert "may never have synced" in unbounded["hint"]
    assert "Check removed" in unbounded["hint"]

    windowed = whatsapp.coverage(after="2026-07-01")
    assert "may never have synced" not in windowed["hint"]
    assert "anything before first_message_time" not in windowed["hint"]
    assert "describe that window alone" in windowed["hint"]
    assert "request_history" in windowed["hint"]


def test_coverage_per_chat_scopes_everything(archive):
    result = whatsapp.coverage(chat_jid=ALICE)

    assert result["total_messages"] == 3
    assert result["first_message_time"].startswith("2026-06-07 09:00:00")
    assert result["last_message_time"].startswith("2026-08-05 20:00:00")
    assert result["chats_total"] == 1 and result["chats_without_messages"] == 0
    # Alice's own silences, not the archive's.
    assert [gap["from"][:10] for gap in result["gaps"]] == ["2026-06-07", "2026-07-22"]
    assert result["scope"]["chat_jid"] and ALICE in result["scope"]["chat_jid"]

    both = whatsapp.coverage(chat_jid=[ALICE, FAMILY])
    assert both["total_messages"] == 4 and both["chats_total"] == 2


def test_coverage_by_chat_orders_the_backfill_queue(archive):
    result = whatsapp.coverage(by_chat=True)

    assert result["by_chat"] is True and result["chats_total"] == 4
    assert result["has_more"] is False and result["next_cursor"] is None
    # No messages first, then the stub-only chat, then by first_message_time desc.
    assert [item["chat_jid"] for item in result["items"]] == [DECOY, FAMILY, BOB, ALICE]
    decoy, family, _bob, alice = result["items"]
    assert decoy["messages"] == 0 and decoy["stub_only"] is False
    assert decoy["first_message_time"] is None and decoy["last_message_time"] is None
    assert family["messages"] == 1 and family["stub_only"] is True and family["name"] == "Family"
    assert alice["messages"] == 3 and alice["stub_only"] is False
    assert alice["first_message_time"].startswith("2026-06-07 09:00:00")
    assert alice["last_message_time"].startswith("2026-08-05 20:00:00")
    assert "request_history" in result["hint"]


def test_coverage_by_chat_applies_the_window(archive):
    result = whatsapp.coverage(by_chat=True, after="2026-07-01")

    by_jid = {item["chat_jid"]: item for item in result["items"]}
    assert by_jid[FAMILY]["messages"] == 0  # its only message is before the window
    assert by_jid[ALICE]["first_message_time"].startswith("2026-07-22")
    assert by_jid[ALICE]["messages"] == 2
    # A window narrows the counts but cannot invent a stub: Bob has two stored
    # messages and only one inside it, which is not "never synced".
    assert by_jid[BOB]["messages"] == 1 and by_jid[BOB]["stub_only"] is False
    # ...while the chat that really is a stub keeps the flag even though the
    # window empties it.
    assert by_jid[FAMILY]["stub_only"] is True
    # The order is about the whole history, so the window does not move it.
    assert [item["chat_jid"] for item in result["items"]] == [DECOY, FAMILY, BOB, ALICE]


def test_coverage_by_chat_ranks_on_the_whole_history_not_the_window(paired_dbs):
    """A window scopes the counts; it must not decide who needs backfilling.

    Alice synced back to 2019, Bob's history starts this month and Family's
    starts later still, so Family is the one missing the most. The three chats
    are laid out so that both wrong rankings answer something else: ordering by
    the in-window first message gives Alice, Bob, Family, and ordering by a raw
    message count instead of the saturating "none / one / more" probe gives
    Bob, Family, Alice.
    """
    rows = [(f"a{i}", ALICE, f"2019-01-{i + 1:02d} 09:00:00") for i in range(20)]
    rows += [
        ("a99", ALICE, "2026-09-06 12:00:00"),  # latest in-window first message
        ("b1", BOB, "2026-09-01 09:00:00"),  # second-latest overall start
        ("b2", BOB, "2026-09-06 10:00:00"),
        ("b3", BOB, "2026-09-06 11:00:00"),
        ("f1", FAMILY, "2026-09-03 08:00:00"),  # latest overall start
        ("f2", FAMILY, "2026-09-06 07:00:00"),
        ("f3", FAMILY, "2026-09-06 08:00:00"),
        ("f4", FAMILY, "2026-09-06 09:00:00"),
        ("f5", FAMILY, "2026-09-07 08:00:00"),
    ]
    with paired_dbs.messages() as conn:
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, ?, ?, 'hi', ?, 0)",
            [(mid, chat, chat.split("@")[0], ts) for mid, chat, ts in rows],
        )

    result = whatsapp.coverage(by_chat=True, after="2026-09-05", chat_jid=[ALICE, BOB, FAMILY])
    by_jid = {item["chat_jid"]: item for item in result["items"]}
    assert [item["chat_jid"] for item in result["items"]] == [FAMILY, BOB, ALICE]
    # Alice's 21 stored messages and Family's 5 rank alike — both are "more
    # than a stub" — and only where their history starts separates them.
    assert by_jid[ALICE]["messages"] == 1 and by_jid[ALICE]["stub_only"] is False
    assert by_jid[FAMILY]["messages"] == 4 and by_jid[BOB]["messages"] == 2


def test_coverage_by_chat_cursor_ignores_the_order_of_the_chat_list(archive):
    page = whatsapp.coverage(by_chat=True, limit=1, chat_jid=[ALICE, BOB])
    resumed = whatsapp.coverage(by_chat=True, limit=1, chat_jid=[BOB, ALICE], cursor=page["next_cursor"])

    assert [item["chat_jid"] for item in resumed["items"]] == [ALICE]


def test_coverage_by_chat_pages_with_a_cursor(archive):
    first = whatsapp.coverage(by_chat=True, limit=2)
    assert [item["chat_jid"] for item in first["items"]] == [DECOY, FAMILY]
    assert first["has_more"] is True and first["next_cursor"]

    second = whatsapp.coverage(by_chat=True, limit=2, cursor=first["next_cursor"])
    assert [item["chat_jid"] for item in second["items"]] == [BOB, ALICE]
    assert second["has_more"] is False and second["next_cursor"] is None

    # A cursor cannot be replayed against another scope, which would skip chats.
    with pytest.raises(ToolError) as exc:
        whatsapp.coverage(by_chat=True, limit=2, cursor=first["next_cursor"], after="2026-07-01")
    assert exc.value.code == "invalid_argument"

    with pytest.raises(ToolError) as exc:
        whatsapp.coverage(cursor=first["next_cursor"])
    assert exc.value.code == "invalid_argument"


def test_coverage_by_chat_rejects_a_mangled_cursor_offset(archive):
    """A cursor is caller-supplied: a bad offset is invalid_argument, not internal."""
    scope = {"after": None, "before": None, "chat_jid": None}
    fingerprint = whatsapp._coverage_fingerprint(scope)
    for bad in ("2", -1, {"a": 1}, None):
        cursor = whatsapp.encode_cursor({"k": "coverage_by_chat", "o": bad, "s": fingerprint})
        with pytest.raises(ToolError) as exc:
            whatsapp.coverage(by_chat=True, cursor=cursor)
        assert exc.value.code == "invalid_argument"


def test_coverage_validates_limit_even_without_by_chat(archive):
    """The one argument that would otherwise vanish silently along with by_chat."""
    for bad in ("lots", None):
        with pytest.raises(ToolError) as exc:
            whatsapp.coverage(limit=bad)  # type: ignore[arg-type]
        assert exc.value.code == "invalid_argument"


def test_coverage_by_chat_honours_the_allow_list(archive, monkeypatch):
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([ALICE]))
    result = whatsapp.coverage(by_chat=True)

    assert [item["chat_jid"] for item in result["items"]] == [ALICE]
    assert result["chats_total"] == 1 and result["allow_list_applied"] is True

    with pytest.raises(ToolError) as exc:
        whatsapp.coverage(chat_jid=BOB)
    assert exc.value.code == "denied"


def test_coverage_tool_passes_arguments(monkeypatch):
    import main

    monkeypatch.setattr(main, "whatsapp_coverage", lambda **kwargs: kwargs)
    assert main.coverage() == {
        "gap_hours": 24.0,
        "max_gaps": 20,
        "after": None,
        "before": None,
        "chat_jid": None,
        "by_chat": False,
        "cursor": None,
        "limit": 50,
    }
    passed = main.coverage(6, 5, after="2026-07-01", chat_jid=[ALICE], by_chat=True, limit=10)
    assert passed["gap_hours"] == 6 and passed["max_gaps"] == 5
    assert passed["after"] == "2026-07-01" and passed["chat_jid"] == [ALICE]
    assert passed["by_chat"] is True and passed["limit"] == 10


def test_coverage_unavailable_policy_fails_closed(monkeypatch, paired_dbs):
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(paired_dbs.messages_db) + "/missing.db")
    with pytest.raises(ToolError) as exc:
        whatsapp.coverage()
    assert exc.value.code == "denied"
    assert "Runtime chat policy unavailable" in str(exc.value)


# --- the audio block (issue #334) ---------------------------------------------
#
# Alice has four inbound voice notes, three of them cached; Bob has one, never
# cached. One of Alice's carries a transcript note, another a transcript_error.
# A sent voice note is work by default; a deleted one is excluded.
AUDIO = [
    ("a1", ALICE, "2026-06-07 09:05:00", 0, None, True),
    ("a2", ALICE, "2026-07-22 08:05:00", 0, None, True),
    ("a3", ALICE, "2026-08-05 08:05:00", 0, None, True),
    ("a4", ALICE, "2026-08-05 09:05:00", 0, None, False),
    ("b1", BOB, "2026-08-05 10:05:00", 0, None, False),
    ("o1", ALICE, "2026-08-05 11:05:00", 1, None, True),
    ("d1", ALICE, "2026-08-05 12:05:00", 0, "2026-08-06 10:00:00", True),
]
AUDIO_SHA = {message_id: f"{index + 1:02x}" * 32 for index, (message_id, *_rest) in enumerate(AUDIO)}


def _audio_filename(message_id: str) -> str:
    """The bridge's name for a cached voice note: audio_<date>_<time>_<id>.ogg."""
    return f"audio_20260805_0900_{message_id}.ogg"


@pytest.fixture
def audio_archive(archive, monkeypatch):
    """The text archive plus the voice notes, their bytes and two notes."""
    # Sent audio counts from an instant the ingest worker recorded before every row here (issue #751).
    media_notes.claim_meta(transcribe_worker.SENT_SINCE_KEY, "2026-06-01 00:00:00+00:00")
    monkeypatch.setattr(transcribe_worker, "_ingest_config", None)
    with archive.messages() as conn:
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, "
            "file_sha256, filename, deleted_at) VALUES (?, ?, ?, '', ?, ?, 'audio', ?, ?, ?)",
            [
                (
                    message_id,
                    chat,
                    chat.split("@")[0],
                    timestamp,
                    from_me,
                    bytes.fromhex(AUDIO_SHA[message_id]),
                    _audio_filename(message_id),
                    deleted_at,
                )
                for message_id, chat, timestamp, from_me, deleted_at, _cached in AUDIO
            ],
        )
    for message_id, chat, _ts, _from_me, _deleted, cached in AUDIO:
        if not cached:
            continue
        directory = media_inventory.chat_media_dir(chat)
        os.makedirs(directory, exist_ok=True)
        Path(directory, _audio_filename(message_id)).write_bytes(b"opus")
    media_inventory.forget_cached_names()
    media_notes.annotate_media(AUDIO_SHA["a1"], media_notes.TRANSCRIPT_KEY, "oi tudo bem")
    media_notes.annotate_media(AUDIO_SHA["a2"], media_notes.TRANSCRIPT_ERROR_KEY, "ffmpeg said no")
    return archive


def test_coverage_audio_counts_the_backlog(audio_archive):
    audio = whatsapp.coverage()["audio"]

    # a1..a4, b1 and o1: only the deleted one is excluded.
    assert audio["messages"] == 6
    assert audio["cached"] == 4  # a1, a2, a3, o1
    assert audio["cached_examined"] == 6  # nothing was cut, so the cached counts are exact
    assert audio["transcribed"] == 1
    assert audio["errors"] == 1
    assert audio["backlog"] == 4  # a3, a4, b1, o1
    # a3 and o1: a1/a2 are handled; a4/b1 are not cached.
    assert audio["backlog_cached"] == 2


def test_coverage_audio_ignores_rows_without_a_content_hash(audio_archive):
    """No hash, no transcript note ever: counting it would leave a backlog nothing can drain."""
    with audio_archive.messages() as conn:
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type) "
            "VALUES ('nohash', ?, ?, '', '2026-08-05 13:05:00', 0, 'audio')",
            (ALICE, ALICE),
        )
    audio = whatsapp.coverage()["audio"]
    assert audio["messages"] == 6 and audio["backlog"] == 4


def test_coverage_audio_leaves_the_status_feed_out(audio_archive):
    """The ingest worker does not walk status@broadcast, so its voice notes are not a backlog (issue #447)."""
    with audio_archive.messages() as conn:
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, file_sha256) "
            "VALUES ('status1', ?, ?, '', '2026-08-05 13:05:00', 0, 'audio', ?)",
            (whatsapp.STATUS_BROADCAST_JID, ALICE, bytes.fromhex("5a" * 32)),
        )
    audio = whatsapp.coverage()["audio"]
    assert audio["messages"] == 6 and audio["backlog"] == 4
    scoped = whatsapp.coverage(chat_jid=whatsapp.STATUS_BROADCAST_JID)["audio"]
    assert scoped["messages"] == 0 and scoped["backlog"] == 0


def test_coverage_audio_is_scoped_by_the_window(audio_archive):
    audio = whatsapp.coverage(after="2026-08-01")["audio"]

    assert audio["messages"] == 4  # a3, a4, b1, o1
    assert audio["cached"] == 2 and audio["cached_examined"] == 4
    assert audio["transcribed"] == 0 and audio["errors"] == 0
    assert audio["backlog"] == 4 and audio["backlog_cached"] == 2


def test_coverage_audio_is_scoped_by_chat(audio_archive):
    assert whatsapp.coverage(chat_jid=BOB)["audio"] == {
        "messages": 1,
        "cached": 0,
        "cached_examined": 1,
        "transcribed": 0,
        "errors": 0,
        "unavailable": 0,
        "refused": 0,
        "backlog": 1,
        "backlog_cached": 0,
    }


def test_coverage_audio_honours_the_allow_list(audio_archive, monkeypatch):
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BOB]))
    audio = whatsapp.coverage()["audio"]

    assert audio["messages"] == 1 and audio["cached"] == 0
    assert audio["transcribed"] == 0


def test_coverage_audio_without_a_notes_db(archive):
    """No transcription has ever run here: every hash is untranscribed, nothing errors."""
    with archive.messages() as conn:
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, file_sha256) "
            "VALUES ('a1', ?, ?, '', '2026-08-05 08:05:00', 0, 'audio', ?)",
            (ALICE, ALICE, bytes.fromhex("aa" * 32)),
        )
    assert not os.path.exists(media_notes.notes_db_path())
    assert whatsapp.coverage()["audio"] == {
        "messages": 1,
        "cached": 0,
        "cached_examined": 1,
        "transcribed": 0,
        "errors": 0,
        "unavailable": 0,
        "refused": 0,
        "backlog": 1,
        "backlog_cached": 0,
    }


def test_coverage_audio_on_an_archive_without_voice_notes(archive):
    assert whatsapp.coverage()["audio"]["messages"] == 0
    assert whatsapp.coverage()["audio"]["backlog"] == 0


def test_coverage_hint_names_the_backlog_only_when_there_is_one(audio_archive):
    hint = whatsapp.coverage()["hint"]
    assert "4 of the 6 voice notes" in hint and "2 of them with their bytes" in hint
    assert "TRANSCRIBE_ON_INGEST" in hint
    # Everything transcribed: the sentence would be noise.
    for message_id in ("a3", "a4", "b1", "o1"):
        media_notes.annotate_media(AUDIO_SHA[message_id], media_notes.TRANSCRIPT_KEY, "ok")
    assert "voice notes" not in whatsapp.coverage()["hint"]


def test_coverage_audio_bounds_the_cache_scan(audio_archive, monkeypatch):
    """With the row ceiling at 1, the cached counts are floors over the newest row."""
    monkeypatch.setattr(whatsapp, "COVERAGE_AUDIO_MAX_ROWS", 1)
    audio = whatsapp.coverage()["audio"]

    assert audio["messages"] == 6  # the counts stay exact
    assert audio["cached_examined"] == 1  # o1, the newest, is cached
    assert audio["cached"] == 1 and audio["backlog_cached"] == 1
    assert audio["transcribed"] == 1 and audio["errors"] == 1


def test_coverage_audio_bounds_the_directories_it_reads(audio_archive, monkeypatch):
    """With the chat ceiling at 1, only the busiest chat's directory is read."""
    monkeypatch.setattr(whatsapp, "COVERAGE_AUDIO_MAX_CHATS", 1)
    audio = whatsapp.coverage()["audio"]

    assert audio["messages"] == 6
    assert audio["cached_examined"] == 5 and audio["cached"] == 4  # Alice's five rows, Bob's dropped


def test_coverage_audio_reads_each_chat_directory_once(audio_archive, monkeypatch):
    """One listing per chat with audio in scope — never one per row (issue #318)."""
    listed: list[str] = []
    real = media_inventory.list_chat_names

    def counting(chat_jid: str) -> dict[str, str]:
        listed.append(chat_jid)
        return real(chat_jid)

    monkeypatch.setattr(media_inventory, "list_chat_names", counting)
    monkeypatch.setattr(media_inventory, "cached_names", counting)
    whatsapp.coverage()
    assert sorted(listed) == sorted({ALICE, BOB})


def test_coverage_audio_counts_a_row_with_both_notes_once(audio_archive):
    """A hash the worker failed on and an agent then transcribed by hand carries both notes."""
    media_notes.annotate_media(AUDIO_SHA["a3"], media_notes.TRANSCRIPT_KEY, "oi")
    media_notes.annotate_media(AUDIO_SHA["a3"], media_notes.TRANSCRIPT_ERROR_KEY, "ffmpeg said no")
    audio = whatsapp.coverage()["audio"]

    assert audio["transcribed"] == 2 and audio["errors"] == 2  # a3 is in both
    # ... but it is one row: a4, b1 and o1 are what is left.
    assert audio["backlog"] == 3


def test_coverage_audio_spends_the_row_ceiling_on_the_backlog(audio_archive, monkeypatch):
    """The newest rows are the transcribed ones; the ceiling must not go on them.

    The ingest worker transcribes newest-first, so on a real backlog the newest
    voice notes are exactly the ones already done. Ordering the scan by time
    alone would report backlog_cached: 0 on an archive whose backlog is on disk.
    """
    with audio_archive.messages() as conn:
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, "
            "file_sha256, filename) VALUES (?, ?, ?, '', ?, 0, 'audio', ?, ?)",
            [
                (message_id, ALICE, ALICE, timestamp, bytes.fromhex(sha), _audio_filename(message_id))
                for message_id, timestamp, sha in [
                    ("n1", "2026-09-01 08:00:00", "f1" * 32),
                    ("n2", "2026-09-01 09:00:00", "f2" * 32),
                ]
            ],
        )
    directory = media_inventory.chat_media_dir(ALICE)
    for message_id, sha in (("n1", "f1" * 32), ("n2", "f2" * 32)):
        Path(directory, _audio_filename(message_id)).write_bytes(b"opus")
        media_notes.annotate_media(sha, media_notes.TRANSCRIPT_KEY, "ok")
    media_inventory.forget_cached_names()

    monkeypatch.setattr(whatsapp, "COVERAGE_AUDIO_MAX_ROWS", 3)
    audio = whatsapp.coverage()["audio"]

    assert audio["messages"] == 8 and audio["backlog"] == 4  # a3, a4, b1, o1
    # The three examined rows are the backlog, not n2/n1/b1: a3's bytes are here.
    assert audio["cached_examined"] == 3
    assert audio["backlog_cached"] == 1 and audio["cached"] == 1


def test_coverage_by_chat_has_no_audio_block(audio_archive):
    """The per-chat queue answers a different question and pays for no scan."""
    assert "audio" not in whatsapp.coverage(by_chat=True)


@pytest.fixture
def removals(archive):
    with archive.messages() as conn:
        conn.execute(
            "CREATE TABLE message_removals(id TEXT, chat_jid TEXT, removed_at TEXT, path TEXT, message_timestamp TEXT)"
        )
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, ?, ?, ?)",
            [
                ("gone", ALICE, "2026-09-01 00:00:00+00:00", "local_delete", "2026-07-25 12:00:00+00:00"),
                ("other", BOB, "2026-09-02 00:00:00+00:00", "chat_delete", "2026-08-10 12:00:00+00:00"),
                ("m1", ALICE, "2026-09-03 00:00:00+00:00", "delete_for_me", "2026-07-25 12:00:00+00:00"),
            ],
        )
    return archive


def test_coverage_old_bridge(archive):
    assert whatsapp.coverage()["removed"] == {
        "messages": 0,
        "first_removed_at": None,
        "last_removed_at": None,
        "first_message_time": None,
        "last_message_time": None,
        "by_path": {"local_delete": 0, "chat_delete": 0, "delete_for_me": 0, "orphan": 0},
        "by_chat": {},
        "truncated": False,
    }
    assert all(row["removed"] == 0 for row in whatsapp.coverage(by_chat=True)["items"])


def test_coverage_removal_scope_and_restored_rows(removals, monkeypatch):
    result = whatsapp.coverage()["removed"]
    assert result["messages"] == 2
    assert result["by_path"]["delete_for_me"] == 0
    assert result["first_removed_at"].startswith("2026-09-01")
    assert result["last_removed_at"].startswith("2026-09-02")
    assert whatsapp.coverage(after="2026-07-01", before="2026-08-01")["removed"]["messages"] == 1
    assert whatsapp.coverage(chat_jid=ALICE)["removed"]["messages"] == 1
    assert {row["chat_jid"]: row["removed"] for row in whatsapp.coverage(by_chat=True)["items"]}[ALICE] == 1
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([ALICE]))
    assert whatsapp.coverage()["removed"]["messages"] == 1
    with pytest.raises(ToolError, match="allow-list"):
        whatsapp.coverage(chat_jid=BOB)


def test_removal_breakdown_keeps_emptied_chats_and_policy(removals, monkeypatch):
    with removals.messages() as conn:
        conn.execute("DELETE FROM messages WHERE chat_jid=?", (ALICE,))
        conn.execute("DELETE FROM chats WHERE jid=?", (ALICE,))
    assert whatsapp.coverage()["removed"]["by_chat"][ALICE] == {
        "messages": 2,
        "by_path": {"local_delete": 1, "delete_for_me": 1},
    }
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BOB]))
    assert whatsapp.coverage()["removed"]["by_chat"] == {BOB: {"messages": 1, "by_path": {"chat_delete": 1}}}


@pytest.mark.parametrize("reverse", [False, True])
def test_removal_restored_under_twin_without_chat_row(removals, reverse):
    from tests.conftest import BOB_LID

    lid = f"{BOB_LID}@lid"
    removed_chat, live_chat = (BOB, lid) if reverse else (lid, BOB)
    with removals.messages() as conn:
        conn.execute("INSERT OR IGNORE INTO chats(jid) VALUES (?)", (live_chat,))
        conn.execute(
            "INSERT INTO message_removals VALUES ('restored-twin', ?, '2026-09-01', 'local_delete', '2026-07-25')",
            (removed_chat,),
        )
        conn.execute(
            "INSERT INTO messages(id,chat_jid,timestamp) VALUES ('restored-twin', ?, '2026-07-25')", (live_chat,)
        )
    assert whatsapp.coverage()["removed"]["messages"] == 2


@pytest.mark.parametrize("reverse", [False, True])
def test_removal_restored_under_ninth_digit_spelling(removals, reverse):
    alternate = whatsapp.other_phone_spelling(ALICE)
    assert alternate is not None
    removed_chat, live_chat = (ALICE, alternate) if reverse else (alternate, ALICE)
    with removals.messages() as conn:
        conn.execute("INSERT OR IGNORE INTO chats(jid) VALUES (?)", (alternate,))
        conn.execute(
            "INSERT INTO message_removals VALUES ('restored-phone', ?, '2026-09-01', 'local_delete', '2026-07-25')",
            (removed_chat,),
        )
        conn.execute(
            "INSERT INTO messages(id,chat_jid,timestamp) VALUES ('restored-phone', ?, '2026-07-25')", (live_chat,)
        )
    assert whatsapp.coverage()["removed"]["messages"] == 2


IDENTITY_SPELLINGS = (ALICE, "551199999999@s.whatsapp.net", "123456789012345@lid")


@pytest.fixture
def identity_archive(paired_dbs):
    with paired_dbs.messages() as conn:
        conn.execute(
            "CREATE TABLE message_removals(id TEXT, chat_jid TEXT, removed_at TEXT, path TEXT, message_timestamp TEXT)"
        )
        conn.executemany("INSERT OR IGNORE INTO chats(jid) VALUES (?)", [(jid,) for jid in IDENTITY_SPELLINGS])
    with paired_dbs.whatsmeow() as conn:
        conn.execute("INSERT INTO whatsmeow_lid_map VALUES ('123456789012345', '5511999999999')")
    return paired_dbs


@pytest.mark.parametrize("removed_chat", IDENTITY_SPELLINGS)
@pytest.mark.parametrize("live_chat", IDENTITY_SPELLINGS)
def test_removal_identity_restoration_matrix(identity_archive, removed_chat, live_chat):
    with identity_archive.messages() as conn:
        conn.execute(
            "INSERT INTO message_removals VALUES ('restored', ?, '2026-09-01', 'local_delete', '2026-07-25')",
            (removed_chat,),
        )
        conn.execute("INSERT INTO messages(id,chat_jid,timestamp) VALUES ('restored', ?, '2026-07-25')", (live_chat,))
    assert whatsapp.coverage()["removed"]["messages"] == 0


def test_removal_identity_survives_evicted_name_cache(identity_archive, monkeypatch):
    get = whatsapp._cache_get

    def evicted(kind, key):
        return (False, None) if kind == "pn_to_lid" else get(kind, key)

    monkeypatch.setattr(whatsapp, "_cache_get", evicted)
    with identity_archive.messages() as conn:
        conn.execute(
            "INSERT INTO message_removals VALUES ('restored', ?, '2026-09-01', 'local_delete', '2026-07-25')",
            (IDENTITY_SPELLINGS[0],),
        )
        conn.execute(
            "INSERT INTO messages(id,chat_jid,timestamp) VALUES ('restored', ?, '2026-07-25')", (IDENTITY_SPELLINGS[2],)
        )
    assert whatsapp.coverage()["removed"]["messages"] == 0
    with identity_archive.messages() as conn:
        conn.execute("DELETE FROM messages WHERE id='restored'")
        conn.execute(
            "INSERT INTO message_removals VALUES ('other', ?, '2026-09-01', 'local_delete', '2026-07-25')",
            (IDENTITY_SPELLINGS[2],),
        )
    assert whatsapp.coverage()["removed"]["by_chat"] == {
        IDENTITY_SPELLINGS[1]: {"messages": 2, "by_path": {"local_delete": 2}}
    }


@pytest.mark.parametrize("removed_chat", IDENTITY_SPELLINGS)
def test_removal_identity_grouping_matrix(identity_archive, removed_chat):
    with identity_archive.messages() as conn:
        conn.execute(
            "INSERT INTO message_removals VALUES ('gone', ?, '2026-09-01', 'local_delete', '2026-07-25')",
            (removed_chat,),
        )
    assert whatsapp.coverage()["removed"]["by_chat"] == {
        IDENTITY_SPELLINGS[1]: {"messages": 1, "by_path": {"local_delete": 1}}
    }


@pytest.mark.parametrize("allowed", IDENTITY_SPELLINGS)
def test_removal_canonical_key_stays_allowed_without_listing(identity_archive, monkeypatch, allowed):
    with identity_archive.messages() as conn:
        conn.executemany("DELETE FROM chats WHERE jid=?", [(jid,) for jid in IDENTITY_SPELLINGS])
        conn.execute(
            "INSERT INTO message_removals VALUES ('gone', ?, '2026-09-01', 'local_delete', '2026-07-25')", (allowed,)
        )
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([allowed]))
    assert whatsapp.coverage()["removed"]["by_chat"] == {allowed: {"messages": 1, "by_path": {"local_delete": 1}}}


@pytest.mark.parametrize("observed", IDENTITY_SPELLINGS)
def test_removal_canonical_key_was_observed_without_listing(identity_archive, observed):
    with identity_archive.messages() as conn:
        conn.executemany("DELETE FROM chats WHERE jid=?", [(jid,) for jid in IDENTITY_SPELLINGS])
        conn.execute(
            "INSERT INTO message_removals VALUES ('gone', ?, '2026-09-01', 'local_delete', '2026-07-25')", (observed,)
        )
    assert whatsapp.coverage()["removed"]["by_chat"] == {observed: {"messages": 1, "by_path": {"local_delete": 1}}}


def test_removal_identity_groups_all_spellings_once(identity_archive):
    with identity_archive.messages() as conn:
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-01', 'local_delete', '2026-07-25')",
            [(f"gone-{i}", jid) for i, jid in enumerate(IDENTITY_SPELLINGS)],
        )
    removed = whatsapp.coverage()["removed"]
    assert (
        removed["by_chat"] == {IDENTITY_SPELLINGS[1]: {"messages": 3, "by_path": {"local_delete": 3}}}
        and not removed["truncated"]
    )
    assert (
        next(row for row in whatsapp.coverage(by_chat=True)["items"] if row["chat_jid"] == IDENTITY_SPELLINGS[1])[
            "removed"
        ]
        == 3
    )


@pytest.mark.parametrize("others", [49, 50])
def test_removal_limit_counts_people_not_spellings(identity_archive, others):
    with identity_archive.messages() as conn:
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-01', 'local_delete', '2026-07-25')",
            [
                *[(f"gone-{i}", jid) for i, jid in enumerate(IDENTITY_SPELLINGS)],
                *[(f"person-{i}", f"person-{i}@example.invalid") for i in range(others)],
            ],
        )
    removed = whatsapp.coverage()["removed"]
    assert len(removed["by_chat"]) == 50
    assert removed["truncated"] == (others == 50)
    assert next(iter(removed["by_chat"].items())) == (
        IDENTITY_SPELLINGS[1],
        {"messages": 3, "by_path": {"local_delete": 3}},
    )


def test_removal_temp_aliases_on_read_only_connection(identity_archive):
    conn = whatsapp._connect_messages_db()
    try:
        conn.execute("CREATE TEMP TABLE probe(value TEXT)")
        conn.execute("INSERT INTO temp.probe VALUES ('temp only')")
        assert conn.execute("SELECT value FROM temp.probe").fetchone()[0] == "temp only"
        with pytest.raises(sqlite3.OperationalError, match="readonly"):
            conn.execute("CREATE TABLE main.forbidden(value TEXT)")
    finally:
        conn.close()


@pytest.mark.parametrize("by_chat", [False, True])
def test_removal_block_releases_temp_transaction(removals, monkeypatch, by_chat):
    remove = whatsapp._coverage_removed
    checked_calls = []

    def checked(cur, *args, **kwargs):
        result = remove(cur, *args, **kwargs)
        assert not cur.connection.in_transaction
        assert cur.execute("SELECT COUNT(*) FROM temp.coverage_removal_aliases").fetchone()[0] > 0
        checked_calls.append(True)
        return result

    monkeypatch.setattr(whatsapp, "_coverage_removed", checked)
    whatsapp.coverage(by_chat=by_chat)
    assert checked_calls == [True]


def test_removal_coverage_needs_no_json_functions(identity_archive, monkeypatch):
    statements = []
    connect = whatsapp._connect_messages_db

    def guarded():
        conn = connect()
        conn.set_trace_callback(statements.append)

        def authorize(action, first, second, database, source):
            if action == sqlite3.SQLITE_FUNCTION and str(second or first).lower().startswith("json_"):
                return sqlite3.SQLITE_DENY
            return sqlite3.SQLITE_OK

        conn.set_authorizer(authorize)
        return conn

    monkeypatch.setattr(whatsapp, "_connect_messages_db", guarded)
    assert whatsapp.coverage()["removed"]["messages"] == 0
    whatsapp.coverage(by_chat=True)
    assert not any("json_" in sql.lower() for sql in statements)


def test_removal_item_phone_only_policy_matches_message_scope(removals, monkeypatch):
    from tests.conftest import BOB_LID

    lid = f"{BOB_LID}@lid"
    with removals.messages() as conn:
        conn.execute("DELETE FROM messages WHERE chat_jid=?", (BOB,))
        conn.execute("INSERT INTO chats(jid) VALUES (?)", (lid,))
        conn.executemany(
            "INSERT INTO messages(id,chat_jid,timestamp) VALUES ('live', ?, '2026-07-24')", [(BOB,), (lid,)]
        )
        conn.execute(
            "INSERT INTO message_removals VALUES ('lid-only', ?, '2026-09-01', 'local_delete', '2026-07-25')", (lid,)
        )
    monkeypatch.setenv("WHATSAPP_ALLOWED_CHATS", BOB)
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BOB]))
    rows = whatsapp.coverage(by_chat=True)["items"]
    assert len(rows) == 1
    aggregate = whatsapp.coverage(chat_jid=BOB)
    assert rows[0]["chat_jid"] == BOB
    assert rows[0]["messages"] == aggregate["total_messages"] == 1
    assert rows[0]["removed"] == aggregate["removed"]["messages"] == 1


@pytest.mark.parametrize("capped", [False, True])
def test_removal_page_does_not_duplicate_split_twins(removals, monkeypatch, capped):
    from tests.conftest import BOB_LID, BOB_PN

    lids = [f"{BOB_LID}@lid", "123456789012345@lid"]
    with removals.whatsmeow() as conn:
        conn.execute("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", ("123456789012345", BOB_PN))
    with removals.messages() as conn:
        for lid in lids:
            conn.execute("INSERT INTO chats(jid) VALUES (?)", (lid,))
            conn.execute("INSERT INTO messages(id,chat_jid,timestamp) VALUES ('lid-live', ?, '2026-09-01')", (lid,))
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-02', 'local_delete', '2026-07-25')",
            [(f"gone-{n}", BOB) for n in range(10)],
        )
    if capped:
        monkeypatch.setattr(whatsapp, "_chat_twin_cap", lambda cur: 0)
    rows = whatsapp.coverage(by_chat=True)["items"]
    assert sum(row["removed"] for row in rows) == whatsapp.coverage()["removed"]["messages"]
    assert next(row for row in rows if row["chat_jid"] == BOB)["removed"] == 11
    assert all(row["removed"] == 0 for row in rows if row["chat_jid"] in lids)


@pytest.mark.parametrize("path", ["local_delete", "chat_delete", "delete_for_me", "orphan"])
def test_removal_unknown_message_time(removals, path):
    with removals.messages() as conn:
        conn.execute("INSERT INTO message_removals VALUES ('unknown-time', ?, '2026-09-04', ?, NULL)", (ALICE, path))
    result = whatsapp.coverage()["removed"]
    assert result["messages"] == 3 and result["last_removed_at"] == "2026-09-04"
    assert whatsapp.coverage(after="2026-07-01")["removed"]["messages"] == 2


@pytest.mark.parametrize("after", [None, "2026-07-01"])
def test_removal_hint_names_local_cleanup(removals, after):
    hint = whatsapp.coverage(after=after)["hint"]
    assert "may have been emptied locally" in hint and "removed.by_chat" in hint
    assert "removed.first_message_time..last_message_time" in hint
    assert "usually means" not in hint
    assert "Only local_delete removals may return" in hint
    assert (
        "1 messages were deleted on WhatsApp through delete_chat / delete_messages_for_me and cannot be refilled"
        in hint
    )
    assert "downtime or history never synced" in hint


def test_removal_message_range_does_not_blame_unrelated_gap(removals):
    with removals.messages() as conn:
        conn.execute("DELETE FROM message_removals")
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-01', 'local_delete', ?)",
            [
                ("old", ALICE, "2025-11-01 00:00:00+00:00"),
                ("unknown", ALICE, None),
            ],
        )
    result = whatsapp.coverage()
    removed = result["removed"]
    assert removed["first_removed_at"] == "2026-09-01"
    assert removed["first_message_time"] == removed["last_message_time"] == "2025-11-01 00:00:00+00:00"
    assert any(gap["from"].startswith("2026-07-22") for gap in result["gaps"])
    assert "may have been emptied locally" in result["hint"]
    assert "was emptied locally" not in result["hint"]
    scoped = whatsapp.coverage(after="2026-07-22", before="2026-08-05")["removed"]
    assert scoped["messages"] == 0 and scoped["first_message_time"] is None


def test_removal_page_uses_one_probe_and_grouped_scan(removals, monkeypatch):
    statements = []
    connect = whatsapp._connect_messages_db

    def traced():
        conn = connect()
        conn.set_trace_callback(statements.append)
        return conn

    monkeypatch.setattr(whatsapp, "_connect_messages_db", traced)
    assert len(whatsapp.coverage(by_chat=True)["items"]) > 1
    assert sum("sqlite_master" in sql and "name='message_removals'" in sql for sql in statements) == 1
    assert sum("FROM message_removals" in sql for sql in statements) == 1  # grouped page query only


def test_removal_page_identity_lookup_is_scoped(removals, monkeypatch):
    statements = []
    connect = whatsapp._connect_messages_db

    def traced():
        conn = connect()
        conn.set_trace_callback(statements.append)
        return conn

    monkeypatch.setattr(whatsapp, "_connect_messages_db", traced)
    whatsapp.coverage(by_chat=True, chat_jid=BOB)
    assert not any(sql.strip() == "SELECT jid FROM chats" for sql in statements)
    lookups = [sql for sql in statements if sql.startswith("SELECT jid FROM chats WHERE jid IN")]
    assert len(lookups) == 1


def test_removal_chat_window_uses_scoped_indexes(removals, monkeypatch):
    with removals.messages() as conn:
        conn.execute("CREATE INDEX message_removals_chat_time ON message_removals(chat_jid, message_timestamp)")
    statements = []
    reader = whatsapp._connect_messages_db()
    reader.set_trace_callback(statements.append)

    class KeptReader:
        def __getattr__(self, name):
            return getattr(reader, name)

        def close(self):
            pass  # Keep the TEMP database alive for EXPLAIN below.

    monkeypatch.setattr(whatsapp, "_connect_messages_db", KeptReader)
    try:
        assert whatsapp.coverage(chat_jid=BOB, after="2026-07-01")["removed"]["messages"] == 1
        queries = [sql for sql in statements if "FROM message_removals" in sql]
        assert len(queries) == 1  # Scoped identities need no tombstone-discovery scan.
        for sql in queries:
            plan = " ".join(row[3] for row in reader.execute("EXPLAIN QUERY PLAN " + sql))
            assert "message_removals_chat_time" in plan
    finally:
        reader.close()


@pytest.mark.parametrize("path", ["local_delete", "chat_delete", "delete_for_me", "orphan"])
def test_removal_breakdown_is_bounded_and_largest_first(removals, path):
    with removals.messages() as conn:
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-01', ?, '2026-07-25')",
            [(f"extra-{i}-{n}", f"empty-{i}@example.invalid", path) for i in range(51) for n in range(i % 4 + 1)],
        )
    result = whatsapp.coverage()["removed"]
    assert len(result["by_chat"]) == 50 and result["truncated"]
    counts = [chat["messages"] for chat in result["by_chat"].values()]
    assert counts == sorted(counts, reverse=True)


def test_coverage_removals_twins_and_runtime(removals, monkeypatch):
    import chat_policy
    from tests.conftest import BOB_LID

    lid = f"{BOB_LID}@lid"
    with removals.messages() as conn:
        conn.execute("INSERT INTO chats(jid, name) VALUES (?, '')", (lid,))
        conn.execute(
            "INSERT INTO message_removals VALUES ('lid-gone', ?, '2026-09-01', 'orphan', '2026-07-25 12:00:00+00:00')",
            (lid,),
        )
    assert whatsapp.coverage(chat_jid=BOB)["removed"]["messages"] == 2
    assert next(row for row in whatsapp.coverage(by_chat=True)["items"] if row["chat_jid"] == BOB)["removed"] == 2
    with removals.messages() as conn:
        conn.execute(
            "CREATE TABLE runtime_settings(key TEXT PRIMARY KEY, value TEXT, updated_at TEXT, version INTEGER)"
        )
        conn.execute("INSERT INTO runtime_settings VALUES ('chats.allowed', ?, '2026-09-01', 1)", (f'["{ALICE}"]',))
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", chat_policy.RuntimeChatPolicy(ChatPolicy.unrestricted()))
    assert whatsapp.coverage()["removed"]["messages"] == 1


@pytest.mark.parametrize("path", ["chat_delete", "delete_for_me", "orphan"])
def test_removal_erasure_paths_name_emptied_chat(removals, path):
    with removals.messages() as conn:
        conn.execute("DELETE FROM messages WHERE chat_jid=?", (BOB,))
        conn.execute("DELETE FROM chats WHERE jid=?", (BOB,))
    with removals.messages() as conn:
        conn.execute("UPDATE message_removals SET path=? WHERE chat_jid=?", (path, BOB))
    removed = whatsapp.coverage()["removed"]
    assert removed["messages"] == 2
    assert removed["by_path"][path] == 1
    assert removed["by_chat"] == {
        ALICE: {"messages": 1, "by_path": {"local_delete": 1}},
        BOB: {"messages": 1, "by_path": {path: 1}},
    }
    assert removed["first_message_time"].startswith("2026-07-25")
    assert removed["last_message_time"].startswith("2026-08-10")
    erased = whatsapp.coverage(chat_jid=BOB)
    assert erased["removed"]["messages"] == 1
    assert erased["removed"]["by_chat"] == {BOB: {"messages": 1, "by_path": {path: 1}}}
    assert erased["removed"]["first_message_time"].startswith("2026-08-10")
    assert erased["removed"]["last_message_time"].startswith("2026-08-10")
    assert BOB not in erased["hint"]
    assert "removed.by_chat" in erased["hint"]
    assert "1 messages were deleted on WhatsApp" in erased["hint"]


@pytest.mark.parametrize("separate_row", [False, True])
def test_removal_scoped_count_matches_page_with_two_lids(removals, separate_row):
    from tests.conftest import BOB_LID, BOB_PN

    second = "123456789012345@lid"
    with removals.whatsmeow() as conn:
        conn.execute("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", (second.split("@")[0], BOB_PN))
    with removals.messages() as conn:
        conn.execute("INSERT INTO chats(jid) VALUES (?)", (f"{BOB_LID}@lid",))
        conn.execute(
            "INSERT INTO message_removals VALUES ('second-lid', ?, '2026-09-01', 'local_delete', '2026-07-25')",
            (second,),
        )
    if separate_row:
        with removals.messages() as conn:
            conn.execute("INSERT INTO chats(jid) VALUES (?)", (second,))
    item = next(row for row in whatsapp.coverage(by_chat=True)["items"] if row["chat_jid"] == BOB)
    aggregate = whatsapp.coverage(chat_jid=BOB)
    assert item["messages"] == aggregate["total_messages"]
    assert item["removed"] == aggregate["removed"]["messages"] == (1 if separate_row else 2)


def test_removal_identity_component_work_is_linear(paired_dbs, monkeypatch):
    import builtins

    size = 4000
    chats = [f"room-{i:04d}@g.us" for i in range(size)]
    visits = 0

    def counted_min(values, **kwargs):
        nonlocal visits
        visits += len(values)
        return builtins.min(values, **kwargs)

    monkeypatch.setattr(whatsapp, "min", counted_min, raising=False)
    with paired_dbs.messages() as conn:
        identities = whatsapp._removal_identities(conn.cursor(), chats)
    assert len(identities.canonical) == size
    assert visits == size  # One singleton candidate, never the shrinking graph.


def test_removal_restoration_uses_canonical_temp_index(identity_archive):
    conn = whatsapp._connect_messages_db()
    try:
        whatsapp._coverage_removed(conn.cursor(), "1=1", ())
        plan = " ".join(
            row[3]
            for row in conn.execute(
                "EXPLAIN QUERY PLAN SELECT jid FROM temp.coverage_removal_aliases WHERE canonical=?", (ALICE,)
            )
        )
        assert "coverage_removal_aliases_canonical" in plan
        assert not conn.in_transaction
    finally:
        conn.close()


@pytest.mark.parametrize(
    "phone_path,lid_path,winner",
    [
        ("delete_for_me", "delete_for_me", "delete_for_me"),
        ("local_delete", "delete_for_me", "delete_for_me"),
        ("delete_for_me", "local_delete", "delete_for_me"),
        ("orphan", "delete_for_me", "delete_for_me"),
        ("chat_delete", "delete_for_me", "chat_delete"),
        ("local_delete", "local_delete", "local_delete"),
    ],
)
def test_removal_counts_one_message_across_twin_copies(identity_archive, phone_path, lid_path, winner):
    with identity_archive.messages() as conn:
        conn.executemany(
            "INSERT INTO message_removals VALUES ('same-id', ?, ?, ?, '2026-07-25')",
            [(IDENTITY_SPELLINGS[0], "2026-09-01", phone_path), (IDENTITY_SPELLINGS[2], "2026-09-02", lid_path)],
        )
    result = whatsapp.coverage()
    removed = result["removed"]
    assert removed["messages"] == sum(removed["by_path"].values()) == removed["by_path"][winner] == 1
    assert removed["first_removed_at"] == "2026-09-01"
    assert removed["last_removed_at"] == "2026-09-02"
    assert sum(row["removed"] for row in whatsapp.coverage(by_chat=True)["items"]) == 1
    assert whatsapp.coverage(chat_jid=ALICE)["removed"]["messages"] == 1
    assert sum(chat["messages"] for chat in removed["by_chat"].values()) == 1
    assert next(iter(removed["by_chat"].values()))["by_path"] == {winner: 1}
    if winner != "local_delete":
        assert "1 messages were deleted on WhatsApp" in result["hint"]
        assert "2 messages were deleted on WhatsApp" not in result["hint"]


def test_removal_twin_dedup_keeps_known_message_time(identity_archive):
    with identity_archive.messages() as conn:
        conn.executemany(
            "INSERT INTO message_removals VALUES ('same-id', ?, ?, 'local_delete', ?)",
            [
                (IDENTITY_SPELLINGS[0], "2026-09-01", "2026-07-25"),
                (IDENTITY_SPELLINGS[2], "2026-09-02", None),
            ],
        )
    removed = whatsapp.coverage()["removed"]
    assert removed["messages"] == 1
    assert removed["first_message_time"] == removed["last_message_time"] == "2026-07-25"


def test_removal_duplicate_twins_keep_page_ownership(removals):
    from tests.conftest import BOB_LID, BOB_PN

    second = "123456789012345@lid"
    with removals.whatsmeow() as conn:
        conn.execute("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", (second.split("@")[0], BOB_PN))
    with removals.messages() as conn:
        conn.execute("DELETE FROM message_removals")
        conn.executemany("INSERT INTO chats(jid) VALUES (?)", [(f"{BOB_LID}@lid",), (second,)])
        conn.executemany(
            "INSERT INTO message_removals VALUES ('same-id', ?, '2026-09-01', ?, '2026-07-25')",
            [(BOB, "local_delete"), (second, "delete_for_me")],
        )
    items = []
    cursor = None
    while True:
        page = whatsapp.coverage(by_chat=True, limit=1, cursor=cursor)
        items.extend(page["items"])
        cursor = page["next_cursor"]
        if cursor is None:
            break
    assert sum(row["removed"] for row in items) == whatsapp.coverage()["removed"]["messages"] == 1
    phone = next(row for row in items if row["chat_jid"] == BOB)
    assert phone["removed"] == whatsapp.coverage(chat_jid=BOB)["removed"]["messages"] == 0


def test_removal_restoration_after_ledgered_lid_migration(identity_archive):
    lid = IDENTITY_SPELLINGS[2]
    with identity_archive.messages() as conn:
        conn.execute("CREATE TABLE lid_chat_migrations(lid_jid TEXT PRIMARY KEY, phone_jid TEXT, migrated_at TEXT)")
        conn.execute("INSERT INTO lid_chat_migrations VALUES (?, ?, '2026-09-02')", (lid, ALICE))
        conn.execute("DELETE FROM chats WHERE jid=?", (lid,))
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-01', 'local_delete', '2026-07-25')",
            [("restored", lid), ("still-gone", lid)],
        )
        conn.execute("INSERT INTO messages(id,chat_jid,timestamp) VALUES ('restored', ?, '2026-07-25')", (ALICE,))
    removed = whatsapp.coverage()["removed"]
    assert removed["messages"] == removed["by_path"]["local_delete"] == 1
    assert sum(chat["messages"] for chat in removed["by_chat"].values()) == 1
    with identity_archive.messages() as conn:
        assert conn.execute("SELECT COUNT(*) FROM message_removals WHERE chat_jid=?", (lid,)).fetchone()[0] == 2


def test_removal_ranking_work_only_visits_duplicate_copies(identity_archive):
    visits = 0

    class CountedRowNumber:
        def __init__(self):
            self.row = 0

        def step(self):
            nonlocal visits
            visits += 1
            self.row += 1

        def value(self):
            return self.row

        def inverse(self):
            pass

        def finalize(self):
            return self.row

    with identity_archive.messages() as conn:
        conn.executemany(
            "INSERT INTO message_removals VALUES ('duplicate', ?, '2026-09-01', 'chat_delete', '2026-07-25')",
            [(IDENTITY_SPELLINGS[0],), (IDENTITY_SPELLINGS[2],)],
        )
    reader = whatsapp._connect_messages_db()
    reader.create_window_function("row_number", 0, CountedRowNumber)
    try:
        for start, end in [(0, 2000), (2000, 4000)]:
            with identity_archive.messages() as conn:
                conn.executemany(
                    "INSERT INTO message_removals VALUES (?, ?, '2026-09-01', 'chat_delete', '2026-07-25')",
                    [(f"single-{i}", ALICE) for i in range(start, end)],
                )
            visits = 0
            removed = whatsapp._coverage_removed(reader.cursor(), "1=1", ())
            assert removed["messages"] == end + 1
            assert visits == 2  # SQLite runs ranking only for the two copies.
    finally:
        reader.close()


@pytest.mark.parametrize("known", [None, "local_delete", "orphan", "delete_for_me", "chat_delete"])
def test_removal_unknown_path_makes_no_recovery_claim(identity_archive, known):
    with identity_archive.messages() as conn:
        conn.execute(
            "INSERT INTO message_removals VALUES ('same-id', ?, '2026-09-02', 'future_path', '2026-07-25')",
            (IDENTITY_SPELLINGS[0],),
        )
        if known:
            conn.execute(
                "INSERT INTO message_removals VALUES ('same-id', ?, '2026-09-01', ?, '2026-07-25')",
                (IDENTITY_SPELLINGS[2], known),
            )
    result = whatsapp.coverage()
    removed = result["removed"]
    assert removed["messages"] == 1
    assert removed["by_path"].get(known or "future_path") == 1
    if known is None:
        assert removed["by_chat"] == {}
        assert removed["first_message_time"] is None
        assert "cannot be refilled" not in result["hint"]
        assert "removals may return" not in result["hint"]
    else:
        assert sum(chat["messages"] for chat in removed["by_chat"].values()) == 1
        assert next(iter(removed["by_chat"].values()))["by_path"] == {known: 1}
        assert removed["first_message_time"] == removed["last_message_time"] == "2026-07-25"
        if known != "local_delete":
            assert "1 messages were deleted on WhatsApp" in result["hint"]


@pytest.mark.parametrize("pinned_phone", IDENTITY_SPELLINGS[:2])
@pytest.mark.parametrize("live_phone", IDENTITY_SPELLINGS[:2])
def test_removal_identity_prefers_pinned_ledger_after_remap(identity_archive, pinned_phone, live_phone):
    lid = IDENTITY_SPELLINGS[2]
    with identity_archive.whatsmeow() as conn:
        conn.execute("UPDATE whatsmeow_lid_map SET pn=? WHERE lid=?", (BOB.split("@")[0], lid.split("@")[0]))
    with identity_archive.messages() as conn:
        conn.execute("CREATE TABLE lid_chat_migrations(lid_jid TEXT PRIMARY KEY, phone_jid TEXT, migrated_at TEXT)")
        conn.execute("INSERT INTO lid_chat_migrations VALUES (?, ?, '2026-09-02')", (lid, pinned_phone))
        conn.execute("INSERT OR IGNORE INTO chats(jid, name) VALUES (?, 'Bob')", (BOB,))
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-01', 'local_delete', '2026-07-25')",
            [("restored", lid), ("still-gone", lid)],
        )
        conn.executemany(
            "INSERT INTO messages(id,chat_jid,timestamp) VALUES (?, ?, '2026-07-25')",
            [("restored", live_phone), ("still-gone", BOB)],
        )
    result = whatsapp.coverage()["removed"]
    assert result["messages"] == 1
    assert result["by_chat"] == {IDENTITY_SPELLINGS[1]: {"messages": 1, "by_path": {"local_delete": 1}}}
    assert whatsapp.coverage(chat_jid=ALICE)["removed"]["messages"] == 1
    assert whatsapp.coverage(chat_jid=BOB)["removed"]["messages"] == 0
    reader = whatsapp._connect_messages_db()
    traces = []
    reader.set_trace_callback(traces.append)
    try:
        identities = whatsapp._removal_identities(reader.cursor(), [lid, BOB])
        assert identities.canonical[lid] == identities.canonical[pinned_phone]
        assert identities.canonical[lid] != identities.canonical[BOB]
        assert sum(sql.startswith("SELECT lid_jid, phone_jid FROM lid_chat_migrations") for sql in traces) == 1
    finally:
        reader.close()


@pytest.mark.parametrize("erased_path", ["chat_delete", "delete_for_me", "orphan"])
def test_removal_mixed_paths_share_one_canonical_conversation(identity_archive, monkeypatch, erased_path):
    with identity_archive.messages() as conn:
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-02', ?, ?)",
            [
                ("local", IDENTITY_SPELLINGS[0], "local_delete", "2026-07-25"),
                ("erased", IDENTITY_SPELLINGS[1], erased_path, "2026-08-10"),
                ("erased", IDENTITY_SPELLINGS[2], erased_path, "2026-08-10"),
            ],
        )
    removed = whatsapp.coverage()["removed"]
    assert removed["by_chat"] == {
        IDENTITY_SPELLINGS[1]: {"messages": 2, "by_path": {"local_delete": 1, erased_path: 1}}
    }
    assert removed["first_message_time"] == "2026-07-25"
    assert removed["last_message_time"] == "2026-08-10"
    items = []
    cursor = None
    while True:
        page = whatsapp.coverage(by_chat=True, limit=1, cursor=cursor)
        items.extend(page["items"])
        cursor = page["next_cursor"]
        if cursor is None:
            break
    assert sum(item["removed"] for item in items) == removed["messages"] == 2
    monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BOB]))
    hidden = whatsapp.coverage()["removed"]
    assert hidden["messages"] == 0
    assert hidden["by_chat"] == {}
    assert not any(hidden["by_path"].values())


@pytest.mark.parametrize("path", ["local_delete", "chat_delete", "delete_for_me", "orphan"])
def test_removal_hint_omits_unknown_message_time_bounds(removals, path):
    with removals.messages() as conn:
        conn.execute("DELETE FROM message_removals")
        conn.execute(
            "INSERT INTO message_removals VALUES ('unknown-time', ?, '2026-09-04', ?, NULL)",
            (ALICE, path),
        )
    result = whatsapp.coverage()
    assert result["removed"]["first_message_time"] is None
    assert result["removed"]["last_message_time"] is None
    assert "removed.first_message_time" not in result["hint"]
    assert "removed.last_message_time" not in result["hint"]
    assert "Inspect removed.by_chat for conversations and their removal paths." in result["hint"]
    assert "Only local_delete removals may return through request_history." in result["hint"]
    if path != "local_delete":
        assert "cannot be refilled" in result["hint"]


@pytest.mark.parametrize("reverse", [False, True])
def test_removal_breakdown_ties_have_deterministic_order_and_cut(removals, monkeypatch, reverse):
    # One largest chat and 50 tied chats: the last tied JID must be cut.
    chats = [f"empty-{i:02}@example.invalid" for i in range(51)]
    with removals.messages() as conn:
        conn.execute("DELETE FROM message_removals")
        conn.executemany(
            "INSERT INTO message_removals VALUES (?, ?, '2026-09-01', ?, '2026-07-25')",
            [
                *[(f"gone-{i}", chat, "chat_delete") for i, chat in reversed(list(enumerate(chats)))],
                ("extra", chats[-1], "local_delete"),
            ],
        )
    connect = whatsapp._connect_messages_db

    def reader():
        conn = connect()
        conn.execute(f"PRAGMA reverse_unordered_selects = {int(reverse)}")
        return conn

    monkeypatch.setattr(whatsapp, "_connect_messages_db", reader)
    removed = whatsapp.coverage()["removed"]
    assert list(removed["by_chat"]) == [chats[-1], *chats[:49]]
    assert removed["truncated"] is True
    assert removed["by_chat"][chats[-1]] == {
        "messages": 2,
        "by_path": {"local_delete": 1, "chat_delete": 1},
    }
    assert all(chat["messages"] == 1 for chat in list(removed["by_chat"].values())[1:])
