package main

// POST /api/edit    {"chat_jid", "message_id", "text"}          — edit an own message
// POST /api/forward {"chat_jid", "message_id", "to_chat_jid"}   — re-send a message elsewhere
//
// Edit sends WhatsApp's EditedMessage protocol message (BuildEdit); WhatsApp
// only accepts it for messages this account sent within its edit window
// (about 15 minutes), so the bridge refuses other rows up front and updates
// the local content once the edit went out.
//
// Forward re-sends the stored content (text, or the cached media file with
// its caption) to another chat through the normal send path. The media is
// fetched first if it is not cached. It arrives as a fresh message with
// the source forwarding score incremented and WhatsApp's "Forwarded" label.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

type editRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	Text      string `json:"text"`
}

type forwardRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
	ToChatJID string `json:"to_chat_jid"`
}

type editForwardResponse struct {
	Success   bool   `json:"success"`
	Message   string `json:"message"`
	MessageID string `json:"message_id,omitempty"`
	ChatJID   string `json:"chat_jid,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
}

// editFunc sends the edit; production wraps client.BuildEdit + SendMessage.
type editFunc func(ctx context.Context, chat types.JID, id types.MessageID, text string) (int64, error)

// UpdateMessageContent rewrites the stored text after an edit.
func (store *MessageStore) UpdateMessageContent(messageID, chatJID, content string, timestampMS int64) error {
	_, err := store.db.Exec(`UPDATE messages SET original_content = CASE WHEN COALESCE(message_edit_timestamp, 0) = 0 THEN COALESCE(original_content, content) ELSE original_content END, content = ?, mentions = '', message_edit_timestamp = ?
		WHERE id = ? AND chat_jid = ? AND COALESCE(message_edit_timestamp,0) < ? AND deleted_at IS NULL`, content, timestampMS, messageID, chatJID, timestampMS)
	return err
}

// Incoming edits are local archive effects only. The sender and ownership must
// match the archived target; the outer delivery chat is authoritative, never
// the untrusted RemoteJID in the protocol key. Replays cannot restore old text.
func applyMessageEditWith(ex sqlExecer, chat, sender string, fromMe bool, edit *waE2E.ProtocolMessage, fallback time.Time) error {
	if edit.GetKey().GetID() == "" || edit.GetEditedMessage() == nil {
		return nil
	}
	stamp := edit.GetTimestampMS()
	if stamp <= 0 {
		stamp = fallback.UnixMilli()
	}
	user, server := splitSenderJID(sender)
	replacement := extractMessage(edit.GetEditedMessage(), fallback, edit.GetKey().GetID())
	_, err := ex.Exec(`UPDATE messages SET original_content = CASE WHEN COALESCE(message_edit_timestamp, 0) = 0 THEN COALESCE(original_content, content) ELSE original_content END, content = ?, mentions = ?, message_edit_timestamp = ?
		WHERE id = ? AND chat_jid = ? AND sender = ? AND sender_server IS ?
		AND is_from_me = ? AND COALESCE(message_edit_timestamp,0) < ? AND deleted_at IS NULL`,
		replacement.content, mentionsColumn(replacement.mentions), stamp, edit.GetKey().GetID(), chat, user, server, fromMe, stamp)
	return err
}

func (store *MessageStore) ApplyMessageEdit(chat, sender string, fromMe bool, edit *waE2E.ProtocolMessage, fallback time.Time) error {
	return store.ApplyMessageEditContext(context.Background(), chat, sender, fromMe, edit, fallback)
}

func (store *MessageStore) ApplyMessageEditContext(ctx context.Context, chat, sender string, fromMe bool, edit *waE2E.ProtocolMessage, fallback time.Time) error {
	return store.BatchContext(ctx, func(batch *messageBatch) error { return batch.ApplyMessageEdit(chat, sender, fromMe, edit, fallback) })
}

func (b *messageBatch) ApplyMessageEdit(chat, sender string, fromMe bool, edit *waE2E.ProtocolMessage, fallback time.Time) error {
	b.pendingChecked = false // a later original in this batch must see newly deferred edits
	return b.write(func() error {
		return applyOrDeferMessageEdit(b.tx, chat, sender, fromMe, edit, fallback, b.store.pendingMetadataNow())
	})
}

func writeEditForward(w http.ResponseWriter, status int, resp editForwardResponse) {
	w.Header().Set("Content-Type", jsonContentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func parseChatAndMessage(w http.ResponseWriter, policy chatPolicy, rawChat, rawID string) (types.JID, string, bool) {
	rawChat, rawID = strings.TrimSpace(rawChat), strings.TrimSpace(rawID)
	if rawChat == "" || rawID == "" {
		writeEditForward(w, http.StatusBadRequest, editForwardResponse{Message: "chat_jid and message_id are required"})
		return types.EmptyJID, "", false
	}
	chat, ok := authorizeChat(w, policy, rawChat, false)
	if !ok {
		return types.EmptyJID, "", false
	}
	return chat, rawID, true
}

func handleEditMessage(store *MessageStore, edit editFunc, policy chatPolicyResolver, storeWrite storeWriteFunc, guards ...func(http.ResponseWriter, *http.Request, string) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		policy := policy.effective(r.Context())
		if r.Method != http.MethodPost {
			writeEditForward(w, http.StatusMethodNotAllowed, editForwardResponse{Message: "method not allowed"})
			return
		}
		var req editRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeEditForward(w, http.StatusBadRequest, editForwardResponse{Message: "Invalid request format"})
			return
		}
		chat, id, ok := parseChatAndMessage(w, policy, req.ChatJID, req.MessageID)
		if !ok {
			return
		}
		text := strings.TrimSpace(req.Text)
		if text == "" {
			writeEditForward(w, http.StatusBadRequest, editForwardResponse{Message: "text must not be empty"})
			return
		}
		// A marker cannot supply the original text that an archived edit preserves.
		var marker bool
		if err := store.db.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM messages WHERE id=? AND chat_jid=? AND media_type='undecryptable')`, id, chat.String()).Scan(&marker); err != nil {
			writeEditForward(w, http.StatusInternalServerError, editForwardResponse{Message: "Failed to look up message: " + err.Error()})
			return
		}
		if marker {
			writeEditForward(w, http.StatusNotFound, editForwardResponse{Message: "Message has not been decrypted in the local archive"})
			return
		}
		isFromMe, err := store.GetMessageIsFromMe(id, chat.String())
		if err != nil {
			writeEditForward(w, http.StatusInternalServerError, editForwardResponse{Message: "Failed to look up message: " + err.Error()})
			return
		}
		if isFromMe == nil {
			writeEditForward(w, http.StatusNotFound, editForwardResponse{Message: "Message not found in local archive"})
			return
		}
		if !*isFromMe {
			writeEditForward(w, http.StatusForbidden, editForwardResponse{Message: "Only messages sent by this account can be edited"})
			return
		}
		if len(guards) > 0 && !guards[0](w, r, chat.String()) {
			return
		}
		editTimestamp, err := edit(r.Context(), chat, id, text)
		if err != nil {
			writeEditForward(w, http.StatusBadGateway, editForwardResponse{Message: "Edit failed: " + err.Error()})
			return
		}
		if !storeWrite("edited message", id, chat.String(), func() error { return store.UpdateMessageContent(id, chat.String(), text, editTimestamp) }) {
			writeEditForward(w, http.StatusOK, editForwardResponse{Success: true, Message: "Message edited (archive update failed; the remote edit already succeeded, do not repeat it)", MessageID: id, ChatJID: chat.String()})
			return
		}
		writeEditForward(w, http.StatusOK, editForwardResponse{Success: true, Message: "Message edited", MessageID: id, ChatJID: chat.String()})
	}
}

// forwardDeps: storage, recipient registration, media fetch and send are injected.
type forwardDeps struct {
	lookup           func(id, chatJID string) (source forwardSource, found bool, err error)
	resolveRecipient func(context.Context, http.ResponseWriter, string) (string, bool)
	download         mediaDownloader
	send             sendFunc
	allowSend        func(http.ResponseWriter, *http.Request, ...string) bool
}

func handleForwardMessage(deps forwardDeps, policy chatPolicyResolver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		policy := policy.effective(r.Context())
		if r.Method != http.MethodPost {
			writeEditForward(w, http.StatusMethodNotAllowed, editForwardResponse{Message: "method not allowed"})
			return
		}
		var req forwardRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeEditForward(w, http.StatusBadRequest, editForwardResponse{Message: "Invalid request format"})
			return
		}
		chat, id, ok := parseChatAndMessage(w, policy, req.ChatJID, req.MessageID)
		if !ok {
			return
		}
		to, err := normalizePhoneRecipient(strings.TrimSpace(req.ToChatJID))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if to == "" {
			writeEditForward(w, http.StatusBadRequest, editForwardResponse{Message: "to_chat_jid is required"})
			return
		}
		typed, ok := authorizeChat(w, policy, to, true)
		if !ok {
			return
		}
		to = typed.String()
		source, found, err := deps.lookup(id, chat.String())
		content, mediaType := source.content, source.mediaType
		if err != nil {
			writeEditForward(w, http.StatusInternalServerError, editForwardResponse{Message: "Failed to look up message: " + err.Error()})
			return
		}
		if !found {
			writeEditForward(w, http.StatusNotFound, editForwardResponse{Message: "Message not found in local archive"})
			return
		}
		switch mediaType {
		case "", "location", "poll", "reaction", "poll_vote":
			if mediaType != "" {
				writeEditForward(w, http.StatusBadRequest, editForwardResponse{Message: "cannot forward a " + mediaType})
				return
			}
			if strings.TrimSpace(content) == "" {
				writeEditForward(w, http.StatusBadRequest, editForwardResponse{Message: "message has no text to forward"})
				return
			}
		}
		// The typed target was checked before any registration lookup. Reuse
		// /api/send's registered-number check before downloading media or sending.
		if deps.resolveRecipient == nil {
			writeError(w, http.StatusInternalServerError, "Recipient resolver is not configured")
			return
		}
		sendCtx, cancelSend := requestContext(r, sendDeadline)
		// Keep the same context through registration and send; the source may
		// be refreshed in place after downloading media.
		sendCtx = context.WithValue(sendCtx, forwardedSendKey{}, &source)
		if mediaType != "" {
			// The downloaded path uses a category name, not a caller filename.
			sendCtx = context.WithValue(sendCtx, cachedForwardMIMEKey{}, true)
			sendCtx = context.WithValue(sendCtx, forwardSourceKey{}, &source)
		}
		defer cancelSend()
		sendCtx = withSendReservation(sendCtx)
		to, ok = deps.resolveRecipient(sendCtx, w, to)
		if !ok {
			return
		}
		mediaPath := ""
		if mediaType != "" {
			ctx, cancel := context.WithTimeout(sendCtx, downloadDeadline)
			defer cancel()
			okDl, downloadedKind, _, path, dlErr := deps.download(ctx, id, chat.String())
			if dlErr != nil || !okDl {
				msg := "media is not available to forward"
				if dlErr != nil {
					msg += ": " + dlErr.Error()
				}
				if code := permanentMediaCode(dlErr); code != "" {
					writeErrorCode(w, http.StatusInternalServerError, code, msg)
					return
				}
				if writeMediaRetryBackoff(w, dlErr, msg) {
					return
				}
				writeEditForward(w, http.StatusBadGateway, editForwardResponse{Message: msg})
				return
			}
			mediaPath = path
			// A phone retry can refresh the row while retrieving these bytes.
			// Read its presentation again instead of carrying stale metadata.
			current, found, err := deps.lookup(id, chat.String())
			if err != nil || !found || current.mediaType != downloadedKind {
				writeEditForward(w, http.StatusBadGateway, editForwardResponse{Message: "Media archive changed while forwarding"})
				return
			}
			// Update before the sender reads it; keep the exact registration
			// context and its budget, without creating another deadline.
			source = current
		}
		if deps.allowSend != nil && !deps.allowSend(w, r.WithContext(sendCtx), to) {
			return
		}
		success, msg, sent := deps.send(sendCtx, to, content, mediaPath, "", "", "", nil)
		if !success {
			if sent.ErrorCode != "" {
				writeErrorCode(w, sendErrorStatus(sent.ErrorCode), sent.ErrorCode, msg)
				return
			}
			writeEditForward(w, http.StatusBadGateway, editForwardResponse{Message: "Forward failed: " + msg})
			return
		}
		resp := editForwardResponse{Success: true, Message: "Message forwarded", MessageID: sent.ID, ChatJID: sent.ChatJID}
		if !sent.Timestamp.IsZero() {
			resp.Timestamp = sent.Timestamp.UTC().Format(time.RFC3339)
		}
		writeEditForward(w, http.StatusOK, resp)
	}
}

// messageContentLookup reads content and media_type for forwarding.
func (store *MessageStore) messageContentLookup(id, chatJID string) (forwardSource, bool, error) {
	source := forwardSource{id: id}
	var presentation sql.NullString
	var sha []byte
	err := store.db.QueryRow(`SELECT content, COALESCE(media_type, ''), COALESCE(filename, ''), media_presentation, file_sha256, forwarding_score FROM messages WHERE id = ? AND chat_jid = ?`, id, chatJID).Scan(&source.content, &source.mediaType, &source.filename, &presentation, &sha, &source.forwardingScore)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return forwardSource{}, false, nil
		}
		return forwardSource{}, false, err
	}
	if presentation.Valid {
		source.presentation = readMediaPresentation(presentation.String, source.mediaType, sha)
	}
	return source, true, nil
}
