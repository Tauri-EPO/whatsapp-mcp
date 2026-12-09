"""Optional same-chat glossary (use_chat_context) for local transcribe_audio (#921)."""

from __future__ import annotations

import json
import subprocess
import threading
import time
import unicodedata
import wave
from email.parser import BytesParser
from email.policy import default
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import httpx
import pytest

import main
import media_inventory
import media_notes
import tool_policy
import transcribe
import whatsapp
from chat_policy import ChatPolicy
from errors import ToolError
from tests.conftest import ALICE, BOB, BOB_LID, DECOY, FAMILY
from tool_policy import ToolPolicy
from transcribe import (
    CHAT_CONTEXT_MAX_CHARS,
    CHAT_CONTEXT_MAX_TERMS,
    BackendUnavailableError,
    TranscriptionError,
    WhisperConfig,
    extract_chat_glossary,
)

BOB_LID_JID = f"{BOB_LID}@lid"
BR_SHORT_JID = "558877776666@s.whatsapp.net"
BR_LONG_JID = "5588977776666@s.whatsapp.net"
SHA_AUD1 = "aa" * 32
SHA_AUD2 = "bb" * 32


def _write_wav(path: Path, seconds: float = 0.1, sample_rate: int = 16000) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with wave.open(str(path), "wb") as audio:
        audio.setnchannels(1)
        audio.setsampwidth(2)
        audio.setframerate(sample_rate)
        audio.writeframes(b"\0\0" * int(sample_rate * seconds))


def _insert_message(
    store,
    message_id: str,
    chat_jid: str,
    content: str,
    timestamp: str,
    *,
    media_type: str | None = None,
    deleted_at: str | None = None,
    phone_deleted_at: str | None = None,
    file_sha256: bytes | None = None,
    filename: str | None = None,
) -> None:
    with store.messages() as conn:
        cols = {row[1] for row in conn.execute("PRAGMA table_info(messages)")}
        if phone_deleted_at is not None and "phone_deleted_at" not in cols:
            conn.execute("ALTER TABLE messages ADD COLUMN phone_deleted_at TIMESTAMP")
            cols.add("phone_deleted_at")
        if "phone_deleted_at" in cols:
            conn.execute(
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, "
                "deleted_at, phone_deleted_at, file_sha256, filename) "
                "VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?)",
                (
                    message_id,
                    chat_jid,
                    chat_jid,
                    content,
                    timestamp,
                    media_type,
                    deleted_at,
                    phone_deleted_at,
                    file_sha256,
                    filename,
                ),
            )
        else:
            conn.execute(
                "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, "
                "deleted_at, file_sha256, filename) "
                "VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?)",
                (message_id, chat_jid, chat_jid, content, timestamp, media_type, deleted_at, file_sha256, filename),
            )
    whatsapp._reset_schema_cache()


def _cached_audio(store, message_id: str, chat_jid: str, timestamp: str, sha_hex: str) -> Path:
    filename = f"audio_20260905_100000_{message_id}.ogg"
    _insert_message(
        store,
        message_id,
        chat_jid,
        "",
        timestamp,
        media_type="audio",
        file_sha256=bytes.fromhex(sha_hex),
        filename=filename,
    )
    path = Path(media_inventory.chat_media_dir(chat_jid)) / filename
    _write_wav(path)
    return path


@pytest.fixture
def multipart_server():
    """Minimal HTTP server recording multipart form fields on POST."""
    state: dict = {"calls": [], "status": 200, "body": None}

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def do_POST(self):
            body = self.rfile.read(int(self.headers["Content-Length"]))
            parsed = BytesParser(policy=default).parsebytes(
                ("Content-Type: " + self.headers["Content-Type"] + "\r\n\r\n").encode() + body
            )
            fields = {
                part.get_param("name", header="Content-Disposition"): part.get_payload(decode=True)
                for part in parsed.iter_parts()
            }
            state["calls"].append({"path": self.path, "fields": fields})
            self.send_response(state["status"])
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(state["body"] or json.dumps({"text": "ok transcript"}).encode())

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    server.daemon_threads = True
    state["url"] = f"http://127.0.0.1:{server.server_port}/inference"
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield state
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)


class TestGlossaryExtraction:
    def test_extracts_names_acronyms_and_technical_terms_without_noise(self):
        messages = [
            "Bom dia! Hoje vamos revisar o deploy do Zephyr e do VortexDB com a Alice.",
            "Wait, I'll ask Alice's team about O'Connor, Évora Sul, K8s, FTS5 and Node.js.",
            "OKR review for ACME and Alder-West.",
            "NÃO ESQUECE DE ENVIAR O LINK AGORA MESMO",
            "Check https://Example.COM/SecretPath and alice@Example.ORG and @100000000000006 --flag",
        ]
        glossary = extract_chat_glossary(messages)
        terms = glossary.split(", ")
        assert terms == [
            "Zephyr",
            "VortexDB",
            "Alice",
            "O'Connor",
            "Évora Sul",
            "K8s",
            "FTS5",
            "Node.js",
            "OKR",
            "ACME",
            "Alder-West",
        ]
        for unwanted in ("Bom", "Hoje", "Wait", "I'll", "NÃO", "ESQUECE", "SecretPath", "Example", "--flag"):
            assert unwanted not in glossary

    def test_deduplicates_case_insensitively_and_enforces_bounds(self):
        messages = [
            "Checking Zephyr and ZEPHYR and VortexDB and vortexdb",
            "Terms " + " ".join(f"Project{idx:02d}Name" for idx in range(30)),
        ]
        glossary = extract_chat_glossary(messages)
        terms = glossary.split(", ")
        assert len(terms) <= CHAT_CONTEXT_MAX_TERMS
        assert len(glossary) <= CHAT_CONTEXT_MAX_CHARS
        assert [t.casefold() for t in terms].count("zephyr") == 1
        assert terms[0] == "Zephyr"
        assert terms[1] == "VortexDB"

        tight = extract_chat_glossary(["Discussing AlphaOne BetaTwo GammaThree DeltaFour"], max_terms=2, max_chars=18)
        assert tight == "AlphaOne, BetaTwo"
        assert len(tight) <= 18

    def test_strips_controls_and_returns_empty_for_plain_lowercase(self):
        assert extract_chat_glossary(["oi tudo bem por aqui\x00\u202e"]) == ""
        glossary = extract_chat_glossary(["talking about\u202e Zephyr\x07 and OKR"])
        assert glossary == "Zephyr, OKR"

    def test_nfd_decomposed_unicode_matches_nfc_glossary(self):
        nfc = "revisando Évora Sul, Ribeirão Azul, Mérida Norte e Conceição com Alice"
        nfd = unicodedata.normalize("NFD", nfc)
        assert nfd != nfc
        expected = "Évora Sul, Ribeirão Azul, Mérida Norte, Conceição, Alice"
        assert extract_chat_glossary([nfc]) == expected
        assert extract_chat_glossary([nfd]) == expected

    def test_linear_time_on_pathological_long_messages_and_message_cap(self):
        # Verify the email/JID regex itself is strictly linear even without the 4096-char slice.
        regex_start = time.perf_counter()
        assert transcribe._EMAIL_OR_JID_RE.sub(" ", "a" * 65536) == "a" * 65536
        assert transcribe._EMAIL_OR_JID_RE.sub(" ", "a." * 32768) == "a." * 32768
        assert time.perf_counter() - regex_start < 0.05

        pathological = [
            "a" * 65536,
            "a." * 32768,
            "a@" * 32768,
            "@" * 65536,
            "http://" + "x" * 65529,
            "www." + "y" * 65532,
            unicodedata.normalize("NFD", "e\u0301" * 32768),
            "check Zephyr " + ("a" * 65523),
        ] * 2
        assert len(pathological) == 16

        started = time.perf_counter()
        glossary = extract_chat_glossary(pathological)
        elapsed = time.perf_counter() - started
        assert elapsed < 0.2, f"extract_chat_glossary took {elapsed:.3f}s on 16x64KiB messages"
        assert glossary == "Zephyr"

        capped = "about Zephyr " + ("x " * 2100) + "about LateTerm"
        assert extract_chat_glossary([capped]) == "Zephyr"


class TestContextScopingAndExclusions:
    def test_same_chat_only_and_excludes_revoked_phone_deleted_media_pointers_and_transcripts(self, paired_dbs):
        with paired_dbs.messages() as conn:
            conn.execute("ALTER TABLE messages ADD COLUMN phone_deleted_at TIMESTAMP")
        whatsapp._reset_schema_cache()

        _insert_message(
            paired_dbs,
            "AUD1",
            ALICE,
            "",
            "2026-09-05 10:00:00",
            media_type="audio",
            file_sha256=bytes.fromhex(SHA_AUD1),
        )
        # Included nearby text messages in Alice's chat.
        _insert_message(paired_dbs, "T1", ALICE, "we reviewed Zephyr earlier", "2026-09-05 09:50:00")
        _insert_message(paired_dbs, "T2", ALICE, "checking Qdrant right before", "2026-09-05 09:59:00")
        _insert_message(paired_dbs, "T3", ALICE, "follow up on ACME right after", "2026-09-05 10:00:30")
        _insert_message(paired_dbs, "T4", ALICE, "same second note for VortexDB", "2026-09-05 10:00:00")

        # Excluded rows inside Alice's chat.
        _insert_message(
            paired_dbs,
            "REV1",
            ALICE,
            "revoked SecretRevoked",
            "2026-09-05 09:59:30",
            deleted_at="2026-09-05 10:01:00",
        )
        _insert_message(
            paired_dbs,
            "PDEL1",
            ALICE,
            "phone deleted SecretPhoneDeleted",
            "2026-09-05 09:59:40",
            phone_deleted_at="2026-09-05 10:01:00",
        )
        _insert_message(paired_dbs, "IMG1", ALICE, "caption SecretCaption", "2026-09-05 09:59:45", media_type="image")
        _insert_message(paired_dbs, "DOC1", ALICE, "", "2026-09-05 09:59:46", media_type="document")
        _insert_message(paired_dbs, "RX1", ALICE, "SecretReaction", "2026-09-05 09:59:47", media_type="reaction")
        _insert_message(paired_dbs, "PV1", ALICE, "SecretVote", "2026-09-05 09:59:48", media_type="poll_vote")
        _insert_message(paired_dbs, "POLL1", ALICE, "poll SecretPoll", "2026-09-05 09:59:49", media_type="poll")
        _insert_message(paired_dbs, "LOC1", ALICE, "place SecretPlace", "2026-09-05 09:59:50", media_type="location")

        # Another voice note in Alice's chat that already has a stored transcript in notes.db.
        _insert_message(
            paired_dbs,
            "AUD2",
            ALICE,
            "",
            "2026-09-05 09:59:55",
            media_type="audio",
            file_sha256=bytes.fromhex(SHA_AUD2),
        )
        media_notes.store_transcript(
            SHA_AUD2, {"text": "spoken SecretTranscript term", "language": "en", "backend": "server"}
        )

        # Other chats must never leak.
        _insert_message(paired_dbs, "OTHER1", BOB, "about SecretBob", "2026-09-05 09:59:59")
        _insert_message(paired_dbs, "OTHER2", FAMILY, "about SecretGroup", "2026-09-05 09:59:59")
        _insert_message(paired_dbs, "OTHER3", DECOY, "about SecretDecoy", "2026-09-05 09:59:59")

        rows = whatsapp.transcription_context_messages(ALICE, "AUD1")
        # Closest first: T4 (0s), T3 (+30s), T2 (-60s), T1 (-600s).
        assert rows == [
            "same second note for VortexDB",
            "follow up on ACME right after",
            "checking Qdrant right before",
            "we reviewed Zephyr earlier",
        ]
        glossary = extract_chat_glossary(rows)
        assert glossary == "VortexDB, ACME, Qdrant, Zephyr"

    def test_legacy_schema_without_phone_deleted_at_still_works(self, paired_dbs):
        _insert_message(paired_dbs, "AUD1", ALICE, "", "2026-09-05 10:00:00", media_type="audio")
        _insert_message(paired_dbs, "T1", ALICE, "discussing Helios", "2026-09-05 09:59:00")
        assert extract_chat_glossary(whatsapp.transcription_context_messages(ALICE, "AUD1")) == "Helios"

    def test_honours_phone_lid_twins_and_allowed_chats(self, paired_dbs, monkeypatch):
        with paired_dbs.messages() as conn:
            conn.execute(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, '', '2026-09-05 10:00:00')", (BOB_LID_JID,)
            )
        _insert_message(paired_dbs, "AUD1", BOB, "", "2026-09-05 10:00:00", media_type="audio")
        _insert_message(paired_dbs, "T_PN", BOB, "using Kestrel here", "2026-09-05 09:58:00")
        _insert_message(paired_dbs, "T_LID", BOB_LID_JID, "paired with Boreal", "2026-09-05 09:59:00")
        whatsapp._reset_name_cache()

        # Unrestricted: both phone and LID twin rows are included, closest first.
        assert extract_chat_glossary(whatsapp.transcription_context_messages(BOB, "AUD1")) == "Boreal, Kestrel"

        # Allow-list naming only BOB hides BOB_LID_JID (half-pair stays half-pair).
        monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BOB]))
        assert extract_chat_glossary(whatsapp.transcription_context_messages(BOB, "AUD1")) == "Kestrel"

        # Allow-list naming both BOB and BOB_LID_JID folds both in.
        monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BOB, BOB_LID_JID]))
        assert extract_chat_glossary(whatsapp.transcription_context_messages(BOB, "AUD1")) == "Boreal, Kestrel"

        # Disallowed chat is refused with denied.
        monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([ALICE]))
        with pytest.raises(ToolError) as exc:
            whatsapp.transcription_context_messages(BOB, "AUD1")
        assert exc.value.code == "denied"

    def test_honours_brazilian_ninth_digit_twin_under_policy(self, paired_dbs, monkeypatch):
        with paired_dbs.messages() as conn:
            conn.executemany(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, 'Clinic', '2026-09-05 10:00:00')",
                [(BR_SHORT_JID,), (BR_LONG_JID,)],
            )
        _insert_message(paired_dbs, "AUD1", BR_SHORT_JID, "", "2026-09-05 10:00:00", media_type="audio")
        _insert_message(paired_dbs, "T_SHORT", BR_SHORT_JID, "about Solstice", "2026-09-05 09:58:00")
        _insert_message(paired_dbs, "T_LONG", BR_LONG_JID, "about Vespera", "2026-09-05 09:59:00")
        whatsapp._reset_name_cache()

        assert (
            extract_chat_glossary(whatsapp.transcription_context_messages(BR_SHORT_JID, "AUD1")) == "Vespera, Solstice"
        )

        monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BR_SHORT_JID]))
        assert extract_chat_glossary(whatsapp.transcription_context_messages(BR_SHORT_JID, "AUD1")) == "Solstice"

    def test_duplicate_phone_lid_twin_rows_do_not_halve_context_window(self, paired_dbs):
        with paired_dbs.messages() as conn:
            conn.execute(
                "INSERT INTO chats (jid, name, last_message_time) VALUES (?, '', '2026-09-05 10:05:00')", (BOB_LID_JID,)
            )
        _insert_message(paired_dbs, "AUD1", BOB, "", "2026-09-05 10:00:00", media_type="audio")
        for idx in range(1, 13):
            ts = f"2026-09-05 09:{idx:02d}:00"
            _insert_message(paired_dbs, f"M{idx:02d}", BOB, f"before msg {idx:02d}", ts)
            if idx >= 7:
                # Duplicate the newest 6 rows under the LID twin.
                _insert_message(paired_dbs, f"M{idx:02d}", BOB_LID_JID, f"before msg {idx:02d}", ts)
        for idx in range(1, 5):
            ts = f"2026-09-05 10:{idx:02d}:00"
            _insert_message(paired_dbs, f"A{idx:02d}", BOB, f"after msg {idx:02d}", ts)
            if idx <= 2:
                _insert_message(paired_dbs, f"A{idx:02d}", BOB_LID_JID, f"after msg {idx:02d}", ts)
        whatsapp._reset_name_cache()

        before_only = whatsapp.transcription_context_messages(BOB, "AUD1", before=12, after=0)
        assert before_only == [f"before msg {idx:02d}" for idx in range(12, 0, -1)]

        after_only = whatsapp.transcription_context_messages(BOB, "AUD1", before=0, after=4)
        assert after_only == [f"after msg {idx:02d}" for idx in range(1, 5)]


class TestBackendPromptAndRedaction:
    def test_local_server_receives_prompt_only_when_enabled(self, paired_dbs, multipart_server, monkeypatch):
        monkeypatch.setenv("WHISPER_URL", multipart_server["url"])
        monkeypatch.setattr(tool_policy, "_active", ToolPolicy(deny=frozenset({"download_media"})))
        _cached_audio(paired_dbs, "AUD1", ALICE, "2026-09-05 10:00:00", SHA_AUD1)
        _insert_message(paired_dbs, "T1", ALICE, "deploying Zephyr and OKR", "2026-09-05 09:59:00")

        # Default (use_chat_context=False): no prompt field sent.
        off = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1")
        assert off["success"] is True and off["cached"] is False
        assert "prompt" not in multipart_server["calls"][0]["fields"]

        # Cache hit with use_chat_context=True and force=False does not re-run whisper.
        cached = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1", use_chat_context=True)
        assert cached["cached"] is True and cached["stored"] is False
        assert len(multipart_server["calls"]) == 1

        # force=True with use_chat_context=True re-runs whisper with the bounded same-chat glossary.
        forced = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1", force=True, use_chat_context=True)
        assert forced["cached"] is False and forced["stored"] is True
        assert len(multipart_server["calls"]) == 2
        assert multipart_server["calls"][1]["fields"]["prompt"] == b"Zephyr, OKR"

    def test_local_cli_receives_prompt_flag_when_enabled(self, paired_dbs, tmp_path, monkeypatch):
        model = tmp_path / "ggml-small.bin"
        model.write_bytes(b"ggml")
        binary = tmp_path / "whisper-cli"
        binary.write_bytes(b"#!/bin/sh\n")
        monkeypatch.setenv("WHISPER_BIN", str(binary))
        monkeypatch.setenv("WHISPER_MODEL", str(model))
        monkeypatch.setattr(tool_policy, "_active", ToolPolicy(deny=frozenset({"download_media"})))
        _cached_audio(paired_dbs, "AUD1", ALICE, "2026-09-05 10:00:00", SHA_AUD1)
        _insert_message(paired_dbs, "T1", ALICE, "reviewing VortexDB with Carol", "2026-09-05 09:59:00")

        commands: list[list[str]] = []
        real_run = subprocess.run

        def fake_run(cmd, **kwargs):
            commands.append(list(cmd))
            if cmd[0] == "ffmpeg":
                return real_run(cmd, **kwargs)
            prefix = cmd[cmd.index("-of") + 1]
            Path(prefix + ".txt").write_text("VortexDB ok\n", encoding="utf-8")
            return subprocess.CompletedProcess(cmd, 0, "", "")

        monkeypatch.setattr(transcribe.subprocess, "run", fake_run)

        out = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1", use_chat_context=True)
        assert out["success"] is True and out["backend"] == "cli"
        cli_cmd = next(cmd for cmd in commands if cmd[0] == str(binary))
        assert cli_cmd[cli_cmd.index("--prompt") + 1] == "VortexDB, Carol"

        # Without use_chat_context, --prompt is absent.
        commands.clear()
        out_plain = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1", force=True, use_chat_context=False)
        assert out_plain["success"] is True
        cli_plain = next(cmd for cmd in commands if cmd[0] == str(binary))
        assert "--prompt" not in cli_plain

    def test_remote_openai_compatible_never_receives_chat_context(self, paired_dbs, multipart_server, monkeypatch):
        monkeypatch.setenv("WHATSAPP_TRANSCRIPTION_PROVIDER", "openai_compatible")
        monkeypatch.setenv("WHATSAPP_TRANSCRIPTION_URL", multipart_server["url"])
        monkeypatch.setenv("WHATSAPP_TRANSCRIPTION_MODEL", "fake-speech-model")
        monkeypatch.setenv("WHATSAPP_TRANSCRIPTION_LANGUAGE", "en")
        monkeypatch.setattr(tool_policy, "_active", ToolPolicy(deny=frozenset({"download_media"})))
        audio_path = _cached_audio(paired_dbs, "AUD1", ALICE, "2026-09-05 10:00:00", SHA_AUD1)
        _insert_message(paired_dbs, "T1", ALICE, "private Zephyr and VortexDB and OKR", "2026-09-05 09:59:00")

        out = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1", use_chat_context=True)
        assert out["success"] is True and out["provider"] == "openai_compatible"
        fields = multipart_server["calls"][0]["fields"]
        assert "prompt" not in fields
        assert set(fields) == {"file", "model", "language", "response_format"}
        assert b"Zephyr" not in b"".join(fields.values())

        # Direct transcribe_file call with an explicit prompt also keeps it off the remote request.
        transcribe.transcribe_file(str(audio_path), prompt="Zephyr, VortexDB")
        direct_fields = multipart_server["calls"][1]["fields"]
        assert "prompt" not in direct_fields
        assert b"VortexDB" not in b"".join(direct_fields.values())

    def test_cli_error_redacts_glossary_and_preserves_normal_words(self, tmp_path, monkeypatch):
        audio = tmp_path / "note.ogg"
        _write_wav(audio)
        model = tmp_path / "ggml-small.bin"
        model.write_bytes(b"ggml")
        binary = tmp_path / "whisper-cli"
        binary.write_bytes(b"#!/bin/sh\n")

        def fake_run(cmd, **kwargs):
            if cmd[0] == "ffmpeg":
                Path(cmd[-1]).write_bytes(audio.read_bytes())
                return subprocess.CompletedProcess(cmd, 0, "", "")
            stderr = (
                "process failed while parsing --prompt 'Zephyr, VortexDB, PR': "
                "bad token vortexdb and PR " + ("x" * 500) + " Zephyr"
            )
            raise subprocess.CalledProcessError(1, cmd, stderr=stderr)

        monkeypatch.setattr(transcribe.subprocess, "run", fake_run)
        cfg = WhisperConfig(url=None, binary=str(binary), model=str(model), language="pt", timeout_s=10)
        with pytest.raises(TranscriptionError) as raised:
            transcribe._transcribe_file(str(audio), config=cfg, prompt="Zephyr, VortexDB, PR")
        msg = str(raised.value)
        assert "process failed" in msg
        assert "[redacted]" in msg
        for secret in ("Zephyr", "VortexDB", "vortexdb"):
            assert secret not in msg
        assert " PR" not in msg

    @pytest.mark.parametrize(
        ("status", "body", "expected_cls"),
        [
            (400, "invalid prompt Zephyr, VortexDB", TranscriptionError),
            (503, "model loading for Zephyr", BackendUnavailableError),
            (200, '{"error": "rejected token VortexDB"}', TranscriptionError),
            (200, '{"detail": "missing text for Zephyr"}', TranscriptionError),
        ],
    )
    def test_server_errors_redact_glossary_and_preserve_error_type(
        self, tmp_path, monkeypatch, status, body, expected_cls
    ):
        audio = tmp_path / "note.ogg"
        _write_wav(audio)

        class Resp:
            status_code = status
            text = body

            def json(self):
                return json.loads(body)

        monkeypatch.setattr(transcribe.httpx, "post", lambda *a, **kw: Resp())
        cfg = WhisperConfig(url="http://127.0.0.1:8178/inference", binary=None, model=None, language="pt", timeout_s=10)
        with pytest.raises(expected_cls) as raised:
            transcribe._transcribe_file(str(audio), config=cfg, prompt="Zephyr, VortexDB")
        msg = str(raised.value)
        assert "Zephyr" not in msg and "VortexDB" not in msg and "[redacted]" in msg

    def test_server_transport_error_redacts_glossary(self, tmp_path, monkeypatch):
        audio = tmp_path / "note.ogg"
        _write_wav(audio)

        def explode(*args, **kwargs):
            raise httpx.ReadTimeout("timed out sending Zephyr")

        monkeypatch.setattr(transcribe.httpx, "post", explode)
        cfg = WhisperConfig(url="http://127.0.0.1:8178/inference", binary=None, model=None, language="pt", timeout_s=10)
        with pytest.raises(TranscriptionError) as raised:
            transcribe._transcribe_file(str(audio), config=cfg, prompt="Zephyr")
        assert "Zephyr" not in str(raised.value) and "[redacted]" in str(raised.value)

    def test_tool_error_envelope_never_leaks_glossary(self, paired_dbs, multipart_server, monkeypatch):
        monkeypatch.setenv("WHISPER_URL", multipart_server["url"])
        monkeypatch.setattr(tool_policy, "_active", ToolPolicy(deny=frozenset({"download_media"})))
        _cached_audio(paired_dbs, "AUD1", ALICE, "2026-09-05 10:00:00", SHA_AUD1)
        _insert_message(paired_dbs, "T1", ALICE, "about Obsidian and OKR", "2026-09-05 09:59:00")
        multipart_server["status"] = 500
        multipart_server["body"] = b"inference failed for Obsidian, OKR"

        out = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1", use_chat_context=True)
        assert out["error"]["code"] == "internal"
        assert "Obsidian" not in out["error"]["message"]
        assert "OKR" not in out["error"]["message"]
        assert "[redacted]" in out["error"]["message"]

    def test_server_http_500_json_unicode_escape_is_redacted(self, tmp_path, monkeypatch):
        audio = tmp_path / "note.ogg"
        _write_wav(audio)
        escaped_body = json.dumps({"error": "invalid prompt Évora Sul, Conceição and évora"}, ensure_ascii=True)
        assert (
            r"\u00c9vora" in escaped_body and r"Concei\u00e7\u00e3o" in escaped_body and r"\u00e9vora" in escaped_body
        )

        class Resp:
            status_code = 500
            text = escaped_body

            def json(self):
                return json.loads(escaped_body)

        monkeypatch.setattr(transcribe.httpx, "post", lambda *a, **kw: Resp())
        cfg = WhisperConfig(url="http://127.0.0.1:8178/inference", binary=None, model=None, language="pt", timeout_s=10)
        with pytest.raises(TranscriptionError) as raised:
            transcribe._transcribe_file(str(audio), config=cfg, prompt="Évora Sul, Conceição")
        msg = str(raised.value)
        assert "[redacted]" in msg
        for leaked in ("Évora", "évora", "Sul", "Conceição", r"\u00c9", r"\u00e9", r"\u00e7", r"\u00e3"):
            assert leaked.lower() not in msg.lower()

    @pytest.mark.parametrize(
        "payload",
        [
            {"error": {"detail": 'bad "prompt" O\'Connor'}},
            {"detail": 'missing "text" for O\'Connor'},
        ],
    )
    def test_server_http_200_repr_escaped_apostrophe_is_redacted(self, tmp_path, monkeypatch, payload):
        audio = tmp_path / "note.ogg"
        _write_wav(audio)
        assert r"O\'Connor" in str(payload)

        class Resp:
            status_code = 200
            text = json.dumps(payload)

            def json(self):
                return payload

        monkeypatch.setattr(transcribe.httpx, "post", lambda *a, **kw: Resp())
        cfg = WhisperConfig(url="http://127.0.0.1:8178/inference", binary=None, model=None, language="pt", timeout_s=10)
        with pytest.raises(TranscriptionError) as raised:
            transcribe._transcribe_file(str(audio), config=cfg, prompt="O'Connor, Zephyr")
        msg = str(raised.value)
        assert "[redacted]" in msg
        assert "O'Connor" not in msg and r"O\'Connor" not in msg and "Connor" not in msg

    def test_cli_error_redacts_wrapped_encoded_single_token_underscore_ansi_and_nfd(self, tmp_path, monkeypatch):
        audio = tmp_path / "note.ogg"
        _write_wav(audio)
        model = tmp_path / "ggml-small.bin"
        model.write_bytes(b"ggml")
        binary = tmp_path / "whisper-cli"
        binary.write_bytes(b"#!/bin/sh\n")
        nfd_term = unicodedata.normalize("NFD", "Évora Sul")
        stderr = (
            "process result failed: "
            "wrapped=Évora\nSul "
            "spaced=Évora   Sul "
            "single=Évora "
            "tail=Sul "
            "url1=%C3%89vora%20Sul "
            "url2=%C3%89vora+Sul "
            "url3=%c3%a9vora "
            "url4=%22O%27Connor%22 "
            "under=_Zephyr_ bad_PR_key "
            "ansi=\x1b[31mZephyr\x1b[0m \x1b[1;33mÉvora\x1b[0m \x1b[32mSul\x1b[0m "
            f"nfd={nfd_term}"
        )

        def fake_run(cmd, **kwargs):
            if cmd[0] == "ffmpeg":
                Path(cmd[-1]).write_bytes(audio.read_bytes())
                return subprocess.CompletedProcess(cmd, 0, "", "")
            raise subprocess.CalledProcessError(1, cmd, stderr=stderr)

        monkeypatch.setattr(transcribe.subprocess, "run", fake_run)
        cfg = WhisperConfig(url=None, binary=str(binary), model=str(model), language="pt", timeout_s=10)
        with pytest.raises(TranscriptionError) as raised:
            transcribe._transcribe_file(str(audio), config=cfg, prompt="Évora Sul, O'Connor, Zephyr, PR")
        msg = str(raised.value)
        assert "process result failed" in msg
        assert "tail=[redacted]" in msg
        scrubbed = msg.replace("process result failed", "")
        for leaked in (
            "Évora",
            "évora",
            "E\u0301vora",
            "Sul",
            "Connor",
            "Zephyr",
            "%C3%89",
            "%c3%a9",
            "%27",
            "PR",
        ):
            assert leaked.lower() not in scrubbed.lower(), f"leaked {leaked!r} in {msg!r}"


class TestValidationPolicyAndStrictArgs:
    def test_use_chat_context_requires_chat_jid_and_message_id(self, tmp_path, monkeypatch):
        monkeypatch.setenv("WHATSAPP_MEDIA_ROOTS", str(tmp_path))
        audio = tmp_path / "a.ogg"
        _write_wav(audio)
        for kwargs in (
            {"file_path": str(audio), "use_chat_context": True},
            {"chat_jid": ALICE, "use_chat_context": True},
            {"message_id": "AUD1", "use_chat_context": True},
            {"use_chat_context": True},
        ):
            out = main.transcribe_audio(**kwargs)
            assert out["error"]["code"] == "invalid_argument"
            assert "use_chat_context" in out["error"]["message"]

    def test_disallowed_chat_refused_even_with_cached_transcript_or_file_path(self, paired_dbs, tmp_path, monkeypatch):
        monkeypatch.setenv("WHATSAPP_MEDIA_ROOTS", str(tmp_path))
        monkeypatch.setattr(whatsapp, "CHAT_POLICY", ChatPolicy.from_entries([BOB]))
        audio = _cached_audio(paired_dbs, "AUD1", ALICE, "2026-09-05 10:00:00", SHA_AUD1)
        media_notes.store_transcript(SHA_AUD1, {"text": "stored text", "language": "pt", "backend": "server"})

        out_cached = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1", use_chat_context=True)
        assert out_cached["error"]["code"] == "denied"

        out_path = main.transcribe_audio(chat_jid=ALICE, message_id="AUD1", file_path=str(audio), use_chat_context=True)
        assert out_path["error"]["code"] == "denied"

    async def test_strict_args_accepts_use_chat_context_and_rejects_typo(
        self, paired_dbs, multipart_server, tmp_path, monkeypatch
    ):
        monkeypatch.setenv("WHATSAPP_MEDIA_ROOTS", str(tmp_path))
        monkeypatch.setenv("WHISPER_URL", multipart_server["url"])
        monkeypatch.setattr(tool_policy, "_active", ToolPolicy(deny=frozenset({"download_media"})))
        _cached_audio(paired_dbs, "AUD1", ALICE, "2026-09-05 10:00:00", SHA_AUD1)
        _insert_message(paired_dbs, "T1", ALICE, "checking Prisma", "2026-09-05 09:59:00")

        ok = await main.mcp.call_tool(
            "transcribe_audio", {"chat_jid": ALICE, "message_id": "AUD1", "use_chat_context": True}
        )
        assert ok.is_error is not True
        assert multipart_server["calls"][0]["fields"]["prompt"] == b"Prisma"

        audio = tmp_path / "a.ogg"
        _write_wav(audio)
        declared = await main.mcp.call_tool("transcribe_audio", {"file_path": str(audio), "use_chat_context": True})
        assert declared.is_error is True
        payload = json.loads(declared.content[0].text)
        assert payload["error"]["code"] == "invalid_argument"
        assert "chat_jid and message_id" in payload["error"]["message"]

        typo = await main.mcp.call_tool("transcribe_audio", {"file_path": str(audio), "use_chat_ctx": True})
        assert typo.is_error is True
        err = json.loads(typo.content[0].text)["error"]
        assert err["code"] == "invalid_argument"
        assert "use_chat_ctx" in err["message"] and "use_chat_context" in err["message"]
