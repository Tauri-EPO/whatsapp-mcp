package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"go.mau.fi/whatsmeow/types"
)

// maxMediaBase64Bytes is the maximum file size that will be base64-encoded and
// included in a webhook payload. Files larger than this limit are skipped to
// avoid excessive memory use and oversized HTTP requests.
const maxMediaBase64Bytes = 10 * 1024 * 1024 // 10 MB

// defaultWebhookURL is used when WEBHOOK_URL is not set. It must never receive
// the bridge token: unlike an operator-configured WEBHOOK_URL, nothing has
// vetted this address, so any other local process that happens to bind this
// port could otherwise capture the token just by being reachable.
const defaultWebhookURL = "http://localhost:8769/whatsapp/webhook"

// webhookSender POSTs inbound-message events to WEBHOOK_URL. One instance
// lives on Bridge; tests build their own with a test server as defaultURL.
type webhookSender struct {
	client *http.Client
	// token is the shared bridge token attached as "X-Bridge-Token" to every
	// outbound POST — the same token the bridge requires on inbound /api/*
	// requests. Empty (no token configured) omits the header so deployments
	// that predate the token rollout keep working. A dedicated header is used
	// rather than Authorization so it never collides with a receiver's own
	// Authorization-based auth (e.g. HTTP Basic auth derived from credentials
	// embedded in WEBHOOK_URL). Receivers accept it via this header or
	// "Authorization: Bearer".
	token string
	// defaultURL is used when WEBHOOK_URL is unset (see defaultWebhookURL).
	defaultURL string
	// enabled mirrors WEBHOOK_ENABLED and url WEBHOOK_URL ("" = unset), both
	// read once when the sender is built instead of on every message.
	enabled bool
	url     string
	// failures counts POSTs that errored or got a non-2xx (nil = not counted).
	failures *atomic.Int64
}

// newWebhookSender builds the production sender. The 30-second timeout
// prevents a slow or unreachable webhook from blocking message handling
// indefinitely. Redirects are never followed: WEBHOOK_URL is a single
// operator-configured endpoint, not a browsable URL, and following a 3xx
// would forward X-Bridge-Token to whatever host the redirect names — Go only
// strips Authorization/Cookie on cross-origin redirects, not custom headers.
//
// enabled is WEBHOOK_ENABLED as main() resolved it (env_bool.go).
func newWebhookSender(token string, enabled bool) *webhookSender {
	return &webhookSender{
		client: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		token:      token,
		defaultURL: defaultWebhookURL,
		enabled:    enabled,
		url:        os.Getenv("WEBHOOK_URL"),
	}
}

// Enabled reports whether outbound webhooks are on (WEBHOOK_ENABLED at startup).
func (w *webhookSender) Enabled() bool { return w != nil && w.enabled }

// forwardsToWebhook is shared by text, images and reactions. Status, channels
// and broadcast lists are stored regardless, but require separate opt-ins to
// reach a webhook intended for conversations. The global/self gates always win.
func (b *Bridge) forwardsToWebhook(chat types.JID, fromMe bool, original ...types.JID) bool {
	return b.Webhook.Enabled() && b.webhookChatAllowed(b.Policy, chat, fromMe, original...)
}

// Admit arrivals eligible for either sender, including arrivals while the
// configured runtime receiver is disabled (which must count as delivery loss).
// runtime is the receiver generation whose filters admitted the message.
func (b *Bridge) messageWebhookAllowed(policy chatPolicyResolver, chat types.JID, fromMe bool, original ...types.JID) (legacy bool, runtime *runtimeWebhookGeneration) {
	legacy = b.Webhook.Enabled() && b.webhookFilters().allows(chat, fromMe)
	receiver := b.RuntimeWebhook.subscriber("message.received")
	if receiver != nil && receiver.filters.allows(chat, fromMe) {
		runtime = receiver
	}
	if (legacy || runtime != nil) && !b.webhookIdentityAllowed(policy.effective(b.ctx), chat, original...) {
		b.Log.Debugf("Message not forwarded: chat allow-list")
		return false, nil
	}
	// The receiver's own list only narrows that receiver, after the effective
	// policy; withholding here is a choice, not a delivery loss (nothing queued).
	byList := runtime != nil && runtime.chats != nil && !b.webhookIdentityAllowed(*runtime.chats, chat, original...)
	if byList {
		runtime = nil
	}
	if !legacy && runtime == nil {
		b.logWebhookWithheld(chat, fromMe, receiver, byList)
	}
	return legacy, runtime
}

func (b *Bridge) webhookChatAllowed(policy chatPolicyResolver, chat types.JID, fromMe bool, original ...types.JID) bool {
	return b.webhookFilters().allows(chat, fromMe) && b.webhookIdentityAllowed(policy.effective(b.ctx), chat, original...)
}

func (b *Bridge) webhookFilters() runtimeWebhookFilters {
	return runtimeWebhookFilters{ForwardSelf: b.ForwardSelf, ForwardStatus: b.ForwardStatus, ForwardChannels: b.ForwardChannels, ForwardBroadcasts: b.ForwardBroadcasts}
}

func (b *Bridge) webhookIdentityAllowed(policy chatPolicy, chat types.JID, original ...types.JID) bool {
	lookup := func(ctx context.Context, j types.JID) (types.JID, error) {
		return lookupAltJID(ctx, b.currentClient(), j)
	}
	allowed := policy.allowsIdentity(b.ctx, chat, lookup)
	for _, j := range original {
		allowed = allowed || policy.allowsIdentity(b.ctx, j, lookup)
	}
	return allowed
}

func (f runtimeWebhookFilters) allows(chat types.JID, fromMe bool) bool {
	return f.withheldBy(chat, fromMe) == ""
}

// withheldBy names the filter that refuses the message, "" when none does.
func (f runtimeWebhookFilters) withheldBy(chat types.JID, fromMe bool) string {
	switch {
	case fromMe && !f.ForwardSelf:
		return "forward_self"
	case isStatusChat(chat):
		if !f.ForwardStatus {
			return "forward_status"
		}
	case chat.Server == types.NewsletterServer:
		if !f.ForwardChannels {
			return "forward_channels"
		}
	case chat.Server == types.BroadcastServer:
		if !f.ForwardBroadcasts {
			return "forward_broadcasts"
		}
	default:
		switch chat.Server {
		case types.DefaultUserServer, types.HiddenUserServer, types.HostedServer, types.HostedLIDServer, types.GroupServer:
		default:
			return "namespace"
		}
	}
	return ""
}

var webhookFilterEnv = map[string]string{"forward_self": forwardSelfEnv, "forward_status": webhookForwardStatusEnv, "forward_channels": webhookForwardChannelsEnv, "forward_broadcasts": webhookForwardBroadcastsEnv}

// Names what withheld the message from each sender: a deployment key or the
// runtime receiver's own filter. Never the chat or message identifiers.
func (b *Bridge) logWebhookWithheld(chat types.JID, fromMe bool, receiver *runtimeWebhookGeneration, byList bool) {
	origin := func(filter string, cfg *runtimeWebhookConfig) string {
		if filter == "namespace" {
			return fmt.Sprintf("namespace %q", chat.Server)
		}
		if cfg != nil && (filter == "forward_self" && cfg.ForwardSelf != nil || filter == "forward_channels" && cfg.ForwardChannels != nil || filter == "forward_broadcasts" && cfg.ForwardBroadcasts != nil) {
			return "receiver filter " + filter + "=false"
		}
		return "deployment " + webhookFilterEnv[filter] + "=false"
	}
	legacy, runtime := "WEBHOOK_ENABLED=false", "no receiver for message.received"
	if b.Webhook.Enabled() {
		legacy = origin(b.webhookFilters().withheldBy(chat, fromMe), nil)
	}
	if byList {
		runtime = "receiver filter allowed_chats"
	} else if receiver != nil {
		runtime = origin(receiver.filters.withheldBy(chat, fromMe), &receiver.config)
	}
	b.Log.Debugf("Message not forwarded: legacy webhook: %s; runtime webhook: %s", legacy, runtime)
}

// WebhookPayload represents the data sent to the webhook
type WebhookPayload struct {
	EventType       string   `json:"eventType,omitempty"`
	Sender          string   `json:"sender"`
	Content         string   `json:"content"`
	ChatJID         string   `json:"chatJID"`
	IsFromMe        bool     `json:"isFromMe"`
	QuotedMessageId string   `json:"quotedMessageId,omitempty"`
	QuotedSender    string   `json:"quotedSender,omitempty"`
	QuotedContent   string   `json:"quotedContent,omitempty"`
	QuotedIsFromMe  *bool    `json:"quotedIsFromMe,omitempty"`
	MentionedJIDs   []string `json:"mentionedJids,omitempty"`
	// MentionsMe is true when this account was one of MentionedJIDs. Absent
	// otherwise, so a payload with no mention stays the shape it had before.
	MentionsMe bool `json:"mentionsMe,omitempty"`
	// Mentions is the same list with phone, LID and saved name filled in from
	// the local store. MentionedJIDs stays the raw strings.
	Mentions []webhookMention `json:"mentions,omitempty"`
	// Additive name fields. MentionedNames matches MentionedJIDs in order and
	// length; a null entry has no saved, push or verified name.
	SenderName        string    `json:"sender_name,omitempty"`
	SenderNameUnknown bool      `json:"sender_name_unknown,omitempty"`
	MentionedNames    []*string `json:"mentioned_names,omitempty"`
	MentionsOwner     bool      `json:"mentions_owner,omitempty"`
	// Media fields - populated when the message contains an image attachment
	MessageID     string `json:"messageId,omitempty"`
	MediaType     string `json:"mediaType,omitempty"`
	MimeType      string `json:"mimeType,omitempty"`
	MediaFilename string `json:"mediaFilename,omitempty"`
	MediaBase64   string `json:"mediaBase64,omitempty"`
	// Stored is only ever sent as false: the bridge could not write this
	// message, so its ID resolves to nothing (download_media, a quote). Absent
	// means stored (issue #518).
	Stored *bool `json:"stored,omitempty"`
	// Reaction fields - populated when EventType is "reaction".
	ReactionToMessageID string  `json:"reactionToMessageId,omitempty"`
	ReactionEmoji       *string `json:"reactionEmoji,omitempty"`
	ReactionRemoved     *bool   `json:"reactionRemoved,omitempty"`
}

// sendWebhookPayload marshals and POSTs a WebhookPayload to the configured webhook URL.
func (w *webhookSender) sendPayload(payload WebhookPayload) {
	w.sendJSON(context.Background(), payload)
}

func (w *webhookSender) sendJSON(ctx context.Context, payload any) {
	// WEBHOOK_ENABLED=false turns outbound webhooks off entirely. An empty
	// WEBHOOK_URL cannot serve that purpose: os.Getenv cannot tell "unset"
	// from "explicitly empty", and empty deliberately falls back to
	// defaultWebhookURL below. Deployments with no webhook consumer would
	// otherwise POST to that default for every message and log a connection
	// refused error each time.
	if !w.enabled {
		return
	}

	webhookURL := w.url
	explicitlyConfigured := webhookURL != ""
	if !explicitlyConfigured {
		webhookURL = w.defaultURL
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		bridgeLog.Errorf("marshaling webhook payload: %v", err)
		return
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewBuffer(jsonData))
	if err != nil {
		bridgeLog.Errorf("building webhook request: %v", err)
		return
	}
	req.Header.Set("Content-Type", jsonContentType)
	// Authenticate to the hub's fail-closed inbound webhook route with the
	// shared bridge token, via a dedicated header so it can never clobber a
	// receiver's own Authorization-based auth (see the token field doc
	// comment above). Only attach it when BOTH a token is configured AND
	// WEBHOOK_URL was explicitly set by the operator — the bridge token also
	// authorizes /api/* calls like sending messages, and the implicit local
	// default is not a destination anyone vetted, so it must never receive it.
	if w.token != "" && explicitlyConfigured {
		req.Header.Set("X-Bridge-Token", w.token)
	}

	resp, err := w.client.Do(req)
	if err != nil {
		w.countFailure()
		bridgeLog.Errorf("sending webhook: %v", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		bridgeLog.Debugf("✓ Webhook sent")
	} else {
		w.countFailure()
		bridgeLog.Warnf("Webhook failed with status %d", resp.StatusCode)
	}
}

// SendWebhook sends a text-only message to the webhook endpoint. New callers
// should use SendWebhookWithMessageID so receiver-side idempotency can identify
// repeated WhatsApp events; this wrapper remains for compatibility.
func (w *webhookSender) SendWebhook(sender, content, chatJID string, isFromMe bool, quotedMessageId, quotedSender, quotedContent string, quotedIsFromMe *bool, mentionedJIDs []string) {
	w.SendWebhookWithMessageID(sender, content, chatJID, isFromMe, quotedMessageId, quotedSender, quotedContent, quotedIsFromMe, mentionedJIDs, "", true, webhookMentionView{})
}

// storedField renders WebhookPayload.Stored: nothing for a stored message.
func storedField(stored bool) *bool {
	if stored {
		return nil
	}
	return &stored
}

// SendWebhookWithMessageID sends a text-only message and preserves the native
// WhatsApp message ID in the payload for downstream idempotency.
func (w *webhookSender) SendWebhookWithMessageID(sender, content, chatJID string, isFromMe bool, quotedMessageId, quotedSender, quotedContent string, quotedIsFromMe *bool, mentionedJIDs []string, messageID string, stored bool, view webhookMentionView) {
	w.sendPayload(WebhookPayload{
		Sender:          sender,
		Content:         content,
		ChatJID:         chatJID,
		IsFromMe:        isFromMe,
		QuotedMessageId: quotedMessageId,
		QuotedSender:    quotedSender,
		QuotedContent:   quotedContent,
		QuotedIsFromMe:  quotedIsFromMe,
		MentionedJIDs:   mentionedJIDs,
		MessageID:       messageID,
		Stored:          storedField(stored),
	}.withMentionView(view))
}

// webhookMedia reads a cached media file for the webhook: the MIME type sniffed
// from its first bytes (never the generated extension, which is always .jpg for
// an image) and, when the file fits maxMediaBase64Bytes, its content. On any
// failure it says why at WARN and returns no bytes, so the webhook still goes
// out with the caption.
//
// The file is named the way downloadMedia named it, chat directory and file
// name, and opened through the store root. The absolute path downloadMedia
// returns was checked when the file was written, which is not a control at the
// read: a component swapped for a symlink in between would have had another
// file encoded into the payload and sent to WEBHOOK_URL (issue #493). Two
// things stand in the way now. Nothing is followed, not even a link that stays
// inside the store (openStoreMedia). And the bytes must be the ones the message
// declared: their SHA-256 is compared with wantSHA256, the message's own
// file_sha256, because a hard link or a rename can put another regular file of
// the store (the token, a database) under the cached name without any link.
// Without a hash to compare with, nothing is sent.
func (b *Bridge) webhookMedia(chatJID, filename string, wantSHA256 []byte) (mimeType string, data []byte) {
	row := mediaRow{ChatJID: chatJID}
	if b.mediaStorage().Backend() == "s3" {
		var id string
		if err := b.Store.db.QueryRowContext(b.ctx, `SELECT r.id FROM media_cache_refs r JOIN media_cache c ON c.sha256=r.sha256 JOIN messages m ON m.id=r.id AND m.chat_jid=r.chat_jid WHERE r.chat_jid=? AND c.sha256=? AND c.sha256=m.file_sha256 LIMIT 1`, chatJID, wantSHA256).Scan(&id); err != nil {
			return sniffMIME(nil), nil
		}
		var err error
		row, err = b.Store.MediaRow(id, chatJID)
		if err != nil {
			return sniffMIME(nil), nil
		}
	}
	ctx := b.ctx
	if b.mediaStorage().Backend() == "s3" {
		// Media is optional in a webhook. A slow remote transfer must not hold
		// the synchronous WhatsApp event consumer; normal caching stays queued.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
	}
	f, size, err := b.mediaStorage().Open(ctx, row, filename)
	if err != nil {
		b.Log.Warnf("Could not open media file for the webhook: %v", err)
		return sniffMIME(nil), nil
	}
	defer func() { _ = f.Close() }()
	if size > maxMediaBase64Bytes {
		b.Log.Warnf("Media file too large for base64 encoding (%d bytes), skipping MediaBase64", size)
		head := make([]byte, 512)
		n, _ := io.ReadFull(f, head)
		return sniffMIME(head[:n]), nil
	}
	// The cap is on the handle being read: exactly the size it reported, so a
	// file that grows afterwards cannot put more than the limit in memory.
	data = make([]byte, size)
	if _, err := io.ReadFull(f, data); err != nil {
		b.Log.Warnf("Could not read media file for base64 encoding: %v", err)
		return sniffMIME(nil), nil
	}
	if sum := sha256.Sum256(data); len(wantSHA256) == 0 || !bytes.Equal(sum[:], wantSHA256) {
		b.Log.Warnf("Cached media is not the file the message declared (SHA-256 differs or is unknown); sending the webhook without it")
		return sniffMIME(nil), nil
	}
	return sniffMIME(data), data
}

// sniffMIME is the content type of a file from its first bytes, and
// application/octet-stream when there are none to look at.
func sniffMIME(head []byte) string {
	if len(head) == 0 {
		return "application/octet-stream"
	}
	return http.DetectContentType(head)
}

// openStoreMedia opens store/<chatDir>/<name> for reading and returns its
// size. Where the file is and what may stand under that name is the one rule of
// media_cache_path.go, shared with the download and the purge: plain
// components, the chat's own directory opened and pinned, a regular file,
// nothing followed. What is added here is the open itself: the handle is
// compared with what the lookup saw, so a name swapped for a link between the
// two is a different file and is refused.
func openStoreMedia(root *os.Root, chatDir, name string) (*os.File, int64, error) {
	if err := checkMediaPathComponents(chatDir, name); err != nil {
		return nil, 0, err
	}
	dir, err := openChatMediaDir(root, chatDir)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = dir.Close() }()
	seen, err := statCachedMedia(dir, name)
	if err != nil {
		return nil, 0, err
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, 0, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(seen, opened) {
		_ = f.Close()
		return nil, 0, errors.New("cached media changed while it was being opened")
	}
	return f, opened.Size(), nil
}

// SendWebhookWithMedia sends a message to the webhook endpoint including the
// base64-encoded image bytes in media (Bridge.webhookMedia reads them). With no
// bytes the webhook is still sent – just without the MediaBase64 field, so the
// text caption is not lost.
func (w *webhookSender) SendWebhookWithMedia(
	sender, content, chatJID string,
	isFromMe bool,
	quotedMessageId, quotedSender, quotedContent string,
	quotedIsFromMe *bool, mentionedJIDs []string,
	messageID, mediaType, mimeType, mediaFilename string, media []byte, stored bool,
	view webhookMentionView,
) {
	if !w.enabled {
		return
	}

	var mediaBase64 string
	if len(media) > 0 {
		mediaBase64 = base64.StdEncoding.EncodeToString(media)
	}

	w.sendPayload(WebhookPayload{
		Sender:          sender,
		Content:         content,
		ChatJID:         chatJID,
		IsFromMe:        isFromMe,
		QuotedMessageId: quotedMessageId,
		QuotedSender:    quotedSender,
		QuotedContent:   quotedContent,
		QuotedIsFromMe:  quotedIsFromMe,
		MentionedJIDs:   mentionedJIDs,
		MessageID:       messageID,
		MediaType:       mediaType,
		MimeType:        mimeType,
		MediaFilename:   mediaFilename,
		MediaBase64:     mediaBase64,
		Stored:          storedField(stored),
	}.withMentionView(view))
}

// SendReactionWebhook sends a typed reaction event to the webhook endpoint.
func (w *webhookSender) SendReactionWebhook(sender, chatJID string, isFromMe bool, messageID, reactionToMessageID, emoji string, stored bool, senderName string, senderUnknown bool) {
	removed := emoji == ""
	w.sendPayload(WebhookPayload{
		EventType:           "reaction",
		Sender:              sender,
		Content:             emoji,
		ChatJID:             chatJID,
		IsFromMe:            isFromMe,
		MessageID:           messageID,
		MediaType:           "reaction",
		ReactionToMessageID: reactionToMessageID,
		Stored:              storedField(stored),
		ReactionEmoji:       &emoji,
		ReactionRemoved:     &removed,
		SenderName:          senderName,
		SenderNameUnknown:   senderUnknown,
	})
}

func (payload WebhookPayload) withMentionView(view webhookMentionView) WebhookPayload {
	payload.MentionsMe = view.Me
	payload.Mentions = view.Items
	payload.SenderName = view.SenderName
	payload.SenderNameUnknown = view.SenderUnknown
	payload.MentionedNames = view.Names
	payload.MentionsOwner = view.Owner
	return payload
}

func (w *webhookSender) countFailure() {
	if w != nil && w.failures != nil {
		w.failures.Add(1)
	}
}

// webhookMention is one @-mention with the phone, LID and saved name filled
// from the local store. Empty fields are omitted.
type webhookMention struct {
	JID   string `json:"jid,omitempty"`
	Phone string `json:"phone,omitempty"`
	LID   string `json:"lid,omitempty"`
	Name  string `json:"name,omitempty"`
	IsMe  bool   `json:"isMe,omitempty"`
}

// webhookMentionView is the mention half of one inbound payload.
type webhookMentionView struct {
	Me            bool
	Items         []webhookMention
	Owner         bool
	Names         []*string
	SenderName    string
	SenderUnknown bool
}

// runtime returns the same mentions for the snake_case receiver payload.
func (view webhookMentionView) runtime() []runtimeMention {
	if len(view.Items) == 0 {
		return nil
	}
	out := make([]runtimeMention, len(view.Items))
	for i, item := range view.Items {
		out[i] = runtimeMention(item)
	}
	return out
}

// webhookMentionView reports whether this account was mentioned. The mentions
// object (phone, LID and isMe per person) is attached only when
// WHATSAPP_WEBHOOK_RESOLVE_MENTIONS is on. sender names and mentioned_names
// always come from the local contact store, in resolvePersonName order.
func (b *Bridge) webhookMentionView(raw []string) webhookMentionView {
	view := webhookMentionView{}
	if b == nil || len(raw) == 0 {
		return view
	}
	client := b.currentClient()
	phone, lid := "", ""
	if client != nil {
		ctx := b.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		phoneJID, lidJID := clientIdentity(client)(ctx)
		phone, lid = phoneJID.User, lidJID.User
	}
	var alt func(types.JID) types.JID
	var nameOf func(types.JID) string
	if client != nil {
		alt = storeAltJID(client)
		nameOf = storePersonName(client)
	}
	view.Names = mentionDisplayNames(raw, alt, nameOf)
	view.Owner = mentionTargetsUsers(raw, b.OwnerUsers)
	view.Me = mentionTargetsOwner(raw, phone, lid)
	if b.WebhookResolveMentions {
		me, items := resolveWebhookMentions(raw, phone, lid, alt, nameOf)
		view.Me = me
		view.Items = items
	}
	return view
}

// mentionTargetsOwner is the default mentionsMe check: the raw mention user
// equals this account's phone or LID. It does not resolve anyone else.
func mentionTargetsOwner(raw []string, ownerPhone, ownerLID string) bool {
	if ownerPhone == "" && ownerLID == "" {
		return false
	}
	for _, rawJID := range raw {
		parsed, err := types.ParseJID(strings.TrimSpace(rawJID))
		if err != nil || parsed.User == "" {
			continue
		}
		parsed = parsed.ToNonAD()
		if parsed.Server != types.DefaultUserServer && parsed.Server != types.HiddenUserServer {
			continue
		}
		if parsed.User == ownerPhone || parsed.User == ownerLID {
			return true
		}
	}
	return false
}

// resolveWebhookMentions turns mention JIDs into phone, LID and a saved name.
// ownerPhone and ownerLID are bare users; either may be empty. alt and nameOf
// may be nil. Unparsable values and non-user servers are skipped.
func resolveWebhookMentions(raw []string, ownerPhone, ownerLID string, alt func(types.JID) types.JID, nameOf func(types.JID) string) (bool, []webhookMention) {
	seen := map[string]struct{}{}
	var items []webhookMention
	me := false
	for _, rawJID := range raw {
		parsed, err := types.ParseJID(strings.TrimSpace(rawJID))
		if err != nil || parsed.User == "" {
			continue
		}
		parsed = parsed.ToNonAD()
		if _, ok := seen[parsed.User+"@"+parsed.Server]; ok {
			continue
		}
		seen[parsed.User+"@"+parsed.Server] = struct{}{}
		var phone, lid string
		var phoneJID, lidJID types.JID
		switch parsed.Server {
		case types.HiddenUserServer:
			lid = parsed.User
			lidJID = parsed
			if alt != nil {
				other := alt(parsed).ToNonAD()
				if other.Server == types.DefaultUserServer && other.User != "" {
					phone = other.User
					phoneJID = other
				}
			}
		case types.DefaultUserServer:
			phone = parsed.User
			phoneJID = parsed
			if alt != nil {
				other := alt(parsed).ToNonAD()
				if other.Server == types.HiddenUserServer && other.User != "" {
					lid = other.User
					lidJID = other
				}
			}
		default:
			continue
		}
		isMe := mentionIsOwner(parsed.User, phone, lid, ownerPhone, ownerLID)
		if isMe {
			me = true
		}
		shown := parsed
		if !phoneJID.IsEmpty() {
			shown = phoneJID
		}
		name := ""
		if nameOf != nil {
			if !phoneJID.IsEmpty() {
				name = nameOf(phoneJID)
			}
			if name == "" && !lidJID.IsEmpty() {
				name = nameOf(lidJID)
			}
		}
		items = append(items, webhookMention{
			JID:   shown.String(),
			Phone: phone,
			LID:   lid,
			Name:  cleanMentionName(name, shown, phoneJID, lidJID),
			IsMe:  isMe,
		})
	}
	return me, items
}

func mentionIsOwner(user, phone, lid, ownerPhone, ownerLID string) bool {
	if ownerPhone == "" && ownerLID == "" {
		return false
	}
	for _, value := range []string{user, phone, lid} {
		if value != "" && (value == ownerPhone || value == ownerLID) {
			return true
		}
	}
	return false
}

// cleanMentionName drops a label that is only a number, and the characters
// that reorder or hide the text around it. A saved name is capped at 200
// runes, the same bound the read path uses for a contact name.
func cleanMentionName(name string, jid types.JID, twins ...types.JID) string {
	if isPlaceholderName(name, jid, twins...) {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range name {
		if unicode.IsControl(r) || reordersText(r) || r == 0x200E || r == 0x200F || r == 0x061C || r == 0x2028 || r == 0x2029 {
			continue
		}
		if count == 200 {
			break
		}
		b.WriteRune(r)
		count++
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" || cleaned == jid.String() || cleaned == jid.User {
		return ""
	}
	for _, twin := range twins {
		if !twin.IsEmpty() && (cleaned == twin.String() || cleaned == twin.User) {
			return ""
		}
	}
	return cleaned
}
