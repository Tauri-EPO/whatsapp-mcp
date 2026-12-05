package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestAppStateDisconnectedSendIsUncertain(t *testing.T) {
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
	chat := types.NewJID("222", types.DefaultUserServer)
	before := time.Now()
	b.Connected = func() bool { return true }
	b.SendAppState = func(context.Context, appstate.PatchInfo) error { return whatsmeow.ErrNotConnected }
	err := b.sendRemovalAppState(context.Background(), appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}})
	rec := httptest.NewRecorder()
	writeAppStateResult(rec, err, map[string]any{}, "Chat delete")
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), "outcome is unknown") || strings.Contains(rec.Body.String(), "safe to retry") {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if !b.removalEcho(phoneRemovalKey{"delete_chat", chat.String(), ""}, before.Add(30*time.Minute), false) || b.metrics.phoneDeleteChat.Load() != 1 {
		t.Fatal("uncertain disconnect observation not published")
	}
}

func TestOwnRemovalMultipleEchoesAndUncertainObservation(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(fmt.Sprint(uncertain), func(t *testing.T) {
			log := &recordingLogger{}
			b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
			chat := types.NewJID("222", types.DefaultUserServer)
			b.Connected = func() bool { return true }
			b.SendAppState = func(context.Context, appstate.PatchInfo) error {
				if uncertain {
					return context.DeadlineExceeded
				}
				return nil
			}
			patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
			for range 2 {
				_ = b.sendRemovalAppState(context.Background(), patch)
			}
			for range 2 {
				b.recordPhoneRemoval("delete_chat", chat, "", false)
			}
			want := int64(0)
			if uncertain {
				want = 2
			}
			if b.metrics.phoneDeleteChat.Load() != want || strings.Count(log.String(), "[INFO]") != int(want) {
				t.Fatal(log.String(), b.metrics.phoneDeleteChat.Load())
			}
			if uncertain && !strings.Contains(log.String(), "origin=uncertain") {
				t.Fatal("missing uncertainty note", log.String())
			}
			b.recordPhoneRemoval("delete_chat", chat, "", false)
			if b.metrics.phoneDeleteChat.Load() != want+1 {
				t.Fatal("echo count retained after consumption")
			}
		})
	}
}

func TestOwnRemovalKeysClearedAcrossSessions(t *testing.T) {
	for _, transition := range []string{"logged_out", "client_replacement"} {
		t.Run(transition, func(t *testing.T) {
			b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
			chat := types.NewJID("222", types.DefaultUserServer)
			key := phoneRemovalKey{"delete_chat", chat.String(), ""}
			b.rememberOwnRemoval(key, time.Now(), false)
			if transition == "logged_out" {
				b.handleEvent(&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}, nil)
			} else {
				b.installClient(newTestClient(nil), true, make(chan bool, 1))
			}
			b.recordPhoneRemoval(key.kind, chat, key.id, false)
			if b.metrics.phoneDeleteChat.Load() != 1 {
				t.Fatal("previous session swallowed a phone removal")
			}
		})
	}
}

func TestOwnRemovalAcceptedRetrySupersedesUncertain(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprint(early), func(t *testing.T) {
			log := &recordingLogger{}
			b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
			chat := types.NewJID("222", types.DefaultUserServer)
			b.Connected = func() bool { return true }
			patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
			b.SendAppState = func(context.Context, appstate.PatchInfo) error { return context.DeadlineExceeded }
			_ = b.sendRemovalAppState(context.Background(), patch)
			b.SendAppState = func(context.Context, appstate.PatchInfo) error {
				if early {
					b.recordPhoneRemoval("delete_chat", chat, "", false)
				}
				return nil
			}
			if err := b.sendRemovalAppState(context.Background(), patch); err != nil {
				t.Fatal(err)
			}
			if !early {
				b.recordPhoneRemoval("delete_chat", chat, "", false)
			}
			if b.metrics.phoneDeleteChat.Load() != 0 || strings.Contains(log.String(), "[INFO]") {
				t.Fatal("own retry echo counted", log.String())
			}
			b.recordPhoneRemoval("delete_chat", chat, "", false)
			if b.metrics.phoneDeleteChat.Load() != 1 {
				t.Fatal("superseded uncertain key hid real removal")
			}
		})
	}
}

func TestOwnRemovalMixedOutcomesAndReplayCounts(t *testing.T) {
	for _, second := range []string{"uncertain", "rejected", "replay"} {
		t.Run(second, func(t *testing.T) {
			b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
			chat := types.NewJID("222", types.DefaultUserServer)
			b.Connected = func() bool { return true }
			b.SendAppState = func(context.Context, appstate.PatchInfo) error { return nil }
			patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
			_ = b.sendRemovalAppState(context.Background(), patch)
			b.SendAppState = func(context.Context, appstate.PatchInfo) error {
				if second == "uncertain" {
					return context.DeadlineExceeded
				}
				if second == "rejected" {
					return whatsmeow.ErrAppStateUpdate
				}
				return nil
			}
			_ = b.sendRemovalAppState(context.Background(), patch)
			if second == "replay" {
				b.recordPhoneRemoval("delete_chat", chat, "", true)
			}
			b.recordPhoneRemoval("delete_chat", chat, "", false)
			want := int64(0)
			if second == "replay" {
				want = 1
			} // a full snapshot reconciles the whole key
			if second == "uncertain" {
				want = 1
				b.recordPhoneRemoval("delete_chat", chat, "", false)
			}
			if b.metrics.phoneDeleteChat.Load() != want {
				t.Fatal("wrong mixed echo count", b.metrics.phoneDeleteChat.Load())
			}
			b.recordPhoneRemoval("delete_chat", chat, "", false)
			if b.metrics.phoneDeleteChat.Load() != want+1 {
				t.Fatal("consumed key suppressed another event")
			}
		})
	}
}

func TestOwnRemovalFullSyncReconcilesPendingEchoes(t *testing.T) {
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), &recordingLogger{})
	chat := types.NewJID("222", types.DefaultUserServer)
	b.Connected = func() bool { return true }
	b.SendAppState = func(context.Context, appstate.PatchInfo) error {
		return fmt.Errorf("failed to fetch app state after sending update: test confirmation failure")
	}
	patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
	for range 2 {
		_ = b.sendRemovalAppState(context.Background(), patch)
	}
	b.recordPhoneRemoval("delete_chat", chat, "", true)
	b.recordPhoneRemoval("delete_chat", chat, "", false)
	if b.metrics.phoneDeleteChat.Load() != 1 {
		t.Fatal("snapshot left stale expectations")
	}
}

func TestOwnRemovalDeadlinesAreIndependentAndBounded(t *testing.T) {
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
	key := phoneRemovalKey{"delete_chat", "222@s.whatsapp.net", ""}
	now := time.Now()
	b.rememberOwnRemoval(key, now, false)
	b.rememberOwnRemoval(key, now.Add(23*time.Hour), false)
	probe := now.Add(25 * time.Hour)
	if !b.removalEcho(key, probe, false) || b.removalEcho(key, probe, false) {
		t.Fatal("later send renewed an old deadline")
	}
	for i := range ownRemovalEchoCap + 2 {
		b.rememberOwnRemoval(key, probe.Add(time.Duration(i)*time.Nanosecond), false)
	}
	entry := b.ownRemovals[key]
	if len(entry.expected) != ownRemovalEchoCap || !entry.expected[0].Equal(probe.Add(2*time.Nanosecond+ownRemovalTTL)) {
		t.Fatal("expectations not capped in order", entry.expected)
	}
	for range ownRemovalEchoCap {
		if !b.removalEcho(key, probe.Add(time.Second), false) {
			t.Fatal("live echo not suppressed")
		}
	}
	if b.removalEcho(key, probe.Add(time.Second), false) {
		t.Fatal("extra expectation retained")
	}
}

func TestAppStateDisconnectedBeforeSendIsDefinite(t *testing.T) {
	for _, endpoint := range []string{"archive_chat", "label_chat", "delete_chat", "delete_for_me"} {
		t.Run(endpoint, func(t *testing.T) {
			b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
			b.Connected = func() bool { return false }
			b.SendAppState = func(context.Context, appstate.PatchInfo) error { t.Fatal("disconnected SDK send"); return nil }
			patch := appstate.PatchInfo{}
			send := b.sendAppState
			if endpoint == "delete_chat" || endpoint == "delete_for_me" {
				index := []string{appstate.IndexDeleteChat, "222@s.whatsapp.net", "0"}
				if endpoint == "delete_for_me" {
					index = []string{appstate.IndexDeleteMessageForMe, "222@s.whatsapp.net", "MSG", "0", "0"}
				}
				patch.Mutations = []appstate.MutationInfo{{Index: index}}
				send = b.sendRemovalAppState
			}
			err := send(context.Background(), patch)
			rec := httptest.NewRecorder()
			writeAppStateResult(rec, err, map[string]any{}, endpoint)
			if rec.Code != 503 || !strings.Contains(rec.Body.String(), "was not applied; safe to retry") || strings.Contains(rec.Body.String(), "unknown") {
				t.Fatal(rec.Code, rec.Body.String())
			}
			if len(b.ownRemovals) != 0 {
				t.Fatal("not-sent key retained")
			}
		})
	}
}

func TestPhoneRemovalsObserveOnly(t *testing.T) {
	for _, kind := range []string{"delete_for_me", "delete_chat", "clear_chat"} {
		t.Run(kind, func(t *testing.T) {
			ms := newTestMessageStore(t)
			log := &recordingLogger{}
			chat := types.NewJID("222", types.DefaultUserServer)
			lid := types.NewJID("111", types.HiddenUserServer)
			b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: chat}}), ms, log)
			if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES (?)`, chat.String()); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,content) VALUES ('PRIVATEID',?,'private text')`, chat.String()); err != nil {
				t.Fatal(err)
			}
			for _, replay := range []bool{false, true} {
				switch kind {
				case "delete_for_me":
					b.handleEvent(&events.DeleteForMe{ChatJID: lid, MessageID: "PRIVATEID", FromFullSync: replay}, nil)
				case "delete_chat":
					b.handleEvent(&events.DeleteChat{JID: lid, FromFullSync: replay}, nil)
				case "clear_chat":
					b.handleEvent(&events.ClearChat{JID: lid, FromFullSync: replay}, nil)
				}
			}
			text := log.String()
			wantInfo := 1
			if kind == "delete_for_me" {
				wantInfo = 0
			}
			if strings.Count(text, "[INFO]") != wantInfo || !strings.Contains(text, "kind="+kind+" chat="+chat.String()) || strings.Contains(text, "private text") {
				t.Fatal(text)
			}
			for _, line := range strings.Split(text, "\n") {
				if strings.Contains(line, "[INFO]") && strings.Contains(line, "PRIVATEID") {
					t.Fatal(line)
				}
			}
			var content string
			var deleted any
			if err := ms.db.QueryRow(`SELECT content,deleted_at FROM messages WHERE id='PRIVATEID'`).Scan(&content, &deleted); err != nil || content != "private text" || deleted != nil {
				t.Fatalf("archive changed: %q %v %v", content, deleted, err)
			}
			metrics := b.renderMetrics()
			for _, label := range []string{"delete_for_me", "delete_chat", "clear_chat"} {
				want := 0
				if label == kind {
					want = 1
				}
				if !strings.Contains(metrics, fmt.Sprintf(`whatsapp_bridge_phone_removals_total{kind="%s"} %d`, label, want)) {
					t.Fatal(metrics)
				}
			}
		})
	}
}

func TestPhoneRemovalOwnPatchEcho(t *testing.T) {
	for _, kind := range []string{"delete_chat", "delete_for_me"} {
		t.Run(kind, func(t *testing.T) {
			log := &recordingLogger{}
			b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
			chat := types.NewJID("222", types.DefaultUserServer)
			id := ""
			index := []string{appstate.IndexDeleteChat, chat.String(), "0"}
			if kind == "delete_for_me" {
				id = "ECHO"
				index = []string{appstate.IndexDeleteMessageForMe, chat.String(), id, "0", "0"}
			}
			b.Connected = func() bool { return true }
			b.SendAppState = func(context.Context, appstate.PatchInfo) error {
				b.recordPhoneRemoval(kind, chat, id, false) // even before SendAppState returns
				return nil
			}
			if err := b.sendRemovalAppState(context.Background(), appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: index}}}); err != nil {
				t.Fatal(err)
			}
			if log.String() != "" || b.metrics.phoneDeleteChat.Load()+b.metrics.phoneDeleteForMe.Load() != 0 {
				t.Fatal(log.String())
			}
			b.recordPhoneRemoval(kind, chat, id, false)
			wantInfo := 1
			if kind == "delete_for_me" {
				wantInfo = 0
			}
			if strings.Count(log.String(), "[INFO]") != wantInfo || b.metrics.phoneDeleteChat.Load()+b.metrics.phoneDeleteForMe.Load() != 1 {
				t.Fatal(log.String())
			}
		})
	}
}

func TestPhoneRemovalRefusedPatchDoesNotSuppress(t *testing.T) {
	log := &recordingLogger{}
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
	chat := types.NewJID("222", types.DefaultUserServer)
	b.Connected = func() bool { return true }
	b.SendAppState = func(context.Context, appstate.PatchInfo) error {
		b.recordPhoneRemoval("delete_chat", chat, "", false)
		return fmt.Errorf("%w: refused", whatsmeow.ErrAppStateUpdate)
	}
	patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
	if b.sendRemovalAppState(context.Background(), patch) == nil {
		t.Fatal("expected refusal")
	}
	if b.metrics.phoneDeleteChat.Load() != 1 || strings.Count(log.String(), "[INFO]") != 1 {
		t.Fatal("refused send suppressed a phone event", log.String())
	}
}

func TestPhoneRemovalUnknownOutcomeReconcilesObservation(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprint(early), func(t *testing.T) {
			log := &recordingLogger{}
			b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
			chat := types.NewJID("222", types.DefaultUserServer)
			b.Connected = func() bool { return true }
			b.SendAppState = func(context.Context, appstate.PatchInfo) error {
				if early {
					b.recordPhoneRemoval("delete_chat", chat, "", false)
				}
				return context.DeadlineExceeded
			}
			patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
			if err := b.sendRemovalAppState(context.Background(), patch); err != context.DeadlineExceeded {
				t.Fatal(err)
			}
			if !early {
				b.recordPhoneRemoval("delete_chat", chat, "", false)
			}
			want := int64(1) // both an in-flight and a later uncertain observation count
			if b.metrics.phoneDeleteChat.Load() != want || int64(strings.Count(log.String(), "[INFO]")) != want {
				t.Fatal("deferred observation lost or counted twice", log.String())
			}
			if strings.Count(log.String(), "origin=uncertain") != 1 || strings.Contains(log.String(), "[DEBUG]") {
				t.Fatal("uncertainty absent from the INFO line or logged twice", log.String())
			}
			b.recordPhoneRemoval("delete_chat", chat, "", false)
			if strings.Count(log.String(), "origin=phone") != 1 || b.metrics.phoneDeleteChat.Load() != 2 {
				t.Fatal("ordinary phone origin missing", log.String())
			}
			if early && b.removalEcho(phoneRemovalKey{"delete_chat", chat.String(), ""}, time.Now(), false) {
				t.Fatal("observed uncertain key retained")
			}
		})
	}
}

func TestAppStateDefiniteRejections(t *testing.T) {
	for _, err := range []error{whatsmeow.ErrAppStateUpdate, whatsmeow.ErrClientIsNil, appStateNotSentError{context.Canceled}, fmt.Errorf("no app state keys found, creating app state keys is not yet supported")} {
		if !appStateDefinitelyNotApplied(err) {
			t.Fatal("rejection not recognized", err)
		}
	}
	for _, err := range []error{nil, context.DeadlineExceeded, whatsmeow.ErrNotConnected, fmt.Errorf("failed to fetch app state after sending update: %w", whatsmeow.ErrNotConnected)} {
		if appStateDefinitelyNotApplied(err) {
			t.Fatal("possible application treated as rejection", err)
		}
	}
}

func TestPhoneRemovalEchoBoundAndExpiry(t *testing.T) {
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
	now := time.Now()
	for i := 0; i < ownRemovalCap+1; i++ {
		b.rememberOwnRemoval(phoneRemovalKey{"delete_chat", fmt.Sprint(i), ""}, now.Add(time.Duration(i)*time.Nanosecond), false)
	}
	if b.removalEcho(phoneRemovalKey{"delete_chat", "0", ""}, now.Add(time.Hour), false) {
		t.Fatal("oldest key was not evicted")
	}
	if len(b.ownRemovals) != ownRemovalCap {
		t.Fatal(len(b.ownRemovals))
	}
	if b.removalEcho(phoneRemovalKey{"delete_chat", "1", ""}, now.Add(ownRemovalTTL+time.Second), false) || len(b.ownRemovals) != 0 {
		t.Fatal("expired echo retained")
	}
}

func TestOwnRemovalEchoSurvivesDelayedFetch(t *testing.T) {
	for _, sendErr := range []error{nil, fmt.Errorf("failed to fetch app state after sending update: %w", context.DeadlineExceeded)} {
		b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
		chat := types.NewJID("222", types.DefaultUserServer)
		b.Connected = func() bool { return true }
		b.SendAppState = func(context.Context, appstate.PatchInfo) error { return sendErr }
		before := time.Now()
		patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
		_ = b.sendRemovalAppState(context.Background(), patch)
		key := phoneRemovalKey{"delete_chat", chat.String(), ""}
		if !b.removalEcho(key, before.Add(3*time.Hour), false) {
			t.Fatal("delayed own echo expired", sendErr)
		}
		if b.removalEcho(key, before.Add(4*time.Hour), false) {
			t.Fatal("echo was not consumed")
		}
	}
}

func TestOwnRemovalPreSendFailuresReleaseKeys(t *testing.T) {
	for _, sendErr := range []error{
		sqlstore.ErrInvalidLength,
		fmt.Errorf("invalid saved app state version 0 for name fake (hash 00)"),
		fmt.Errorf("failed to get latest app state key ID: fake"),
		fmt.Errorf("failed to get app state key details with key ID 00: fake"),
		fmt.Errorf("failed to marshal mutation index: fake"),
		fmt.Errorf("failed to marshal mutation: fake"),
		fmt.Errorf("failed to encrypt mutation: fake"),
		fmt.Errorf("failed to update state hash: fake"),
		fmt.Errorf("failed to marshal compiled patch: fake"),
	} {
		b := testBridge(t, newTestClient(nil), newTestMessageStore(t), &recordingLogger{})
		chat := types.NewJID("222", types.DefaultUserServer)
		b.Connected = func() bool { return true }
		b.SendAppState = func(context.Context, appstate.PatchInfo) error { return sendErr }
		patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
		_ = b.sendRemovalAppState(context.Background(), patch)
		b.recordPhoneRemoval("delete_chat", chat, "", false)
		if b.metrics.phoneDeleteChat.Load() != 1 {
			t.Fatal("pre-send error swallowed a phone event", sendErr)
		}
		if appStateDefinitelyNotApplied(fmt.Errorf("failed to fetch app state after sending update: %w", sendErr)) {
			t.Fatal("confirmation failure misclassified", sendErr)
		}
	}
}

func TestOwnRemovalUncertainOutcomeExpiresAfterOneHour(t *testing.T) {
	for _, probe := range []struct {
		after time.Duration
		want  bool
	}{{30 * time.Minute, true}, {2 * time.Hour, false}} {
		b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
		chat := types.NewJID("222", types.DefaultUserServer)
		before := time.Now()
		b.Connected = func() bool { return true }
		b.SendAppState = func(context.Context, appstate.PatchInfo) error { return context.DeadlineExceeded }
		_ = b.sendRemovalAppState(context.Background(), appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}})
		b.ownRemovalMu.Lock()
		b.pruneOwnRemovals(before.Add(probe.after))
		_, got := b.ownRemovals[phoneRemovalKey{"delete_chat", chat.String(), ""}]
		b.ownRemovalMu.Unlock()
		if got != probe.want {
			t.Fatal("wrong uncertain expiry", probe.after, got)
		}
	}
}

func TestOwnRemovalUncertainDeadlinesIndependentAndBounded(t *testing.T) {
	log := &recordingLogger{}
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
	key := phoneRemovalKey{"delete_chat", "222@s.whatsapp.net", ""}
	now := time.Now()
	oldDeadline := now.Add(10 * time.Minute)
	// An older unknown attempt has ten minutes left when a new one is sent.
	b.ownRemovals = map[phoneRemovalKey]ownRemovalEntry{key: {created: now.Add(-50 * time.Minute), uncertain: removalDeadlines{oldDeadline}}}
	b.rememberOwnRemoval(key, now, true)
	b.finishOwnRemoval(key, context.DeadlineExceeded)
	if entry := b.ownRemovals[key]; len(entry.uncertain) != 2 || !entry.uncertain[0].Equal(oldDeadline) {
		t.Fatal("new uncertainty renewed the old attempt", entry)
	}
	if !b.removalEcho(key, now.Add(20*time.Minute), false) || b.metrics.phoneDeleteChat.Load() != 1 {
		t.Fatal("unexpired uncertainty was not observed")
	}
	if b.removalEcho(key, now.Add(20*time.Minute), false) || len(b.ownRemovals) != 0 {
		t.Fatal("expired older attempt survived the new send")
	}
	for range ownRemovalEchoCap + 2 {
		b.rememberOwnRemoval(key, time.Now(), true)
		b.finishOwnRemoval(key, context.DeadlineExceeded)
	}
	if len(b.ownRemovals[key].uncertain) != ownRemovalEchoCap {
		t.Fatal("unknown attempts are not capped")
	}
	for range ownRemovalEchoCap {
		if !b.removalEcho(key, time.Now(), false) {
			t.Fatal("unknown attempt disappeared")
		}
	}
	if b.removalEcho(key, time.Now(), false) || b.metrics.phoneDeleteChat.Load() != 1+ownRemovalEchoCap {
		t.Fatal("unknown attempt cap retained extra observations")
	}
}

func TestOwnRemovalMixedExpiryEvictsOldestInsertion(t *testing.T) {
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), testLogger())
	now := time.Now()
	first := phoneRemovalKey{"delete_chat", "first", ""}
	b.rememberOwnRemoval(first, now, false) // accepted: expires later than uncertain keys
	for i := 1; i < ownRemovalCap; i++ {
		key := phoneRemovalKey{"delete_chat", fmt.Sprint(i), ""}
		b.rememberOwnRemoval(key, now.Add(time.Duration(i)*time.Nanosecond), true)
		b.finishOwnRemoval(key, context.DeadlineExceeded)
	}
	b.rememberOwnRemoval(phoneRemovalKey{"delete_chat", "newest", ""}, now.Add(time.Second), false)
	if b.removalEcho(first, now.Add(time.Minute), false) {
		t.Fatal("shorter expiries displaced newer keys instead of the oldest insertion")
	}
}

func TestPhoneRemovalReplayIsDebugOnly(t *testing.T) {
	global := installRecordingLogger(t)
	log := &recordingLogger{}
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
	lid := types.NewJID("111", types.HiddenUserServer)
	b.recordPhoneRemoval("delete_chat", lid, "", true)
	if global.String() != "" || strings.Contains(log.String(), "[INFO]") || !strings.Contains(log.String(), "[DEBUG]") {
		t.Fatal(global.String(), log.String())
	}
	b.recordPhoneRemoval("delete_chat", lid, "", false)
	if global.String() != "" || !strings.Contains(log.String(), "[INFO]") {
		t.Fatal("unmapped live lookup warned", global.String(), log.String())
	}
}

func TestOwnRemovalFullSyncReplayConsumesKey(t *testing.T) {
	for _, duringSend := range []bool{false, true} {
		b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{types.NewJID("111", types.HiddenUserServer): types.NewJID("222", types.DefaultUserServer)}}), newTestMessageStore(t), &recordingLogger{})
		chat := types.NewJID("222", types.DefaultUserServer)
		lid := types.NewJID("111", types.HiddenUserServer)
		b.Connected = func() bool { return true }
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			if duringSend {
				b.recordPhoneRemoval("delete_chat", lid, "", true)
			}
			return nil
		}
		_ = b.sendRemovalAppState(context.Background(), appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}})
		if !duringSend {
			b.recordPhoneRemoval("delete_chat", lid, "", true)
		}
		if b.metrics.phoneDeleteChat.Load() != 0 {
			t.Fatal("replay counted")
		}
		b.recordPhoneRemoval("delete_chat", lid, "", false)
		if duringSend {
			if b.metrics.phoneDeleteChat.Load() != 0 {
				t.Fatal("replay discarded the in-flight send reservation")
			}
			b.recordPhoneRemoval("delete_chat", lid, "", false)
		}
		if b.metrics.phoneDeleteChat.Load() != 1 {
			t.Fatal("replay left a key that swallowed the phone event", duringSend)
		}
	}
}

func TestOwnRemovalReplayDuringSendClearsOnlySettledEchoes(t *testing.T) {
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), &recordingLogger{})
	chat := types.NewJID("222", types.DefaultUserServer)
	b.Connected = func() bool { return true }
	b.SendAppState = func(context.Context, appstate.PatchInfo) error { return nil }
	patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}}
	for range 2 {
		if err := b.sendRemovalAppState(context.Background(), patch); err != nil {
			t.Fatal(err)
		}
	}
	b.SendAppState = func(context.Context, appstate.PatchInfo) error {
		b.recordPhoneRemoval("delete_chat", chat, "", true)
		return nil
	}
	if err := b.sendRemovalAppState(context.Background(), patch); err != nil {
		t.Fatal(err)
	}
	b.recordPhoneRemoval("delete_chat", chat, "", false)
	if b.metrics.phoneDeleteChat.Load() != 0 {
		t.Fatal("in-flight own echo counted")
	}
	b.recordPhoneRemoval("delete_chat", chat, "", false)
	if b.metrics.phoneDeleteChat.Load() != 1 {
		t.Fatal("settled expectations survived replay")
	}
}

func TestPhoneRemovalEmptyChatIgnored(t *testing.T) {
	log := &recordingLogger{}
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
	for _, event := range []any{&events.ClearChat{}, &events.DeleteChat{}, &events.DeleteForMe{}} {
		b.handleEvent(event, nil)
	}
	if log.String() != "" || b.metrics.phoneDeleteForMe.Load()+b.metrics.phoneDeleteChat.Load()+b.metrics.phoneClearChat.Load() != 0 {
		t.Fatal("empty chat produced an observation", log.String())
	}
}

func TestBulkPhoneDeleteForMeUsesDebugOnly(t *testing.T) {
	log := &recordingLogger{}
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
	chat := types.NewJID("222", types.DefaultUserServer)
	for i := range 300 {
		b.handleEvent(&events.DeleteForMe{ChatJID: chat, MessageID: fmt.Sprintf("DELETE-%d", i)}, nil)
	}
	if strings.Contains(log.String(), "[INFO]") || strings.Count(log.String(), "[DEBUG]") != 300 || b.metrics.phoneDeleteForMe.Load() != 300 {
		t.Fatal("bulk removal log/counter mismatch")
	}
	if !strings.Contains(log.String(), "message_id=DELETE-299") {
		t.Fatal("debug line missing message ID")
	}
}

func TestSuppressedPhoneDeleteForMeReplayKeepsDebugID(t *testing.T) {
	log := &recordingLogger{}
	b := testBridge(t, nil, newTestMessageStore(t), log)
	chat := types.NewJID("222", types.DefaultUserServer)
	b.rememberOwnRemoval(phoneRemovalKey{"delete_for_me", chat.String(), "MARK"}, time.Now(), false)
	b.recordPhoneRemoval("delete_for_me", chat, "MARK", true)
	if !strings.Contains(log.String(), "message_id=MARK") || strings.Contains(log.String(), "[INFO]") {
		t.Fatal(log.String())
	}
}

type removalAliasFailure struct {
	mockLIDStore
	failure error
	calls   int
}

func (m *removalAliasFailure) GetLIDForPN(ctx context.Context, j types.JID) (types.JID, error) {
	m.calls++
	if m.failure != nil {
		return types.EmptyJID, m.failure
	}
	return m.mockLIDStore.GetLIDForPN(ctx, j)
}
func (m *removalAliasFailure) GetPNForLID(ctx context.Context, j types.JID) (types.JID, error) {
	m.calls++
	if m.failure != nil {
		return types.EmptyJID, m.failure
	}
	return m.mockLIDStore.GetPNForLID(ctx, j)
}

func TestOwnRemovalAliasFailureRefusesBeforeSend(t *testing.T) {
	lids := &removalAliasFailure{failure: fmt.Errorf("session store busy")}
	log := &recordingLogger{}
	b := testBridge(t, newTestClient(lids), newTestMessageStore(t), log)
	sent := 0
	b.Connected = func() bool { return true }
	b.SendAppState = func(context.Context, appstate.PatchInfo) error { sent++; return nil }
	patch := appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, "222@s.whatsapp.net", "0"}}}}
	err := b.sendRemovalAppState(context.Background(), patch)
	if err == nil || !appStateDefinitelyNotApplied(err) || sent != 0 || len(b.ownRemovals) != 0 || !strings.Contains(log.String(), "alias lookup failed") {
		t.Fatal(sent, err, log.String())
	}
	rec := httptest.NewRecorder()
	writeAppStateResult(rec, err, nil, "Chat delete")
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "nothing sent") {
		t.Fatal(rec.Code, rec.Body.String())
	}
	// Once the local read works, the LID echo of the accepted retry is captured.
	pn, lid := types.NewJID("222", types.DefaultUserServer), types.NewJID("111", types.HiddenUserServer)
	lids.failure = nil
	lids.lidByPN = map[types.JID]types.JID{pn: lid}
	lids.pnByLID = map[types.JID]types.JID{lid: pn}
	if err := b.sendRemovalAppState(context.Background(), patch); err != nil {
		t.Fatal(err)
	}
	b.handleEvent(&events.DeleteChat{JID: lid, Timestamp: time.Now()}, nil)
	if sent != 1 || b.metrics.phoneDeleteChat.Load() != 0 || len(b.ownRemovals) != 0 {
		t.Fatal(sent, b.metrics.phoneDeleteChat.Load(), b.ownRemovals)
	}
	var pending int
	if err := b.Store.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&pending); err != nil || pending != 0 {
		t.Fatal(pending, err)
	}
}

func TestOwnRemovalAliasesResolvedOncePerChat(t *testing.T) {
	pn, lid := types.NewJID("222", types.DefaultUserServer), types.NewJID("111", types.HiddenUserServer)
	lids := &removalAliasFailure{mockLIDStore: mockLIDStore{lidByPN: map[types.JID]types.JID{pn: lid}, pnByLID: map[types.JID]types.JID{lid: pn}}}
	b := testBridge(t, newTestClient(lids), newTestMessageStore(t), testLogger())
	b.Connected = func() bool { return true }
	b.SendAppState = func(context.Context, appstate.PatchInfo) error { return nil }
	patch := appstate.PatchInfo{}
	for i := range 100 {
		patch.Mutations = append(patch.Mutations, appstate.MutationInfo{Index: []string{appstate.IndexDeleteMessageForMe, pn.String(), fmt.Sprint(i)}})
	}
	if err := b.sendRemovalAppState(context.Background(), patch); err != nil {
		t.Fatal(err)
	}
	if lids.calls != 2 {
		t.Fatal("expected one alias expansion for the chat", lids.calls)
	}
	for i := range 100 {
		b.recordPhoneRemoval("delete_for_me", lid, fmt.Sprint(i), false, phoneRemovalObservation{at: time.Now()})
	}
	if b.metrics.phoneDeleteForMe.Load() != 0 || len(b.ownRemovals) != 0 {
		t.Fatal(b.metrics.phoneDeleteForMe.Load(), len(b.ownRemovals))
	}
}

func TestPhoneRemovalChatReplayOmitsMessageID(t *testing.T) {
	for _, kind := range []string{"delete_chat", "clear_chat"} {
		log := &recordingLogger{}
		b := testBridge(t, nil, newTestMessageStore(t), log)
		b.recordPhoneRemoval(kind, types.NewJID("222", types.DefaultUserServer), "", true)
		if strings.Contains(log.String(), "message_id=") || !strings.Contains(log.String(), "Phone removal replay:") {
			t.Fatal(log.String())
		}
	}
}
