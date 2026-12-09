package main

// Message content extraction: text, quotes, mentions, media metadata and
// ephemeral settings pulled out of a waE2E.Message. Shared by the live event
// path (events.go) and history sync (history_sync.go).

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

// messageText is the body of one already-unwrapped layer.
//
// When conversation and a richer body are both set, the richer body is the
// one the phone shows if it is that conversation plus the lines it dropped.
// A different conversation is left alone.
func messageText(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	conversation := msg.GetConversation()
	richer := ""
	if ext := msg.GetExtendedTextMessage(); ext != nil {
		richer = ext.GetText()
	}
	if richer == "" {
		richer = mediaCaption(msg)
	}
	if richer == "" || richer == conversation {
		return conversation
	}
	if conversation == "" {
		return richer
	}
	return fullerText(conversation, richer)
}

// mediaCaption is the caption of the image, video or document on this layer.
// An empty caption is not a body: the caller still treats the layer as media.
func mediaCaption(msg *waE2E.Message) string {
	if img := msg.GetImageMessage(); img != nil {
		if caption := img.GetCaption(); caption != "" {
			return caption
		}
	}
	if vid := videoMessageOf(msg); vid != nil {
		if caption := vid.GetCaption(); caption != "" {
			return caption
		}
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		if caption := doc.GetCaption(); caption != "" {
			return caption
		}
	}
	return ""
}

// fullerText returns richer when the extra text starts on a following line.
// The boundary is LF or CRLF. A longer body that only continues on the same
// line is a different text.
func fullerText(fallback, richer string) string {
	if richer == "" || richer == fallback {
		return fallback
	}
	if fallback == "" {
		return richer
	}
	if strings.HasPrefix(richer, fallback) {
		rest := richer[len(fallback):]
		if strings.HasPrefix(rest, "\r\n") || strings.HasPrefix(rest, "\n") {
			return richer
		}
	}
	// The fallback is a single line and the richer body continues after it.
	if strings.Contains(fallback, "\n") || !strings.Contains(richer, "\n") {
		return fallback
	}
	first, _, _ := strings.Cut(richer, "\n")
	if strings.TrimSpace(first) == strings.TrimSpace(fallback) {
		return richer
	}
	return fallback
}

// Extract text content from a message, appending structured interactive options
// when present so live messages, history sync, quotes, FTS5 and webhooks all
// surface them.
func extractTextContent(msg *waE2E.Message) string {
	return appendInteractiveOptionsText(extractBodyText(msg), extractInteractiveOptionsFromLayer(msg))
}

func extractBodyText(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}

	// conversation is the legacy body. A message the phone shows in full can
	// also set it to the first line while extendedTextMessage.text or the
	// media caption holds the rest (issue #877).
	if text := messageText(msg); text != "" {
		return text
	}
	// An image, video or document with an empty caption is still that media:
	// do not fall through into a contact or location that is not there.
	// Audio messages don't carry captions.
	if msg.GetImageMessage() != nil || videoMessageOf(msg) != nil || msg.GetDocumentMessage() != nil {
		return ""
	}

	// Shared contact cards (vCards) carry no URL/MediaKey — the vCard text is
	// embedded directly in the message rather than fetched from the CDN — so
	// without this branch extractMediaInfo also returns "" for them and the
	// message is silently dropped at the "no content and no media" gate in
	// handleMessage: shared contacts were vanishing entirely.
	if contact := msg.GetContactMessage(); contact != nil {
		if body := formatContactContent(contact.GetDisplayName(), contact.GetVcard()); body != "" {
			return "📇 " + body
		}
	}
	if contacts := msg.GetContactsArrayMessage(); contacts != nil {
		if list := contacts.GetContacts(); len(list) > 0 {
			names := make([]string, 0, len(list))
			for _, c := range list {
				if body := formatContactContent(c.GetDisplayName(), c.GetVcard()); body != "" {
					names = append(names, body)
				}
			}
			if len(names) > 0 {
				return fmt.Sprintf("📇 %d contacts shared: %s", len(names), strings.Join(names, "; "))
			}
		}
	}

	// Shared locations carry only coordinates, a label and a JPEG thumbnail
	// (no CDN payload), so like contact cards they were dropped at the "no
	// content and no media" gate. Text only: the thumbnail is not stored.
	if loc := msg.GetLocationMessage(); loc != nil {
		if body := formatLocationContent(loc); body != "" {
			return body
		}
	}
	if live := msg.GetLiveLocationMessage(); live != nil {
		if body := formatLiveLocationContent(live); body != "" {
			return body
		}
	}

	// These envelopes contain text/metadata, not a downloadable attachment.
	// Keep a type label even for a sparse envelope so it survives persist.go.
	if event := msg.GetEventMessage(); event != nil {
		label := "Event"
		if event.GetIsCanceled() {
			label += " canceled"
		}
		var starts, ends string
		if stamp := envelopeTimestamp(event.GetStartTime()); stamp != "" {
			starts = "starts " + stamp
		}
		if stamp := envelopeTimestamp(event.GetEndTime()); stamp != "" {
			ends = "ends " + stamp
		}
		location := ""
		if event.GetLocation() != nil {
			location = formatLocationContent(event.GetLocation())
		}
		return describeMessage(label, event.GetName(), event.GetDescription(), location, starts, ends, event.GetJoinLink())
	}
	if invite := msg.GetGroupInviteMessage(); invite != nil {
		group, expires := "", ""
		if invite.GetGroupJID() != "" {
			group = "group " + invite.GetGroupJID()
		}
		// The direct invitation token grants joining authority: never archive it.
		if stamp := envelopeTimestamp(invite.GetInviteExpiration()); stamp != "" {
			expires = "expires " + stamp
		}
		return describeMessage("Group invite", invite.GetGroupName(), invite.GetCaption(), group, expires)
	}
	if product := msg.GetProductMessage(); product != nil {
		p := product.GetProduct()
		price := ""
		if p != nil && p.PriceAmount1000 != nil {
			price = formatAmount1000(strconv.FormatInt(p.GetPriceAmount1000(), 10), p.GetCurrencyCode())
		}
		return describeMessage("Product", p.GetTitle(), p.GetDescription(), product.GetBody(), product.GetFooter(), price, p.GetURL())
	}
	if order := msg.GetOrderMessage(); order != nil {
		count, amount := "", ""
		if order.ItemCount != nil {
			count = fmt.Sprintf("%d items", order.GetItemCount())
			if order.GetItemCount() == 1 {
				count = "1 item"
			}
		}
		if order.TotalAmount1000 != nil {
			amount = formatAmount1000(strconv.FormatInt(order.GetTotalAmount1000(), 10), order.GetTotalCurrencyCode())
		}
		return describeMessage("Order", order.GetOrderTitle(), order.GetMessage(), order.GetOrderID(), count, amount)
	}
	if payment := msg.GetSendPaymentMessage(); payment != nil {
		// TransactionData is opaque; never turn it into display text.
		return describeMessage("Payment sent", extractTextContent(payment.GetNoteMessage()))
	}
	if payment := msg.GetRequestPaymentMessage(); payment != nil {
		amount := ""
		if payment.Amount1000 != nil {
			amount = formatAmount1000(strconv.FormatUint(payment.GetAmount1000(), 10), payment.GetCurrencyCodeIso4217())
		}
		if money := payment.GetAmount(); payment.Amount1000 == nil && money != nil {
			// Retain the native units without guessing the Money offset scale.
			amount = fmt.Sprintf("%s value=%d offset=%d", money.GetCurrencyCode(), money.GetValue(), money.GetOffset())
		}
		return describeMessage("Payment request", extractTextContent(payment.GetNoteMessage()), amount)
	}
	if reply := msg.GetListResponseMessage(); reply != nil {
		id := ""
		if strings.TrimSpace(reply.GetTitle()) == "" && strings.TrimSpace(reply.GetDescription()) == "" {
			id = reply.GetSingleSelectReply().GetSelectedRowID()
		}
		return describeMessage("List reply", reply.GetTitle(), reply.GetDescription(), id)
	}
	if reply := msg.GetInteractiveResponseMessage(); reply != nil {
		return describeMessage("Interactive reply", reply.GetBody().GetText(), reply.GetNativeFlowResponseMessage().GetName(), cappedFlowParams(reply.GetNativeFlowResponseMessage().GetParamsJSON()))
	}

	// WhatsApp Business templates arrive hydrated — body lives in
	// HydratedTemplate.HydratedContentText. Without this branch every
	// template-sent message (e.g. WABA Connect Hrms_* notifications)
	// returns "" and the row is silently skipped at the storage gate.
	if tpl := msg.GetTemplateMessage(); tpl != nil {
		legacy := tpl.GetFourRowTemplate().GetContent().GetHydratedHsm()
		for _, h := range []*waE2E.TemplateMessage_HydratedFourRowTemplate{tpl.GetHydratedTemplate(), tpl.GetHydratedFourRowTemplate(), legacy.GetHydratedTemplate(), legacy.GetHydratedFourRowTemplate()} {
			if text := h.GetHydratedContentText(); text != "" {
				return text
			}
		}
		if text := tpl.GetInteractiveMessageTemplate().GetBody().GetText(); text != "" {
			return text
		}
		if text := legacy.GetInteractiveMessageTemplate().GetBody().GetText(); text != "" {
			return text
		}
	}
	if btn := msg.GetButtonsMessage(); btn != nil {
		if t := btn.GetContentText(); t != "" {
			return t
		}
		if t := btn.GetText(); t != "" {
			return t
		}
	}
	if ia := msg.GetInteractiveMessage(); ia != nil {
		if body := ia.GetBody(); body != nil {
			if t := body.GetText(); t != "" {
				return t
			}
		}
	}
	for _, header := range messageMediaHeaders(msg) {
		if caption := header.GetDocumentMessage().GetCaption(); caption != "" {
			return caption
		}
	}
	if lst := msg.GetListMessage(); lst != nil {
		if t := lst.GetDescription(); t != "" {
			return t
		}
		if t := lst.GetTitle(); t != "" {
			return t
		}
	}
	if br := msg.GetButtonsResponseMessage(); br != nil {
		if t := br.GetSelectedDisplayText(); t != "" {
			return t
		}
		return describeMessage("Button reply", br.GetSelectedButtonID())
	}
	if tbr := msg.GetTemplateButtonReplyMessage(); tbr != nil {
		if t := tbr.GetSelectedDisplayText(); t != "" {
			return t
		}
		return describeMessage("Template button reply", tbr.GetSelectedID())
	}

	// Intentionally omitted: DeclinePaymentRequest, CancelPaymentRequest and
	// PaymentInvite carry payment state/authority rather than conversational text;
	// EventInviteMessage identifies an event without its details; ScheduledCallCreation
	// and CallLogMesssage are call records, handled separately from messages;
	// PollResultSnapshot is a tally snapshot, not a spoken message; InvoiceMessage
	// is an invoice envelope without a supported readable payload. ProtocolMessage
	// changes state (revoke/ephemeral/edit), SenderKeyDistributionMessage and
	// DeviceSentMessage are protocol wrappers, KeepInChatMessage and PinInChatMessage
	// are housekeeping, AlbumMessage is a pointer to separately delivered media,
	// and GroupHistoryBundle/GroupHistoryNotice are history-sharing protocol data.
	// ReactionMessage and PollUpdateMessage have their dedicated persistence paths;
	// unsupported templates/buttons/lists with no displayed content remain omitted.
	return ""
}

// Only a completely empty newly supported metadata envelope is withheld.
// Ordinary text that happens to equal a label still reaches the webhook.
func bareContentEnvelope(msg *waE2E.Message, content string) bool {
	if msg.GetConversation() != "" || msg.GetExtendedTextMessage() != nil ||
		msg.GetImageMessage() != nil || videoMessageOf(msg) != nil || msg.GetDocumentMessage() != nil {
		return false
	}
	labels := []struct {
		present bool
		label   string
	}{
		{msg.GetEventMessage() != nil, "Event"},
		{msg.GetGroupInviteMessage() != nil, "Group invite"},
		{msg.GetProductMessage() != nil, "Product"},
		{msg.GetOrderMessage() != nil, "Order"},
		{msg.GetSendPaymentMessage() != nil, "Payment sent"},
		{msg.GetRequestPaymentMessage() != nil, "Payment request"},
		{msg.GetListResponseMessage() != nil, "List reply"},
		{msg.GetInteractiveResponseMessage() != nil, "Interactive reply"},
		{msg.GetButtonsResponseMessage() != nil && msg.GetButtonsResponseMessage().GetSelectedDisplayText() == "", "Button reply"},
		{msg.GetTemplateButtonReplyMessage() != nil && msg.GetTemplateButtonReplyMessage().GetSelectedDisplayText() == "", "Template button reply"},
	}
	for _, kind := range labels {
		if kind.present && content == kind.label {
			return true
		}
	}
	return false
}

func envelopeTimestamp(seconds int64) string {
	// Seconds in 1970–2099; omit milliseconds, wrapped values and unset zero.
	if seconds <= 0 || seconds >= 4102444800 {
		return ""
	}
	return time.Unix(seconds, 0).UTC().Format(time.RFC3339)
}

func cappedFlowParams(params string) string {
	const limit = 4096
	const marker = " … [truncated]"
	chars := []rune(params)
	if len(chars) <= limit {
		return params
	}
	return string(chars[:limit-len([]rune(marker))]) + marker
}

// describeMessage joins only fields the sender supplied; labels also keep
// empty metadata envelopes from vanishing. Thumbnails and opaque order,
// direct-invite and payment transaction tokens stay out.
func describeMessage(label string, values ...string) string {
	parts := []string{label}
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " — ")
}

// Amount1000 is explicitly thousandths on the wire. String arithmetic keeps
// all int64/uint64 values exact, including their extrema and negative subunits.
func formatAmount1000(digits, currency string) string {
	sign := ""
	if strings.HasPrefix(digits, "-") {
		sign = "-"
		digits = strings.TrimPrefix(digits, "-")
	}
	if len(digits) < 4 {
		digits = strings.Repeat("0", 4-len(digits)) + digits
	}
	fraction := digits[len(digits)-3:]
	if fraction[2] == '0' {
		fraction = fraction[:2]
	}
	return strings.TrimSpace(currency + " " + sign + digits[:len(digits)-3] + "." + fraction)
}

// Round video notes use the same VideoMessage payload under PtvMessage.
func videoMessageOf(msg *waE2E.Message) *waE2E.VideoMessage {
	if video := msg.GetVideoMessage(); video != nil {
		return video
	}
	return msg.GetPtvMessage()
}

// formatContactContent renders a shared contact card as searchable text:
// the display name plus every phone number in the vCard body. All numbers are
// kept (not just the first) because the vCard is the only copy we ever get —
// there is no CDN payload to re-download later. Returns "" when there is
// nothing usable (no display name and no TEL line).
func formatContactContent(displayName, vcard string) string {
	phones := extractVCardPhones(vcard)
	if displayName == "" && len(phones) == 0 {
		return ""
	}
	if len(phones) > 0 {
		return fmt.Sprintf("%s (%s)", displayName, strings.Join(phones, ", "))
	}
	return displayName
}

// formatCoordinates renders a latitude/longitude pair as "(-23.550520,
// -46.633308)": strconv with a fixed six decimals (~0.1 m), so the text does
// not depend on the machine's locale and the same point always reads the same.
// Returns "" unless both coordinates are present, finite and in range: the
// sender controls these doubles, and a half-filled pair would otherwise print
// an invented 0.000000 for the missing one, or NaN for a hostile one.
func formatCoordinates(lat, lng *float64) string {
	if lat == nil || lng == nil || math.IsNaN(*lat) || math.IsNaN(*lng) || math.Abs(*lat) > 90 || math.Abs(*lng) > 180 {
		return ""
	}
	return fmt.Sprintf("(%s, %s)",
		strconv.FormatFloat(*lat, 'f', 6, 64), strconv.FormatFloat(*lng, 'f', 6, 64))
}

// formatLocationContent renders a shared location as searchable text:
// "📍 <name> — <address> (<lat>, <lng>)", then the place URL and the comment
// when present, all joined with " — ". With neither name nor address the
// coordinates stand alone. Returns "" when the message carries nothing at all.
func formatLocationContent(loc *waE2E.LocationMessage) string {
	var parts []string
	var label []string
	for _, s := range []string{loc.GetName(), loc.GetAddress()} {
		if s = strings.TrimSpace(s); s != "" {
			label = append(label, s)
		}
	}
	head := strings.Join(label, " — ")
	if coords := formatCoordinates(loc.DegreesLatitude, loc.DegreesLongitude); coords != "" {
		head = strings.TrimSpace(head + " " + coords)
	}
	if head != "" {
		parts = append(parts, head)
	}
	for _, s := range []string{loc.GetURL(), loc.GetComment()} {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "📍 " + strings.Join(parts, " — ")
}

// formatLiveLocationContent renders the first position of a live share:
// "📍 Live location (<lat>, <lng>)" plus the caption. Later position updates
// are not tracked, so the row records where the share started.
func formatLiveLocationContent(live *waE2E.LiveLocationMessage) string {
	coords := formatCoordinates(live.DegreesLatitude, live.DegreesLongitude)
	caption := strings.TrimSpace(live.GetCaption())
	if coords == "" && caption == "" {
		return ""
	}
	out := "📍 Live location"
	if coords != "" {
		out += " " + coords
	}
	if caption != "" {
		out += " — " + caption
	}
	return out
}

// extractVCardPhones returns the values of all TEL lines in a vCard blob,
// e.g. "TEL;type=CELL;waid=6281234567890:+62 812-3456-7890" -> "+62 812-3456-7890".
// iPhone-exported vCards wrap properties in groups ("item1.TEL;...:+62 ..."),
// so the property name is compared after stripping any group prefix.
func extractVCardPhones(vcard string) []string {
	var phones []string
	for _, line := range strings.Split(vcard, "\n") {
		line = strings.TrimSpace(line)
		prop := line
		if i := strings.IndexAny(prop, ";:"); i != -1 {
			prop = prop[:i]
		}
		if dot := strings.LastIndex(prop, "."); dot != -1 {
			prop = prop[dot+1:]
		}
		if !strings.EqualFold(prop, "TEL") {
			continue
		}
		if idx := strings.LastIndex(line, ":"); idx != -1 {
			if phone := strings.TrimSpace(line[idx+1:]); phone != "" {
				phones = append(phones, phone)
			}
		}
	}
	return phones
}

// extractChatEphemeralFromMessage reads the chat's ephemeral state off an
// inbound message's ContextInfo. Every regular message in an ephemeral chat
// stamps Expiration / EphemeralSettingTimestamp on the sub-message's
// ContextInfo, which lets the bridge backfill chats whose disappearing state
// was set before the bridge ever saw an EPHEMERAL_SETTING toggle or a
// fresh history sync. Returns the zero ChatEphemeralSettings when no
// ContextInfo is present (e.g. plain Conversation, ProtocolMessage).
func extractChatEphemeralFromMessage(msg *waE2E.Message) ChatEphemeralSettings {
	ctx := sharedContextInfo(msg)
	if ctx == nil {
		return ChatEphemeralSettings{}
	}
	return ChatEphemeralSettings{
		Expiration:       ctx.GetExpiration(),
		SettingTimestamp: ctx.GetEphemeralSettingTimestamp(),
	}
}

// Extract quoted message info from ContextInfo
func extractQuotedMessageInfo(msg *waE2E.Message) (quotedMessageId string, quotedSender string, quotedContent string) {
	contextInfo := sharedContextInfo(msg)

	if contextInfo == nil {
		return "", "", ""
	}

	// Extract quoted message ID (StanzaID)
	if contextInfo.StanzaID != nil {
		quotedMessageId = *contextInfo.StanzaID
	}

	// Extract quoted sender (Participant)
	if contextInfo.Participant != nil {
		quotedSender = *contextInfo.Participant
	}

	// Extract quoted message content. The quote can use the same fallback
	// conversation and the same nested envelopes as the message itself.
	if quotedMsg := contextInfo.QuotedMessage; quotedMsg != nil {
		quoted, _ := peelRemaining(quotedMsg)
		quotedContent = extractTextContent(quoted)
	}

	return quotedMessageId, quotedSender, quotedContent
}

// extractMentionedJIDs returns native WhatsApp mention targets from ContextInfo.
func extractMentionedJIDs(msg *waE2E.Message) []string {
	contextInfo := sharedContextInfo(msg)

	if contextInfo == nil || len(contextInfo.MentionedJID) == 0 {
		return nil
	}

	return append([]string(nil), contextInfo.MentionedJID...)
}

// NULL means no forwarding evidence; an explicit forwarded flag with no hop
// count is score zero. Keep a positive count even if the flag was omitted.
func extractForwardingScore(msg *waE2E.Message) *uint32 {
	ctx := sharedContextInfo(msg)
	if ctx == nil || (!ctx.GetIsForwarded() && ctx.GetForwardingScore() == 0) {
		return nil
	}
	score := ctx.GetForwardingScore()
	return &score
}

// sharedContextInfo reads supported conversational families, never protocol
// wrappers or payment authority. The enclosing context wins over a media header;
// nil getters also cover sparse templates. SDK envelope unwrapping belongs to
// extractMessage, so this does not change raw-history handling.
func sharedContextInfo(msg *waE2E.Message) *waE2E.ContextInfo {
	for _, ctx := range []*waE2E.ContextInfo{
		msg.GetExtendedTextMessage().GetContextInfo(),
		msg.GetImageMessage().GetContextInfo(),
		videoMessageOf(msg).GetContextInfo(),
		msg.GetDocumentMessage().GetContextInfo(),
		msg.GetAudioMessage().GetContextInfo(),
		msg.GetStickerMessage().GetContextInfo(),
		msg.GetContactMessage().GetContextInfo(),
		msg.GetContactsArrayMessage().GetContextInfo(),
		msg.GetLocationMessage().GetContextInfo(),
		msg.GetLiveLocationMessage().GetContextInfo(),
		msg.GetEventMessage().GetContextInfo(),
		msg.GetGroupInviteMessage().GetContextInfo(),
		msg.GetProductMessage().GetContextInfo(),
		msg.GetOrderMessage().GetContextInfo(),
		msg.GetListResponseMessage().GetContextInfo(),
		msg.GetInteractiveResponseMessage().GetContextInfo(),
		msg.GetTemplateMessage().GetContextInfo(),
		msg.GetButtonsMessage().GetContextInfo(),
		msg.GetInteractiveMessage().GetContextInfo(),
		msg.GetListMessage().GetContextInfo(),
		msg.GetButtonsResponseMessage().GetContextInfo(),
		msg.GetTemplateButtonReplyMessage().GetContextInfo(),
		msg.GetPollCreationMessage().GetContextInfo(),
		msg.GetPollCreationMessageV2().GetContextInfo(),
		msg.GetPollCreationMessageV3().GetContextInfo(),
		msg.GetPollCreationMessageV5().GetContextInfo(),
		msg.GetPollCreationMessageV6().GetContextInfo(),
		msg.GetTemplateMessage().GetInteractiveMessageTemplate().GetContextInfo(),
	} {
		if ctx != nil {
			return ctx
		}
	}
	for _, header := range messageMediaHeaders(msg) {
		for _, ctx := range []*waE2E.ContextInfo{header.GetImageMessage().GetContextInfo(), header.GetVideoMessage().GetContextInfo(), header.GetDocumentMessage().GetContextInfo()} {
			if ctx != nil {
				return ctx
			}
		}
	}
	return nil
}

// Extract media info from a message. Filenames embed the message ID so that
// two messages arriving in the same second do not collide on a single file.
func extractMediaInfo(msg *waE2E.Message, msgTimestamp time.Time, msgID string) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	kind, part := mediaPartOf(msg)
	if part == nil {
		return "", "", "", nil, nil, nil, 0
	}

	// Use message timestamp for filename, fallback to current time if zero
	ts := msgTimestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	tsStr := ts.Format("20060102_150405")
	suffix := tsStr
	if msgID != "" {
		suffix = tsStr + "_" + msgID
	}

	var name string
	switch kind {
	case "image":
		name = "image_" + suffix + ".jpg"
	case "video":
		name = "video_" + suffix + ".mp4"
	case "audio":
		name = "audio_" + suffix + ".ogg"
	case "sticker":
		name = "sticker_" + suffix + ".webp"
	default: // a document keeps the sender's own name when it has one
		if name = part.(*waE2E.DocumentMessage).GetFileName(); name == "" {
			name = "document_" + suffix
		}
	}
	// One line for every kind: the plaintext hash before the encrypted one.
	return kind, name, part.GetURL(), part.GetMediaKey(), part.GetFileSHA256(), part.GetFileEncSHA256(), part.GetFileLength()
}

// cdnMedia is what every media sub-message a download can fetch exposes.
type cdnMedia interface {
	GetURL() string
	GetDirectPath() string
	GetMediaKey() []byte
	GetFileSHA256() []byte
	GetFileEncSHA256() []byte
	GetFileLength() uint64
}

// mediaPartOf returns the media sub-message of msg and the kind the archive
// stores it under, or "" and nil when it has none. It is the one place that
// decides which sub-message is "the media": extractMediaInfo and
// extractMediaDirectPath both read what it returns, so a kind added here
// reaches every column at once.
func mediaPartOf(msg *waE2E.Message) (string, cdnMedia) {
	switch {
	case msg == nil:
		return "", nil
	case msg.GetImageMessage() != nil:
		return "image", msg.GetImageMessage()
	case videoMessageOf(msg) != nil:
		return "video", videoMessageOf(msg)
	case msg.GetAudioMessage() != nil:
		return "audio", msg.GetAudioMessage()
	case msg.GetDocumentMessage() != nil:
		return "document", msg.GetDocumentMessage()
	// Sticker message: WebP image, no caption, same URL+MediaKey+SHA shape as other media.
	// On the wire stickers surface as type="media" with an <enc mediatype="sticker"> payload, e.g.:
	//   <message id="..." type="media">
	//     <enc mediatype="sticker" type="msg" v="2"><!-- 660 bytes --></enc>
	//   </message>
	case msg.GetStickerMessage() != nil:
		return "sticker", msg.GetStickerMessage()
	}
	return structuredHeaderMedia(msg)
}

// extractMediaDirectPath returns the direct path of the media of msg, or ""
// when the message carries none. whatsmeow downloads by this field alone. The
// url next to it names the same object for the official clients, but nothing
// in the protocol says it must, so the bridge keeps the field itself instead
// of cutting a path out of the url (issue #452).
func extractMediaDirectPath(msg *waE2E.Message) string {
	if _, part := mediaPartOf(msg); part != nil {
		return part.GetDirectPath()
	}
	return ""
}

// sharedGroupHistory recognises the messages WhatsApp sends when a member is
// added to a group with "share recent messages": a messageHistoryBundle (the
// adder's client uploaded the messages as one encrypted blob and this names
// it) or a messageHistoryNotice. Neither carries text or media as
// extractMessage sees them. kind is "" for every other message; meta is nil
// when the message carries no metadata (issue #468).
func sharedGroupHistory(msg *waE2E.Message) (kind string, meta *waE2E.MessageHistoryMetadata) {
	if bundle := msg.GetMessageHistoryBundle(); bundle != nil {
		return "bundle", bundle.GetMessageHistoryMetadata()
	}
	if notice := msg.GetMessageHistoryNotice(); notice != nil {
		return "notice", notice.GetMessageHistoryMetadata()
	}
	return "", nil
}

// describeSharedGroupHistory renders that metadata for the log: how many
// messages, the two timestamps as WhatsApp sent them, and how many accounts
// are on each receiver list. Counts only: the lists themselves are other
// people's identifiers and stay out of the log.
func describeSharedGroupHistory(meta *waE2E.MessageHistoryMetadata) string {
	if meta == nil {
		return "no metadata"
	}
	return fmt.Sprintf("%d messages, oldest in window %d, oldest in bundle %d, %d history receivers, %d other receivers",
		meta.GetMessageCount(), meta.GetOldestMessageTimestampInWindow(), meta.GetOldestMessageTimestampInBundle(),
		len(meta.GetHistoryReceivers()), len(meta.GetNonHistoryReceivers()))
}
