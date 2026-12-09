package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const (
	starTestChat  = "5511999999999@s.whatsapp.net"
	starTestOther = "5511888888888@s.whatsapp.net"
	starTestLID   = "100000000000001@lid"
	starTestGroup = "120363000000000001@g.us"
)

func TestStarredMessagesSchemaAndMonotonic(t *testing.T) {
	store := newTestMessageStore(t)
	if err := ensureMessageStoreSchema(store.db); err != nil {
		t.Fatalf("ensureMessageStoreSchema: %v", err)
	}
	if err := ensureMessageStoreSchema(store.db); err != nil {
		t.Fatalf("ensureMessageStoreSchema second run: %v", err)
	}

	var idxCount int
	if err := store.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_starred_messages_starred'`,
	).Scan(&idxCount); err != nil || idxCount != 1 {
		t.Fatalf("expected idx_starred_messages_starred, count=%d err=%v", idxCount, err)
	}

	// Stars for messages not yet in messages table are preserved.
	if err := store.SetMessageStarred(starTestChat, "M-FUTURE", true, 1000); err != nil {
		t.Fatal(err)
	}
	starred, updatedAt, found, err := store.GetMessageStarred(starTestChat, "M-FUTURE")
	if err != nil || !found || !starred || updatedAt != 1000 {
		t.Fatalf("got starred=%v updatedAt=%d found=%v err=%v", starred, updatedAt, found, err)
	}

	// Newer unstar preserves starred=0 tombstone.
	if err := store.SetMessageStarred(starTestChat, "M-FUTURE", false, 2000); err != nil {
		t.Fatal(err)
	}
	starred, updatedAt, found, err = store.GetMessageStarred(starTestChat, "M-FUTURE")
	if err != nil || !found || starred || updatedAt != 2000 {
		t.Fatalf("after unstar: starred=%v updatedAt=%d found=%v err=%v", starred, updatedAt, found, err)
	}

	// Older and equal-timestamp stars cannot resurrect an explicit unstar.
	for _, ts := range []int64{0, 1500, 2000} {
		if err := store.SetMessageStarred(starTestChat, "M-FUTURE", true, ts); err != nil {
			t.Fatal(err)
		}
		starred, updatedAt, found, err = store.GetMessageStarred(starTestChat, "M-FUTURE")
		if err != nil || !found || starred || updatedAt != 2000 {
			t.Fatalf("stale/tied star at %d resurrected unstar: starred=%v updatedAt=%d", ts, starred, updatedAt)
		}
	}

	// Newer star re-stars the message.
	if err := store.SetMessageStarred(starTestChat, "M-FUTURE", true, 3000); err != nil {
		t.Fatal(err)
	}
	starred, updatedAt, found, err = store.GetMessageStarred(starTestChat, "M-FUTURE")
	if err != nil || !found || !starred || updatedAt != 3000 {
		t.Fatalf("re-star failed: starred=%v updatedAt=%d found=%v err=%v", starred, updatedAt, found, err)
	}

	// Zero-timestamp unstar cannot clobber a newer positive timestamp.
	if err := store.SetMessageStarred(starTestChat, "M-FUTURE", false, 0); err != nil {
		t.Fatal(err)
	}
	starred, updatedAt, _, _ = store.GetMessageStarred(starTestChat, "M-FUTURE")
	if !starred || updatedAt != 3000 {
		t.Fatalf("zero timestamp clobbered star: starred=%v updatedAt=%d", starred, updatedAt)
	}

	// Zero timestamp on a new row is overwritten by a real timestamp, and
	// equal zero timestamps prefer unstar.
	if err := store.SetMessageStarred(starTestChat, "M-ZERO", true, -5); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMessageStarred(starTestChat, "M-ZERO", false, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMessageStarred(starTestChat, "M-ZERO", true, 0); err != nil {
		t.Fatal(err)
	}
	starred, updatedAt, found, err = store.GetMessageStarred(starTestChat, "M-ZERO")
	if err != nil || !found || starred || updatedAt != 0 {
		t.Fatalf("zero tie failed: starred=%v updatedAt=%d found=%v err=%v", starred, updatedAt, found, err)
	}
	if err := store.SetMessageStarred(starTestChat, "M-ZERO", true, 100); err != nil {
		t.Fatal(err)
	}
	starred, updatedAt, _, _ = store.GetMessageStarred(starTestChat, "M-ZERO")
	if !starred || updatedAt != 100 {
		t.Fatalf("positive timestamp failed to overwrite zero: starred=%v updatedAt=%d", starred, updatedAt)
	}

	// Same message_id in another chat is independent.
	if err := store.SetMessageStarred(starTestOther, "M-FUTURE", false, 5000); err != nil {
		t.Fatal(err)
	}
	starred, _, _, _ = store.GetMessageStarred(starTestChat, "M-FUTURE")
	otherStarred, _, _, _ := store.GetMessageStarred(starTestOther, "M-FUTURE")
	if !starred || otherStarred {
		t.Fatalf("chats leaked star state: chat=%v other=%v", starred, otherStarred)
	}
}

func TestHandleStarEvent(t *testing.T) {
	store := newTestMessageStore(t)
	lidJID, _ := types.ParseJID(starTestLID)
	pnJID, _ := types.ParseJID(starTestChat)
	groupJID, _ := types.ParseJID(starTestGroup)
	unmappedLID, _ := types.ParseJID("100000000000002@lid")

	client := newTestClient(&mockLIDStore{
		pnByLID: map[types.JID]types.JID{lidJID: pnJID},
		lidByPN: map[types.JID]types.JID{pnJID: lidJID},
	})
	b := testBridge(t, client, store, testLogger())

	// Malformed / nil events are ignored cleanly.
	b.handleEvent(&events.Star{ChatJID: pnJID, MessageID: "M-NIL-ACT"}, nil)
	b.handleEvent(&events.Star{ChatJID: pnJID, MessageID: "M-NIL-BOOL", Action: &waSyncAction.StarAction{}}, nil)
	b.handleEvent(&events.Star{ChatJID: types.EmptyJID, MessageID: "M-NO-CHAT", Action: &waSyncAction.StarAction{Starred: proto.Bool(true)}}, nil)
	b.handleEvent(&events.Star{ChatJID: pnJID, MessageID: "   ", Action: &waSyncAction.StarAction{Starred: proto.Bool(true)}}, nil)

	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM starred_messages`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected 0 rows for invalid events, got %d err=%v", count, err)
	}

	// LID chat resolves to canonical phone JID; newer unstar beats older full-sync star.
	t1 := time.UnixMilli(1700000001000).UTC()
	t2 := time.UnixMilli(1700000002000).UTC()
	b.handleEvent(&events.Star{
		ChatJID:   lidJID,
		MessageID: "M1",
		Timestamp: t2,
		Action:    &waSyncAction.StarAction{Starred: proto.Bool(false)},
	}, nil)
	b.handleEvent(&events.Star{
		ChatJID:      pnJID,
		MessageID:    "M1",
		Timestamp:    t1,
		Action:       &waSyncAction.StarAction{Starred: proto.Bool(true)},
		FromFullSync: true,
	}, nil)

	starred, updatedAt, found, err := store.GetMessageStarred(starTestChat, "M1")
	if err != nil || !found || starred || updatedAt != t2.UnixMilli() {
		t.Fatalf("expected canonical unstar at %d, got starred=%v updatedAt=%d found=%v err=%v", t2.UnixMilli(), starred, updatedAt, found, err)
	}

	// Group star and unmapped LID star persist under their own JIDs.
	b.handleEvent(&events.Star{
		ChatJID:   groupJID,
		MessageID: "G1",
		Timestamp: t1,
		Action:    &waSyncAction.StarAction{Starred: proto.Bool(true)},
	}, nil)
	b.handleEvent(&events.Star{
		ChatJID:   unmappedLID,
		MessageID: "L1",
		Timestamp: t1,
		Action:    &waSyncAction.StarAction{Starred: proto.Bool(true)},
	}, nil)
	if s, _, ok, _ := store.GetMessageStarred(starTestGroup, "G1"); !ok || !s {
		t.Fatalf("group star missing: ok=%v starred=%v", ok, s)
	}
	if s, _, ok, _ := store.GetMessageStarred(unmappedLID.String(), "L1"); !ok || !s {
		t.Fatalf("unmapped LID star missing: ok=%v starred=%v", ok, s)
	}
}

func TestStarredMessagesStartupBackfillUpgrade(t *testing.T) {
	ms := newTestMessageStore(t)
	if err := ensureMessageStoreSchema(ms.db); err != nil {
		t.Fatal(err)
	}
	// Simulate a store that already ran chat-state full sync before starred-message support.
	for _, name := range chatStateCollections() {
		if _, err := ms.db.Exec(`INSERT INTO schema_migrations(name) VALUES (?)`, chatStateSyncMarker(name)); err != nil {
			t.Fatal(err)
		}
	}

	type syncCall struct {
		name     appstate.WAPatchName
		fullSync bool
	}
	var mu sync.Mutex
	var calls []syncCall
	pnJID, _ := types.ParseJID(starTestChat)
	client := newTestClientWithSelf(&mockLIDStore{}, pnJID)
	b := testBridge(t, client, ms, testLogger())
	b.Connected = func() bool { return true }
	failHigh := true
	b.ChatStateResync = func(_ context.Context, name appstate.WAPatchName, fullSync bool) error {
		mu.Lock()
		calls = append(calls, syncCall{name: name, fullSync: fullSync})
		shouldFail := name == appstate.WAPatchRegularHigh && failHigh
		if shouldFail {
			failHigh = false
		}
		mu.Unlock()
		if shouldFail {
			return errors.New("transient regular_high failure")
		}
		if name == appstate.WAPatchRegularHigh && fullSync {
			// Simulate synchronous event dispatch during FetchAppState.
			b.handleClientEvent(client, &events.Star{
				ChatJID:      pnJID,
				MessageID:    "M-BACKFILL",
				Timestamp:    time.UnixMilli(1700000010000).UTC(),
				Action:       &waSyncAction.StarAction{Starred: proto.Bool(true)},
				FromFullSync: true,
			}, nil)
		}
		return nil
	}

	// First Connected: regular_low is incremental, regular_high attempts fullSync=true and fails.
	b.handleEvent(&events.Connected{}, nil)
	b.chatStateSyncWait.Wait()
	if applied, err := migrationApplied(ms.db, starredMessagesSyncMarker); err != nil || applied {
		t.Fatalf("marker should not be recorded after failed regular_high sync: applied=%v err=%v", applied, err)
	}

	// Second Connected on the same client retries regular_high with fullSync=true and succeeds.
	b.handleEvent(&events.Connected{}, nil)
	b.chatStateSyncWait.Wait()

	mu.Lock()
	gotFirst := append([]syncCall(nil), calls...)
	calls = nil
	mu.Unlock()
	wantFirst := []syncCall{
		{name: appstate.WAPatchRegularLow, fullSync: false},
		{name: appstate.WAPatchRegularHigh, fullSync: true},
		{name: appstate.WAPatchRegularHigh, fullSync: true},
	}
	if !slices.Equal(gotFirst, wantFirst) {
		t.Fatalf("upgrade sync calls=%+v, want %+v", gotFirst, wantFirst)
	}
	if applied, err := migrationApplied(ms.db, starredMessagesSyncMarker); err != nil || !applied {
		t.Fatalf("starred sync marker not recorded: applied=%v err=%v", applied, err)
	}
	if starred, _, found, err := ms.GetMessageStarred(starTestChat, "M-BACKFILL"); err != nil || !found || !starred {
		t.Fatalf("backfilled star missing: starred=%v found=%v err=%v", starred, found, err)
	}

	// Subsequent restart (new bridge on the same DB) stays incremental for both collections.
	b2 := testBridge(t, newTestClientWithSelf(&mockLIDStore{}, pnJID), ms, testLogger())
	b2.Connected = func() bool { return true }
	b2.ChatStateResync = func(_ context.Context, name appstate.WAPatchName, fullSync bool) error {
		mu.Lock()
		calls = append(calls, syncCall{name: name, fullSync: fullSync})
		mu.Unlock()
		return nil
	}
	b2.handleEvent(&events.Connected{}, nil)
	b2.chatStateSyncWait.Wait()
	mu.Lock()
	gotRestart := append([]syncCall(nil), calls...)
	mu.Unlock()
	wantRestart := []syncCall{
		{name: appstate.WAPatchRegularLow, fullSync: false},
		{name: appstate.WAPatchRegularHigh, fullSync: false},
	}
	if !slices.Equal(gotRestart, wantRestart) {
		t.Fatalf("restart sync calls=%+v, want %+v", gotRestart, wantRestart)
	}
}

func TestStarredMessagesLIDMigration(t *testing.T) {
	ms := newTestMessageStore(t)
	waPath := filepath.Join(t.TempDir(), "whatsapp.db")
	waDB, err := sql.Open("sqlite", waPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waDB.Exec(`
		CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT NOT NULL);
		INSERT INTO whatsmeow_lid_map VALUES ('100000000000001', '5511999999999');
		INSERT INTO whatsmeow_lid_map VALUES ('100000000000002', '5511888888888');
		INSERT INTO whatsmeow_lid_map VALUES ('100000000000003', '5511988887777');
		INSERT INTO whatsmeow_lid_map VALUES ('100000000000004', '5511999999999');
	`); err != nil {
		t.Fatal(err)
	}
	_ = waDB.Close()

	// Active migration chat (100000000000001@lid -> 5511999999999@s.whatsapp.net),
	// already-migrated phone chat (5511888888888@s.whatsapp.net),
	// Brazilian 9th-digit alternate chat (551188887777@s.whatsapp.net),
	// and guarded LID chat (100000000000004@lid reassigned onto 5511999999999).
	for _, stmt := range []string{
		`INSERT INTO lid_chat_migrations VALUES ('100000000000001@lid', '5511999999999@s.whatsapp.net', '2026-03-01 10:00:00+00:00')`,
		`INSERT INTO chats(jid, name) VALUES ('100000000000001@lid', 'Alice')`,
		`INSERT INTO chats(jid, name) VALUES ('5511999999999@s.whatsapp.net', 'Alice')`,
		`INSERT INTO chats(jid, name) VALUES ('5511888888888@s.whatsapp.net', 'Bob')`,
		`INSERT INTO chats(jid, name) VALUES ('551188887777@s.whatsapp.net', 'Carol')`,
		`INSERT INTO chats(jid, name) VALUES ('100000000000004@lid', 'Guarded')`,
		// M-ONLY-LID: moves cleanly to phone JID.
		`INSERT INTO starred_messages VALUES ('100000000000001@lid', 'M-ONLY-LID', 1, 100)`,
		// M-LID-NEWER: LID unstar (200) beats older phone star (100).
		`INSERT INTO starred_messages VALUES ('5511999999999@s.whatsapp.net', 'M-LID-NEWER', 1, 100)`,
		`INSERT INTO starred_messages VALUES ('100000000000001@lid', 'M-LID-NEWER', 0, 200)`,
		// M-PN-NEWER: phone unstar (300) beats older LID star (100).
		`INSERT INTO starred_messages VALUES ('5511999999999@s.whatsapp.net', 'M-PN-NEWER', 0, 300)`,
		`INSERT INTO starred_messages VALUES ('100000000000001@lid', 'M-PN-NEWER', 1, 100)`,
		// M-TIE: equal timestamp prefers unstar (0).
		`INSERT INTO starred_messages VALUES ('5511999999999@s.whatsapp.net', 'M-TIE', 1, 250)`,
		`INSERT INTO starred_messages VALUES ('100000000000001@lid', 'M-TIE', 0, 250)`,
		// Straggler star on already-migrated Bob chat.
		`INSERT INTO starred_messages VALUES ('100000000000002@lid', 'M-BOB', 1, 400)`,
		// Straggler star resolving to Brazilian 9th-digit alternate chat.
		`INSERT INTO starred_messages VALUES ('100000000000003@lid', 'M-BR', 1, 500)`,
		// Guarded LID star must remain untouched.
		`INSERT INTO starred_messages VALUES ('100000000000004@lid', 'M-GUARDED', 1, 600)`,
	} {
		if _, err := ms.db.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(waPath, testLogger()); err != nil {
		t.Fatal(err)
	}
	// Idempotent second run.
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(waPath, testLogger()); err != nil {
		t.Fatal(err)
	}

	check := func(chat, id string, wantFound, wantStarred bool, wantTS int64) {
		t.Helper()
		gotStarred, gotTS, gotFound, err := ms.GetMessageStarred(chat, id)
		if err != nil {
			t.Fatalf("%s/%s: %v", chat, id, err)
		}
		if gotFound != wantFound || (wantFound && (gotStarred != wantStarred || gotTS != wantTS)) {
			t.Errorf("%s/%s: got found=%v starred=%v ts=%d; want found=%v starred=%v ts=%d",
				chat, id, gotFound, gotStarred, gotTS, wantFound, wantStarred, wantTS)
		}
	}

	check(starTestChat, "M-ONLY-LID", true, true, 100)
	check(starTestLID, "M-ONLY-LID", false, false, 0)
	check(starTestChat, "M-LID-NEWER", true, false, 200)
	check(starTestChat, "M-PN-NEWER", true, false, 300)
	check(starTestChat, "M-TIE", true, false, 250)
	check(starTestOther, "M-BOB", true, true, 400)
	check("100000000000002@lid", "M-BOB", false, false, 0)
	check("551188887777@s.whatsapp.net", "M-BR", true, true, 500)
	check("100000000000003@lid", "M-BR", false, false, 0)
	check("100000000000004@lid", "M-GUARDED", true, true, 600)
	check(starTestChat, "M-GUARDED", false, false, 0)
}

func TestHandleStarMessageDMAndGroup(t *testing.T) {
	lidJID, _ := types.ParseJID(starTestLID)
	pnJID, _ := types.ParseJID(starTestChat)
	groupJID, _ := types.ParseJID(starTestGroup)
	fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("DM own and peer messages with PN to LID rewrite", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			fromMe  bool
			starred bool
		}{
			{"own star", true, true},
			{"peer unstar", false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := newTestMessageStore(t)
				seedChats(t, store, starTestChat)
				if err := store.StoreMessage(storedMessage{
					ID:        "M1",
					ChatJID:   starTestChat,
					Sender:    starTestChat,
					Content:   "hello",
					Timestamp: fixedNow,
					IsFromMe:  tc.fromMe,
				}); err != nil {
					t.Fatal(err)
				}
				var gotPatch appstate.PatchInfo
				deps := starDeps{
					archiveDeps: archiveDeps{
						store:     store,
						policy:    chatPolicy{},
						connected: func() bool { return true },
						resolve: func(_ context.Context, raw string) (types.JID, error) {
							if raw == starTestChat {
								return lidJID, nil
							}
							return types.ParseJID(raw)
						},
						twin: func(_ context.Context, jid types.JID) (types.JID, error) {
							if jid == lidJID {
								return pnJID, nil
							}
							return types.EmptyJID, nil
						},
						send: func(ctx context.Context, patch appstate.PatchInfo) error {
							if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > archiveDeadline {
								t.Errorf("send deadline missing or too long")
							}
							gotPatch = patch
							return nil
						},
					},
					canonical: func(_ context.Context, jid types.JID) types.JID {
						if jid == lidJID {
							return pnJID
						}
						return jid
					},
					now: func() time.Time { return fixedNow },
					log: testLogger(),
				}
				flag := "false"
				if tc.starred {
					flag = "true"
				}
				rec := httptest.NewRecorder()
				handleStarMessage(deps)(rec, httptest.NewRequest(
					http.MethodPost,
					"/api/star",
					strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M1","starred":`+flag+`}`),
				))
				if rec.Code != 200 {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				var resp map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if resp["success"] != true || resp["sent"] != true || resp["confirmed"] != false || resp["starred"] != tc.starred {
					t.Fatalf("unexpected response: %+v", resp)
				}
				wantFromMe := "0"
				if tc.fromMe {
					wantFromMe = "1"
				}
				if gotPatch.Type != appstate.WAPatchRegularHigh || len(gotPatch.Mutations) != 1 {
					t.Fatalf("unexpected patch: %+v", gotPatch)
				}
				m := gotPatch.Mutations[0]
				wantIndex := []string{appstate.IndexStar, starTestLID, "M1", wantFromMe, "0"}
				if !slices.Equal(m.Index, wantIndex) {
					t.Fatalf("index=%v, want %v", m.Index, wantIndex)
				}
				if m.Value.GetStarAction().GetStarred() != tc.starred {
					t.Fatalf("action starred=%v, want %v", m.Value.GetStarAction().GetStarred(), tc.starred)
				}
				// Local table updated immediately with patch timestamp.
				s, ts, found, err := store.GetMessageStarred(starTestChat, "M1")
				if err != nil || !found || s != tc.starred || ts != fixedNow.UnixMilli() {
					t.Fatalf("local star=%v ts=%d found=%v err=%v", s, ts, found, err)
				}
			})
		}
	})

	t.Run("DM stored under LID twin found when requested by phone JID", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, starTestLID)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-TWIN",
			ChatJID:   starTestLID,
			Sender:    starTestLID,
			Content:   "from lid",
			Timestamp: fixedNow,
		}); err != nil {
			t.Fatal(err)
		}
		deps := starDeps{
			archiveDeps: archiveDeps{
				store:     store,
				policy:    chatPolicy{},
				connected: func() bool { return true },
				resolve: func(_ context.Context, raw string) (types.JID, error) {
					if raw == starTestChat {
						return lidJID, nil
					}
					return types.ParseJID(raw)
				},
				send: func(_ context.Context, _ appstate.PatchInfo) error { return nil },
			},
			canonical: func(_ context.Context, jid types.JID) types.JID {
				if jid == lidJID {
					return pnJID
				}
				return jid
			},
			now: func() time.Time { return fixedNow },
			log: testLogger(),
		}
		rec := httptest.NewRecorder()
		handleStarMessage(deps)(rec, httptest.NewRequest(
			http.MethodPost, "/api/star",
			strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M-TWIN","starred":true}`),
		))
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if s, _, found, _ := store.GetMessageStarred(starTestChat, "M-TWIN"); !found || !s {
			t.Fatalf("expected canonical phone JID star row, found=%v starred=%v", found, s)
		}
	})

	t.Run("DM stored under Brazilian 9th-digit alternate", func(t *testing.T) {
		store := newTestMessageStore(t)
		altChat := "551199999999@s.whatsapp.net"
		seedChats(t, store, altChat)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-BR",
			ChatJID:   altChat,
			Sender:    altChat,
			Content:   "oi",
			Timestamp: fixedNow,
		}); err != nil {
			t.Fatal(err)
		}
		var gotIndex []string
		deps := starDeps{
			archiveDeps: archiveDeps{
				store:     store,
				policy:    chatPolicy{},
				connected: func() bool { return true },
				resolve: func(_ context.Context, raw string) (types.JID, error) {
					if raw == altChat {
						return lidJID, nil
					}
					return types.ParseJID(raw)
				},
				send: func(_ context.Context, patch appstate.PatchInfo) error {
					gotIndex = patch.Mutations[0].Index
					return nil
				},
			},
			now: func() time.Time { return fixedNow },
			log: testLogger(),
		}
		rec := httptest.NewRecorder()
		handleStarMessage(deps)(rec, httptest.NewRequest(
			http.MethodPost, "/api/star",
			strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M-BR","starred":true}`),
		))
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(gotIndex) < 2 || gotIndex[1] != starTestLID {
			t.Fatalf("expected LID resolved from alternate spelling, got index=%v", gotIndex)
		}
	})

	t.Run("group messages resolve participant slot", func(t *testing.T) {
		for _, tc := range []struct {
			name               string
			sender             string
			server             string
			fromMe             bool
			groupInfo          *types.GroupInfo
			groupErr           error
			seedMember         *groupMemberRow
			lidByPN            map[types.JID]types.JID
			resolveOnlyLIDByPN map[types.JID]types.JID
			pnByLID            map[types.JID]types.JID
			wantSlot           string
			wantStatus         int
			skipInfoChk        bool
		}{
			{
				name:        "own message uses 0 and skips GetGroupInfo",
				sender:      "5511999999999",
				server:      types.DefaultUserServer,
				fromMe:      true,
				wantSlot:    "0",
				wantStatus:  200,
				skipInfoChk: true,
			},
			{
				name:   "peer in LID group matched by phone number uses participant LID",
				sender: "5511999999999",
				server: types.DefaultUserServer,
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModeLID,
					Participants: []types.GroupParticipant{
						{JID: lidJID, LID: lidJID, PhoneNumber: pnJID},
					},
				},
				wantSlot:   starTestLID,
				wantStatus: 200,
			},
			{
				name:   "peer in PN group matched by phone number uses participant phone JID",
				sender: "5511999999999",
				server: types.DefaultUserServer,
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModePN,
					Participants: []types.GroupParticipant{
						{JID: pnJID, LID: lidJID, PhoneNumber: pnJID},
					},
				},
				wantSlot:   starTestChat,
				wantStatus: 200,
			},
			{
				name:       "departed member falls back to cached group_members LID",
				sender:     "5511999999999",
				server:     types.DefaultUserServer,
				groupErr:   errors.New("not-authorized"),
				seedMember: &groupMemberRow{User: "5511999999999", Phone: "5511999999999", LID: "100000000000001"},
				wantSlot:   starTestLID,
				wantStatus: 200,
			},
			{
				name:       "departed member with sender_server=lid keeps LID",
				sender:     "100000000000001",
				server:     types.HiddenUserServer,
				groupErr:   errors.New("gone"),
				wantSlot:   starTestLID,
				wantStatus: 200,
			},
			{
				name:   "departed member with legacy empty sender_server proved LID by LID store",
				sender: "100000000000001",
				server: "",
				pnByLID: map[types.JID]types.JID{
					lidJID: pnJID,
				},
				wantSlot:   starTestLID,
				wantStatus: 200,
			},
			{
				name:   "departed unmapped member in LID group rejected without proved LID",
				sender: "100000000000002",
				server: "",
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModeLID,
				},
				wantStatus: 422,
			},
			{
				name:       "missing sender in group is rejected with 422",
				sender:     "",
				server:     "",
				wantStatus: 422,
			},
			{
				name:       "non-user server in sender_server rejected with 422",
				sender:     "120363000000000001",
				server:     "newsletter",
				wantStatus: 422,
			},
			{
				name:       "broadcast server in sender_server rejected with 422",
				sender:     "5511999999999",
				server:     "broadcast",
				wantStatus: 422,
			},
			{
				name:       "bot server in sender_server rejected with 422",
				sender:     "100000000000001",
				server:     "bot",
				wantStatus: 422,
			},
			{
				name:       "group server in sender_server rejected with 422",
				sender:     "120363000000000002",
				server:     types.GroupServer,
				wantStatus: 422,
			},
			{
				name:       "non-user server embedded in sender rejected with 422",
				sender:     "120363000000000001@newsletter",
				server:     "",
				wantStatus: 422,
			},
			{
				name:       "non-numeric legacy sender rejected with 422",
				sender:     "system",
				server:     "",
				wantStatus: 422,
			},
			{
				name:       "non-numeric user with phone server rejected with 422",
				sender:     "system@s.whatsapp.net",
				server:     "",
				wantStatus: 422,
			},
			{
				name:   "PN group partial group_members row falls through to lookupAlt for PN",
				sender: "100000000000001",
				server: types.HiddenUserServer,
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModePN,
				},
				seedMember: &groupMemberRow{User: "100000000000001", Phone: "", LID: "100000000000001"},
				pnByLID:    map[types.JID]types.JID{lidJID: pnJID},
				wantSlot:   starTestChat,
				wantStatus: 200,
			},
			{
				name:   "PN group legacy empty sender_server does not upgrade phone to LID",
				sender: "5511999999999",
				server: "",
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModePN,
				},
				lidByPN:    map[types.JID]types.JID{pnJID: lidJID},
				wantSlot:   starTestChat,
				wantStatus: 200,
			},
			{
				name:   "LID group legacy empty sender_server resolves via server when lookupAlt misses",
				sender: "5511999999999",
				server: "",
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModeLID,
				},
				resolveOnlyLIDByPN: map[types.JID]types.JID{pnJID: lidJID},
				wantSlot:           starTestLID,
				wantStatus:         200,
			},
			{
				name:   "LID group peer stored under BR 8-digit matches live BR 9-digit participant",
				sender: "551188887777",
				server: types.DefaultUserServer,
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModeLID,
					Participants: []types.GroupParticipant{
						{
							JID:         types.NewJID("100000000000003", types.HiddenUserServer),
							LID:         types.NewJID("100000000000003", types.HiddenUserServer),
							PhoneNumber: types.NewJID("5511988887777", types.DefaultUserServer),
						},
					},
				},
				wantSlot:   "100000000000003@lid",
				wantStatus: 200,
			},
			{
				name:   "PN group peer stored under BR 8-digit matches live BR 9-digit participant",
				sender: "551188887777",
				server: types.DefaultUserServer,
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModePN,
					Participants: []types.GroupParticipant{
						{
							JID:         types.NewJID("5511988887777", types.DefaultUserServer),
							LID:         types.NewJID("100000000000003", types.HiddenUserServer),
							PhoneNumber: types.NewJID("5511988887777", types.DefaultUserServer),
						},
					},
				},
				wantSlot:   "5511988887777@s.whatsapp.net",
				wantStatus: 200,
			},
			{
				name:       "departed member stored under BR 8-digit matches group_members BR 9-digit row",
				sender:     "551188887777",
				server:     types.DefaultUserServer,
				groupErr:   errors.New("not-authorized"),
				seedMember: &groupMemberRow{User: "5511988887777", Phone: "5511988887777", LID: "100000000000003"},
				wantSlot:   "100000000000003@lid",
				wantStatus: 200,
			},
			{
				name:   "LID group departed member stored under BR 8-digit resolves via BR 9-digit server lookup",
				sender: "551188887777",
				server: "",
				groupInfo: &types.GroupInfo{
					JID:            groupJID,
					AddressingMode: types.AddressingModeLID,
				},
				resolveOnlyLIDByPN: map[types.JID]types.JID{
					types.NewJID("5511988887777", types.DefaultUserServer): types.NewJID("100000000000003", types.HiddenUserServer),
				},
				wantSlot:   "100000000000003@lid",
				wantStatus: 200,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := newTestMessageStore(t)
				seedChats(t, store, starTestGroup)
				if _, err := store.db.Exec(
					`INSERT INTO messages(id, chat_jid, sender, sender_server, content, timestamp, is_from_me)
					VALUES ('G1', ?, ?, NULLIF(?, ''), 'hi', ?, ?)`,
					starTestGroup, tc.sender, tc.server, dbTime(fixedNow), tc.fromMe,
				); err != nil {
					t.Fatal(err)
				}
				if tc.seedMember != nil {
					if _, err := store.ReplaceGroupRoster(starTestGroup, []groupMemberRow{*tc.seedMember}, fixedNow); err != nil {
						t.Fatal(err)
					}
				}
				var gotIndex []string
				deps := starDeps{
					archiveDeps: archiveDeps{
						store:     store,
						policy:    chatPolicy{},
						connected: func() bool { return true },
						resolve: func(_ context.Context, raw string) (types.JID, error) {
							jid, err := parseRecipientJID(raw)
							if err != nil {
								return types.EmptyJID, err
							}
							if lid, ok := tc.lidByPN[jid]; ok {
								return lid, nil
							}
							if lid, ok := tc.resolveOnlyLIDByPN[jid]; ok {
								return lid, nil
							}
							return jid, nil
						},
						send: func(_ context.Context, patch appstate.PatchInfo) error {
							gotIndex = patch.Mutations[0].Index
							return nil
						},
					},
					groupInfo: func(_ context.Context, _ types.JID) (*types.GroupInfo, error) {
						if tc.skipInfoChk {
							t.Fatal("GetGroupInfo should not be called for own group message")
						}
						return tc.groupInfo, tc.groupErr
					},
					lookupAlt: func(_ context.Context, jid types.JID) (types.JID, error) {
						if jid.Server == types.HiddenUserServer {
							return tc.pnByLID[jid], nil
						}
						return tc.lidByPN[jid], nil
					},
					now: func() time.Time { return fixedNow },
					log: testLogger(),
				}
				rec := httptest.NewRecorder()
				handleStarMessage(deps)(rec, httptest.NewRequest(
					http.MethodPost, "/api/star",
					strings.NewReader(`{"chat_jid":"`+starTestGroup+`","message_id":"G1","starred":true}`),
				))
				if rec.Code != tc.wantStatus {
					t.Fatalf("status=%d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
				}
				if tc.wantStatus != 200 {
					return
				}
				wantFromMe := "0"
				if tc.fromMe {
					wantFromMe = "1"
				}
				wantIndex := []string{appstate.IndexStar, starTestGroup, "G1", wantFromMe, tc.wantSlot}
				if !slices.Equal(gotIndex, wantIndex) {
					t.Fatalf("index=%v, want %v", gotIndex, wantIndex)
				}
			})
		}
	})
}

func TestHandleStarMessageErrorsAndConfirmation(t *testing.T) {
	fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name         string
		body         string
		connected    bool
		seedMedia    string
		noSeed       bool
		sendErr      error
		wantStatus   int
		wantLocalRow bool
		wantWarning  bool
	}{
		{"bad JSON", `{`, true, "", true, nil, 400, false, false},
		{"missing starred", `{"chat_jid":"` + starTestChat + `","message_id":"M1"}`, true, "", true, nil, 400, false, false},
		{"empty message_id", `{"chat_jid":"` + starTestChat + `","message_id":" ","starred":true}`, true, "", true, nil, 400, false, false},
		{"malformed chat_jid", `{"chat_jid":"@","message_id":"M1","starred":true}`, true, "", true, nil, 400, false, false},
		{"status broadcast unsupported", `{"chat_jid":"status@broadcast","message_id":"M1","starred":true}`, true, "", true, nil, 400, false, false},
		{"newsletter unsupported", `{"chat_jid":"120363000000000001@newsletter","message_id":"M1","starred":true}`, true, "", true, nil, 400, false, false},
		{"disconnected", `{"chat_jid":"` + starTestChat + `","message_id":"M1","starred":true}`, false, "", true, nil, 503, false, false},
		{"missing message", `{"chat_jid":"` + starTestChat + `","message_id":"M-MISSING","starred":true}`, true, "", true, nil, 404, false, false},
		{"reaction pointer refused", `{"chat_jid":"` + starTestChat + `","message_id":"M1","starred":true}`, true, "reaction", false, nil, 422, false, false},
		{"poll_vote pointer refused", `{"chat_jid":"` + starTestChat + `","message_id":"M1","starred":true}`, true, "poll_vote", false, nil, 422, false, false},
		{"confirmation fetch failure still 200 with warning", `{"chat_jid":"` + starTestChat + `","message_id":"M1","starred":true}`, true, "", false, errors.New("failed to fetch app state after sending update: i/o timeout"), 200, true, true},
		{"definite rejection returns 503", `{"chat_jid":"` + starTestChat + `","message_id":"M1","starred":true}`, true, "", false, whatsmeow.ErrAppStateUpdate, 503, false, false},
		{"writer timeout returns 408", `{"chat_jid":"` + starTestChat + `","message_id":"M1","starred":true}`, true, "", false, appStateNotSentError{context.DeadlineExceeded}, 408, false, false},
		{"unknown send error returns 502", `{"chat_jid":"` + starTestChat + `","message_id":"M1","starred":true}`, true, "", false, errors.New("socket reset"), 502, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestMessageStore(t)
			if !tc.noSeed {
				seedChats(t, store, starTestChat)
				if err := store.StoreMessage(storedMessage{
					ID:        "M1",
					ChatJID:   starTestChat,
					Sender:    starTestChat,
					Content:   "hi",
					Timestamp: fixedNow,
					MediaType: tc.seedMedia,
				}); err != nil {
					t.Fatal(err)
				}
			}
			deps := starDeps{
				archiveDeps: archiveDeps{
					store:     store,
					policy:    chatPolicy{},
					connected: func() bool { return tc.connected },
					resolve:   func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) },
					send:      func(_ context.Context, _ appstate.PatchInfo) error { return tc.sendErr },
				},
				now: func() time.Time { return fixedNow },
				log: testLogger(),
			}
			rec := httptest.NewRecorder()
			handleStarMessage(deps)(rec, httptest.NewRequest(http.MethodPost, "/api/star", strings.NewReader(tc.body)))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status=%d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			_, _, found, err := store.GetMessageStarred(starTestChat, "M1")
			if err != nil {
				t.Fatal(err)
			}
			if found != tc.wantLocalRow {
				t.Fatalf("local row found=%v, want %v", found, tc.wantLocalRow)
			}
			if tc.wantWarning && !strings.Contains(rec.Body.String(), `"warning"`) {
				t.Fatalf("expected warning in body: %s", rec.Body.String())
			}
		})
	}
}

func TestStarMessageClientLifecycleGuards(t *testing.T) {
	pnJID, _ := types.ParseJID(starTestChat)
	for _, tc := range []struct {
		name  string
		setup func(*Bridge, *whatsmeow.Client)
	}{
		{
			name: "retired client",
			setup: func(b *Bridge, c *whatsmeow.Client) {
				b.operatorRetiredClient.Store(c)
			},
		},
		{
			name: "unpaired client",
			setup: func(_ *Bridge, c *whatsmeow.Client) {
				c.Store.ID = nil
			},
		},
		{
			name: "operator logout",
			setup: func(b *Bridge, _ *whatsmeow.Client) {
				b.operatorLogout.Store(true)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestMessageStore(t)
			seedChats(t, store, starTestChat)
			if err := store.StoreMessage(storedMessage{
				ID:        "M1",
				ChatJID:   starTestChat,
				Sender:    starTestChat,
				Content:   "hi",
				Timestamp: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			client := newTestClientWithSelf(&mockLIDStore{}, pnJID)
			b := testBridge(t, client, store, testLogger())
			b.Connected = func() bool { return true }
			b.SendAppState = func(context.Context, appstate.PatchInfo) error {
				t.Fatal("SendAppState must not be called for guarded client")
				return nil
			}
			tc.setup(b, client)
			req := httptest.NewRequest(
				http.MethodPost,
				"http://127.0.0.1:8080/api/star",
				strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M1","starred":true}`),
			)
			req.Header.Set("Authorization", "Bearer "+readOnlyTestToken)
			rec := httptest.NewRecorder()
			b.newRESTMux(8080, readOnlyTestToken).ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status=%d, want 503; body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestStarMessageMuxGuards(t *testing.T) {
	for _, tc := range []struct {
		name, allow, deny, chats string
		readOnly, token          bool
		method                   string
		status                   int
	}{
		{"token", "", "", "", false, false, http.MethodPost, 401},
		{"read-only", "star_message", "", "", true, true, http.MethodPost, 403},
		{"allow tools", "send_message", "", "", false, true, http.MethodPost, 403},
		{"deny tools", "star_message", "star_message", "", false, true, http.MethodPost, 403},
		{"chat list", "", "", "5511888888888", false, true, http.MethodPost, 403},
		{"method", "", "", "", false, true, http.MethodGet, 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := testBridge(t, nil, newTestMessageStore(t), testLogger())
			b.ReadOnly = readOnlyPolicy{enabled: tc.readOnly}
			b.Tools = mustToolPolicy(t, tc.allow, tc.deny)
			b.Policy = b.runtimeChatPolicy(parseChatPolicy(tc.chats))
			b.Connected = func() bool { t.Fatal("connected called past guard"); return false }
			req := httptest.NewRequest(
				tc.method,
				"http://127.0.0.1:8080/api/star",
				strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M1","starred":true}`),
			)
			if tc.token {
				req.Header.Set("Authorization", "Bearer "+readOnlyTestToken)
			}
			rec := httptest.NewRecorder()
			b.newRESTMux(8080, readOnlyTestToken).ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d, want %d; body=%s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
}

func TestHandleStarMessageClockSkewAndSameMsToggle(t *testing.T) {
	lidJID, _ := types.ParseJID(starTestLID)
	pnJID, _ := types.ParseJID(starTestChat)
	fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("phone-ahead clock skew advances patch timestamp and accepts echo", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, starTestChat)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-SKEW",
			ChatJID:   starTestChat,
			Sender:    starTestChat,
			Content:   "skewed",
			Timestamp: fixedNow,
		}); err != nil {
			t.Fatal(err)
		}
		phoneAheadTS := fixedNow.Add(2 * time.Second).UnixMilli()
		if err := store.SetMessageStarred(starTestChat, "M-SKEW", true, phoneAheadTS); err != nil {
			t.Fatal(err)
		}

		client := newTestClient(&mockLIDStore{
			pnByLID: map[types.JID]types.JID{lidJID: pnJID},
			lidByPN: map[types.JID]types.JID{pnJID: lidJID},
		})
		b := testBridge(t, client, store, testLogger())

		var gotPatch appstate.PatchInfo
		deps := starDeps{
			archiveDeps: archiveDeps{
				store:     store,
				policy:    chatPolicy{},
				connected: func() bool { return true },
				resolve:   func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) },
				send: func(_ context.Context, patch appstate.PatchInfo) error {
					gotPatch = patch
					return nil
				},
			},
			now: func() time.Time { return fixedNow },
			log: testLogger(),
		}
		rec := httptest.NewRecorder()
		handleStarMessage(deps)(rec, httptest.NewRequest(
			http.MethodPost, "/api/star",
			strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M-SKEW","starred":false}`),
		))
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		wantTS := phoneAheadTS + 1
		if gotPatch.Timestamp.UnixMilli() != wantTS {
			t.Fatalf("patch timestamp=%d, want %d", gotPatch.Timestamp.UnixMilli(), wantTS)
		}
		starred, updatedAt, found, err := store.GetMessageStarred(starTestChat, "M-SKEW")
		if err != nil || !found || starred || updatedAt != wantTS {
			t.Fatalf("local after unstar: starred=%v updatedAt=%d found=%v err=%v", starred, updatedAt, found, err)
		}

		// Simulate re-starring immediately while phone clock is still ahead of fixedNow,
		// then verify the async WhatsApp echo carries the advanced timestamp cleanly.
		rec2 := httptest.NewRecorder()
		handleStarMessage(deps)(rec2, httptest.NewRequest(
			http.MethodPost, "/api/star",
			strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M-SKEW","starred":true}`),
		))
		if rec2.Code != 200 {
			t.Fatalf("re-star status=%d body=%s", rec2.Code, rec2.Body.String())
		}
		if gotPatch.Timestamp.UnixMilli() != wantTS+1 {
			t.Fatalf("re-star patch timestamp=%d, want %d", gotPatch.Timestamp.UnixMilli(), wantTS+1)
		}
		b.handleEvent(&events.Star{
			ChatJID:   lidJID,
			MessageID: "M-SKEW",
			Timestamp: gotPatch.Timestamp,
			Action:    &waSyncAction.StarAction{Starred: proto.Bool(true)},
		}, nil)
		starred, updatedAt, found, err = store.GetMessageStarred(starTestChat, "M-SKEW")
		if err != nil || !found || !starred || updatedAt != wantTS+1 {
			t.Fatalf("after echo: starred=%v updatedAt=%d found=%v err=%v", starred, updatedAt, found, err)
		}
	})

	t.Run("same-millisecond toggles advance monotonically", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, starTestChat)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-TOGGLE",
			ChatJID:   starTestChat,
			Sender:    starTestChat,
			Content:   "toggle",
			Timestamp: fixedNow,
		}); err != nil {
			t.Fatal(err)
		}
		var seenTS []int64
		deps := starDeps{
			archiveDeps: archiveDeps{
				store:     store,
				policy:    chatPolicy{},
				connected: func() bool { return true },
				resolve:   func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) },
				send: func(_ context.Context, patch appstate.PatchInfo) error {
					seenTS = append(seenTS, patch.Timestamp.UnixMilli())
					return nil
				},
			},
			now: func() time.Time { return fixedNow },
			log: testLogger(),
		}
		for i, want := range []bool{true, false, true} {
			flag := "false"
			if want {
				flag = "true"
			}
			rec := httptest.NewRecorder()
			handleStarMessage(deps)(rec, httptest.NewRequest(
				http.MethodPost, "/api/star",
				strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M-TOGGLE","starred":`+flag+`}`),
			))
			if rec.Code != 200 {
				t.Fatalf("toggle %d status=%d body=%s", i, rec.Code, rec.Body.String())
			}
			starred, updatedAt, found, err := store.GetMessageStarred(starTestChat, "M-TOGGLE")
			wantTS := fixedNow.UnixMilli() + int64(i)
			if err != nil || !found || starred != want || updatedAt != wantTS {
				t.Fatalf("toggle %d: starred=%v updatedAt=%d found=%v err=%v (want starred=%v ts=%d)",
					i, starred, updatedAt, found, err, want, wantTS)
			}
		}
		wantSeq := []int64{fixedNow.UnixMilli(), fixedNow.UnixMilli() + 1, fixedNow.UnixMilli() + 2}
		if !slices.Equal(seenTS, wantSeq) {
			t.Fatalf("patch timestamps=%v, want %v", seenTS, wantSeq)
		}
	})

	t.Run("phone-ahead timestamp on LID twin advances phone write", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, starTestChat)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-TWIN-SKEW",
			ChatJID:   starTestChat,
			Sender:    starTestChat,
			Content:   "twin skew",
			Timestamp: fixedNow,
		}); err != nil {
			t.Fatal(err)
		}
		twinAheadTS := fixedNow.Add(5 * time.Second).UnixMilli()
		if err := store.SetMessageStarred(starTestLID, "M-TWIN-SKEW", true, twinAheadTS); err != nil {
			t.Fatal(err)
		}
		var gotPatch appstate.PatchInfo
		deps := starDeps{
			archiveDeps: archiveDeps{
				store:     store,
				policy:    chatPolicy{},
				connected: func() bool { return true },
				resolve: func(_ context.Context, raw string) (types.JID, error) {
					if raw == starTestChat {
						return lidJID, nil
					}
					return types.ParseJID(raw)
				},
				twin: func(_ context.Context, jid types.JID) (types.JID, error) {
					if jid == lidJID {
						return pnJID, nil
					}
					return types.EmptyJID, nil
				},
				send: func(_ context.Context, patch appstate.PatchInfo) error {
					gotPatch = patch
					return nil
				},
			},
			canonical: func(_ context.Context, jid types.JID) types.JID {
				if jid == lidJID {
					return pnJID
				}
				return jid
			},
			now: func() time.Time { return fixedNow },
			log: testLogger(),
		}
		rec := httptest.NewRecorder()
		handleStarMessage(deps)(rec, httptest.NewRequest(
			http.MethodPost, "/api/star",
			strings.NewReader(`{"chat_jid":"`+starTestChat+`","message_id":"M-TWIN-SKEW","starred":false}`),
		))
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		wantTS := twinAheadTS + 1
		if gotPatch.Timestamp.UnixMilli() != wantTS {
			t.Fatalf("patch timestamp=%d, want %d", gotPatch.Timestamp.UnixMilli(), wantTS)
		}
		starred, updatedAt, found, err := store.GetMessageStarred(starTestChat, "M-TWIN-SKEW")
		if err != nil || !found || starred || updatedAt != wantTS {
			t.Fatalf("local canonical star=%v ts=%d found=%v err=%v", starred, updatedAt, found, err)
		}
	})
}

func TestHandleStarMessageBRAndLIDTwins(t *testing.T) {
	br9 := "5511988887777@s.whatsapp.net"
	br8 := "551188887777@s.whatsapp.net"
	brLID := "100000000000003@lid"
	br9JID, _ := types.ParseJID(br9)
	br8JID, _ := types.ParseJID(br8)
	brLIDJID, _ := types.ParseJID(brLID)
	fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("requested by LID mapped to BR 9-digit finds message stored under BR 8-digit", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, br8)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-LID-BR8",
			ChatJID:   br8,
			Sender:    br8,
			Content:   "oi",
			Timestamp: fixedNow,
		}); err != nil {
			t.Fatal(err)
		}
		var gotIndex []string
		deps := starDeps{
			archiveDeps: archiveDeps{
				store:     store,
				policy:    chatPolicy{},
				connected: func() bool { return true },
				resolve:   func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) },
				twin: func(_ context.Context, jid types.JID) (types.JID, error) {
					if jid == brLIDJID {
						return br9JID, nil
					}
					return types.EmptyJID, nil
				},
				send: func(_ context.Context, patch appstate.PatchInfo) error {
					gotIndex = patch.Mutations[0].Index
					return nil
				},
			},
			now: func() time.Time { return fixedNow },
			log: testLogger(),
		}
		rec := httptest.NewRecorder()
		handleStarMessage(deps)(rec, httptest.NewRequest(
			http.MethodPost, "/api/star",
			strings.NewReader(`{"chat_jid":"`+brLID+`","message_id":"M-LID-BR8","starred":true}`),
		))
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(gotIndex) < 2 || gotIndex[1] != brLID {
			t.Fatalf("expected wire target %s, got index=%v", brLID, gotIndex)
		}
	})

	t.Run("requested by BR 9-digit finds message stored under LID mapped to BR 8-digit", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, brLID)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-BR9-LID",
			ChatJID:   brLID,
			Sender:    brLID,
			Content:   "oi",
			Timestamp: fixedNow,
		}); err != nil {
			t.Fatal(err)
		}
		var gotIndex []string
		deps := starDeps{
			archiveDeps: archiveDeps{
				store:     store,
				policy:    chatPolicy{},
				connected: func() bool { return true },
				resolve:   func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) },
				send: func(_ context.Context, patch appstate.PatchInfo) error {
					gotIndex = patch.Mutations[0].Index
					return nil
				},
			},
			lookupAlt: func(_ context.Context, jid types.JID) (types.JID, error) {
				if jid == br8JID {
					return brLIDJID, nil
				}
				return types.EmptyJID, nil
			},
			now: func() time.Time { return fixedNow },
			log: testLogger(),
		}
		rec := httptest.NewRecorder()
		handleStarMessage(deps)(rec, httptest.NewRequest(
			http.MethodPost, "/api/star",
			strings.NewReader(`{"chat_jid":"`+br9+`","message_id":"M-BR9-LID","starred":true}`),
		))
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(gotIndex) < 2 || gotIndex[1] != brLID {
			t.Fatalf("expected wire target %s, got index=%v", brLID, gotIndex)
		}
	})

	t.Run("requested and stored under BR 9-digit still targets LID mapped to BR 8-digit", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, br9)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-BR9-OWN",
			ChatJID:   br9,
			Sender:    br9,
			Content:   "oi",
			Timestamp: fixedNow,
		}); err != nil {
			t.Fatal(err)
		}
		var gotIndex []string
		deps := starDeps{
			archiveDeps: archiveDeps{
				store:     store,
				policy:    chatPolicy{},
				connected: func() bool { return true },
				resolve:   func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) },
				send: func(_ context.Context, patch appstate.PatchInfo) error {
					gotIndex = patch.Mutations[0].Index
					return nil
				},
			},
			lookupAlt: func(_ context.Context, jid types.JID) (types.JID, error) {
				if jid == br8JID {
					return brLIDJID, nil
				}
				return types.EmptyJID, nil
			},
			now: func() time.Time { return fixedNow },
			log: testLogger(),
		}
		rec := httptest.NewRecorder()
		handleStarMessage(deps)(rec, httptest.NewRequest(
			http.MethodPost, "/api/star",
			strings.NewReader(`{"chat_jid":"`+br9+`","message_id":"M-BR9-OWN","starred":true}`),
		))
		if rec.Code != 200 {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(gotIndex) < 2 || gotIndex[1] != brLID {
			t.Fatalf("expected wire target %s, got index=%v", brLID, gotIndex)
		}
	})
}

func TestStarredMessagesDeleteCleanup(t *testing.T) {
	t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t1.Add(2 * time.Minute)

	t.Run("deleteChatRows cleans deleted stars and keeps newer and failed-media stars", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, starTestChat, starTestLID, starTestOther)
		for _, m := range []storedMessage{
			{ID: "OLD-TEXT", ChatJID: starTestChat, Sender: starTestChat, Content: "old", Timestamp: t1},
			{ID: "OLD-MEDIA-GONE", ChatJID: starTestChat, Sender: starTestChat, Content: "img", Timestamp: t1, MediaType: "image"},
			{ID: "OLD-MEDIA-KEPT", ChatJID: starTestChat, Sender: starTestChat, Content: "img2", Timestamp: t1, MediaType: "image"},
			{ID: "NEW-TEXT", ChatJID: starTestChat, Sender: starTestChat, Content: "new", Timestamp: t3},
			{ID: "OTHER-CHAT", ChatJID: starTestOther, Sender: starTestOther, Content: "other", Timestamp: t1},
		} {
			if err := store.StoreMessage(m); err != nil {
				t.Fatal(err)
			}
		}
		for _, row := range []struct {
			chat, id string
			starred  bool
		}{
			{starTestChat, "OLD-TEXT", true},
			{starTestLID, "OLD-TEXT", true},
			{starTestChat, "OLD-MEDIA-GONE", true},
			{starTestChat, "OLD-MEDIA-KEPT", true},
			{starTestChat, "NEW-TEXT", true},
			{starTestLID, "NEW-TEXT", false},
			{starTestOther, "OTHER-CHAT", true},
		} {
			if err := store.SetMessageStarred(row.chat, row.id, row.starred, 1000); err != nil {
				t.Fatal(err)
			}
		}

		// Delete up to t2, with only OLD-MEDIA-GONE's media successfully removed.
		if _, err := store.deleteChatRows(
			context.Background(),
			[]string{starTestChat, starTestLID},
			t2,
			[]mediaRow{{ID: "OLD-MEDIA-GONE", ChatJID: starTestChat}},
		); err != nil {
			t.Fatal(err)
		}

		checkFound := func(chat, id string, wantFound bool) {
			t.Helper()
			_, _, found, err := store.GetMessageStarred(chat, id)
			if err != nil {
				t.Fatalf("%s/%s: %v", chat, id, err)
			}
			if found != wantFound {
				t.Errorf("%s/%s: found=%v, want %v", chat, id, found, wantFound)
			}
		}
		checkFound(starTestChat, "OLD-TEXT", false)
		checkFound(starTestLID, "OLD-TEXT", false)
		checkFound(starTestChat, "OLD-MEDIA-GONE", false)
		checkFound(starTestChat, "OLD-MEDIA-KEPT", true)
		checkFound(starTestChat, "NEW-TEXT", true)
		checkFound(starTestLID, "NEW-TEXT", true)
		checkFound(starTestOther, "OTHER-CHAT", true)
	})

	t.Run("deleteMessageRows cleans deleted-for-me stars across aliases and keeps surviving rows", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, starTestChat, starTestLID)
		for _, m := range []storedMessage{
			{ID: "M-DEL", ChatJID: starTestChat, Sender: starTestChat, Content: "bye", Timestamp: t1},
			{ID: "M-FAIL-MEDIA", ChatJID: starTestChat, Sender: starTestChat, Content: "img", Timestamp: t1, MediaType: "image"},
			{ID: "M-KEEP", ChatJID: starTestChat, Sender: starTestChat, Content: "stay", Timestamp: t2},
		} {
			if err := store.StoreMessage(m); err != nil {
				t.Fatal(err)
			}
		}
		for _, row := range []struct{ chat, id string }{
			{starTestChat, "M-DEL"},
			{starTestLID, "M-DEL"},
			{starTestChat, "M-FAIL-MEDIA"},
			{starTestLID, "M-FAIL-MEDIA"},
			{starTestChat, "M-KEEP"},
		} {
			if err := store.SetMessageStarred(row.chat, row.id, true, 1000); err != nil {
				t.Fatal(err)
			}
		}

		removed := []mediaRow{{ID: "M-DEL", ChatJID: starTestChat}}
		erased := []mediaRow{
			{ID: "M-DEL", ChatJID: starTestChat},
			{ID: "M-DEL", ChatJID: starTestLID},
			{ID: "M-FAIL-MEDIA", ChatJID: starTestChat},
			{ID: "M-FAIL-MEDIA", ChatJID: starTestLID},
		}
		if _, err := store.deleteMessageRows(context.Background(), removed, erased...); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			chat, id  string
			wantFound bool
		}{
			{starTestChat, "M-DEL", false},
			{starTestLID, "M-DEL", false},
			{starTestChat, "M-FAIL-MEDIA", true},
			{starTestLID, "M-FAIL-MEDIA", true},
			{starTestChat, "M-KEEP", true},
		} {
			_, _, found, err := store.GetMessageStarred(tc.chat, tc.id)
			if err != nil {
				t.Fatalf("%s/%s: %v", tc.chat, tc.id, err)
			}
			if found != tc.wantFound {
				t.Errorf("%s/%s: found=%v, want %v", tc.chat, tc.id, found, tc.wantFound)
			}
		}
	})

	t.Run("local-only DeleteMessageRow leaves starred_messages untouched", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedChats(t, store, starTestChat)
		if err := store.StoreMessage(storedMessage{
			ID:        "M-LOCAL",
			ChatJID:   starTestChat,
			Sender:    starTestChat,
			Content:   "local only",
			Timestamp: t1,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetMessageStarred(starTestChat, "M-LOCAL", true, 1000); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteMessageRow("M-LOCAL", starTestChat); err != nil {
			t.Fatal(err)
		}
		starred, updatedAt, found, err := store.GetMessageStarred(starTestChat, "M-LOCAL")
		if err != nil || !found || !starred || updatedAt != 1000 {
			t.Fatalf("local-only delete should leave starred_messages intact, got starred=%v ts=%d found=%v err=%v",
				starred, updatedAt, found, err)
		}
	})
}
