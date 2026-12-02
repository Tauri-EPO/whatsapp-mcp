package main

// POST /api/poll/send creates a native poll. GET /api/poll stays the read-only
// tally: one path cannot be both, because read-only mode and the tool lists
// classify a route, not a method. whatsmeow does not echo this client's own
// sends, so the handler archives the message row and the polls row itself.
// SendMessage stores the secret BuildPollCreation attaches, which later vote
// decryption needs.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

const (
	pollMinOptions       = 2
	pollMaxOptions       = 12
	pollQuestionMaxRunes = 255
	pollOptionMaxRunes   = 100
)

type sendPollRequest struct {
	ChatJID         string   `json:"chat_jid"`
	Question        string   `json:"question"`
	Options         []string `json:"options"`
	SelectableCount *int     `json:"selectable_count"`
}

// validatePollCreation trims and bounds a poll before any lookup or send.
// An omitted selectable count is a single choice. whatsmeow turns an out-of-range
// count into unlimited, so that range is rejected here.
func validatePollCreation(question string, options []string, selectable *int) (*pollCreation, string) {
	question = strings.TrimSpace(question)
	if question == "" {
		return nil, "question is required"
	}
	if utf8.RuneCountInString(question) > pollQuestionMaxRunes {
		return nil, "question must be at most 255 characters"
	}
	cleaned := make([]string, 0, len(options))
	seen := make(map[string]struct{}, len(options))
	for _, option := range options {
		option = strings.TrimSpace(option)
		if option == "" {
			return nil, "options must not be empty"
		}
		if utf8.RuneCountInString(option) > pollOptionMaxRunes {
			return nil, "each option must be at most 100 characters"
		}
		if _, ok := seen[option]; ok {
			return nil, "options must be unique"
		}
		seen[option] = struct{}{}
		cleaned = append(cleaned, option)
	}
	if len(cleaned) < pollMinOptions || len(cleaned) > pollMaxOptions {
		return nil, "options must contain 2 to 12 choices"
	}
	count := 1
	if selectable != nil {
		count = *selectable
	}
	if count < 1 || count > len(cleaned) {
		return nil, "selectable_count must be from 1 to the number of options"
	}
	return &pollCreation{Question: question, Options: cleaned, SelectableCount: count}, ""
}

func (b *Bridge) pollMessage(client *whatsmeow.Client, poll *pollCreation) *waE2E.Message {
	if b.buildPoll != nil {
		return b.buildPoll(poll.Question, poll.Options, poll.SelectableCount)
	}
	if client == nil {
		return nil
	}
	return client.BuildPollCreation(poll.Question, poll.Options, poll.SelectableCount)
}

func applyPollEphemeral(msg *waE2E.Message, settings ChatEphemeralSettings) {
	if msg == nil || settings.Expiration == 0 || settings.SettingTimestamp == 0 {
		return
	}
	creation := msg.GetPollCreationMessage()
	if creation == nil {
		return
	}
	creation.ContextInfo = mergeEphemeralContextInfo(creation.GetContextInfo(), settings)
}

func (b *Bridge) persistOutboundPoll(storage types.JID, sent sentMessage, poll *pollCreation) (string, error) {
	chatJID, err := b.persistOutbound(storage, sent, pollContent(poll), outboundMedia{mediaType: "poll"}, "")
	if err != nil {
		return chatJID, err
	}
	if storeErr := b.retryBusy(func() error {
		return b.Store.StorePoll(sent.ID, chatJID, poll, sent.Timestamp)
	}); storeErr != nil {
		b.noteStoreFailure("outbound poll", sent.ID, chatJID, storeErr)
		return chatJID, storeErr
	}
	return chatJID, nil
}

// handleSendPoll serves POST /api/poll/send.
func (b *Bridge) handleSendPoll() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req sendPollRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request format")
			return
		}
		poll, problem := validatePollCreation(req.Question, req.Options, req.SelectableCount)
		if problem != "" {
			writeError(w, http.StatusBadRequest, problem)
			return
		}
		recipient, err := normalizePhoneRecipient(strings.TrimSpace(req.ChatJID))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if recipient == "" {
			writeError(w, http.StatusBadRequest, "chat_jid is required")
			return
		}
		typed, ok := authorizeChat(w, b.Policy.effective(r.Context()), recipient, true)
		if !ok {
			return
		}
		recipient = typed.String()

		ctx, cancel := requestContext(r, sendDeadline)
		defer cancel()
		recipient, ok = b.registeredRecipient(ctx, w, recipient, nil)
		if !ok {
			return
		}

		ctx = withSendReservation(ctx)
		attempted := false
		defer func() {
			if !attempted {
				b.releaseSend(ctx)
			}
		}()
		if !b.allowSend(w, r.WithContext(ctx), recipient) {
			return
		}

		client := b.currentClient()
		if client == nil {
			writeError(w, http.StatusInternalServerError, notConnectedMessage)
			return
		}
		storage, err := parseRecipientJID(recipient)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var settings ChatEphemeralSettings
		if b.Store != nil {
			lookup, lookupErr := outboundLookupChatJID(ctx, client, storage)
			if lookupErr != nil {
				writeError(w, http.StatusInternalServerError, lookupErr.Error())
				return
			}
			settings, err = b.Store.outboundChatSettings(ctx, lookup.String())
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusInternalServerError, "Error loading chat settings")
				return
			}
		}
		if err := ctx.Err(); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		msg := b.pollMessage(client, poll)
		if msg == nil || extractPollCreation(msg) == nil {
			writeError(w, http.StatusInternalServerError, "poll message could not be built")
			return
		}
		applyPollEphemeral(msg, settings)
		wire, err := resolveRecipientJIDContext(ctx, client, recipient)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if b.Log != nil {
			b.Log.Debugf("→ /api/poll/send chat=%q question_len=%d options=%d selectable=%d",
				recipient, utf8.RuneCountInString(poll.Question), len(poll.Options), poll.SelectableCount)
		}
		send := b.sendMessage
		if send == nil {
			send = sendWithPermissions(client.SendMessage)
		}
		attempted = true
		resp, err := send(ctx, wire, msg)
		if err != nil {
			if definitiveSendRefusal(err) {
				b.releaseSend(ctx)
			}
			if errors.Is(err, whatsmeow.ErrNoPermissionInGroup) {
				writeErrorCode(w, http.StatusForbidden, groupPermissionCode, groupPermissionMessage)
				return
			}
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("Error sending poll: %v", err))
			return
		}
		sent := sentMessage{ID: resp.ID, Timestamp: resp.Timestamp}
		if sent.Timestamp.IsZero() {
			sent.Timestamp = time.Now()
		}
		chatJID := storage.String()
		var persistErr error
		if b.Store != nil && client.Store != nil && client.Store.ID != nil {
			chatJID, persistErr = b.persistOutboundPoll(storage, sent, poll)
		} else {
			persistErr = errors.New("paired client required to archive the sent poll")
			b.noteStoreFailure("outbound poll", sent.ID, chatJID, persistErr)
		}
		if b.Log != nil {
			b.Log.Debugf("← /api/poll/send id=%q chat=%q", sent.ID, chatJID)
		}
		writeJSON(w, http.StatusOK, SendMessageResponse{
			Success:   true,
			Message:   outboundSendStatus(recipient, persistErr),
			MessageID: sent.ID,
			ChatJID:   chatJID,
			Timestamp: sent.Timestamp.UTC().Format(time.RFC3339),
		})
	}
}
