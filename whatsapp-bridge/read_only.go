package main

// Operation-level access control, bridge side.
//
// WHATSAPP_ALLOWED_CHATS (chat_policy.go) restricts *which chats* the REST API
// may act on; WHATSAPP_READ_ONLY restricts *what it may do*. When set, every
// endpoint with an external side effect answers 403 with the shared JSON error
// shape: send, poll creation, react, typing, star, chat/archive, chat/delete, chat/label, block, mark-read, delete, delete-for-me, edit, forward, the four group
// endpoints, group creation, media purge, the on-demand history request,
// the synthetic runtime webhook test, and the paired account's profile photo,
// about text and push name.
//
// The MCP server enforces the same variable on its tools (tool_policy.py) and
// hides them from tools/list, so a model never sees them. This second check is
// what still holds when the MCP server is bypassed, misconfigured or buggy —
// the same belt-and-braces split the chat allow-list uses.
//
// Reads stay open, including /api/download (it only fills the local media
// cache), /api/blocklist, /api/group/members, /api/group/subgroups, /api/business,
// /api/profile, /api/poll, /api/health, /api/ready.

import (
	"net/http"
)

const readOnlyEnv = "WHATSAPP_READ_ONLY"

// readOnlyPolicy is the parsed switch. The zero value allows everything.
type readOnlyPolicy struct {
	enabled bool
}

// parseReadOnly is strict on purpose: a security switch must not fall back to
// "off" because it was spelled WHATSAPP_READ_ONLY=treu. main() refuses to start
// on the error rather than running wide open.
func parseReadOnly(raw string) (readOnlyPolicy, error) {
	enabled, err := parseBoolEnv(readOnlyEnv, raw, false)
	return readOnlyPolicy{enabled: enabled}, err
}

// Summary is a one-line description for the startup log.
func (p readOnlyPolicy) Summary() string {
	if !p.enabled {
		return readOnlyEnv + " unset: outbound endpoints enabled"
	}
	return readOnlyEnv + "=1: read-only, every mutating endpoint answers 403 " +
		"(send, poll/send, react, typing, star, chat/archive, chat/delete, chat/label, block, mark-read, delete, delete-for-me, edit, forward, group/*, media/purge, history, webhook/test, profile/photo, profile/about, profile/name)"
}

// guard wraps a handler with a side effect: 403 while read-only, pass-through
// otherwise. Endpoints opt in explicitly in newRESTMux, so a new route is
// readable by default and has to be classified when it is added.
func (p readOnlyPolicy) guard(h http.HandlerFunc) http.HandlerFunc {
	if !p.enabled {
		return h
	}
	return func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusForbidden, r.URL.Path+" is disabled: "+readOnlyEnv+
			" is set, so this bridge may read WhatsApp but not act on it")
	}
}
