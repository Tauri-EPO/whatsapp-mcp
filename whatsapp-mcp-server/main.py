import asyncio
import logging
import math
import os
import signal
import sys
from collections.abc import Sequence
from contextlib import suppress
from pathlib import Path
from typing import Any

import anyio
from mcp.server.mcpserver import MCPServer
from mcp_types import ContentBlock, ToolAnnotations
from starlette.middleware import Middleware

import whatsapp
from errors import ToolError, tool_errors
from export import export_dir
from export import export_messages as export_messages_to_disk
from http_auth import (
    BearerTokenMiddleware,
    ForwardedSchemeMiddleware,
    ProxyNetworks,
    RuntimeRateLimitMiddleware,
    Utf8CharsetMiddleware,
    resolve_http_token,
    resolve_max_body_bytes,
    resolve_rate_limit,
    resolve_trusted_proxies,
    resolve_upload_max_bytes,
)
from http_oauth import (
    OAuthMiddleware,
    OAuthSDKAvailabilityMiddleware,
    OAuthSDKScopeMiddleware,
    OAuthTokenVerifier,
    load_oauth_config,
)
from http_sessions import DEFAULT_MAX_SESSIONS, install_idle_session_eviction
from http_upload import UploadApp
from mcp_config import (
    DEFAULT_SESSION_IDLE_TIMEOUT_S,
    build_transport_security,
    resolve_host,
    resolve_port,
    resolve_session_idle_timeout,
    resolve_socket,
    resolve_transport,
    run_http_listeners,
)
from media_image import DEFAULT_MAX_EDGE, DEFAULT_QUALITY
from media_inventory import list_media_page, media_stats
from media_notes import TRANSCRIPT_BACKEND_KEY, TRANSCRIPT_KEY, TRANSCRIPT_LANG_KEY, notes_db_path
from media_notes import annotate_media as notes_annotate_media
from media_notes import clear_media_refusal as notes_clear_media_refusal
from media_notes import get_media_notes as notes_get_media_notes
from media_notes import search_media_notes as notes_search_media_notes
from media_notes import store_transcript as notes_store_transcript
from media_read import DEFAULT_CHUNK_BYTES, INLINE_ENV, content_tool, parse_inline_env
from media_read import cached_only_path as media_cached_only_path
from media_read import read_media as media_read_bytes
from media_resource import MediaResourceServer, attach_resource_links
from media_upload import upload_dir
from notes import annotate as notes_annotate
from notes import attach_notes
from notes import compact as notes_compact
from notes import get_notes as notes_get_notes
from notes import search_notes as notes_search_notes
from observability import JSON_FORMAT_ENV, METRICS_TOKEN_ENV, MetricsMiddleware, log_formatter, metrics_enabled
from parent_watchdog import install_stdio_parent_watchdog
from private_files import tighten_existing_artifacts
from tool_policy import (
    DISABLED_TOOLS_HINT_ENV,
    disabled_tools,
    disabled_tools_hint,
    install_runtime_tool_policy,
    load_tool_policy,
    mutating_tool,
    offers_download,
    parse_bool_env,
    parse_disabled_tools_hint,
    registered_tool_names,
)
from transcribe import (
    CHAT_CONTEXT_AFTER,
    CHAT_CONTEXT_BEFORE,
    TranscriptionError,
    confine_audio_path,
    extract_chat_glossary,
    transcribe_file,
    transcription_configured,
)
from transcribe import load_config as load_whisper_config
from transcribe_worker import install_ingest_worker
from triage import mark_handled as triage_mark_handled
from triage import snooze as triage_snooze
from untrusted import WRAP_ENV, clean_business, parse_wrap_env, untrusted_content
from whatsapp import (
    BLOCKING_CONNECTION_PROBLEMS,
    CHAT_FIELDS,
    CHAT_POLICY,
    LIST_MESSAGES_FIELDS,
    MESSAGES_MAX_LIMIT,
    STATUS_BROADCAST_JID,
    UNANSWERED_FIELDS,
    UNANSWERED_MENTION_FIELDS,
    attach_message_notes,
    fetch_media_notes,
    fetch_sender_identities,
    mention_directory_for,
    msg_to_dict,
    page_size,
    prefetch_sender_names,
    sender_identity,
    shape_rows,
    stored_sender_namespace,
    unknown_lid_digits,
    validate_fields,
)
from whatsapp import (
    _read_bridge_token as whatsapp_read_bridge_token,
)
from whatsapp import (
    _require_allowed as whatsapp_require_allowed,
)
from whatsapp import (
    archive_chat as whatsapp_archive_chat,
)
from whatsapp import (
    block_contact as whatsapp_block_contact,
)
from whatsapp import (
    bridge_status as whatsapp_bridge_status,
)
from whatsapp import (
    contact_profile as whatsapp_contact_profile,
)
from whatsapp import (
    count_chats as whatsapp_count_chats,
)
from whatsapp import (
    count_messages as whatsapp_count_messages,
)
from whatsapp import (
    count_unanswered as whatsapp_count_unanswered,
)
from whatsapp import (
    coverage as whatsapp_coverage,
)
from whatsapp import (
    delete_chat as whatsapp_delete_chat,
)
from whatsapp import (
    delete_message as whatsapp_delete_message,
)
from whatsapp import (
    delete_messages_for_me as whatsapp_delete_messages_for_me,
)
from whatsapp import (
    download_media as whatsapp_download_media,
)
from whatsapp import (
    edit_message as whatsapp_edit_message,
)
from whatsapp import (
    forward_message as whatsapp_forward_message,
)
from whatsapp import (
    get_blocklist as whatsapp_get_blocklist,
)
from whatsapp import (
    get_chat as whatsapp_get_chat,
)
from whatsapp import (
    get_contact_chats_page as whatsapp_get_contact_chats,
)
from whatsapp import (
    get_direct_chat_by_contact as whatsapp_get_direct_chat_by_contact,
)
from whatsapp import (
    get_group_invite_link as whatsapp_get_group_invite_link,
)
from whatsapp import (
    get_group_members as whatsapp_get_group_members,
)
from whatsapp import (
    get_last_interaction as whatsapp_get_last_interaction,
)
from whatsapp import (
    get_message_context as whatsapp_get_message_context,
)
from whatsapp import (
    get_poll_results as whatsapp_get_poll_results,
)
from whatsapp import (
    get_sender_name as whatsapp_get_sender_name,
)
from whatsapp import (
    label_chat as whatsapp_label_chat,
)
from whatsapp import (
    leave_group as whatsapp_leave_group,
)
from whatsapp import (
    lid_jids_of_contact as whatsapp_lid_jids_of_contact,
)
from whatsapp import (
    list_calls_page as whatsapp_list_calls,
)
from whatsapp import (
    list_chats_page as whatsapp_list_chats,
)
from whatsapp import (
    list_labels as whatsapp_list_labels,
)
from whatsapp import (
    list_messages_page as whatsapp_list_messages,
)
from whatsapp import (
    list_unanswered_page as whatsapp_list_unanswered,
)
from whatsapp import (
    list_unread as whatsapp_list_unread,
)
from whatsapp import (
    listed_reading as whatsapp_listed_reading,
)
from whatsapp import (
    manage_group_participants as whatsapp_manage_group_participants,
)
from whatsapp import (
    mark_messages_read as whatsapp_mark_messages_read,
)
from whatsapp import (
    media_notes_for_message as whatsapp_media_notes_for_message,
)
from whatsapp import (
    message_stats as whatsapp_message_stats,
)
from whatsapp import (
    other_phone_spelling as whatsapp_other_phone_spelling,
)
from whatsapp import (
    phone_book_spelling as whatsapp_phone_book_spelling,
)
from whatsapp import (
    purge_media as whatsapp_purge_media,
)
from whatsapp import (
    remove_profile_photo as whatsapp_remove_profile_photo,
)
from whatsapp import (
    request_history as whatsapp_request_history,
)
from whatsapp import (
    search_contacts as whatsapp_search_contacts,
)
from whatsapp import (
    send_audio_message as whatsapp_audio_voice_message,
)
from whatsapp import (
    send_file as whatsapp_send_file,
)
from whatsapp import (
    send_message as whatsapp_send_message,
)
from whatsapp import (
    send_poll as whatsapp_send_poll,
)
from whatsapp import (
    send_reaction as whatsapp_send_reaction,
)
from whatsapp import (
    send_typing as whatsapp_send_typing,
)
from whatsapp import (
    set_about as whatsapp_set_about,
)
from whatsapp import (
    set_display_name as whatsapp_set_display_name,
)
from whatsapp import (
    set_profile_photo as whatsapp_set_profile_photo,
)
from whatsapp import (
    star_message as whatsapp_star_message,
)
from whatsapp import (
    transcription_context_messages as whatsapp_transcription_context_messages,
)
from whatsapp import (
    update_group as whatsapp_update_group,
)

# Initialize the MCP server. Env-var handling is deferred to the __main__ block
# so importing this module never parses env vars or exits the process. With SDK
# v2, host/port/transport security are passed to run() rather than stored on the
# server, so nothing network-related is decided at import time either.
MCP_VERSION = (os.getenv("WHATSAPP_MCP_VERSION") or "dev").strip()
# MediaResourceServer, not MCPServer: the StrictArgumentServer (the SDK drops
# undeclared arguments silently, so a misspelled or invented parameter would be
# ignored instead of reported — strict_args.py) plus the
# whatsapp://media/<chat_jid>/<message_id> resource scheme (media_resource.py).
mcp = MediaResourceServer("whatsapp", version=MCP_VERSION)


# MCP tool annotations (issue #851). Every tool declares all of them, so a client
# or a connector directory never falls back to the spec defaults (which assume a
# destructive, open-world tool). They are hints for the client only: what this
# server refuses is decided by @mutating_tool and tool_policy.py, never by these.
# tests/test_tool_annotations.py fails on a registered tool that lacks any.
def _reads(title: str, *, open_world: bool) -> ToolAnnotations:
    """A tool that changes nothing; open_world when it asks WhatsApp or another service."""
    return ToolAnnotations(title=title, read_only_hint=True, open_world_hint=open_world)


def _writes(title: str, *, destructive: bool, idempotent: bool, open_world: bool) -> ToolAnnotations:
    """A tool that changes state, on WhatsApp or in local MCP-owned files (notes, exports)."""
    return ToolAnnotations(
        title=title,
        read_only_hint=False,
        destructive_hint=destructive,
        idempotent_hint=idempotent,
        open_world_hint=open_world,
    )


STATUS_DETAIL_ENV = "WHATSAPP_STATUS_DETAIL"


def _status_detail_allowed() -> bool:
    """WHATSAPP_STATUS_DETAIL: unset allows detail=true; false refuses it (issue #831)."""
    raw = os.getenv(STATUS_DETAIL_ENV)
    if raw is None or not raw.strip():
        return True
    return parse_bool_env(raw, STATUS_DETAIL_ENV)


def _minimal_reason(full: dict[str, Any], restriction: str | None) -> str:
    """A reason without bridge URLs, exception text or operator API paths."""
    if "connected" not in full:
        return "bridge unreachable"
    if restriction:
        return f"WhatsApp account restricted ({restriction}); the operator must act"
    if full.get("pairing_state"):
        return "WhatsApp pairing in progress; the operator must complete it"
    if not full.get("paired"):
        return "not paired with a phone yet; the operator must pair it"
    return "paired but disconnected from WhatsApp; it reconnects automatically"


def _minimal_status(full: dict[str, Any]) -> dict[str, Any]:
    """ok/paired/connected, a generic reason when not ok, the restriction and transcription flag.

    No bridge URL, own phone/LID, build, transcription backend, cache sizes or
    send usage: a hosted operator may not want those in the end user's AI client.
    """
    out: dict[str, Any] = {
        "ok": bool(full.get("ok")),
        "paired": bool(full.get("paired")),
        "connected": bool(full.get("connected")),
    }
    problem = full.get("connection_problem")
    kind = problem.get("kind") if isinstance(problem, dict) else None
    restriction = kind if kind in BLOCKING_CONNECTION_PROBLEMS else None
    if not out["ok"]:
        out["reason"] = _minimal_reason(full, restriction)
    if full.get("pairing_state"):
        out["pairing_state"] = full["pairing_state"]
    if restriction and isinstance(problem, dict):
        out["restriction"] = {"kind": restriction}
        if problem.get("expires_at"):
            out["restriction"]["expires_at"] = problem["expires_at"]
    # Configuration only, never a probe: whether transcribe_audio can work at all.
    out["transcription_configured"] = transcription_configured()
    out["webhook"] = {key: full["webhook"][key] for key in ("configured", "enabled", "consecutive_failures", "reason")}
    return out


@mcp.tool(annotations=_reads("Get runtime webhook", open_world=False))
@tool_errors
def get_webhook() -> dict[str, Any]:
    """Inspect the existing runtime webhook without changing its destination.

    Returns configured, enabled, a bridge-masked url, events, forward_self,
    forward_status, forward_channels, forward_broadcasts, authorization_set (boolean only),
    allowed_chats ({mode: all|list, entries: count}; the receiver's own chat list
    for message events, never its JIDs; it does not restrict any tool),
    last_success, failing_since, last_failure_at, last_failure_status,
    consecutive_failures, reason, queued and dropped. No destination
    means configured=false. Runtime disabled returns a clear not_found error.
    WHATSAPP_STATUS_DETAIL=false keeps only configured, enabled, consecutive_failures
    and reason. Read-only; configuration/removal require the private operator listener.
    Secrets, Authorization values, fingerprints, full paths and queries stay private.
    """
    return whatsapp.get_webhook(detail=_status_detail_allowed())


@mcp.tool(annotations=_writes("Test runtime webhook", destructive=False, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def test_webhook() -> dict[str, Any]:
    """Send one synthetic event to the already configured runtime webhook.

    Returns delivered, reason and event_id, without message content or credentials.
    A refusal or receiver failure has delivered=false and a safe reason code.
    Runtime disabled returns not_found; no enabled destination returns webhook_not_ready.
    Only the operator can configure or re-enable it; repeating this call cannot fix it.
    Requires send permission and is unavailable in read-only mode. This cannot
    change or remove the destination; use get_webhook to inspect it first.
    """
    return whatsapp.test_webhook()


@mcp.tool(annotations=_reads("Bridge status", open_world=True))
@tool_errors
def bridge_status(detail: bool = False) -> dict[str, Any]:
    """Health of the WhatsApp bridge: is it reachable, paired and connected.

    Call this first when a tool returns nothing you expected or reports
    bridge_unavailable. The default answer is small: ok=true when the bridge is
    paired and connected; otherwise ok=false with a short reason (unreachable,
    not paired, pairing in progress, restricted, disconnected), pairing_state
    during a pairing step, restriction {kind, expires_at?} when WhatsApp banned,
    locked or outdated the account, and transcription_configured: with false,
    every transcribe_audio call fails here.

    webhook reports configured, enabled, consecutive_failures and reason for
    the runtime receiver; unavailable status is explicit. It never changes ok.
    detail=true adds url (already masked by the bridge), last_success,
    failing_since, last_failure_at, last_failure_status, queued and dropped,
    plus events, forwarding filters (including forward_status) and
    authorization_set (boolean) and allowed_chats (mode and entry count only), only
    when get_webhook is permitted and available.
    Full paths, query strings and webhook credentials stay private.

    Pass detail=true only when you need deployment internals: before planning
    transcription work (whisper: {configured, backend, reachable, model,
    on_ingest}: whether the backend answers, not just whether it is set), to
    size the cache (uptime_seconds, store_bytes, media_bytes, media_files), to read
    send_usage (UTC counts and effective send limits), the build (version, commit,
    go, whatsmeow, fts5), the account's own phone/LID (owner), or, with
    WHATSAPP_PUBLIC_URL set, endpoint_cert_expires_at / endpoint_cert_days_left (a
    low or negative days_left is why other clients cannot connect). A deployment
    may refuse detail: the answer then stays minimal with
    detail="unavailable on this deployment"; do not ask the user to change it.
    Read-only; never fails, so it is safe to call before anything else.

    Args:
        detail: True for the full deployment payload (default False)
    """
    if detail and _status_detail_allowed():
        return whatsapp_bridge_status()
    out = _minimal_status(whatsapp_bridge_status(minimal=True))
    if detail:
        out["detail"] = "unavailable on this deployment"
    return out


@mcp.tool(annotations=_reads("List disabled tools", open_world=False))
@tool_errors
def list_disabled_tools() -> dict[str, Any]:
    """Tools this server has but does not offer you, and why.

    Call this when a tool another description names is missing from your tool
    list, and before telling the user this server cannot do something. A tool
    listed here exists and is not offered to this session: whoever runs the
    server switched it off, or this session's token lacks the scope for it.
    Neither is a fault, and calling it anyway is refused.

    Returns {"disabled": [{"name", "reason"}], "count"}. reason is deny (the
    tool is named in a deny-list), allow (an allow-list is set and leaves it
    out), read_only (the server may read WhatsApp but not act on it) or
    oauth_scope (this session's token lacks the scope for it). hint, present
    when the operator wrote one, is their note on how a tool gets enabled, a
    text or a URL: pass it on to the user, you cannot enable a tool yourself. An
    empty list means nothing is hidden. Read-only; nothing listed here becomes
    callable.
    """
    disabled = disabled_tools(registered_tool_names(mcp), enforced=mcp.runtime_tool_policy)
    out: dict[str, Any] = {"disabled": disabled, "count": len(disabled)}
    hint = disabled_tools_hint()
    if disabled and hint:
        out["hint"] = hint
    return out


@mcp.tool(annotations=_reads("Archive coverage", open_world=False))
@tool_errors
@untrusted_content
def coverage(
    gap_hours: float = 24.0,
    max_gaps: int = 20,
    after: str | None = None,
    before: str | None = None,
    chat_jid: str | list[str] | None = None,
    by_chat: bool = False,
    cursor: str | None = None,
    limit: int = 50,
) -> dict[str, Any]:
    """What the local archive actually contains, and the periods it is missing.

    Call this before concluding "this chat has been quiet" or "nothing happened
    that week". The archive only holds what the phone pushed at pair time plus
    what arrived since, so it can start late, skip a period the bridge was down,
    and hold chats with metadata but no messages at all. Those holes are
    invisible in list_messages, which simply returns nothing.

    undecryptable reports retained unreadable deliveries: messages, by_reason,
    first_time / last_time (original send times), requested and by_chat.
    The aggregate by_chat map keeps the 50 largest counts (ties by JID), with
    truncated for overflow, like removed; paginated by_chat=True responses omit
    that map and its truncated flag while retaining each item's count.
    Recovered entries and keys stored under any known alias are excluded;
    phone/LID and ninth-digit copies count once per conversation and message ID.
    Each gap and each by_chat item has an undecryptable count. A gap with such
    deliveries is not silence: the phone may still have them, but request_history
    is not guaranteed to recover them. A later readable copy is stored at its
    original time. Counts cover retained evidence only (90 days / at most 10,000),
    and are zero on an older bridge without the table. All scope and chat policy
    rules apply; a conversation with only evidence appears in the by_chat queue.

    removed reports messages, first_removed_at, last_removed_at and by_path for
    local removals with no live row; each by_chat item has a removed count.
    Counts deduplicate message IDs within a canonical conversation across aliases;
    erasure paths win over local_delete. Unknown future paths remain counts in
    by_path only, without a recovery claim or a chat breakdown. Accepted chat deletion supersedes older
    local-only removals through the anchor, and delete-for-me supersedes its IDs.
    removed.first_message_time / last_message_time give the original message-time
    range across all known removal paths (unknown times ignored), separate from when deletion ran.
    removed.by_chat maps conversation JIDs to {"messages": n, "by_path": {path: count}},
    covering all known paths with zero paths omitted, including emptied chats.
    It combines phone/LID/ninth-digit aliases, largest first, capped at 50
    conversations; removed.truncated marks more chats. The chat allow-list applies.
    A gap may have been emptied locally: compare it with
    removed.first_message_time..last_message_time, or re-run coverage scoped
    to the gap. Only local_delete removals may return through request_history;
    chat_delete and delete_for_me mirror deletion already accepted by WhatsApp,
    so the phone no longer has those messages. Erasure paths and their orphan
    rows expose conversation identities and message times, never content, sender or media.

    Returns first_message_time and last_message_time (the archive's real
    boundaries), total_messages, chats_total / chats_with_messages /
    chats_without_messages, messages_by_month ({"2026-06": 1234}) to see where
    coverage thins out, gaps (periods longer than gap_hours with no message in
    *any* chat in scope, biggest first, as {"from", "to", "hours"}) and scope,
    the window and chat filter that produced them. A gap means the archive
    currently holds no rows then; it does not prove your contacts were silent.

    audio is the voice-note side of the same scope: {messages, cached,
    transcribed, errors, unavailable, refused, backlog, backlog_cached, cached_examined} —
    received and sent voice notes stored (sent audio counts from the bound recorded
    when the ingest worker first runs with TRANSCRIBE_ON_INGEST_INCLUDE_SENT on, including
    late phone delivery from up to a day before that start, and not at
    all when it is false. A process without the worker reads the stored instant per call;
    without one it counts inbound audio only. The status feed "status@broadcast" is not
    counted: no batch walks it), how many have their bytes cached, how many
    already have a transcript, a recorded failure (errors) or bytes no download
    brought here (unavailable: the sender's phone no longer has them, or the row
    was stored without the fields a download needs), or an unsafe row identity
    (refused: per message, leaving other copies of its hash fetchable), and
    backlog = the rest, what transcribe_audio or TRANSCRIBE_ON_INGEST would
    still work through. Ask
    it before starting a batch: backlog - backlog_cached is how many of those
    would have to be downloaded first. cached_examined equals messages unless an
    archive-wide call hit the scan ceiling, in which case the two cached counts
    are floors over the newest voice notes.
    S3 cache counts use scoped, bounded authenticated bridge queries; local
    archive totals and gap scans still read messages.db directly.

    after/before/chat_jid narrow every number, the gap scan included: scope the
    question to the period you care about instead of reading past sync artefacts
    out of a whole-archive answer. Under a window those numbers describe the
    window and nothing else — first_message_time is then the first message after
    the bound, not the moment the archive begins, and chats_without_messages
    means "nothing in this period" rather than "never synced". The returned hint
    says which of the two readings applies. The bounds also act as gap edges, so
    an empty stretch between `after` and the first stored message shows up, and
    a window falling entirely inside an outage comes back as one gap covering
    it rather than as no gaps at all.

    by_chat=True answers a different question — *which* chats to backfill. It
    returns {"items", "next_cursor", "has_more"} where each item is
    {chat_jid, name, first_message_time, last_message_time, messages,
    stub_only}, ordered as a work queue: chats with nothing stored, then
    stub_only ones (their whole stored history is a single row, usually the
    pair-time history-sync stub), then the chats whose history starts latest.
    That order and stub_only always describe each chat's whole history, even
    with after/before set — a window scopes the counts and boundaries, but it
    cannot tell a quiet week from a chat that never synced. Feed the JIDs to
    request_history, which needs one stored message to anchor on — so a chat
    with messages: 0 cannot be backfilled until something arrives there.

    Read-only, computed from messages.db, so it works while the bridge is down.
    With WHATSAPP_ALLOWED_CHATS set, every number covers the allowed chats only
    (allow_list_applied says so).

    Args:
        gap_hours: Report periods with no message longer than this (default 24)
        max_gaps: Largest N gaps to return (default 20, capped at 500)
        after: Only count messages after this ISO-8601 moment
        before: Only count messages before this ISO-8601 moment
        chat_jid: One chat JID, or a list of them, to report on instead of every chat
        by_chat: Return the paginated per-chat queue instead of the aggregates
        cursor: next_cursor from the previous by_chat page
        limit: Chats per by_chat page (default 50, max 200)
    """
    return whatsapp_coverage(
        gap_hours=gap_hours,
        max_gaps=max_gaps,
        after=after,
        before=before,
        chat_jid=chat_jid,
        by_chat=by_chat,
        cursor=cursor,
        limit=limit,
    )


@mcp.tool(annotations=_writes("Request older history", destructive=False, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def request_history(chat_jid: str, count: int = 50, before_message_id: str | None = None) -> dict[str, Any]:
    """Ask the phone to send older messages for one chat, to fill a gap in the archive.

    The archive only holds what the phone pushed at pair time plus everything
    that arrived since, so a chat can start abruptly or miss a period. This asks
    WhatsApp for messages *older* than the oldest one already stored for that
    chat; call it again to page further back, since the anchor moves back as
    older messages land.

    To repair a media row stored without direct_path, pass that message's id as
    before_message_id: request_history(chat_jid, before_message_id=<id>), then
    retry download_media after the replay arrives. The bridge anchors on the first
    non-pointer message with a strictly later timestamp, or one second after the
    target when none exists, so the target itself is requested. Reactions and poll
    votes cannot be anchors. Both repair and plain requests can read an anchor
    under either locally mapped phone/LID spelling. Each outgoing request must
    use a spelling allowed by WHATSAPP_ALLOWED_CHATS: the stored spelling first
    when allowed, otherwise the typed spelling, then the twin only if also allowed.
    Without an allow-list, both known spellings are used, at most two peer messages
    per call; groups send one. The response reports how many requests were sent
    and their phone/LID kinds. A failed second send keeps the first one's success.
    The phone may
    still send nothing or omit the direct path; a successful request proves only
    that it was sent.

    The result is asynchronous. A successful call means "the request was sent",
    not "the messages are here": they arrive later (usually seconds, sometimes
    not at all) through history sync, and the phone decides how much it actually
    returns — count is a request, not a guarantee. Messages the phone itself has
    deleted are gone for good. To verify, note
    list_messages(chat_jid=..., sort_by="oldest", limit=1) before the call and
    compare that first message's timestamp a few seconds after: older means the
    backfill landed, unchanged means the phone sent nothing.

    Errors: not_found means the chat has no stored message to anchor on (send or
    receive one message there first); bridge_unavailable means the bridge is not
    connected to WhatsApp right now.
    invalid_argument means before_message_id is empty, unknown or in another chat.

    Args:
        chat_jid: Chat to backfill (...@s.whatsapp.net, ...@lid or ...@g.us)
        count: Messages to request, 1-500 (default 50; higher values are capped at 500)
        before_message_id: Stored message id in this chat to include in a repair replay (optional)

    Returns:
        {"success": true, "chat_jid", "requested_count", "message", "note"}
    """
    return whatsapp_request_history(chat_jid, count, before_message_id)


@mcp.tool(annotations=_reads("Search contacts", open_world=False))
@tool_errors
@untrusted_content
def search_contacts(query: str) -> list[dict[str, Any]]:
    """Search WhatsApp contacts by name, push name or phone number.

    Each hit carries jid, name, push_name, phone_number, lid and `matched`. The
    two identifier namespaces stay apart: a contact WhatsApp only knows
    anonymously has phone_number null and its LID in `lid`.

    `name` is what this account knows them by, `push_name` the name they gave
    themselves, so someone saved as "Z Dave" is found by searching "Carol".
    `matched` names the field the query hit: "name" (the chat name this account
    stored), "full_name", "push_name", "first_name" or "business_name" (the
    phone-book fields behind `name`), "jid", or "phone_number" when the digits
    are those of a contact WhatsApp keeps under a LID. The three that are not returned
    as keys are still reported by name, so "found by their business name" is
    not mistaken for "found by the name you saved". It is null when nothing in
    those fields contains the query literally — a wildcard search that only the
    JID pattern matched. A push name is a cached snapshot with no date
    attached: present it as "recorded as", never as "is".

    A phone number of seven digits or more may be typed any way
    ("+55 (88) 97777-6666"): the `+`, spaces, dashes, dots and parentheses are
    ignored. A full Brazilian mobile
    (55 + area code + number) is found with or without the ninth digit after
    the area code, whichever of the two WhatsApp registered; `matched` is
    "jid" and the hit's `jid` identifies the contact in the archive. Sends resolve
    the registered number themselves. National Brazilian mobile queries also try the whole alternate
    phone JID; other lookup tools retain the country-code requirement. When
    both phone spellings have allowed archive rows, the hit carries one
    canonical phone jid and all merged `aliases`.

    Args:
        query: Search term to match against contact names or phone numbers
    """
    contacts = whatsapp_search_contacts(query)
    return contacts


@mcp.tool(annotations=_reads("Get contact", open_world=False))
@tool_errors
@untrusted_content
def get_contact(identifier: str) -> dict[str, Any]:
    """Look up a WhatsApp contact by phone number, LID, or full JID.

    Detects which namespace the identifier belongs to. A bare number is
    ambiguous — phone numbers and LIDs overlap in length — so the archive
    answers first (every message the bridge stores records its sender's
    namespace), then whatsmeow's LID map; an identifier too long to be a phone
    number (over 15 digits) is a LID on sight, and one of 14 or 15 digits that
    no chat, message or contact has ever carried is reported as a LID too.
    `phone_number` therefore never holds a LID: for one it is the mapped
    number, or null when the map has never seen that LID.
    (An identifier that is neither a number nor a LID — a name, another
    server's JID — is echoed back in `phone_number` as it always was.) A LID
    nobody can name returns `name: null` rather than its own digits: nobody
    knows who it is.

    `name` is what this account knows them by; `push_name` is the name the
    contact gave themselves, a cached snapshot with no date attached — present
    it as "recorded as", never as "is".

    A Brazilian mobile is found with or without the ninth digit after the area
    code: `jid` and `phone_number` report the spelling the archive holds, and
    `identifier` echoes what was asked.

    Args:
        identifier: Phone number, LID, or full JID. Examples:
                    - "12025551234" (phone number)
                    - "10000000000005" (LID - numeric)
                    - "12025551234@s.whatsapp.net" (phone JID)
                    - "100000000000004@lid" (LID JID)

    Returns:
        Dictionary with jid, phone_number, lid, name, push_name, display_name,
        is_lid and resolved status
    """
    identifier = (identifier or "").strip()
    if not identifier:
        raise ValueError("identifier must be non-empty")
    if identifier == STATUS_BROADCAST_JID:
        # Its user part is the word "status", which this function would report
        # as a phone number an agent could then try to message (issue #379).
        raise ToolError(
            "invalid_argument",
            f"{STATUS_BROADCAST_JID} is the status feed, not a contact; "
            f"read it with list_messages(chat_jid='{STATUS_BROADCAST_JID}')",
        )

    # Detect identifier type and normalize to JID.
    bare_numeric_digits: str | None = None
    if "@" in identifier:
        # Already a JID - use as-is
        jid = identifier
    else:
        digits = "".join(c for c in identifier if c.isdigit())
        if digits:
            # Bare numbers are ambiguous. The archive answers first — the
            # bridge records the namespace of every sender it stores (#375) —
            # and the LID map plus the E.164 length limit decide for the rest
            # (#281). Only a guessed phone spelling is worth retrying as a LID
            # below — flipping one the map called a LID would undo the
            # classification.
            guessed_phone = sender_identity(digits, stored_sender_namespace(digits)).lid is None
            jid = f"{digits}@s.whatsapp.net" if guessed_phone else f"{digits}@lid"
            if identifier.isdigit() and guessed_phone:
                bare_numeric_digits = digits
        else:
            # Non-numeric and not a JID; try as-is.
            jid = identifier

    display_name: str | None = None
    resolved = False

    # Prefer chats table lookup via get_chat (works for both phone and LID
    # contacts); a bare number with no chat under the guessed spelling is tried
    # under the other one.
    candidates = [jid]
    if bare_numeric_digits:
        candidates.append(f"{bare_numeric_digits}@lid")

    # A Brazilian mobile has a second spelling, with or without the ninth
    # digit (issue #475), and the store holds the one WhatsApp registered:
    # get_chat finds the chat under either, and a contact with no chat of its
    # own is still known to the phone book under one of them.
    other_spelling = whatsapp_other_phone_spelling(jid)

    # A bare number is tried under two spellings, and the allow-list may name
    # one of them only. A refusal for a spelling the identifier does not turn
    # out to be must not fail the call (issue #466): the list is asked once,
    # below, about what the identifier resolves to.
    chat = None
    refusals: dict[str, ToolError] = {}
    pending = list(candidates)
    followed_lid_map = False
    while pending:
        candidate_jid = pending.pop(0)
        try:
            found = whatsapp_get_chat(candidate_jid, include_last_message=False)
        except ToolError as exc:
            if exc.code != "denied":
                raise
            refusals[candidate_jid] = exc
            found = None
        if found:
            chat = found
            jid = candidate_jid
            if other_spelling and chat["jid"] == other_spelling:
                jid = other_spelling
            break
        if not pending and not followed_lid_map:
            # Last resort: the chat may be stored under the LID the map pairs
            # the number with, and nowhere else (issue #465), where
            # get_direct_chat_by_contact looks too.
            followed_lid_map = True
            pending = [lid_jid for lid_jid in whatsapp_lid_jids_of_contact(jid) if lid_jid not in candidates]
            candidates += pending

    if (
        chat is None
        and bare_numeric_digits
        and candidates[0] not in refusals
        and unknown_lid_digits(bare_numeric_digits)
    ):
        # Nothing here has ever seen this number: no chat under either
        # spelling, no message row, no phone-book entry, and the LID map said
        # nothing above. At 14-15 digits that is a LID whose mapping we never
        # learned, not a phone number nobody has written to (#375). "No chat"
        # is only known when the phone spelling was not refused above.
        jid = f"{bare_numeric_digits}@lid"

    if chat is None:
        # The classification above did not look at the allow-list. The list
        # has to admit the JID it produced, or name another reading exactly
        # (`listed_reading`, the rule get_direct_chat_by_contact applies).
        answer = whatsapp_listed_reading(jid, candidates)
        if answer is None:
            # get_chat refused `jid` above: that refusal is the answer.
            raise refusals.get(jid) or ToolError("denied", f"Chat {jid!r} is not in {CHAT_POLICY.origin}")
        jid = whatsapp_phone_book_spelling(answer)

    jid_user = jid.split("@", 1)[0]
    identity = sender_identity(jid)
    is_lid = identity.lid is not None

    if chat and chat.get("name"):
        display_name = chat["name"]
        resolved = display_name not in (jid, jid_user)
    else:
        # Fallback: best-effort sender-name resolution (may use fuzzy LIKE lookup).
        display_name = whatsapp_get_sender_name(jid)
        resolved = display_name not in (jid, jid_user, identifier)

    # Echoing the identifier back as a name invents a contact called
    # "100000000000003"; a LID nobody can name has none, unless the map gave us
    # the number behind it (what a phone identifier falls back to as well).
    # `display_name` still says who this is, the way message rows do.
    fallback_name = identity.phone if is_lid else jid_user
    fallback_display = fallback_name or f"{identity.lid}@lid"
    contact = {
        "identifier": identifier,
        "jid": jid,
        "phone_number": identity.phone,
        "lid": identity.lid,
        "name": display_name if resolved else fallback_name,
        "push_name": whatsapp_contact_profile(jid).push_name,
        "display_name": display_name if resolved else fallback_display,
        "is_lid": is_lid,
        "resolved": resolved,
    }
    attach_notes([contact], "contact", lambda row: row["jid"])
    return contact


MAX_CONTEXT_EACH_SIDE = 50
MAX_RESULT_ROWS = 2000


def _cap_context(limit: int, include_context: bool, before: int, after: int) -> tuple[int, int]:
    """Bound the context windows so limit * (1 + before + after) stays under MAX_RESULT_ROWS.

    Uncapped windows multiplied the result set: limit=500 with context_before=200
    meant ~200k rows through one tool call. Each side is capped at
    MAX_CONTEXT_EACH_SIDE, then both are shrunk proportionally to fit the row budget.
    """
    if not include_context:
        return 0, 0
    before = max(0, min(int(before), MAX_CONTEXT_EACH_SIDE))
    after = max(0, min(int(after), MAX_CONTEXT_EACH_SIDE))
    if limit <= 0:
        return before, after
    budget = max(0, MAX_RESULT_ROWS // limit - 1)  # context rows allowed per hit
    total = before + after
    if total > budget:
        logging.getLogger("whatsapp_mcp").warning(
            "list_messages: shrinking context windows (%d+%d) to fit %d rows at limit=%d",
            before,
            after,
            MAX_RESULT_ROWS,
            limit,
        )
        before, after = (before * budget) // total, (after * budget) // total
    return before, after


def _reject_count_only_extras(fields: list[str] | None = None, cursor: str | None = None, page: int = 0) -> None:
    """count_only answers "how many", so a projection or a page position is a mistake.

    Row-shaping knobs (omit_nulls, max_content_chars, limit) are simply ignored:
    they describe rows that are not returned.
    """
    conflicts = [
        name
        for name, given in (("fields", fields is not None), ("cursor", bool(cursor)), ("page", bool(page)))
        if given
    ]
    if conflicts:
        raise ToolError(
            "invalid_argument",
            f"count_only returns {{'count': N}} for the whole filter, not rows: drop {', '.join(conflicts)}",
        )


def _optional_chats(value: str | list[str]) -> str | list[str] | None:
    """A chat filter defaulting to "" as the filter builder wants it.

    Only the blank string means "no filter": an empty *list* is passed on so it
    is refused there, instead of quietly widening the read to every chat.
    """
    return None if isinstance(value, str) and not value.strip() else value


def _shape_chats(
    rows: list[dict[str, Any]],
    fields: list[str] | None,
    omit_nulls: bool,
    max_content_chars: int | None = None,
    known: Sequence[str] = CHAT_FIELDS,
) -> list[dict[str, Any]]:
    """shape_rows for chat rows: chat field names, and `last_message` is the long text."""
    return shape_rows(rows, fields, omit_nulls, max_content_chars, known=known, content_key="last_message")


@mcp.tool(annotations=_reads("List messages", open_world=False))
@tool_errors
@untrusted_content
def list_messages(
    after: str | None = None,
    before: str | None = None,
    sender_jid: str | None = None,
    chat_jid: str | list[str] | None = None,
    exclude_chat_jid: str | list[str] | None = None,
    query: str | None = None,
    limit: int = 50,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1,
    sort_by: str = "newest",
    include_deleted: bool = True,
    unread_only: bool = False,
    cursor: str | None = None,
    from_me: bool | None = None,
    has_media: bool | None = None,
    media_type: str | None = None,
    exclude_groups: bool = False,
    include_transcripts: bool = False,
    fields: list[str] | None = None,
    omit_nulls: bool = False,
    max_content_chars: int | None = None,
    count_only: bool = False,
    mentions_me: bool = False,
    starred_only: bool = False,
) -> dict[str, Any]:
    """Get WhatsApp messages matching specified criteria with optional context.

    Use coverage to diagnose rows removed from the local archive and deliveries
    this device could not decrypt; unreadable deliveries are not message rows.

    Returns {"items": [...], "next_cursor": str|null, "has_more": bool}. To page,
    pass next_cursor back as `cursor` (same filters and sort_by); stop when
    has_more is false. `page` still works but cursors are cheaper and stable
    while new messages arrive.

    Bulk reads are expensive: a full 500-message page is ~270 KB, most of it
    null keys and four spellings of the same sender. Before pulling one, size it
    with count_only=True, then shape it: omit_nulls=True alone cuts a text page
    by ~43%, and fields=["timestamp","sender_phone","content"] by 76%.
    Reach for those whenever you are reading to analyse rather than to display.

    Each message includes sender_display showing "Name (phone)" for easy identification.
    mentions_me is true when this account was @-mentioned, by its phone JID or
    its LID. mentions_owner is true when the mention is one of the extra
    identities in WHATSAPP_OWNER_JIDS. mentioned_jids, when the message names
    someone, gives each mention as jid, phone, lid, name and is_me.
    mentioned_names is the same list of display names (saved contact, then
    push name, then verified name), with null where that person has none.
    sender_name uses that same order when the row does not already carry a
    real name; sender_name_unknown is true when it still has none.
    content stays as stored; content_display shows a saved name, or the
    phone in place of an @LID, when one is known.
    is_context=true marks a row returned as a neighbour of a hit, not as a hit
    of this page. Neighbours are not checked against the hit filters or counted
    in limit; they may match and return as hits on another page. The marker
    survives fields projections. Hits omit the key unless fields explicitly
    selects is_context, which reports false (omit_nulls may drop that false).
    include_context=False returns hits only in sort_by order. Context windows
    use conversation reading order.
    Search hits requiring pre-edit text carry matched_original=true, retained
    with fields projections. Current text, filenames or transcripts alone do
    not satisfy that hit's query; neighbours not selected as hits of this page
    have no such flag.
    Edited messages carry edited_at (UTC) and original_content (the text before
    the first edit); null original_content means the original is unknown or the
    message is unedited, including messages first edited before this upgrade.
    Media messages carry media_type and filename (the sender's original document name,
    or the bridge's generated name for images/audio/video); pass id + chat_jid to
    download_media to fetch the file.

    Media messages also carry sha256 and notes: what you previously recorded about
    that exact file ({} when nothing was). Notes are the archive's memory of media —
    an image, PDF or voice note you open with an empty notes field is expected to be
    annotated once you have interpreted it, with annotate_media(sha256, "summary", ...),
    so the next read of the same file is free instead of a re-interpretation. A voice
    note transcribed earlier carries its text in notes.transcript;
    include_transcripts=True lifts it onto the row as `transcript`.

    Rows expose forwarded, frequently_forwarded (score >= 5) and nullable forwarding_score.
    A forwarded message relays content; do not attribute those words to its sender.
    Each row also carries starred (true when starred on the phone or via star_message;
    omit_nulls drops starred=false).

    Args:
        after: ISO-8601 lower bound, read as UTC when it carries no offset
               (e.g., "2026-01-01" or "2026-01-01T09:00:00")
        before: ISO-8601 upper bound, same convention (e.g., "2026-01-09T18:00:00")
        sender_jid: Only messages from this sender: phone number with country code
               ("12025551234") or JID ("12025551234@s.whatsapp.net"). A Brazilian
               mobile matches with or without the ninth digit
        chat_jid: One chat, or a list of them: "12025551234@s.whatsapp.net", a group
               JID, or ["a@s.whatsapp.net", "120363...@g.us"] to read a hand-picked
               set in one call. Phone and @lid spellings of the same conversation
               both match, and so do the two spellings of a Brazilian mobile (with
               or without the ninth digit). Several JIDs joined into one string is
               an error, not an empty page.
        exclude_chat_jid: Same shape, dropped from the result — the way to read
               everything except a few noisy chats
        query: Search current and pre-edit message content, stored transcripts and original document
               filenames (excluding generated names). With FTS this is accent-insensitive and
               word-based (e.g. "orcamento" finds "orçamento", "ana" does not match
               "semana"); supports AND / OR / NOT, -term, "exact phrase" and prefix*
               (e.g. 'boleto OR fatura', '"nota fiscal"', 'orcament*').
               Exclusions consult current text and filenames, never saved pre-edit text;
               saved originals carry lower relevance weight. Voice notes
               whose transcript was already stored (transcribe_audio, or the
               TRANSCRIBE_ON_INGEST worker) match on what was said in them, with
               the same operators, and are ranked next to the written hits. Without FTS or
               for scripts without word spacing, both text fields and document filenames use
               the same LOWER/instr substring rule: ASCII case folding, otherwise
               exact Unicode characters and no accent folding. An older index keeps FTS
               on current text/filenames and uses substring matching for saved originals
        limit: Max hits to return, excluding context rows (default 50, max 500)
        page: Page number for pagination (default 0); ignored when cursor is set
        include_context: Include neighbours of this page's hits, marked is_context=true
               (default True). They are not checked against hit filters or counted
               in limit, and may return as hits on another page; False returns hits only
        context_before: Messages to include before each match (default 1, max 50)
        context_after: Messages to include after each match (default 1, max 50)
               The whole result is capped at 2000 rows: with large limits the
               context windows are shrunk to fit, so prefer include_context=False
               (or small windows) when paging through many matches.
        sort_by: "newest" (default, most recent first), "oldest" (chronological) or
                 "relevance" (best match for query first)
        include_deleted: Revoked ("deleted for everyone") messages are kept in this
                 archive with their original content and a deleted_at timestamp;
                 they are returned by default. Pass False to hide them.
                 deleted_on_phone_at marks an owner deletion on the phone; content
                 stays archived and include_deleted=False does not hide it.
        unread_only: Only messages not yet read on any of your devices (inbound and
                 newer than the chat's read marker). Combine with sort_by="oldest"
                 to process unread messages in order; with include_context=False
                 to get just the unread ones.
        cursor: next_cursor from the previous page
        from_me: True for what you sent ("what did I reply?"), False for inbound
                 only, None (default) for both. unread_only already implies
                 inbound; unread_only=True with from_me=True is an error, not an
                 empty page.
        has_media: True for messages carrying a file, False for messages without a file,
                 None (default) for both. Locations, reactions and poll votes have no file.
        media_type: Restrict to one kind of file: "image", "video", "audio",
                 "document" or "sticker" (implies has_media=True), or "location"
                 (no file, compatible with has_media=False). Location fields are
                 returned in a structured location object; old text remains untyped.
        exclude_groups: True keeps direct conversations only (@s.whatsapp.net / @lid),
                 dropping @g.us groups, @broadcast lists, @newsletter channels
                 and @bot chats
        include_transcripts: True copies the stored transcript of each voice note onto
                 the row as `transcript`. Read-only and free (it comes from the same
                 batched notes lookup): it never transcribes, so rows whose audio was
                 never passed to transcribe_audio simply have no transcript. Use
                 media_type="audio", include_transcripts=True to read a conversation
                 held by voice.
        fields: Keep only these keys on each row, e.g.
                 ["timestamp","sender_phone","content"]. An unknown name is an
                 error listing the valid ones. content_truncated is kept even
                 when unlisted, so shortened text is never passed off as whole.
        omit_nulls: Drop keys that carry nothing (null, false, empty text, empty
                 notes) instead of serialising them. Combines with fields.
        max_content_chars: Cut `content`, `original_content` and `content_display`
                 to this many characters, marking content_truncated,
                 original_content_truncated or content_display_truncated.
                 Use it to skim long messages; re-read the
                 chat without it (or with get_message_context) for the full text.
        mentions_me: Only messages that mentioned you (the WhatsApp @-mention,
                 matched on both spellings of your own account, not a text
                 search). This is how you find what a group actually addressed
                 to you: bridge_status(detail=true) → owner says who "you" is here. Needs a
                 paired bridge. Every returned row also carries mentions_me, filled
                 from that same local identity; a row stays readable when the
                 identity is unknown and then reports mentions_me false.
        starred_only: Only messages currently starred on the phone or via
                 star_message (default False). Combines with count_only, query,
                 chat_jid, pagination and all other filters. Older archives
                 without starred_messages return an empty page / count 0.
        count_only: Return {"count": N} for exactly these filters and no rows —
                 the cheap way to size a job before pulling it. Combining it with
                 fields, cursor or page is an error; limit and the row-shaping
                 arguments are ignored.
    """
    if count_only:
        _reject_count_only_extras(fields, cursor, page)
        return {
            "count": whatsapp_count_messages(
                after=after,
                before=before,
                sender_phone_number=sender_jid,
                chat_jid=chat_jid,
                exclude_chat_jid=exclude_chat_jid,
                query=query,
                include_deleted=include_deleted,
                unread_only=unread_only,
                from_me=from_me,
                has_media=has_media,
                media_type=media_type,
                exclude_groups=exclude_groups,
                mentions_me=mentions_me,
                starred_only=starred_only,
            )
        }
    # Validated here as well as in the page function: the context windows below
    # are sized from limit, so they need the clamped value.
    limit = page_size(limit, MESSAGES_MAX_LIMIT)
    context_before, context_after = _cap_context(limit, include_context, context_before, context_after)
    messages = whatsapp_list_messages(
        after=after,
        before=before,
        sender_phone_number=sender_jid,
        chat_jid=chat_jid,
        exclude_chat_jid=exclude_chat_jid,
        query=query,
        limit=limit,
        page=page,
        include_context=include_context,
        context_before=context_before,
        context_after=context_after,
        sort_by=sort_by,
        include_deleted=include_deleted,
        unread_only=unread_only,
        cursor=cursor,
        from_me=from_me,
        has_media=has_media,
        media_type=media_type,
        exclude_groups=exclude_groups,
        mentions_me=mentions_me,
        starred_only=starred_only,
    )
    result = messages.to_dict()
    if include_transcripts:
        # The notes of the page are already loaded; this only lifts one key out.
        for row in result["items"]:
            transcript = (row.get("notes") or {}).get(TRANSCRIPT_KEY)
            if transcript:
                row["transcript"] = transcript
    result["items"] = shape_rows(result["items"], fields, omit_nulls, max_content_chars, known=LIST_MESSAGES_FIELDS)
    return result


@mcp.tool(annotations=_reads("Message statistics", open_world=False))
@tool_errors
@untrusted_content
def message_stats(
    group_by: str = "chat",
    chat_jid: str | list[str] | None = None,
    exclude_chat_jid: str | list[str] | None = None,
    after: str | None = None,
    before: str | None = None,
    limit: int = 100,
    sender_jid: str | None = None,
    query: str | None = None,
    from_me: bool | None = None,
    has_media: bool | None = None,
    media_type: str | None = None,
    exclude_groups: bool = False,
    include_deleted: bool = True,
    unread_only: bool = False,
    mentions_me: bool = False,
) -> dict[str, Any]:
    """How many messages, grouped by chat, day, month or sender — without reading them.

    Size a job before doing it: "which chats are big", "when was this
    conversation active", "who talks most". One SQL GROUP BY instead of paging
    the archive through the conversation. With `query` it also answers "how
    often was this mentioned, and when": the same search list_messages runs,
    counted and bucketed instead of returned.

    Returns:
        {"group_by": ..., "buckets": [{key, label?, messages, from_me, inbound,
        media, first_timestamp, last_timestamp}, ...], "total": {buckets,
        messages, from_me, inbound, media, first_timestamp, last_timestamp},
        "truncated": bool}

        `buckets` is ordered by message count descending and capped at `limit`;
        `total` always covers every matching message, so it stays correct when
        `truncated` is true. `key` is the chat JID, the sender JID, "YYYY-MM-DD"
        or "YYYY-MM"; `label` carries the chat or contact name when known.

    Args:
        group_by: "chat" (default), "day", "month" or "sender". Day and month
                 buckets use the timestamp as stored (UTC). With "chat", a
                 contact WhatsApp keeps under both a phone JID and a "@lid" is
                 one bucket keyed by the phone spelling, summing the two rows;
                 "sender" counts identifiers as the messages carry them.
        chat_jid: Restrict to one conversation or a list of them (JIDs, or phone
                 numbers with country code)
        exclude_chat_jid: One conversation or a list of them to leave out
        after: ISO-8601 lower bound (UTC), e.g. "2026-01-01"
        before: ISO-8601 upper bound (UTC), e.g. "2026-02-01"
        limit: Max buckets returned (default 100, max 500)
        sender_jid: Only messages from this sender
        query: Count only messages matching this search, with the same syntax and
                 the same hits as list_messages (FTS operators, stored voice-note
                 transcripts included). group_by="month" then plots a topic over
                 time; group_by="chat" says where it is discussed.
        from_me: True for what you sent, False for inbound only, None for both
        has_media: True for messages carrying a file, False for messages without a file
        media_type: "image", "video", "audio", "document", "sticker" or "location" (no file)
        exclude_groups: True counts direct conversations only (@s.whatsapp.net / @lid),
                 dropping groups, broadcast lists, channels and bots
        include_deleted: False drops revoked messages from the counts (default True)
        unread_only: Only unread inbound messages (implies from_me=False)
        mentions_me: Only messages that mentioned you (the WhatsApp @-mention,
                 both spellings of your own account); group_by="chat" then says
                 which groups address you and how often. Needs a paired bridge.
    """
    return whatsapp_message_stats(
        group_by=group_by,
        chat_jid=chat_jid,
        exclude_chat_jid=exclude_chat_jid,
        after=after,
        before=before,
        limit=limit,
        sender_phone_number=sender_jid,
        query=query,
        from_me=from_me,
        has_media=has_media,
        media_type=media_type,
        exclude_groups=exclude_groups,
        include_deleted=include_deleted,
        unread_only=unread_only,
        mentions_me=mentions_me,
    )


@mcp.tool(annotations=_writes("Export messages to a file", destructive=True, idempotent=False, open_world=False))
@tool_errors
@untrusted_content
def export_messages(
    after: str | None = None,
    before: str | None = None,
    chat_jid: str | list[str] | None = None,
    exclude_chat_jid: str | list[str] | None = None,
    out_path: str | None = None,
    format: str = "ndjson",  # noqa: A002 - documented tool argument name
    fields: list[str] | None = None,
    sender_jid: str | None = None,
    from_me: bool | None = None,
    has_media: bool | None = None,
    media_type: str | None = None,
    exclude_groups: bool = False,
    include_deleted: bool = True,
) -> dict[str, Any]:
    """Write matching messages to a file on disk as NDJSON and return only a summary.

    For bulk work — contact mapping, backlog triage, statistics — where the rows
    belong in a script, not in this conversation. The archive is streamed
    straight from SQLite to the file, so a 100k-message export costs no context
    and flat memory. Nothing of the content comes back: use list_messages to
    read messages, message_stats to count them, and this to hand a corpus to
    something else.

    The file lands in the server's export directory (WHATSAPP_EXPORT_DIR,
    `<store>/exports` by default; `/app/store/exports` in the Docker image,
    inside the `whatsapp-store` volume). out_path is relative to that directory
    and anything resolving outside it is refused with `denied`, so the returned
    `path` is the only place to look for the file — read it with your own file
    tools, on the machine running the server.

    Returns:
        {"path": absolute file path, "count": messages written,
         "first_timestamp", "last_timestamp": bounds of what was written (null
         when nothing matched), "bytes": file size}

    Args:
        after: ISO-8601 lower bound (UTC), e.g. "2026-01-01"
        before: ISO-8601 upper bound (UTC), e.g. "2026-02-01"
        chat_jid: Restrict to one conversation or a list of them (JIDs, or phone
                 numbers with country code)
        exclude_chat_jid: One conversation or a list of them to leave out
        out_path: File name (or relative path) inside the export directory.
                 Default: messages-<chat>-<timestamp>.ndjson, or messages-all-...
                 for anything but a single chat. An existing file is overwritten
        format: Only "ndjson" today: one JSON object per line, UTF-8, oldest first
        fields: Subset of the message keys to write (id, timestamp, sender_jid,
                 sender_phone, sender_lid, sender_name, sender_push_name, sender_display,
                 content, is_from_me,
                 chat_jid, chat_name, media_type, filename, target_message_id,
                 reaction_to_message_id, poll_message_id, quoted_message_id,
                 forwarded, frequently_forwarded, forwarding_score,
                 deleted_at, deleted_on_phone_at, edited_at, original_content, view_once, bytes, sha256, notes).
                 Default: all of them; null original_content means unknown or unedited
        sender_jid: Only messages from this sender
        from_me: True for what you sent, False for inbound only, None for both
        has_media: True for messages carrying a file, False for messages without a file
        media_type: "image", "video", "audio", "document", "sticker" or "location" (no file)
        exclude_groups: True exports direct conversations only (@s.whatsapp.net / @lid),
                 dropping groups, broadcast lists, channels and bots
        include_deleted: False drops revoked messages (default True).
                 deleted_on_phone_at records an owner deletion on the phone;
                 content stays archived and this filter does not hide it.
    """
    return export_messages_to_disk(
        after=after,
        before=before,
        chat_jid=chat_jid,
        exclude_chat_jid=exclude_chat_jid,
        out_path=out_path,
        format=format,
        fields=fields,
        sender_phone_number=sender_jid,
        from_me=from_me,
        has_media=has_media,
        media_type=media_type,
        exclude_groups=exclude_groups,
        include_deleted=include_deleted,
    )


@mcp.tool(annotations=_reads("List unread chats", open_world=False))
@tool_errors
@untrusted_content
def list_unread(
    limit_chats: int = 20,
    limit_per_chat: int = 5,
    since: str | None = None,
    exclude_groups: bool = False,
    max_age_days: int | None = None,
    chat_jid: str | list[str] | None = None,
    exclude_chat_jid: str | list[str] | None = None,
    fields: list[str] | None = None,
    omit_nulls: bool = False,
    max_content_chars: int | None = None,
    count_only: bool = False,
    hide_handled: bool = False,
    exclude_muted: bool = True,
    include_snoozed: bool = False,
    only_mentions_me: bool = False,
) -> dict[str, Any]:
    """What is waiting for me: chats with unread inbound messages and their newest unread rows.

    One call instead of list_chats followed by list_messages(unread_only=True) per
    chat. A message is unread when it is inbound and newer than the chat's read
    marker (as read on any of your devices); chats never read count as entirely
    unread. Reactions, poll votes and deleted messages are not counted, and
    neither is the status feed ("status@broadcast"): a status post is a
    broadcast nobody is waiting on. Read it with
    list_messages(chat_jid="status@broadcast") when you want it.
    Each message uses the list_messages shape, including mentions_me,
    mentions_owner, mentioned_jids and mentioned_names. The chat row repeats
    mentions_me and mentions_owner when any returned message has them.

    Busy accounts are dominated by group chatter nobody reads: pass
    exclude_groups=True to see only direct conversations, and max_age_days to
    ignore a backlog older than a few days.

    The triage notes are honoured per chat: a muted or snoozed chat leaves the
    list whole, with every unread row it holds, and comes back whole. Chats you
    marked handled are *kept* by default, unlike in list_unanswered — mark_handled
    writes no read receipt, so those messages are still unread and this is the
    list you pick what to mark_messages_read from. hide_handled=True drops them.

    Args:
        limit_chats: Max chats to return, most recently active first (default 20, max 100)
        limit_per_chat: Newest unread messages to include per chat, oldest first (default 5, max 50)
        since: Only count messages after this ISO-8601 timestamp, UTC (e.g. "2026-09-04T08:00:00")
        exclude_groups: Keep direct conversations only ("...@s.whatsapp.net" / "...@lid"),
                      skipping groups, broadcast lists, channels and bots
        max_age_days: Only count messages from the last N days; the relative form of
                      since. Passing both since and max_age_days is an error.
        chat_jid: Restrict to one chat or a list of them — the daily digest over a
                      hand-picked set, instead of one call per chat
        exclude_chat_jid: One chat or a list of them to drop (known noise)
        fields: Keep only these keys on each message row; is_context is only
                available in list_messages. An unknown name is an error listing
                the valid ones
        omit_nulls: Drop message keys that carry nothing (null, false, empty text)
        max_content_chars: Cut content, original_content and content_display,
                setting content_truncated, original_content_truncated or
                content_display_truncated
        count_only: Return {"count": N, "chats_with_unread": N} over every matching
                chat — limit_chats/limit_per_chat and the shaping arguments do not
                apply, and no message row is read. Combining it with fields is an error.
        hide_handled: Skip chats whose `handled_at` note is at or after their newest
                unread message (default False — they are still unread)
        exclude_muted: Skip chats whose `mute` note says yes (default True)
        include_snoozed: Show chats whose `snooze_until` note is still in the future
                too (default False). A message that arrived after the snooze was set
                lifts it, here as in list_unanswered.
        only_mentions_me: Keep only unread messages that @-mention this account
                (phone JID or LID). The chat's mentions_me field is true when any
                returned message does. Needs a paired identity, the same way
                list_messages(mentions_me=True) does.

    Returns:
        {"chats": [{chat_jid, chat_name, is_group, unread_count, latest_unread,
        last_read_time, messages: [...]}], "total_unread": N, "chats_with_unread": N}.
        Use mark_messages_read(chat_jid, message_ids) once handled.

        A contact WhatsApp keeps under both a phone JID and a "@lid" is one row,
        reported under the phone spelling with `aliases` naming both: the two
        unread counts are summed, the messages of both are listed, and a read
        marker on either covers the pair.
    """
    if count_only:
        _reject_count_only_extras(fields)
    validate_fields(fields)
    unread = whatsapp_list_unread(
        limit_chats=limit_chats,
        limit_per_chat=limit_per_chat,
        since=since,
        exclude_groups=exclude_groups,
        max_age_days=max_age_days,
        count_only=count_only,
        chat_jid=chat_jid,
        exclude_chat_jid=exclude_chat_jid,
        hide_handled=hide_handled,
        exclude_muted=exclude_muted,
        include_snoozed=include_snoozed,
        only_mentions_me=only_mentions_me,
    )
    if not count_only:
        attach_notes(unread["chats"], "chat", lambda row: row["chat_jid"])
        for chat in unread["chats"]:
            chat["messages"] = shape_rows(chat["messages"], fields, omit_nulls, max_content_chars)
    return unread


@mcp.tool(annotations=_reads("List unanswered chats", open_world=False))
@tool_errors
@untrusted_content
def list_unanswered(
    since: str | None = None,
    limit: int = 20,
    exclude_groups: bool = False,
    min_age_hours: float = 0,
    include_last_message: bool = True,
    chat_jid: str | list[str] | None = None,
    exclude_chat_jid: str | list[str] | None = None,
    cursor: str | None = None,
    fields: list[str] | None = None,
    omit_nulls: bool = False,
    count_only: bool = False,
    hide_handled: bool = True,
    exclude_muted: bool = True,
    include_snoozed: bool = False,
    ignore_closing_messages: bool = False,
    include_group_mentions: bool = False,
    min_messages: int = 0,
    only_mentions_me: bool = False,
) -> dict[str, Any]:
    """Chats where the other side spoke last: conversations waiting for a reply from you.

    The complement of list_unread. list_unread goes by the read marker, so a chat
    opened on the phone and then forgotten disappears from it even though nobody
    answered; this tool goes by direction — the newest stored message in the chat is
    inbound — so that backlog is exactly what it returns. Use it for "who am I
    leaving hanging?", list_unread for "what have I not seen yet".

    Reactions, poll votes and revoked messages do not count as speaking: a thumbs-up
    from you does not hide a chat, and one from them does not create one. A chat with
    no stored messages never appears, and neither does the status feed
    ("status@broadcast") — a status post is a broadcast, not a question.

    Feed your decisions back or the same backlog comes round every run: mark_handled
    once a chat is dealt with (including by phone call or by somebody else), snooze(...)
    the ones to chase later, and annotate(..., "mute", "yes") the sources nobody is
    waiting on. Those three notes are honoured here by default — a chat is only ever
    hidden because you marked it, so a store with no triage notes is unaffected — and
    a *new* inbound message overrides handled_at and brings the chat straight back.

    A contact WhatsApp keeps under both a phone JID and a "@lid" waits in one row,
    reported under the phone spelling with `aliases` naming both: who spoke last is
    asked of the conversation, so a reply sent under either spelling answers it.

    Returns {"items": [...], "next_cursor": str|null, "has_more": bool}; pass
    next_cursor back as `cursor` for the following page.

    Args:
        since: Only chats whose last inbound message is newer than this ISO-8601
               timestamp (e.g. "2026-09-01T00:00:00")
        limit: Max chats to return, most recent first (default 20, max 200)
        exclude_groups: Keep direct conversations only ("...@s.whatsapp.net" / "...@lid"),
                       skipping groups, broadcast lists, channels and bots
        min_age_hours: Only chats waiting at least this long — use it to skip
                       conversations you are in the middle of (24 = "waiting more
                       than a day"). Default 0, no lower bound.
        include_last_message: Include last_message / last_sender (default True)
        chat_jid: Restrict to one chat or a list of them
        exclude_chat_jid: One chat or a list of them to drop
        cursor: next_cursor from the previous page
        fields: Keep only these keys on each chat row (chat names, not message
                names: jid, name, last_message, last_inbound_time, age_hours…);
                an unknown name is an error listing the valid ones
        omit_nulls: Drop chat keys that carry nothing (null, false, empty text).
                These rows carry `last_message`, not `content`, so there is no
                max_content_chars here — use include_last_message=False to drop it.
        count_only: Return {"count": N}, how many chats are waiting, for exactly
                these filters and no rows. Combining it with fields or cursor is
                an error; limit is ignored (it counts the direct-and-inbound rule
                only, without the group mentions below).
        hide_handled: Skip chats whose `handled_at` note is at or after their last
                inbound message (default True). False shows the whole backlog again.
        exclude_muted: Skip chats whose `mute` note says yes (default True)
        include_snoozed: Show chats whose `snooze_until` note is still in the
                future too (default False)
        ignore_closing_messages: Also skip chats whose last inbound message only
                closes the conversation — a sticker, or one of "ok", "obrigado",
                "obrigada", "valeu", "blz", "thanks", "👍", "🙏" (default False).
                WhatsApp writes a mention into the text, so "ok @you" is stored
                as "ok @158…"; your own two spellings are read past, nobody
                else's, so "ok @outro @you" still names somebody and stays.
                The same words are ignored when they are the mention that would
                have added a group through include_group_mentions; a group whose
                last word is somebody else's "ok" but which still holds an
                unanswered mention of you is added by that mention rather than
                dropped for the "ok".
        min_messages: Only chats where at least this many messages were spoken,
                in either direction (default 0, no bound). min_messages=2 drops
                the numbers that said one thing and were never a conversation — a
                delivery notice, a code, a broadcast. Reactions, poll votes and
                revoked rows do not count, so a 👍 on a one-line notice does not
                promote it. Applied before the page is cut, so count_only and the
                cursor agree with it.
        include_group_mentions: Answer the group question too. In a group "the
                last message is inbound" is always true and means nothing; what
                waits for you is a mention nobody answered. Each row then carries
                `mention` (true when this chat has one), `mention_message_id` and
                `mention_time`, and the groups whose mention is still unanswered
                are added even when the group kept talking afterwards and
                min_age_hours would have hidden them. exclude_groups wins over
                it, hide_handled / exclude_muted / include_snoozed and
                min_messages bound the added groups as well (a handled, muted or
                snoozed group does not come back through it), and count_only
                counts the ordinary rule alone. The `mention_*` pointer itself
                describes the conversation, not the triage state: a row a later
                message brought back can name a mention older than its
                handled_at. Needs a paired deployment: the account's own LID is
                what a mention is matched against (see bridge_status(detail=true) → owner).
        only_mentions_me: Keep only chats whose last inbound message @-mentions
                this account (phone JID or LID). Each row carries mentions_me and
                mentions_owner. mentions_owner is the extra identities in
                WHATSAPP_OWNER_JIDS, not the paired account. Needs a paired
                identity, the same way list_messages(mentions_me=True) does.

    Returns:
        Chat dictionaries in the list_chats shape (jid, name, push_name, name_source,
        is_group, last_message, last_sender, last_read_time, unread…) plus last_inbound_time
        (when they last spoke) and age_hours (how long they have been waiting).
        `unread` tells the two backlogs apart: false means you read it and never
        answered.
    """
    if count_only:
        _reject_count_only_extras(fields, cursor)
        return {
            "count": whatsapp_count_unanswered(
                since=since,
                exclude_groups=exclude_groups,
                min_age_hours=min_age_hours,
                chat_jid=chat_jid,
                exclude_chat_jid=exclude_chat_jid,
                hide_handled=hide_handled,
                exclude_muted=exclude_muted,
                include_snoozed=include_snoozed,
                ignore_closing_messages=ignore_closing_messages,
                min_messages=min_messages,
                only_mentions_me=only_mentions_me,
            )
        }
    result = whatsapp_list_unanswered(
        since=since,
        limit=limit,
        exclude_groups=exclude_groups,
        min_age_hours=min_age_hours,
        include_last_message=include_last_message,
        chat_jid=chat_jid,
        exclude_chat_jid=exclude_chat_jid,
        cursor=cursor,
        hide_handled=hide_handled,
        exclude_muted=exclude_muted,
        include_snoozed=include_snoozed,
        ignore_closing_messages=ignore_closing_messages,
        include_group_mentions=include_group_mentions,
        min_messages=min_messages,
        only_mentions_me=only_mentions_me,
    ).to_dict()
    attach_notes(result["items"], "chat", lambda row: row["jid"])
    known = UNANSWERED_MENTION_FIELDS if include_group_mentions else UNANSWERED_FIELDS
    result["items"] = _shape_chats(result["items"], fields, omit_nulls, known=known)
    return result


@mcp.tool(annotations=_reads("List chats", open_world=False))
@tool_errors
@untrusted_content
def list_chats(
    query: str | None = None,
    limit: int = 50,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active",
    cursor: str | None = None,
    fields: list[str] | None = None,
    omit_nulls: bool = False,
    max_content_chars: int | None = None,
    count_only: bool = False,
    archived: bool | None = None,
) -> dict[str, Any]:
    """Get WhatsApp chats matching specified criteria.

    Returns {"items": [...], "next_cursor": str|null, "has_more": bool}; pass
    next_cursor back as `cursor` to fetch the following page.

    This is the heaviest listing on a busy account: 200 chats with their last
    message run to tens of kilobytes, most of it text you already have. Shape it
    with fields / omit_nulls / max_content_chars, or ask for count_only first.

    Args:
        query: Search term to filter chats by name or JID. A phone number may be
               typed with its separators, a full Brazilian mobile finds the
               chat with or without the ninth digit, and a whole number finds
               the chat WhatsApp keeps under that contact's LID (as in
               search_contacts)
        limit: Max chats to return (default 50, max 200)
        page: Page number for pagination (default 0); ignored when cursor is set
        cursor: next_cursor from the previous page
        include_last_message: Include the last message in each chat (default True)
        sort_by: "last_active" (default, most recent first) or "name" (alphabetical)
        fields: Keep only these keys on each chat row (jid, name, last_message,
                last_message_time, unread, archived, muted, muted_until,
                marked_unread…); an unknown name is an error listing the valid ones
        omit_nulls: Drop chat keys that carry nothing (null, false, empty text)
        max_content_chars: Cut each `last_message` to N characters and set
                content_truncated=true on that row
        count_only: Return {"count": N}, how many chats match `query` and
                `archived`, and no rows. Combining it with fields, cursor or
                page is an error; limit is ignored.
        archived: Filter by phone archive state: None (default, all chats),
                False (non-archived chats only), or True (archived chats only).

    Returns:
        Chat dictionaries with jid, name, push_name, name_source, is_group,
        last_message_time, last_message, last_sender, last_is_from_me,
        last_read_time, has_messages, unread, archived, muted, muted_until and
        marked_unread. `name` falls back to your contacts
        when WhatsApp stored no name for the chat (or only the number);
        `name_source` says which: "chat" (stored with the conversation), "contacts"
        (from your phone book), "push" (the name the contact gave themselves,
        because the phone book had nothing), "jid" (nobody knows a name —
        identify the chat by its JID) or "system" (this server named it: the
        status feed "status@broadcast" lists as "Status updates" with
        `is_status: true`, since WhatsApp stores it under whoever posted last.
        It carries everyone's status posts and never waits for a reply, so
        list_unread and list_unanswered leave it out). `push_name` is that self-chosen name
        whatever `name` ended up being: a cached snapshot with no date attached, so
        present it as "recorded as", never as "is".
        The last_* fields describe the chat's newest stored message, which can be older
        than last_message_time (history sync stamps a chat with the conversation's own
        time, and older bridges moved that marker for events they did not store).
        `has_messages` is false only when the chat has no
        stored messages at all: last_is_from_me is then null and `unread` is false
        because there is no direction to judge, not because nothing is waiting.
        `last_read_time` is how far the chat has been read on any device (null if never
        reported); `unread` is true when the last message is inbound and newer than
        that marker, so chats already read on the phone are not reported as unread.
        `archived`, `muted`, `muted_until` (ISO-8601 UTC string when muted until a
        finite future time, null for indefinite or unmuted/expired) and
        `marked_unread` reflect phone chat state synced from WhatsApp app-state
        and history sync (all default false/null on older stores).
        One person is one row: when WhatsApp stored a direct chat under both a phone
        JID and that person's `@lid`, the two are merged and `aliases` carries both
        spellings, `jid` being the phone one. Stored Brazilian mobile phone
        spellings also merge, using the shorter phone JID, and may share that
        row with one mapped LID. Every merged spelling must be allowed.
        A locally resolved placeholder name is searchable through query.
        The other tools accept any merged spelling.
    """
    if count_only:
        _reject_count_only_extras(fields, cursor, page)
        return {"count": whatsapp_count_chats(query=query, archived=archived)}
    chats = whatsapp_list_chats(
        query=query,
        limit=limit,
        page=page,
        include_last_message=include_last_message,
        sort_by=sort_by,
        cursor=cursor,
        archived=archived,
    )
    result = chats.to_dict()
    attach_notes(result["items"], "chat", lambda row: row["jid"])
    result["items"] = _shape_chats(result["items"], fields, omit_nulls, max_content_chars)
    return result


@mcp.tool(annotations=_reads("Get chat", open_world=False))
@tool_errors
@untrusted_content
def get_chat(
    chat_jid: str,
    include_last_message: bool = True,
    fields: list[str] | None = None,
    omit_nulls: bool = False,
    max_content_chars: int | None = None,
) -> dict[str, Any]:
    """Get WhatsApp chat metadata by JID.

    Args:
        chat_jid: The JID of the chat to retrieve. A Brazilian mobile is found with
                  or without the ninth digit; the row's `jid` is the stored spelling
        include_last_message: Whether to include the last message (default True)
        fields: Keep only these keys on the row (same names as list_chats); an
                unknown name is an error listing the valid ones
        omit_nulls: Drop keys that carry nothing (null, false, empty text)
        max_content_chars: Cut `last_message` to N characters and set
                content_truncated=true

    Returns:
        Chat dictionary — same shape as list_chats, including last_read_time,
        unread, archived, muted, muted_until and marked_unread.
        Groups also have group_settings: announce, locked, join_approval_required,
        topic and each field's _updated_at event time (null until observed).
        Either spelling of a chat WhatsApp keeps under both a phone JID and a `@lid`
        returns the same merged row, reported under the phone JID with both in `aliases`.
    """
    chat = whatsapp_get_chat(chat_jid, include_last_message)
    if chat is None:
        raise ToolError("not_found", f"No chat {chat_jid} in the archive")
    attach_notes([chat], "chat", lambda row: row["jid"])
    return _shape_chats([chat], fields, omit_nulls, max_content_chars, known=(*CHAT_FIELDS, "group_settings"))[0]


@mcp.tool(annotations=_reads("Get direct chat by contact", open_world=False))
@tool_errors
@untrusted_content
def get_direct_chat_by_contact(contact_jid: str) -> dict[str, Any]:
    """Get WhatsApp chat metadata by sender phone number.

    The number is matched whole, never as a fragment. A `+`, spaces, dashes,
    dots and parentheses are ignored, and a Brazilian mobile is found with or
    without the ninth digit after the area code ("5588977776666" and
    "558877776666" are one contact): the chat's `jid` says which spelling
    WhatsApp registered. When both spellings have a chat, the one asked for is
    returned (under an allow-list, the one it admits). A chat stored only under
    the contact's LID is found by the phone number as well; its `jid` is then
    the `...@lid` one.

    Errors: `not_found` means the number is allowed and no chat with it is
    stored under a JID the allow-list names; `denied` means
    WHATSAPP_ALLOWED_CHATS does not name it, and says nothing about whether a
    chat exists.

    Args:
        contact_jid: The contact's phone number with country code ("12025551234")
                     or JID ("12025551234@s.whatsapp.net")
    """
    chat = whatsapp_get_direct_chat_by_contact(contact_jid)
    if chat is None:
        raise ToolError("not_found", f"No direct chat with {contact_jid} in the archive")
    return chat


@mcp.tool(annotations=_reads("Get contact's chats", open_world=False))
@tool_errors
@untrusted_content
def get_contact_chats(contact_jid: str, limit: int = 20, page: int = 0, cursor: str | None = None) -> dict[str, Any]:
    """Every WhatsApp chat the contact is attached to, groups they belong to but never post in included.

    Use it before answering someone, to see whether the conversation is also
    running in a group you share with them.

    Each item is a chat row plus `membership`: "spoke" (they have messages
    here), "member" (the cached group membership lists them, but they have
    never posted here), "both", or null for their own direct chat when they
    have never sent anything.

    Group rows also carry `is_admin` and `roster_seen_at`, when the bridge last
    fetched that group's full participant list. Both are null when the
    membership is only known from a join event or from a message: those say the
    person is in the group, not whether they administer it. Memberships come
    from a local cache rather than a live query — call list_group_members on a
    group to make its roster current right now.

    Chats they have spoken in come first, most recent message first; the
    membership-only groups follow, most recently confirmed membership first.

    Args:
        contact_jid: The contact's JID or phone number (a Brazilian mobile with or
                     without the ninth digit: both find the same chats)
        limit: Maximum number of chats to return (default 20, max 200)
        page: Page number for pagination (default 0)
        cursor: next_cursor from the previous page
    """
    chats = whatsapp_get_contact_chats(contact_jid, limit, page, cursor=cursor)
    return chats.to_dict()


@mcp.tool(annotations=_reads("Get last interaction", open_world=False))
@tool_errors
@untrusted_content
def get_last_interaction(contact_jid: str) -> dict[str, Any]:
    """Get most recent WhatsApp message involving the contact.

    deleted_on_phone_at records an owner deletion on the phone; content remains archived.

    Args:
        contact_jid: The contact's JID or phone number (a Brazilian mobile with or
                     without the ninth digit: both find the same message)

    Returns:
        Message dictionary with id, timestamp, sender, content, etc. or empty dict if not found.
    """
    message = whatsapp_get_last_interaction(contact_jid)
    if not message:
        raise ToolError("not_found", f"No messages exchanged with {contact_jid}")
    return message


@mcp.tool(annotations=_reads("Get message context", open_world=False))
@tool_errors
@untrusted_content
def get_message_context(
    chat_jid: str,
    message_id: str,
    before: int = 5,
    after: int = 5,
    fields: list[str] | None = None,
    omit_nulls: bool = False,
    max_content_chars: int | None = None,
) -> dict[str, Any]:
    """Get context around a specific WhatsApp message.

    deleted_on_phone_at records an owner deletion on the phone; content remains archived.

    Messages use the same shape as list_messages (including media_type, filename,
    sha256, edited_at, original_content, starred, forwarded, frequently_forwarded,
    forwarding_score, mentions_me, mentioned_jids, content_display and the notes
    recorded for media messages). The same compact-read
    arguments shape them. There is no count_only here: this tool returns one
    window, whose size you already gave as before/after.
    There is no is_context field: the anchor, before and after rows are already
    separate, so fields=["is_context"] is refused.

    Args:
        chat_jid: JID of the chat containing the message (message IDs are only
                  unique per chat; both come from list_messages rows)
        message_id: The ID of the message to get context for
        before: Number of messages to include before the target message (default 5)
        after: Number of messages to include after the target message (default 5)
        fields: Keep only these keys on each row; an unknown name is an error
                listing the valid ones
        omit_nulls: Drop keys that carry nothing (null, false, empty text, empty notes)
        max_content_chars: Cut content, original_content and content_display,
                setting content_truncated, original_content_truncated or
                content_display_truncated
    """
    validate_fields(fields)
    context = whatsapp_get_message_context(message_id, before, after, chat_jid or None)
    # One notes lookup and one sender lookup for the whole window.
    window = [context.message, *context.before, *context.after]
    notes = fetch_media_notes(window)
    identities = fetch_sender_identities(window)
    mentions = mention_directory_for(window)
    prefetch_sender_names(window)

    # One conversion and one message-notes query for the whole window; the three
    # slices are cut afterwards.
    window = [context.message, *context.before, *context.after]
    rows = [msg_to_dict(m, notes=notes, identities=identities, mention_users=mentions) for m in window]
    attach_message_notes(rows)
    shaped = shape_rows(rows, fields, omit_nulls, max_content_chars)
    before_end = 1 + len(context.before)
    return {
        "message": shaped[0],
        "before": shaped[1:before_end],
        "after": shaped[before_end:],
    }


@mcp.tool(annotations=_writes("Send message", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def send_message(
    chat_jid: str,
    message: str,
    quoted_message_id: str = "",
    quoted_sender_jid: str = "",
    quoted_content: str = "",
    mentions: list[str] | None = None,
    dry_run: bool = False,
) -> dict[str, Any]:
    """Send a WhatsApp message to a person or group. For group chats use the JID.

    Use dry_run=true when the user has not approved this exact text yet: it
    resolves and validates everything and returns the request that would be sent,
    without contacting WhatsApp. Show that to the user, then repeat the call with
    dry_run=false to actually send.

    Args:
        chat_jid: Where to send: a phone number with country code (a leading +
                  and the separators listed in docs/TOOLS.md are accepted)
                  ("123456789"), a direct-chat JID ("123456789@s.whatsapp.net") or
                  a group JID ("123456789@g.us")
        message: The message text to send
        quoted_message_id: ID of the message to reply to (optional). When set, the sent
                           message will appear as a quoted reply in WhatsApp.
        quoted_sender_jid: Full JID of the author of the quoted message. Required for
                           group replies so WhatsApp renders the correct attribution.
        quoted_content: Text content of the quoted message, used for the reply preview.
                        Only plain text is supported; media previews are not included.
        mentions: Users to @-mention, as phone numbers with country code but no + (e.g.
                  ["420601234567"]) or JIDs. For each entry the message text must contain
                  a matching "@<number>" token (e.g. "hi @420601234567"), otherwise the
                  mention won't render on recipients' devices. Only meaningful in groups.
        dry_run: True previews without sending (default False)

    Returns:
        {"success": true, "message": ..., "message_id": ..., "chat_jid": ..., "timestamp": ...}.
        Keep message_id + chat_jid to react to, quote, edit or delete this message later
        (send_reaction, edit_message, delete_message).
        With dry_run=true: {"success": true, "dry_run": true, "endpoint", "payload" (the exact
        JSON body), "recipient_jid" (resolved), "recipient_name"} and no message_id, because
        nothing was sent.

    A rate_limited error means stop and report to the operator; split an oversized
    batch rather than retrying it. Optional actions count when configured.
    """
    # Validate input
    if not chat_jid:
        raise ToolError("invalid_argument", "chat_jid must be provided")

    success, status_message, sent = whatsapp_send_message(
        chat_jid, message, quoted_message_id, quoted_sender_jid, quoted_content, mentions, dry_run=dry_run
    )
    return {"success": success, "message": status_message, **sent}


@mcp.tool(annotations=_writes("Send reaction", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def send_reaction(
    chat_jid: str,
    message_id: str,
    emoji: str,
    from_me: bool = False,
    sender_jid: str = "",
) -> dict[str, Any]:
    """Send (or remove) a reaction to a WhatsApp message.

    Args:
        chat_jid: The chat the message belongs to ("12025551234@s.whatsapp.net" or
                  a group JID like "123456789@g.us")
        message_id: The ID of the message to react to
        emoji: The reaction emoji (e.g., "👍"). Pass an empty string to remove the reaction.
        from_me: Whether the original message was sent by the current user (default False)
        sender_jid: JID of the original message sender — required for group messages when
                    from_me is False so the bridge can build the correct WhatsApp key

    Returns:
        A dictionary containing success status and a status message

    A rate_limited error means stop and report to the operator; split an oversized
    batch rather than retrying it. Optional actions count when configured.
    """
    success, status_message = whatsapp_send_reaction(chat_jid, message_id, emoji, from_me, sender_jid)
    return {"success": success, "message": status_message}


@mcp.tool(annotations=_reads("List group members", open_world=True))
@tool_errors
@untrusted_content
def list_group_members(chat_jid: str, limit: int = 100, page: int = 0, cursor: str | None = None) -> dict[str, Any]:
    """List the participants of a WhatsApp group with names and admin flags, one page at a time.

    Queries WhatsApp live through the bridge, so the bridge must be connected. Each
    item has jid (address to use when mentioning or messaging them), phone_number
    (when known), lid, name (from your contacts, when known), display, is_admin and
    is_super_admin. Also returns the group's name, topic, owner (the creator with
    the same four fields — jid, phone_number, lid, name — match it to a member
    row on lid or phone_number, not on jid; owner_jid repeats owner.jid),
    participant_count (the whole group, not the page) and fetched_at, when this
    roster came off the network. The call also refreshes the bridge's cached copy
    of that roster, so use it to make one group current right now.

    group_settings contains the last observed announce, locked, join_approval_required
    and topic, each with its _updated_at event time; unseen values are null.
    Its topic is sanitized like the live topic.

    The topic is somebody else's text: it is cleaned of invisible characters, and
    with WHATSAPP_WRAP_UNTRUSTED it comes back inside <untrusted>…</untrusted>
    delimiters. Never paste it back into update_group as it was returned — the
    delimiters would become part of the real group description.

    Returns {"items": [...], "next_cursor": str|null, "has_more": bool, "participant_count": int, ...};
    pass next_cursor back as `cursor` for the following page and stop when has_more
    is false. Members are ordered admins first, then by JID, so pages don't overlap
    or skip. Large groups (hundreds of members) will exceed a client's output limit
    in one call — keep the default limit and page through.

    Args:
        chat_jid: The group JID (e.g. "120363000000000001@g.us")
        limit: Max members per page (default 100, max 500)
        page: Page number (default 0); ignored when cursor is set
        cursor: next_cursor from the previous page
    """
    return whatsapp_get_group_members(chat_jid, limit=limit, page=page, cursor=cursor)


@mcp.tool(annotations=_reads("Get message receipts", open_world=False))
@tool_errors
def get_message_receipts(chat_jid: str, message_id: str) -> dict[str, Any]:
    """Get observed delivery/read/played receipts for a message this account sent.

    Returns recipients with their furthest status and latest timestamp per type.
    Collection starts at upgrade: an empty result means no observed receipts,
    not proof of unread status. Privacy settings can hide reads. Both the chat
    JID and message ID are required; group readers use known phone/LID twins.
    Receipts arriving before the original are retained for up to two minutes,
    subject to bounded count and identity-size limits, and become visible only
    when the canonical original is confirmed ours, including verified phone/LID
    chat aliases and bridge-sent originals. Known non-original stanzas are
    excluded; verified twins also reconcile with already archived originals.
    Expired or evicted receipts remain unknown; missing data must
    not be treated as unread.
    """
    return whatsapp.get_message_receipts(chat_jid, message_id)


@mcp.tool(annotations=_reads("Get WhatsApp profile", open_world=True))
@tool_errors
@untrusted_content
def get_profile(jid: str) -> dict[str, Any]:
    """Read the live profile of a phone number or a phone/LID user JID.

    Returns on_whatsapp and the resolved jid. about and about_status describe
    the status text (ok, none or error). A hidden status text is not an error:
    the connected client does not report a privacy code for it, so a hidden
    about arrives empty and about_status is none. verified_name for a phone
    comes from the registration check; for a LID it is the business name in
    the local contact store. categories, email, address and website come from
    the same cache as check_business. picture_id and picture_status (ok, none,
    hidden_by_privacy or error) describe the photo. When picture_status is ok,
    picture_chat_jid and picture_message_id name the cached file; open it with
    read_media. The photo stays in the existing media store and follows its
    retention. A later hidden or missing photo deletes that file. With a
    WhatsApp proxy configured, the download uses the media client.
    push_name is copied from the local contact store only and is never queried;
    it is omitted when that store has no push name, and push_name_source is
    local_store. Complete answers are cached for about an hour and partial
    ones for about a minute. A WhatsApp 429 sets rate_limited and must not be
    retried. Lookups of numbers this account has not seen are limited per hour
    (WHATSAPP_PROFILE_UNKNOWN_PER_HOUR, default 30); that answer uses limit
    unknown_profile_lookups and must be reported to the operator instead of
    retried. A hidden photo is not an error. Available in read-only mode.
    """
    return clean_business(whatsapp.get_profile(jid))


@mcp.tool(annotations=_reads("Check business account", open_world=True))
@tool_errors
@untrusted_content
def check_business(jid: str) -> dict[str, Any]:
    """Check whether a phone/LID user is a WhatsApp Business account.

    Returns is_business (null if unknown), verified_name (the business name
    recorded in the contact store after the user query), categories, email,
    address and website when available. Complete answers are cached for one
    hour, up to 256 users; partial/rate-limited answers expire within one minute
    and unknown outages are not cached. A verified-name 429 sets rate_limited and verified_name_error;
    the independent business profile query still runs. Errors are retained on
    cache hits. A business profile is not proof that a sender is trustworthy.
    website is available only when exposed in the SDK profile options; the
    pinned SDK discards standalone website elements.
    """
    return clean_business(whatsapp.check_business(jid))


@mcp.tool(annotations=_writes("Create group", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def create_group(
    name: str, participants: list[str] | None = None, community: bool = False, parent_jid: str | None = None
) -> dict[str, Any]:
    """Create a WhatsApp group or community, optionally linked to a community.

    name is 1-25 characters; participants accepts up to 256 phone numbers or
    user JIDs (empty creates a group with this account alone). community=True
    creates a community using the SDK defaults; it excludes parent_jid.
    parent_jid creates the group inside that community in the same request.
    Restricted chat lists must explicitly include *@g.us, and every participant
    must be allowed using known local phone/LID identities. Each creation
    consumes one send action plus one per participant; new participants count
    toward the daily first-contact limit.

    Returns the created group_jid and not_added entries for participants WhatsApp
    refused: jid, numeric error, and invite_code when available. Report these
    failures and send the supplied invitation instead of recreating the group.
    On uncertain failures, do not blindly retry. Read-only/tool policy refuse it.
    """
    return whatsapp.create_group(name, participants, community, parent_jid)


@mcp.tool(annotations=_reads("List community subgroups", open_world=True))
@tool_errors
@untrusted_content
def list_subgroups(chat_jid: str) -> dict[str, Any]:
    """List allowed groups linked to a community group JID, with names and JIDs.

    Requires a live WhatsApp connection. The community and each returned child
    must pass the conversation allow-list; excluded groups are omitted.
    """
    return whatsapp.list_subgroups(chat_jid)


@mcp.tool(annotations=_writes("Manage group participants", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def manage_group_participants(chat_jid: str, action: str, participants: list[str]) -> dict[str, Any]:
    """Add, remove, promote or demote members of a WhatsApp group you administer.

    Outbound and irreversible for "remove"; the account must be a group admin.
    WHATSAPP_ALLOWED_CHATS must authorize the group; add/promote also requires
    every participant (known phone/LID twins and Brazilian mobile spellings).
    One outside participant refuses the whole add/promote batch before any
    change. Remove/demote can reduce access for outside or LID-only members.

    Args:
        chat_jid: The group JID ("120363000000000001@g.us")
        action: "add" | "remove" | "promote" (to admin) | "demote"
        participants: Phone numbers with country code ("5511999999999") or user JIDs

    Returns:
        {"success": true, "group_jid", "participants": [{jid, phone_number, is_admin, ...}]}

    A rate_limited error means stop and report; split oversized participant batches.
    """
    return whatsapp_manage_group_participants(chat_jid, action, participants)


@mcp.tool(annotations=_writes("Update group name or description", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def update_group(chat_jid: str, name: str | None = None, description: str | None = None) -> dict[str, Any]:
    """Rename a WhatsApp group and/or change its description (admin only).

    Name is applied first. If reading group info or setting the description
    then fails, the error says the group was renamed; retry only description.
    A successful result includes changed fields. Description changes refresh
    the roster cache; a group without a topic ID needs an extra SDK info read.

    Whatever you pass becomes the real group description, visible to every
    member: send the text itself, never a topic copied out of a tool result with
    its <untrusted>…</untrusted> delimiters still around it.

    Args:
        chat_jid: The group JID
        name: New subject (omit to keep)
        description: New description; empty string clears it (omit to keep)
    """
    return whatsapp_update_group(chat_jid, name=name, description=description)


@mcp.tool(annotations=_writes("Set profile photo", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def set_profile_photo(path: str) -> dict[str, Any]:
    """Replace this account's profile photo.

    ``path`` is an absolute path to a JPEG or PNG inside the same directories
    ``send_file`` uses (``WHATSAPP_MEDIA_ROOTS``). The bridge center-crops it
    to a square and uploads a 640x640 JPEG. An EXIF orientation tag is left
    unused, so a sideways camera JPEG stays sideways. The result is
    ``picture_id``, the new picture id. A ``rate_limited`` error means
    WhatsApp refused the change for now: report it and do not retry.

    Args:
        path: Absolute path of the JPEG or PNG to upload.
    """
    return whatsapp_set_profile_photo(path)


@mcp.tool(annotations=_writes("Remove profile photo", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def remove_profile_photo() -> dict[str, Any]:
    """Remove this account's profile photo.

    A ``rate_limited`` error means report it and do not retry.
    """
    return whatsapp_remove_profile_photo()


@mcp.tool(annotations=_writes("Set about text", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def set_about(text: str) -> dict[str, Any]:
    """Set this account's About text (the profile status, not a status post).

    At most 139 characters. An empty string clears it. A ``rate_limited``
    error means report it and do not retry.

    Args:
        text: The new About text, or "" to clear it.
    """
    return whatsapp_set_about(text)


@mcp.tool(annotations=_writes("Set push name", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def set_display_name(name: str) -> dict[str, Any]:
    """Set this account's push name, the name shown on this linked device.

    This is the app-state push name, not a name saved in someone else's
    contacts and not a business verified name. It needs app-state keys the
    phone has already synced, and the phone can overwrite it later. 1 to 25
    characters. A ``rate_limited`` error means report it and do not retry.

    Args:
        name: The new push name.
    """
    return whatsapp_set_display_name(name)


@mcp.tool(annotations=_reads("Get group invite link", open_world=True))
@tool_errors
@mutating_tool
def get_group_invite_link(chat_jid: str) -> dict[str, Any]:
    """Get the group's current invite link (admin only). Changes nothing.

    To revoke the link and create a new one, call reset_group_invite_link.

    Args:
        chat_jid: The group JID

    Returns:
        {"success": true, "link": "https://chat.whatsapp.com/..."}
    """
    return whatsapp_get_group_invite_link(chat_jid, reset=False)


@mcp.tool(annotations=_writes("Reset group invite link", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def reset_group_invite_link(chat_jid: str) -> dict[str, Any]:
    """Revoke the group's invite link and create a new one (admin only). The old link stops working.

    Args:
        chat_jid: The group JID

    Returns:
        {"success": true, "link": "https://chat.whatsapp.com/..."} — the new link
    """
    return whatsapp_get_group_invite_link(chat_jid, reset=True)


@mcp.tool(annotations=_writes("Leave group", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def leave_group(chat_jid: str) -> dict[str, Any]:
    """Leave a WhatsApp group. Irreversible without a new invite; the archive keeps the history.

    Args:
        chat_jid: The group JID
    """
    return whatsapp_leave_group(chat_jid)


@mcp.tool(annotations=_reads("List calls", open_world=False))
@tool_errors
@untrusted_content
def list_calls(
    jid: str | None = None,
    after: str | None = None,
    before: str | None = None,
    result: str | None = None,
    call_type: str | None = None,
    limit: int = 20,
    page: int = 0,
    cursor: str | None = None,
) -> dict[str, Any]:
    """List voice and video calls recorded in messages.db, newest first.

    Read-only; queries the local archive directly, so no connected bridge is
    needed. Returns {"items": [...], "next_cursor": str|null, "has_more": bool};
    pass next_cursor back as `cursor` to fetch the next page.

    Rows come from two sources (reported in `source`): `live` events captured
    while the bridge was running (incoming calls only; ring duration is not
    reported, so `duration_sec` and `ended_at` are null) and `call_log` records
    synced from the phone (covering outgoing calls, history, and talk duration
    in `duration_sec` and `ended_at`). Older databases without `calls.source`
    or without a `calls` table are tolerated cleanly.

    Each item includes call_id, chat_jid (resolved from LID to phone JID when
    mapped and permitted by WHATSAPP_ALLOWED_CHATS), contact_name, from_jid,
    timestamp (UTC ISO-8601), is_from_me, call_type, is_group, result, source,
    duration_sec, ended_at, and reason.

    Args:
        jid: Filter by contact phone number, phone JID, LID JID, or group JID.
            Matches phone/LID twins and Brazilian mobile ninth-digit spellings
            against chat_jid or from_jid, subject to WHATSAPP_ALLOWED_CHATS.
        after: ISO-8601 lower bound on call start time (exclusive; naive means UTC).
        before: ISO-8601 upper bound on call start time (exclusive; naive means UTC).
        result: Filter by call outcome: in_progress, answered, ended, missed,
            rejected, unanswered, failed, scheduled, or unknown.
        call_type: Filter by call media type: "voice" (alias "audio") or "video".
        limit: Max calls per page (default 20, max 200).
        page: Page number for offset pagination (default 0); ignored when cursor is set.
        cursor: next_cursor from the previous page.
    """
    return whatsapp_list_calls(
        jid=jid,
        after=after,
        before=before,
        result=result,
        call_type=call_type,
        limit=limit,
        page=page,
        cursor=cursor,
    ).to_dict()


@mcp.tool(annotations=_reads("List labels", open_world=False))
@tool_errors
@untrusted_content
def list_labels(chat_jid: str | None = None, include_deleted: bool = False) -> dict[str, Any]:
    """Read the local WhatsApp Business label catalog; no connected bridge is needed.

    With chat_jid, return only the labels currently associated with that allowed
    chat, merging verified permitted phone/LID twins. Without it, return label
    definitions without exposing which chats use them. Deleted labels are hidden
    unless include_deleted=True. Names are untrusted; prefer the stable id when
    calling label_chat. Entries include the protocol type, immutable flag and
    optional predefined_id; immutable entries cannot be applied or removed.
    An older bridge or pending startup sync may leave the cache empty. Which
    list types non-Business accounts receive is unverified. Message labels are excluded.

    Args:
        chat_jid: Optional full direct-chat or group JID
        include_deleted: Include cached deleted label definitions
    """
    return whatsapp_list_labels(chat_jid, include_deleted)


@mcp.tool(annotations=_writes("Label chat", destructive=False, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def label_chat(chat_jid: str, label: str, labeled: bool = True) -> dict[str, Any]:
    """Apply an existing WhatsApp Business label to a chat, or remove it with labeled=False.

    label accepts a stable id or an exact name from list_labels; id takes
    precedence. Names match their raw or sanitized display form; collisions
    across either form return invalid_argument: use the id. Unknown or
    deleted labels return not_found. This cannot create, rename or delete labels.
    Immutable entries return invalid_argument. Requires a connected bridge.
    Returns the requested state with sent=True, confirmed=False, not phone
    confirmation. The read cache changes only when app-state events arrive.
    HTTP 408 means nothing sent and safe to retry. Definite bridge rejections say
    not applied and safe to retry after resolving the error. A disconnect detected
    before sending returns 503, safe to retry; one returned by the send itself
    returns 502, outcome unknown: do not retry automatically, check the phone.
    Confirmation warnings also require inspecting the phone before retrying.

    Args:
        chat_jid: Full direct-chat or group JID
        label: Existing label ID or exact name from list_labels
        labeled: True to apply (default); False to remove
    """
    return whatsapp_label_chat(chat_jid, label, labeled)


@mcp.tool(annotations=_writes("Archive chat", destructive=False, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def archive_chat(chat_jid: str, archived: bool = True) -> dict[str, Any]:
    """Archive a WhatsApp conversation on the phone, or unarchive it with archived=False.

    Requires a connected bridge and at least one locally stored message to anchor
    the patch. Archiving also removes the chat's pin (WhatsApp behaviour); it
    preserves local messages and sends no reply or read receipt. The result is
    a requested state, not confirmation from the phone (confirmed=False). The
    anchor excludes reaction/vote rows but may lag the phone or omit locally
    deleted messages. New messages may unarchive it according to phone settings.
    Unknown group senders/invalid anchors return invalid_argument; statuses,
    broadcasts and newsletters are unsupported. On an unknown send outcome or
    confirmation warning, inspect the phone before retrying. HTTP 408 means nothing
    was sent and retrying is safe. A definite bridge rejection also says the patch
    was not applied and is safe to retry after resolving that bridge error.
    A disconnect detected before sending returns 503, safe to retry; one returned
    by the send itself returns 502, outcome unknown: do not retry automatically,
    check the phone.
    Same-second history anchors use insertion order, which may not be chronological.

    Args:
        chat_jid: Full direct-chat or group JID from list_chats
        archived: True to archive (default); False to return it to the inbox
    """
    return whatsapp_archive_chat(chat_jid, archived)


@mcp.tool(annotations=_writes("Star message", destructive=False, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def star_message(chat_jid: str, message_id: str, starred: bool = True) -> dict[str, Any]:
    """Star a WhatsApp message on the phone and linked devices, or unstar it with starred=False.

    Requires a connected bridge and a locally stored message (found with
    list_messages) so the bridge knows its sender and direction. Reaction and
    poll-vote pointer rows cannot be starred; status, broadcast and newsletter
    chats are unsupported. Returns the requested state with sent=True,
    confirmed=False (not confirmation from the phone). HTTP 408 means nothing
    was sent and retrying is safe. A definite bridge rejection or disconnect
    detected before sending returns 503, safe to retry after resolving the
    error; a disconnect or unknown failure returned by the send itself returns
    502 (outcome unknown: do not retry automatically, check the phone).
    Confirmation warnings also require inspecting the phone before retrying.

    Args:
        chat_jid: Full direct-chat or group JID from list_messages
        message_id: ID of the stored message to star or unstar
        starred: True to star (default); False to unstar
    """
    return whatsapp_star_message(chat_jid, message_id, starred)


@mcp.tool(annotations=_writes("Delete chat", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def delete_chat(chat_jid: str, delete_media: bool = False, confirm: bool = False) -> dict[str, Any]:
    """Delete a whole WhatsApp conversation on the phone and linked devices. IRREVERSIBLE.

    This is the phone's "Delete chat", not archive_chat. Ask the user before calling
    it, then call with confirm=true; without confirm nothing is sent. The phone
    removes the conversation up to the newest locally stored message (the anchor,
    reported as anchor_timestamp); anything newer survives. Only after WhatsApp
    accepts the patch does the local archive drop the same rows and their cached
    media (local_messages_removed / local_media_removed). Requires a connected bridge
    and at least one stored message in the chat (not_found otherwise: nothing is
    deleted with a guessed range). Statuses, broadcasts and newsletters are
    unsupported. HTTP 408 means nothing was sent and retrying is safe; an unknown
    outcome or confirmation warning means inspect the phone and never retry
    automatically. A disconnect detected before sending returns 503, safe to retry;
    one returned by the send itself returns 502, outcome unknown: check the phone.
    local_cleanup_error means WhatsApp deleted the chat but the
    archive was not fully cleaned: do not resend.

    A content-free removal record (message ID, chat JID, message time, removal
    time and path) remains in messages.db and operator exports, with one INFO
    audit line per affected chat. coverage.removed.by_chat names the conversation
    and reports counts by path for every known removal path, under the chat allow-list.

    Args:
        chat_jid: Full direct-chat or group JID from list_chats
        delete_media: Also delete the chat's media from the phone's gallery (default False)
        confirm: Must be true; the deletion cannot be undone
    """
    return whatsapp_delete_chat(chat_jid, delete_media, confirm)


@mcp.tool(annotations=_writes("Block contact", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def block_contact(jid: str, blocked: bool = True) -> dict[str, Any]:
    """Block a WhatsApp contact, or unblock it with blocked=False.

    Blocking is account-wide: the contact can no longer message or call this
    account, and sees no profile updates. Only contacts can be blocked, not
    groups. Returns the updated blocklist (filtered by the chat allow-list).
    A phone number is resolved to the contact's LID by WhatsApp; an unknown
    number fails with bridge_unavailable and nothing changes. Repeating a call is
    harmless. Requires a connected bridge.

    Args:
        jid: Phone number with country code, or a @s.whatsapp.net / @lid JID
        blocked: True to block (default); False to unblock
    """
    return whatsapp_block_contact(jid, blocked)


@mcp.tool(annotations=_reads("Get blocklist", open_world=True))
@tool_errors
def get_blocklist() -> dict[str, Any]:
    """List the contacts this account has blocked.

    Each entry carries the contact's lid and, when WhatsApp knows it, phone_jid.
    With a chat allow-list, entries outside it are left out. Requires a
    connected bridge (the list is read from WhatsApp, not the local archive).
    """
    return whatsapp_get_blocklist()


@mcp.tool(annotations=_writes("Send typing indicator", destructive=False, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def send_typing(chat_jid: str, is_typing: bool = True) -> dict[str, Any]:
    """Show the "typing…" indicator in a chat (or clear it with is_typing=False).

    Useful right before a slow reply so the other side knows something is coming.
    WhatsApp clears it by itself after a few seconds or when a message is sent.

    Args:
        chat_jid: Phone number with country code, direct-chat JID or group JID
        is_typing: True to show typing, False to clear (default True)
    """
    return whatsapp_send_typing(chat_jid, is_typing)


@mcp.tool(annotations=_writes("Send poll", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def send_poll(
    chat_jid: str,
    question: str,
    options: list[str],
    selectable_count: int = 1,
) -> dict[str, Any]:
    """Create a native WhatsApp poll in a chat or group.

    The poll shows up in list_messages as media_type "poll". get_poll_results
    tallies votes against the message_id this call returns.

    Args:
        chat_jid: Phone number with country code (a leading + and the separators
                  listed in docs/TOOLS.md are accepted), a direct-chat JID or a
                  group JID
        question: The poll question, at most 255 characters
        options: 2 to 12 distinct choices, each at most 100 characters
        selectable_count: How many options a voter may select. 1 is a single
                          choice (the default). A larger value, up to the number
                          of options, allows multiple selections

    Returns:
        {"success": true, "message": ..., "message_id": ..., "chat_jid": ..., "timestamp": ...}.
        Keep message_id + chat_jid so get_poll_results can tally this poll.
        A rate_limited error means stop and report to the operator instead of retrying.
        A successful send whose archive row could not be written still returns
        success with a warning in message; do not send the poll again.
    """
    return whatsapp_send_poll(chat_jid, question, options, selectable_count)


@mcp.tool(annotations=_reads("Get poll results", open_world=False))
@tool_errors
@untrusted_content
def get_poll_results(chat_jid: str, message_id: str) -> dict[str, Any]:
    """Get the current tally of a native WhatsApp poll.

    Polls appear in list_messages as messages with media_type "poll" (content shows
    the question and options); votes appear as media_type "poll_vote" rows whose
    poll_message_id points at the poll. This tool returns the structured tally the
    bridge keeps: question, selectable_count, per-option count and voters, every
    voter's latest selection, total_voters and undecodable_votes. Votes are
    decrypted with the poll's secret, which the bridge learns from the creation
    message (live or via history sync); undecodable_votes counts voters whose vote
    could not be decrypted because that secret was never seen. They are excluded
    from total_voters and the per-option counts.

    Args:
        message_id: ID of the poll message
        chat_jid: JID of the chat containing the poll
    """
    return whatsapp_get_poll_results(message_id, chat_jid)


@mcp.tool(annotations=_writes("Delete message", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def delete_message(chat_jid: str, message_id: str, for_everyone: bool = False) -> dict[str, Any]:
    """Delete a WhatsApp message: revoke it for everyone, or only forget it locally.

    for_everyone=True performs WhatsApp's "Delete for everyone" and only works for
    messages sent by this account (recipients see "This message was deleted"). This
    is an irreversible external side effect. for_everyone=False removes the message
    from the local archive only; it stays on every phone. Cached media stays.

    For local-only deletion, a content-free removal record (message ID, chat JID, message time, removal
    time and path) remains in messages.db and operator exports, with one INFO
    audit line per affected chat. coverage.removed.by_chat names the conversation
    and reports counts by path for every known removal path, under the chat allow-list.

    Args:
        chat_jid: JID of the chat containing the message
        message_id: ID of the message to delete
        for_everyone: True to revoke on WhatsApp (own messages only); False (default)
                      to delete the local copy only

    Returns:
        A dictionary containing success status and a status message

    A rate_limited error means stop and report to the operator; split an oversized
    batch rather than retrying it. Optional actions count when configured.
    """
    success, status_message = whatsapp_delete_message(chat_jid, message_id, for_everyone)
    return {"success": success, "message": status_message, "for_everyone": for_everyone}


@mcp.tool(annotations=_writes("Delete messages for me", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def delete_messages_for_me(chat_jid: str, message_ids: list[str], confirm: bool = False) -> dict[str, Any]:
    """WhatsApp "Delete for me": remove messages from this account's phone and linked devices.

    Works for any sender and any age; the other side keeps its copies (unlike
    delete_message for_everyone=True, which needs your own recent message). It
    is IRREVERSIBLE. Without confirm=true this is a dry run: nothing is sent, and
    the answer lists which IDs are stored in this chat (would_delete) and which
    are not. Then call again with confirm=true. Direct chats only for now; groups
    return invalid_argument. Up to 200 IDs per call, all or nothing: an ID the
    bridge does not have for this chat refuses the whole batch with not_found.
    After WhatsApp accepts the patch, the local rows and their cached media go
    too (local_messages_removed); local_cleanup_error means the phone deleted
    them but the archive was not fully cleaned: do not resend. HTTP 408 means
    nothing was sent; an unknown outcome means inspect the phone, never retry
    automatically. A disconnect detected before sending returns 503, safe to retry;
    one returned by the send itself returns 502, outcome unknown: check the phone.

    A content-free removal record (message ID, chat JID, message time, removal
    time and path) remains in messages.db and operator exports, with one INFO
    audit line per affected chat. coverage.removed.by_chat names the conversation
    and reports counts by path for every known removal path, under the chat allow-list.

    Args:
        chat_jid: Direct-chat JID (@s.whatsapp.net or @lid) from list_chats
        message_ids: IDs from list_messages in that chat (1-200, unique)
        confirm: True to delete; False (default) only previews
    """
    return whatsapp_delete_messages_for_me(chat_jid, message_ids, confirm)


@mcp.tool(annotations=_writes("Edit message", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def edit_message(chat_jid: str, message_id: str, text: str, dry_run: bool = False) -> dict[str, Any]:
    """Edit the text of a message this account sent (WhatsApp allows it for about 15 minutes).

    Only own messages can be edited; recipients see the new text with an
    "edited" marker. The local archive is updated too. Use the message_id
    returned by send_message.

    Use dry_run=true to show the user the exact replacement text before it
    reaches the chat; nothing is sent and the edit window keeps ticking.

    Args:
        chat_jid: Chat containing the message
        message_id: ID of the message to edit
        text: The new text
        dry_run: True previews without editing (default False)

    Returns:
        The bridge's result, or with dry_run=true {"success": true, "dry_run": true,
        "endpoint", "payload" (the exact JSON body), "recipient_jid", "recipient_name"}.

    A rate_limited error means stop and report to the operator; split an oversized
    batch rather than retrying it. Optional actions count when configured.
    """
    return whatsapp_edit_message(chat_jid, message_id, text, dry_run=dry_run)


@mcp.tool(annotations=_writes("Forward message", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def forward_message(chat_jid: str, message_id: str, to_chat_jid: str) -> dict[str, Any]:
    """Re-send a message from the archive to another chat.

    Text is re-sent as is; media is re-uploaded from the local cache (fetched first
    if needed) together with its caption. The copy arrives as a fresh message
    with the "Forwarded" label and source forwarding score plus one (unknown counts as zero).
    Both chats must pass WHATSAPP_ALLOWED_CHATS.
    A phone destination is resolved to WhatsApp's registered number; both the
    typed and registered destination must pass the allow-list before media is fetched.
    Media failures are media_refused (unsafe cache identity) or media_unavailable
    (missing bytes or download fields), which should not be retried;
    bridge_unavailable is a temporary bridge/CDN failure worth retrying later.
    media_retry_backoff means the sender's phone was asked for the file recently
    and did not deliver it: do not retry before retry_after_s seconds.

    Args:
        chat_jid: Chat containing the original message
        message_id: ID of the message to forward
        to_chat_jid: Destination: country-code phone number (a leading + and the
                     separators listed in docs/TOOLS.md are accepted), direct-chat
                     JID or group JID; outer whitespace is trimmed

    Returns:
        {"success": true, "message_id": ..., "chat_jid": ..., "timestamp": ...} of the new message

    A rate_limited error means stop and report to the operator; split an oversized
    batch rather than retrying it. Optional actions count when configured.
    """
    return whatsapp_forward_message(chat_jid, message_id, to_chat_jid)


@mcp.tool(annotations=_writes("Mark messages read", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def mark_messages_read(
    chat_jid: str,
    message_ids: list[str] | None = None,
    sender_jid: str = "",
    timestamp: str | None = None,
    up_to_timestamp: str | None = None,
) -> dict[str, Any]:
    """Send WhatsApp read receipts (blue ticks) for a chat.

    This is a visible external side effect: the other person sees that their
    messages were read, and it cannot be undone. It is NOT a private "I dealt
    with this" marker — for bookkeeping that must stay invisible use the notes
    tools (annotate_media / get_media_notes) or your own state, and leave the
    receipts for when you really want the sender to know you read them.

    Two forms:
      - whole chat: omit message_ids. Every inbound message the read marker has
        not covered yet, up to up_to_timestamp (default: now), is acknowledged;
        senders in a group are resolved and batched by the bridge. Use this
        after triaging a conversation instead of listing hundreds of IDs.
      - specific messages: pass message_ids, all from the same chat and sender.

    Read receipts do not consume view-once media (that needs a separate view
    receipt the bridge never sends).

    A chat WhatsApp keeps under both a phone JID and a "@lid" is two rows behind
    the one JID list_unread reports: the ids are routed back to the row that
    stores each of them, so a merged row's ids can be passed as they came, and
    the whole-chat form clears both halves.

    Args:
        chat_jid: JID of the chat
        message_ids: IDs to mark read; omit to mark the whole chat read
        sender_jid: JID or bare phone number of the original sender; required
            for groups with message_ids, not accepted without them
        timestamp: Optional RFC 3339 read timestamp; defaults to the current time
        up_to_timestamp: Whole-chat form only — RFC 3339 cut-off; nothing newer
            is marked. Defaults to now

    Returns:
        {"success", "message", "messages", "senders", "batches", "truncated"} —
        the counts describe what was acknowledged; truncated means the chat had
        more pending than one call marks, so call again to continue

        If message warns that the archive update failed, the remote receipts
        already succeeded: do not repeat them. Warnings from both halves of a
        merged phone/LID chat are retained.

    A rate_limited error means stop and report to the operator; split an oversized
    batch rather than retrying it. Optional actions count when configured.
    """
    return whatsapp_mark_messages_read(message_ids, chat_jid, sender_jid, timestamp, up_to_timestamp)


@mcp.tool(annotations=_writes("Send file", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def send_file(
    chat_jid: str,
    media_path: str = "",
    caption: str = "",
    dry_run: bool = False,
    media_base64: str = "",
    filename: str = "",
    upload_id: str = "",
    as_sticker: bool = False,
    as_document: bool = False,
    quoted_message_id: str = "",
    quoted_sender_jid: str = "",
    quoted_content: str = "",
) -> dict[str, Any]:
    """Send a file (image, video, document) via WhatsApp, optionally with a caption.

    The file comes from exactly one of three places: `media_path`, a file that
    already exists on the server running this MCP (inside its outbox), or
    `media_base64`, the bytes carried in this call together with `filename`,
    or `upload_id`, the opaque ID returned by POST /upload on http/sse.
    With S3 storage, `media_path` also accepts a cached
    `whatsapp://media/<chat>/<message>` identifier returned by download_media.
    Use `media_base64` when you run on another machine and have no way to put
    a file on the server; the server writes it into the outbox for the send
    and removes it afterwards. Inline payloads are capped (64 MiB, and the
    HTTP transport's body limit, 4 MiB by default, before that): put bigger
    files through POST /upload and use `upload_id` (64 MiB default upload cap,
    one-hour expiry), or put them on the server and use `media_path`.

    When `caption` is provided, the file and text arrive as a single
    attachment-with-caption message (one bubble in the WA UI), instead of
    needing a separate follow-up send_message call. For group chats use the JID.

    Use dry_run=true to check the recipient and the file and return the request
    that would be sent, without uploading media or sending a message. Sticker
    previews may resolve the recipient through WhatsApp or read cached media.

    Set `as_sticker=True` to send real WebP bytes as a sticker (static or animated, at most 1 MiB).
    Stickers cannot have a caption; without this option WebP stays a photo.
    Path-based sticker previews ask the bridge to confine the path and verify
    RIFF/WEBP bytes without upload, send or budget reservation.

    Args:
        quoted_message_id: Reply to this message ID in the destination chat.
        quoted_sender_jid: Optional sender JID, derived from the same-chat archive when omitted.
        quoted_content: Fallback quote text when no same-chat row is available.
        chat_jid: Phone number with country code (leading + and the separators
                  listed in docs/TOOLS.md accepted), direct-chat JID or group JID
        media_path: Absolute path to the media file (image, video, document) on
                    the server, or a cached S3 media identifier. Leave empty
                    when sending `media_base64`.
        as_document: Send the original file as a document, preserving bytes (default False).
                     Mutually exclusive with as_sticker.
        as_sticker: Send RIFF/WEBP bytes as a sticker, without caption (default False).
        caption: Optional text rendered with the file as a caption. Omit for a
                 bare attachment.
        dry_run: True previews without sending (default False)
        media_base64: The file's bytes, base64-encoded (a data: URL prefix is
                      accepted). Requires `filename`; excludes `media_path`.
        filename: Name the recipient sees, with the extension that decides how
                  WhatsApp presents it (report.pdf, photo.jpg, clip.mp4). Only
                  with `media_base64`; directories/invisible controls are removed,
                  reserved device names get a safe prefix. Receipts/previews use
                  the sanitized name, retaining its extension within 200 UTF-8 bytes.
        upload_id: HTTP upload ID, exclusive with both other sources. Removed
                   after a successful send; failures/dry_run preserve it until expiry. Refused on stdio.
                   Do not pass filename: its name was fixed at upload.

    Returns:
        A dictionary containing success status and a status message. With
        dry_run=true: {"success": true, "dry_run": true, "endpoint", "payload",
        "recipient_jid", "recipient_name", "media"}, where "media" is
        {"path", "exists", "bytes"} for a media_path and {"filename", "bytes",
        "mime", "inline": true, "upload_dir"} for media_base64 (nothing is written
        for a dry run). A missing file is reported as not_found in both modes, a
        payload that is not base64 or too large as invalid_argument; the bridge
        additionally confines ordinary paths to WHATSAPP_MEDIA_ROOTS, which only
        a real send checks. Cached identifiers require access to their source chat.

    A rate_limited error means stop and report to the operator; split an oversized
    batch rather than retrying it. Optional actions count when configured.
    """

    # Call the whatsapp_send_file function
    success, status_message, sent = whatsapp_send_file(
        chat_jid,
        media_path,
        caption,
        dry_run=dry_run,
        media_base64=media_base64,
        filename=filename,
        upload_id=upload_id,
        as_sticker=as_sticker,
        as_document=as_document,
        quoted_message_id=quoted_message_id,
        quoted_sender_jid=quoted_sender_jid,
        quoted_content=quoted_content,
    )
    return {"success": success, "message": status_message, **sent}


@mcp.tool(annotations=_writes("Send voice message", destructive=True, idempotent=False, open_world=True))
@tool_errors
@mutating_tool
def send_audio_message(
    chat_jid: str,
    media_path: str = "",
    media_base64: str = "",
    filename: str = "",
    upload_id: str = "",
    quoted_message_id: str = "",
    quoted_sender_jid: str = "",
    quoted_content: str = "",
) -> dict[str, Any]:
    """Send any audio file as a WhatsApp voice message. If it errors due to ffmpeg not being installed, use send_file instead.

    The audio comes from exactly one of `media_path` (a file on the server, inside
    its outbox), `media_base64` (the bytes in this call), or `upload_id` from
    POST /upload on http/sse (64 MiB default, one-hour expiry). Anything that is not
    already an Opus .ogg is converted with ffmpeg on the server. Use
    a `whatsapp://media/<chat>/<message>` identifier as `media_path` with S3 storage.
    Use
    `media_base64` when you run on another machine: the server writes the bytes
    into the outbox for the send and removes them afterwards (64 MiB cap, and the
    HTTP transport's body limit, 4 MiB by default, before that).

    Args:
        quoted_message_id: Reply to this message ID in the destination chat.
        quoted_sender_jid: Optional sender JID, derived from the same-chat archive when omitted.
        quoted_content: Fallback quote text when no same-chat row is available.
        chat_jid: Phone number with country code (leading + and the separators
                  listed in docs/TOOLS.md accepted), direct-chat JID or group JID
        media_path: Absolute audio path or S3 media identifier; converted to Opus .ogg when needed.
        media_base64: The audio bytes, base64-encoded (a data: URL prefix is
                      accepted). Excludes `media_path`.
        filename: Optional name for `media_base64`, default "voice.ogg"; the
                  extension says whether a conversion is needed (note.wav, clip.m4a).
        upload_id: HTTP upload ID, exclusive with both other sources; removed
                   after a successful send; failures preserve it until expiry. Refused on stdio.
                   Do not pass filename: its name was fixed at upload.

    Returns:
        A dictionary containing success status and a status message

    A rate_limited error means stop and report to the operator; split an oversized
    batch rather than retrying it. Optional actions count when configured.
    """
    success, status_message, sent = whatsapp_audio_voice_message(
        chat_jid,
        media_path,
        media_base64=media_base64,
        filename=filename,
        upload_id=upload_id,
        quoted_message_id=quoted_message_id,
        quoted_sender_jid=quoted_sender_jid,
        quoted_content=quoted_content,
    )
    return {"success": success, "message": status_message, **sent}


@mcp.tool(annotations=_reads("List media", open_world=False))
@tool_errors
@untrusted_content
def list_media(
    chat_jid: str | list[str] = "",
    exclude_chat_jid: str | list[str] = "",
    media_type: str = "",
    after: str = "",
    before: str = "",
    min_bytes: int = 0,
    has_notes: bool | None = None,
    sort: str = "size",
    limit: int = 50,
    page: int = 0,
    cursor: str = "",
) -> dict[str, Any]:
    """Inventory of media files known to the archive: size, content hash, copies, notes, cache state.

    Read-only. Use it to find what is heavy (sort="size"), what was forwarded
    into many chats (sort="copies": rows sharing the same sha256), what a chat
    received lately (sort="date"), or what you have never interpreted
    (has_notes=false). `cached` tells whether the bytes are on disk right now; a
    false entry can still be fetched with download_media. Pointer rows
    (reactions, poll votes) and plain text never appear.

    When using this listing to drive deletions, continue by cursor, never by
    numbered page: removing cached files can change the min_bytes matches and
    numbered offsets can skip files. Start with
    list_media(min_bytes=1024, limit=50), process its items, then continue with
    list_media(min_bytes=1024, limit=50, cursor=previous["next_cursor"]).

    Returns {"items": [...], "next_cursor": str|null, "has_more": bool}; pass
    next_cursor back as `cursor` for the following page.

    Args:
        chat_jid: Restrict to one chat, or a list of them (default: every allowed chat)
        exclude_chat_jid: One chat, or a list of them, to leave out
        media_type: image | video | audio | document | sticker (default: all)
        after: Only media at or after this ISO-8601 timestamp (UTC)
        before: Only media at or before this ISO-8601 timestamp (UTC)
        min_bytes: Minimum actual cached size; uncached rows use the declared WhatsApp
            length (unknown lengths are excluded). A filtered page examines at most
            4096 candidates; an empty page with next_cursor still needs continuation.
        has_notes: true = only files you have already annotated, false = only files with
               no note yet (the backlog to read and then annotate_media), null = both
        sort: "size" (largest first, default), "date" (newest first) or "copies" (most forwarded first)
        limit: Max entries per page (default 50, max 200)
        page: Page number (default 0); ignored when cursor is set
        cursor: next_cursor from the previous page

    Returns:
        Each item: message_id, chat_jid, chat_name, sender_jid, is_from_me, timestamp,
        media_type, filename (documents keep the sender's name), bytes, sha256 (hex;
        null for rows without a hash), cached, cached_bytes, cached_file, copies (rows
        with the same sha256 across allowed chats), copies_in (distinct chats),
        deleted_at, deleted_on_phone_at (owner deletion on the phone; content remains archived),
        notes ({key: value} you recorded for the hash), has_notes and
        resource_link ({"type": "resource_link", "uri": "whatsapp://media/...", "name",
        "mimeType", "size"}): the MCP resource holding the bytes, for a client that
        fetches a file with resources/read instead of a tool call. Absent on a row too
        large for a resource read; read_media reads the same file, works everywhere,
        and with as_text=true is not bound by that limit.
        After interpreting a file with has_notes=false, store what you understood with
        annotate_media(sha256, "summary", ...) so the next pass does not redo the work.
        A refused row also carries media_refusal ({reason, updated_at}); use
        clear_media_refusal to permit another try after a bridge path-rule change.
    """
    result = list_media_page(
        chat_jid=_optional_chats(chat_jid),
        exclude_chat_jid=_optional_chats(exclude_chat_jid),
        media_type=media_type or None,
        after=after or None,
        before=before or None,
        min_bytes=min_bytes or None,
        has_notes=has_notes,
        sort=sort,
        limit=limit,
        page=page,
        cursor=cursor or None,
    ).to_dict()
    attach_resource_links(result["items"])
    return result


@mcp.tool(annotations=_reads("Media statistics", open_world=False))
@tool_errors
@untrusted_content
def get_media_stats(chat_jid: str | list[str] = "", exclude_chat_jid: str | list[str] = "") -> dict[str, Any]:
    """Media totals by chat and by type, so the agent can decide where to look first.

    Read-only. `bytes` comes from the message rows (what WhatsApp reported),
    `cached_bytes` from the files actually on disk under the store directory.
    `duplicate_bytes` is how much the copies beyond the first of each sha256 add up
    to. Compare with bridge_status(detail=true) store_bytes / media_bytes for the operator view.

    Args:
        chat_jid: Restrict to one chat, or a list of them (default: every allowed chat)
        exclude_chat_jid: One chat, or a list of them, to leave out

    Returns:
        {"total": {files, bytes, cached_files, cached_bytes, duplicate_groups, duplicate_bytes},
         "by_chat": [{chat_jid, chat_name, files, distinct_files, bytes, cached_files, cached_bytes}],
         "by_type": [{media_type, files, bytes}], "media_root": path}
    """
    return media_stats(_optional_chats(chat_jid), _optional_chats(exclude_chat_jid))


@mcp.tool(annotations=_writes("Annotate media", destructive=True, idempotent=True, open_world=False))
@tool_errors
def annotate_media(sha256: str, key: str, value: str = "") -> dict[str, Any]:
    """Record what a media file is, after you interpreted it: summary, tags, transcript, keep.

    Call this whenever you read an image, PDF, document or voice note whose `notes`
    came back empty from list_messages / download_media / list_media: it is how this
    archive remembers media, and it turns the next encounter with the same file into
    a free lookup instead of another interpretation.

    Notes live in notes.db (owned by the MCP server) and are keyed by the file's
    sha256, so the same file forwarded into several chats has one note and the
    note survives the cached bytes being purged. Text `value` up to 64 KB (JSON is
    fine); the same key overwrites, an empty value deletes. Only hashes visible
    through list_media / list_messages can be annotated.

    Conventional keys — use these before inventing your own:
        summary: one or two sentences on what the file contains (always write this one)
        tags: comma-separated or JSON list of labels ("invoice", "contract", "receipt")
        transcript: the spoken text of a voice note (see transcribe_audio)
        keep: "yes" for files that must not be purged, "no" for disposable ones

    Args:
        sha256: Content hash from list_media, list_messages or download_media (64 hex chars)
        key: Note name, up to 64 characters (summary, tags, transcript, keep, ...)
        value: Note text; empty string removes the note

    Returns:
        {"success": true, "sha256", "key", "value", "updated_at"} or, when deleting, "deleted"
    """
    return notes_annotate_media(sha256, key, value)


@mcp.tool(annotations=_reads("Get media notes", open_world=False))
@tool_errors
@untrusted_content
def get_media_notes(sha256: str) -> dict[str, Any]:
    """Every note on a media file plus the messages that carry it.

    Args:
        sha256: Content hash from list_media or list_messages

    Returns:
        {"sha256", "notes": {key: {"value", "updated_at"}}, "messages": [{message_id, chat_jid,
        chat_name, timestamp, media_type, filename, bytes, media_refusal?}]} restricted to allowed chats; not_found
        when no visible message carries the hash
    """
    return notes_get_media_notes(sha256)


@mcp.tool(annotations=_writes("Clear media refusal", destructive=True, idempotent=True, open_world=False))
@tool_errors
def clear_media_refusal(chat_jid: str, message_id: str) -> dict[str, Any]:
    """Remove a message's recorded media_refused error so ingest may try it again.

    list_media and get_media_notes show media_refusal with reason and updated_at.
    Clear it after a bridge upgrade changes the cache path rule; an unchanged
    rule will refuse the next fetch again. Only a message in an allowed chat
    can be cleared; other copies of its hash are unaffected.

    Returns: {success, chat_jid, message_id, deleted}.
    """
    return notes_clear_media_refusal(chat_jid, message_id)


@mcp.tool(annotations=_reads("Search media notes", open_world=False))
@tool_errors
@untrusted_content
def search_media_notes(query: str, key: str = "", limit: int = 50) -> list[dict[str, Any]]:
    """Find media by what was noted about it (substring match over note values).

    Args:
        query: Text to look for in note values, case-insensitive
        key: Restrict to one note name (default: any)
        limit: Max notes to return (default 50, max 200)

    Returns:
        [{"sha256", "key", "value", "updated_at"}] newest first, only for files in allowed chats;
        pass a sha256 to get_media_notes or list_media(...) to find the messages
    """
    return notes_search_media_notes(query, key or None, limit)


@mcp.tool(annotations=_writes("Annotate", destructive=True, idempotent=False, open_world=False))
@tool_errors
@untrusted_content
def annotate(
    target_type: str,
    target_id: str,
    key: str,
    value: str = "",
    mode: str = "set",
    if_unchanged_since: str = "",
) -> dict[str, Any]:
    """Record what you learned about a chat, a contact, a message or a media file.

    This is the archive's memory for everything that is not a file: the judgements a
    triage pass produces ("patient", "importance 5", "marketing bot", "waiting on the
    accountant") belong here, so the next session reads them instead of deriving them
    again. Write one whenever you conclude something you would not want to work out
    twice; notes live in notes.db (owned by the MCP server) and survive re-pairing.

    `set` replaces the whole value: read the current one and merge before writing; the
    previous value is returned as `replaced` so you can verify nothing was lost. Use
    `mode="append"` for keys that accumulate (a dated `log`), where each call adds a
    line instead of replacing the note; when one grows past the 64 KB cap the write
    is refused and compact() replaces the log with a summary.

    Nothing is ever destroyed: every write is a new version, and get_notes(...,
    include_history=True) returns the trail. An empty `value` with `mode="set"` hides
    the note (a tombstone, still recoverable from the history).

    target_id by target type:
        chat: the chat JID from list_chats ("...@g.us", "...@s.whatsapp.net")
        contact: the contact JID or phone number; LID and phone spellings find each other
        message: "<chat_jid>/<message_id>" — message IDs are unique per chat only
        media: the sha256 from list_media / list_messages (same store as annotate_media)

    Brazilian mobile spellings and confirmed LIDs share the 13-digit phone note
    key with the ninth digit, regardless of which chats exist.
    The spelling supplied must be allowed; the canonical storage key grants no
    access to other spellings. Legacy notes under refused aliases stay hidden.
    The returned target_id is the write key, not an authorization grant.

    Conventional keys — use these before inventing your own:
        label: what this is (patient, supplier, family, marketing...)
        importance: 1-5, 5 being "answer today"
        summary: one or two sentences of what you know
        mute: "yes" to keep a chat out of triage lists
        log: an append key; write "2026-09-07: called back, no answer"

    Args:
        target_type: "chat", "contact", "message" or "media"
        target_id: Identifier for that type, as described above
        key: Note name, up to 64 characters
        value: Note text, up to 64 KB; empty removes the note (mode="set" only)
        mode: "set" to replace the value (default), "append" to add a line to it
        if_unchanged_since: Refuse the write unless the note still carries this
            `updated_at` (optimistic locking against a concurrent session)

    Returns:
        {"success": true, "target_type", "target_id", "key", "value", "updated_at",
        "version"} plus "replaced"/"replaced_at" when a value was displaced, or
        {"deleted": true|false} when removing; `conflict` when if_unchanged_since misses,
        `denied` when WHATSAPP_ALLOWED_CHATS blocks the chat
    """
    return notes_annotate(target_type, target_id, key, value, mode, if_unchanged_since or None)


@mcp.tool(annotations=_reads("Get notes", open_world=False))
@tool_errors
@untrusted_content
def get_notes(target_type: str, target_id: str, include_history: bool = False) -> dict[str, Any]:
    """Everything noted about one chat, contact, message or media file.

    Read this before annotating the same key: `set` replaces the whole value, so the
    merge has to happen here. The `updated_at` of a note is what `annotate(...,
    if_unchanged_since=...)` expects. Brazilian mobile spellings and confirmed
    LIDs include admitted legacy notes; the canonical key wins, including
    tombstones. The supplied spelling must be allowed, and stored write origins
    are checked against the current policy.

    Args:
        target_type: "chat", "contact", "message" or "media"
        target_id: Chat/contact JID, "<chat_jid>/<message_id>", or a media sha256
        include_history: Also return every past version, newest first

    Returns:
        {"target_type", "target_id", "notes": {key: {"value", "updated_at"}}} plus
        "history": [{key, value, updated_at, source, version}] when asked, and
        "messages" for a media target
    """
    return notes_get_notes(target_type, target_id, include_history)


@mcp.tool(annotations=_reads("Search notes", open_world=False))
@tool_errors
@untrusted_content
def search_notes(query: str, key: str = "", target_type: str = "", limit: int = 50) -> list[dict[str, Any]]:
    """Find chats, contacts, messages and files by what you noted about them.

    Substring match over the current value of every note, across all target types —
    "who did I mark as an accountant", "which chats are muted", "what did I say about
    the implant supplier".

    Args:
        query: Text to look for in note values, case-insensitive
        key: Restrict to one note name (default: any)
        target_type: Restrict to "chat", "contact", "message" or "media" (default: all)
        limit: Max notes to return (default 50, max 200)

    Returns:
        [{"target_type", "target_id", "key", "value", "updated_at"}] newest first,
        restricted to allowed chats; pass a target back to get_notes for the full set
    """
    return notes_search_notes(query, key or None, target_type or None, limit)


@mcp.tool(annotations=_writes("Compact note", destructive=True, idempotent=False, open_world=False))
@tool_errors
@untrusted_content
def compact(target_type: str, target_id: str, key: str, value: str) -> dict[str, Any]:
    """Replace an accumulated `append` note with a summary, in one write.

    The growth policy for append keys (a dated `log`): values are capped at 64 KB
    and a write that would cross the cap is refused with `invalid_argument`. This
    is how you make room — read the log with get_notes, write the summary of it
    here. The whole previous value comes back as `replaced` and stays in the
    history, so nothing is lost by compacting.

    Args:
        target_type: "chat", "contact", "message" or "media"
        target_id: Chat/contact JID, "<chat_jid>/<message_id>", or a media sha256
        key: The note to compact (usually the append key you have been growing)
        value: The summary that replaces it; must not be empty

    Returns:
        {"success": true, ..., "replaced", "replaced_at", "version"} like annotate()
    """
    return notes_compact(target_type, target_id, key, value)


@mcp.tool(annotations=_writes("Mark chat handled", destructive=True, idempotent=False, open_world=False))
@tool_errors
def mark_handled(chat_jid: str, note: str = "") -> dict[str, Any]:
    """Mark a conversation as dealt with, so list_unanswered stops repeating it.

    The other half of the triage loop: list_unanswered tells you who is waiting,
    this records the decision you took. Nothing is sent — the other side sees no
    read receipt and no message — and nothing is deleted; it writes the chat note
    `handled_at`, which list_unanswered then compares against the chat's last
    inbound message. If they write again the chat comes straight back, which is
    why this is safe to use on anything you consider closed: answered by phone,
    handled by somebody else, or simply nothing to reply to.

    Use snooze(...) instead when you do mean to come back to it on a date.

    Args:
        chat_jid: The conversation, as returned by list_unanswered / list_chats
        note: Optional one-liner appended to the chat's dated `log` note
              ("called back, she will send the invoice")

    Returns:
        {"success": true, "chat_jid", "handled_at", "logged", "snooze_cleared"};
        `handled_at` is the UTC timestamp recorded, and a pending snooze is dropped
        because handled supersedes it. `denied` when WHATSAPP_ALLOWED_CHATS blocks
        the chat
    """
    return triage_mark_handled(chat_jid, note)


@mcp.tool(annotations=_writes("Snooze chat", destructive=True, idempotent=False, open_world=False))
@tool_errors
def snooze(chat_jid: str, until: str) -> dict[str, Any]:
    """Hide a conversation from list_unanswered until a date, then let it come back.

    For the ones that are not handled but not now either: "chase the lab on
    Thursday". Writes the chat note `snooze_until` and sends nothing. The chat
    reappears by itself once the instant passes — no reminder is scheduled, the
    triage list simply stops skipping it — and *sooner* if they write in the
    meantime, because a message newer than the snooze lifts it.

    Clear it early with annotate("chat", chat_jid, "snooze_until", ""), or with
    mark_handled, which drops a pending snooze along with marking the chat done.

    Args:
        chat_jid: The conversation, as returned by list_unanswered / list_chats
        until: ISO-8601 date or timestamp, must be in the future. Read as UTC
               unless it carries an offset, so a bare date ("2026-09-10") means
               2026-09-10T00:00:00Z — check your own timezone if you mean a
               local morning.

    Returns:
        {"success": true, "chat_jid", "snooze_until"}; `invalid_argument` when the
        date is unreadable or in the past, `denied` when the chat is not allowed
    """
    return triage_snooze(chat_jid, until)


@mcp.tool(annotations=_writes("Purge cached media", destructive=True, idempotent=True, open_world=True))
@tool_errors
@mutating_tool
def purge_media(
    items: list[dict[str, str]] | None = None,
    chat_jid: str = "",
    older_than_days: int = 0,
    min_bytes: int = 0,
    media_type: str = "",
    dry_run: bool = True,
    summary_only: bool = False,
    cursor: str | None = None,
    scope: str = "",
    include_orphans: bool = False,
) -> dict[str, Any]:
    """Free disk space by dropping cached media bytes; message rows, hashes and notes stay.

    **dry_run defaults to true**: the first call only reports what would be
    removed (files and bytes). Call again with dry_run=false to actually delete.
    Nothing is sent to WhatsApp and no row is touched, so download_media can
    fetch a purged file again later (expired CDN links are recovered through the
    sender's phone). Check get_media_notes / the `notes` field of list_media
    before purging anything marked keep. To remove a message itself use
    delete_message.

    Either name the files (`items`) or describe them (any of chat_jid,
    older_than_days, min_bytes, media_type); the bridge caps one call at 500
    files. Explicit requests accept at most 1000 named items; use criteria for
    bulk work. Only cached files count in either form. For criteria, continue with
    cursor=next_cursor while truncated is true, retaining the same filters.
    The cursor advances even when a bounded scan finds no cached files.
    remaining=-1 means the unexamined cached count is unknown; no tail scan is
    done to count it. A dry run previews the real call with the SAME input cursor:
    use its output cursor only after the corresponding real call.
    `truncated` is false when a call removed nothing because removals failed.

    Args:
        items: Explicit list of {"message_id", "chat_jid"} (from list_media)
        chat_jid: Criteria form: only this chat
        older_than_days: Criteria form: only media older than N days
        min_bytes: Criteria form: only files at least this large
        media_type: Criteria form: image | video | audio | document | sticker
        dry_run: true (default) reports without deleting; false deletes
        summary_only: true leaves `items` out and returns only the totals (use it
            on criteria calls that match hundreds of files)
        cursor: Criteria continuation returned as next_cursor; empty starts at the beginning
        scope: "status" purges the entire status feed in one call, regardless of the
            conversation allow-list; omit all other filters. Tool/read-only policy still applies.
        include_orphans: With scope=status, also remove generated cached files with no row;
            these are reported separately and cannot be fetched again from the archive.

    Returns:
        {"dry_run", "message", "matched", "purged_files", "purged_bytes", "truncated",
         "remaining", "next_cursor", "examined", "scan_truncated", "unreachable", "failed",
         "items": [{message_id, chat_jid, purged, bytes, file, reason}]} where reason explains
        skipped entries (not cached, not a media message, message not found, denied chat);
        `items` is absent with summary_only. `matched` is the number of files this call
        selected, in both forms. Criteria remaining is -1 while an unexamined tail
        may exist, 0 at the end; items remaining counts unexamined named entries.
        `unreachable` counts the rows whose path the purge cannot touch (drop summary_only
        to see which) and `failed` the selected files it could not remove
    """
    return whatsapp_purge_media(
        items=items,
        chat_jid=chat_jid,
        older_than_days=older_than_days,
        min_bytes=min_bytes,
        media_type=media_type,
        dry_run=dry_run,
        summary_only=summary_only,
        cursor=cursor,
        scope=scope,
        include_orphans=include_orphans,
    )


@mcp.tool(annotations=_writes("Download media", destructive=True, idempotent=True, open_world=True))
@tool_errors
@untrusted_content
def download_media(chat_jid: str, message_id: str) -> dict[str, Any]:
    """Fetch a message's media and return its server path or cached media identifier.

    With S3 storage, file_path is a whatsapp://media/<chat>/<message> identifier:
    read_media and transcribe_audio fetch through the bridge. At the cache quota,
    cached is false with reason "quota"; read_media streams without caching.

    With local storage, `file_path` is a path on this server, not on yours: it is
    only useful to a client that shares that filesystem (a stdio server on your
    laptop). Over a network transport, **call read_media instead** — it returns the
    bytes themselves: images as image content, text as text, and everything else as
    a resource carrying the file's real MIME type.
    For transcribe_audio with S3, pass chat_jid/message_id; its file_path alternative
    accepts local paths, so do not pass the media identifier there.

    The response carries the file's `sha256` and the `notes` you already recorded
    for it. When `notes` is empty, this file has never been interpreted: read it
    (read_media, or transcribe_audio for voice notes) and then record what it
    is with annotate_media(sha256, "summary", ...) — the next time it turns up,
    in this chat or any other, the note comes back for free.

    WhatsApp media expires from its CDN after a few days, and the bridge then asks
    the sender's phone to re-upload it. When that phone answers that it no longer
    has the file — or when the message was stored without the CDN fields a
    download needs — this fails with `media_unavailable`: that file is gone for
    good, so do not retry it. `media_refused` means this row cannot safely name a
    cache file: it is recorded per message, so other copies remain usable.
    list_media shows the dated refusal; clear_media_refusal allows another try
    after the bridge's path rule changes. Retry `bridge_unavailable` later.
    `media_retry_backoff` means the sender's phone was asked for this file recently
    and did not deliver it; the bridge will not ask again before `retry_after_s`
    seconds, so do not retry sooner — each retry is a request to that phone.
    If `media_unavailable` names an expired legacy link on a row missing its direct
    path, call request_history(chat_jid, before_message_id=<id>) then download_media
    after the replay arrives. The phone decides whether it re-delivers the locator;
    otherwise ask for the file again.

    Args:
        chat_jid: The JID of the chat containing the message
        message_id: The ID of the message containing the media

    Returns:
        {"success": true, "message", "file_path" (local path or media identifier),
        "sha256" (null when the row has no hash), "notes": {key: value}}. S3 adds
        "cached" and, for an uncached quota stream, "reason": "quota".
    """
    file_path = whatsapp_download_media(message_id, chat_jid)

    import media_remote

    cache_status = {}
    if file_path and media_remote.enabled():
        cached = media_remote.lookup(chat_jid, message_id) is not None
        cache_status = {"cached": cached, **({"reason": "quota"} if not cached else {})}

    if file_path:
        return {
            "success": True,
            "message": "Media downloaded successfully",
            "file_path": file_path,
            **cache_status,
            **whatsapp_media_notes_for_message(chat_jid, message_id),
        }
    raise ToolError("internal", "Bridge reported success without a file path")


@mcp.tool(annotations=_reads("Read media", open_world=True))
@content_tool
@tool_errors
@untrusted_content
def read_media(
    chat_jid: str,
    message_id: str,
    max_bytes: int = 0,
    as_text: bool = False,
    max_pages: int = 0,
    max_edge: int = DEFAULT_MAX_EDGE,
    quality: int = DEFAULT_QUALITY,
    as_images: bool = False,
    first_page: int = 1,
    as_base64: bool = False,
    offset: int = 0,
    length: int = DEFAULT_CHUNK_BYTES,
) -> list[ContentBlock]:
    """Read the media of a WhatsApp message: the bytes come back, not a path.

    This is how you actually look at a photo, and it works over any transport —
    download_media only hands back a path on the server's own filesystem.

    **To save the original file on another machine, use as_base64=True.** The
    first block is plain base64 TEXT (even if your client drops resource blobs),
    followed by JSON with total_size, offset, returned_length, next_offset,
    sha256 (the whole file) and chunk_sha256. Start at offset=0, decode the first
    block, verify chunk_sha256, and append the decoded bytes in offset order.
    Repeat with offset=next_offset until next_offset is null, then verify the
    assembled file's SHA256 against sha256 and list_media.sha256. length defaults
    to 1 MiB and must be 1..4194304 bytes; lower it for clients with small response
    limits. This mode works for any file size and type, returns original bytes
    without conversion, and cannot be combined with as_text or as_images.
    max_bytes and rendering options do not apply; length bounds each chunk.

    What you get back:
      - an image (photo, sticker, and also TIFF, BMP, HEIC) as image content you
        can see directly, from a file up to 16 MB;
      - a text-ish file (.txt, .csv, .json, .md) as text, up to 1 MB;
      - a voice note or audio file as audio content, up to 2 MB — but prefer
        transcribe_audio, which gives you text you can actually read;
      - anything else (PDF, DOCX, video, archives) as an embedded resource
        carrying the file's real MIME type, up to 2 MB, so a client that knows
        that type can hand it to you as a document. A text block before it
        names the type, size and sha256: if the content after it is garbled
        or does not hash to that sha256, read it again with as_text=True or
        as_base64=True. The operator may have configured base64 chunks or
        extracted text in place of the resource; the first block says which.

    **Images are prepared for you**: resized to fit `max_edge` (default 1568 px on
    the long edge, never upscaled), turned upright from the camera's EXIF tag,
    stripped of metadata (GPS, serial numbers) and re-encoded as JPEG at `quality`
    — PNG when the image has transparency, first frame only for an animation. You
    see the same picture for a small fraction of the payload, and a 6 MB phone
    photo stops failing at the client. An image that needs none of that travels
    unchanged: a sticker or an icon under 1 MB, already small enough, upright and
    carrying no metadata. Pass `max_edge=0` when the detail matters (small print
    on a receipt, a document photographed from far away) and the stored bytes come
    back untouched — for a TIFF, BMP or HEIC that means a resource block instead,
    since no client renders those. The file on the server is never modified.

    **For a document, pass as_text=True**: a PDF, DOCX or XLSX is then read here and
    comes back as text — a few dozen KB instead of megabytes of a blob you cannot
    decode, and the file itself may be far larger than the byte limits above. One
    block per page, table or sheet, in reading order, with `--- page 3 of 40 ---`
    markers; `max_pages` (default 20) says how many.

    **For a scanned document, pass as_images=True**: the PDF's pages are rendered
    here and come back as pictures, one per page behind a
    `--- page 3 of 40 (rendered image) ---` marker, so you can read paper somebody
    photographed. There is no OCR on this server, so this is the only way to read a
    scan — `as_text` will tell you it found no text layer, and that is the signal to
    call again with `as_images=True`. Only `max_pages` pages come back at a time
    (5 by default, 20 at most, and less if they are heavy); `first_page` walks the
    rest, and the answer tells you which page to ask for next when there is more.

    **Try as_text first for any PDF.** A page of real text is a few KB as text and
    a few hundred as a picture, the words are exact instead of read off pixels, and
    40 pages fit in one answer where 5 images do not. Use `as_images` when `as_text`
    came back saying the PDF is a scan, or when the layout itself is the content (a
    form, a stamped receipt, a signature). The two cannot be combined.

    The last block is always JSON with {"sha256", "mime", "bytes", "truncated", "notes"}:
    if `notes` is empty nobody has interpreted this file yet, so write what you saw
    back with annotate_media(sha256, "summary", ...) — keyed by content hash, it
    comes back for free every time the file turns up again. It also carries
    `resource_link` — the same file as an MCP resource, `whatsapp://media/...`, for a
    client that fetches bytes itself — whenever a resource read of it would succeed.
    For an image it also carries `width`, `height`, `resized`, the file's own
    `original_bytes` / `original_mime`, and `original_frames` when an animation was
    flattened; `mime` and `bytes` describe what you got.

    A file above the applicable limit fails with `too_large` reporting its real size;
    lower `max_bytes` yourself when your client cannot hold that much. A file that is
    not cached yet is fetched through the bridge first, unless the archive already
    knows it is over the limit — and where download_media is disabled that fetch is
    refused with `denied`, so only media already in the store can be read.
    `media_retry_backoff` means the sender's phone was asked for the file recently
    and did not deliver it: do not retry before `retry_after_s` seconds.
    If `media_unavailable` names an expired legacy link on a row missing its direct
    path, call request_history(chat_jid, before_message_id=<id>) then download_media
    after the replay arrives. The phone decides whether it re-delivers the locator;
    otherwise ask for the file again.

    Args:
        chat_jid: JID of the chat containing the message
        message_id: ID of the message whose media to read
        max_bytes: Refuse anything larger than this (0 = the per-type limit above,
                   which is also the ceiling: a larger value does not raise it)
        as_text: Extract the text of a PDF/DOCX/XLSX instead of returning its bytes
        max_pages: How many pages to read: with as_text, pages/tables/sheets (default 20);
                   with as_images, pages to render (default 5, at most 20)
        max_edge: Longest edge in pixels for an image (default 1568; 0 = the stored
                  bytes, unresized and unconverted)
        quality: JPEG quality when an image is re-encoded, 1-100 (default 85)
        as_images: Render a PDF's pages as images instead of returning its bytes
        first_page: With as_images, the page to start at, counting from 1 (default 1)
        as_base64: Return an original byte range as base64 text, then JSON metadata
        offset: With as_base64, zero-based byte offset (0 through total_size)
        length: With as_base64, bytes requested (default 1048576, maximum 4194304)

    Returns:
        A list of content blocks: for a document returned whole (PDF, DOCX, video,
        archive) first a text block with its type, size and sha256, then the file
        (or its text, or its pages), then the JSON metadata block, which carries `pages_total` and `truncated` with as_text (plus
        `pages_failed` for PDF pages whose text could not be extracted; read those
        with as_images, and `pages_missing` for unresolved page-tree references),
        and those plus `first_page`, `pages_rendered`, `image_bytes`
        and (for a page the renderer could not draw) `pages_failed` with as_images.
    """
    return media_read_bytes(
        chat_jid,
        message_id,
        max_bytes=max_bytes,
        as_text=as_text,
        max_pages=max_pages,
        max_edge=max_edge,
        quality=quality,
        as_images=as_images,
        first_page=first_page,
        as_base64=as_base64,
        offset=offset,
        length=length,
    )


def _store_transcript(sha256: str, result: dict[str, Any]) -> bool:
    """Write a fresh transcript to notes.db; a refused write never fails the call."""
    try:
        notes_store_transcript(sha256, result)
    except ToolError as exc:
        logging.getLogger("whatsapp_mcp").warning("transcribe_audio: could not cache transcript: %s", exc)
        return False
    return True


def _stored_transcript_notes(chat_jid: str, message_id: str) -> dict[str, Any]:
    """The message's hash and notes, or an empty answer when the archive cannot be read.

    The cache is an optimisation: a database that will not open must not stop a
    transcription that would otherwise work.
    """
    try:
        return whatsapp_media_notes_for_message(chat_jid, message_id)
    except ToolError as exc:
        logging.getLogger("whatsapp_mcp").warning("transcribe_audio: no transcript cache for this message: %s", exc)
        return {"sha256": None, "notes": {}}


def _audio_to_transcribe(chat_jid: str, message_id: str) -> str:
    """The local file for a voice note: fetched through the bridge, or the cached copy.

    The bridge answers /api/download from its own cache when the bytes are
    already there, which is why this normally asks for every message. That
    request is what `download_media` does, so a policy that does not offer that
    tool gets the cached file or a refusal instead (issue #350).
    """
    if not offers_download():
        return media_cached_only_path(chat_jid, message_id, "transcribe_audio")
    downloaded = whatsapp_download_media(message_id, chat_jid)
    if not downloaded:
        raise ToolError("internal", "Failed to download media for transcription")
    return downloaded


def _chat_context_prompt(chat_jid: str, message_id: str, config: Any) -> str | None:
    """Bounded same-chat glossary for local whisper.cpp only; never for remote HTTP."""
    if getattr(config, "provider", "whisper_cpp") != "whisper_cpp":
        return None
    try:
        messages = whatsapp_transcription_context_messages(
            chat_jid,
            message_id,
            before=CHAT_CONTEXT_BEFORE,
            after=CHAT_CONTEXT_AFTER,
        )
    except ToolError as exc:
        if exc.code in ("denied", "invalid_argument"):
            raise
        logging.getLogger("whatsapp_mcp").warning("transcribe_audio: could not load chat context: %s", exc)
        return None
    return extract_chat_glossary(messages) or None


@mcp.tool(annotations=_writes("Transcribe audio", destructive=True, idempotent=False, open_world=True))
@tool_errors
@untrusted_content
def transcribe_audio(
    chat_jid: str = "",
    message_id: str = "",
    file_path: str = "",
    language: str = "",
    force: bool = False,
    use_chat_context: bool = False,
) -> dict[str, Any]:
    """Transcribe a WhatsApp voice note (or any audio file) to text with local whisper.cpp (default) or the configured HTTP provider.

    Pass either message_id + chat_jid (the audio is downloaded via the bridge first;
    where download_media is disabled only a voice note already in the store can be
    transcribed, anything else fails with `denied`) or an absolute file_path that is
    already on disk inside the store or WHATSAPP_MEDIA_ROOTS (symlinks resolved).
    Configure WHISPER_URL or WHISPER_BIN + WHISPER_MODEL for
    whisper.cpp, or opt in with WHATSAPP_TRANSCRIPTION_PROVIDER=openai_compatible
    and WHATSAPP_TRANSCRIPTION_URL/MODEL. A remote HTTP provider receives only
    reencoded, metadata-free Opus audio under one whole-file WHISPER_TIMEOUT_S budget
    as a third-party processor; redirects and automatic fallbacks are disabled.
    **bridge_status().transcription_configured says whether this
    deployment has one** (bridge_status(detail=true).whisper adds whether it answers,
    where detail is allowed): with false every call here fails, so check once
    instead of failing per file.
    A download failing with `media_retry_backoff` means the sender's phone was asked
    for the file recently and did not deliver it: do not retry before `retry_after_s`.

    **The result is cached in notes.db**, keyed by the file's sha256, under the keys
    transcript / transcript_lang / transcript_backend. Asking again for the same
    voice note returns the stored text (`cached: true`) without downloading the file
    or running whisper; pass force=True to transcribe again and overwrite. The cache
    survives purge_media, re-downloads and the same audio forwarded into other chats,
    and list_messages(include_transcripts=True) reads it back in bulk.

    Set use_chat_context=True with chat_jid and message_id to pass a bounded glossary
    of likely proper names and acronyms from nearby active text messages in the same
    chat to local whisper.cpp (`WHISPER_URL` `prompt` form field or `WHISPER_BIN`
    `--prompt`). It honours `WHATSAPP_ALLOWED_CHATS` and allowed phone/LID twins,
    excludes revoked rows, phone-deleted rows, non-text media, reactions, poll votes
    and generated transcripts, never sends chat context to remote `openai_compatible`
    providers, and redacts the glossary from error messages. With `WHISPER_BIN`, the
    glossary appears in local process arguments; on both local backends, a prompt may
    bias transcription.

    Args:
        chat_jid: JID of the chat containing the message
        message_id: ID of the audio/voice message to transcribe
        file_path: Alternative to message_id/chat_jid: audio inside the store or media roots.
                   A file transcribed this way has no message row, so it is not cached.
        language: ISO-639-1 code; default WHISPER_LANGUAGE (pt) or WHATSAPP_TRANSCRIPTION_LANGUAGE (auto)
        force: Re-run whisper even when a transcript is stored, and replace it
        use_chat_context: Pass a short same-chat glossary of likely proper names and acronyms to local
                          whisper.cpp (`WHISPER_URL` or `WHISPER_BIN`). Requires chat_jid and message_id;
                          ignored on remote `openai_compatible` providers.

    Returns:
        {"success", "text", "language", "backend", "file_path", "sha256", "cached" (answered
        from notes.db), "stored" (this run wrote the transcript)}. When the note is worth
        summarising, add your own annotate_media(sha256, "summary", ...) on top.
    """
    if use_chat_context and (not chat_jid.strip() or not message_id.strip()):
        raise ToolError("invalid_argument", "use_chat_context requires chat_jid and message_id")
    sha256: str | None = None
    if file_path:
        file_path = confine_audio_path(file_path)
    if message_id and chat_jid:
        stored_notes = _stored_transcript_notes(chat_jid, message_id)
        sha256 = stored_notes["sha256"]
        cached_text = stored_notes["notes"].get(TRANSCRIPT_KEY)
        if cached_text and not force and not file_path:
            if use_chat_context:
                whatsapp_require_allowed(chat_jid)
            try:
                duration = float(stored_notes["notes"].get("duration_s", ""))
                if not math.isfinite(duration) or duration < 0:
                    duration = None
            except (ValueError, TypeError):
                duration = None
            return {
                "success": True,
                "cached": True,
                "stored": False,
                "sha256": sha256,
                "file_path": None,
                "text": cached_text,
                "language": stored_notes["notes"].get(TRANSCRIPT_LANG_KEY),
                "backend": stored_notes["notes"].get(TRANSCRIPT_BACKEND_KEY),
                "duration_s": duration,
                "provider": stored_notes["notes"].get("transcript_provider"),
                "model": stored_notes["notes"].get("transcript_model"),
            }
    if not file_path:
        if not message_id or not chat_jid:
            raise ToolError("invalid_argument", "Provide chat_jid and message_id, or file_path")
        file_path = _audio_to_transcribe(chat_jid, message_id)
    elif use_chat_context:
        whatsapp_require_allowed(chat_jid)
    try:
        import media_remote

        config = load_whisper_config()
        prompt = _chat_context_prompt(chat_jid, message_id, config) if use_chat_context else None
        with media_remote.local_file(file_path, 256 * 1024 * 1024, sha256, cache_only=not offers_download()) as local:
            if prompt:
                result = transcribe_file(local, language=language or None, config=config, prompt=prompt)
            else:
                result = transcribe_file(local, language=language or None, config=config)
    except FileNotFoundError as exc:
        raise ToolError("not_found", str(exc), file_path=file_path) from exc
    except TranscriptionError as exc:
        raise ToolError("internal", str(exc), file_path=file_path) from exc
    stored = bool(sha256 and (result.get("text") or "").strip()) and _store_transcript(sha256 or "", result)
    return {"success": True, "cached": False, "stored": stored, "sha256": sha256, "file_path": file_path, **result}


def shutdown_handler(signum, frame):
    """Exit the stdio server immediately on SIGINT/SIGTERM without finalization.

    The MCP stdio transport reads stdin in a worker thread holding the stdin
    buffer lock; sys.exit triggers interpreter finalization while that lock is
    held and can abort with Fatal Python error: _enter_buffered_busy (SIGABRT).
    """
    os._exit(0)


def _http_shutdown_handler(signum, frame):
    """Exit cleanly after uvicorn re-raises a captured SIGINT/SIGTERM.

    uvicorn.Server.capture_signals() restores the prior handler and re-raises
    the signal after graceful shutdown. Raising SystemExit(0) lets finally
    blocks (such as Unix socket cleanup) run and exits with status 0.
    """
    sys.exit(0)


def _run_stdio() -> None:
    """Run the stdio transport with event-loop signal handlers on POSIX.

    loop.add_signal_handler installs Python's wakeup fd so SIGINT/SIGTERM
    delivered to a worker thread wakes epoll_wait instead of hanging.
    Platforms without add_signal_handler (Windows) keep shutdown_handler.
    """

    async def _serve() -> None:
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGINT, signal.SIGTERM):
            with suppress(NotImplementedError):
                loop.add_signal_handler(sig, os._exit, 0)
        await mcp.run_stdio_async()

    anyio.run(_serve)


def build_http_app(
    server: MCPServer,
    transport: str,
    token: str | None,
    rate_limit_per_minute: int | None = None,
    upload_max_bytes: int = 64 * 1024 * 1024,
    trusted_proxies: ProxyNetworks = (),
    session_idle_timeout: float | None = DEFAULT_SESSION_IDLE_TIMEOUT_S,
    **app_kwargs: Any,
):
    """Build the ASGI app for the http/sse transports.

    Mirrors what MCPServer.run(transport=...) does internally, but returns the app so
    our middleware can sit in front of the SDK's own DNS-rebinding middleware:
    rate limit (outermost, throttles credential guessing too) → bearer auth → SDK.
    """
    # Share the SDK's loopback defaults with the raw upload route. Custom routes
    # do not pass through the SDK transport's Host/Origin validator or body cap.
    security = app_kwargs["transport_security"] = app_kwargs.get("transport_security") or build_transport_security(
        app_kwargs.get("host", "127.0.0.1"), None
    )
    oauth = load_oauth_config()
    verifier = OAuthTokenVerifier(oauth, token) if oauth else None
    if oauth and verifier:
        server.settings.auth = oauth.auth_settings()
        server._token_verifier = verifier
    if transport == "sse":
        app = server.sse_app(**app_kwargs)
    else:
        app_kwargs["session_idle_timeout"] = session_idle_timeout
        app_kwargs.setdefault("max_sessions", DEFAULT_MAX_SESSIONS)
        app = server.streamable_http_app(**app_kwargs)
        install_idle_session_eviction(server._lowlevel_server.session_manager)
    sdk_app = app
    if verifier:
        from operator_admin import AuthenticatedCalls

        app = AuthenticatedCalls(app)
    app = UploadApp(app, security, upload_max_bytes)
    if verifier:
        oauth_middleware = OAuthMiddleware(
            app,
            verifier,
            resolve_rate_limit(None, True) if rate_limit_per_minute is None else rate_limit_per_minute,
            app_kwargs.get("max_request_body_size", 4 * 1024 * 1024),
            trusted_proxies,
        )
        # SDK AuthenticationMiddleware -> AuthContextMiddleware -> scope guard
        # -> transport. Check scopes from its principal, including resources.
        sdk_app.user_middleware.append(Middleware(OAuthSDKScopeMiddleware, reject=oauth_middleware._error))
        # Catch native verification failures inside Starlette's error layer,
        # before it turns an authorization-service outage into a plain 500.
        sdk_app.user_middleware.insert(0, Middleware(OAuthSDKAvailabilityMiddleware, reject=oauth_middleware._error))
        app = oauth_middleware
    else:
        app = BearerTokenMiddleware(app, token, runtime_rotation=True)
        app = RuntimeRateLimitMiddleware(app, rate_limit_per_minute, token, trusted_proxies=trusted_proxies)
    app = ForwardedSchemeMiddleware(app, trusted_proxies)
    # Every JSON/SSE response below, including our own 401/429, declares UTF-8 (#758).
    app = Utf8CharsetMiddleware(app)
    if metrics_enabled(os.getenv("WHATSAPP_MCP_METRICS")):
        # Outermost so /metrics answers without the MCP token and counts every
        # response, including 401/429 from the layers below. Its own optional
        # token (WHATSAPP_MCP_METRICS_TOKEN) is for endpoints exposed past the
        # tailnet (Funnel).
        app = MetricsMiddleware(app, token=os.getenv(METRICS_TOKEN_ENV))
    return app


if __name__ == "__main__":
    # Diagnostics go to stderr only: on the stdio transport stdout is the MCP
    # protocol channel. WHATSAPP_MCP_LOG_LEVEL controls verbosity (default INFO).
    _handler = logging.StreamHandler(sys.stderr)
    _handler.setFormatter(log_formatter(os.getenv(JSON_FORMAT_ENV)))
    logging.basicConfig(level=(os.getenv("WHATSAPP_MCP_LOG_LEVEL") or "INFO").upper(), handlers=[_handler], force=True)
    logging.getLogger("whatsapp_mcp").info("whatsapp-mcp-server %s", MCP_VERSION)
    CHAT_POLICY.warn_invalid_entries()
    tighten_existing_artifacts(notes_db_path(), os.path.realpath(export_dir()), upload_dir())

    # Operation-level access control (WHATSAPP_READ_ONLY, WHATSAPP_ALLOW_TOOLS,
    # WHATSAPP_DENY_TOOLS; tool_policy.py). Keep the full registration so a
    # runtime clear can restore a tool; list and call guards read one snapshot
    # before every operation. A value we cannot parse — an unreadable
    # boolean or a tool name that does not exist — stops the process rather than
    # running with a policy the operator did not mean.
    try:
        _tool_policy = load_tool_policy()
        _tool_policy.validate(registered_tool_names(mcp))
        # Read here only to reject a value we cannot parse before serving; the
        # tools themselves consult the environment per call (untrusted.py).
        _wrap_untrusted = parse_wrap_env(os.getenv(WRAP_ENV))
        _media_inline = parse_inline_env(os.getenv(INLINE_ENV))
        _status_detail_allowed()
        parse_disabled_tools_hint(os.getenv(DISABLED_TOOLS_HINT_ENV))
        whatsapp.parse_owner_users(os.getenv("WHATSAPP_OWNER_JIDS"))
        import runtime_settings

        runtime_settings.capture_environment()
    except ValueError as exc:
        raise SystemExit(str(exc)) from None
    install_runtime_tool_policy(mcp, _tool_policy)
    _removed_tools = sorted(name for name in registered_tool_names(mcp) if not _tool_policy.allows(name))
    logging.getLogger("whatsapp_mcp").info("%s", _tool_policy.summary(_removed_tools))
    logging.getLogger("whatsapp_mcp").info(
        "%s=%s: message content, names and notes %s",
        WRAP_ENV,
        "1" if _wrap_untrusted else "0",
        "wrapped in <untrusted> delimiters" if _wrap_untrusted else "returned as-is (tool descriptions warn)",
    )
    logging.getLogger("whatsapp_mcp").info("%s=%s: shape of documents read_media returns", INLINE_ENV, _media_inline)

    # Opt-in background transcription (TRANSCRIBE_ON_INGEST). Started before any
    # transport so it runs on stdio and http alike; it is a daemon thread that
    # only reads messages.db and writes notes.db, so it never delays a tool call
    # or a shutdown. Off unless asked for: whisper costs CPU on this machine.
    try:
        install_ingest_worker()
    except ValueError as exc:
        raise SystemExit(str(exc)) from None

    # Capture before any await — os.getppid() is dynamic.
    parent_pid = os.getppid()
    # Register graceful handlers up front for startup and http/sse transports;
    # the stdio branch overrides them with immediate os._exit(0).
    signal.signal(signal.SIGINT, _http_shutdown_handler)
    signal.signal(signal.SIGTERM, _http_shutdown_handler)

    # Resolve the transport first: host/port are only used (and validated) for the
    # network transports, so a bad WHATSAPP_MCP_PORT can't break a stdio launch.
    # The localhost default keeps a remote server unreachable until explicitly opened up.
    try:
        transport = resolve_transport(os.getenv("WHATSAPP_MCP_TRANSPORT"))
        socket_path = resolve_socket(
            os.getenv("WHATSAPP_MCP_SOCKET"),
            str(Path(whatsapp.MESSAGES_DB_PATH).parent),
            os.pathsep.join((whatsapp._DEFAULT_BRIDGE_STORE_DIR, os.getenv("WHATSAPP_MEDIA_ROOTS") or "")),
        )
        if transport == "stdio":
            if socket_path:
                raise ValueError("WHATSAPP_MCP_SOCKET requires http or sse transport")
            signal.signal(signal.SIGINT, shutdown_handler)
            signal.signal(signal.SIGTERM, shutdown_handler)
            install_stdio_parent_watchdog("WHATSAPP_PARENT_WATCHDOG_S", parent_pid=parent_pid)
            _run_stdio()
            for stream in (sys.stdout, sys.stderr):
                if stream is not None:
                    with suppress(OSError, ValueError):
                        stream.flush()
            os._exit(0)

        host = resolve_host(os.getenv("WHATSAPP_MCP_HOST"))
        port = resolve_port(os.getenv("WHATSAPP_MCP_PORT"))
        session_idle_timeout = (
            resolve_session_idle_timeout(os.getenv("WHATSAPP_MCP_SESSION_IDLE_TIMEOUT_S"))
            if transport == "streamable-http"
            else None
        )
        # Explicit WHATSAPP_MCP_TOKEN wins; a non-loopback bind without one reuses
        # the bridge token so the deployment has a single secret to manage.
        token, token_source = resolve_http_token(
            os.getenv("WHATSAPP_MCP_TOKEN"), "unix" if socket_path else host, whatsapp_read_bridge_token
        )
        oauth_config = load_oauth_config()
        if socket_path and token is None and oauth_config is None:
            raise ValueError("WHATSAPP_MCP_SOCKET requires MCP or bridge bearer authentication")
        if oauth_config:
            OAuthTokenVerifier.validate_static_token(token)
        rate_limit = resolve_rate_limit(
            os.getenv("WHATSAPP_MCP_RATE_LIMIT"), token is not None or oauth_config is not None
        )
        trusted_proxies = resolve_trusted_proxies(os.getenv("WHATSAPP_MCP_TRUSTED_PROXIES"))
        upload_max_bytes = resolve_upload_max_bytes(os.getenv("WHATSAPP_MCP_UPLOAD_MAX_BYTES"))
        app_kwargs: dict[str, Any] = {
            "host": host,
            "max_request_body_size": resolve_max_body_bytes(os.getenv("WHATSAPP_MCP_MAX_BODY_BYTES")),
        }
        # The SDK enables a loopback-only Host allow-list when bound to loopback
        # and none otherwise; WHATSAPP_MCP_ALLOWED_HOSTS lets an operator keep
        # DNS-rebinding protection on for a non-loopback bind.
        security = build_transport_security(
            host,
            os.getenv("WHATSAPP_MCP_ALLOWED_HOSTS"),
            os.getenv("WHATSAPP_MCP_ALLOWED_ORIGINS"),
        )
        app_kwargs["transport_security"] = security
        if not security.enable_dns_rebinding_protection:
            print(
                "WARNING: accepting any Host header (no WHATSAPP_MCP_ALLOWED_HOSTS set); "
                "set it to the hostname(s) clients use to keep DNS-rebinding protection on",
                file=sys.stderr,
            )
        if token is None and token_source == "none" and oauth_config is None:
            print(
                "WARNING: no WHATSAPP_MCP_TOKEN set and no bridge token found; anyone who can reach "
                "this port can read and send WhatsApp messages. Set a token or keep the listener "
                "tailnet/loopback-only.",
                file=sys.stderr,
            )
        from operator_admin import install_admin

        install_admin(transport, port)
        # stdout is reserved for the protocol on stdio; log startup to stderr.
        auth_state = f"bearer token required, from {token_source}" if token else f"no auth ({token_source})"
        if oauth_config:
            auth_state = "OAuth resource server" + (f"; static bearer from {token_source}" if token else "")
        limit_state = f"{rate_limit} req/min per client" if rate_limit else "no rate limit"
        print(
            f"WhatsApp MCP server listening on {host}:{port} via {transport} ({auth_state}; {limit_state})",
            file=sys.stderr,
        )

        run_http_listeners(
            build_http_app(
                mcp,
                transport,
                token,
                rate_limit_per_minute=rate_limit if (os.getenv("WHATSAPP_MCP_RATE_LIMIT") or "").strip() else None,
                upload_max_bytes=upload_max_bytes,
                trusted_proxies=trusted_proxies,
                session_idle_timeout=session_idle_timeout,
                **app_kwargs,
            ),
            host=host,
            port=port,
            socket_path=socket_path,
        )
    except ValueError as exc:
        raise SystemExit(str(exc)) from None
