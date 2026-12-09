package main

// Starred messages synced via WhatsApp app state (regular_high) and toggled
// through POST /api/star.
//
// Stars live in their own table (starred_messages) rather than a column on
// messages so stars for not-yet-synced messages are kept until history arrives
// and explicit unstars (starred = 0) persist monotonically as tombstones so an
// older full-sync replay cannot resurrect them.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const starredMessagesSchema = `
CREATE TABLE IF NOT EXISTS starred_messages (
	chat_jid TEXT NOT NULL,
	message_id TEXT NOT NULL,
	starred INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chat_jid, message_id)
);
CREATE INDEX IF NOT EXISTS idx_starred_messages_starred
	ON starred_messages(starred, chat_jid, message_id);
`

const starredMessagesSyncMarker = "starred_messages_sync_regular_high"

// SetMessageStarred records a message's starred flag monotonically by unix
// millisecond mutation timestamp. Equal-timestamp ties prefer unstar (0) so a
// full-sync replay cannot resurrect an explicit unstar.
func (store *MessageStore) SetMessageStarred(chatJID, messageID string, starred bool, updatedAtMs int64) error {
	return store.SetMessageStarredContext(context.Background(), chatJID, messageID, starred, updatedAtMs)
}

func (store *MessageStore) SetMessageStarredContext(ctx context.Context, chatJID, messageID string, starred bool, updatedAtMs int64) error {
	if store == nil || store.db == nil || chatJID == "" || messageID == "" {
		return nil
	}
	if updatedAtMs < 0 {
		updatedAtMs = 0
	}
	starredInt := 0
	if starred {
		starredInt = 1
	}
	_, err := store.db.ExecContext(
		ctx,
		`INSERT INTO starred_messages (chat_jid, message_id, starred, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(chat_jid, message_id) DO UPDATE SET
			starred = excluded.starred,
			updated_at = excluded.updated_at
		WHERE excluded.updated_at > starred_messages.updated_at
		   OR (excluded.updated_at = starred_messages.updated_at AND excluded.starred = 0)`,
		chatJID, messageID, starredInt, updatedAtMs,
	)
	return err
}

// GetMessageStarred returns a message's stored star state and mutation timestamp.
func (store *MessageStore) GetMessageStarred(chatJID, messageID string) (starred bool, updatedAt int64, found bool, err error) {
	if store == nil || store.db == nil || chatJID == "" || messageID == "" {
		return false, 0, false, nil
	}
	var starredInt int
	err = store.db.QueryRow(
		`SELECT starred, updated_at FROM starred_messages WHERE chat_jid = ? AND message_id = ?`,
		chatJID, messageID,
	).Scan(&starredInt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, false, nil
	}
	if err != nil {
		return false, 0, false, err
	}
	return starredInt != 0, updatedAt, true, nil
}

func (b *Bridge) recordStar(e *events.Star) {
	if e == nil || e.Action == nil || e.Action.Starred == nil ||
		e.ChatJID.User == "" || e.ChatJID.Server == "" {
		return
	}
	messageID := strings.TrimSpace(e.MessageID)
	if messageID == "" {
		return
	}
	chatJID := b.resolveChatStateJID(e.ChatJID)
	updatedAt := eventTimestampMilli(e.Timestamp)
	b.storeLive("message star", messageID, chatJID, func() error {
		return b.Store.SetMessageStarred(chatJID, messageID, e.Action.GetStarred(), updatedAt)
	})
}

type starMessageRef struct {
	chatJID      string
	sender       string
	senderServer string
	isFromMe     bool
	mediaType    string
}

func (store *MessageStore) lookupStarMessage(ctx context.Context, preferredChat string, chats []string, messageID string) (starMessageRef, error) {
	args := make([]any, 0, len(chats)+2)
	args = append(args, messageID)
	for _, chat := range chats {
		args = append(args, chat)
	}
	args = append(args, preferredChat)

	var ref starMessageRef
	err := store.db.QueryRowContext(
		ctx,
		`SELECT chat_jid, COALESCE(sender, ''), COALESCE(sender_server, ''), is_from_me, COALESCE(media_type, '')
		FROM messages
		WHERE id = ? AND chat_jid IN `+placeholders(len(chats))+`
		ORDER BY CASE WHEN chat_jid = ? THEN 0 ELSE 1 END, rowid ASC
		LIMIT 1`,
		args...,
	).Scan(&ref.chatJID, &ref.sender, &ref.senderServer, &ref.isFromMe, &ref.mediaType)
	return ref, err
}

func (store *MessageStore) lookupGroupMemberAddresses(ctx context.Context, groupJID, bare, server string) (phone, lid string, found bool, err error) {
	if store == nil || store.db == nil || groupJID == "" || bare == "" {
		return "", "", false, nil
	}
	var row *sql.Row
	switch server {
	case types.HiddenUserServer:
		row = store.db.QueryRowContext(
			ctx,
			`SELECT COALESCE(phone, ''), COALESCE(lid, '') FROM group_members
			WHERE group_jid = ? AND (lid = ? OR user = ?) LIMIT 1`,
			groupJID, bare, bare,
		)
	case types.DefaultUserServer:
		row = store.db.QueryRowContext(
			ctx,
			`SELECT COALESCE(phone, ''), COALESCE(lid, '') FROM group_members
			WHERE group_jid = ? AND (phone = ? OR user = ?) LIMIT 1`,
			groupJID, bare, bare,
		)
	default:
		row = store.db.QueryRowContext(
			ctx,
			`SELECT COALESCE(phone, ''), COALESCE(lid, '') FROM group_members
			WHERE group_jid = ? AND (user = ? OR phone = ? OR lid = ?) LIMIT 1`,
			groupJID, bare, bare, bare,
		)
	}
	err = row.Scan(&phone, &lid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return phone, lid, true, nil
}

func participantStarJID(participants []types.GroupParticipant, bare, server string) (types.JID, bool) {
	for _, p := range participants {
		jid := p.JID.ToNonAD()
		if jid.User == "" || jid.Server == "" || jid.Server == types.GroupServer {
			continue
		}
		switch server {
		case types.HiddenUserServer:
			if p.LID.User == bare || (jid.Server == types.HiddenUserServer && jid.User == bare) {
				return jid, true
			}
		case types.DefaultUserServer:
			if p.PhoneNumber.User == bare || (jid.Server == types.DefaultUserServer && jid.User == bare) {
				return jid, true
			}
		default:
			if jid.User == bare || p.LID.User == bare || p.PhoneNumber.User == bare {
				return jid, true
			}
		}
	}
	return types.EmptyJID, false
}

type starDeps struct {
	archiveDeps
	groupInfo func(context.Context, types.JID) (*types.GroupInfo, error)
	lookupAlt func(context.Context, types.JID) (types.JID, error)
	canonical func(context.Context, types.JID) types.JID
	now       func() time.Time
	log       waLog.Logger
}

func (b *Bridge) starDepsForClient(client *whatsmeow.Client, base archiveDeps) starDeps {
	active := func() bool {
		if b.operatorLogout.Load() || !b.Connected() {
			return false
		}
		if client != nil && (b.operatorRetiredClient.Load() == client || !b.isPaired()) {
			return false
		}
		return true
	}
	base.connected = active
	base.send = func(ctx context.Context, patch appstate.PatchInfo) error {
		return b.withAppStateWriter(ctx, func(ctx context.Context) error {
			if !active() {
				return appStateNotSentError{whatsmeow.ErrNotConnected}
			}
			return b.sendAppStateConnected(ctx, patch)
		})
	}
	return starDeps{
		archiveDeps: base,
		groupInfo: func(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
			if client == nil || !active() {
				return nil, errors.New("WhatsApp client is not connected")
			}
			return client.GetGroupInfo(ctx, jid)
		},
		lookupAlt: func(ctx context.Context, jid types.JID) (types.JID, error) {
			return lookupAltJID(ctx, client, jid)
		},
		canonical: func(ctx context.Context, jid types.JID) types.JID {
			return resolveLIDChatContext(ctx, client, jid.ToNonAD(), types.EmptyJID, types.EmptyJID, false)
		},
		log: b.Log,
	}
}

func usableStarSender(jid, group types.JID) bool {
	return jid.User != "" && jid.Server != "" && jid.Server != types.GroupServer && jid.User != group.User
}

// resolveGroupStarSender resolves the participant JID required by
// appstate.BuildStar for another member's message in a group. Live group
// participants carry the group's exact wire addressing (LID or phone); departed
// senders fall back to cached group_members, sender_server, and the LID store.
func (deps starDeps) resolveGroupStarSender(ctx context.Context, group types.JID, rawSender, rawServer string) (types.JID, error) {
	trimmed := strings.TrimSpace(rawSender)
	server := strings.TrimSpace(rawServer)
	var bare string
	if strings.Contains(trimmed, "@") {
		parsed, err := parseRecipientJID(trimmed)
		if err != nil || !usableStarSender(parsed.ToNonAD(), group) {
			return types.EmptyJID, archiveAnchorError("message has no usable group sender")
		}
		parsed = parsed.ToNonAD()
		bare, server = parsed.User, parsed.Server
	} else {
		bare = trimmed
		if bare == "" || bare == group.User || server == types.GroupServer || strings.ContainsAny(bare, ":@ ") {
			return types.EmptyJID, archiveAnchorError("message has no usable group sender")
		}
	}

	var info *types.GroupInfo
	if deps.groupInfo != nil {
		gi, err := deps.groupInfo(ctx, group)
		if ctx.Err() != nil {
			return types.EmptyJID, ctx.Err()
		}
		if err == nil && gi != nil {
			info = gi
			if jid, ok := participantStarJID(info.Participants, bare, server); ok && usableStarSender(jid, group) {
				return jid, nil
			}
		}
	}

	if deps.store != nil {
		phone, lid, found, _ := deps.store.lookupGroupMemberAddresses(ctx, group.String(), bare, server)
		if ctx.Err() != nil {
			return types.EmptyJID, ctx.Err()
		}
		if found {
			switch {
			case info != nil && info.AddressingMode == types.AddressingModePN && phone != "":
				pn := types.NewJID(phone, types.DefaultUserServer)
				if usableStarSender(pn, group) {
					return pn, nil
				}
			case lid != "":
				lidJID := types.NewJID(lid, types.HiddenUserServer)
				if usableStarSender(lidJID, group) {
					return lidJID, nil
				}
			case phone != "":
				resolved, err := deps.resolve(ctx, phone+"@"+types.DefaultUserServer)
				if ctx.Err() != nil {
					return types.EmptyJID, ctx.Err()
				}
				if err == nil && usableStarSender(resolved.ToNonAD(), group) {
					return resolved.ToNonAD(), nil
				}
			}
		}
	}

	switch server {
	case types.HiddenUserServer:
		lid := types.NewJID(bare, types.HiddenUserServer)
		if info != nil && info.AddressingMode == types.AddressingModePN && deps.lookupAlt != nil {
			pn, err := deps.lookupAlt(ctx, lid)
			if ctx.Err() != nil {
				return types.EmptyJID, ctx.Err()
			}
			if err == nil && usableStarSender(pn.ToNonAD(), group) {
				return pn.ToNonAD(), nil
			}
		}
		return lid, nil

	case types.DefaultUserServer:
		pn := types.NewJID(bare, types.DefaultUserServer)
		if info != nil && info.AddressingMode == types.AddressingModePN {
			return pn, nil
		}
		resolved, err := deps.resolve(ctx, pn.String())
		if ctx.Err() != nil {
			return types.EmptyJID, ctx.Err()
		}
		if err == nil && usableStarSender(resolved.ToNonAD(), group) {
			return resolved.ToNonAD(), nil
		}
		return pn, nil

	default:
		lid := types.NewJID(bare, types.HiddenUserServer)
		if deps.lookupAlt != nil {
			pn, err := deps.lookupAlt(ctx, lid)
			if ctx.Err() != nil {
				return types.EmptyJID, ctx.Err()
			}
			if err == nil && !pn.IsEmpty() {
				if info != nil && info.AddressingMode == types.AddressingModePN && usableStarSender(pn.ToNonAD(), group) {
					return pn.ToNonAD(), nil
				}
				return lid, nil
			}
		}
		if info != nil && info.AddressingMode == types.AddressingModeLID {
			if deps.lookupAlt != nil {
				mappedLID, err := deps.lookupAlt(ctx, types.NewJID(bare, types.DefaultUserServer))
				if ctx.Err() != nil {
					return types.EmptyJID, ctx.Err()
				}
				if err == nil && usableStarSender(mappedLID.ToNonAD(), group) {
					return mappedLID.ToNonAD(), nil
				}
			}
			return lid, nil
		}
		resolved, err := deps.resolve(ctx, bare)
		if ctx.Err() != nil {
			return types.EmptyJID, ctx.Err()
		}
		if err != nil || !usableStarSender(resolved.ToNonAD(), group) {
			return types.EmptyJID, archiveAnchorError("cannot resolve group message sender")
		}
		return resolved.ToNonAD(), nil
	}
}

func handleStarMessage(deps starDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		policy := deps.policy.effective(r.Context())
		ctx, cancel := requestContext(r, archiveDeadline)
		defer cancel()
		var req struct {
			ChatJID   string `json:"chat_jid"`
			MessageID string `json:"message_id"`
			Starred   *bool  `json:"starred"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request format")
			return
		}
		req.ChatJID = strings.TrimSpace(req.ChatJID)
		req.MessageID = strings.TrimSpace(req.MessageID)
		if req.MessageID == "" || req.Starred == nil {
			writeError(w, http.StatusBadRequest, "Valid chat_jid, message_id and starred boolean are required")
			return
		}
		chat, ok := authorizeChat(w, policy, req.ChatJID, false)
		if !ok {
			return
		}
		if chat.Server != types.DefaultUserServer && chat.Server != types.HiddenUserServer && chat.Server != types.GroupServer {
			writeError(w, http.StatusBadRequest, "Only messages in direct chats and groups can be starred")
			return
		}
		if !deps.connected() {
			writeError(w, http.StatusServiceUnavailable, "WhatsApp client is not connected. Please wait for reconnection.")
			return
		}
		expired := "Message star request expired before send; nothing sent; safe to retry"
		target, chats, ok := deps.resolveChatAliases(ctx, w, policy, chat, expired)
		if !ok {
			return
		}
		if chat.Server == types.DefaultUserServer {
			if alt := brMobileAlternate(chat.User); alt != "" {
				altJID := alt + "@" + types.DefaultUserServer
				if policy.Allows(altJID) && !slices.Contains(chats, altJID) {
					chats = append(chats, altJID)
				}
			}
		}

		ref, err := deps.store.lookupStarMessage(ctx, chat.String(), chats, req.MessageID)
		if err != nil {
			switch {
			case ctx.Err() != nil:
				writeErrorCode(w, http.StatusRequestTimeout, "bridge_unavailable", expired)
			case errors.Is(err, sql.ErrNoRows):
				writeErrorCode(w, http.StatusNotFound, "not_found", "Message not found in chat")
			default:
				writeErrorCode(w, http.StatusInternalServerError, "internal", "Cannot read stored message: "+err.Error())
			}
			return
		}
		if ref.mediaType == "reaction" || ref.mediaType == "poll_vote" {
			writeErrorCode(w, http.StatusUnprocessableEntity, "invalid_argument", "Reaction and poll vote rows cannot be starred")
			return
		}
		// If the message was found under a Brazilian 9th-digit alternate and target
		// is still unmapped phone form, check whether the stored spelling maps to a LID.
		if target == chat && ref.chatJID != chat.String() && strings.HasSuffix(ref.chatJID, "@"+types.DefaultUserServer) {
			if altTarget, altErr := deps.resolve(ctx, ref.chatJID); ctx.Err() != nil {
				writeErrorCode(w, http.StatusRequestTimeout, "bridge_unavailable", expired)
				return
			} else if altErr == nil && altTarget.User != "" && altTarget.Server != "" {
				target = altTarget
			}
		}

		sender := target
		if !ref.isFromMe && target.Server == types.GroupServer {
			sender, err = deps.resolveGroupStarSender(ctx, target, ref.sender, ref.senderServer)
			if err != nil {
				var invalid archiveAnchorError
				switch {
				case ctx.Err() != nil:
					writeErrorCode(w, http.StatusRequestTimeout, "bridge_unavailable", expired)
				case errors.As(err, &invalid):
					writeErrorCode(w, http.StatusUnprocessableEntity, "invalid_argument", "Cannot star message: "+err.Error())
				default:
					writeErrorCode(w, http.StatusBadRequest, "invalid_argument", "Cannot resolve group message sender: "+err.Error())
				}
				return
			}
		}
		if ctx.Err() != nil {
			writeErrorCode(w, http.StatusRequestTimeout, "bridge_unavailable", expired)
			return
		}

		now := time.Now().UTC()
		if deps.now != nil {
			now = deps.now().UTC()
		}
		patch := appstate.BuildStar(target, sender, req.MessageID, ref.isFromMe, *req.Starred)
		patch.Timestamp = now
		sendErr := deps.send(ctx, patch)
		if appStateAccepted(sendErr) {
			storeChat := ref.chatJID
			if deps.canonical != nil {
				if parsed, parseErr := types.ParseJID(ref.chatJID); parseErr == nil && !parsed.IsEmpty() {
					if canonical := deps.canonical(context.WithoutCancel(r.Context()), parsed).String(); canonical != "" && policy.Allows(canonical) {
						storeChat = canonical
					}
				}
			}
			writeCtx, writeCancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
			if storeErr := deps.store.SetMessageStarredContext(writeCtx, storeChat, req.MessageID, *req.Starred, eventTimestampMilli(now)); storeErr != nil && deps.log != nil {
				deps.log.Warnf("Failed to store star state for %s in %s: %v", req.MessageID, storeChat, storeErr)
			}
			writeCancel()
		}
		writeAppStateResult(w, sendErr, map[string]any{
			"chat_jid":   chat.String(),
			"message_id": req.MessageID,
			"starred":    *req.Starred,
		}, "Message star")
	}
}
