"""sender_name, mentioned_names and mentions of this account."""

import sqlite3
from datetime import datetime

import pytest

import main
import whatsapp
from tests.conftest import (
    BOB,
    BOB_LID,
    BOB_PN,
    CARLA,
    FAMILY,
    make_paired_store,
)

OWNER_PHONE = "5511999999999"
OWNER_LID = "100000000000001"
OTHER = "5511777777777"


def test_resolve_person_name_order():
    assert whatsapp.resolve_person_name("Alice", "bobby", "Eve") == "Alice"
    assert whatsapp.resolve_person_name(None, "Bob", "Eve") == "Bob"
    assert whatsapp.resolve_person_name("5511999999999", None, "Eve") == "Eve"
    assert whatsapp.resolve_person_name(None, "5511888888888", None) is None
    assert whatsapp.resolve_person_name("  ", "", None) is None
    assert whatsapp.resolve_person_name("5511888888888@s.whatsapp.net", None, "Eve") == "Eve"
    assert whatsapp.resolve_person_name("+55 (11) 88888-8888", "Alice", None) == "Alice"
    assert whatsapp.first_person_name("5511888888888", "Alice") == "Alice"


def test_person_name_normalizes_before_classifying():
    numbers = (
        "+55 (11) 88888-8888",
        "+55(11)88888-8888",
        "+55 11 88888-8888",
        "+5511888888888",
        "+1 954-555-0100",
        "+19545550100",
        "+1 (954) 555-0100",
        "+\u0665\u0665 (\u0661\u0661) \u0668\u0668\u0668\u0668\u0668-\u0668\u0668\u0668\u0668",
    )
    noise = [chr(n) for n in range(0x20)] + ["\x7f", "\x85"]
    noise += list(
        "\u00ad\u061c\u200b\u200c\u200d\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2060\u2066\u2067\u2068\u2069\ufeff"
        "\u00a0\u1680\u2000\u2003\u2028\u2029\u202f\u205f\u3000"
        "+()-.,;:!?'\"/#*"
    )
    for number in numbers:
        for mark in noise:
            for sample in (mark + number, number[:1] + mark + number[1:], number + mark):
                assert whatsapp.first_person_name(sample) is None
                assert whatsapp.first_person_name(sample, "Alice") == "Alice"
    assert whatsapp.first_person_name("Álice") == "Álice"
    assert whatsapp.first_person_name("Alice 😀") == "Alice 😀"
    assert whatsapp.first_person_name("山田") == "山田"
    assert whatsapp.first_person_name("علي") == "علي"
    assert whatsapp.first_person_name("Alice\u200e") == "Alice"
    assert whatsapp.first_person_name("Alice\u00a0\u2003Bob") == "Alice Bob"
    capped = whatsapp.first_person_name("A" * 100 + "\x00" + "B" * 130)
    assert capped is not None and "\x00" not in capped and len(capped) == 200


def test_parse_owner_users_rejects_a_bad_entry_without_echoing_it():
    assert whatsapp.parse_owner_users("") == set()
    assert whatsapp.parse_owner_users(f"{OWNER_PHONE}, {BOB}, {OWNER_LID}@lid") == {OWNER_PHONE, BOB_PN, OWNER_LID}
    with pytest.raises(ValueError) as exc:
        whatsapp.parse_owner_users("not-a-jid")
    assert "not-a-jid" not in str(exc.value)
    with pytest.raises(ValueError):
        whatsapp.parse_owner_users(FAMILY)


def _message(sender: str, mentions: str | None = None, *, from_me: bool = False) -> whatsapp.Message:
    return whatsapp.Message(
        timestamp=datetime(2026, 9, 4, 10, 0, 0),
        sender=sender,
        content="hello",
        is_from_me=from_me,
        chat_jid=FAMILY,
        id="M1",
        mentions=mentions,
    )


def _set_chat_name(store, jid: str, name: str) -> None:
    with store.messages() as conn:
        conn.execute("UPDATE chats SET name = ? WHERE jid = ?", (name, jid))


def _set_contact(store, jid: str, full, push, first, business) -> None:
    with store.whatsmeow() as conn:
        conn.execute("DELETE FROM whatsmeow_contacts WHERE their_jid = ?", (jid,))
        conn.execute(
            "INSERT INTO whatsmeow_contacts VALUES ('me', ?, ?, ?, ?, ?)",
            (jid, first, full, push, business),
        )
    whatsapp._reset_name_cache()


def test_sender_name_uses_each_source(paired_dbs):
    # An old chat label stays on the row. The saved contact still wins.
    _set_chat_name(paired_dbs, BOB, "Eve")
    _set_contact(paired_dbs, BOB, "Alice", "bobby", "Bob", "Eve")
    row = whatsapp.msg_to_dict(_message(BOB_PN))
    assert row["chat_jid"].endswith("@g.us")
    assert row["sender_name"] == "Alice"
    assert row["sender_name_unknown"] is False

    _set_contact(paired_dbs, BOB, None, "bobby", "Alice", "Eve")
    row = whatsapp.msg_to_dict(_message(BOB_PN))
    assert row["sender_name"] == "Alice"  # saved first name beats push and the chat label

    _set_contact(paired_dbs, BOB, None, "Bob", None, "Eve")
    row = whatsapp.msg_to_dict(_message(BOB_PN))
    assert row["sender_name"] == "Bob"
    assert row["sender_push_name"] == "Bob"

    _set_contact(paired_dbs, CARLA, None, None, None, "Eve")
    row = whatsapp.msg_to_dict(_message(CARLA.split("@")[0]))
    assert row["sender_name"] == "Eve"
    assert row["sender_name_unknown"] is False

    _set_contact(paired_dbs, BOB, None, None, None, None)
    row = whatsapp.msg_to_dict(_message(BOB_PN))
    assert row["sender_name"] == "Eve"  # chat label only when nothing else names the person
    assert row["sender_name_unknown"] is False


def test_sender_name_unknown_when_the_label_is_not_a_name(paired_dbs):
    _set_contact(paired_dbs, BOB, None, None, None, None)
    _set_chat_name(paired_dbs, BOB, "😀")
    whatsapp._reset_name_cache()
    row = whatsapp.msg_to_dict(_message(BOB_PN))
    assert row["sender_name"] is None
    assert row["sender_name_unknown"] is True
    assert row["sender_phone"] == BOB_PN
    assert row["sender_display"] == BOB_PN

    _set_chat_name(paired_dbs, BOB, BOB_PN)
    whatsapp._reset_name_cache()
    row = whatsapp.msg_to_dict(_message(BOB_PN))
    assert row["sender_name"] is None
    assert row["sender_name_unknown"] is True
    assert row["sender_phone"] == BOB_PN
    assert row["sender_display"] == BOB_PN


def test_one_lid_does_not_hide_another_lids_saved_name(paired_dbs):
    other_lid = "100000000000007"
    _set_contact(paired_dbs, BOB, None, "Bob", None, None)
    _set_contact(paired_dbs, f"{BOB_LID}@lid", None, None, None, None)
    _set_contact(paired_dbs, f"{other_lid}@lid", "Alice", None, None, None)
    with paired_dbs.whatsmeow() as conn:
        conn.execute("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", (other_lid, BOB_PN))
    whatsapp._reset_name_cache()

    whatsapp.person_display_name(f"{BOB_LID}@lid")
    assert not whatsapp._cache_get("pn_to_lid", BOB_PN)[0]
    assert whatsapp.person_display_name(BOB) == "Alice"
    assert set(whatsapp._cache_get("pn_to_lid", BOB_PN)[1]) == {BOB_LID, other_lid}

    whatsapp._reset_name_cache()
    assert whatsapp.person_display_name(BOB) == "Alice"
    assert set(whatsapp._cache_get("pn_to_lid", BOB_PN)[1]) == {BOB_LID, other_lid}
    assert whatsapp.person_display_name(f"{other_lid}@lid") == "Alice"


def test_lid_saved_name_beats_the_phone_push(paired_dbs):
    _set_contact(paired_dbs, BOB, None, "Bob", None, None)
    _set_contact(paired_dbs, f"{BOB_LID}@lid", "Alice", None, None, None)
    row = whatsapp.msg_to_dict(_message(BOB_LID))
    assert row["sender_name"] == "Alice"
    mention = whatsapp.msg_to_dict(_message("5511666666666", BOB_LID))
    assert mention["mentioned_names"] == ["Alice"]


def test_sender_name_unknown_when_nobody_is_named(paired_dbs):
    row = whatsapp.msg_to_dict(_message("1000000000000030"))
    assert row["sender_name"] is None
    assert row["sender_name_unknown"] is True
    assert row["sender_display"] == "1000000000000030@lid"
    mine = whatsapp.msg_to_dict(_message(OWNER_PHONE, from_me=True))
    assert mine["sender_name"] == "Me"
    assert mine["sender_name_unknown"] is False


def _paired_owner(tmp_path, monkeypatch):
    store = make_paired_store(tmp_path)
    with store.whatsmeow() as conn:
        conn.execute("DELETE FROM whatsmeow_contacts WHERE their_jid IN (?, ?)", (BOB, f"{OWNER_PHONE}@s.whatsapp.net"))
        conn.execute("CREATE TABLE whatsmeow_device (jid TEXT PRIMARY KEY, lid TEXT)")
        conn.execute(
            "INSERT INTO whatsmeow_device VALUES (?, ?)",
            (f"{OWNER_PHONE}.0:23@s.whatsapp.net", f"{OWNER_LID}:23@lid"),
        )
        conn.execute(
            "INSERT INTO whatsmeow_contacts (our_jid, their_jid, first_name, full_name, push_name, business_name)"
            " VALUES ('me', ?, NULL, 'Eve', 'bobby', NULL)",
            (f"{OWNER_PHONE}@s.whatsapp.net",),
        )
        conn.execute(
            "INSERT INTO whatsmeow_contacts (our_jid, their_jid, first_name, full_name, push_name, business_name)"
            " VALUES ('me', ?, NULL, NULL, 'Bob', NULL)",
            (BOB,),
        )
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(store.messages_db))
    monkeypatch.setattr(whatsapp, "WHATSMEOW_DB_PATH", str(store.whatsmeow_db))
    whatsapp._reset_name_cache()
    whatsapp._reset_schema_cache()
    whatsapp._reset_owner_cache()
    return store


def test_mentioned_names_follow_mentioned_jids(tmp_path, monkeypatch):
    _paired_owner(tmp_path, monkeypatch)
    row = whatsapp.msg_to_dict(_message("5511666666666", f"{OWNER_LID},{BOB_PN},{OTHER}"))
    assert [entry["jid"] for entry in row["mentioned_jids"]]
    assert row["mentioned_names"] == ["Eve", "Bob", None]
    assert len(row["mentioned_names"]) == len(row["mentioned_jids"])
    assert row["mentions_me"] is True
    assert row["mentions_owner"] is False


def test_mentions_me_matches_phone_and_lid(tmp_path, monkeypatch):
    _paired_owner(tmp_path, monkeypatch)
    by_phone = whatsapp.msg_to_dict(_message(BOB_PN, OWNER_PHONE))
    by_lid = whatsapp.msg_to_dict(_message(BOB_PN, f"{OWNER_LID}@lid"))
    assert by_phone["mentions_me"] is True
    assert by_lid["mentions_me"] is True
    quiet = whatsapp.msg_to_dict(_message(BOB_PN, None))
    assert quiet["mentions_me"] is False
    assert quiet["mentions_owner"] is False
    assert quiet["mentioned_names"] is None


def test_mentions_owner_is_only_the_configured_extra(tmp_path, monkeypatch):
    _paired_owner(tmp_path, monkeypatch)
    monkeypatch.setenv("WHATSAPP_OWNER_JIDS", OTHER)
    row = whatsapp.msg_to_dict(_message(BOB_PN, f"{OTHER},{OWNER_PHONE}"))
    assert row["mentions_me"] is True
    assert row["mentions_owner"] is True
    own = whatsapp.msg_to_dict(_message(BOB_PN, OWNER_LID))
    assert own["mentions_me"] is True
    assert own["mentions_owner"] is False


def _unread_store(tmp_path, monkeypatch):
    store = _paired_owner(tmp_path, monkeypatch)
    with sqlite3.connect(store.messages_db) as conn:
        conn.executemany(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, mentions) VALUES (?,?,?,?,?,?,?)",
            [
                ("m1", FAMILY, BOB_PN, "ping", "2026-09-04 10:00:00", 0, OWNER_LID),
                ("m2", f"{OWNER_PHONE}@s.whatsapp.net", BOB_PN, "hello", "2026-09-04 09:00:00", 0, None),
            ],
        )
    whatsapp._reset_schema_cache()
    return store


def test_list_unread_can_keep_only_mentions(tmp_path, monkeypatch):
    _unread_store(tmp_path, monkeypatch)
    listed = main.list_unread(include_snoozed=True, exclude_muted=False)
    flags = {chat["chat_jid"]: chat["mentions_me"] for chat in listed["chats"]}
    assert flags[FAMILY] is True
    assert flags[f"{OWNER_PHONE}@s.whatsapp.net"] is False
    only = main.list_unread(only_mentions_me=True, include_snoozed=True, exclude_muted=False)
    assert [chat["chat_jid"] for chat in only["chats"]] == [FAMILY]
    assert only["chats"][0]["messages"][0]["mentions_me"] is True
    assert only["chats"][0]["messages"][0]["mentioned_names"] == ["Eve"]


def test_list_unanswered_highlights_and_filters_mentions(tmp_path, monkeypatch):
    _unread_store(tmp_path, monkeypatch)
    page = main.list_unanswered(include_snoozed=True, exclude_muted=False, hide_handled=False)
    by_jid = {item["jid"]: item for item in page["items"]}
    assert by_jid[FAMILY]["mentions_me"] is True
    assert by_jid[f"{OWNER_PHONE}@s.whatsapp.net"]["mentions_me"] is False
    only = main.list_unanswered(only_mentions_me=True, include_snoozed=True, exclude_muted=False, hide_handled=False)
    assert [item["jid"] for item in only["items"]] == [FAMILY]
    assert main.list_unanswered(only_mentions_me=True, count_only=True, hide_handled=False, exclude_muted=False) == {
        "count": 1
    }
