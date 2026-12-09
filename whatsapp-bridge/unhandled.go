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
)

type unhandledNotice struct {
	typeName string
	id       string
}

// Top-level waE2E.Message fields that never produce a fallback row:
// protocol/crypto housekeeping, call/history records handled elsewhere,
// intentionally omitted payment/tally/invite envelopes (content.go), empty
// peeled wrappers, and already-parsed text/contact types when empty.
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
	// Peeled envelopes only remain set when their inner Message was nil.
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
	// Already-parsed fields with empty payloads stay empty rather than
	// becoming unsupported-type placeholders.
	"conversation":         true,
	"extendedTextMessage":  true,
	"contactMessage":       true,
	"contactsArrayMessage": true,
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
	c := &unhandledCollector{seen: make(map[string]struct{})}
	for _, f := range fields {
		name := string(f.fd.Name())
		if unhandledHousekeepingFields[name] {
			continue
		}
		types = append(types, name)
		c.visitField(f.fd, f.val, 1)
	}
	if len(types) == 0 {
		return "", "", false
	}
	typeName = strings.Join(types, ",")
	if text := c.text(); text != "" {
		return typeName, text, false
	}
	return typeName, fmt.Sprintf("[unsupported WhatsApp message: %s]", typeName), true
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
	case "contextInfo", "quotedMessage", "messageContextInfo":
		return true
	}
	if fd.Kind() == protoreflect.MessageKind && fd.Message() != nil {
		switch fd.Message().FullName() {
		case "WAWebProtobufsE2E.ContextInfo", "WAWebProtobufsE2E.MessageContextInfo":
			return true
		}
	}
	return false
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
			if !unhandledReadableFields[string(fd.Name())] {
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
		if unhandledReadableFields[string(fd.Name())] {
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
	for _, f := range sortedPopulatedFields(m) {
		if c.truncated || c.nodes >= unhandledMaxNodes {
			return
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
