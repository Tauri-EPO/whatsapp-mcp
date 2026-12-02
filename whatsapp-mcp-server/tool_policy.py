"""Operation-level access control (read-only mode, per-tool allow/deny).

``WHATSAPP_ALLOWED_CHATS`` (chat_policy.py) restricts *which chats* an agent may
touch. This module restricts *what it may do*. ``WHATSAPP_READ_ONLY=1`` turns the
server into a read-and-draft deployment: every tool with an external side effect
is removed from ``tools/list`` — so the model never sees it — and refuses with the
standard ``denied`` envelope if it is called anyway.

Two more knobs cut finer, by tool name:

- ``WHATSAPP_DENY_TOOLS=delete_message,leave_group`` — never offer these.
- ``WHATSAPP_ALLOW_TOOLS=list_messages,search_contacts,send_reaction`` — offer
  *only* these (an allow-list over every tool, reads included).

The three filters only ever remove capability: deny wins over allow, and
read-only wins over both, so ``WHATSAPP_ALLOW_TOOLS=send_message`` cannot switch
sending back on while read-only is set. Unknown tool names are a startup error
listing the valid ones — a typo in an allow-list must not silently widen it.

That is the right default whenever the agent reads attacker-controlled text
(any group, any forwarded message): a prompt injection can then ask for a send,
but there is nothing to call. The bridge enforces all three variables on its
mutating REST endpoints (403, whatsapp-bridge/read_only.go and tool_policy.go,
which maps each tool name to the endpoint it calls) as a second line of defence,
so a bug or a bypass on this side still cannot reach WhatsApp.

Which tools count as mutating is not a list maintained by hand: the
``@mutating_tool`` decorator in main.py registers each one, so a new tool is
either decorated (and covered) or it is not (and stays readable).

Deliberately *not* mutating:

- ``download_media`` / ``read_media`` / ``transcribe_audio`` — fetch and read;
  they only write to the local media cache. Naming ``download_media`` in a list
  still binds the other two: both fetch an uncached file through the endpoint
  ``download_media`` calls, so ``offers_download()`` gates that implicit fetch
  and the tools fall back to what the store already holds (issue #350).
- ``annotate_media`` and ``annotate`` — write notes.db, which is local MCP-owned
  state, never WhatsApp. A read-only assistant still needs somewhere to keep its
  own notes; a triage pass that cannot record what it concluded is the failure
  issue #286 describes.

Deliberately mutating even though it reads:

- ``get_group_invite_link`` — it only reads the current link (its MCP annotation
  says ``readOnlyHint``), but a link is group access that can be leaked, so
  read-only mode still blocks it. Revoking the link moved to its own tool,
  ``reset_group_invite_link`` (issue #851); naming ``get_group_invite_link`` in an
  allow or deny list still binds it (``IMPLIED_BY``), so a list written before
  the split keeps exactly the power it had.

A hidden tool is still discoverable (issue #885): ``disabled_tools`` names every
tool the caller is not offered and the filter that removed it, for the
``list_disabled_tools`` tool, and ``note_disabled_mentions`` marks a description
that cites one, so a client stops concluding the server lacks the feature.
Neither makes anything callable.
"""

from __future__ import annotations

import functools
import os
import re
import sqlite3
from collections.abc import Callable, Collection, Mapping, Sequence
from dataclasses import dataclass, field, replace
from typing import Any, Protocol

from mcp.server.auth.middleware.auth_context import get_access_token

from errors import ToolError

READ_ONLY_ENV = "WHATSAPP_READ_ONLY"
ALLOW_TOOLS_ENV = "WHATSAPP_ALLOW_TOOLS"
DENY_TOOLS_ENV = "WHATSAPP_DENY_TOOLS"
DISABLED_TOOLS_HINT_ENV = "WHATSAPP_DISABLED_TOOLS_HINT"

# The operator's note travels in every list_disabled_tools answer: one short
# paragraph, not a document.
DISABLED_TOOLS_HINT_MAX_CHARS = 500

# The tool that explains a hidden one; descriptions point at it while it is offered.
DISABLED_TOOLS_TOOL = "list_disabled_tools"

_TRUE = ("1", "true", "yes", "on")
_FALSE = ("0", "false", "no", "off")

# The tool every implicit fetch is: read_media, transcribe_audio and the ingest
# worker all reach the bridge's /api/download, the endpoint download_media
# calls. Named once here so the three ask the same question.
DOWNLOAD_TOOL = "download_media"

# Populated by @mutating_tool at import time; see module docstring.
_MUTATING: set[str] = set()

# A tool split off another one -> the older name. The older name in an allow or
# deny list also allows or denies the split-off tool, so the split never widens
# or narrows a list written before it (issue #851). The bridge mirrors this map
# (toolImpliedBy in whatsapp-bridge/tool_policy.go).
IMPLIED_BY: dict[str, str] = {"reset_group_invite_link": "get_group_invite_link"}


def parse_bool_env(raw: str | None, var: str) -> bool:
    """Strict boolean parse: unset is False, anything unrecognised is an error.

    A security switch must not silently fall back to "off" because it was spelled
    ``WHATSAPP_READ_ONLY=treu``.
    """
    value = (raw or "").strip().lower()
    if not value:
        return False
    if value in _TRUE:
        return True
    if value in _FALSE:
        return False
    raise ValueError(f"{var}={raw!r} is not a boolean; use one of {', '.join(_TRUE + _FALSE)}")


def parse_tool_list(raw: str | None) -> frozenset[str]:
    """Comma-separated tool names; empty entries ignored. Validation is separate."""
    return frozenset(item.strip() for item in (raw or "").split(",") if item.strip())


@dataclass(frozen=True)
class ToolPolicy:
    """Which tools this process offers.

    Each field only removes capability: ``deny`` wins over ``allow``, and
    ``read_only`` wins over both.
    """

    read_only: bool = False
    allow: frozenset[str] = frozenset()
    deny: frozenset[str] = frozenset()
    allow_source: str = field(default=ALLOW_TOOLS_ENV, compare=False)
    deny_sources: Mapping[str, str] = field(default_factory=dict, compare=False)

    def denial_reason(self, name: str) -> str | None:
        """The filter that removes ``name``: "deny", "allow" or "read_only"; None when offered."""
        older = IMPLIED_BY.get(name)
        if name in self.deny or older in self.deny:
            return "deny"
        if self.allow and name not in self.allow and older not in self.allow:
            return "allow"
        if self.read_only and name in _MUTATING:
            return "read_only"
        return None

    def allows(self, name: str) -> bool:
        return self.denial_reason(name) is None

    def blocked(self) -> tuple[str, ...]:
        """Mutating tools blocked by read-only (allow/deny also reach read tools)."""
        return tuple(sorted(name for name in _MUTATING if not self.allows(name)))

    def denial_message(self, name: str) -> str:
        older = IMPLIED_BY.get(name)
        if older in self.deny and name not in self.deny:
            return f"{self.denial_message(older)}, and that also disables {name}"
        # The reason picks the sentence, so the two cannot name different filters:
        # a tool an allow-list admits through its older name is not blamed on it.
        reason = self.denial_reason(name)
        if reason == "deny":
            if name in self.deny_sources:
                return f"{name} is disabled: {self.deny_sources[name]} denies it"
            return f"{name} is disabled: it is listed in {DENY_TOOLS_ENV}"
        if reason == "allow":
            return f"{name} is disabled: {self.allow_source} is set and does not list it"
        return (
            f"{name} is disabled: {READ_ONLY_ENV} is set, so this server may read WhatsApp "
            f"but not act on it. Report the draft to the user and let them send it."
        )

    def validate(self, known: Collection[str]) -> None:
        """Fail closed on a name that is not a tool: a typo must not widen a list.

        ``known`` is what the server has registered (``registered_tool_names``).
        """
        for var, names in ((ALLOW_TOOLS_ENV, self.allow), (DENY_TOOLS_ENV, self.deny)):
            unknown = sorted(names - set(known))
            if unknown:
                raise ValueError(
                    f"{var} lists unknown tool(s): {', '.join(unknown)}. Valid names: {', '.join(sorted(known))}"
                )

    def summary(self, removed: Sequence[str] | None = None) -> str:
        """One line for the startup log; ``removed`` comes from apply_tool_policy."""
        parts: list[str] = []
        parts.append(f"{READ_ONLY_ENV}=1: read-only" if self.read_only else f"{READ_ONLY_ENV} unset")
        if self.allow:
            parts.append(f"{ALLOW_TOOLS_ENV}: {', '.join(sorted(self.allow))}")
        if self.deny:
            parts.append(f"{DENY_TOOLS_ENV}: {', '.join(sorted(self.deny))}")
        state = "; ".join(parts)
        if removed is None:
            removed = self.blocked()
        if not removed:
            return f"Tool policy — {state}; every tool enabled"
        return f"Tool policy — {state}; {len(removed)} tool(s) hidden ({', '.join(removed)})"


def load_tool_policy(env: Mapping[str, str] | None = None) -> ToolPolicy:
    """Build the policy from the environment. Raises ValueError on a bad value."""
    source: Mapping[str, str] = os.environ if env is None else env
    return ToolPolicy(
        read_only=parse_bool_env(source.get(READ_ONLY_ENV), READ_ONLY_ENV),
        allow=parse_tool_list(source.get(ALLOW_TOOLS_ENV)),
        deny=parse_tool_list(source.get(DENY_TOOLS_ENV)),
    )


_active: ToolPolicy | None = None
_runtime = False
_runtime_known: frozenset[str] = frozenset()


def set_active_policy(policy: ToolPolicy | None) -> None:
    """Install the policy the call-time guard checks (None = resolve from env again)."""
    global _active, _runtime
    _active = policy
    _runtime = False


def active_policy() -> ToolPolicy:
    """The policy in force, resolved from the environment on first use.

    ``__main__`` installs the parsed policy at startup and exits on a bad value;
    this fallback matters for an in-process import (tests, embedding), where a
    value we cannot parse means read-only — fail closed.
    """
    global _active
    if _active is None:
        try:
            _active = load_tool_policy()
        except ValueError:
            _active = ToolPolicy(read_only=True)
    policy = _active
    if _runtime:
        import runtime_settings

        try:
            snapshot = runtime_settings.snapshot(require_store=True)
            settings = snapshot["settings"]
            policy = ToolPolicy(
                read_only=_active.read_only,
                allow=frozenset(settings["tools.allow"]["value"]),
                deny=frozenset(settings["tools.deny"]["value"]),
                allow_source=snapshot["allow_source"],
                deny_sources=snapshot["deny_origins"],
            )
            policy.validate(_runtime_known)
        except (OSError, ValueError, sqlite3.Error):
            raise ToolError("denied", "Runtime tool policy unavailable") from None
    access = get_access_token()
    if access and access.claims and not access.claims.get("static"):
        read, send = access.claims.get("read_scope"), access.claims.get("send_scope")
        if read and send:
            policy = replace(policy, read_only=policy.read_only or send not in access.scopes)
    return policy


def install_runtime_tool_policy(server: Any, policy: ToolPolicy) -> None:
    """Retain registered tools so runtime clears can restore their visibility."""
    global _runtime, _runtime_known
    set_active_policy(policy)
    _runtime_known = registered_tool_names(server)
    policy.validate(_runtime_known)
    _runtime = True
    server.runtime_tool_policy = True


def runtime_policy_enabled() -> bool:
    return _runtime


def oauth_allows_tool(name: str) -> bool:
    access = get_access_token()
    if not access or not access.claims or access.claims.get("static"):
        return True
    required = access.claims.get("send_scope" if name in _MUTATING else "read_scope")
    return required is None or required in access.scopes


def oauth_denial_message(name: str) -> str:
    return f"{name} requires an OAuth scope this token does not have"


def parse_disabled_tools_hint(raw: str | None) -> str | None:
    """The operator's note on how a disabled tool gets enabled: text or a URL.

    Whitespace runs, line breaks included, become one space. Longer than
    ``DISABLED_TOOLS_HINT_MAX_CHARS`` is an error rather than a silent cut: half
    an instruction or half a URL is worse than a startup message.
    """
    hint = " ".join((raw or "").split())
    if not hint:
        return None
    if len(hint) > DISABLED_TOOLS_HINT_MAX_CHARS:
        raise ValueError(
            f"{DISABLED_TOOLS_HINT_ENV} has {len(hint)} characters; the limit is {DISABLED_TOOLS_HINT_MAX_CHARS}"
        )
    return hint


def disabled_tools_hint() -> str | None:
    """``WHATSAPP_DISABLED_TOOLS_HINT`` as ``list_disabled_tools`` returns it; None when unset.

    ``__main__`` exits on a value over the limit. An in-process import (tests,
    embedding) that still carries one gets no hint instead of a failing tool.
    """
    try:
        return parse_disabled_tools_hint(os.environ.get(DISABLED_TOOLS_HINT_ENV))
    except ValueError:
        return None


def caller_denial(policy: ToolPolicy, name: str) -> tuple[str, str] | None:
    """Why this caller is refused ``name``: (reason, message); None when it is offered.

    ``policy`` is ``active_policy()``, read once by whoever asks about several
    tools. The reason is "deny", "allow" or "read_only" for the deployment's own
    filters and "oauth_scope" when only this token's scopes are in the way. The
    listing, the call guard and ``list_disabled_tools`` all ask here, so a tool
    is hidden, refused and reported for the same reason.
    """
    reason = policy.denial_reason(name)
    if reason == "read_only" and not (_active is not None and _active.read_only):
        # active_policy() turned read-only on for a token without the send scope.
        reason = "oauth_scope"
    elif reason is None and not oauth_allows_tool(name):
        reason = "oauth_scope"
    if reason is None:
        return None
    return reason, oauth_denial_message(name) if reason == "oauth_scope" else policy.denial_message(name)


def disabled_tools(known: Collection[str], *, enforced: bool) -> list[dict[str, str]]:
    """Every registered tool this caller is refused, with the filter that removed it.

    Name and reason only: the refusal sentence names variables and where a list
    came from, repeats on every row of a read-only server, and is what a direct
    call already returns.

    ``known`` is ``registered_tool_names(server)``; ``enforced`` is the server's
    ``runtime_tool_policy``, set by ``__main__``. With it, or with an OAuth
    token, this is exactly what ``tools/list`` left out. A server imported
    without ``__main__`` (tests, embedding) filters nothing and refuses only
    through ``@mutating_tool``: there a read tool a list names still answers,
    so it is not reported.
    """
    policy = active_policy()
    guarded = enforced or get_access_token() is not None
    out: list[dict[str, str]] = []
    for name in sorted(known):
        denial = caller_denial(policy, name)
        if denial is None or (not guarded and name not in _MUTATING):
            continue
        out.append({"name": name, "reason": denial[0]})
    return out


@functools.lru_cache(maxsize=8)
def _mention_pattern(names: frozenset[str]) -> re.Pattern[str]:
    """Matches one of ``names`` cited in a description.

    A one-word name (annotate, compact, snooze) is also an English word, so it
    only counts written as a call, ``annotate(...)``. Longest first, and never
    inside a longer identifier: delete_message is not cited by
    delete_messages_for_me.
    """

    def alternatives(group: list[str]) -> str:
        return "|".join(re.escape(name) for name in sorted(group, key=lambda name: (-len(name), name)))

    parts: list[str] = []
    compound = [name for name in names if "_" in name]
    if compound:
        parts.append(rf"(?:{alternatives(compound)})(?!\w)")
    single = [name for name in names if "_" not in name]
    if single:
        parts.append(rf"(?:{alternatives(single)})(?=\()")
    return re.compile(rf"(?<![\w.])(?:{'|'.join(parts)})")


@functools.lru_cache(maxsize=512)
def cited_tools(description: str, names: frozenset[str]) -> frozenset[str]:
    """The ``names`` a description cites.

    Cached: descriptions and the registry are fixed once the server runs, and
    scanning every description on each ``tools/list`` cost milliseconds.
    """
    return frozenset(_mention_pattern(names).findall(description))


def note_disabled_mentions(
    description: str | None, hidden: Mapping[str, str], known: frozenset[str], *, pointer: bool
) -> str | None:
    """``description`` plus a closing note naming the hidden tools it cites.

    Unchanged when it cites none. ``hidden`` maps each hidden tool to its
    ``caller_denial`` reason: a tool only this token's scopes hide is not
    switched off on the server, and is said so separately. ``known`` is every
    registered name, hidden or not. ``pointer`` adds where the reason is, and is
    false when ``list_disabled_tools`` is itself hidden.
    """
    if not description or not hidden:
        return description
    cited = sorted(name for name in cited_tools(description, known) if name in hidden)
    switched = [name for name in cited if hidden[name] != "oauth_scope"]
    scoped = [name for name in cited if hidden[name] == "oauth_scope"]
    notes: list[str] = []
    if switched:
        notes.append(f"Switched off on this server, so not callable here: {', '.join(switched)}.")
    if scoped:
        notes.append(f"Outside this session's OAuth scopes, so not callable here: {', '.join(scoped)}.")
    if not notes:
        return description
    if pointer:
        notes.append(f"{DISABLED_TOOLS_TOOL} gives the reason.")
    return f"{description.rstrip()}\n\n{' '.join(notes)}"


def offers_download() -> bool:
    """Whether the active policy still offers ``download_media``.

    The question ``read_media``, ``transcribe_audio`` and the ingest worker ask
    before fetching a file the store does not have: that fetch is
    ``download_media`` under another name, so a deployment that took the tool
    away must not get it back through a tool it kept (issue #350).
    """
    return active_policy().allows(DOWNLOAD_TOOL)


def download_denied(caller: str) -> ToolError:
    """The ``denied`` error for an implicit fetch the policy does not allow.

    Returned rather than raised, so the caller decides where the refusal sits.
    It names ``download_media`` and the list that removed it: ``caller`` is
    still enabled, so an agent reading only "denied" would take the refusal for
    a bug in the tool it actually called.
    """
    return ToolError(
        "denied",
        f"{caller} would have to fetch this file from WhatsApp first, and "
        f"{active_policy().denial_message(DOWNLOAD_TOOL)}. Media already in the store is still readable.",
    )


def mutating_tool(fn: Callable[..., Any]) -> Callable[..., Any]:
    """Mark an MCP tool as having an external side effect.

    Registers the name as mutating and refuses the call when the active policy
    blocks it. Goes *below* ``@tool_errors`` so the refusal is returned as the
    standard ``{"error": {"code": "denied", ...}}`` envelope::

        @mcp.tool()
        @tool_errors
        @mutating_tool
        def send_message(...): ...
    """
    _MUTATING.add(fn.__name__)

    @functools.wraps(fn)
    def wrapper(*args: Any, **kwargs: Any) -> Any:
        policy = active_policy()
        if not policy.allows(fn.__name__):
            raise ToolError("denied", policy.denial_message(fn.__name__))
        return fn(*args, **kwargs)

    return wrapper


def mutating_tools() -> frozenset[str]:
    """Every tool marked with @mutating_tool (empty until main.py is imported)."""
    return frozenset(_MUTATING)


class _ToolServer(Protocol):
    """The slice of MCPServer this module uses (tests pass a fake)."""

    def remove_tool(self, name: str) -> None: ...


def registered_tool_names(server: Any) -> frozenset[str]:
    """Names currently offered by the server (SDK v2 keeps no public accessor)."""
    return frozenset(tool.name for tool in server._tool_manager.list_tools())


def apply_tool_policy(server: _ToolServer, policy: ToolPolicy) -> list[str]:
    """Unregister every blocked tool so it never reaches ``tools/list``.

    Returns the names removed, for the startup log.
    """
    registered = registered_tool_names(server)
    removed = sorted(name for name in registered if not policy.allows(name))
    for name in removed:
        server.remove_tool(name)
    return removed
