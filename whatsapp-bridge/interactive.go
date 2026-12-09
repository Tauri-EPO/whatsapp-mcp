package main

// Structured option extraction for WhatsApp interactive prompts
// (ButtonsMessage, ListMessage, InteractiveMessage native flow and carousel
// cards, and TemplateMessage hydrated/interactive buttons).
//
// Options are extracted into a bounded, sanitized JSON payload for
// messages.interactive_options (omitting raw protobuf blobs and opaque flow
// tokens) and appended as a readable `[Options: ...]` line to message text so
// live reads, history sync, quotes, FTS5 search, and webhooks all surface them.

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

const (
	interactiveTypeButtons     = "buttons"
	interactiveTypeList        = "list"
	interactiveTypeInteractive = "interactive"
	interactiveTypeTemplate    = "template"

	optionKindButton     = "button"
	optionKindListRow    = "list_row"
	optionKindQuickReply = "quick_reply"
	optionKindURL        = "url"
	optionKindCall       = "call"
	optionKindForm       = "form"
	optionKindNativeFlow = "native_flow"

	nativeFlowQuickReply   = "quick_reply"
	nativeFlowURL          = "cta_url"
	nativeFlowCall         = "cta_call"
	nativeFlowForm         = "galaxy_message"
	nativeFlowSingleSelect = "single_select"

	maxInteractiveOptions          = 64
	maxOptionLabelRunes            = 200
	maxOptionDescRunes             = 500
	maxOptionIDRunes               = 256
	maxOptionTargetRunes           = 2048
	maxNativeFlowJSONBytes         = 16 << 10
	maxNativeFlowJSONDepth         = 8
	maxInteractiveOptionsJSONBytes = 64 << 10
)

type interactiveOption struct {
	Kind        string  `json:"kind"`
	Section     string  `json:"section,omitempty"`
	ID          string  `json:"id,omitempty"`
	Label       string  `json:"label"`
	Description string  `json:"description,omitempty"`
	Target      string  `json:"target,omitempty"`
	Index       *uint32 `json:"index,omitempty"`
}

type interactiveOptions struct {
	MessageType string              `json:"message_type"`
	Options     []interactiveOption `json:"options"`
}

type nativeFlowSection struct {
	Title string          `json:"title"`
	Rows  []nativeFlowRow `json:"rows"`
}

type nativeFlowRow struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

type nativeFlowParams struct {
	DisplayText string              `json:"display_text"`
	ID          string              `json:"id"`
	URL         string              `json:"url"`
	MerchantURL string              `json:"merchant_url"`
	PhoneNumber string              `json:"phone_number"`
	FlowCTA     string              `json:"flow_cta"`
	Title       string              `json:"title"`
	Sections    []nativeFlowSection `json:"sections"`
}

// extractInteractiveOptions unwraps envelope layers (ephemeral, view-once,
// device-sent, etc.) before extracting structured interactive options.
func extractInteractiveOptions(msg *waE2E.Message) *interactiveOptions {
	return extractInteractiveOptionsFromLayer(unwrapInteractiveEnvelope(msg))
}

func unwrapInteractiveEnvelope(msg *waE2E.Message) *waE2E.Message {
	for range 8 {
		if msg == nil {
			return nil
		}
		if msg.GetButtonsMessage() != nil || msg.GetListMessage() != nil ||
			msg.GetInteractiveMessage() != nil || msg.GetTemplateMessage() != nil {
			return msg
		}
		next, _ := peelOne(msg)
		if next == nil || next == msg {
			return msg
		}
		msg = next
	}
	return msg
}

// extractInteractiveOptionsFromLayer reads structured options off one already
// unwrapped message layer without invoking extractTextContent, keeping it safe
// inside peelRemaining / layerCarriesContent.
func extractInteractiveOptionsFromLayer(msg *waE2E.Message) *interactiveOptions {
	if msg == nil {
		return nil
	}
	var result interactiveOptions
	switch {
	case msg.GetButtonsMessage() != nil:
		result.MessageType = interactiveTypeButtons
		result.Options = extractButtonsOptions(msg.GetButtonsMessage())
	case msg.GetListMessage() != nil:
		result.MessageType = interactiveTypeList
		result.Options = extractListOptions(msg.GetListMessage())
	case msg.GetInteractiveMessage() != nil:
		result.MessageType = interactiveTypeInteractive
		result.Options = extractInteractiveMessageOptions(msg.GetInteractiveMessage())
	case msg.GetTemplateMessage() != nil:
		result.MessageType = interactiveTypeTemplate
		result.Options = extractTemplateOptions(msg.GetTemplateMessage())
	default:
		return nil
	}
	return boundInteractiveOptions(&result)
}

func extractInteractiveMessageOptions(ia *waE2E.InteractiveMessage) []interactiveOption {
	if ia == nil {
		return nil
	}
	opts := appendNativeFlowButtons(nil, ia.GetNativeFlowMessage().GetButtons())
	for _, card := range ia.GetCarouselMessage().GetCards() {
		if len(opts) >= maxInteractiveOptions {
			break
		}
		if card == nil {
			continue
		}
		opts = appendNativeFlowButtons(opts, card.GetNativeFlowMessage().GetButtons())
	}
	return opts
}

func extractButtonsOptions(bm *waE2E.ButtonsMessage) []interactiveOption {
	var opts []interactiveOption
	for _, b := range bm.GetButtons() {
		if len(opts) >= maxInteractiveOptions {
			break
		}
		if b == nil {
			continue
		}
		displayText := b.GetButtonText().GetDisplayText()
		if b.GetType() == waE2E.ButtonsMessage_Button_NATIVE_FLOW || b.GetNativeFlowInfo() != nil {
			info := b.GetNativeFlowInfo()
			opts = append(opts, nativeFlowButtonOptions(info.GetName(), info.GetParamsJSON(), displayText, b.GetButtonID(), maxInteractiveOptions-len(opts))...)
			continue
		}
		id := sanitizeOptionField(b.GetButtonID(), maxOptionIDRunes, false)
		label := sanitizeOptionField(displayText, maxOptionLabelRunes, true)
		if label == "" && id == "" {
			continue
		}
		opts = append(opts, interactiveOption{Kind: optionKindButton, ID: id, Label: label})
	}
	return opts
}

func extractListOptions(lm *waE2E.ListMessage) []interactiveOption {
	var opts []interactiveOption
	for _, s := range lm.GetSections() {
		if s == nil {
			continue
		}
		section := sanitizeOptionField(s.GetTitle(), maxOptionLabelRunes, true)
		for _, r := range s.GetRows() {
			if len(opts) >= maxInteractiveOptions {
				return opts
			}
			if r == nil {
				continue
			}
			id := sanitizeOptionField(r.GetRowID(), maxOptionIDRunes, false)
			label := sanitizeOptionField(r.GetTitle(), maxOptionLabelRunes, true)
			desc := sanitizeOptionField(r.GetDescription(), maxOptionDescRunes, true)
			if label == "" && id == "" && desc == "" {
				continue
			}
			opts = append(opts, interactiveOption{
				Kind:        optionKindListRow,
				Section:     section,
				ID:          id,
				Label:       label,
				Description: desc,
			})
		}
	}
	return opts
}

func extractTemplateOptions(tm *waE2E.TemplateMessage) []interactiveOption {
	legacy := tm.GetFourRowTemplate().GetContent().GetHydratedHsm()
	for _, h := range []*waE2E.TemplateMessage_HydratedFourRowTemplate{
		tm.GetHydratedTemplate(),
		tm.GetHydratedFourRowTemplate(),
		legacy.GetHydratedTemplate(),
		legacy.GetHydratedFourRowTemplate(),
	} {
		if opts := hydratedTemplateOptions(h.GetHydratedButtons()); len(opts) > 0 {
			return opts
		}
	}
	for _, ia := range []*waE2E.InteractiveMessage{
		tm.GetInteractiveMessageTemplate(),
		legacy.GetInteractiveMessageTemplate(),
	} {
		if opts := extractInteractiveMessageOptions(ia); len(opts) > 0 {
			return opts
		}
	}
	return nil
}

func hydratedTemplateOptions(buttons []*waE2E.HydratedTemplateButton) []interactiveOption {
	var opts []interactiveOption
	for _, b := range buttons {
		if len(opts) >= maxInteractiveOptions {
			break
		}
		if b == nil {
			continue
		}
		var idx *uint32
		if b.Index != nil {
			v := b.GetIndex()
			idx = &v
		}
		switch {
		case b.GetQuickReplyButton() != nil:
			q := b.GetQuickReplyButton()
			id := sanitizeOptionField(q.GetID(), maxOptionIDRunes, false)
			label := sanitizeOptionField(q.GetDisplayText(), maxOptionLabelRunes, true)
			if label == "" && id == "" {
				continue
			}
			opts = append(opts, interactiveOption{Kind: optionKindQuickReply, ID: id, Label: label, Index: idx})
		case b.GetUrlButton() != nil:
			u := b.GetUrlButton()
			label := sanitizeOptionField(u.GetDisplayText(), maxOptionLabelRunes, true)
			target := sanitizeOptionField(u.GetURL(), maxOptionTargetRunes, false)
			if target == "" {
				target = sanitizeOptionField(u.GetConsentedUsersURL(), maxOptionTargetRunes, false)
			}
			if label == "" && target == "" {
				continue
			}
			opts = append(opts, interactiveOption{Kind: optionKindURL, Label: label, Target: target, Index: idx})
		case b.GetCallButton() != nil:
			c := b.GetCallButton()
			label := sanitizeOptionField(c.GetDisplayText(), maxOptionLabelRunes, true)
			target := sanitizeOptionField(c.GetPhoneNumber(), maxOptionTargetRunes, false)
			if label == "" && target == "" {
				continue
			}
			opts = append(opts, interactiveOption{Kind: optionKindCall, Label: label, Target: target, Index: idx})
		}
	}
	return opts
}

func appendNativeFlowButtons(opts []interactiveOption, buttons []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton) []interactiveOption {
	for _, b := range buttons {
		if len(opts) >= maxInteractiveOptions {
			break
		}
		if b == nil {
			continue
		}
		opts = append(opts, nativeFlowButtonOptions(b.GetName(), b.GetButtonParamsJSON(), "", "", maxInteractiveOptions-len(opts))...)
	}
	return opts
}

func nativeFlowButtonOptions(name, paramsJSON, overrideLabel, fallbackID string, remaining int) []interactiveOption {
	if remaining <= 0 {
		return nil
	}
	cleanName := sanitizeOptionField(name, maxOptionIDRunes, false)
	var p nativeFlowParams
	if paramsJSON != "" && len(paramsJSON) <= maxNativeFlowJSONBytes && withinJSONDepth([]byte(paramsJSON), maxNativeFlowJSONDepth) {
		// Best-effort parse at the untrusted boundary: ignore malformed JSON or
		// unexpected types on unrelated keys while retaining decoded fields.
		_ = json.Unmarshal([]byte(paramsJSON), &p)
	}
	if cleanName == nativeFlowSingleSelect {
		if rows := extractSingleSelectRows(p.Sections, remaining); len(rows) > 0 {
			return rows
		}
	}
	label := sanitizeOptionField(overrideLabel, maxOptionLabelRunes, true)
	if label == "" {
		label = sanitizeOptionField(p.DisplayText, maxOptionLabelRunes, true)
	}
	if label == "" {
		label = sanitizeOptionField(p.FlowCTA, maxOptionLabelRunes, true)
	}
	if label == "" {
		label = sanitizeOptionField(p.Title, maxOptionLabelRunes, true)
	}
	switch cleanName {
	case nativeFlowQuickReply:
		id := sanitizeOptionField(p.ID, maxOptionIDRunes, false)
		if id == "" {
			id = sanitizeOptionField(fallbackID, maxOptionIDRunes, false)
		}
		if label == "" && id == "" {
			return nil
		}
		return []interactiveOption{{Kind: optionKindQuickReply, ID: id, Label: label}}
	case nativeFlowURL:
		target := sanitizeOptionField(p.URL, maxOptionTargetRunes, false)
		if target == "" {
			target = sanitizeOptionField(p.MerchantURL, maxOptionTargetRunes, false)
		}
		if label == "" && target == "" {
			return nil
		}
		return []interactiveOption{{Kind: optionKindURL, Label: label, Target: target}}
	case nativeFlowCall:
		target := sanitizeOptionField(p.PhoneNumber, maxOptionTargetRunes, false)
		if label == "" && target == "" {
			return nil
		}
		return []interactiveOption{{Kind: optionKindCall, Label: label, Target: target}}
	case nativeFlowForm:
		return []interactiveOption{{Kind: optionKindForm, Label: label}}
	default:
		if label == "" && cleanName == "" {
			return nil
		}
		return []interactiveOption{{Kind: optionKindNativeFlow, Label: label, Target: cleanName}}
	}
}

func extractSingleSelectRows(sections []nativeFlowSection, remaining int) []interactiveOption {
	var rows []interactiveOption
	for _, s := range sections {
		section := sanitizeOptionField(s.Title, maxOptionLabelRunes, true)
		for _, r := range s.Rows {
			if len(rows) >= remaining {
				return rows
			}
			id := sanitizeOptionField(r.ID, maxOptionIDRunes, false)
			label := sanitizeOptionField(r.Title, maxOptionLabelRunes, true)
			desc := sanitizeOptionField(r.Description, maxOptionDescRunes, true)
			if label == "" && id == "" && desc == "" {
				continue
			}
			rows = append(rows, interactiveOption{
				Kind:        optionKindListRow,
				Section:     section,
				ID:          id,
				Label:       label,
				Description: desc,
			})
		}
	}
	return rows
}

// withinJSONDepth bounds JSON nesting depth before json.Unmarshal runs so a
// hostile deeply nested buttonParamsJSON cannot stall extraction.
func withinJSONDepth(raw []byte, maxDepth int) bool {
	depth := 0
	inString := false
	escaped := false
	for _, b := range raw {
		if inString {
			if escaped {
				escaped = false
			} else if b == '\\' {
				escaped = true
			} else if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return false
			}
		case '}', ']':
			if depth > 0 {
				depth--
			}
		}
	}
	return true
}

// sanitizeOptionField strips control and bidi/zero-width format characters
// (keeping ZWJ and regional flag tag characters for emoji) and caps runes.
// When spaceBreaks is true, ASCII whitespace runs collapse to one space so
// multi-line option labels stay single-line in `[Options: ...]`.
func sanitizeOptionField(raw string, maxRunes int, spaceBreaks bool) string {
	if raw == "" || maxRunes <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(raw), maxRunes*4))
	count := 0
	prevSpace := true
	for _, r := range raw {
		if spaceBreaks && (r == '\n' || r == '\r' || r == '\t' || r == ' ') {
			if prevSpace {
				continue
			}
			if count >= maxRunes {
				break
			}
			b.WriteByte(' ')
			count++
			prevSpace = true
			continue
		}
		if unicode.IsControl(r) || reordersText(r) || r == 0x200E || r == 0x200F || r == 0x061C || r == 0x2028 || r == 0x2029 ||
			(unicode.Is(unicode.Cf, r) && r != 0x200D && (r < 0xE0020 || r > 0xE007F)) {
			continue
		}
		if !spaceBreaks && count == 0 && unicode.IsSpace(r) {
			continue
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

func formatInteractiveOption(position int, o interactiveOption) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d)", position)
	if o.Label != "" {
		b.WriteByte(' ')
		b.WriteString(o.Label)
	}
	if o.Description != "" {
		if o.Label != "" {
			b.WriteString(" — ")
		} else {
			b.WriteByte(' ')
		}
		b.WriteString(o.Description)
	}
	switch o.Kind {
	case optionKindButton, optionKindListRow, optionKindQuickReply:
		if o.ID != "" {
			fmt.Fprintf(&b, " (id=%s)", o.ID)
		}
	case optionKindURL:
		if o.Target != "" {
			fmt.Fprintf(&b, " (link: %s)", o.Target)
		}
	case optionKindCall:
		if o.Target != "" {
			fmt.Fprintf(&b, " (call: %s)", o.Target)
		}
	case optionKindForm:
		b.WriteString(" (form, cannot be answered)")
	default:
		if o.Target != "" {
			fmt.Fprintf(&b, " (%s, cannot be answered)", o.Target)
		} else {
			b.WriteString(" (cannot be answered)")
		}
	}
	return b.String()
}

func appendInteractiveOptionsText(content string, opts *interactiveOptions) string {
	if opts == nil || len(opts.Options) == 0 {
		return content
	}
	parts := make([]string, len(opts.Options))
	for i, o := range opts.Options {
		parts[i] = formatInteractiveOption(i+1, o)
	}
	summary := "[Options: " + strings.Join(parts, " | ") + "]"
	if content == "" {
		return summary
	}
	return content + "\n" + summary
}

// boundInteractiveOptions keeps the longest option prefix whose serialized JSON
// fits within maxInteractiveOptionsJSONBytes so content's `[Options: ...]` line
// and messages.interactive_options always carry the same bounded options.
func boundInteractiveOptions(o *interactiveOptions) *interactiveOptions {
	if o == nil || len(o.Options) == 0 {
		return nil
	}
	if data, err := json.Marshal(o); err == nil && len(data) <= maxInteractiveOptionsJSONBytes {
		return o
	}
	kept := 0
	for i := range o.Options {
		encoded, err := json.Marshal(interactiveOptions{
			MessageType: o.MessageType,
			Options:     o.Options[:i+1],
		})
		if err != nil || len(encoded) > maxInteractiveOptionsJSONBytes {
			break
		}
		kept = i + 1
	}
	if kept == 0 {
		return nil
	}
	return &interactiveOptions{
		MessageType: o.MessageType,
		Options:     append([]interactiveOption(nil), o.Options[:kept]...),
	}
}

func (o *interactiveOptions) column() any {
	bounded := boundInteractiveOptions(o)
	if bounded == nil {
		return nil
	}
	data, err := json.Marshal(bounded)
	if err != nil {
		return nil
	}
	return string(data)
}
