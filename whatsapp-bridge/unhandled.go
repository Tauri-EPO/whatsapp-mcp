package main

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	unhandledMaxDepth        = 8
	unhandledMaxNodes        = 256
	unhandledMaxRunes        = 2048
	unhandledTruncatedSuffix = " … [truncated]"

	waE2EMessageFullName = "WAWebProtobufsE2E.Message"
)

type unhandledNotice struct {
	typeName string
	id       string
}

// Protocol, crypto, call-log, history-share, encrypted, and intentionally
// omitted waE2E.Message fields (content.go) skipped at both top-level and
// nested waE2E.Message nodes.
var unhandledHousekeepingFields = map[string]bool{
	"senderKeyDistributionMessage":               true,
	"fastRatchetKeySenderKeyDistributionMessage": true,
	"protocolMessage":                            true,
	"pollUpdateMessage":                          true,
	"reactionMessage":                            true,
	"encReactionMessage":                         true,
	"encCommentMessage":                          true,
	"encEventResponseMessage":                    true,
	"keepInChatMessage":                          true,
	"pinInChatMessage":                           true,
	"messageContextInfo":                         true,
	"deviceSentMessage":                          true,
	"call":                                       true,
	"bcallMessage":                               true,
	"callLogMesssage":                            true,
	"scheduledCallCreationMessage":               true,
	"scheduledCallEditMessage":                   true,
	"secretEncryptedMessage":                     true,
	"messageHistoryBundle":                       true,
	"messageHistoryNotice":                       true,
	"albumMessage":                               true,
	"pollResultSnapshotMessage":                  true,
	"pollResultSnapshotMessageV3":                true,
	"declinePaymentRequestMessage":               true,
	"cancelPaymentRequestMessage":                true,
	"paymentInviteMessage":                       true,
	"invoiceMessage":                             true,
	"eventInviteMessage":                         true,
	"placeholderMessage":                         true,
	"associatedChildMessage":                     true,
	"stickerSyncRmrMessage":                      true,
	"groupRootKeyShare":                          true,
	"rootSecretDistributeMessage":                true,
	"statusLinkPreviewMetadata":                  true,
	"vpcRequestMessage":                          true,
	"limitSharingMessage":                        true,
	"acp2SettingMessage":                         true,
	"statusMentionMessage":                       true,
	"groupStatusMentionMessage":                  true,
	"conditionalRevealMessage":                   true,
	"requestLocationUpdateMessage":               true,
}

// Top-level-only skips: peeled envelopes whose inner Message was nil, and
// already-parsed text/contact fields whose empty payloads stay empty rather
// than becoming unsupported-type placeholders. Nested waE2E.Message nodes
// (such as CommentMessage.Message) may still carry readable text in these.
var unhandledEmptyTopLevelFields = map[string]bool{
	"viewOnceMessage":            true,
	"ephemeralMessage":           true,
	"documentWithCaptionMessage": true,
	"viewOnceMessageV2":          true,
	"editedMessage":              true,
	"viewOnceMessageV2Extension": true,
	"groupMentionedMessage":      true,
	"botInvokeMessage":           true,
	"lottieStickerMessage":       true,
	"spoilerMessage":             true,
	"audioStickerMessage":        true,
	"conversation":               true,
	"extendedTextMessage":        true,
	"contactMessage":             true,
	"contactsArrayMessage":       true,
}

// Already-parsed structured containers that remain omitted when no readable
// text is found (content.go), while still surfacing unparsed readable layouts
// such as carousel cards.
var unhandledTextOnlyContainers = map[string]bool{
	"templateMessage":    true,
	"buttonsMessage":     true,
	"interactiveMessage": true,
	"listMessage":        true,
}

// Human-readable string fields allowed into fallback text. Opaque tokens,
// invite codes, JIDs, URLs, direct paths, hashes and JSON blobs stay out.
var unhandledReadableFields = map[string]bool{
	"text":                true,
	"caption":             true,
	"name":                true,
	"title":               true,
	"subtitle":            true,
	"description":         true,
	"packDescription":     true,
	"contentText":         true,
	"body":                true,
	"header":              true,
	"footer":              true,
	"footerText":          true,
	"buttonText":          true,
	"displayText":         true,
	"displayName":         true,
	"optionName":          true,
	"selectedDisplayText": true,
	"hydratedTitleText":   true,
	"hydratedContentText": true,
	"hydratedFooterText":  true,
	"newsletterName":      true,
	"messageText":         true,
	"conversation":        true,
	"author":              true,
	"publisher":           true,
}

// describeUnhandled inspects a message that extractTextContent and
// extractMediaInfo left empty. Housekeeping payloads return ("", ""); any
// other populated field yields its protobuf field name and either readable
// text collected from non-quoted subtrees or a typed placeholder.
func describeUnhandled(msg *waE2E.Message) (typeName, fallbackText string) {
	typeName, fallbackText, _ = extractUnhandled(msg)
	return typeName, fallbackText
}

func extractUnhandled(msg *waE2E.Message) (typeName, fallbackText string, placeholder bool) {
	if msg == nil {
		return "", "", false
	}
	if peeled, _ := peelRemaining(msg); peeled != nil {
		msg = peeled
	}
	fields := sortedPopulatedFields(msg.ProtoReflect())
	var types []string
	var placeholderTypes []string
	c := &unhandledCollector{seen: make(map[string]struct{})}
	for _, f := range fields {
		name := string(f.fd.Name())
		if unhandledHousekeepingFields[name] || unhandledEmptyTopLevelFields[name] {
			continue
		}
		if f.fd.Kind() == protoreflect.MessageKind && isWrapperContainer(f.fd.Message()) && containerIsHousekeeping(f.val.Message(), 1) {
			continue
		}
		types = append(types, name)
		if !unhandledTextOnlyContainers[name] {
			placeholderTypes = append(placeholderTypes, name)
		}
		c.visitField(f.fd, f.val, 1)
	}
	if len(types) == 0 {
		return "", "", false
	}
	if text := c.text(); text != "" {
		return strings.Join(types, ","), text, false
	}
	if len(placeholderTypes) == 0 {
		return "", "", false
	}
	typeName = strings.Join(placeholderTypes, ",")
	return typeName, fmt.Sprintf("[unsupported WhatsApp message: %s]", typeName), true
}

func isWrapperContainer(md protoreflect.MessageDescriptor) bool {
	if md == nil {
		return false
	}
	switch md.FullName() {
	case "WAWebProtobufsE2E.FutureProofMessage", "WAWebProtobufsE2E.CommentMessage":
		return true
	}
	return false
}

func containerIsHousekeeping(m protoreflect.Message, depth int) bool {
	if !m.IsValid() {
		return true
	}
	fd := m.Descriptor().Fields().ByName("message")
	if fd == nil || !m.Has(fd) {
		return true
	}
	return isHousekeepingMessage(m.Get(fd).Message(), depth+1)
}

func isHousekeepingMessage(m protoreflect.Message, depth int) bool {
	if !m.IsValid() {
		return true
	}
	if depth > unhandledMaxDepth {
		return false
	}
	for _, f := range sortedPopulatedFields(m) {
		name := string(f.fd.Name())
		if unhandledHousekeepingFields[name] {
			continue
		}
		if f.fd.Kind() == protoreflect.MessageKind && isWrapperContainer(f.fd.Message()) && containerIsHousekeeping(f.val.Message(), depth+1) {
			continue
		}
		return false
	}
	return true
}

type populatedField struct {
	fd  protoreflect.FieldDescriptor
	val protoreflect.Value
}

func sortedPopulatedFields(m protoreflect.Message) []populatedField {
	var fields []populatedField
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		fields = append(fields, populatedField{fd: fd, val: v})
		return true
	})
	sort.Slice(fields, func(i, j int) bool {
		return fields[i].fd.Number() < fields[j].fd.Number()
	})
	return fields
}

func isUnhandledSkippedField(fd protoreflect.FieldDescriptor) bool {
	switch string(fd.Name()) {
	case "contextInfo", "quotedMessage", "messageContextInfo", "embeddedMessage":
		return true
	}
	if fd.Kind() == protoreflect.MessageKind && fd.Message() != nil {
		switch fd.Message().FullName() {
		case "WAWebProtobufsE2E.ContextInfo",
			"WAWebProtobufsE2E.MessageContextInfo",
			"WAWebProtobufsE2E.EmbeddedMessage":
			return true
		}
	}
	return false
}

func isUnhandledReadableField(fd protoreflect.FieldDescriptor) bool {
	name := string(fd.Name())
	if !unhandledReadableFields[name] {
		return false
	}
	if name == "name" {
		if parent := fd.ContainingMessage(); parent != nil {
			switch parent.FullName() {
			case "WAWebProtobufsE2E.InteractiveMessage.NativeFlowMessage.NativeFlowButton",
				"WAWebProtobufsE2E.ButtonsMessage.Button.NativeFlowInfo":
				return false
			}
		}
	}
	return true
}

type unhandledCollector struct {
	parts     []string
	seen      map[string]struct{}
	runes     int
	nodes     int
	truncated bool
}

func (c *unhandledCollector) visitField(fd protoreflect.FieldDescriptor, v protoreflect.Value, depth int) {
	if c.truncated || c.nodes >= unhandledMaxNodes || isUnhandledSkippedField(fd) {
		return
	}
	switch {
	case fd.IsMap():
		return
	case fd.IsList():
		list := v.List()
		switch fd.Kind() {
		case protoreflect.StringKind:
			if !isUnhandledReadableField(fd) {
				return
			}
			for i := 0; i < list.Len() && !c.truncated; i++ {
				c.add(list.Get(i).String())
			}
		case protoreflect.MessageKind:
			for i := 0; i < list.Len() && !c.truncated && c.nodes < unhandledMaxNodes; i++ {
				c.walk(list.Get(i).Message(), depth)
			}
		}
	case fd.Kind() == protoreflect.StringKind:
		if isUnhandledReadableField(fd) {
			c.add(v.String())
		}
	case fd.Kind() == protoreflect.MessageKind:
		c.walk(v.Message(), depth)
	}
}

func (c *unhandledCollector) walk(m protoreflect.Message, depth int) {
	if !m.IsValid() || depth > unhandledMaxDepth || c.nodes >= unhandledMaxNodes || c.truncated {
		return
	}
	c.nodes++
	isE2EMessage := m.Descriptor().FullName() == waE2EMessageFullName
	for _, f := range sortedPopulatedFields(m) {
		if c.truncated || c.nodes >= unhandledMaxNodes {
			return
		}
		if isE2EMessage && unhandledHousekeepingFields[string(f.fd.Name())] {
			continue
		}
		c.visitField(f.fd, f.val, depth+1)
	}
}

func (c *unhandledCollector) add(s string) {
	if c.truncated {
		return
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	if len(s) <= unhandledMaxRunes*utf8.UTFMax {
		if _, dup := c.seen[s]; dup {
			return
		}
	}
	sep := 0
	if len(c.parts) > 0 {
		sep = 1
	}
	remaining := unhandledMaxRunes - c.runes - sep
	if remaining <= 0 {
		c.truncated = true
		return
	}
	// Bound rune inspection before storing or deduplicating so oversized
	// strings never retain megabytes in memory.
	head, cut := takeFirstRunes(s, remaining)
	if !cut {
		c.seen[head] = struct{}{}
	}
	c.parts = append(c.parts, head)
	c.runes += sep + utf8.RuneCountInString(head)
	if cut {
		c.truncated = true
	}
}

func (c *unhandledCollector) text() string {
	if len(c.parts) == 0 {
		return ""
	}
	joined := strings.Join(c.parts, "\n")
	if !c.truncated && utf8.RuneCountInString(joined) <= unhandledMaxRunes {
		return joined
	}
	suffixRunes := utf8.RuneCountInString(unhandledTruncatedSuffix)
	keep := unhandledMaxRunes - suffixRunes
	chars := []rune(joined)
	if len(chars) > keep {
		chars = chars[:keep]
	}
	return string(chars) + unhandledTruncatedSuffix
}

func takeFirstRunes(s string, maxRunes int) (string, bool) {
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i], true
		}
		count++
	}
	return s, false
}
