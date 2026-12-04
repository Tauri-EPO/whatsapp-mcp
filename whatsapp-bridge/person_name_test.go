package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/types"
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
