"""Phone deletion marks survive all shared message readers and old schemas."""

import json
import sqlite3

import pytest

import export
import main
import media_inventory
import whatsapp
from tests.test_export_messages import SCHEMA, A


@pytest.mark.parametrize("has_column", [False, True])
def test_phone_deleted_message_readers(tmp_path, monkeypatch, has_column):
    path = tmp_path / "messages.db"
    with sqlite3.connect(path) as conn:
        conn.executescript(SCHEMA)
        if has_column:
            conn.execute("ALTER TABLE messages ADD COLUMN phone_deleted_at TIMESTAMP")
        conn.execute("INSERT INTO chats(jid,name) VALUES (?, 'Alice')", (A,))
        for mid in ["MARK", "NORMAL", "REVOKED"]:
            conn.execute(
                "INSERT INTO messages(id,chat_jid,sender,content,timestamp,is_from_me,media_type,deleted_at) VALUES (?,?,?,'kept text','2026-12-05 12:00:00+00:00',0,'image',?)",
                (mid, A, "111", "2026-12-05 12:02:00+00:00" if mid == "REVOKED" else None),
            )
        if has_column:
            conn.execute("UPDATE messages SET phone_deleted_at='2026-12-05 12:01:00+00:00' WHERE id='MARK'")
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(path))
    monkeypatch.setenv("WHATSAPP_EXPORT_DIR", str(tmp_path / "exports"))
    whatsapp._reset_schema_cache()
    whatsapp._reset_name_cache()
    try:
        expected = "2026-12-05T12:01:00+00:00" if has_column else None
        # Search uses list_messages(query=...), including its context projection.
        for query in [None, "kept"]:
            rows = main.list_messages(chat_jid=A, query=query, include_context=False, include_deleted=False)["items"]
            by_id = {row["id"]: row for row in rows}
            assert set(by_id) == {"MARK", "NORMAL"}
            assert by_id["MARK"]["deleted_on_phone_at"] == expected
            assert by_id["NORMAL"]["deleted_on_phone_at"] is None
            assert by_id["MARK"]["deleted_at"] is None
        context = main.get_message_context(chat_jid=A, message_id="MARK")
        assert context["message"]["deleted_on_phone_at"] == expected
        for order in ["date", "copies"]:
            media = {row["message_id"]: row for row in media_inventory.list_media_page(chat_jid=A, sort=order).items}
            assert media["MARK"]["deleted_on_phone_at"] == expected
            assert media["NORMAL"]["deleted_on_phone_at"] is None
        shaped = main.list_messages(chat_jid=A, include_context=False, fields=["id", "deleted_on_phone_at"])
        assert {row["id"]: row["deleted_on_phone_at"] for row in shaped["items"]}["MARK"] == expected
        result = export.export_messages(chat_jid=A, include_deleted=False, out_path="messages.ndjson")
        with open(result["path"], encoding="utf-8") as handle:
            written = {row["id"]: row for row in map(json.loads, handle)}
        assert set(written) == {"MARK", "NORMAL"}
        assert written["MARK"]["deleted_on_phone_at"] == expected
        assert written["MARK"]["content"] == "kept text"
    finally:
        whatsapp._reset_schema_cache()
        whatsapp._reset_name_cache()
