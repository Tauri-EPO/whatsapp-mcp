package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestResolvePersonName(t *testing.T) {
	jid := types.NewJID("5511999999999", types.DefaultUserServer)
	cases := []struct {
		name                   string
		full, push, first, biz string
		want                   string
	}{
		{name: "saved full", full: "Alice", push: "bobby", first: "Eve", biz: "Bob", want: "Alice"},
		{name: "first when full empty", push: "bobby", first: "Alice", biz: "Eve", want: "Alice"},
		{name: "push when no saved name", push: "Bob", biz: "Eve", want: "Bob"},
		{name: "verified alone", biz: "Eve", want: "Eve"},
		{name: "number is not a name", full: "5511999999999", push: "5511888888888", biz: "+55 11 77777-7777", want: ""},
		{name: "jid is not a name", full: "5511888888888@s.whatsapp.net", first: "Alice", want: "Alice"},
		{name: "signs around a number are not a name", full: "+55 (11) 88888-8888", push: "Bob", want: "Bob"},
		{name: "blank", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolvePersonName(jid, tc.full, tc.push, tc.first, tc.biz); got != tc.want {
				t.Fatalf("resolvePersonName() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPersonNameNormalizesBeforeClassifying(t *testing.T) {
	numbers := []string{
		"+55 (11) 88888-8888",
		"+55(11)88888-8888",
		"+55 11 88888-8888",
		"+5511888888888",
		"+1 954-555-0100",
		"+19545550100",
		"+1 (954) 555-0100",
		"+\u0665\u0665 (\u0661\u0661) \u0668\u0668\u0668\u0668\u0668-\u0668\u0668\u0668\u0668",
	}
	var noise []rune
	for r := rune(0); r <= 0x1f; r++ {
		noise = append(noise, r)
	}
	noise = append(noise, 0x7f, 0x85)
	noise = append(noise,
		'\u00ad', '\u061c', '\u200b', '\u200c', '\u200d', '\u200e', '\u200f',
		'\u202a', '\u202b', '\u202c', '\u202d', '\u202e',
		'\u2060', '\u2066', '\u2067', '\u2068', '\u2069', '\ufeff',
		'\u00a0', '\u1680', '\u2000', '\u2003', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000',
		'+', '(', ')', '-', '.', ',', ';', ':', '!', '?', '\'', '"', '/', '#', '*',
	)
	for _, number := range numbers {
		for _, mark := range noise {
			for _, where := range []string{"before", "inside", "after"} {
				sample := number
				switch where {
				case "before":
					sample = string(mark) + number
				case "inside":
					sample = number[:1] + string(mark) + number[1:]
				case "after":
					sample = number + string(mark)
				}
				if got := firstPersonName(sample); got != "" {
					t.Fatalf("U+%04X %s a number classified as %q", mark, where, got)
				}
				if got := firstPersonName(sample, "Alice"); got != "Alice" {
					t.Fatalf("U+%04X %s a number hid Alice: %q", mark, where, got)
				}
			}
		}
	}
	for _, name := range []string{"Álice", "Alice 😀", "山田", "علي", "Alice\u200e"} {
		want := name
		if name == "Alice\u200e" {
			want = "Alice"
		}
		if got := firstPersonName(name); got != want {
			t.Fatalf("name %q normalized to %q", name, got)
		}
	}
	if got := firstPersonName("Alice\u00a0\u2003Bob"); got != "Alice Bob" {
		t.Fatalf("collapsed name = %q", got)
	}
	long := strings.Repeat("A", 100) + "\x00" + strings.Repeat("B", 130)
	got := firstPersonName(long)
	if strings.Contains(got, "\x00") || len([]rune(got)) != personNameMaxRunes {
		t.Fatalf("capped name len=%d contains NUL=%v", len([]rune(got)), strings.Contains(got, "\x00"))
	}
}

func TestParseOwnerUsers(t *testing.T) {
	users, err := parseOwnerUsers("")
	if err != nil || users != nil {
		t.Fatalf("empty = %#v %v", users, err)
	}
	users, err = parseOwnerUsers("5511999999999, 5511888888888@s.whatsapp.net, 100000000000001@lid, 5511999999999")
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"5511999999999", "5511888888888", "100000000000001"} {
		if _, ok := users[user]; !ok {
			t.Fatalf("missing %s in %#v", user, users)
		}
	}
	if len(users) != 3 {
		t.Fatalf("len = %d", len(users))
	}
	if _, err := parseOwnerUsers("not-a-jid"); err == nil || strings.Contains(err.Error(), "not-a-jid") {
		t.Fatalf("invalid error = %v", err)
	}
	if _, err := parseOwnerUsers("120363000000000001@g.us"); err == nil {
		t.Fatal("group JID accepted")
	}
	// 33 copies of one user are one identity.
	if _, err := parseOwnerUsers(strings.Repeat("5511999999999,", 33)); err != nil {
		t.Fatal(err)
	}
	var many []string
	for i := 0; i < 33; i++ {
		many = append(many, fmt.Sprintf("1202555%02d", i))
	}
	if _, err := parseOwnerUsers(strings.Join(many, ",")); err == nil {
		t.Fatal("33 users accepted")
	}
}

type namedContactStore struct {
	store.ContactStore
	byJID map[types.JID]types.ContactInfo
	seen  []types.JID
}

func (s *namedContactStore) GetContact(_ context.Context, jid types.JID) (types.ContactInfo, error) {
	s.seen = append(s.seen, jid)
	info, ok := s.byJID[jid]
	if !ok {
		return types.ContactInfo{}, nil
	}
	return info, nil
}

func TestSenderDisplayNameReadsContactsBeforeEventPush(t *testing.T) {
	phone := types.NewJID("5511888888888", types.DefaultUserServer)
	lid := types.NewJID("100000000000006", types.HiddenUserServer)
	lids := &mockLIDStore{pnByLID: map[types.JID]types.JID{lid: phone}}
	contacts := &namedContactStore{byJID: map[types.JID]types.ContactInfo{
		phone: {Found: true, PushName: "Bob"},
		lid:   {Found: true, FullName: "Alice"},
	}}
	client := newTestClient(lids)
	client.Store.Contacts = contacts
	b := &Bridge{Client: client}

	// Production passes the phone resolveUserJID already returned, plus the LID.
	name, unknown := b.senderDisplayName(phone, lid, "Eve")
	if name != "Alice" || unknown {
		t.Fatalf("saved LID name = %q unknown=%v", name, unknown)
	}
	if len(contacts.seen) != 2 {
		t.Fatalf("contacts read = %v", contacts.seen)
	}

	contacts.byJID = map[types.JID]types.ContactInfo{
		lid: {Found: true, FullName: "Alice"},
	}
	contacts.seen = nil
	name, unknown = b.senderDisplayName(phone, lid, "Eve")
	if name != "Alice" || unknown {
		t.Fatalf("empty phone row hid the LID contact: %q unknown=%v seen=%v", name, unknown, contacts.seen)
	}

	contacts.byJID = map[types.JID]types.ContactInfo{
		phone: {Found: true, FullName: "Alice"},
	}
	contacts.seen = nil
	name, unknown = b.senderDisplayName(phone, lid, "Eve")
	if name != "Alice" || unknown {
		t.Fatalf("phone contact = %q unknown=%v", name, unknown)
	}

	contacts.byJID = nil
	contacts.seen = nil
	name, unknown = b.senderDisplayName(phone, lid, "Eve")
	if name != "Eve" || unknown {
		t.Fatalf("event push = %q unknown=%v", name, unknown)
	}
}

func TestWebhookEventUsesSavedNameFromEitherIdentity(t *testing.T) {
	phone := types.NewJID("5511888888888", types.DefaultUserServer)
	lid := types.NewJID("100000000000006", types.HiddenUserServer)
	group := types.NewJID("120363000000000001", types.GroupServer)
	cases := []struct {
		name     string
		contacts map[types.JID]types.ContactInfo
	}{
		{name: "saved only on lid", contacts: map[types.JID]types.ContactInfo{
			lid: {Found: true, FullName: "Alice"},
		}},
		{name: "saved only on phone", contacts: map[types.JID]types.ContactInfo{
			phone: {Found: true, FullName: "Alice"},
		}},
		{name: "phone number does not hide lid name", contacts: map[types.JID]types.ContactInfo{
			phone: {Found: true, FullName: phone.User},
			lid:   {Found: true, FullName: "Alice"},
		}},
		{name: "marked formatted number does not hide lid name", contacts: map[types.JID]types.ContactInfo{
			phone: {Found: true, FullName: "+\u200e55 (11) 88888\u200e-8888"},
			lid:   {Found: true, FullName: "Alice"},
		}},
		{name: "control inside a number does not hide lid name", contacts: map[types.JID]types.ContactInfo{
			phone: {Found: true, FullName: "+\x0055 (11) 88888-8888"},
			lid:   {Found: true, FullName: "Alice"},
		}},
		{name: "arabic digits do not hide lid name", contacts: map[types.JID]types.ContactInfo{
			phone: {Found: true, FullName: "+\u0665\u0665 (\u0661\u0661) \u0668\u0668\u0668\u0668\u0668-\u0668\u0668\u0668\u0668"},
			lid:   {Found: true, FullName: "Alice"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, kind := range []string{"message", "reaction"} {
				t.Run(kind, func(t *testing.T) {
					payload := webhookSenderName(t, phone, lid, group, tc.contacts, kind)
					if payload["sender"] != phone.User {
						t.Fatalf("sender = %#v, want the resolved phone", payload["sender"])
					}
					if payload["sender_name"] != "Alice" {
						t.Fatalf("sender_name = %#v, push must not hide the saved contact", payload["sender_name"])
					}
					if _, ok := payload["sender_name_unknown"]; ok {
						t.Fatalf("known contact reported unknown: %#v", payload["sender_name_unknown"])
					}
				})
			}
		})
	}
}

func webhookSenderName(t *testing.T, phone, lid, group types.JID, contacts map[types.JID]types.ContactInfo, kind string) map[string]any {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read webhook: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WEBHOOK_URL", srv.URL)
	t.Setenv("WEBHOOK_ENABLED", "true")

	lids := &mockLIDStore{pnByLID: map[types.JID]types.JID{lid: phone}}
	client := newTestClient(lids)
	client.Store.Contacts = &namedContactStore{byJID: contacts}
	b := testBridge(t, client, newTestMessageStore(t), testLogger())
	var msg *events.Message
	if kind == "reaction" {
		msg = buildReactionMessage(group, lid, false, "FAKE-TARGET", "👍")
	} else {
		msg = buildTextMessage(group, lid, phone, types.EmptyJID, false, "hello")
	}
	msg.Info.Sender = lid
	msg.Info.SenderAlt = phone
	msg.Info.PushName = "Eve"
	msg.Info.IsGroup = true
	msg.Info.ID = "FAKE-" + kind
	b.handleEvent(msg, nil)

	payload := map[string]any{}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode webhook: %v body %s", err, body)
	}
	return payload
}

func TestMentionDisplayNamesKeepRawOrder(t *testing.T) {
	phone := types.NewJID("5511888888888", types.DefaultUserServer)
	lid := types.NewJID("100000000000006", types.HiddenUserServer)
	alt := func(jid types.JID) types.JID {
		if jid == lid {
			return phone
		}
		if jid == phone {
			return lid
		}
		return types.EmptyJID
	}
	nameOf := func(jid types.JID) string {
		if jid == phone {
			return "Bob"
		}
		return ""
	}
	raw := []string{lid.String(), "not a jid", phone.String(), "5511777777777@s.whatsapp.net"}
	names := mentionDisplayNames(raw, alt, nameOf)
	if len(names) != len(raw) {
		t.Fatalf("len = %d", len(names))
	}
	if names[0] == nil || *names[0] != "Bob" || names[1] != nil || names[2] == nil || *names[2] != "Bob" || names[3] != nil {
		t.Fatalf("names = %#v", derefNames(names))
	}
	if mentionTargetsUsers(raw, map[string]struct{}{"5511777777777": {}}) != true {
		t.Fatal("configured user was not an owner mention")
	}
	if mentionTargetsUsers(raw, map[string]struct{}{"5511999999999": {}}) {
		t.Fatal("paired account is not an extra self")
	}
}

func derefNames(names []*string) []any {
	out := make([]any, len(names))
	for i, name := range names {
		if name == nil {
			out[i] = nil
			continue
		}
		out[i] = *name
	}
	return out
}

func TestSendWebhookIncludesSenderAndMentionNames(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	t.Setenv("WEBHOOK_URL", srv.URL)
	bob := "Bob"
	view := webhookMentionView{
		Me:            true,
		Owner:         true,
		SenderName:    "Alice",
		SenderUnknown: false,
		Names:         []*string{&bob, nil},
	}
	newTestWebhook().SendWebhookWithMessageID(
		"5511888888888@s.whatsapp.net", "hi", "120363000000000001@g.us", false,
		"", "", "", nil, []string{"5511999999999@s.whatsapp.net", "not"}, "FAKE-MESSAGE-ID", true, view,
	)
	payload := map[string]any{}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode: %v body %s", err, body)
	}
	if payload["sender_name"] != "Alice" {
		t.Fatalf("sender_name = %#v", payload["sender_name"])
	}
	if _, ok := payload["sender_name_unknown"]; ok {
		t.Fatalf("known sender reported unknown: %s", body)
	}
	if payload["mentions_owner"] != true || payload["mentionsMe"] != true {
		t.Fatalf("flags = %s", body)
	}
	names, ok := payload["mentioned_names"].([]any)
	if !ok || len(names) != 2 || names[0] != "Bob" || names[1] != nil {
		t.Fatalf("mentioned_names = %#v", payload["mentioned_names"])
	}

	body = nil
	unknown := webhookMentionView{SenderUnknown: true}
	newTestWebhook().SendWebhookWithMessageID(
		"100000000000006@lid", "hi", "120363000000000001@g.us", false,
		"", "", "", nil, nil, "FAKE-MESSAGE-ID", true, unknown,
	)
	payload = map[string]any{}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode unknown: %v", err)
	}
	if payload["sender_name_unknown"] != true {
		t.Fatalf("unknown sender = %s", body)
	}
	if _, ok := payload["sender_name"]; ok {
		t.Fatalf("invented sender_name: %s", body)
	}
}
