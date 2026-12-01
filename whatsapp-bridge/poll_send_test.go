package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

const (
	pollSendToken = "test-token-0123456789"
	pollSendChat  = "120363000000000001@g.us"
)

func pollBody(t *testing.T, chat, question string, options []string, selectable *int) string {
	t.Helper()
	req := map[string]any{"chat_jid": chat, "question": question, "options": options}
	if selectable != nil {
		req["selectable_count"] = *selectable
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func postPoll(b *Bridge, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	b.newRESTMux(8080, pollSendToken).ServeHTTP(rec, seamRequest(http.MethodPost, "/api/poll/send", body, pollSendToken))
	return rec
}

func pollSendBridge(t *testing.T) (*Bridge, *MessageStore, *[]*waE2E.Message, *[]string) {
	t.Helper()
	ms := newTestMessageStore(t)
	client := newTestClientWithSelf(&mockLIDStore{}, phonePN)
	b := testBridge(t, client, ms, testLogger())
	b.Connected = func() bool { return true }
	sent := []*waE2E.Message{}
	destinations := []string{}
	b.sendMessage = func(_ context.Context, to types.JID, msg *waE2E.Message) (whatsmeow.SendResponse, error) {
		sent = append(sent, proto.Clone(msg).(*waE2E.Message))
		destinations = append(destinations, to.String())
		return whatsmeow.SendResponse{
			ID:        fmt.Sprintf("POLL%d", len(sent)),
			Timestamp: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC),
		}, nil
	}
	return b, ms, &sent, &destinations
}

func TestSendPollRejectsInvalidInput(t *testing.T) {
	b, _, sent, _ := pollSendBridge(t)
	b.sendMessage = func(context.Context, types.JID, *waE2E.Message) (whatsmeow.SendResponse, error) {
		t.Fatal("invalid poll was sent")
		return whatsmeow.SendResponse{}, nil
	}
	one := 1
	zero := 0
	tooMany := 3
	options := make([]string, 13)
	for i := range options {
		options[i] = fmt.Sprintf("opt%d", i)
	}
	cases := []struct{ body, want string }{
		{pollBody(t, pollSendChat, "Almoço?", []string{"Pizza"}, nil), "2 to 12"},
		{pollBody(t, pollSendChat, "Almoço?", options, nil), "2 to 12"},
		{pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "  "}, nil), "must not be empty"},
		{pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Pizza"}, nil), "unique"},
		{pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, &zero), "selectable_count"},
		{pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, &tooMany), "selectable_count"},
		{pollBody(t, pollSendChat, "  ", []string{"Pizza", "Sushi"}, &one), "question is required"},
		{pollBody(t, pollSendChat, strings.Repeat("a", 256), []string{"Pizza", "Sushi"}, nil), "255"},
		{pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", strings.Repeat("b", 101)}, nil), "100"},
		{pollBody(t, "", "Almoço?", []string{"Pizza", "Sushi"}, nil), "chat_jid"},
		{"{", "Invalid request format"},
	}
	for _, tc := range cases {
		rec := postPoll(b, tc.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("body %s: status=%d want 400 containing %q, got %s", tc.body, rec.Code, tc.want, rec.Body.String())
		}
	}
	if len(*sent) != 0 {
		t.Fatalf("sent %d polls", len(*sent))
	}
}

func TestSendPollArchivesCreationAndTally(t *testing.T) {
	b, ms, sent, destinations := pollSendBridge(t)
	if err := ms.UpdateChatEphemeralSettings(pollSendChat, 86400, 1710000000); err != nil {
		t.Fatal(err)
	}
	two := 2
	rec := postPoll(b, pollBody(t, pollSendChat, " Almoço? ", []string{" Pizza ", "Sushi "}, &two))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response SendMessageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Success || response.MessageID != "POLL1" || response.ChatJID != pollSendChat || response.Timestamp != "2026-10-07T12:00:00Z" {
		t.Fatalf("response=%+v", response)
	}
	if b.metrics.messagesSent.Load() != 0 {
		t.Fatal("poll creation counted as an /api/send call")
	}
	if len(*sent) != 1 || (*destinations)[0] != pollSendChat {
		t.Fatalf("sent=%d destinations=%v", len(*sent), *destinations)
	}
	created := (*sent)[0].GetPollCreationMessage()
	if created.GetName() != "Almoço?" || created.GetSelectableOptionsCount() != 2 || len(created.GetOptions()) != 2 || created.GetOptions()[0].GetOptionName() != "Pizza" {
		t.Fatalf("creation=%+v", created)
	}
	if len((*sent)[0].GetMessageContextInfo().GetMessageSecret()) != 32 {
		t.Fatal("poll secret was not attached")
	}
	info := created.GetContextInfo()
	if info.GetExpiration() != 86400 || info.GetEphemeralSettingTimestamp() != 1710000000 {
		t.Fatalf("context=%+v", info)
	}
	var media, content string
	var fromMe bool
	if err := ms.db.QueryRow(`SELECT media_type, content, is_from_me FROM messages WHERE id=? AND chat_jid=?`, "POLL1", pollSendChat).Scan(&media, &content, &fromMe); err != nil {
		t.Fatal(err)
	}
	if media != "poll" || !fromMe || content != "📊 Almoço? — options: Pizza | Sushi" {
		t.Fatalf("media=%q from_me=%v content=%q", media, fromMe, content)
	}
	stored, err := ms.GetPoll("POLL1", pollSendChat)
	if err != nil || stored.Question != "Almoço?" || stored.SelectableCount != 2 || len(stored.Options) != 2 {
		t.Fatalf("stored=%+v err=%v", stored, err)
	}
	if err := ms.StorePollVote("POLL1", pollSendChat, "111", []string{"Pizza"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	results, err := ms.PollResults("POLL1", pollSendChat)
	if err != nil || results.TotalVoters != 1 || results.Options[0].Name != "Pizza" || results.Options[0].Count != 1 {
		t.Fatalf("results=%+v err=%v", results, err)
	}
	tally := httptest.NewRecorder()
	path := "/api/poll?message_id=POLL1&chat_jid=" + url.QueryEscape(pollSendChat)
	b.newRESTMux(8080, pollSendToken).ServeHTTP(tally, seamRequest(http.MethodGet, path, "", pollSendToken))
	var listed PollResultsResponse
	if err := json.Unmarshal(tally.Body.Bytes(), &listed); err != nil || tally.Code != http.StatusOK || !listed.Success || listed.TotalVoters != 1 {
		t.Fatalf("tally status=%d body=%s err=%v", tally.Code, tally.Body.String(), err)
	}

	omitted := postPoll(b, pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, nil))
	if omitted.Code != http.StatusOK {
		t.Fatalf("default selectable: %d %s", omitted.Code, omitted.Body.String())
	}
	second, err := ms.GetPoll("POLL2", pollSendChat)
	if err != nil || second.SelectableCount != 1 {
		t.Fatalf("default selectable stored=%+v err=%v", second, err)
	}
	if (*sent)[1].GetPollCreationMessage().GetSelectableOptionsCount() != 1 {
		t.Fatal("omitted selectable_count was not sent as 1")
	}
}

func TestSendPollAllowListBeforeSend(t *testing.T) {
	b, _, _, _ := pollSendBridge(t)
	b.Policy = b.runtimeChatPolicy(parseChatPolicy("5511999999999"))
	b.Connected = func() bool { t.Fatal("connection touched before denial"); return false }
	b.sendMessage = func(context.Context, types.JID, *waE2E.Message) (whatsmeow.SendResponse, error) {
		t.Fatal("disallowed poll was sent")
		return whatsmeow.SendResponse{}, nil
	}
	rec := postPoll(b, pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSendPollNormalizesPhoneBeforeLookup(t *testing.T) {
	b, _, _, _ := pollSendBridge(t)
	b.Policy = b.runtimeChatPolicy(parseChatPolicy("5511999999999"))
	b.Connected = func() bool { return false }
	called := false
	b.sendMessage = func(context.Context, types.JID, *waE2E.Message) (whatsmeow.SendResponse, error) {
		called = true
		return whatsmeow.SendResponse{}, nil
	}
	rec := postPoll(b, pollBody(t, "+55 (11) 99999-9999", "Almoço?", []string{"Pizza", "Sushi"}, nil))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), notConnectedMessage) || called {
		t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
	}
}

func TestSendPollRequiresBearerAndPost(t *testing.T) {
	b, _, _, _ := pollSendBridge(t)
	body := pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/poll/send", strings.NewReader(body))
	req.Host = "127.0.0.1:8080"
	b.newRESTMux(8080, pollSendToken).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	b.newRESTMux(8080, pollSendToken).ServeHTTP(rec, seamRequest(http.MethodGet, "/api/poll/send", "", pollSendToken))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSendPollHonorsSendBudget(t *testing.T) {
	b := newSettingsBridge(t)
	pn := phonePN.ToNonAD()
	b.Client.Store.ID = &pn
	b.Connected = func() bool { return true }
	limitPatch(t, b, `{"send.rate_per_minute":1}`)
	calls := 0
	b.sendMessage = func(context.Context, types.JID, *waE2E.Message) (whatsmeow.SendResponse, error) {
		calls++
		return whatsmeow.SendResponse{ID: "POLL1", Timestamp: time.Now().UTC()}, nil
	}
	if rec := postPoll(b, pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, nil)); rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postPoll(b, pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, nil)); rec.Code != http.StatusTooManyRequests || calls != 1 {
		t.Fatalf("second: %d calls=%d body=%s", rec.Code, calls, rec.Body.String())
	}
}

func TestSendPollReleasesBudgetOnGroupAdminRefusal(t *testing.T) {
	b := newSettingsBridge(t)
	pn := phonePN.ToNonAD()
	b.Client.Store.ID = &pn
	b.Connected = func() bool { return true }
	limitPatch(t, b, `{"send.rate_per_minute":1}`)
	calls := 0
	b.sendMessage = func(context.Context, types.JID, *waE2E.Message) (whatsmeow.SendResponse, error) {
		calls++
		if calls == 1 {
			return whatsmeow.SendResponse{}, whatsmeow.ErrNoPermissionInGroup
		}
		return whatsmeow.SendResponse{ID: "POLL2", Timestamp: time.Now().UTC()}, nil
	}
	first := postPoll(b, pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, nil))
	if first.Code != http.StatusForbidden || !strings.Contains(first.Body.String(), groupPermissionCode) {
		t.Fatalf("refusal: %d %s", first.Code, first.Body.String())
	}
	second := postPoll(b, pollBody(t, pollSendChat, "Almoço?", []string{"Pizza", "Sushi"}, nil))
	if second.Code != http.StatusOK || calls != 2 {
		t.Fatalf("retry: %d calls=%d body=%s", second.Code, calls, second.Body.String())
	}
}
