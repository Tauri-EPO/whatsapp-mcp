"""A tool the policy hides stays discoverable, and stays uncallable (issue #885).

``WHATSAPP_DENY_TOOLS=delete_message`` removes the tool from ``tools/list`` while
``purge_media`` still says "use delete_message": a client then concludes the
server has no such feature. ``list_disabled_tools`` names what is hidden and
why, a description that cites a hidden tool says so, and the operator may add a
hint. None of that offers the tool.
"""

from __future__ import annotations

import pytest
from mcp.server.auth.middleware.auth_context import auth_context_var
from mcp.server.auth.middleware.bearer_auth import AuthenticatedUser
from mcp.server.auth.provider import AccessToken

import main
import tool_policy
from strict_args import _error_code
from tool_policy import (
    DISABLED_TOOLS_HINT_ENV,
    DISABLED_TOOLS_HINT_MAX_CHARS,
    ToolPolicy,
    mutating_tools,
    note_disabled_mentions,
    parse_disabled_tools_hint,
    registered_tool_names,
)

ALL_TOOLS = registered_tool_names(main.mcp)
POINTER = "list_disabled_tools gives the reason."


@pytest.fixture
def serve(monkeypatch):
    """Run main.mcp under a deployment policy, the way __main__ leaves it."""
    monkeypatch.delenv(DISABLED_TOOLS_HINT_ENV, raising=False)

    def install(policy: ToolPolicy) -> None:
        monkeypatch.setattr(tool_policy, "_active", policy)
        monkeypatch.setattr(main.mcp, "runtime_tool_policy", True)

    return install


async def offered() -> dict[str, str]:
    return {tool.name: tool.description or "" for tool in await main.mcp.list_tools()}


async def disabled() -> dict:
    result = await main.mcp.call_tool("list_disabled_tools", {})
    assert not result.is_error, result.content
    return result.structured_content


async def assert_refused(names) -> None:
    for name in names:
        result = await main.mcp.call_tool(name, {})
        # Not structured_content: a tool whose success schema is a list carries its error as text.
        assert _error_code(result) == "denied", name


@pytest.mark.asyncio
async def test_a_denied_tool_is_named_with_its_reason_and_stays_refused(serve):
    serve(ToolPolicy(deny=frozenset({"delete_message"})))
    listed = await offered()
    assert "delete_message" not in listed and "list_disabled_tools" in listed
    answer = await disabled()
    assert answer == {
        "disabled": [
            {
                "name": "delete_message",
                "reason": "deny",
                "message": "delete_message is disabled: it is listed in WHATSAPP_DENY_TOOLS",
            }
        ],
        "count": 1,
    }
    await assert_refused(["delete_message"])
    # The direct refusal is the message the list carries.
    refusal = await main.mcp.call_tool("delete_message", {})
    assert refusal.structured_content["error"]["message"] == answer["disabled"][0]["message"]


@pytest.mark.asyncio
async def test_descriptions_that_cite_a_hidden_tool_say_it_is_switched_off(serve):
    serve(ToolPolicy())
    plain = await offered()
    serve(ToolPolicy(deny=frozenset({"delete_message"})))
    noted = await offered()
    note = f"Switched off on this server, so not callable here: delete_message. {POINTER}"
    changed = {name for name in noted if noted[name] != plain[name]}
    # purge_media says "use delete_message"; send_message says what to keep the ID for.
    assert changed == {"purge_media", "send_message", "delete_messages_for_me"}
    for name in changed:
        assert noted[name] == f"{plain[name].rstrip()}\n\n{note}"


@pytest.mark.asyncio
async def test_nothing_hidden_means_an_empty_list_and_untouched_descriptions(serve, monkeypatch):
    registry = {tool.name: tool.description or "" for tool in main.mcp._tool_manager.list_tools()}
    serve(ToolPolicy())
    monkeypatch.setenv(DISABLED_TOOLS_HINT_ENV, "Ask the admin")
    assert await offered() == registry
    # No hint either: there is nothing for it to explain.
    assert await disabled() == {"disabled": [], "count": 0}


@pytest.mark.asyncio
async def test_an_allow_list_reports_everything_it_leaves_out(serve):
    allow = frozenset({"list_messages", "purge_media", "list_disabled_tools"})
    serve(ToolPolicy(allow=allow))
    assert set(await offered()) == allow
    answer = await disabled()
    assert {row["name"] for row in answer["disabled"]} == ALL_TOOLS - allow
    assert answer["count"] == len(ALL_TOOLS - allow)
    assert {row["reason"] for row in answer["disabled"]} == {"allow"}
    by_name = {row["name"]: row["message"] for row in answer["disabled"]}
    assert by_name["send_message"] == "send_message is disabled: WHATSAPP_ALLOW_TOOLS is set and does not list it"
    await assert_refused(ALL_TOOLS - allow)


@pytest.mark.asyncio
async def test_an_allow_list_without_the_tool_hides_it_and_drops_the_pointer(serve):
    """The allow-list is exhaustive, reads included: discovery is opt-in there."""
    serve(ToolPolicy(allow=frozenset({"purge_media"})))
    listed = await offered()
    assert set(listed) == {"purge_media"}
    assert "not callable here: delete_message, download_media, get_media_notes, list_media." in listed["purge_media"]
    assert POINTER not in listed["purge_media"]
    await assert_refused(["list_disabled_tools"])


@pytest.mark.asyncio
async def test_read_only_reports_every_mutating_tool_and_no_read(serve):
    serve(ToolPolicy(read_only=True))
    answer = await disabled()
    assert {row["name"] for row in answer["disabled"]} == mutating_tools()
    assert {row["reason"] for row in answer["disabled"]} == {"read_only"}
    assert all("WHATSAPP_READ_ONLY is set" in row["message"] for row in answer["disabled"])
    assert set(await offered()) == ALL_TOOLS - mutating_tools()
    await assert_refused(mutating_tools())


@pytest.mark.asyncio
async def test_deny_wins_over_allow_and_read_only_in_the_reason(serve):
    serve(ToolPolicy(read_only=True, allow=frozenset({"list_disabled_tools"}), deny=frozenset({"send_message"})))
    reasons = {row["name"]: row["reason"] for row in (await disabled())["disabled"]}
    assert reasons["send_message"] == "deny"
    assert reasons["edit_message"] == "allow"
    assert reasons["list_messages"] == "allow"


@pytest.mark.asyncio
async def test_a_tool_bound_by_an_older_name_is_reported_with_it(serve):
    serve(ToolPolicy(deny=frozenset({"get_group_invite_link"})))
    rows = {row["name"]: row for row in (await disabled())["disabled"]}
    assert set(rows) == {"get_group_invite_link", "reset_group_invite_link"}
    assert rows["reset_group_invite_link"]["reason"] == "deny"
    assert rows["reset_group_invite_link"]["message"].endswith("and that also disables reset_group_invite_link")


@pytest.mark.asyncio
async def test_the_runtime_deny_origin_reaches_the_message(serve):
    serve(ToolPolicy(deny=frozenset({"leave_group"}), deny_sources={"leave_group": "runtime tools.deny"}))
    assert (await disabled())["disabled"] == [
        {"name": "leave_group", "reason": "deny", "message": "leave_group is disabled: runtime tools.deny denies it"}
    ]


@pytest.mark.asyncio
async def test_the_operator_hint_travels_with_a_non_empty_list(serve, monkeypatch):
    serve(ToolPolicy(deny=frozenset({"delete_message"})))
    monkeypatch.setenv(DISABLED_TOOLS_HINT_ENV, "  Ask the workspace admin:\n  https://example.com/tools  ")
    assert (await disabled())["hint"] == "Ask the workspace admin: https://example.com/tools"


@pytest.mark.asyncio
async def test_an_oversized_hint_is_left_out_of_an_embedded_server(serve, monkeypatch):
    """__main__ exits on it; an import that never ran __main__ must not fail the tool."""
    serve(ToolPolicy(deny=frozenset({"delete_message"})))
    monkeypatch.setenv(DISABLED_TOOLS_HINT_ENV, "x" * (DISABLED_TOOLS_HINT_MAX_CHARS + 1))
    answer = await disabled()
    assert answer["count"] == 1 and "hint" not in answer


@pytest.mark.asyncio
async def test_a_token_without_the_send_scope_reads_oauth_scope_not_read_only(serve):
    serve(ToolPolicy(deny=frozenset({"list_chats"})))
    token = AccessToken(
        token="fake",
        client_id="fake",
        subject="Alice",
        scopes=["whatsapp:read"],
        claims={"read_scope": "whatsapp:read", "send_scope": "whatsapp:send"},
    )
    context = auth_context_var.set(AuthenticatedUser(token))
    try:
        answer = await disabled()
        listed = await offered()
    finally:
        auth_context_var.reset(context)
    reasons = {row["name"]: row["reason"] for row in answer["disabled"]}
    assert reasons == {"list_chats": "deny"} | dict.fromkeys(mutating_tools(), "oauth_scope")
    messages = {row["name"]: row["message"] for row in answer["disabled"]}
    assert messages["send_message"] == "send_message requires an OAuth scope this token does not have"
    assert set(listed) == ALL_TOOLS - set(reasons)


@pytest.mark.asyncio
async def test_a_read_only_deployment_stays_read_only_for_a_scoped_token(serve):
    serve(ToolPolicy(read_only=True))
    token = AccessToken(
        token="fake",
        client_id="fake",
        subject="Alice",
        scopes=["whatsapp:read"],
        claims={"read_scope": "whatsapp:read", "send_scope": "whatsapp:send"},
    )
    context = auth_context_var.set(AuthenticatedUser(token))
    try:
        answer = await disabled()
    finally:
        auth_context_var.reset(context)
    assert {row["reason"] for row in answer["disabled"]} == {"read_only"}


@pytest.mark.parametrize(
    "policy",
    [
        ToolPolicy(),
        ToolPolicy(read_only=True),
        ToolPolicy(deny=frozenset({"delete_message", "get_group_invite_link"})),
        ToolPolicy(allow=frozenset({"list_messages", "get_group_invite_link"})),
        ToolPolicy(read_only=True, allow=frozenset({"send_message", "list_chats"}), deny=frozenset({"list_chats"})),
    ],
)
def test_the_list_is_exactly_what_the_policy_refuses(monkeypatch, policy):
    monkeypatch.setattr(tool_policy, "_active", policy)
    names = {row["name"] for row in tool_policy.disabled_tools(ALL_TOOLS)}
    assert names == {name for name in ALL_TOOLS if not policy.allows(name)}


class TestHint:
    def test_unset_and_blank_are_no_hint(self):
        assert parse_disabled_tools_hint(None) is None
        assert parse_disabled_tools_hint(" \n\t ") is None

    def test_whitespace_runs_collapse_to_one_space(self):
        assert parse_disabled_tools_hint(" Ask\r\n the   admin\t") == "Ask the admin"

    def test_the_limit_is_inclusive_and_a_longer_value_is_an_error(self):
        assert parse_disabled_tools_hint("x" * DISABLED_TOOLS_HINT_MAX_CHARS) == "x" * DISABLED_TOOLS_HINT_MAX_CHARS
        with pytest.raises(ValueError, match="WHATSAPP_DISABLED_TOOLS_HINT has 501 characters; the limit is 500"):
            parse_disabled_tools_hint("x" * (DISABLED_TOOLS_HINT_MAX_CHARS + 1))


class TestMentions:
    KNOWN = frozenset({"delete_message", "delete_messages_for_me", "leave_group", "send_file", "edit_message"})
    ONE_WORD = frozenset({"annotate", "compact", "snooze"})

    def note(self, text: str, hidden: set[str], pointer: bool = True) -> str | None:
        return note_disabled_mentions(text, frozenset(hidden), self.KNOWN | self.ONE_WORD, pointer=pointer)

    def test_a_cited_hidden_tool_gets_one_closing_sentence(self):
        text = "Drops files.\n\nTo remove a message use delete_message.\n"
        assert self.note(text, {"delete_message", "leave_group"}) == (
            "Drops files.\n\nTo remove a message use delete_message.\n\n"
            f"Switched off on this server, so not callable here: delete_message. {POINTER}"
        )

    def test_several_are_listed_once_each_in_order(self):
        text = "See send_file, then edit_message; send_file again."
        assert self.note(text, {"send_file", "edit_message"}, pointer=False) == (
            f"{text}\n\nSwitched off on this server, so not callable here: edit_message, send_file."
        )

    @pytest.mark.parametrize(
        "text",
        [
            "Nothing cited here.",
            "delete_messages_for_me is another tool",  # a longer identifier, and an offered one
            "delete_message_later is not a tool",
            "whatsapp_delete_message is the client function",
            "the tools.delete_message key",
            "a pending snooze is dropped",  # the English word
            "the same compact-read arguments",
        ],
    )
    def test_a_lookalike_is_not_a_citation(self, text):
        assert self.note(text, {"delete_message", "snooze", "compact"}) == text

    def test_a_one_word_name_counts_when_written_as_a_call(self):
        text = 'Clear it with annotate("chat", jid, "snooze_until", "") or compact().'
        noted = self.note(text, {"annotate", "compact", "snooze"})
        assert noted is not None and noted.endswith(f"not callable here: annotate, compact. {POINTER}")

    def test_no_description_and_nothing_hidden_pass_through(self):
        assert self.note("", {"delete_message"}) == ""
        assert note_disabled_mentions(None, frozenset({"delete_message"}), self.KNOWN, pointer=True) is None
        assert self.note("use delete_message", set()) == "use delete_message"


def test_send_message_names_the_tools_its_message_id_is_for():
    """The description the issue quotes: without the names there is nothing to mark."""
    description = {tool.name: tool.description for tool in main.mcp._tool_manager.list_tools()}["send_message"]
    assert "(send_reaction, edit_message, delete_message)" in description
