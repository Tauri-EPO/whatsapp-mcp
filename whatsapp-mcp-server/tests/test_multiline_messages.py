"""A stored multiline message stays multiline on the way out."""

import pytest

import main
import whatsapp
from tests.conftest import ALICE

BODY = "Compras\n- pao\n- leite\n\n- cafe"


@pytest.mark.parametrize("wrap", ["0", "1"])
def test_list_messages_preserves_line_breaks(paired_dbs, monkeypatch, wrap):
    monkeypatch.setenv("WHATSAPP_WRAP_UNTRUSTED", wrap)
    with paired_dbs.messages() as conn:
        conn.execute(
            "INSERT INTO messages(id,chat_jid,sender,content,timestamp,is_from_me) "
            "VALUES ('MULTI',?,'5511999999999',?,'2026-11-30 12:00:00+00:00',0)",
            (ALICE, BODY),
        )
    whatsapp._reset_schema_cache()
    row = main.list_messages(chat_jid=ALICE, include_context=False)["items"][0]
    context = main.get_message_context(chat_jid=ALICE, message_id="MULTI", before=0, after=0)
    expected = f"<untrusted>{BODY}</untrusted>" if wrap == "1" else BODY
    assert row["content"] == expected
    assert context["message"]["content"] == expected
    assert "\n\n" in row["content"]
    assert row["content"].split("\n", 1)[0].removeprefix("<untrusted>") == "Compras"
