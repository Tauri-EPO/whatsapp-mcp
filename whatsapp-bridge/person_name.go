package main

import (
	"context"
	"errors"
	"strings"
	"unicode"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const ownerJIDsEnv = "WHATSAPP_OWNER_JIDS"

const ownerJIDLimit = 32

const personNameMaxRunes = 200

var droppedPersonCategories = []*unicode.RangeTable{unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs, unicode.Cn}

// resolvePersonName is the one display-name order: a saved contact name
// (full name, otherwise first name), then the push name, then the verified
// business name. A blank result means none of those named a person.
func resolvePersonName(_ types.JID, full, push, first, business string) string {
	return firstPersonName(full, first, push, business)
}

// firstPersonName normalizes each candidate, then keeps the first one
// usablePersonName accepts. The returned text is that normalized value.
func firstPersonName(candidates ...string) string {
	for _, candidate := range candidates {
		normalized := normalizePersonName(candidate)
		if usablePersonName(normalized) {
			return normalized
		}
	}
	return ""
}

// normalizePersonName drops Cc, Cf, Co, Cs and Cn, turns every Z separator
// into an ASCII space, collapses runs of spaces, trims and keeps 200 runes.
func normalizePersonName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	pendingSpace := false
	started := false
	runes := 0
	for _, r := range name {
		if unicode.IsOneOf(droppedPersonCategories, r) {
			continue
		}
		if unicode.Is(unicode.Zs, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			if started {
				pendingSpace = true
			}
			continue
		}
		if pendingSpace {
			if runes == personNameMaxRunes {
				break
			}
			b.WriteByte(' ')
			runes++
			pendingSpace = false
		}
		if runes == personNameMaxRunes {
			break
		}
		b.WriteRune(r)
		runes++
		started = true
	}
	return b.String()
}

// usablePersonName is true when the normalized text has a letter and is not a JID.
func usablePersonName(name string) bool {
	if name == "" || strings.Contains(name, "@") {
		return false
	}
	for _, r := range name {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// parseOwnerUsers reads WHATSAPP_OWNER_JIDS: extra phone numbers or user JIDs
// that count as self for mentions_owner. Empty is none. The value is never
// included in the error.
func parseOwnerUsers(raw string) (map[string]struct{}, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	users := map[string]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		user, ok := ownerUser(part)
		if !ok {
			return nil, errOwnerJIDs
		}
		if _, exists := users[user]; exists {
			continue
		}
		if len(users) >= ownerJIDLimit {
			return nil, errOwnerJIDs
		}
		users[user] = struct{}{}
	}
	if len(users) == 0 {
		return nil, errOwnerJIDs
	}
	return users, nil
}

var errOwnerJIDs = errors.New("WHATSAPP_OWNER_JIDS must list at most 32 phone numbers or user JIDs")

func ownerUser(part string) (string, bool) {
	part = strings.TrimSpace(part)
	if part == "" {
		return "", false
	}
	if strings.Contains(part, "@") {
		parsed, err := types.ParseJID(part)
		if err != nil {
			return "", false
		}
		parsed = parsed.ToNonAD()
		if parsed.Server != types.DefaultUserServer && parsed.Server != types.HiddenUserServer {
			return "", false
		}
		if !plainUser(parsed.User) {
			return "", false
		}
		return parsed.User, true
	}
	if !plainUser(part) {
		return "", false
	}
	return part, true
}

func plainUser(user string) bool {
	if len(user) < 5 || len(user) > 20 {
		return false
	}
	for _, ch := range user {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

// storePersonName reads one contact with resolvePersonName. A miss is empty.
func storePersonName(client *whatsmeow.Client) func(types.JID) string {
	return func(jid types.JID) string {
		if client == nil || client.Store == nil || client.Store.Contacts == nil || jid.IsEmpty() {
			return ""
		}
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid.ToNonAD())
		if err != nil || !contact.Found {
			return ""
		}
		return resolvePersonName(jid.ToNonAD(), contact.FullName, contact.PushName, contact.FirstName, contact.BusinessName)
	}
}

// senderDisplayName resolves the sender the same way, using the event push
// name only when the contact store has none. resolved is the phone when the
// event sender was a mapped LID; original is the JID on the event, kept so
// the LID contact is still read. The bool is sender_name_unknown.
func (b *Bridge) senderDisplayName(resolved, original types.JID, pushFallback string) (string, bool) {
	lookup := resolved.ToNonAD()
	fromEvent := original.ToNonAD()
	var client *whatsmeow.Client
	if b != nil {
		client = b.currentClient()
	}
	// The live path has already turned a mapped LID into a phone. Ask both
	// contacts. Do not look the LID up again from the phone: that is a second
	// LID-store read, and the event already carried the original JID.
	candidates := uniqueUserJIDs(lookup, fromEvent)
	if len(candidates) > 0 && candidates[0].Server == types.HiddenUserServer && client != nil {
		if alt := contactPhoneOf(storeAltJID(client), candidates[0]); !alt.IsEmpty() {
			candidates = uniqueUserJIDs(append([]types.JID{alt}, candidates...)...)
		}
	}
	// Phone, then the original event JID. Each saved field is validated on its
	// own, so a number stored as the phone's full name cannot hide the LID name.
	// Order: full name, first name, push name (stored, then the event), verified.
	contacts := storedPersonContacts(client, candidates)
	names := make([]string, 0, len(contacts)*4+1)
	for _, contact := range contacts {
		names = append(names, contact.FullName)
	}
	for _, contact := range contacts {
		names = append(names, contact.FirstName)
	}
	for _, contact := range contacts {
		names = append(names, contact.PushName)
	}
	names = append(names, pushFallback)
	for _, contact := range contacts {
		names = append(names, contact.BusinessName)
	}
	if name := firstPersonName(names...); name != "" {
		return name, false
	}
	return "", true
}

func storedPersonContacts(client *whatsmeow.Client, jids []types.JID) []types.ContactInfo {
	if client == nil || client.Store == nil || client.Store.Contacts == nil {
		return nil
	}
	out := make([]types.ContactInfo, 0, len(jids))
	for _, jid := range jids {
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid.ToNonAD())
		if err != nil || !contact.Found {
			continue
		}
		out = append(out, contact)
	}
	return out
}

func uniqueUserJIDs(jids ...types.JID) []types.JID {
	out := make([]types.JID, 0, len(jids))
	for _, jid := range jids {
		if jid.IsEmpty() {
			continue
		}
		jid = jid.ToNonAD()
		if jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer {
			continue
		}
		seen := false
		for _, have := range out {
			if have == jid {
				seen = true
				break
			}
		}
		if !seen {
			out = append(out, jid)
		}
	}
	return out
}

// contactPhoneOf returns the phone form of a LID. A phone JID is left alone:
// the contact store is already keyed by it, and a phone-to-LID read is not
// needed to name the person.
func contactPhoneOf(alt func(types.JID) types.JID, jid types.JID) types.JID {
	if alt == nil || jid.Server != types.HiddenUserServer {
		return types.EmptyJID
	}
	other := alt(jid).ToNonAD()
	if other.IsEmpty() || other == jid || other.Server != types.DefaultUserServer {
		return types.EmptyJID
	}
	return other
}

// mentionDisplayNames is parallel to the raw mention list: the same length
// and order, with a nil entry where the person has no saved, push or verified name.
func mentionDisplayNames(raw []string, alt func(types.JID) types.JID, nameOf func(types.JID) string) []*string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]*string, len(raw))
	for i, rawJID := range raw {
		parsed, err := types.ParseJID(strings.TrimSpace(rawJID))
		if err != nil || parsed.User == "" {
			continue
		}
		parsed = parsed.ToNonAD()
		if nameOf == nil || (parsed.Server != types.DefaultUserServer && parsed.Server != types.HiddenUserServer) {
			continue
		}
		name := nameOf(parsed)
		if name == "" {
			if other := contactPhoneOf(alt, parsed); !other.IsEmpty() {
				name = nameOf(other)
			}
		}
		if name == "" {
			continue
		}
		copied := name
		out[i] = &copied
	}
	return out
}

// mentionTargetsUsers reports whether any raw mention is one of the extra
// self users. It does not treat the paired account as one of them.
func mentionTargetsUsers(raw []string, users map[string]struct{}) bool {
	if len(users) == 0 {
		return false
	}
	for _, rawJID := range raw {
		parsed, err := types.ParseJID(strings.TrimSpace(rawJID))
		if err != nil || parsed.User == "" {
			continue
		}
		if _, ok := users[parsed.ToNonAD().User]; ok {
			return true
		}
	}
	return false
}
