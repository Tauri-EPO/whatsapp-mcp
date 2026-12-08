package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

type chatPresenceSender func(context.Context, types.JID, types.ChatPresence, types.ChatPresenceMedia) error

// Outbound chat actions: reactions and typing presence. Read receipts live in
// mark_read.go. Registered in rest.go; all behind the token, Host and chat
// allow-list checks.

// handleReact serves POST /api/react.
func (b *Bridge) handleReact() http.HandlerFunc {
	client := b.currentClient()
	return func(w http.ResponseWriter, r *http.Request) {
		var req ReactRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Recipient == "" || req.MessageID == "" || req.Emoji == nil {
			writeError(w, http.StatusBadRequest, "recipient, message_id, and emoji are required")
			return
		}
		chatJID, ok := authorizeChat(w, b.Policy.effective(r.Context()), req.Recipient, false)
		if !ok {
			return
		}
		var err error
		var senderJID types.JID
		switch {
		case req.FromMe:
			if client.Store.ID == nil {
				writeError(w, http.StatusServiceUnavailable, "Not logged in")
				return
			}
			senderJID = *client.Store.ID
		case req.SenderJID != "":
			if senderJID, err = types.ParseJID(req.SenderJID); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid sender_jid: %v", err))
				return
			}
			if senderJID.User == "" || senderJID.Server == "" {
				writeError(w, http.StatusBadRequest, "Invalid sender_jid")
				return
			}
		default:
			if chatJID.Server == types.GroupServer {
				writeError(w, http.StatusBadRequest, "sender_jid is required for group reactions when from_me is false")
				return
			}
			senderJID = chatJID
		}
		msg := client.BuildReaction(chatJID, senderJID, req.MessageID, *req.Emoji)
		w.Header().Set("Content-Type", jsonContentType)
		ctx, cancel := requestContext(r, actionDeadline)
		defer cancel()
		if !b.allowSendAction(w, r.WithContext(ctx), chatJID.String()) {
			return
		}

		if _, err := b.sendNonOriginalMessage(ctx, chatJID, msg); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	}
}

// handleTyping serves POST /api/typing.
func (b *Bridge) handleTyping() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Parse the request body
		var req struct {
			Recipient string `json:"recipient"`
			IsTyping  bool   `json:"is_typing"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request format")
			return
		}

		normalized, err := normalizePhoneRecipient(req.Recipient)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.Recipient = normalized

		// Validate request
		if req.Recipient == "" {
			writeError(w, http.StatusBadRequest, "Recipient is required")
			return
		}
		recipientJID, ok := authorizeChat(w, b.Policy.effective(r.Context()), req.Recipient, true)
		if !ok {
			return
		}

		client := b.currentClient()
		if b.operatorLogout.Load() || (client != nil && b.operatorRetiredClient.Load() == client) {
			writeError(w, http.StatusServiceUnavailable, "WhatsApp client is not connected")
			return
		}

		// Determine the chat presence state
		var state types.ChatPresence
		if req.IsTyping {
			state = types.ChatPresenceComposing
		} else {
			state = types.ChatPresencePaused
		}

		// Send the chat presence update
		ctx, cancel := requestContext(r, actionDeadline)
		defer cancel()
		sendPresence := b.chatPresence
		if sendPresence == nil {
			sendPresence = client.SendChatPresence
		}
		targets := typingTargets(ctx, recipientJID, func(ctx context.Context, pn types.JID) (types.JID, error) {
			return lookupAltJID(ctx, client, pn)
		}, b.Log)
		err = sendTypingPresence(ctx, targets, state, sendPresence, b.Log)

		// Set response headers
		w.Header().Set("Content-Type", jsonContentType)

		// Send response
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"message": fmt.Sprintf("Failed to send typing indicator: %v", err),
			})
		} else {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": fmt.Sprintf("Typing indicator set to %v", req.IsTyping),
			})
		}
	}
}

// typingTargets returns the deduplicated presence targets for an authorized
// chat. Direct phone JIDs target the locally known LID before the phone JID
// because WhatsApp routes modern DM presence under the LID while older chats
// may still use the phone JID.
func typingTargets(ctx context.Context, recipientJID types.JID, lookupLID lidForPNFunc, logger waLog.Logger) []types.JID {
	if ctx.Err() != nil || recipientJID.Server != types.DefaultUserServer || lookupLID == nil {
		return []types.JID{recipientJID}
	}
	lid, err := lookupLID(ctx, recipientJID)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, errLIDStoreUnavailable) && logger != nil {
			logger.Warnf("Typing LID lookup failed for %s: %v", recipientJID, err)
		}
		return []types.JID{recipientJID}
	}
	lid = lid.ToNonAD()
	if lid.User != "" && lid.Server == types.HiddenUserServer && lid != recipientJID {
		return []types.JID{lid, recipientJID}
	}
	return []types.JID{recipientJID}
}

// sendTypingPresence sends chat presence to each target in order, succeeding if
// any target accepts it and logging secondary failures as warnings.
func sendTypingPresence(ctx context.Context, targets []types.JID, state types.ChatPresence, send chatPresenceSender, logger waLog.Logger) error {
	type targetFailure struct {
		target types.JID
		err    error
	}
	var failures []targetFailure
	succeeded := 0
	var canceledErr error
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			canceledErr = err
			break
		}
		if err := send(ctx, target, state, types.ChatPresenceMediaText); err != nil {
			failures = append(failures, targetFailure{target: target, err: err})
			continue
		}
		succeeded++
	}
	if succeeded > 0 {
		if logger != nil {
			for _, f := range failures {
				logger.Warnf("Typing presence failed for %s (succeeded for another target): %v", f.target, f.err)
			}
		}
		return nil
	}
	unique := make([]error, 0, len(failures)+1)
	seen := make(map[string]struct{}, len(failures)+1)
	addErr := func(err error) {
		if err == nil {
			return
		}
		msg := err.Error()
		if _, ok := seen[msg]; ok {
			return
		}
		seen[msg] = struct{}{}
		unique = append(unique, err)
	}
	for _, f := range failures {
		addErr(f.err)
	}
	addErr(canceledErr)
	switch len(unique) {
	case 0:
		return nil
	case 1:
		return unique[0]
	default:
		return errors.Join(unique...)
	}
}
