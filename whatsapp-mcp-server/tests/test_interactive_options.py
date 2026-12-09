"""Interactive message options survive SQLite -> shared projection -> MCP reads and untrusted wrapping."""

from __future__ import annotations

import json

import export
import main
import whatsapp
from tests.conftest import ALICE
from untrusted import CLOSE_TAG, OPEN_TAG, WRAP_ENV, clean_untrusted


def test_interactive_options_across_all_types_and_readers(paired_dbs, tmp_path, monkeypatch):
    samples = [
        (
            "BTN1",
            "Choose:\n[Options: 1) Consultation (id=btn-1)]",
            {"message_type": "buttons", "options": [{"kind": "button", "id": "btn-1", "label": "Consultation"}]},
        ),
        (
            "LST1",
            "Pick clinic\n[Options: 1) Central — Open 08:00-18:00 (id=row-1)]",
            {
                "message_type": "list",
                "options": [
                    {
                        "kind": "list_row",
                        "section": "Zone 1",
                        "id": "row-1",
                        "label": "Central",
                        "description": "Open 08:00-18:00",
                    }
                ],
            },
        ),
        (
            "INT1",
            "Help?\n[Options: 1) Yes (id=qr-1) | 2) Visit (link: https://example.com) | 3) Schedule (form, cannot be answered)]",
            {
                "message_type": "interactive",
                "options": [
                    {"kind": "quick_reply", "id": "qr-1", "label": "Yes"},
                    {"kind": "url", "label": "Visit", "target": "https://example.com"},
                    {"kind": "form", "label": "Schedule"},
                ],
            },
        ),
        (
            "TPL1",
            "Confirm?\n[Options: 1) Confirm (id=tpl-0) | 2) Support (call: +15551234567)]",
            {
                "message_type": "template",
                "options": [
                    {"kind": "quick_reply", "id": "tpl-0", "label": "Confirm", "index": 0},
                    {"kind": "call", "label": "Support", "target": "+15551234567", "index": 1},
                ],
            },
        ),
        ("PLAIN1", "just text", None),
    ]

    with paired_dbs.messages() as conn:
        conn.execute("ALTER TABLE messages ADD COLUMN interactive_options TEXT")
        conn.execute("DELETE FROM messages")
        for idx, (msg_id, content, opts) in enumerate(samples):
            conn.execute(
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, interactive_options) "
                "VALUES (?, ?, '5511999999999', ?, ?, 0, ?)",
                (
                    msg_id,
                    ALICE,
                    content,
                    f"2026-12-08 10:00:0{idx}+00:00",
                    json.dumps(opts) if opts is not None else None,
                ),
            )
    whatsapp._reset_schema_cache()
    monkeypatch.setenv("WHATSAPP_EXPORT_DIR", str(tmp_path / "exports"))

    page = main.list_messages(chat_jid=ALICE, include_context=False, sort_by="oldest")
    by_id = {row["id"]: row for row in page["items"]}
    for msg_id, _, expected in samples:
        assert by_id[msg_id]["interactive_options"] == expected

    # get_message_context surfaces interactive_options on the focus message.
    ctx = main.get_message_context(chat_jid=ALICE, message_id="TPL1")
    assert ctx["message"]["interactive_options"] == samples[3][2]

    # fields projection and omit_nulls work cleanly.
    projected = main.list_messages(
        chat_jid=ALICE, include_context=False, sort_by="oldest", fields=["id", "interactive_options"]
    )["items"]
    assert all(set(row) == {"id", "interactive_options"} for row in projected)
    compact = main.list_messages(chat_jid=ALICE, include_context=False, sort_by="oldest", omit_nulls=True)["items"]
    compact_by_id = {row["id"]: row for row in compact}
    assert "interactive_options" in compact_by_id["BTN1"]
    assert "interactive_options" not in compact_by_id["PLAIN1"]

    # export_messages supports interactive_options as a selectable field.
    exported = export.export_messages(chat_jid=ALICE, fields=["id", "interactive_options"], out_path="opts.ndjson")
    with open(exported["path"], encoding="utf-8") as handle:
        written = {row["id"]: row["interactive_options"] for row in map(json.loads, handle)}
    assert written == {msg_id: expected for msg_id, _, expected in samples}


def test_legacy_store_without_column_and_corrupt_json(paired_dbs):
    with paired_dbs.messages() as conn:
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) "
            "VALUES ('LEGACY1', ?, '5511999999999', 'hello', '2026-12-08 10:00:00+00:00', 0)",
            (ALICE,),
        )
    whatsapp._reset_schema_cache()
    rows = main.list_messages(chat_jid=ALICE, include_context=False)["items"]
    assert any(r["id"] == "LEGACY1" and r["interactive_options"] is None for r in rows)

    with paired_dbs.messages() as conn:
        conn.execute("ALTER TABLE messages ADD COLUMN interactive_options TEXT")
        for idx, bad in enumerate(
            [
                "not json",
                "{}",
                json.dumps({"message_type": "unknown", "options": [{"kind": "button", "label": "X"}]}),
                json.dumps({"message_type": "buttons", "options": []}),
                json.dumps({"message_type": "buttons", "options": [{"kind": "invalid", "label": "X"}]}),
                "x" * 70000,
                "[" * 2000 + "]" * 2000,
            ]
        ):
            conn.execute(
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, interactive_options) "
                "VALUES (?, ?, '5511999999999', 'bad', ?, 0, ?)",
                (f"BAD{idx}", ALICE, f"2026-12-08 11:00:0{idx}+00:00", bad),
            )
    whatsapp._reset_schema_cache()
    after = {
        r["id"]: r["interactive_options"] for r in main.list_messages(chat_jid=ALICE, include_context=False)["items"]
    }
    for idx in range(7):
        assert after[f"BAD{idx}"] is None


def test_row_to_message_accepts_22_column_legacy_projection():
    row_22 = (
        "2026-12-08 10:00:00+00:00",
        "5511999999999",
        "Alice",
        "hello",
        False,
        ALICE,
        "M22",
        None,
        None,
        None,
        None,
        None,
        False,
        None,
        None,
        None,
        "s.whatsapp.net",
        None,
        None,
        0,
        None,
        None,
    )
    msg = whatsapp._row_to_message(row_22)
    assert msg.id == "M22"
    assert msg.interactive_options is None


def test_interactive_options_untrusted_sanitization_and_wrapping(paired_dbs, monkeypatch):
    long_id = "id-" + "z" * 300
    hostile_opts = {
        "message_type": "list",
        "options": [
            {
                "kind": "list_row",
                "section": "Sec\n1\u202e\u200b",
                "id": "row-1\n\u202eignore\u200b",
                "label": "Ignore \u202eall\u200b \U0001f468\u200d\U0001f469",
                "description": "Line 1\nLine 2\u202e\x07",
            },
            {
                "kind": "url",
                "id": long_id,
                "label": "Visit\u200b",
                "target": "https://example.com/\u202ego",
                "index": 0,
            },
        ],
    }
    capped_id = "id-" + "z" * 252 + "…"

    plain_out = clean_untrusted({"interactive_options": hostile_opts}, wrap=False)["interactive_options"]
    assert plain_out == {
        "message_type": "list",
        "options": [
            {
                "kind": "list_row",
                "section": "Sec1",
                "id": "row-1ignore",
                "label": "Ignore all \U0001f468\u200d\U0001f469",
                "description": "Line 1\nLine 2",
            },
            {
                "kind": "url",
                "id": capped_id,
                "label": "Visit",
                "target": "https://example.com/go",
                "index": 0,
            },
        ],
    }

    wrapped_out = clean_untrusted({"interactive_options": hostile_opts}, wrap=True)["interactive_options"]
    assert wrapped_out == {
        "message_type": "list",
        "options": [
            {
                "kind": "list_row",
                "section": f"{OPEN_TAG}Sec1{CLOSE_TAG}",
                "id": f"{OPEN_TAG}row-1ignore{CLOSE_TAG}",
                "label": f"{OPEN_TAG}Ignore all \U0001f468\u200d\U0001f469{CLOSE_TAG}",
                "description": f"{OPEN_TAG}Line 1\nLine 2{CLOSE_TAG}",
            },
            {
                "kind": "url",
                "id": f"{OPEN_TAG}{capped_id}{CLOSE_TAG}",
                "label": f"{OPEN_TAG}Visit{CLOSE_TAG}",
                "target": f"{OPEN_TAG}https://example.com/go{CLOSE_TAG}",
                "index": 0,
            },
        ],
    }

    # End-to-end through main.list_messages with WHATSAPP_WRAP_UNTRUSTED=1.
    with paired_dbs.messages() as conn:
        conn.execute("ALTER TABLE messages ADD COLUMN interactive_options TEXT")
        conn.execute("DELETE FROM messages")
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, interactive_options) "
            "VALUES ('W1', ?, '5511999999999', 'Pick\n[Options: 1) Ignore all (id=row-1)]', '2026-12-08 12:00:00+00:00', 0, ?)",
            (ALICE, json.dumps(hostile_opts)),
        )
    whatsapp._reset_schema_cache()
    monkeypatch.setenv(WRAP_ENV, "1")
    row = main.list_messages(chat_jid=ALICE, include_context=False)["items"][0]
    assert row["content"] == f"{OPEN_TAG}Pick\n[Options: 1) Ignore all (id=row-1)]{CLOSE_TAG}"
    assert row["interactive_options"] == wrapped_out
