package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func TestTypingUsesSharedRecipientSpelling(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
		invalid   bool
	}{
		{"12025551234", "12025551234@s.whatsapp.net", false},
		{"12025551234@s.whatsapp.net", "12025551234@s.whatsapp.net", false},
		{"111222333444555@lid", "111222333444555@lid", false},
		{"120363000000000001@g.us", "120363000000000001@g.us", false},
		{"1.2.3@s.whatsapp.net", "", true},
		{"12025551234:3@s.whatsapp.net", "", true},
		{"12025551234@S.WHATSAPP.NET", "12025551234@s.whatsapp.net", false},
		{" \t12025551234@s.whatsapp.net\n", "12025551234@s.whatsapp.net", false},
	} {
		for _, typing := range []bool{false, true} {
			t.Run(tc.raw, func(t *testing.T) {
				b := testBridge(t, nil, newTestMessageStore(t), testLogger())
				calls := 0
				b.chatPresence = func(ctx context.Context, jid types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error {
					calls++
					wantState := types.ChatPresencePaused
					if typing {
						wantState = types.ChatPresenceComposing
					}
					if tc.invalid || jid.String() != tc.want || state != wantState || media != types.ChatPresenceMediaText {
						t.Fatalf("presence=%s %s %s, want target=%s", jid, state, media, tc.want)
					}
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) <= 0 || time.Until(deadline) > actionDeadline {
						t.Fatalf("action deadline must be bounded by %s: %v", actionDeadline, deadline)
					}
					return nil
				}
				body, _ := json.Marshal(map[string]any{"recipient": tc.raw, "is_typing": typing})
				rec := httptest.NewRecorder()
				b.newRESTMux(8080, sendRecipientToken).ServeHTTP(rec, seamRequest(http.MethodPost, "/api/typing", string(body), sendRecipientToken))
				var response struct {
					Success bool `json:"success"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if tc.invalid {
					if calls != 0 || response.Success || rec.Code != http.StatusBadRequest {
						t.Fatalf("bad JID sent: %s calls=%d", rec.Body.String(), calls)
					}
				} else if rec.Code != http.StatusOK || !response.Success || calls != 1 {
					t.Fatalf("status=%d body=%s calls=%d", rec.Code, rec.Body.String(), calls)
				}
			})
		}
	}
}

type typingSpyLIDStore struct {
	mockLIDStore
	err   error
	calls []types.JID
}

func (s *typingSpyLIDStore) GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error) {
	s.calls = append(s.calls, pn)
	if s.err != nil {
		return types.EmptyJID, s.err
	}
	return s.mockLIDStore.GetLIDForPN(ctx, pn)
}

func TestTypingTargets(t *testing.T) {
	phone := types.NewJID("12025551234", types.DefaultUserServer)
	brPhone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("111222333444555", types.HiddenUserServer)
	brLID := types.NewJID("100000000000001", types.HiddenUserServer)
	deviceLID := lid
	deviceLID.Device = 4
	group := types.NewJID("120363000000000001", types.GroupServer)

	cases := []struct {
		name        string
		raw         string
		lidStore    func() store.LIDStore
		wantTargets []string
		wantWarn    string
	}{
		{
			name:        "phone JID with known LID sends LID then phone",
			raw:         phone.String(),
			lidStore:    func() store.LIDStore { return &mockLIDStore{lidByPN: map[types.JID]types.JID{phone: lid}} },
			wantTargets: []string{lid.String(), phone.String()},
		},
		{
			name:        "bare phone with known LID sends LID then phone",
			raw:         phone.User,
			lidStore:    func() store.LIDStore { return &mockLIDStore{lidByPN: map[types.JID]types.JID{phone: lid}} },
			wantTargets: []string{lid.String(), phone.String()},
		},
		{
			name:        "formatted phone with known LID normalizes before lookup",
			raw:         "+55 11 99999-9999",
			lidStore:    func() store.LIDStore { return &mockLIDStore{lidByPN: map[types.JID]types.JID{brPhone: brLID}} },
			wantTargets: []string{brLID.String(), brPhone.String()},
		},
		{
			name:        "device-suffixed LID from store is stripped to non-AD",
			raw:         phone.String(),
			lidStore:    func() store.LIDStore { return &mockLIDStore{lidByPN: map[types.JID]types.JID{phone: deviceLID}} },
			wantTargets: []string{lid.String(), phone.String()},
		},
		{
			name:        "phone JID without LID mapping sends phone only",
			raw:         phone.String(),
			lidStore:    func() store.LIDStore { return &mockLIDStore{} },
			wantTargets: []string{phone.String()},
		},
		{
			name:        "phone JID with nil LID store sends phone only without warning",
			raw:         phone.String(),
			lidStore:    func() store.LIDStore { return nil },
			wantTargets: []string{phone.String()},
		},
		{
			name: "LID lookup error warns and falls back to phone JID",
			raw:  phone.String(),
			lidStore: func() store.LIDStore {
				return &typingSpyLIDStore{err: errors.New("lid db busy")}
			},
			wantTargets: []string{phone.String()},
			wantWarn:    "lid db busy",
		},
		{
			name: "non-LID value from store is ignored and deduplicated",
			raw:  phone.String(),
			lidStore: func() store.LIDStore {
				return &mockLIDStore{lidByPN: map[types.JID]types.JID{phone: phone}}
			},
			wantTargets: []string{phone.String()},
		},
		{
			name: "empty-user LID from store is ignored",
			raw:  phone.String(),
			lidStore: func() store.LIDStore {
				return &mockLIDStore{lidByPN: map[types.JID]types.JID{phone: {Server: types.HiddenUserServer}}}
			},
			wantTargets: []string{phone.String()},
		},
		{
			name: "explicit LID JID sends once to LID",
			raw:  lid.String(),
			lidStore: func() store.LIDStore {
				return &mockLIDStore{
					lidByPN: map[types.JID]types.JID{phone: lid},
					pnByLID: map[types.JID]types.JID{lid: phone},
				}
			},
			wantTargets: []string{lid.String()},
		},
		{
			name: "group JID sends once to group",
			raw:  group.String(),
			lidStore: func() store.LIDStore {
				return &mockLIDStore{lidByPN: map[types.JID]types.JID{phone: lid}}
			},
			wantTargets: []string{group.String()},
		},
	}

	for _, tc := range cases {
		for _, typing := range []bool{true, false} {
			mode := "paused"
			wantState := types.ChatPresencePaused
			if typing {
				mode = "composing"
				wantState = types.ChatPresenceComposing
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				logger := &recordingLogger{}
				b := testBridge(t, newTestClient(tc.lidStore()), newTestMessageStore(t), logger)
				b.RESTBind = defaultBridgeBind
				var gotTargets []string
				b.chatPresence = func(_ context.Context, jid types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error {
					if state != wantState || media != types.ChatPresenceMediaText {
						t.Fatalf("presence=%s %s, want %s %s", state, media, wantState, types.ChatPresenceMediaText)
					}
					gotTargets = append(gotTargets, jid.String())
					return nil
				}
				body, _ := json.Marshal(map[string]any{"recipient": tc.raw, "is_typing": typing})
				rec := httptest.NewRecorder()
				b.newRESTMux(8080, sendRecipientToken).ServeHTTP(rec, seamRequest(http.MethodPost, "/api/typing", string(body), sendRecipientToken))

				var response struct {
					Success bool   `json:"success"`
					Message string `json:"message"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if rec.Code != http.StatusOK || !response.Success {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				if !reflect.DeepEqual(gotTargets, tc.wantTargets) {
					t.Fatalf("targets=%v, want %v", gotTargets, tc.wantTargets)
				}
				logs := logger.String()
				if tc.wantWarn != "" {
					if !strings.Contains(logs, "[WARN]") || !strings.Contains(logs, tc.wantWarn) {
						t.Fatalf("expected warning %q in logs, got %q", tc.wantWarn, logs)
					}
				} else if strings.Contains(logs, "[WARN]") {
					t.Fatalf("unexpected warning log: %q", logs)
				}
			})
		}
	}
}

func TestTypingPartialAndTotalFailure(t *testing.T) {
	phone := types.NewJID("12025551234", types.DefaultUserServer)
	lid := types.NewJID("111222333444555", types.HiddenUserServer)

	cases := []struct {
		name           string
		withLID        bool
		errorsByTarget map[string]error
		wantStatus     int
		wantSuccess    bool
		wantTargets    []string
		wantMessageHas []string
		wantWarnHas    string
	}{
		{
			name:           "LID fails and phone succeeds returns 200 with warning",
			withLID:        true,
			errorsByTarget: map[string]error{lid.String(): errors.New("lid rejected")},
			wantStatus:     http.StatusOK,
			wantSuccess:    true,
			wantTargets:    []string{lid.String(), phone.String()},
			wantWarnHas:    lid.String(),
		},
		{
			name:           "LID succeeds and phone fails returns 200 with warning",
			withLID:        true,
			errorsByTarget: map[string]error{phone.String(): errors.New("phone rejected")},
			wantStatus:     http.StatusOK,
			wantSuccess:    true,
			wantTargets:    []string{lid.String(), phone.String()},
			wantWarnHas:    phone.String(),
		},
		{
			name:    "both fail with distinct errors returns 500 with both causes",
			withLID: true,
			errorsByTarget: map[string]error{
				lid.String():   errors.New("lid rejected"),
				phone.String(): errors.New("phone rejected"),
			},
			wantStatus:     http.StatusInternalServerError,
			wantSuccess:    false,
			wantTargets:    []string{lid.String(), phone.String()},
			wantMessageHas: []string{"lid rejected", "phone rejected"},
		},
		{
			name:    "both fail with same error returns 500 without duplicating message",
			withLID: true,
			errorsByTarget: map[string]error{
				lid.String():   errors.New("websocket not connected"),
				phone.String(): errors.New("websocket not connected"),
			},
			wantStatus:     http.StatusInternalServerError,
			wantSuccess:    false,
			wantTargets:    []string{lid.String(), phone.String()},
			wantMessageHas: []string{"websocket not connected"},
		},
		{
			name:           "single target failure returns 500",
			withLID:        false,
			errorsByTarget: map[string]error{phone.String(): errors.New("websocket not connected")},
			wantStatus:     http.StatusInternalServerError,
			wantSuccess:    false,
			wantTargets:    []string{phone.String()},
			wantMessageHas: []string{"websocket not connected"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lids := &mockLIDStore{}
			if tc.withLID {
				lids.lidByPN = map[types.JID]types.JID{phone: lid}
			}
			logger := &recordingLogger{}
			b := testBridge(t, newTestClient(lids), newTestMessageStore(t), logger)
			b.RESTBind = defaultBridgeBind
			var gotTargets []string
			b.chatPresence = func(_ context.Context, jid types.JID, _ types.ChatPresence, _ types.ChatPresenceMedia) error {
				gotTargets = append(gotTargets, jid.String())
				return tc.errorsByTarget[jid.String()]
			}
			body, _ := json.Marshal(map[string]any{"recipient": phone.String(), "is_typing": true})
			rec := httptest.NewRecorder()
			b.newRESTMux(8080, sendRecipientToken).ServeHTTP(rec, seamRequest(http.MethodPost, "/api/typing", string(body), sendRecipientToken))

			var response struct {
				Success bool   `json:"success"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.wantStatus || response.Success != tc.wantSuccess {
				t.Fatalf("status=%d body=%s, want status=%d success=%v", rec.Code, rec.Body.String(), tc.wantStatus, tc.wantSuccess)
			}
			if !reflect.DeepEqual(gotTargets, tc.wantTargets) {
				t.Fatalf("targets=%v, want %v", gotTargets, tc.wantTargets)
			}
			for _, part := range tc.wantMessageHas {
				if !strings.Contains(response.Message, part) {
					t.Fatalf("message=%q missing %q", response.Message, part)
				}
			}
			if tc.name == "both fail with same error returns 500 without duplicating message" {
				if strings.Count(response.Message, "websocket not connected") != 1 {
					t.Fatalf("expected single error occurrence, got %q", response.Message)
				}
			}
			logs := logger.String()
			if tc.wantWarnHas != "" {
				if !strings.Contains(logs, "[WARN]") || !strings.Contains(logs, tc.wantWarnHas) {
					t.Fatalf("expected warning mentioning %q, got %q", tc.wantWarnHas, logs)
				}
			} else if strings.Contains(logs, "[WARN]") {
				t.Fatalf("unexpected warning log: %q", logs)
			}
		})
	}
}

func TestTypingCanceledContextStopsSecondTarget(t *testing.T) {
	phone := types.NewJID("12025551234", types.DefaultUserServer)
	lid := types.NewJID("111222333444555", types.HiddenUserServer)
	b := testBridge(t, newTestClient(&mockLIDStore{lidByPN: map[types.JID]types.JID{phone: lid}}), newTestMessageStore(t), testLogger())
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var gotTargets []string
	b.chatPresence = func(_ context.Context, jid types.JID, _ types.ChatPresence, _ types.ChatPresenceMedia) error {
		gotTargets = append(gotTargets, jid.String())
		cancel()
		return context.Canceled
	}
	body, _ := json.Marshal(map[string]any{"recipient": phone.String(), "is_typing": true})
	req := seamRequest(http.MethodPost, "/api/typing", string(body), sendRecipientToken).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	b.newRESTMux(8080, sendRecipientToken).ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !reflect.DeepEqual(gotTargets, []string{lid.String()}) {
		t.Fatalf("targets=%v, want only [%s]", gotTargets, lid)
	}
}

func TestTypingAllowListDeniesBeforeLookupAndPresence(t *testing.T) {
	allowedPhone := types.NewJID("5511999999999", types.DefaultUserServer)
	allowedLID := types.NewJID("100000000000001", types.HiddenUserServer)
	deniedPhone := types.NewJID("12025551234", types.DefaultUserServer)
	deniedLID := types.NewJID("111222333444555", types.HiddenUserServer)
	deniedGroup := types.NewJID("120363000000000001", types.GroupServer)

	spy := &typingSpyLIDStore{
		mockLIDStore: mockLIDStore{
			lidByPN: map[types.JID]types.JID{
				allowedPhone: allowedLID,
				deniedPhone:  deniedLID,
			},
		},
	}
	b := testBridge(t, newTestClient(spy), newTestMessageStore(t), testLogger())
	b.Policy = b.runtimeChatPolicy(parseChatPolicy(allowedPhone.User))

	var gotTargets []string
	b.chatPresence = func(_ context.Context, jid types.JID, _ types.ChatPresence, _ types.ChatPresenceMedia) error {
		gotTargets = append(gotTargets, jid.String())
		return nil
	}
	mux := b.newRESTMux(8080, sendRecipientToken)

	for _, denied := range []string{deniedPhone.User, deniedPhone.String(), deniedLID.String(), deniedGroup.String()} {
		body, _ := json.Marshal(map[string]any{"recipient": denied, "is_typing": true})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, seamRequest(http.MethodPost, "/api/typing", string(body), sendRecipientToken))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("denied=%q status=%d body=%s", denied, rec.Code, rec.Body.String())
		}
	}
	if len(spy.calls) != 0 || len(gotTargets) != 0 {
		t.Fatalf("denied request reached lookup=%v or presence=%v", spy.calls, gotTargets)
	}

	body, _ := json.Marshal(map[string]any{"recipient": allowedPhone.User, "is_typing": true})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, seamRequest(http.MethodPost, "/api/typing", string(body), sendRecipientToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("allowed status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !reflect.DeepEqual(gotTargets, []string{allowedLID.String(), allowedPhone.String()}) {
		t.Fatalf("allowed targets=%v, want [%s %s]", gotTargets, allowedLID, allowedPhone)
	}
}
