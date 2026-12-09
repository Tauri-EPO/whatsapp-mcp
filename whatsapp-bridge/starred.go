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

func (store *MessageStore) maxStarredUpdatedAt(ctx context.Context, chats []string, messageID string) (maxTS int64, found bool, err error) {
	if store == nil || store.db == nil || len(chats) == 0 || messageID == "" {
		return 0, false, nil
	}
	args := make([]any, 0, len(chats)+1)
	args = append(args, messageID)
	for _, chat := range chats {
		args = append(args, chat)
	}
	var raw sql.NullInt64
	err = store.db.QueryRowContext(
		ctx,
		`SELECT MAX(updated_at) FROM starred_messages WHERE message_id = ? AND chat_jid IN `+placeholders(len(chats)),
		args...,
	).Scan(&raw)
	if err != nil {
		return 0, false, err
	}
	if !raw.Valid {
		return 0, false, nil
	}
	if raw.Int64 < 0 {
		return 0, true, nil
	}
	return raw.Int64, true, nil
}

// deleteStarredKeys removes starred_messages rows for the listed (id, chat_jid)
// keys inside tx when no corresponding message row remains.
func deleteStarredKeys(ctx context.Context, tx *sql.Tx, keys []mediaRow) error {
	const chunkSize = 200
	for start := 0; start < len(keys); start += chunkSize {
		chunk := keys[start:min(start+chunkSize, len(keys))]
		values := make([]string, 0, len(chunk))
		args := make([]any, 0, 2*len(chunk))
		for _, row := range chunk {
			values = append(values, "(?,?)")
			args = append(args, row.ChatJID, row.ID)
		}
		query := `DELETE FROM starred_messages WHERE (chat_jid, message_id) IN (VALUES ` + strings.Join(values, ",") + `) AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.chat_jid = starred_messages.chat_jid AND m.id = starred_messages.message_id)` //nolint:gosec // Fixed side table, placeholders only; no message row is removed.
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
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

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isAllowedStarUserServer(server string) bool {
	return server == types.DefaultUserServer || server == types.HiddenUserServer
}

func barePhoneCandidates(bare, server string) []string {
	if server == types.HiddenUserServer {
		return []string{bare}
	}
	if alt := brMobileAlternate(bare); alt != "" && alt != bare {
		return []string{bare, alt}
	}
	return []string{bare}
}

func (store *MessageStore) lookupGroupMemberAddresses(ctx context.Context, groupJID, bare, server string) (phone, lid string, found bool, err error) {
	if store == nil || store.db == nil || groupJID == "" || bare == "" {
		return "", "", false, nil
	}
	alt := bare
	if server != types.HiddenUserServer {
		if candidate := brMobileAlternate(bare); candidate != "" {
			alt = candidate
		}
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
			WHERE group_jid = ? AND (phone IN (?, ?) OR user IN (?, ?))
			ORDER BY CASE WHEN phone = ? OR user = ? THEN 0 ELSE 1 END
			LIMIT 1`,
			groupJID, bare, alt, bare, alt, bare, bare,
		)
	default:
		row = store.db.QueryRowContext(
			ctx,
			`SELECT COALESCE(phone, ''), COALESCE(lid, '') FROM group_members
			WHERE group_jid = ? AND (lid = ? OR phone IN (?, ?) OR user IN (?, ?))
			ORDER BY CASE WHEN user = ? OR phone = ? OR lid = ? THEN 0 ELSE 1 END
			LIMIT 1`,
			groupJID, bare, bare, alt, bare, alt, bare, bare, bare,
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
	candidates := barePhoneCandidates(bare, server)
	for _, p := range participants {
		jid := p.JID.ToNonAD()
		if !isDigitsOnly(jid.User) || !isAllowedStarUserServer(jid.Server) {
			continue
		}
		switch server {
		case types.HiddenUserServer:
			if p.LID.User == bare || (jid.Server == types.HiddenUserServer && jid.User == bare) {
				return jid, true
			}
		case types.DefaultUserServer:
			if slices.Contains(candidates, p.PhoneNumber.User) || (jid.Server == types.DefaultUserServer && slices.Contains(candidates, jid.User)) {
				return jid, true
			}
		default:
			if p.LID.User == bare || slices.Contains(candidates, p.PhoneNumber.User) || slices.Contains(candidates, jid.User) {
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
	return isDigitsOnly(jid.User) && isAllowedStarUserServer(jid.Server) && jid.User != group.User
}

func (deps starDeps) lookupLIDForPhoneCandidates(ctx context.Context, bare string, group types.JID) (types.JID, error) {
	if deps.lookupAlt == nil {
		return types.EmptyJID, nil
	}
	for _, cand := range barePhoneCandidates(bare, types.DefaultUserServer) {
		mapped, err := deps.lookupAlt(ctx, types.NewJID(cand, types.DefaultUserServer))
		if ctx.Err() != nil {
			return types.EmptyJID, ctx.Err()
		}
		if err == nil && mapped.Server == types.HiddenUserServer && usableStarSender(mapped.ToNonAD(), group) {
			return mapped.ToNonAD(), nil
		}
	}
	return types.EmptyJID, nil
}

func (deps starDeps) resolvePhoneCandidatesToLID(ctx context.Context, bare string, group types.JID) (types.JID, error) {
	lid, err := deps.lookupLIDForPhoneCandidates(ctx, bare, group)
	if err != nil || !lid.IsEmpty() {
		return lid, err
	}
	if deps.resolve == nil {
		return types.EmptyJID, nil
	}
	for _, cand := range barePhoneCandidates(bare, types.DefaultUserServer) {
		resolved, resErr := deps.resolve(ctx, cand+"@"+types.DefaultUserServer)
		if ctx.Err() != nil {
			return types.EmptyJID, ctx.Err()
		}
		if resErr == nil && resolved.Server == types.HiddenUserServer && usableStarSender(resolved.ToNonAD(), group) {
			return resolved.ToNonAD(), nil
		}
	}
	return types.EmptyJID, nil
}

// resolveGroupStarSender resolves the participant JID required by
// appstate.BuildStar for another member's message in a group. Live group
// participants carry the group's exact wire addressing (LID or phone); departed
// senders fall back to cached group_members, sender_server, and the LID store.
func (deps starDeps) resolveGroupStarSender(ctx context.Context, group types.JID, rawSender, rawServer string) (types.JID, error) {
	trimmed := strings.TrimSpace(rawSender)
	server := strings.TrimSpace(rawServer)
	if server != "" && !isAllowedStarUserServer(server) {
		return types.EmptyJID, archiveAnchorError("message has no usable group sender")
	}
	var bare string
	if strings.Contains(trimmed, "@") {
		if strings.Count(trimmed, "@") != 1 {
			return types.EmptyJID, archiveAnchorError("message has no usable group sender")
		}
		parsed, err := parseRecipientJID(trimmed)
		if err != nil || !usableStarSender(parsed.ToNonAD(), group) {
			return types.EmptyJID, archiveAnchorError("message has no usable group sender")
		}
		parsed = parsed.ToNonAD()
		bare, server = parsed.User, parsed.Server
	} else {
		bare = trimmed
		if !isDigitsOnly(bare) || bare == group.User {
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

	isPNGroup := info != nil && info.AddressingMode == types.AddressingModePN
	isLIDGroup := info != nil && info.AddressingMode == types.AddressingModeLID
	var cachedLID string

	if deps.store != nil {
		phone, lid, found, _ := deps.store.lookupGroupMemberAddresses(ctx, group.String(), bare, server)
		if ctx.Err() != nil {
			return types.EmptyJID, ctx.Err()
		}
		if found {
			if isPNGroup {
				if phone != "" {
					if pn := types.NewJID(phone, types.DefaultUserServer); usableStarSender(pn, group) {
						return pn, nil
					}
				}
				if lid != "" && isDigitsOnly(lid) {
					cachedLID = lid
					if deps.lookupAlt != nil {
						pn, err := deps.lookupAlt(ctx, types.NewJID(lid, types.HiddenUserServer))
						if ctx.Err() != nil {
							return types.EmptyJID, ctx.Err()
						}
						if err == nil && pn.Server == types.DefaultUserServer && usableStarSender(pn.ToNonAD(), group) {
							return pn.ToNonAD(), nil
						}
					}
				}
			} else {
				if lid != "" {
					if lidJID := types.NewJID(lid, types.HiddenUserServer); usableStarSender(lidJID, group) {
						return lidJID, nil
					}
				}
				if phone != "" && isDigitsOnly(phone) {
					resolved, err := deps.resolvePhoneCandidatesToLID(ctx, phone, group)
					if err != nil {
						return types.EmptyJID, err
					}
					if !resolved.IsEmpty() {
						return resolved, nil
					}
					if !isLIDGroup {
						if pn := types.NewJID(phone, types.DefaultUserServer); usableStarSender(pn, group) {
							return pn, nil
						}
					}
				}
			}
		}
	}

	switch server {
	case types.HiddenUserServer:
		lid := types.NewJID(bare, types.HiddenUserServer)
		if isPNGroup && deps.lookupAlt != nil {
			pn, err := deps.lookupAlt(ctx, lid)
			if ctx.Err() != nil {
				return types.EmptyJID, ctx.Err()
			}
			if err == nil && pn.Server == types.DefaultUserServer && usableStarSender(pn.ToNonAD(), group) {
				return pn.ToNonAD(), nil
			}
		}
		return lid, nil

	case types.DefaultUserServer:
		pn := types.NewJID(bare, types.DefaultUserServer)
		if isPNGroup {
			return pn, nil
		}
		resolved, err := deps.resolvePhoneCandidatesToLID(ctx, bare, group)
		if err != nil {
			return types.EmptyJID, err
		}
		if !resolved.IsEmpty() {
			return resolved, nil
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
				if isPNGroup && pn.Server == types.DefaultUserServer && usableStarSender(pn.ToNonAD(), group) {
					return pn.ToNonAD(), nil
				}
				return lid, nil
			}
		}
		if isPNGroup {
			if cachedLID != "" && cachedLID == bare {
				if lidJID := types.NewJID(cachedLID, types.HiddenUserServer); usableStarSender(lidJID, group) {
					return lidJID, nil
				}
			}
			return types.NewJID(bare, types.DefaultUserServer), nil
		}
		if isLIDGroup {
			resolved, err := deps.resolvePhoneCandidatesToLID(ctx, bare, group)
			if err != nil {
				return types.EmptyJID, err
			}
			if !resolved.IsEmpty() {
				return resolved, nil
			}
			return types.EmptyJID, archiveAnchorError("cannot resolve LID for legacy group message sender")
		}
		resolved, err := deps.resolvePhoneCandidatesToLID(ctx, bare, group)
		if err != nil {
			return types.EmptyJID, err
		}
		if !resolved.IsEmpty() {
			return resolved, nil
		}
		if deps.resolve != nil {
			res, resErr := deps.resolve(ctx, bare)
			if ctx.Err() != nil {
				return types.EmptyJID, ctx.Err()
			}
			if resErr == nil && usableStarSender(res.ToNonAD(), group) {
				return res.ToNonAD(), nil
			}
		}
		return types.EmptyJID, archiveAnchorError("cannot resolve group message sender")
	}
}

// expandDMStarAliases adds Brazilian ninth-digit phone alternates for every
// phone alias in chats (including those resolved from a LID request) and looks
// up their LID counterparts so both message lookup and wire patch targeting
// stay consistent across BR 8/9-digit and LID spellings.
func (deps starDeps) expandDMStarAliases(ctx context.Context, policy chatPolicy, chat, target types.JID, chats []string) (types.JID, []string, error) {
	if chat.Server == types.GroupServer {
		return target, chats, nil
	}
	addAlias := func(jid types.JID) {
		jid = jid.ToNonAD()
		if !jid.IsEmpty() && policy.Allows(jid.String()) && !slices.Contains(chats, jid.String()) {
			chats = append(chats, jid.String())
		}
	}
	var phones []types.JID
	addPhone := func(pn types.JID) {
		pn = pn.ToNonAD()
		if pn.Server == types.DefaultUserServer && pn.User != "" {
			addAlias(pn)
			if !slices.Contains(phones, pn) {
				phones = append(phones, pn)
			}
		}
	}
	for _, raw := range chats {
		if parsed, err := types.ParseJID(raw); err == nil && parsed.Server == types.DefaultUserServer {
			addPhone(parsed)
		}
	}
	switch target.Server {
	case types.DefaultUserServer:
		addPhone(target)
	case types.HiddenUserServer:
		if deps.twin != nil {
			if pn, err := deps.twin(ctx, target); err == nil && pn.Server == types.DefaultUserServer {
				addPhone(pn)
			}
		}
		if deps.lookupAlt != nil {
			pn, err := deps.lookupAlt(ctx, target)
			if ctx.Err() != nil {
				return types.EmptyJID, nil, ctx.Err()
			}
			if err == nil && pn.Server == types.DefaultUserServer {
				addPhone(pn)
			}
		}
	}
	for _, pn := range phones {
		alt := brMobileAlternate(pn.User)
		if alt == "" {
			continue
		}
		altPN := types.NewJID(alt, types.DefaultUserServer)
		addAlias(altPN)
		var altLID types.JID
		if deps.lookupAlt != nil {
			mapped, err := deps.lookupAlt(ctx, altPN)
			if ctx.Err() != nil {
				return types.EmptyJID, nil, ctx.Err()
			}
			if err == nil && mapped.Server == types.HiddenUserServer {
				altLID = mapped.ToNonAD()
			}
		}
		if altLID.IsEmpty() && target.Server != types.HiddenUserServer && deps.resolve != nil {
			resolved, err := deps.resolve(ctx, altPN.String())
			if ctx.Err() != nil {
				return types.EmptyJID, nil, ctx.Err()
			}
			if err == nil && resolved.Server == types.HiddenUserServer {
				altLID = resolved.ToNonAD()
			}
		}
		if !altLID.IsEmpty() {
			addAlias(altLID)
			if target.Server != types.HiddenUserServer {
				target = altLID
			}
		}
	}
	return target, chats, nil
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
		target, chats, err := deps.expandDMStarAliases(ctx, policy, chat, target, chats)
		if err != nil {
			writeErrorCode(w, http.StatusRequestTimeout, "bridge_unavailable", expired)
			return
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

		storeChat := ref.chatJID
		if deps.canonical != nil {
			if parsed, parseErr := types.ParseJID(ref.chatJID); parseErr == nil && !parsed.IsEmpty() {
				if canonical := deps.canonical(ctx, parsed).String(); canonical != "" && policy.Allows(canonical) {
					storeChat = canonical
				}
			}
		}
		starChats := append([]string(nil), chats...)
		for _, candidate := range []string{storeChat, target.String()} {
			if candidate != "" && policy.Allows(candidate) && !slices.Contains(starChats, candidate) {
				starChats = append(starChats, candidate)
			}
		}
		maxExisting, hasExisting, err := deps.store.maxStarredUpdatedAt(ctx, starChats, req.MessageID)
		if err != nil {
			if ctx.Err() != nil {
				writeErrorCode(w, http.StatusRequestTimeout, "bridge_unavailable", expired)
			} else {
				writeErrorCode(w, http.StatusInternalServerError, "internal", "Cannot read starred state: "+err.Error())
			}
			return
		}
		if ctx.Err() != nil {
			writeErrorCode(w, http.StatusRequestTimeout, "bridge_unavailable", expired)
			return
		}

		now := time.Now().UTC()
		if deps.now != nil {
			now = deps.now().UTC()
		}
		if hasExisting && eventTimestampMilli(now) <= maxExisting {
			now = time.UnixMilli(maxExisting + 1).UTC()
		}
		patch := appstate.BuildStar(target, sender, req.MessageID, ref.isFromMe, *req.Starred)
		patch.Timestamp = now
		sendErr := deps.send(ctx, patch)
		if appStateAccepted(sendErr) {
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
