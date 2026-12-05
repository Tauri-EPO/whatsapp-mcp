"""Ledger fallbacks over real cache directories, including retained LID rows."""

import json
import sqlite3
from pathlib import Path

import pytest

import media_inventory
import media_read
import media_resource
import transcribe_worker
import whatsapp
from errors import ToolError
from tests.conftest import ALICE, BOB, CARLA, FAMILY

LID = "111@lid"
NAME = "image_20260904_100000_MOVED.jpg"


@pytest.fixture
def migrated_cache(paired_dbs):
    with paired_dbs.messages() as conn:
        conn.execute("CREATE TABLE lid_chat_migrations(lid_jid TEXT PRIMARY KEY,phone_jid TEXT,migrated_at TEXT)")
        conn.execute("INSERT INTO lid_chat_migrations VALUES (?,?,?)", (LID, ALICE, "2026-09-04 10:00:00+00:00"))
        conn.execute(
            "INSERT INTO messages(id,chat_jid,sender,timestamp,is_from_me,media_type) VALUES ('MOVED',?,'111','2026-09-04 10:00:00+00:00',0,'image')",
            (ALICE,),
        )
    folder = paired_dbs.messages_db.parent / LID
    folder.mkdir()
    cached = folder / NAME
    cached.write_bytes(b"legacy bytes")
    media_inventory.forget_cached_names()
    return paired_dbs, cached


def test_inventory_stats_and_read_use_legacy_cache(migrated_cache, monkeypatch):
    _, cached = migrated_cache
    monkeypatch.setattr(media_read.whatsapp, "download_media", lambda *_: pytest.fail("cached bytes were fetched"))
    items = media_inventory.list_media_page(chat_jid=ALICE).items
    assert len(items) == 1 and items[0]["cached"] and items[0]["cached_bytes"] == 12
    stats = media_inventory.media_stats(chat_jid=ALICE)
    assert stats["total"]["cached_files"] == 1 and stats["total"]["cached_bytes"] == 12
    assert media_read.cached_path(ALICE, "MOVED") == str(cached)
    assert Path(media_read.cached_only_path(ALICE, "MOVED", "read_media")).read_bytes() == b"legacy bytes"
    assert media_read._in_chat_dir(ALICE, str(cached)) == str(cached)


def test_phone_copy_wins_and_is_counted_once(migrated_cache):
    paired, _ = migrated_cache
    phone = paired.messages_db.parent / ALICE
    phone.mkdir()
    (phone / NAME).write_bytes(b"phone")
    assert media_inventory.scan_chat_cache(ALICE)["MOVED"].bytes == 5
    assert media_inventory.list_media_page(chat_jid=ALICE).items[0]["cached_bytes"] == 5
    assert media_inventory.media_stats(chat_jid=ALICE)["total"]["cached_bytes"] == 5
    assert media_read.cached_path(ALICE, "MOVED") == str(phone / NAME)


def test_configured_store_root_alias_keeps_legacy_files_readable(migrated_cache, monkeypatch):
    paired, cached = migrated_cache
    alias = paired.messages_db.parent / "store-alias"
    try:
        alias.symlink_to(paired.messages_db.parent, target_is_directory=True)
    except (OSError, NotImplementedError):
        pytest.skip("symlink fixture unsupported")
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(alias / "messages.db"))
    assert media_read.cached_path(ALICE, "MOVED") == str(cached)


def test_bridge_parent_alias_is_readable_after_download(migrated_cache, monkeypatch):
    paired, cached = migrated_cache
    alias = paired.messages_db.parent.parent / "bridge-parent"
    try:
        alias.symlink_to(paired.messages_db.parent, target_is_directory=True)
    except (OSError, NotImplementedError):
        pytest.skip("symlink fixture unsupported")
    bridge_path = alias / LID / NAME
    monkeypatch.setattr(whatsapp, "download_media", lambda *_: str(bridge_path))
    assert media_read.download_path(ALICE, "MOVED") == str(cached)
    target = cached.with_name("target.jpg")
    cached.rename(target)
    cached.symlink_to(target)
    with pytest.raises(ToolError) as exc:
        media_read.download_path(ALICE, "MOVED")
    assert exc.value.code == "denied"


def test_filename_consumers_open_the_actual_legacy_file(migrated_cache):
    paired, cached = migrated_cache
    cached.write_bytes(b"\x89PNG\r\n\x1a\n" + bytes(16))
    items = media_inventory.list_media_page(chat_jid=ALICE).items
    assert items[0]["cached_file"] == str(cached)
    media_resource.attach_resource_links(items)
    assert items[0]["resource_link"]["mimeType"] == "image/png"
    assert items[0]["resource_link"]["name"] == NAME
    assert media_inventory.lookup_cached_name(ALICE, "MOVED") == str(cached)
    assert media_inventory.list_chat_names(ALICE)["MOVED"] == str(cached)
    assert media_inventory.cached_names(ALICE)["MOVED"] == str(cached)
    with paired.messages() as conn:
        conn.execute(
            "UPDATE messages SET media_type='audio',file_sha256=? WHERE id='MOVED'", (bytes.fromhex("aa" * 32),)
        )
    cached.rename(cached.with_name("audio_20260904_100000_MOVED.ogg"))
    media_inventory.forget_cached_names()
    pending = transcribe_worker.find_pending(1, fetch=False)
    assert len(pending.candidates) == 1 and Path(pending.candidates[0].path).read_bytes().startswith(b"\x89PNG")


def test_profile_picture_never_falls_back_to_legacy_contact(migrated_cache):
    paired, cached = migrated_cache
    name = "image_20260904_100000_profile-picture.jpg"
    cached.rename(cached.with_name(name))
    with pytest.raises(ToolError) as exc:
        media_read.read_media(ALICE, "profile-picture")
    assert exc.value.code == "not_found"
    phone = paired.messages_db.parent / ALICE
    phone.mkdir()
    (phone / name).write_bytes(b"current phone photo")
    assert media_read._local_profile_path(ALICE) == str(phone / name)


@pytest.mark.parametrize("mixed", [False, True])
@pytest.mark.parametrize("both_phone_chats", [False, True])
def test_recorded_phone_alternate_finds_actual_archive_spelling(migrated_cache, mixed, both_phone_chats):
    paired, cached = migrated_cache
    with paired.messages() as conn:
        conn.execute("UPDATE lid_chat_migrations SET phone_jid='551199999999@s.whatsapp.net'")
        if both_phone_chats:
            conn.execute("INSERT INTO chats(jid,name) VALUES ('551199999999@s.whatsapp.net','Alice')")
            conn.execute("INSERT INTO messages(id,chat_jid) VALUES ('OTHER','551199999999@s.whatsapp.net')")
        if mixed:
            conn.execute("INSERT INTO chats(jid,name) VALUES (?,'Alice')", (LID,))
            conn.execute("INSERT INTO messages(id,chat_jid) VALUES ('RETAINED',?)", (LID,))
    assert media_read.cached_path(ALICE, "MOVED") == str(cached)
    assert set(media_inventory.scan_chat_cache(ALICE)) == {"MOVED"}
    assert media_inventory.media_stats(chat_jid=ALICE)["total"]["cached_files"] == 1


def test_ownership_is_batched_once_and_unambiguous_ids_are_not_loaded(migrated_cache, monkeypatch):
    paired, _ = migrated_cache
    with paired.messages() as conn:
        conn.executemany(
            "INSERT INTO messages(id,chat_jid,media_type) VALUES (?,?,'image')",
            [(f"SIBLING{i}", ALICE) for i in range(50)],
        )
    statements = []
    real = whatsapp._connect_messages_db

    def connect():
        conn = real()
        conn.set_trace_callback(statements.append)
        return conn

    monkeypatch.setattr(whatsapp, "_connect_messages_db", connect)
    items = media_inventory.list_media_page(chat_jid=ALICE).items
    assert len(items) == 50
    assert len([q for q in statements if "WITH pairs AS" in q]) == 1
    assert media_inventory._CacheOwnership(wide=True).rows == {}


def test_optional_ownership_failure_keeps_own_cache_helpers_working(migrated_cache, monkeypatch):
    paired, _ = migrated_cache
    phone = paired.messages_db.parent / ALICE
    phone.mkdir()
    (phone / NAME).write_bytes(b"phone")

    def broken():
        raise sqlite3.OperationalError("fixture busy")

    monkeypatch.setattr(whatsapp, "_connect_messages_db", broken)
    assert media_inventory.cache_directories(ALICE) == [ALICE]
    assert media_inventory.list_chat_names(ALICE) == {"MOVED": NAME}
    assert media_inventory.cached_names(ALICE) == {"MOVED": NAME}
    assert media_inventory.lookup_cached_name(ALICE, "MOVED") == NAME
    assert media_inventory.lookup_cached_location(ALICE, "MOVED") == (ALICE, NAME)

    def missing():
        raise whatsapp.MessagesDbNotFoundError("not_found", "fixture missing archive")

    monkeypatch.setattr(whatsapp, "_connect_messages_db", missing)
    with pytest.raises(whatsapp.MessagesDbNotFoundError):
        media_inventory.list_chat_names(ALICE)


def test_transcription_round_and_copy_page_share_ownership(migrated_cache, monkeypatch):
    paired, cached = migrated_cache
    with paired.messages() as conn:
        conn.execute("UPDATE messages SET media_type='audio',file_sha256=?", (bytes.fromhex("aa" * 32),))
        for i, chat in enumerate((BOB, CARLA, FAMILY)):
            conn.execute("INSERT OR IGNORE INTO chats(jid,name) VALUES (?,'Alice')", (chat,))
            conn.execute(
                "INSERT INTO messages(id,chat_jid,media_type,file_sha256) VALUES ('AUDIO',?,'audio',?)",
                (chat, bytes([i + 1]) * 32),
            )
            folder = paired.messages_db.parent / chat
            folder.mkdir()
            (folder / "audio_20260904_100000_AUDIO.ogg").write_bytes(b"audio")
    cached.rename(cached.with_name("audio_20260904_100000_MOVED.ogg"))
    statements = []
    real = whatsapp._connect_messages_db

    def connect():
        conn = real()
        conn.set_trace_callback(statements.append)
        return conn

    monkeypatch.setattr(whatsapp, "_connect_messages_db", connect)
    transcribe_worker.find_pending(10, fetch=False)
    assert sum("SELECT lid_jid,phone_jid" in q for q in statements) == 1
    with paired.messages() as conn:
        conn.execute("UPDATE messages SET file_sha256=?", (bytes.fromhex("aa" * 32),))
    statements.clear()
    assert len(list(transcribe_worker._cached_copy_paths("aa" * 32, ("MOVED", ALICE)))) == 3
    assert sum("SELECT lid_jid,phone_jid" in q for q in statements) == 1


def test_unambiguous_ownership_work_does_not_scale_with_phone_rows(migrated_cache):
    paired, _ = migrated_cache
    with paired.messages() as conn:
        conn.execute("CREATE INDEX idx_messages_chat_timestamp ON messages(chat_jid,timestamp)")

        def steps():
            count = 0

            def tick():
                nonlocal count
                count += 1
                return 0

            conn.set_progress_handler(tick, 1)
            try:
                rows = conn.execute(
                    media_inventory._CACHE_OWNERSHIP_SQL, (json.dumps([[LID, ALICE, "551199999999@s.whatsapp.net"]]),)
                ).fetchall()
            finally:
                conn.set_progress_handler(None, 0)
            assert len(rows) == 1 and rows[0][2] is None
            return count

        small = steps()
        conn.executemany("INSERT INTO messages(id,chat_jid) VALUES (?,?)", [(f"ROW{i}", ALICE) for i in range(10000)])
        large = steps()
        assert large <= small + 100, (small, large)


def test_mixed_directory_keeps_retained_rows_with_lid(migrated_cache):
    paired, moved = migrated_cache
    with paired.messages() as conn:
        conn.execute("INSERT INTO chats(jid,name) VALUES (?,'Alice')", (LID,))
        conn.execute(
            "INSERT INTO messages(id,chat_jid,sender,timestamp,is_from_me,media_type) VALUES ('RETAINED',?,'111','2026-09-04 10:00:00+00:00',0,'image')",
            (LID,),
        )
    retained = moved.with_name("image_20260904_100000_RETAINED.jpg")
    retained.write_bytes(b"retained")
    assert set(media_inventory.scan_chat_cache(ALICE)) == {"MOVED"}
    assert set(media_inventory.scan_chat_cache(LID)) == {"RETAINED"}
    stats = media_inventory.media_stats()
    by_chat = {item["chat_jid"]: item["cached_bytes"] for item in stats["by_chat"]}
    assert by_chat[ALICE] == 12 and by_chat[LID] == 8 and stats["total"]["cached_files"] == 2
    assert media_read.cached_path(ALICE, "MOVED") == str(moved)


def test_retained_twin_keeps_directory_ownership(migrated_cache):
    paired, cached = migrated_cache
    with paired.messages() as conn:
        conn.execute("INSERT INTO chats(jid,name) VALUES (?,'Alice')", (LID,))
        conn.execute("INSERT INTO messages(id,chat_jid,media_type) VALUES ('MOVED',?,'image')", (LID,))
    assert media_inventory.scan_chat_cache(ALICE) == {}
    assert set(media_inventory.scan_chat_cache(LID)) == {"MOVED"}
    assert media_inventory.list_media_page(chat_jid=ALICE).items[0]["cached"] is False
    # An explicit by-ID read still follows the requested row's namespace.
    assert media_read.cached_path(ALICE, "MOVED") == str(cached)


@pytest.mark.parametrize("missing_table", [False, True])
def test_unrecorded_directory_is_not_aliased(migrated_cache, missing_table):
    paired, _ = migrated_cache
    with paired.messages() as conn:
        conn.execute("DROP TABLE lid_chat_migrations" if missing_table else "DELETE FROM lid_chat_migrations")
    assert media_inventory.scan_chat_cache(ALICE) == {}
    assert media_inventory.list_media_page(chat_jid=ALICE).items[0]["cached"] is False
    assert media_read.cached_path(ALICE, "MOVED") is None


@pytest.mark.parametrize("directory", [False, True])
def test_legacy_symlinks_are_not_followed(migrated_cache, tmp_path, directory):
    _, cached = migrated_cache
    target = tmp_path / "outside"
    try:
        if directory:
            cached.parent.rename(target)
            cached.parent.symlink_to(target, target_is_directory=True)
        else:
            cached.rename(target)
            cached.symlink_to(target)
    except (OSError, NotImplementedError):
        pytest.skip("symlink fixture unsupported")
    assert media_inventory.scan_chat_cache(ALICE) == {}
    assert media_inventory.list_media_page(chat_jid=ALICE).items[0]["cached"] is False
    with pytest.raises(ToolError) as exc:
        media_read.cached_path(ALICE, "MOVED")
    assert exc.value.code == "denied"
