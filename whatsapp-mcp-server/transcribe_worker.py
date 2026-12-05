"""Background transcription of received and sent voice notes (``TRANSCRIBE_ON_INGEST``).

``transcribe_audio`` only ever transcribes the one message an agent asks about,
so a voice-heavy archive stays unreadable until somebody walks it by hand. With
``TRANSCRIBE_ON_INGEST=1`` this module runs a single daemon thread inside the
MCP server process that does the walking: every ``TRANSCRIBE_ON_INGEST_INTERVAL_S``
seconds it looks for received and sent audio rows whose bytes are cached and whose hash has
no transcript yet, transcribes up to ``TRANSCRIBE_ON_INGEST_BATCH`` of them
through the configured whisper backend, and stores the text with
``media_notes`` under the same keys ``transcribe_audio`` writes. With
``TRANSCRIBE_ON_INGEST_FETCH=1`` it also asks the bridge for audio whose bytes
are not cached, so auto-download off or a retention sweep no longer leaves the
archive silent.

Properties that matter:

- **Off by default.** Whisper on CPU is the most expensive thing this server can
  do; an operator opts in.
- **Idempotent by sha256.** The work list is "rows with no ``transcript`` note",
  so a restart resumes where it stopped and the same audio forwarded into three
  chats is transcribed once.
- **The walk always moves.** Each round looks at the newest rows, so a voice
  note that just arrived is transcribed next interval, and then at a page
  starting where the previous round stopped (``Position``), so audio it cannot
  read never hides the older audio it can.
- **Concurrency one.** One thread, one file at a time, sleeping between batches:
  the box keeps a core free for the tools.
- **Never blocks a tool call.** Its own SQLite connections, its own thread, and
  a failure anywhere is logged and dropped, never raised into the server.
- **Failures are not retried forever.** A file whisper cannot read gets a
  ``transcript_error`` note, which excludes it from the work list exactly like a
  transcript does. Clearing the note
  (``annotate_media(sha256, "transcript_error", "")``) queues it again.
- **An outage is not a failure.** A backend that cannot be reached at all — the
  whisper container still starting, a 5xx, a model that was moved — ends the
  round with a warning and no note, so those files are tried again next
  interval; the notes an older build wrote for such an outage are cleared when
  the worker starts (``clear_outage_failures``).
- **The status feed is not walked.** ``status@broadcast`` is everyone's status
  posts, not a conversation: its voice notes are neither fetched nor
  transcribed here, cached or not, and ``coverage`` leaves them out of the
  backlog for the same reason. ``transcribe_audio`` on one still works.
- **Media that can never arrive is recorded once.** When the bridge answers
  ``media_unavailable`` — the sender's phone was asked to re-upload and said the
  file is gone, or the row carries no media key to decrypt it with — the hash
  gets a ``media_unavailable`` note and leaves the work list, instead of being
  asked for again on every pass over the archive (issues #378, #392).

``messages.db`` is the bridge's; this module only ever reads it. Everything it
writes goes to ``notes.db``, and the policies that bound the tools bound it too:
``WHATSAPP_ALLOWED_CHATS`` for what it may see, and the tool policy for what it
may do — a deployment that does not offer ``transcribe_audio`` gets no worker,
and one that does not offer ``download_media`` gets no fetching.
"""

from __future__ import annotations

import functools
import hashlib
import itertools
import logging
import os
import sqlite3
import stat
import threading
import time
from collections import OrderedDict
from collections.abc import Callable, Iterator, Mapping
from contextlib import ExitStack, contextmanager
from dataclasses import dataclass, replace
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any
from uuid import uuid4

import media_inventory
import media_notes
import media_remote
import whatsapp
from chat_policy import policy_operation
from errors import MEDIA_REFUSED_CODE, ToolError
from media_notes import MEDIA_UNAVAILABLE_KEY, TRANSCRIPT_ERROR_KEY, TRANSCRIPT_KEY, store_transcript
from private_files import private_open
from runtime_settings import INGEST_CHATS_ENV, ingest_chat_clause, parse_ingest_chats
from tool_policy import (
    ALLOW_TOOLS_ENV,
    DENY_TOOLS_ENV,
    DOWNLOAD_TOOL,
    ToolPolicy,
    active_policy,
    load_tool_policy,
    parse_bool_env,
    runtime_policy_enabled,
)
from transcribe import BackendUnavailableError, TranscriptionError, load_config, transcribe_file
from whatsapp import CHAT_POLICY

logger = logging.getLogger("whatsapp_mcp")
# One blocked head, not an unbounded duration cache. File identity is rechecked
# each round so replacement/purge/new work cannot inherit an old pause.
_blocked_quota: tuple[tuple[Any, ...], float] | None = None
# Bounded process-local negative catalog answers, never authorization decisions.
_cache_checks: OrderedDict[tuple[str, str, str], tuple[str, float, float, bool, str | None]] = OrderedDict()
_last_batch_state: tuple[int, int] | None = None
CACHE_RETRY_INITIAL_S = 300.0
CACHE_RETRY_MAX_S = 6 * 60 * 60.0
# Retain pending rows across large archive walks, up to 100,000 small entries
# (roughly 100 MiB with ordinary IDs). At capacity, new misses stay unremembered
# instead of evicting still-pending rows and churning the entire archive.
CACHE_CHECK_LIMIT = 100_000

ENABLED_ENV = "TRANSCRIBE_ON_INGEST"
INTERVAL_ENV = "TRANSCRIBE_ON_INGEST_INTERVAL_S"
BATCH_ENV = "TRANSCRIBE_ON_INGEST_BATCH"
FETCH_ENV = "TRANSCRIBE_ON_INGEST_FETCH"
# The instant sent voice notes started counting (issue #751). Turning sent audio
# on, an upgrade where it defaults on included, must not send the stored history
# of sent audio to the provider in one go: only sent audio at or after this
# instant joins the work list. notes.db keeps it (notes_meta) from the first
# start whose worker runs with sent audio on, so a restart or a recreated
# container on the same store does not move it. Only a running worker with sent
# audio off clears it; a process without the worker leaves this shared state alone.
SENT_SINCE_KEY = "ingest_sent_since"

# The tools this worker is: it transcribes like `transcribe_audio` and fetches
# like `download_media` (DOWNLOAD_TOOL, shared with the tools that fetch
# implicitly), so the tool policy that hides either one binds it too.
TRANSCRIBE_TOOL = "transcribe_audio"

DEFAULT_INTERVAL_S = 300.0
MIN_INTERVAL_S = 5.0
DEFAULT_BATCH = 10
MAX_BATCH = 200
INGEST_READ_LIMIT = 256 * 1024 * 1024
# Rows walked per wanted transcript, past the newest ones. Audio whose bytes were
# never cached (or were purged) cannot be transcribed and would otherwise fill
# every round; the walk steps over it a page at a time (see ``Position``).
CANDIDATE_FACTOR = 5
# Consecutive failed downloads that end the fetching for a page: one bad file
# must not stop the batch, a bridge that is down must not be asked ten times.
MAX_FETCH_FAILURES = 3
# Downloads a round may spend on the newest rows while the walk is deeper in the
# archive, so a voice note that arrives with no bytes cached is not invisible
# until the walk wraps. Small on purpose, and below MAX_FETCH_FAILURES: newest
# rows the bridge refuses must not eat the budget the walk needs.
HEAD_FETCHES = 2
# A note value is capped at 64 KiB; a backend error message needs far less.
MAX_ERROR_CHARS = 500
# Consecutive files the backend refused to be asked about that end a round. A
# backend that is down answers the same way for every file, so three in a row is
# the deployment; one or two, with a transcription in between, is a single
# request the server choked on, and skipping it keeps the batch moving instead
# of letting one voice note stall the walk for ever.
MAX_OUTAGE_SKIPS = 3
# The bridge's code for "these bytes can never arrive" (errMediaUnavailable in
# whatsapp-bridge/media.go): the sender's phone was asked to re-upload and said
# the file is gone (issue #378), or the row was stored without the CDN fields a
# download needs (issue #392). Asking again cannot help either way, so the row
# is noted and skipped instead of retried on every pass.
MEDIA_UNAVAILABLE_CODE = "media_unavailable"
MEDIA_RETRY_BACKOFF_CODE = "media_retry_backoff"
# ``transcript_error`` values written before an outage was told apart from a file
# whisper cannot read (#377): they name the backend, not the audio, so they are
# cleared once per process at startup and those files queue up again. Matched
# case-insensitively against the stored value, which is "<type>: <message>".
OUTAGE_NOTE_MARKERS = (
    "http transcription backend request failed",
    "http transcription backend returned http",
    "http transcription backend response exceeds limits",
    "http transcription requires",
    "whisper server request failed",  # refused, reset, timed out, DNS
    "invalidurl",  # a WHISPER_URL httpx would not build, which escaped the old catch
    "whisper server returned http 5",  # 5xx: loading its model, or fallen over
    # A WHISPER_URL that points at the wrong path answers these for every file.
    "whisper server returned http 404",
    "whisper server returned http 405",
    "whisper server returned http 501",
    "whisper_url is not set",
    "whisper_bin not found",
    "whisper_model not found",
    "whisper_model must point",
    "no whisper backend configured",
    "ffmpeg is required",
)


@dataclass(frozen=True)
class IngestConfig:
    enabled: bool
    interval_s: float
    batch: int
    fetch: bool = False
    include_sent: bool = True
    # The instant above, in the stored timestamp spelling; None counts no sent audio.
    sent_since: str | None = None
    # Keep lifecycle flags in the same frozen value so publication/readers and
    # deferred/retry transitions stay atomic; splitting requires a second state
    # object across every installer, loop and coverage consumer.
    worker_running: bool = False
    sent_claim_pending: bool = False
    sent_reset_token: str | None = None
    backend_provider: str = "whisper_cpp"


_ingest_config: IngestConfig | None = None


@dataclass(frozen=True)
class Candidate:
    """One eligible voice note waiting for a transcript."""

    message_id: str
    chat_jid: str
    sha256: str
    path: str


@dataclass(frozen=True)
class Fetched:
    """One download attempt: the readable path, or why there will never be one."""

    path: str | None = None
    # A permanent media_unavailable or too_large answer, with its reason.
    # Empty for a failure worth retrying.
    unavailable: str = ""
    too_large: bool = False
    refused: str = ""  # unsafe row identity; other copies of the hash can still be fetched
    refusal_recorded: bool | None = None
    # The bridge asked the phone for this file recently and will not ask again
    # yet: not an outage and not final, so neither a strike nor a note.
    backoff: bool = False
    answer: str | None = None  # fingerprint of the exact per-file bridge answer


@dataclass(frozen=True)
class Position:
    """Where the last round stopped walking the pending rows.

    ``(timestamp, id, chat_jid)`` is a total order over ``messages`` (the primary
    key is ``(id, chat_jid)``, and forwards reuse an id across chats), so a round
    resumes exactly past the last row it looked at instead of reading the same
    newest page again. ``None`` means "start at the newest row".
    """

    timestamp: str
    message_id: str
    chat_jid: str


@dataclass(frozen=True)
class Selection:
    """The candidates one round will transcribe, and where its walk stopped."""

    candidates: list[Candidate]
    examined: int
    position: Position | None


@dataclass(frozen=True)
class BatchResult:
    pending: int
    transcribed: int
    failed: int
    examined: int = 0
    position: Position | None = None
    # The whisper backend was unreachable: the round stopped early, wrote no
    # notes and left the walk where it was, so the next one retries these files.
    outage: bool = False


def load_ingest_config(env: Mapping[str, str] | None = None) -> IngestConfig:
    """Read the TRANSCRIBE_ON_INGEST_* variables; an unreadable value is an error."""
    source: Mapping[str, str] = os.environ if env is None else env
    enabled = parse_bool_env(source.get(ENABLED_ENV), ENABLED_ENV)
    parse_ingest_chats(source.get(INGEST_CHATS_ENV))
    return IngestConfig(
        enabled=enabled,
        interval_s=_parse_interval(source.get(INTERVAL_ENV)),
        batch=_parse_batch(source.get(BATCH_ENV)),
        fetch=parse_bool_env(source.get(FETCH_ENV), FETCH_ENV),
        include_sent=whatsapp.ingest_include_sent(source),
    )


def ingest_config() -> IngestConfig:
    """The local worker snapshot; workerless coverage reads the stored bound per call."""
    global _ingest_config
    if _ingest_config is None:
        _ingest_config = load_ingest_config()
    if not _ingest_config.worker_running:
        # Another stdio process can claim/reset the shared instant after this
        # process started. Only a local worker needs a fixed startup snapshot.
        return replace(_ingest_config, sent_since=_stored_sent_since() if _ingest_config.include_sent else None)
    return _ingest_config


def _canonical_instant(stored: str) -> str:
    """A stored instant in the timestamp spelling; ValueError when it is not one."""
    return whatsapp.timestamp_bound(whatsapp.parse_db_time(stored))


def _sent_reset_path() -> Path:
    """A durable reset intent outside SQLite, so SQLITE_BUSY cannot hide a failed clear."""
    return Path(media_notes.notes_db_path() + ".ingest-sent-reset")


def _sent_reset_token() -> str | None:
    path = _sent_reset_path()
    try:
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode):
            raise OSError("A sent audio reset marker must be a regular file, never a symlink")
        if info.st_size > 128:
            raise OSError("A sent audio reset marker exceeds limits")
        try:
            return path.read_text(encoding="ascii").strip() or f"legacy:{info.st_mtime_ns}"
        except UnicodeError as exc:
            raise OSError("A sent audio reset marker is unreadable") from exc
    except FileNotFoundError:
        return None


def _stored_sent_since() -> str | None:
    """Read shared state without writing; a pending, unacknowledged reset counts no sent audio."""
    try:
        token = _sent_reset_token()
        keys = (SENT_SINCE_KEY,) if token is None else (SENT_SINCE_KEY, SENT_SINCE_KEY + ":reset")
        values = media_notes.read_meta_values(keys)
        if token is not None and values.get(SENT_SINCE_KEY + ":reset") != token:
            return None
        stored = values.get(SENT_SINCE_KEY)
        if stored is None:
            return None
        since = _canonical_instant(stored)
        if whatsapp.parse_db_time(since) > datetime.now(UTC) + timedelta(minutes=5):
            _warn_future_sent_read()
            return None
        return since
    except (sqlite3.Error, OSError, ValueError):
        return None


@functools.lru_cache(maxsize=1)
def _warn_future_sent_read() -> None:
    logger.warning("stored sent audio instant is in the future; ignoring it in workerless reads")


def _persist_sent_since(config: IngestConfig) -> IngestConfig:
    """Retry the chosen bound without moving it, acknowledging a reset in the same transaction."""
    assert config.sent_since is not None
    chosen = config.sent_since
    token = config.sent_reset_token
    try:
        token = token or _sent_reset_token()
        since = media_notes.claim_meta(SENT_SINCE_KEY, chosen, replace=config.sent_claim_pending, reset_token=token)
        try:
            since = _canonical_instant(since)
            if whatsapp.parse_db_time(since) > datetime.now(UTC) + timedelta(minutes=5):
                chosen = chosen if config.sent_claim_pending else whatsapp.timestamp_bound(datetime.now(UTC))
                config = replace(config, sent_since=chosen)
                logger.warning("stored sent audio instant is in the future; replacing it with %s", chosen)
                since = media_notes.claim_meta(SENT_SINCE_KEY, chosen, replace=True)
        except ValueError:
            since = media_notes.claim_meta(SENT_SINCE_KEY, chosen, replace=True)
    except (sqlite3.Error, OSError) as exc:
        logger.warning(
            "could not record when sent audio started counting (%s); counting from %s and retrying",
            exc,
            config.sent_since,
        )
        return replace(config, sent_claim_pending=True, sent_reset_token=token)
    try:
        _sent_reset_path().unlink(missing_ok=True)
    except OSError:
        # The reset identity was acknowledged atomically. Even if this file
        # survives every restart, it cannot advance the stored instant again.
        logger.warning("could not remove acknowledged sent audio reset marker; keeping the recorded instant")
    return replace(config, sent_since=since, sent_claim_pending=False, sent_reset_token=token)


def _first_sent_bound() -> str:
    """Allow late phone delivery from the archive edge, capped to a day before startup."""
    now = datetime.now(UTC)
    conn = None
    try:
        conn = whatsapp._connect_messages_db()
        latest = conn.execute("SELECT MAX(timestamp) FROM messages").fetchone()[0]
        if latest is not None:
            return whatsapp.timestamp_bound(min(now, max(whatsapp.parse_db_time(latest), now - timedelta(days=1))))
    except Exception:  # noqa: BLE001 - a malformed archive edge must never stop MCP startup
        logger.warning("could not read the archive edge for sent audio; counting from this start")
    finally:
        if conn is not None:
            conn.close()
    return whatsapp.timestamp_bound(now)


def _settle_sent_since(config: IngestConfig, *, running: bool) -> IngestConfig:
    """Keep, record or clear the instant sent audio counts from before publication."""
    if running and config.include_sent:
        chosen = config.sent_since or _stored_sent_since() or _first_sent_bound()
        config = _persist_sent_since(replace(config, sent_since=chosen, worker_running=True))
    elif running:
        reset = _sent_reset_path()
        try:
            media_notes.forget_meta(SENT_SINCE_KEY)
        except (sqlite3.Error, OSError) as exc:
            logger.warning("could not clear when sent audio started counting: %s; reset pending", exc)
            # Only a failed clear needs durable recovery. An absent instant or
            # a successful DELETE must not create/fsync a marker at all.
            try:
                with private_open(str(reset), "w", encoding="ascii") as marker:
                    marker.write(uuid4().hex)
                    marker.flush()
                    os.fsync(marker.fileno())
            except OSError:
                logger.warning("could not persist the sent audio reset; continuing with inbound audio only")
        else:
            try:
                reset.unlink(missing_ok=True)
            except OSError:
                logger.warning("could not remove the sent audio reset marker after clearing the instant")
        config = replace(config, sent_since=None, worker_running=True)
    else:
        config = replace(config, sent_since=None, worker_running=False)
    return config


def _parse_interval(raw: str | None) -> float:
    value = (raw or "").strip()
    if not value:
        return DEFAULT_INTERVAL_S
    try:
        seconds = float(value)
    except ValueError:
        raise ValueError(f"{INTERVAL_ENV}={raw!r} is not a number of seconds") from None
    if seconds <= 0:
        raise ValueError(f"{INTERVAL_ENV}={raw!r} must be positive")
    # A sub-second interval would spin the whisper backend, not poll it.
    return max(seconds, MIN_INTERVAL_S)


def _parse_batch(raw: str | None) -> int:
    value = (raw or "").strip()
    if not value:
        return DEFAULT_BATCH
    try:
        count = int(value)
    except ValueError:
        raise ValueError(f"{BATCH_ENV}={raw!r} is not an integer") from None
    if count <= 0:
        raise ValueError(f"{BATCH_ENV}={raw!r} must be positive")
    return min(count, MAX_BATCH)


def _already_handled_clause(conn: sqlite3.Connection) -> tuple[str, list[Any]]:
    """SQL predicate for "this hash is done with": a transcript, or a recorded miss.

    The recorded misses are ``transcript_error`` (whisper could not read the
    file) and ``media_unavailable`` (no download will ever bring the bytes here:
    the sender's phone no longer has them, or the row has no media key — issues
    #378, #392). Both take the row off the work list until the note is cleared.

    notes.db is a separate file, so it is attached to the read connection for the
    query instead of pulling every transcribed hash into the statement as
    parameters. No notes.db (or no table in it yet) means nothing is handled.
    """
    path = media_notes.notes_db_path()
    if not os.path.exists(path):
        return "1", []
    whatsapp.attach_notes_read_only(conn, path)
    refusal_clause = media_notes.media_refusal_clause(conn, "m")
    table = conn.execute("SELECT 1 FROM notesdb.sqlite_master WHERE type = 'table' AND name = 'media_notes'").fetchone()
    if not table:
        return refusal_clause, []
    return (
        "NOT EXISTS (SELECT 1 FROM notesdb.media_notes n "
        "WHERE n.sha256 = lower(hex(m.file_sha256)) AND n.key IN (?, ?, ?)) AND " + refusal_clause,  # nosec B608 # media_refusal_clause uses literal m alias; returned note keys are bound by caller
        [TRANSCRIPT_KEY, TRANSCRIPT_ERROR_KEY, MEDIA_UNAVAILABLE_KEY],
    )


PendingRow = tuple[str, str, str, str, str]  # id, chat, sha256, timestamp, media identity
_media_schema_cache: OrderedDict[tuple[str, int], tuple[str, str]] = OrderedDict()


def _remote_identity_columns(conn: sqlite3.Connection) -> str:
    """Probe optional bridge columns once per schema, including WAL-only migrations."""
    key = (whatsapp.MESSAGES_DB_PATH, conn.execute("PRAGMA main.schema_version").fetchone()[0])
    cached = _media_schema_cache.get(key)
    if cached is None:
        columns = {row[1] for row in conn.execute("PRAGMA table_info(messages)")}
        direct_path = "m.direct_path" if "direct_path" in columns else "NULL"
        catalog = conn.execute("SELECT 1 FROM sqlite_master WHERE name = 'media_cache_refs'").fetchone()
        cache_identity = (
            "(SELECT hex(r.sha256) || ':' || c.stored_at FROM media_cache_refs r "
            "JOIN media_cache c ON c.sha256 = r.sha256 WHERE r.id = m.id AND r.chat_jid = m.chat_jid)"
            if catalog
            else "NULL"
        )
        cached = (direct_path, cache_identity)
        _media_schema_cache[key] = cached
        if len(_media_schema_cache) > 32:
            _media_schema_cache.popitem(last=False)
    _media_schema_cache.move_to_end(key)
    return ", m.url, m.media_key, m.file_enc_sha256, m.file_length, m.filename, " + ", ".join(cached)


def _forget_nonpending(conn: sqlite3.Connection, predicate: str, params: list[Any]) -> None:
    """Invalidate only rows that left the pending set, including another process's notes.

    Check remembered primary keys in bounded batches. A later cleared note can
    then requeue its own row without unrelated notes writes resetting backoff.
    """
    keys = [key for key in _cache_checks if key[0] == whatsapp.MESSAGES_DB_PATH]
    for start in range(0, len(keys), 250):
        chunk = keys[start : start + 250]
        values = ",".join("(?, ?)" for _ in chunk)
        gone = conn.execute(
            f"WITH remembered(id, chat_jid) AS (VALUES {values}) "  # nosec B608 # VALUES holds only (?, ?) pairs and predicate is _pending_rows' fixed clauses; keys and params are bound
            "SELECT r.id, r.chat_jid FROM remembered r LEFT JOIN messages m "
            "ON m.id = r.id AND m.chat_jid = r.chat_jid "
            f"WHERE m.id IS NULL OR NOT ({predicate})",
            [*(part for key in chunk for part in key[1:]), *params],
        ).fetchall()
        for mid, chat in gone:
            _cache_checks.pop((whatsapp.MESSAGES_DB_PATH, mid, chat), None)


def _pending_rows(limit: int, after: Position | None = None, *, sent_since: str | None = None) -> list[PendingRow]:
    """Eligible audio with no transcript, newest first, resuming just past ``after``.

    The status feed is left out, the way ``coverage`` counts the backlog
    (``whatsapp._COVERAGE_AUDIO_WHERE``): the bridge keeps status media on the
    CDN unless ``WHATSAPP_MEDIA_AUTODOWNLOAD_STATUS`` asks for it, so a fetch
    would fill ``store/status@broadcast/`` through the other door, and rows the
    worker only skipped would be a backlog that never drains (issue #447).
    """
    conn = whatsapp._connect_messages_db()
    try:
        remote = media_remote.enabled()
        identity_columns = _remote_identity_columns(conn) if remote else ""
        handled_clause, handled_params = _already_handled_clause(conn)
        sent_clause, sent_params = whatsapp.ingest_sent_clause("m", sent_since)
        clauses = [
            "m.media_type = 'audio'",
            sent_clause,
            "m.file_sha256 IS NOT NULL",
            "m.deleted_at IS NULL",
            f"m.chat_jid <> '{whatsapp.STATUS_BROADCAST_JID}'",  # a module constant, never user input
            handled_clause,
            ingest_chat_clause("m.chat_jid"),
        ]
        params: list[Any] = [*sent_params, *handled_params]
        clause, clause_params = CHAT_POLICY.sql_clause("m.chat_jid")
        clauses.append(clause)
        params.extend(clause_params)
        if media_remote.enabled() and after is None:
            _forget_nonpending(conn, " AND ".join(clauses), params)
        if after is not None:
            # Keyset, not OFFSET: rows transcribed since the last round leave the
            # result and would shift every offset under the walk.
            clauses.append("(m.timestamp < ? OR (m.timestamp = ? AND (m.id > ? OR (m.id = ? AND m.chat_jid > ?))))")
            params.extend([after.timestamp, after.timestamp, after.message_id, after.message_id, after.chat_jid])
        rows = conn.execute(
            f"""
            SELECT m.id, m.chat_jid, lower(hex(m.file_sha256)), m.timestamp {identity_columns}
            FROM messages m
            WHERE {" AND ".join(clauses)}
            ORDER BY m.timestamp DESC, m.id, m.chat_jid
            LIMIT ?
            """,  # nosec B608 # fixed eligibility, ingest and policy clauses; keyset, keys, policy and limit are bound
            (*params, limit),
        ).fetchall()
    finally:
        conn.close()
    return [
        (str(r[0]), str(r[1]), str(r[2]), str(r[3]), hashlib.sha256(repr(r[2:]).encode()).hexdigest() if remote else "")
        for r in rows
    ]


def _walk(head: list[PendingRow], page: list[PendingRow]) -> Iterator[tuple[PendingRow, bool]]:
    """The newest rows first, then the traversal page; the flag says which is which."""
    return itertools.chain(((row, False) for row in head), ((row, True) for row in page))


def find_pending(
    batch: int,
    *,
    fetch: bool = False,
    download: Callable[[str, str], str | None] | None = None,
    position: Position | None = None,
    sent_since: str | None = None,
) -> Selection:
    """Up to ``batch`` voice notes to transcribe, one per distinct hash, and where to resume.

    Two pages are walked. The newest ``batch`` rows first, so a voice note that
    just arrived is never queued behind a backlog (skipped when ``position`` is
    ``None``: the page below already starts at the newest row). Then
    ``CANDIDATE_FACTOR`` times ``batch`` rows starting at ``position``: this is
    the walk that makes progress, so audio this process cannot read — never
    cached, purged, or a bridge that will not send it — is stepped over instead
    of filling every round with the same unprocessable prefix. The returned
    position is the last row the walk resolved, and ``None`` once it reached the
    oldest row: the next round starts again at the newest, and an older readable
    file is therefore reached within a bounded number of rounds.

    With ``fetch`` (``TRANSCRIBE_ON_INGEST_FETCH``) audio whose bytes are not
    cached is asked from the bridge over the same ``/api/download`` path
    ``transcribe_audio`` uses, so auto-download off or a retention sweep no
    longer silences the archive. ``batch`` bounds the downloads — failed
    attempts included, so a bridge that says no to everything cannot turn one
    round into ``CANDIDATE_FACTOR`` times as many requests — and
    ``MAX_FETCH_FAILURES`` failures in a row (what a bridge that is down looks
    like) end the fetching for a page. Most of that budget belongs to the walk:
    the newest rows may spend at most ``HEAD_FETCHES`` of it, and never its last
    download — enough to pick up an arrival whose bytes are not here, too little
    for a newest row the bridge refuses to eat the round. When the budget runs
    out mid-page the position stays at the last row that was *resolved*, so the
    next round asks for the rows this one could not try instead of striding over
    them: with the bridge refusing everything the walk still advances by the
    downloads it attempted, and the rest of the page is read anyway, so audio
    that is already cached further down is picked up in the same round. A file
    the bridge could not send this time is just skipped: it is not the file
    whisper could not read, so it gets no ``transcript_error`` note, and it is
    tried again when the walk comes round. A file the bridge says is *gone* —
    the sender's phone no longer has it, or the row was stored without the CDN
    fields — gets a ``media_unavailable`` note instead, which takes it off the
    work list for good, and costs no strike: an archive of expired media would
    otherwise end every round after three rows (issues #378, #392).
    A file whose media retry failed recently (``media_retry_backoff``: the
    bridge will not ask the phone again until its cooldown passes) is skipped
    without a strike or a note and asked about on a later round (issue #743).
    An immutable unsafe identity (`media_refused`) is recorded per message,
    without a failure strike once recorded or a per-hash unavailability note,
    so another copy of the same audio remains fetchable.
    """
    batch = max(1, batch)
    page_limit = batch * CANDIDATE_FACTOR
    head = _pending_rows(batch, sent_since=sent_since) if position is not None else []
    page = _pending_rows(page_limit, after=position, sent_since=sent_since)
    fetcher = download or whatsapp.download_media
    budget = batch if fetch else 0  # fetch attempts left this round
    head_budget = min(batch - 1, HEAD_FETCHES) if fetch else 0  # ... of which the newest rows may spend these
    failures = 0  # consecutive; a success clears them
    unavailable = 0  # rows whose bytes can never arrive, recorded this round
    parked = False  # out of fetches: the walk stops advancing so nothing is stepped over untried
    walking = False
    caches: dict[str, dict[str, str]] = {}  # chat -> message id -> cached filename
    ownership = None
    remote_lookups: dict[tuple[str, str], dict | None] = {}
    out: list[Candidate] = []
    seen: set[str] = set()
    looked_at: set[tuple[str, str]] = set()  # rows read this round, for the log line
    resolved: set[tuple[str, str]] = set()  # ... of which these are done with (the rest go to the walk)
    next_position = position
    full = False
    for (message_id, chat_jid, sha256, timestamp, media_identity), traversing in _walk(head, page):
        if traversing and not walking:
            walking, failures = True, 0  # the walk gets its own three strikes
        if sha256 in seen or (message_id, chat_jid) in resolved:
            continue  # already picked, or the same row seen on both pages
        looked_at.add((message_id, chat_jid))
        if chat_jid not in caches:
            # Names only: the worker wants the path of a file, never its size,
            # so the chat's map costs one directory read and no stat (#318).
            if not media_remote.enabled() and ownership is None:
                ownership = media_inventory._CacheOwnership(wide=True)
            caches[chat_jid] = {} if media_remote.enabled() else media_inventory.list_chat_names(chat_jid, ownership)
        if media_remote.enabled():
            identity = (chat_jid, message_id)
            check_key = (whatsapp.MESSAGES_DB_PATH, message_id, chat_jid)
            previous = _cache_checks.get(check_key)
            waiting = bool(previous and previous[0] == media_identity and time.monotonic() < previous[1])
            if waiting and previous and (not fetch or previous[3]):
                _cache_checks.move_to_end(check_key)
                resolved.add((message_id, chat_jid))
                if traversing and not parked:
                    next_position = Position(timestamp, message_id, chat_jid)
                continue
            if not waiting and identity not in remote_lookups:
                remote_lookups[identity] = media_remote.lookup(chat_jid, message_id)
            if remote_lookups.get(identity):
                caches[chat_jid][message_id] = media_remote.uri(chat_jid, message_id)
                if _cache_checks.pop(check_key, None):
                    logger.info("transcribe_on_ingest: media became cached for %s", message_id)
            elif not waiting:
                delay = (
                    min(previous[2] * 2, CACHE_RETRY_MAX_S)
                    if previous and previous[0] == media_identity
                    else CACHE_RETRY_INITIAL_S
                )
                if previous is not None or len(_cache_checks) < CACHE_CHECK_LIMIT:
                    answer = previous[4] if previous and previous[0] == media_identity else None
                    _cache_checks[check_key] = (media_identity, time.monotonic() + delay, delay, False, answer)
                    _cache_checks.move_to_end(check_key)
                if not previous or previous[0] != media_identity:
                    logger.info("transcribe_on_ingest: no cached media for %s; backing off", message_id)
        cached = caches[chat_jid].get(message_id)
        if cached is None and not traversing:
            if head_budget <= 0 or budget <= 0:
                continue  # the newest rows are out of downloads; the walk still owns the rest
            head_budget -= 1
        if cached is None and traversing and fetch and budget <= 0:
            parked = True
        if traversing and not parked:
            next_position = Position(timestamp=timestamp, message_id=message_id, chat_jid=chat_jid)
        path: str | None = None
        if cached is not None:
            path = cached if media_remote.enabled() else os.path.join(media_inventory.chat_media_dir(chat_jid), cached)
        elif budget > 0:
            budget -= 1
            fetched = _fetch_bytes(
                message_id,
                chat_jid,
                fetcher,
                caches,
                quiet=failures > 0,
                ownership=ownership,
                repeat_answer=previous[4]
                if media_remote.enabled() and previous and previous[0] == media_identity
                else None,
            )
            if media_remote.enabled() and check_key in _cache_checks:
                remembered = _cache_checks[check_key]
                final = bool(fetched.backoff or fetched.unavailable or fetched.refused)
                if not fetched.path and not final:
                    # A catalog miss is remembered, but a bridge outage has no
                    # final answer about this file. Retry fetching next walk,
                    # retaining the old delay rather than doubling it.
                    remembered = previous if previous and previous[0] == media_identity else remembered
                _cache_checks[check_key] = (*remembered[:3], final, fetched.answer if final else remembered[4])
            path = fetched.path
            if fetched.backoff:
                # Not the bridge failing and not final: give the attempt back
                # (a row in cooldown must not crowd out real downloads) and
                # leave the strike count as it was.
                budget += 1
                if not traversing:
                    head_budget += 1
                resolved.add((message_id, chat_jid))
                continue
            strike = path is None
            if fetched.refused:
                strike = fetched.refusal_recorded is not True
                if fetched.refusal_recorded is None:  # injected fetcher did not attempt to record
                    try:
                        media_notes.record_media_refusal(message_id, chat_jid, fetched.refused)
                        strike = False
                    except (ToolError, sqlite3.Error) as exc:
                        logger.warning("transcribe_on_ingest: could not record media refusal: %s", exc)
            if fetched.unavailable:
                # Not the bridge failing: a final answer about this file.
                # Recording it is what makes the walk stop asking, and it
                # then costs no strike — an archive full of expired media would
                # otherwise end every round after three rows (issue #378).
                # Only injected fetchers currently produce too_large here:
                # /api/download does not emit 413 or preserve that named code.
                # Production S3 size refusals arrive from the blob stream.
                if fetched.too_large and media_remote.enabled():
                    # A catalog entry alone does not establish readability.
                    # Try an alternative through the bounded stream below.
                    path = next(_cached_copy_paths(sha256, (message_id, chat_jid)), None)
                    if path is not None:
                        strike = False
                    elif _record_unavailable(sha256, fetched.unavailable):
                        unavailable += 1
                        strike = False
                elif _cached_copy_exists(sha256, (message_id, chat_jid)):
                    # The same audio is on disk under another row. The note is
                    # per hash, so writing it would hide bytes this process can
                    # already read; the walk transcribes that copy instead.
                    strike = False
                elif _record_unavailable(sha256, fetched.unavailable):
                    unavailable += 1
                    strike = False
                # Otherwise nothing was remembered (notes.db unwritable): keep
                # the strike, so the round still stops after three of them.
            if strike:
                failures += 1
                if failures >= MAX_FETCH_FAILURES:
                    budget = 0
                    logger.warning(
                        "transcribe_on_ingest: %d fetches failed in a row, no more this round", MAX_FETCH_FAILURES
                    )
            else:
                failures = 0
        resolved.add((message_id, chat_jid))
        if path is None:
            continue  # not fetching, done fetching, or the bridge would not send it
        seen.add(sha256)
        if media_remote.enabled():
            _cache_checks.pop((whatsapp.MESSAGES_DB_PATH, message_id, chat_jid), None)
        out.append(Candidate(message_id=message_id, chat_jid=chat_jid, sha256=sha256, path=path))
        if len(out) >= batch:
            full = True
            break
    if not full and not parked and len(page) < page_limit:
        next_position = None  # the walk reached the oldest row; start over at the newest
    if unavailable:
        logger.info(
            "transcribe_on_ingest: %d voice notes no longer fetchable, recorded and skipped from now on",
            unavailable,
        )
    return Selection(candidates=out, examined=len(looked_at), position=next_position)


def _fetch_bytes(
    message_id: str,
    chat_jid: str,
    download: Callable[[str, str], str | None],
    caches: dict[str, dict[str, str]],
    *,
    quiet: bool | None,
    ownership: media_inventory._CacheOwnership | None = None,
    repeat_answer: str | None = None,
) -> Fetched:
    """Ask the bridge to cache one message's media: the local path, or why there is none.

    The path the bridge answers with is the bridge's; this process looks the file
    up in its own view of the chat directory first, so a store mounted under two
    names still works. Only this message's entry is looked up and recorded in
    ``caches``, so the round's map stays true without being rebuilt: refreshing
    the chat's whole map after every fetched file cost a full directory read per
    download (issue #318). The row is resolved right after this, so nothing in
    this round reads that entry back; it is written to keep the map honest.

    ``media_unavailable`` and ``too_large`` are final answers about this file:
    the sender's phone was asked to re-upload and said it no longer has the file
    (issue #378), or the row was stored without the CDN fields a download needs
    (issue #392), or the file exceeds the caller's or bridge's byte limit.
    Clearing its note queues it again after the relevant limit is raised.
    """
    try:
        path = download(message_id, chat_jid)
    except ToolError as exc:
        if exc.code == MEDIA_REFUSED_CODE:
            return Fetched(refused=exc.message, refusal_recorded=exc._media_refusal_recorded)
        if exc.code == MEDIA_RETRY_BACKOFF_CODE:
            # Before #743 this was a strike every round, and every round asked
            # the phone again: the owner's phone, for audio the owner sent.
            answer = hashlib.sha256(f"{exc.code}:{exc.message}".encode()).hexdigest()
            if answer != repeat_answer:
                logger.debug("transcribe_on_ingest: %s waits for its media retry cooldown: %s", message_id, exc.message)
            return Fetched(backoff=True, answer=answer)
        # too_large supports injected fetchers. The production /api/download
        # path cannot produce it; S3 blob refusals are handled while streaming.
        if exc.code in (MEDIA_UNAVAILABLE_CODE, "too_large"):
            # Expected on an old archive, and per file, so it stays at debug:
            # the round logs how many it recorded.
            answer = hashlib.sha256(f"{exc.code}:{exc.message}".encode()).hexdigest()
            if answer != repeat_answer:
                logger.debug("transcribe_on_ingest: %s is not fetchable: %s", message_id, exc.message)
            reason = f"too_large: {exc.message}" if exc.code == "too_large" else exc.message
            return Fetched(unavailable=reason, too_large=exc.code == "too_large", answer=answer)
        _log_fetch_problem(bool(quiet), f"the bridge could not send {message_id}: {exc}")
        return Fetched()
    except Exception as exc:  # noqa: BLE001 - one message must not end the round
        _log_fetch_problem(bool(quiet), f"the bridge could not send {message_id}: {exc}")
        return Fetched()
    if media_remote.enabled():
        if path and media_remote.identity(path) == (chat_jid, message_id):
            return Fetched(path=path)
        _log_fetch_problem(bool(quiet), f"the bytes of {message_id} are not readable here ({path or 'no path'})")
        return Fetched()
    name = media_inventory.lookup_cached_name(chat_jid, message_id, ownership=ownership)
    if name is not None:
        caches.setdefault(chat_jid, {})[message_id] = name
        return Fetched(path=os.path.join(media_inventory.chat_media_dir(chat_jid), name))
    if path and os.path.exists(path):
        return Fetched(path=path)
    _log_fetch_problem(bool(quiet), f"the bytes of {message_id} are not readable here ({path or 'no path'})")
    return Fetched()


def _record_unavailable(sha256: str, reason: str) -> bool:
    """Remember a permanent media skip, so the walk stops asking for the bytes.

    Keyed by content hash like every other note, so the same voice note
    forwarded into three chats is recorded once, and dated in the value as well
    as in ``updated_at`` — ``list_media`` shows values, not timestamps. Clearing
    the note (``annotate_media(sha256, "media_unavailable", "")``) asks the
    bridge again after restoring a phone backup or raising the byte limit.

    Returns whether the note was written: on a notes.db that cannot be written
    the caller must keep counting the round's strikes, or it would spend a whole
    batch of downloads per round on rows it cannot remember.
    """
    dated = f"{datetime.now(UTC).date().isoformat()}: {reason or 'this media can no longer be fetched'}"
    try:
        media_notes.annotate_media(sha256, MEDIA_UNAVAILABLE_KEY, dated[:MAX_ERROR_CHARS])
    except (ToolError, sqlite3.Error, OSError) as exc:
        logger.warning("transcribe_on_ingest: could not record the missing media of %s: %s", sha256[:12], exc)
        return False
    return True


def _cached_copy_paths(sha256: str, exclude: tuple[str, str]) -> Iterator[str]:
    """Cached identities for this hash, subject to the normal chat policy."""
    clauses = ["file_sha256 = ?"]
    params: list[Any] = [bytes.fromhex(sha256)]
    clause, clause_params = CHAT_POLICY.sql_clause("chat_jid")
    clauses.append(clause)
    params.extend(clause_params)
    try:
        conn = whatsapp._connect_messages_db()
        try:
            rows = conn.execute(f"SELECT id, chat_jid FROM messages WHERE {' AND '.join(clauses)}", params).fetchall()  # nosec B608 # fixed hash and policy predicates; params bind hash and policy values
        finally:
            conn.close()
    except (sqlite3.Error, ValueError) as exc:  # unreadable archive, or a hash that is not hex
        logger.debug("transcribe_on_ingest: could not look for other copies of %s: %s", sha256[:12], exc)
        return
    ownership = None if media_remote.enabled() else media_inventory._CacheOwnership()
    for message_id, chat_jid in rows:
        message_id, chat_jid = str(message_id), str(chat_jid)
        if (message_id, chat_jid) == exclude:
            continue
        if media_remote.enabled():
            if media_remote.lookup(chat_jid, message_id) is not None:
                yield media_remote.uri(chat_jid, message_id)
        else:
            name = media_inventory.lookup_cached_name(chat_jid, message_id, ownership=ownership)
            if name is not None:
                yield os.path.join(media_inventory.chat_media_dir(chat_jid), name)


def _cached_copy_exists(sha256: str, exclude: tuple[str, str]) -> bool:
    """An unavailable row must not hide a cached copy of the same hash."""
    return next(_cached_copy_paths(sha256, exclude), None) is not None


@contextmanager
def _ingest_local_file(candidate: Candidate, *, cache_only: bool) -> Iterator[str]:
    """Before parking an oversized hash, actually read any cached alternative."""
    if media_remote.enabled():
        chat, message = media_remote.identity(candidate.path)
        cache_only = cache_only or (message, chat) != (candidate.message_id, candidate.chat_jid)
    with ExitStack() as stack:
        try:
            local = stack.enter_context(
                media_remote.local_file(candidate.path, INGEST_READ_LIMIT, candidate.sha256, cache_only=cache_only)
            )
        except media_remote.MediaReadError as failure:
            if failure.code != "too_large":
                raise
            # Catalog metadata cannot prove that the bytes fit the caller's or
            # bridge's spool limit. No alternative attempt may fetch from CDN.
            exclude = media_remote.identity(candidate.path)
            for path in _cached_copy_paths(candidate.sha256, (exclude[1], exclude[0])):
                try:
                    local = stack.enter_context(
                        media_remote.local_file(path, INGEST_READ_LIMIT, candidate.sha256, cache_only=True)
                    )
                except media_remote.MediaReadError as alternative:
                    if alternative.code in ("too_large", MEDIA_UNAVAILABLE_CODE, MEDIA_REFUSED_CODE):
                        continue
                    raise  # An outage cannot establish a permanent hash miss.
                break
            else:
                raise failure
        yield local


def _log_fetch_problem(quiet: bool | None, message: str) -> None:
    """One warning per round about a dependency (the bridge, the backend); the rest is debug."""
    if quiet is None:
        return  # unchanged per-message failure, already reported
    log = logger.debug if quiet else logger.warning
    log("transcribe_on_ingest: %s", message)


def _default_transcribe(path: str) -> dict[str, Any]:
    return transcribe_file(path, config=load_config(), source="ingest")


def _record_failure(sha256: str, reason: str) -> None:
    """Park a file that cannot be transcribed so the next batch skips it."""
    try:
        media_notes.annotate_media(sha256, TRANSCRIPT_ERROR_KEY, reason[:MAX_ERROR_CHARS] or "unknown error")
    except (ToolError, sqlite3.Error) as exc:
        logger.warning("transcribe_on_ingest: could not record the failure of %s: %s", sha256[:12], exc)


def clear_outage_failures() -> int:
    """Retire the ``transcript_error`` notes a whisper outage caused; returns how many.

    Runs once per process, when the worker starts. Before #377 a backend that
    was merely down — the whisper container still starting, say — parked every
    file of that first round for ever, because a note is what takes a file off
    the work list. Those notes name the backend (``OUTAGE_NOTE_MARKERS``), so
    they can be told from the ones about a file whisper genuinely cannot read,
    which stay. A failure here is logged and dropped: the worker still has a
    backlog to walk.
    """
    try:
        cleared = media_notes.clear_notes_containing(TRANSCRIPT_ERROR_KEY, OUTAGE_NOTE_MARKERS)
    except (ToolError, sqlite3.Error, OSError, ValueError) as exc:
        logger.warning("transcribe_on_ingest: could not clear the failures a whisper outage left: %s", exc)
        return 0
    if cleared:
        logger.info("transcribe_on_ingest: %d voice notes parked by a whisper outage are queued again", cleared)
    return cleared


def clear_oversized_failures() -> int:
    """Recheck size refusals once per start, including after a build raises a limit."""
    try:
        cleared = media_notes.clear_dated_notes_with_prefix(MEDIA_UNAVAILABLE_KEY, "too_large:")
    except (ToolError, sqlite3.Error, OSError, ValueError) as exc:
        logger.warning("transcribe_on_ingest: could not clear oversized media skips: %s", exc)
        return 0
    if cleared:
        logger.info("transcribe_on_ingest: %d oversized voice notes queued again", cleared)
    return cleared


def _record_remote_media_miss(candidate: Candidate, failure: media_remote.MediaReadError) -> bool:
    """A definitive media answer costs no outage strike once safely remembered."""
    try:
        if failure.code == MEDIA_REFUSED_CODE:
            media_notes.record_media_refusal(candidate.message_id, candidate.chat_jid, failure.message)
            return True
        if failure.code == MEDIA_RETRY_BACKOFF_CODE:
            return True  # skipped this round without a note; not an outage (issue #743)
        if failure.code in (MEDIA_UNAVAILABLE_CODE, "too_large"):
            if failure.code == MEDIA_UNAVAILABLE_CODE and _cached_copy_exists(
                candidate.sha256, (candidate.message_id, candidate.chat_jid)
            ):
                return True
            reason = f"too_large: {failure.message}" if failure.code == "too_large" else failure.message
            return _record_unavailable(candidate.sha256, reason)
    except (ToolError, sqlite3.Error):
        logger.warning("transcribe_on_ingest: could not record remote media outcome")
    return False


def run_once(
    batch: int,
    *,
    transcribe: Callable[[str], dict[str, Any]] | None = None,
    fetch: bool = False,
    download: Callable[[str, str], str | None] | None = None,
    position: Position | None = None,
    sent_since: str | None = None,
) -> BatchResult:
    """Transcribe one batch from ``position``. Never raises: a broken batch is a logged batch.

    A backend that cannot be reached at all (``BackendUnavailableError``:
    connection refused, a 5xx, a missing binary or model) writes no note: that
    file is tried again next interval instead of being parked for ever (issue
    #377). ``MAX_OUTAGE_SKIPS`` of them in a row is a backend that is down, and
    ends the round with the walk left where it started; fewer than that is one
    request the server choked on, which is skipped so the rest of the batch is
    still transcribed. Only an answer about *this* file writes
    ``transcript_error``.
    """
    global _blocked_quota, _last_batch_state
    transcribe = transcribe or _default_transcribe
    started = time.monotonic()
    try:
        from transcription_usage import QuotaExceededError, ingest_quota_exhausted

        with policy_operation():
            policy = active_policy() if runtime_policy_enabled() else load_tool_policy()
            if not policy.allows(TRANSCRIBE_TOOL):
                return BatchResult(0, 0, 0, position=position)
            if ingest_quota_exhausted():
                return BatchResult(0, 0, 0, position=position)
            fetch = fetch and policy.allows(DOWNLOAD_TOOL)
            selection = find_pending(batch, fetch=fetch, download=download, position=position, sent_since=sent_since)
    except Exception as exc:  # noqa: BLE001 - the work list must not kill the thread
        logger.warning("transcribe_on_ingest: could not read the archive: %s", exc)
        return BatchResult(0, 0, 0, position=position)  # the read failed, the walk did not move

    pending = selection.candidates
    transcribed = failed = 0
    outages = 0  # consecutive; any answer from the backend clears them
    stopped = False  # ... and MAX_OUTAGE_SKIPS of them ended the round early
    for candidate in pending:
        try:
            with policy_operation():
                if not CHAT_POLICY.allows(candidate.chat_jid):
                    continue
                if runtime_policy_enabled() and not active_policy().allows(TRANSCRIBE_TOOL):
                    return BatchResult(len(pending), transcribed, failed, selection.examined, position)
        except ToolError:
            logger.warning("transcribe_on_ingest: runtime policy unavailable; round paused")
            return BatchResult(len(pending), transcribed, failed, selection.examined, position)
        try:
            with _ingest_local_file(candidate, cache_only=not fetch) as local:
                info = os.stat(local)
                file_identity = (
                    (0, 0, info.st_size, 0)
                    if media_remote.enabled()
                    else (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns)
                )
                identity = (candidate.path, candidate.sha256, *file_identity)
                required = _blocked_quota[1] if _blocked_quota and _blocked_quota[0] == identity else 0
                if ingest_quota_exhausted(required):
                    return BatchResult(len(pending), transcribed, failed, selection.examined, position)
                result = transcribe(local)
            text = str(result.get("text") or "").strip()
            if not text:
                raise TranscriptionError("whisper returned no text")
            store_transcript(candidate.sha256, {**result, "text": text})
        except media_remote.MediaReadError as exc:
            if _record_remote_media_miss(candidate, exc):
                outages = 0
                continue
            # One unavailable object must not masquerade as a global accounting
            # outage and pin healthy candidates behind it forever. Keep the
            # normal bounded outage/retry policy without a permanent failure note.
            outages += 1
            _log_fetch_problem(outages > 1, "remote cached media unavailable")
            stopped = outages >= MAX_OUTAGE_SKIPS
            if stopped:
                break
            continue
        except ToolError as exc:
            if exc.code == "transcription_quota_exceeded":
                if isinstance(exc, QuotaExceededError):
                    _blocked_quota = (identity, exc.required_seconds)
                return BatchResult(len(pending), transcribed, failed, selection.examined, position)
            logger.warning("transcribe_on_ingest: accounting unavailable; round paused")
            return BatchResult(len(pending), transcribed, failed, selection.examined, position)
        except sqlite3.Error:
            logger.warning("transcribe_on_ingest: accounting or cache unavailable; round paused")
            return BatchResult(len(pending), transcribed, failed, selection.examined, position)
        except BackendUnavailableError as exc:
            # Not this file's failure, so no note. One request the server choked
            # on must not stop the batch, and a server that is down must not be
            # asked for every file of it — the same three strikes the fetching uses.
            outages += 1
            _log_fetch_problem(outages > 1, f"the whisper backend is unavailable ({exc})")
            stopped = outages >= MAX_OUTAGE_SKIPS
            if stopped:
                break
            continue
        except FileNotFoundError as exc:
            # The bytes went between the listing and the transcription (a
            # retention sweep, a purge): nothing whisper said, so no note — the
            # row is picked up again, and re-fetched with TRANSCRIBE_ON_INGEST_FETCH.
            # ``outages`` is untouched: the backend was never asked about this
            # one, so it is neither evidence that it is up nor that it is down.
            logger.debug("transcribe_on_ingest: %s is gone: %s", os.path.basename(candidate.path), exc)
            continue
        except Exception as exc:  # noqa: BLE001 - one bad file must not end the batch
            failed += 1
            outages = 0  # the backend answered about this file, so it is up
            _record_failure(candidate.sha256, f"{type(exc).__name__}: {exc}")
            logger.warning("transcribe_on_ingest: %s failed: %s", os.path.basename(candidate.path), exc)
            continue
        outages = 0
        transcribed += 1

    if stopped:
        # The round ended on the backend, not on its work: the walk stays where
        # it was, so the next one asks for these rows instead of striding past.
        # Only the three strikes do this — a single skip lets the walk advance,
        # or one file the server chokes on would pin it here for ever.
        logger.warning("transcribe_on_ingest: %d transcribed before the backend stopped answering", transcribed)
        return BatchResult(len(pending), transcribed, failed, selection.examined, position, outage=True)
    state = (selection.examined, len(pending))
    if pending and (transcribed or failed or state != _last_batch_state):
        logger.info(
            "transcribe_on_ingest: %d examined, %d pending, %d transcribed, %d failed in %.1fs",
            selection.examined,
            len(pending),
            transcribed,
            failed,
            time.monotonic() - started,
        )
    _last_batch_state = state
    return BatchResult(len(pending), transcribed, failed, selection.examined, selection.position)


def _log_ingest_started(config: IngestConfig) -> None:
    logger.info(
        "%s=1: transcribing up to %d voice notes every %.0fs (%s)%s%s",
        ENABLED_ENV,
        config.batch,
        config.interval_s,
        "configured HTTP provider" if config.backend_provider == "openai_compatible" else "whisper on this machine",
        f", fetching uncached audio from the bridge ({FETCH_ENV}=1)" if config.fetch else "",
        f", including sent audio from {config.sent_since}" if config.include_sent else ", inbound audio only",
    )


def _batch_runner(config: IngestConfig) -> Callable[..., BatchResult]:
    return functools.partial(run_once, fetch=config.fetch, sent_since=config.sent_since)


def run_forever(
    config: IngestConfig,
    *,
    stop: threading.Event,
    sleep: Callable[[float], None] = time.sleep,
    run: Callable[..., BatchResult] | None = None,
    settle_on_run: bool = False,
) -> None:
    """Poll until ``stop`` is set. ``sleep`` and ``run`` are injected by the tests.

    The traversal position is carried from one round to the next: that is what
    makes the walk advance past audio it cannot read instead of restarting on
    the same newest page every interval. It lives in this loop only — a restart
    starts at the newest rows again, which is where the new work is.
    """
    global _ingest_config
    run_batch = run or (_batch_runner(config) if not settle_on_run else None)
    position: Position | None = None
    while not stop.is_set():
        if settle_on_run:
            try:
                with policy_operation():
                    if active_policy().allows(TRANSCRIBE_TOOL):
                        config = _settle_sent_since(config, running=True)
                        _ingest_config = config
                        clear_outage_failures()
                        clear_oversized_failures()
                        _log_ingest_started(config)
                        run_batch = run or _batch_runner(config)
                        settle_on_run = False
            except Exception:  # noqa: BLE001 - a transient policy failure must not kill the daemon
                logger.warning("transcribe_on_ingest: could not initialize the sent audio instant; waiting")
            if settle_on_run:
                sleep(config.interval_s)
                continue
        if config.sent_claim_pending:
            previous_bound = config.sent_since
            config = _persist_sent_since(config)
            _ingest_config = config
            if run is None and config.sent_since != previous_bound:
                run_batch = _batch_runner(config)
        assert run_batch is not None
        position = run_batch(config.batch, position=position).position
        if stop.is_set():
            return
        sleep(config.interval_s)


def start_worker(
    config: IngestConfig,
    *,
    stop: threading.Event | None = None,
    sleep: Callable[[float], None] = time.sleep,
    run: Callable[..., BatchResult] | None = None,
    settle_on_run: bool = False,
) -> threading.Thread:
    """Start the poll loop on a daemon thread (so it never holds up shutdown)."""
    event = stop or threading.Event()
    thread = threading.Thread(
        target=run_forever,
        args=(config,),
        kwargs={"stop": event, "sleep": sleep, "run": run, "settle_on_run": settle_on_run},
        name="transcribe-on-ingest",
        daemon=True,
    )
    thread.start()
    return thread


def install_ingest_worker(env: Mapping[str, str] | None = None) -> threading.Thread | None:
    """Start the worker when the operator asked for it, the policy offers it, and a backend exists.

    Called once at startup, for every transport. Returns None (after one log
    line) when it stays off, so a misread of the switch is visible in the log.

    The worker is ``transcribe_audio`` on a timer, and its fetch path is
    ``download_media``: it calls the same whisper backend and the same bridge
    endpoint the tools do, only without an agent asking. So the same tool policy
    applies (``tool_policy.py``). A deployment that took ``transcribe_audio``
    away — ``WHATSAPP_DENY_TOOLS``, or a ``WHATSAPP_ALLOW_TOOLS`` that omits it —
    must not get it back through a background thread, and one that took
    ``download_media`` away keeps the archive as it is: the worker then
    transcribes what is cached and asks the bridge for nothing.
    """
    global _ingest_config
    config = load_ingest_config(env)
    if not config.enabled:
        _ingest_config = _settle_sent_since(config, running=False)
        return None
    policy = load_tool_policy(env)
    policy_unreadable = False
    if runtime_policy_enabled():
        try:
            with policy_operation():
                policy = active_policy()
        except Exception:  # noqa: BLE001 - an unreadable runtime policy means wait, never crash startup
            logger.warning("transcribe_on_ingest: runtime tool policy unreadable, worker waits")
            policy_unreadable = True
            policy = ToolPolicy(deny=frozenset({TRANSCRIBE_TOOL, DOWNLOAD_TOOL}))
    settle_on_run = not policy.allows(TRANSCRIBE_TOOL)
    if not policy.allows(TRANSCRIBE_TOOL) and not policy_unreadable:
        behavior = (
            "the worker waits for a runtime policy change" if runtime_policy_enabled() else "the worker stays off"
        )
        logger.warning(
            "%s=1 but %s / %s do not offer %s; %s (list %s to keep it running)",
            ENABLED_ENV,
            ALLOW_TOOLS_ENV,
            DENY_TOOLS_ENV,
            TRANSCRIBE_TOOL,
            behavior,
            TRANSCRIBE_TOOL,
        )
        if not runtime_policy_enabled():
            _ingest_config = _settle_sent_since(config, running=False)
            return None
    if config.fetch and not policy.allows(DOWNLOAD_TOOL) and not policy_unreadable:
        logger.warning(
            "%s=1 but %s / %s do not offer %s; the worker transcribes cached audio only (list %s to fetch)",
            FETCH_ENV,
            ALLOW_TOOLS_ENV,
            DENY_TOOLS_ENV,
            DOWNLOAD_TOOL,
            DOWNLOAD_TOOL,
        )
        if not runtime_policy_enabled():
            config = replace(config, fetch=False)
    backend_config = load_config(env)
    if backend_config.backend is None:
        logger.warning(
            "%s=1 but no whisper backend is configured; the worker stays off (WHISPER_URL / WHISPER_BIN)", ENABLED_ENV
        )
        _ingest_config = _settle_sent_since(config, running=False)
        return None
    config = replace(config, backend_provider=backend_config.provider)
    config = _settle_sent_since(config, running=not settle_on_run)
    _ingest_config = config
    if settle_on_run:
        return start_worker(config, settle_on_run=True)
    clear_outage_failures()
    clear_oversized_failures()
    _log_ingest_started(config)
    return start_worker(config)
