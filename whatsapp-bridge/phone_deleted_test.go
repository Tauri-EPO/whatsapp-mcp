package main

import (
	"context"
	"database/sql"
	"fmt"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types/events"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
)

func TestPhoneDeletedSchemaUpgradeAndUpsert(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.db.Exec("ALTER TABLE messages DROP COLUMN phone_deleted_at"); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	stamp := time.Date(2026, 12, 5, 12, 0, 0, 0, time.FixedZone("fixture", 3*3600))
	if err = store.StoreChat("222@s.whatsapp.net", "Alice", stamp); err != nil {
		t.Fatal(err)
	}
	message := storedMessage{ID: "MARKED", ChatJID: "222@s.whatsapp.net", Timestamp: stamp, Content: "before", PhoneDeletedAt: &stamp}
	if err = store.StoreMessage(message); err != nil {
		t.Fatal(err)
	}
	message.PhoneDeletedAt = nil
	message.HistoryReplay = true
	message.Content = "after"
	if err = store.StoreMessage(message); err != nil {
		t.Fatal(err)
	}
	var marked, content string
	if err = store.db.QueryRow("SELECT CAST(phone_deleted_at AS TEXT),content FROM messages WHERE id='MARKED'").Scan(&marked, &content); err != nil || marked != dbTime(stamp) || content != "after" {
		t.Fatal(marked, content, err)
	}
}

func TestPhoneDeletedBoundedPaging(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	store.db.SetMaxOpenConns(1)
	stamp := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	if err := store.StoreChat("222@s.whatsapp.net", "Alice", stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`WITH RECURSIVE batch(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM batch WHERE n<2048)
	 INSERT INTO messages(id,chat_jid,timestamp,is_from_me) SELECT printf('ROW%06d',n),'222@s.whatsapp.net',?,0 FROM batch`, dbTime(stamp)); err != nil {
		t.Fatal(err)
	}
	b := testBridge(t, nil, store, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	pages := 0
	b.phoneDeletionBatchSize = 16
	b.phoneDeletionBeforeBatch = func(size int) {
		pages++
		if size > 16 || store.db.Stats().InUse != 0 {
			t.Fatal("unbounded page or undrained cursor", size, store.db.Stats())
		}
	}
	chat := types.NewJID("222", types.DefaultUserServer)
	v := phoneRemovalObservation{kind: "clear_chat", chat: chat, at: stamp.Add(time.Second), bound: stamp}
	start := time.Now()
	marked, err := b.markPhoneRemoval(v, nil)
	elapsed := time.Since(start)
	if err != nil || marked != 2048 || pages != 128 {
		t.Fatal(marked, pages, err)
	}
	t.Logf("2048 rows marked in %s across %d bounded commits (production synchronous FULL)", elapsed, pages)
	if marked, err := b.markPhoneRemoval(v, nil); err != nil || marked != 0 {
		t.Fatal("replay rewrote marks", marked, err)
	}
}

func TestPhoneDeletedLIDCopyAndCollision(t *testing.T) {
	for _, which := range []string{"copy", "lid", "phone", "both"} {
		t.Run(which, func(t *testing.T) {
			store := newTestMessageStore(t)
			stamp := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
			later := stamp.Add(time.Hour)
			for _, chat := range []string{"111@lid", "222@s.whatsapp.net"} {
				if which == "copy" && chat == "222@s.whatsapp.net" {
					continue
				}
				if err := store.StoreChat(chat, "Alice", stamp); err != nil {
					t.Fatal(err)
				}
				message := storedMessage{ID: "MARKED", ChatJID: chat, Timestamp: stamp, Content: "kept"}
				if (chat == "111@lid" && which != "phone") || (chat == "222@s.whatsapp.net" && (which == "phone" || which == "both")) {
					message.PhoneDeletedAt = &stamp
					if chat == "222@s.whatsapp.net" {
						message.PhoneDeletedAt = &later
					}
				}
				if err := store.StoreMessage(message); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := store.MigrateLegacyLIDChatsToPhoneJIDs(lidCollisionMapping(t), testLogger()); err != nil {
					t.Fatal(err)
				}
			}
			want := dbTime(stamp)
			if which == "phone" || which == "both" {
				want = dbTime(later)
			}
			var got string
			if err := store.db.QueryRow("SELECT CAST(phone_deleted_at AS TEXT) FROM messages WHERE id='MARKED' AND chat_jid='222@s.whatsapp.net'").Scan(&got); err != nil || got != want {
				t.Fatal(got, want, err)
			}
		})
	}
}

func TestPhoneDeletedForMeIdentity(t *testing.T) {
	stamp := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	pn := types.NewJID("5511999999999", types.DefaultUserServer)
	alt := types.NewJID("551199999999", types.DefaultUserServer)
	lid := types.NewJID("111", types.HiddenUserServer)
	group := types.NewJID("120363000000000001", types.GroupServer)
	for _, tc := range []struct {
		name, chat, sender, server string
		own                        any
		eventChat, eventSender     types.JID
		eventOwn, want             bool
	}{
		{"phone to lid", lid.String(), "111", "lid", false, pn, pn, false, true},
		{"lid to phone", pn.String(), pn.User, pn.Server, false, lid, lid, false, true},
		{"ninth digit", alt.String(), pn.User, pn.Server, false, lid, lid, false, true},
		{"group sender twin", group.String(), alt.User, alt.Server, false, group, lid, false, true},
		{"group namespace mismatch", group.String(), pn.User, "lid", false, group, pn, false, true},
		{"group different sender metadata", group.String(), "333", "s.whatsapp.net", false, group, pn, false, true},
		{"wrong direction", pn.String(), pn.User, pn.Server, true, pn, pn, false, false},
		{"unknown sender", group.String(), "", "", false, group, pn, false, true},
		{"unknown direction", pn.String(), "", "", nil, pn, pn, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := newTestMessageStore(t)
			log := &recordingLogger{}
			b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: pn}, lidByPN: map[types.JID]types.JID{pn: lid}}), ms, log)
			b.phoneRemovalAdmissionTimeout = time.Minute
			for _, jid := range []string{tc.chat, "444@s.whatsapp.net"} {
				if err := ms.StoreChat(jid, "Alice", stamp); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ms.db.Exec("INSERT INTO messages(id,chat_jid,content,sender,sender_server,is_from_me) VALUES ('MARK',?,'preserved',?,?,?)", tc.chat, tc.sender, tc.server, tc.own); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec("INSERT INTO messages(id,chat_jid,content) VALUES ('MARK','444@s.whatsapp.net','other')"); err != nil {
				t.Fatal(err)
			}
			done := phoneDeletionCompletion(b)
			b.handleEvent(&events.DeleteForMe{ChatJID: tc.eventChat, SenderJID: tc.eventSender, IsFromMe: tc.eventOwn, MessageID: "MARK", Timestamp: stamp}, nil)
			<-done
			var marked, revoked any
			var content string
			if err := ms.db.QueryRow("SELECT phone_deleted_at,deleted_at,content FROM messages WHERE id='MARK' AND chat_jid=?", tc.chat).Scan(&marked, &revoked, &content); err != nil {
				t.Fatal(err)
			}
			if (marked != nil) != tc.want || revoked != nil || content != "preserved" {
				t.Fatal(marked, revoked, content)
			}
			var count int
			if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE chat_jid='444@s.whatsapp.net' AND phone_deleted_at IS NOT NULL").Scan(&count); err != nil || count != 0 {
				t.Fatal(count, err)
			}
			if strings.Contains(log.String(), "[INFO]") || strings.Contains(log.String(), "preserved") {
				t.Fatal(log.String())
			}
		})
	}
}

func TestPhoneDeletedChatRangeAndReplay(t *testing.T) {
	for _, kind := range []string{"delete_chat", "clear_chat"} {
		for _, which := range []string{"range", "live_no_range", "replay_no_range", "replay_range"} {
			t.Run(kind+"/"+which, func(t *testing.T) {
				ms := newTestMessageStore(t)
				log := &recordingLogger{}
				b := testBridge(t, nil, ms, log)
				b.phoneRemovalAdmissionTimeout = time.Minute
				at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
				chat := types.NewJID("222", types.DefaultUserServer)
				if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
					t.Fatal(err)
				}
				for i, stamp := range []time.Time{at.Add(-time.Second), at, at.Add(time.Second)} {
					if _, err := ms.db.Exec("INSERT INTO messages(id,chat_jid,timestamp,content) VALUES (?,?,?,'keep')", fmt.Sprint(i), chat.String(), dbTime(stamp)); err != nil {
						t.Fatal(err)
					}
				}
				replay := strings.HasPrefix(which, "replay")
				var r *waSyncAction.SyncActionMessageRange
				if strings.HasSuffix(which, "range") && !strings.Contains(which, "no_range") {
					seconds := at.Unix()
					r = &waSyncAction.SyncActionMessageRange{LastMessageTimestamp: &seconds}
				}
				done := make(chan struct{}, 2)
				b.phoneRemovalProcessed = func() { done <- struct{}{} }
				emit := func() {
					if kind == "delete_chat" {
						b.handleEvent(&events.DeleteChat{JID: chat, Timestamp: at, FromFullSync: replay, Action: &waSyncAction.DeleteChatAction{MessageRange: r}}, nil)
					} else {
						b.handleEvent(&events.ClearChat{JID: chat, Timestamp: at, FromFullSync: replay, Action: &waSyncAction.ClearChatAction{MessageRange: r}}, nil)
					}
					if !replay || r != nil {
						<-done
					}
				}
				emit()
				emit()
				want := 2
				if replay && r == nil {
					want = 0
				}
				var count int
				if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL AND deleted_at IS NULL AND content='keep'").Scan(&count); err != nil || count != want {
					t.Fatal(count, want, err)
				}
				var tooNew int
				if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE id='2' AND phone_deleted_at IS NOT NULL").Scan(&tooNew); err != nil || tooNew != 0 {
					t.Fatal(tooNew, err)
				}
				if replay {
					if strings.Contains(log.String(), "[INFO]") || b.metrics.phoneDeleteChat.Load()+b.metrics.phoneClearChat.Load() != 0 {
						t.Fatal(log.String())
					}
				} else if !strings.Contains(log.String(), "marked=2") || !strings.Contains(log.String(), "marked=0") || strings.Contains(log.String(), "keep") {
					t.Fatal(log.String())
				}
			})
		}
	}
}

func TestPhoneDeletedEchoAndPolicy(t *testing.T) {
	for _, outcome := range []string{"accepted", "uncertain", "inflight_uncertain", "replay", "uncertain_replay"} {
		t.Run(outcome, func(t *testing.T) {
			ms := newTestMessageStore(t)
			log := &recordingLogger{}
			b := testBridge(t, newTestClient(nil), ms, log)
			b.phoneRemovalAdmissionTimeout = time.Minute
			at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
			chat := types.NewJID("222", types.DefaultUserServer)
			if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec("INSERT INTO messages(id,chat_jid,is_from_me,content) VALUES ('MARK',?,0,'keep')", chat.String()); err != nil {
				t.Fatal(err)
			}
			// Inbound archive bookkeeping is independent of these REST policies.
			t.Setenv("WHATSAPP_READ_ONLY", "true")
			t.Setenv("WHATSAPP_DENY_TOOLS", "delete_messages_for_me")
			t.Setenv("WHATSAPP_ALLOWED_CHATS", "333@s.whatsapp.net")
			b.ReadOnly, _ = parseReadOnly("true")
			b.Tools, _ = newToolPolicy("", "delete_messages_for_me,delete_chat")
			b.Policy = b.runtimeChatPolicy(loadChatPolicy())
			if !b.ReadOnly.enabled || b.Tools.allowsTool("delete_messages_for_me") || b.Policy.effective(b.ctx).Allows(chat.String()) {
				t.Fatal("test policies are not active")
			}
			done := phoneDeletionCompletion(b)
			b.Connected = func() bool { return true }
			emit := func() {
				b.handleEvent(&events.DeleteForMe{ChatJID: chat, MessageID: "MARK", Timestamp: at, FromFullSync: strings.Contains(outcome, "replay")}, nil)
			}
			if outcome != "replay" {
				b.SendAppState = func(context.Context, appstate.PatchInfo) error {
					if outcome == "inflight_uncertain" {
						emit()
					}
					if outcome != "accepted" {
						return context.DeadlineExceeded
					}
					return nil
				}
				_ = b.sendRemovalAppState(context.Background(), appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteMessageForMe, chat.String(), "MARK"}}}})
			}
			if outcome != "inflight_uncertain" {
				emit()
			}
			if outcome != "accepted" {
				<-done
			}
			var count int
			if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL AND deleted_at IS NULL AND content='keep'").Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 1
			if outcome == "accepted" {
				want = 0
			}
			if count != want {
				t.Fatal(count, want, log.String())
			}
			wantMetric := int64(1)
			if outcome == "accepted" || strings.Contains(outcome, "replay") {
				wantMetric = 0
			}
			if b.metrics.phoneDeleteForMe.Load() != wantMetric {
				t.Fatal(b.metrics.phoneDeleteForMe.Load(), wantMetric, log.String())
			}
		})
	}
}

func TestPhoneDeletedChatEcho(t *testing.T) {
	for _, outcome := range []string{"accepted", "uncertain", "replay"} {
		t.Run(outcome, func(t *testing.T) {
			ms := newTestMessageStore(t)
			b := testBridge(t, newTestClient(nil), ms, testLogger())
			b.phoneRemovalAdmissionTimeout = time.Minute
			at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
			chat := types.NewJID("222", types.DefaultUserServer)
			if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
				t.Fatal(err)
			}
			if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
				t.Fatal(err)
			}
			b.Connected = func() bool { return true }
			b.SendAppState = func(context.Context, appstate.PatchInfo) error {
				if outcome == "uncertain" {
					return context.DeadlineExceeded
				}
				return nil
			}
			if outcome != "replay" {
				_ = b.sendRemovalAppState(context.Background(), appstate.PatchInfo{Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}}})
			}
			done := make(chan struct{})
			b.phoneRemovalProcessed = func() { close(done) }
			seconds := at.Unix()
			b.handleEvent(&events.DeleteChat{JID: chat, Timestamp: at, FromFullSync: outcome == "replay", Action: &waSyncAction.DeleteChatAction{MessageRange: &waSyncAction.SyncActionMessageRange{LastMessageTimestamp: &seconds}}}, nil)
			if outcome != "accepted" {
				<-done
			}
			var marked int
			if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil {
				t.Fatal(err)
			}
			want := 1
			if outcome == "accepted" {
				want = 0
			}
			if marked != want {
				t.Fatal(marked, want)
			}
			count := int64(0)
			if outcome == "uncertain" {
				count = 1
			}
			if b.metrics.phoneDeleteChat.Load() != count {
				t.Fatal(b.metrics.phoneDeleteChat.Load(), count)
			}
		})
	}
}

func TestPhoneDeletedWorkerReturnsBeforeMarking(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	chat := types.NewJID("222", types.DefaultUserServer)
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	entered, release, returned, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	b.phoneDeletionBeforeBatch = func(int) { close(entered); <-release }
	b.phoneRemovalProcessed = func() { close(done) }
	go func() { b.handleEvent(&events.ClearChat{JID: chat, Timestamp: at}, nil); close(returned) }()
	select {
	case <-entered:
	case <-done:
		t.Fatal("marking worker found no batch")
	}
	// Completion is observed while the worker is explicitly blocked, rather
	// than asserting a guessed latency for the database or scheduler.
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("event handler waited for the marking worker")
	}
	close(release)
	<-done
}

func TestPhoneDeletedBatchRetriesBusy(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Close() }()
	ms.db.SetMaxOpenConns(1)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	chat := types.NewJID("222", types.DefaultUserServer)
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec("PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	// A separate writer holds a real SQLite write lock after the page has been
	// drained; the retry hook releases it instead of sleeping for a duration.
	other, err := openMessagesDB(storePath("messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	var lock *sql.Tx
	b.phoneDeletionBeforeBatch = func(int) {
		lock, err = other.Begin()
		if err == nil {
			_, err = lock.Exec("UPDATE messages SET content='kept' WHERE id='MARK'")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	retries := 0
	b.storeRetryWait = func(time.Duration) bool {
		retries++
		if err := lock.Commit(); err != nil {
			t.Fatal(err)
		}
		return true
	}
	marked, err := b.markPhoneRemoval(phoneRemovalObservation{kind: "clear_chat", chat: chat, at: at, bound: at}, nil)
	if err != nil || marked != 1 || retries != 1 {
		t.Fatal(marked, retries, err)
	}
}

func TestPhoneDeletedChatAliases(t *testing.T) {
	ms := newTestMessageStore(t)
	lid := types.NewJID("111", types.HiddenUserServer)
	pn := types.NewJID("5511999999999", types.DefaultUserServer)
	alt := types.NewJID("551199999999", types.DefaultUserServer)
	b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: pn}, lidByPN: map[types.JID]types.JID{pn: lid}}), ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	for _, chat := range []types.JID{pn, alt} {
		if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
			t.Fatal(err)
		}
		if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
			t.Fatal(err)
		}
	}
	// The first alias (the wire LID) has no rows: draining an empty alias must
	// still continue to both phone spellings.
	marked, err := b.markPhoneRemoval(phoneRemovalObservation{kind: "clear_chat", wireChat: lid, chat: pn, at: at, bound: at}, b.currentClient())
	if err != nil || marked != 2 {
		t.Fatal(marked, err)
	}
}

func TestPhoneDeletedOwnGroupSender(t *testing.T) {
	for _, sender := range []string{"5511999999999@s.whatsapp.net", "111@lid", "333@s.whatsapp.net"} {
		t.Run(sender, func(t *testing.T) {
			ms := newTestMessageStore(t)
			self := types.NewJID("5511999999999", types.DefaultUserServer)
			lid := types.NewJID("111", types.HiddenUserServer)
			client := newTestClientWithSelf(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: self}, lidByPN: map[types.JID]types.JID{self: lid}}, self)
			b := testBridge(t, client, ms, testLogger())
			b.phoneRemovalAdmissionTimeout = time.Minute
			at := time.Now()
			group := types.NewJID("120363000000000001", types.GroupServer)
			if err := ms.StoreChat(group.String(), "Group", at); err != nil {
				t.Fatal(err)
			}
			if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: group.String(), Sender: sender, IsFromMe: true, Timestamp: at, Content: "keep"}); err != nil {
				t.Fatal(err)
			}
			done := phoneDeletionCompletion(b)
			b.handleEvent(&events.DeleteForMe{ChatJID: group, MessageID: "MARK", IsFromMe: true, Timestamp: at}, nil)
			<-done
			var count int
			if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&count); err != nil {
				t.Fatal(err)
			}
			want := 1
			if count != want {
				t.Fatal(count, want)
			}
		})
	}
}

func TestPhoneDeletedZeroAnchor(t *testing.T) {
	at := time.Now()
	for _, seconds := range []int64{0, -1} {
		r := &waSyncAction.SyncActionMessageRange{LastMessageTimestamp: &seconds}
		if got := phoneRemovalBound(r, at, at, false); !got.Equal(at) {
			t.Fatal(got)
		}
		if got := phoneRemovalBound(r, at, at, true); !got.IsZero() {
			t.Fatal(got)
		}
	}
}

func TestPhoneDeletedForMeWithoutSenderMap(t *testing.T) {
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprint(own), func(t *testing.T) {
			ms := newTestMessageStore(t)
			b := testBridge(t, nil, ms, testLogger())
			b.phoneRemovalAdmissionTimeout = time.Minute
			at := time.Now()
			group := types.NewJID("120363000000000001", types.GroupServer)
			if err := ms.StoreChat(group.String(), "Group", at); err != nil {
				t.Fatal(err)
			}
			if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: group.String(), Sender: "111@lid", IsFromMe: own, Timestamp: at, Content: "keep"}); err != nil {
				t.Fatal(err)
			}
			done := phoneDeletionCompletion(b)
			b.handleEvent(&events.DeleteForMe{ChatJID: group, MessageID: "MARK", SenderJID: types.NewJID("222", types.DefaultUserServer), IsFromMe: own, Timestamp: at}, nil)
			<-done
			var count int
			if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&count); err != nil || count != 1 {
				t.Fatal(count, err)
			}
		})
	}
}

func TestPhoneDeletedFutureAnchorlessEventStopsAtAdmission(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	now := time.Now().Truncate(time.Second)
	b.phoneRemovalNow = func() time.Time { return now }
	chat := types.NewJID("222", types.DefaultUserServer)
	if err := ms.StoreChat(chat.String(), "Alice", now); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := ms.StoreMessage(storedMessage{ID: fmt.Sprint(i), ChatJID: chat.String(), Timestamp: now.Add(time.Duration(i) * time.Second), Content: "keep"}); err != nil {
			t.Fatal(err)
		}
	}
	done := phoneDeletionCompletion(b)
	b.handleEvent(&events.ClearChat{JID: chat, Timestamp: now.Add(time.Hour)}, nil)
	<-done
	var marked int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 1 {
		t.Fatal(marked, err)
	}
}

func phoneDeletionCompletion(b *Bridge) <-chan struct{} {
	done := make(chan struct{}, 8)
	b.phoneRemovalProcessed = func() { done <- struct{}{} }
	return done
}

func TestPhoneDeletedBurstDoesNotBlockReceipts(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	b.phoneDeletionBatchSize = 8
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b.phoneDeletionAfterBatch = func() { once.Do(func() { close(entered); <-release }) }
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	completed := make(chan struct{}, 129)
	b.phoneRemovalProcessed = func() { completed <- struct{}{} }
	emit := func(i int) {
		chat := types.NewJID(fmt.Sprint(1000+i), types.DefaultUserServer)
		if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
			t.Fatal(err)
		}
		if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep", IsFromMe: true}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if _, err := ms.db.Exec(`WITH RECURSIVE batch(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM batch WHERE n<2047)
 INSERT INTO messages(id,chat_jid,timestamp,is_from_me,content) SELECT printf('LARGE%04d',n),?,?,1,'keep' FROM batch`, chat.String(), dbTime(at)); err != nil {
				t.Fatal(err)
			}
		}
		b.handleEvent(&events.ClearChat{JID: chat, Timestamp: at}, nil)
	}
	emit(0)
	<-entered
	for i := 1; i <= 128; i++ {
		emit(i)
	}
	if b.metrics.phoneClearChat.Load() != 129 {
		t.Fatal("observations lost", b.metrics.phoneClearChat.Load())
	}
	var pending int
	if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&pending); err != nil || pending != 129 {
		t.Fatal(pending, err)
	}
	// The large removal is paused after its first committed batch. Receipt
	// progress must use its own worker and complete before that gate is released.
	receiptDone := make(chan struct{})
	b.peerReceiptProcessed = func() { close(receiptDone) }
	chat := types.NewJID("1000", types.DefaultUserServer)
	b.queuePeerReceipt(&events.Receipt{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, MessageIDs: []types.MessageID{"MARK"}, Timestamp: at, Type: types.ReceiptTypeRead})
	<-receiptDone
	var receipts int
	if err := ms.db.QueryRow("SELECT count(*) FROM message_receipts").Scan(&receipts); err != nil || receipts != 1 {
		t.Fatal(receipts, err)
	}
	close(release)
	for range 129 {
		<-completed
	}
	var marked int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 2176 {
		t.Fatal(marked, err)
	}
	if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&pending); err != nil || pending != 0 {
		t.Fatal(pending, err)
	}
}

func TestPhoneDeletedResumesAfterRestart(t *testing.T) {
	ms := newTestMessageStore(t)
	ms.db.SetMaxOpenConns(1)
	log := &recordingLogger{}
	b := testBridge(t, nil, ms, log)
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	chat := types.NewJID("222", types.DefaultUserServer)
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		if err := ms.StoreMessage(storedMessage{ID: fmt.Sprint(i), ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
			t.Fatal(err)
		}
	}
	b.phoneDeletionBatchSize = 7
	b.phoneDeletionBeforeBatch = func(int) {
		if ms.db.Stats().InUse != 0 {
			t.Error("cursor not drained")
		}
	}
	b.phoneDeletionAfterBatch = func() { b.cancel() }
	b.handleEvent(&events.ClearChat{JID: chat, Timestamp: at}, nil)
	b.phoneRemovalWait.Wait()
	var partial, count int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&partial); err != nil || partial != 7 {
		t.Fatal(partial, err)
	}
	if strings.Contains(log.String(), "Phone removal complete:") {
		t.Fatal("partial work reported complete", log.String())
	}
	if err := ms.db.QueryRow("SELECT marked FROM pending_phone_removals").Scan(&count); err != nil || count != 7 {
		t.Fatal(count, err)
	}
	// A new Bridge starts against the same real archive; the original SDK client
	// is intentionally gone. No replay event or timer is needed to resume.
	nextLog := &recordingLogger{}
	next := testBridge(t, newTestClient(nil), ms, nextLog)
	next.phoneRemovalAdmissionTimeout = time.Minute
	done := phoneDeletionCompletion(next)
	next.startPhoneRemovalWorker()
	<-done
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&count); err != nil || count != 100 {
		t.Fatal(count, err)
	}
	if !strings.Contains(nextLog.String(), "marked=100") {
		t.Fatal(nextLog.String())
	}
	if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestPhoneDeletedPendingBoundWidens(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	chat := types.NewJID("222", types.DefaultUserServer)
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := ms.StoreMessage(storedMessage{ID: fmt.Sprint(i), ChatJID: chat.String(), Timestamp: at.Add(time.Duration(i) * time.Second), Content: "keep"}); err != nil {
			t.Fatal(err)
		}
	}
	v := phoneRemovalObservation{kind: "clear_chat", wireChat: chat, chat: chat, at: at, bound: at, origin: "phone"}
	if err := b.enqueuePhoneRemoval(v); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	b.phoneDeletionAfterBatch = func() {
		once.Do(func() {
			v.bound = at.Add(time.Second)
			v.at = v.bound
			if err := b.enqueuePhoneRemoval(v); err != nil {
				t.Error(err)
			}
		})
	}
	done := phoneDeletionCompletion(b)
	b.startPhoneRemovalWorker()
	<-done
	var marked int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 2 {
		t.Fatal(marked, err)
	}
}

func TestPhoneDeletedCompletionReadsUnderWriterLock(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Close() }()
	if err := ms.db.Close(); err != nil {
		t.Fatal(err)
	}
	// Even a deferred connection must acquire its writer before reading the
	// completion count; the normal production opener already uses immediate.
	ms.db, err = openMessagesDBWithOptions(messagesDBPath(), sqliteWriterOptions)
	if err != nil {
		t.Fatal(err)
	}
	other, err := openMessagesDBWithOptions(messagesDBPath(), sqliteWriterOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	other.SetMaxOpenConns(1)
	if _, err := other.Exec("PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	log := &recordingLogger{}
	b := testBridge(t, nil, ms, log)
	b.phoneRemovalAdmissionTimeout = time.Minute
	chat := types.NewJID("222", types.DefaultUserServer)
	at := time.Now()
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "clear_chat", wireChat: chat, at: at, bound: at}); err != nil {
		t.Fatal(err)
	}
	reads := 0
	b.phoneRemovalCompletionRead = func() {
		reads++
		_, err := other.Exec("INSERT INTO chats(jid) VALUES ('333@s.whatsapp.net')")
		if !isBusyError(err) {
			t.Errorf("another writer committed between completion read and commit: %v", err)
		}
	}
	if worked, err := b.drainPhoneRemoval(); err != nil || !worked || reads != 1 {
		t.Fatal(worked, reads, err)
	}
	if b.metrics.storeFailures.Load() != 0 || !strings.Contains(log.String(), "marked=1") {
		t.Fatal(log.String())
	}
}

func TestPhoneDeletedAdmissionBusyIsObserved(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Close() }()
	log := &recordingLogger{}
	b := testBridge(t, nil, ms, log)
	b.phoneRemovalAdmissionTimeout = time.Millisecond
	other, err := openMessagesDB(storePath("messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec("INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net')"); err != nil {
		t.Fatal(err)
	}
	b.storeRetryWait = func(time.Duration) bool { t.Error("event dispatch slept in retry"); return false }
	b.handleEvent(&events.ClearChat{JID: types.NewJID("222", types.DefaultUserServer), Timestamp: time.Now()}, nil)
	if b.metrics.phoneClearChat.Load() != 1 || b.metrics.storeFailures.Load() != 1 || !strings.Contains(log.String(), "[ERROR] Phone removal mark was not queued") || strings.Contains(log.String(), "complete:") {
		t.Fatal(log.String())
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestPhoneDeletedBusyWorkRemainsPending(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Close() }()
	ms.db.SetMaxOpenConns(1)
	if _, err = ms.db.Exec("PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	log := &recordingLogger{}
	b := testBridge(t, nil, ms, log)
	b.phoneRemovalAdmissionTimeout = time.Minute
	b.StoreRetryDelays = nil
	at := time.Now()
	chat := types.NewJID("222", types.DefaultUserServer)
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	v := phoneRemovalObservation{kind: "clear_chat", wireChat: chat, chat: chat, at: at, bound: at, origin: "phone"}
	if err := b.enqueuePhoneRemoval(v); err != nil {
		t.Fatal(err)
	}
	if _, err = ms.db.Exec("PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	other, err := openMessagesDB(storePath("messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec("UPDATE messages SET content='keep' WHERE id='MARK'"); err != nil {
		t.Fatal(err)
	}
	if _, err = b.drainPhoneRemoval(); err == nil || !isBusyError(err) {
		t.Fatal("expected busy", err)
	}
	if strings.Contains(log.String(), "complete:") {
		t.Fatal(log.String())
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	done := phoneDeletionCompletion(b)
	b.startPhoneRemovalWorker()
	<-done
	var marked int
	if err = ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 1 {
		t.Fatal(marked, err)
	}
}

func TestPhoneDeletedForMeDispatchDoesNotReadLIDStore(t *testing.T) {
	ms := newTestMessageStore(t)
	lids := &gatedReceiptLIDs{entered: make(chan struct{}, 8), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(lids.release) }) }
	defer release()
	b := testBridge(t, newTestClient(lids), ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	pn := types.NewJID("5511999999999", types.DefaultUserServer)
	if err := ms.StoreChat(pn.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: pn.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	done := phoneDeletionCompletion(b)
	returned := make(chan struct{})
	go func() {
		b.handleEvent(&events.DeleteForMe{ChatJID: types.NewJID("111", types.HiddenUserServer), MessageID: "MARK", Timestamp: at}, nil)
		close(returned)
	}()
	<-lids.entered
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("event dispatch blocked on a local LID lookup")
	}
	// The worker alone is waiting on this lookup. Release it explicitly so the
	// mark completes before inspecting SQLite or ending the test.
	release()
	<-done
	var marked int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 1 {
		t.Fatal(marked, err)
	}
}

func TestPhoneDeletedAdmissionDuringWorkerCommits(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	chat := types.NewJID("222", types.DefaultUserServer)
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		if err := ms.StoreMessage(storedMessage{ID: fmt.Sprint(i), ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
			t.Fatal(err)
		}
	}
	committed := make(chan struct{}, 200)
	done := make(chan struct{}, 200)
	b.phoneDeletionAfterBatch = func() {
		committed <- struct{}{}
	}
	b.phoneRemovalProcessed = func() { done <- struct{}{} }
	emit := func(i int) {
		b.handleEvent(&events.DeleteForMe{ChatJID: chat, MessageID: fmt.Sprint(i), Timestamp: at}, nil)
	}
	emit(0)
	// Each emission follows a real commit signal. Admission can overlap the
	// worker's completion transaction without asserting a scheduler race.
	for i := 1; i < 200; i++ {
		<-committed
		emit(i)
	}
	for range 200 {
		<-done
	}
	var marked int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 200 {
		t.Fatal(marked, err)
	}
	if b.metrics.storeFailures.Load() != 0 {
		t.Fatal("lost admission", b.metrics.storeFailures.Load())
	}
}

func TestPhoneDeletedCompletedJobIsNotReplayed(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	chat := types.NewJID("222", types.DefaultUserServer)
	at := time.Now()
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "delete_for_me", wireChat: chat, id: "LATE", at: at}); err != nil {
		t.Fatal(err)
	}
	if worked, err := b.drainPhoneRemoval(); err != nil || !worked {
		t.Fatal(worked, err)
	}
	var pending int
	if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&pending); err != nil || pending != 0 {
		t.Fatal(pending, err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "LATE", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	b.handleEvent(&events.OfflineSyncCompleted{}, nil)
	if worked, err := b.drainPhoneRemoval(); err != nil || worked {
		t.Fatal(worked, err)
	}
	var marked int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 0 {
		t.Fatal(marked, err)
	}
}

func TestPhoneDeletedFailedJobDoesNotBlockFollowing(t *testing.T) {
	ms := newTestMessageStore(t)
	log := &recordingLogger{}
	b := testBridge(t, nil, ms, log)
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now().Truncate(time.Second)
	var clock atomic.Int64
	clock.Store(at.Unix())
	b.phoneRemovalNow = func() time.Time { return time.Unix(clock.Load(), 0) }
	for _, user := range []string{"111", "222"} {
		chat := types.NewJID(user, types.DefaultUserServer)
		if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
			t.Fatal(err)
		}
		if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
			t.Fatal(err)
		}
		if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "clear_chat", wireChat: chat, at: at, bound: at}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ms.db.Exec("UPDATE pending_phone_removals SET observed_at='invalid' WHERE chat_jid='111@s.whatsapp.net'"); err != nil {
		t.Fatal(err)
	}
	if worked, err := b.drainPhoneRemoval(); err != nil || !worked {
		t.Fatal(worked, err)
	}
	if worked, err := b.drainPhoneRemoval(); err != nil || !worked {
		t.Fatal("following job blocked", worked, err)
	}
	if worked, err := b.drainPhoneRemoval(); err != nil || worked {
		t.Fatal("failed job retried without deadline", worked, err)
	}
	if strings.Count(log.String(), "job deferred") != 1 {
		t.Fatal(log.String())
	}
	var marked int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL AND chat_jid='222@s.whatsapp.net'").Scan(&marked); err != nil || marked != 1 {
		t.Fatal(marked, err)
	}
	for attempt := range 8 {
		var deadline string
		if err := ms.db.QueryRow("SELECT CAST(retry_at AS TEXT) FROM pending_phone_removals").Scan(&deadline); err != nil {
			t.Fatal(err)
		}
		due, err := parseDBTime(deadline)
		if err != nil {
			t.Fatal(err)
		}
		delay := due.Sub(b.phoneRemovalTime())
		if delay != phoneRemovalBackoff(attempt) {
			t.Fatal(attempt, delay)
		}
		clock.Store(due.Unix())
		if worked, err := b.drainPhoneRemoval(); err != nil || !worked {
			t.Fatal(worked, err)
		}
	}
	if phoneRemovalBackoff(100) != time.Minute {
		t.Fatal("retry cap not held")
	}
}

func TestPhoneDeletedOldPendingJobAttemptedAfterRestart(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	chat := types.NewJID("222", types.DefaultUserServer)
	at := time.Now().Add(-72 * time.Hour)
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "OLD", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "delete_for_me", wireChat: chat, id: "OLD", at: at}); err != nil {
		t.Fatal(err)
	}
	// Even a job that failed in an earlier process gets a fresh attempt here.
	if _, err := ms.db.Exec("UPDATE pending_phone_removals SET failures=?,retry_at=?", phoneRemovalMaxFailures-1, dbTime(at)); err != nil {
		t.Fatal(err)
	}
	b.cancel()
	next := testBridge(t, nil, ms, testLogger())
	next.phoneRemovalAdmissionTimeout = time.Minute
	done := phoneDeletionCompletion(next)
	next.startPhoneRemovalWorker()
	<-done
	var marked, pending int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 1 {
		t.Fatal(marked, err)
	}
	if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&pending); err != nil || pending != 0 || next.metrics.storeFailures.Load() != 0 {
		t.Fatal(pending, err)
	}
}

func TestPhoneDeletedUnfinishableJobAbandonedAfterAttempts(t *testing.T) {
	for _, broken := range []string{"observed_at", "bound", "lookup"} {
		t.Run(broken, func(t *testing.T) {
			ms := newTestMessageStore(t)
			log := &recordingLogger{}
			client := newTestClient(nil)
			if broken == "lookup" {
				client = newTestClient(&removalAliasFailure{failure: fmt.Errorf("local lookup unavailable")})
			}
			b := testBridge(t, client, ms, log)
			b.phoneRemovalAdmissionTimeout = time.Minute
			now := time.Now().Truncate(time.Second)
			b.phoneRemovalNow = func() time.Time { return now }
			chat := types.NewJID("111", types.HiddenUserServer)
			if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "clear_chat", wireChat: chat, at: now, bound: now}); err != nil {
				t.Fatal(err)
			}
			if broken != "lookup" {
				query := "UPDATE pending_phone_removals SET observed_at='invalid'"
				if broken == "bound" {
					query = "UPDATE pending_phone_removals SET bound='invalid'"
				}
				if _, err := ms.db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := range phoneRemovalMaxFailures {
				if worked, err := b.drainPhoneRemoval(); err != nil || !worked {
					t.Fatal(attempt, worked, err)
				}
				var pending int
				if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&pending); err != nil {
					t.Fatal(err)
				}
				if want := 1; attempt == phoneRemovalMaxFailures-1 {
					if pending != 0 {
						t.Fatal("failed job not abandoned", pending)
					}
				} else if pending != want {
					t.Fatal("job abandoned early", attempt, pending)
				}
				now = now.Add(time.Minute)
			}
			if worked, err := b.drainPhoneRemoval(); err != nil || worked {
				t.Fatal(worked, err)
			}
			if strings.Count(log.String(), "[ERROR] Phone removal mark abandoned after 16 failed attempts: kind=clear_chat chat=111@lid") != 1 || b.metrics.storeFailures.Load() != 1 {
				t.Fatal(log.String())
			}
		})
	}
}

func TestPhoneDeletedObservationAndCompletionShareWireIdentity(t *testing.T) {
	ms := newTestMessageStore(t)
	log := &recordingLogger{}
	pn, lid := types.NewJID("222", types.DefaultUserServer), types.NewJID("111", types.HiddenUserServer)
	b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: pn}, lidByPN: map[types.JID]types.JID{pn: lid}}), ms, log)
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	if err := ms.StoreChat(pn.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: pn.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	done := phoneDeletionCompletion(b)
	b.handleEvent(&events.ClearChat{JID: lid, Timestamp: at}, nil)
	<-done
	if !strings.Contains(log.String(), "Phone removal: kind=clear_chat chat=111@lid") || !strings.Contains(log.String(), "chat=222@s.whatsapp.net wire_chat=111@lid marked=1") {
		t.Fatal(log.String())
	}
}

func TestPhoneDeletedAccountTransitions(t *testing.T) {
	for _, transition := range []string{"logged_out", "different_account", "unknown_replacement", "same_account"} {
		t.Run(transition, func(t *testing.T) {
			ms := newTestMessageStore(t)
			old := newTestClient(nil)
			owner := types.NewJID("222", types.DefaultUserServer)
			old.Store.ID = &owner
			b := testBridge(t, old, ms, testLogger())
			b.phoneRemovalAdmissionTimeout = time.Minute
			chat := types.NewJID("333", types.DefaultUserServer)
			at := time.Now()
			if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
				t.Fatal(err)
			}
			if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "delete_for_me", wireChat: chat, id: "MARK", at: at}); err != nil {
				t.Fatal(err)
			}
			next := newTestClient(nil)
			if transition != "unknown_replacement" {
				id := types.NewJID("444", types.DefaultUserServer)
				if transition == "same_account" {
					id = owner
				}
				next.Store.ID = &id
			}
			if transition == "logged_out" {
				b.handleEvent(&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}, nil)
			}
			b.installClient(next, true, make(chan bool, 1))
			if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
				t.Fatal(err)
			}
			worked, err := b.drainPhoneRemoval()
			want := transition == "same_account"
			if err != nil || worked != want {
				t.Fatal(worked, want, err)
			}
			var marked int
			if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || (marked == 1) != want {
				t.Fatal(marked, want, err)
			}
		})
	}
}

func TestPhoneDeletedLogoutFencesInFlightPage(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(nil), ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	chat := types.NewJID("222", types.DefaultUserServer)
	at := time.Now()
	if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "clear_chat", wireChat: chat, at: at, bound: at}); err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	b.phoneDeletionBeforeBatch = func(int) { close(entered); <-release }
	go func() { _, err := b.drainPhoneRemoval(); done <- err }()
	<-entered
	b.handleEvent(&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}, nil)
	b.installClient(newTestClient(nil), true, make(chan bool, 1))
	// Reuse of the cleared table's rowid must not revive the old in-memory page.
	if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "delete_for_me", wireChat: chat, id: "OTHER", at: at}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var marked int
	if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 0 {
		t.Fatal(marked, err)
	}
}

func TestPhoneDeletedFailedAccountClearRefusesInstallation(t *testing.T) {
	ms := newTestMessageStore(t)
	old := newTestClient(nil)
	b := testBridge(t, old, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	chat := types.NewJID("222", types.DefaultUserServer)
	at := time.Now()
	if err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "clear_chat", wireChat: chat, at: at, bound: at}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`CREATE TRIGGER refuse_phone_clear BEFORE DELETE ON pending_phone_removals BEGIN SELECT RAISE(FAIL,'fake clear failure'); END`); err != nil {
		t.Fatal(err)
	}
	next := newTestClient(nil)
	if b.installClient(next, false, make(chan bool, 1)) || b.currentClient() != old {
		t.Fatal("published another account with uncleared work")
	}
	if worked, err := b.drainPhoneRemoval(); err != nil || worked {
		t.Fatal("retired work was attempted", worked, err)
	}
	if _, err := ms.db.Exec("DROP TRIGGER refuse_phone_clear"); err != nil {
		t.Fatal(err)
	}
	if !b.installClient(next, false, make(chan bool, 1)) {
		t.Fatal("clear was not retried")
	}
	var pending int
	if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&pending); err != nil || pending != 0 {
		t.Fatal(pending, err)
	}
}

func TestPhoneDeletedAdmissionLossKeepsIDAtDebug(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Close() }()
	log := &recordingLogger{}
	b := testBridge(t, nil, ms, log)
	b.phoneRemovalAdmissionTimeout = time.Millisecond
	other, err := openMessagesDB(storePath("messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec("INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net')"); err != nil {
		t.Fatal(err)
	}
	b.handleEvent(&events.DeleteForMe{ChatJID: types.NewJID("222", types.DefaultUserServer), MessageID: "PRIVATE-ID", Timestamp: time.Now()}, nil)
	if !strings.Contains(log.String(), "[ERROR] Phone removal mark was not queued") || !strings.Contains(log.String(), "[DEBUG] Phone removal mark lost:") {
		t.Fatal(log.String())
	}
	for _, line := range strings.Split(log.String(), "\n") {
		if !strings.Contains(line, "[DEBUG]") && strings.Contains(line, "PRIVATE-ID") {
			t.Fatal(line)
		}
	}
	if b.metrics.storeFailures.Load() != 1 || b.metrics.phoneDeleteForMe.Load() != 1 {
		t.Fatal("loss/observation counts", log.String())
	}
}

func TestPhoneDeletedAdmissionRestoresWriterBusyTimeout(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprint(refused), func(t *testing.T) {
			ms := newTestMessageStore(t)
			ms.db.SetMaxOpenConns(1)
			b := testBridge(t, nil, ms, testLogger())
			b.phoneRemovalAdmissionTimeout = time.Minute
			if refused {
				if _, err := ms.db.Exec(`CREATE TRIGGER refuse_phone_admission BEFORE INSERT ON pending_phone_removals BEGIN SELECT RAISE(FAIL,'fake admission failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			chat := types.NewJID("222", types.DefaultUserServer)
			at := time.Now()
			err := b.enqueuePhoneRemoval(phoneRemovalObservation{kind: "clear_chat", wireChat: chat, at: at, bound: at})
			if (err != nil) != refused {
				t.Fatal(refused, err)
			}
			var timeout string
			if err := ms.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != sqliteBusyTimeoutMillis {
				t.Fatal("pooled writer timeout was not restored", timeout, err)
			}
		})
	}
}

func TestAcceptedOwnDeletionMarksCleanupRemainder(t *testing.T) {
	for _, kind := range []string{"delete_for_me", "delete_chat"} {
		t.Run(kind, func(t *testing.T) {
			ms := newTestMessageStore(t)
			at := time.Now()
			chat := types.NewJID("222", types.DefaultUserServer)
			if err := ms.StoreChat(chat.String(), "Alice", at); err != nil {
				t.Fatal(err)
			}
			if err := ms.StoreMessage(storedMessage{ID: "MARK", ChatJID: chat.String(), Timestamp: at, Content: "keep"}); err != nil {
				t.Fatal(err)
			}
			log := &recordingLogger{}
			b := testBridge(t, newTestClient(nil), ms, log)
			b.phoneRemovalAdmissionTimeout = time.Minute
			b.Connected = func() bool { return true }
			b.SendAppState = func(context.Context, appstate.PatchInfo) error {
				if kind == "delete_for_me" {
					b.handleEvent(&events.DeleteForMe{ChatJID: chat, MessageID: "MARK", Timestamp: at}, nil)
				} else {
					b.handleEvent(&events.DeleteChat{JID: chat, Timestamp: at}, nil)
				}
				return nil
			}
			done := phoneDeletionCompletion(b)
			deps := chatDeleteDepsFor(ms, b.sendRemovalAppState, nil)
			deps.resolve = func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) }
			deps.twin = func(context.Context, types.JID) (types.JID, error) { return types.EmptyJID, nil }
			deps.sendRemoval = b.sendRemovalAppState
			rec := httptest.NewRecorder()
			// The accepted request exhausts its local cleanup context before its first
			// write. The wrappers must still queue marks after that cleanup returns.
			if kind == "delete_chat" {
				deps.cleanup = func(ctx context.Context, chats []string, bound time.Time) (chatDeleteCleanup, error) {
					expired, cancel := context.WithCancel(ctx)
					cancel()
					return b.deleteChatWithPhoneMarks(expired, chats, bound)
				}
				handleDeleteChat(deps)(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"chat_jid":"222@s.whatsapp.net","confirm":true}`)))
			} else {
				d := deleteForMeDeps{archiveDeps: deps.archiveDeps, cleanup: func(ctx context.Context, refs []deleteForMeRef) (chatDeleteCleanup, error) {
					expired, cancel := context.WithCancel(ctx)
					cancel()
					return b.deleteForMeWithPhoneMarks(expired, refs)
				}}
				handleDeleteForMe(d)(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"chat_jid":"222@s.whatsapp.net","message_ids":["MARK"],"confirm":true}`)))
			}
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "local_cleanup_error") {
				t.Fatal(rec.Code, rec.Body.String())
			}
			<-done
			var marked int
			if err := ms.db.QueryRow("SELECT count(*) FROM messages WHERE id='MARK' AND phone_deleted_at IS NOT NULL").Scan(&marked); err != nil || marked != 1 {
				t.Fatal(marked, err)
			}
			if b.metrics.phoneDeleteForMe.Load()+b.metrics.phoneDeleteChat.Load() != 0 || strings.Contains(log.String(), "origin=phone") {
				t.Fatal(log.String())
			}
		})
	}
}

func TestPhoneDeletedBulkOwnAdmissionIsOneStatement(t *testing.T) {
	ms := newTestMessageStore(t)
	ms.db.SetMaxOpenConns(1)
	b := testBridge(t, nil, ms, testLogger())
	b.phoneRemovalAdmissionTimeout = time.Minute
	at := time.Now()
	chat := types.NewJID("222", types.DefaultUserServer)
	var observations []phoneRemovalObservation
	for i := range 200 {
		observations = append(observations, phoneRemovalObservation{kind: "delete_for_me", id: fmt.Sprint(i), wireChat: chat, chat: chat, at: at, origin: "bridge", fullSync: true})
	}
	if err := b.enqueuePhoneRemoval(observations...); err != nil {
		t.Fatal(err)
	}
	var changed, retained int
	if err := ms.db.QueryRow("SELECT changes()").Scan(&changed); err != nil || changed != 200 {
		t.Fatal("batch was not one insert statement", changed, err)
	}
	if err := ms.db.QueryRow("SELECT count(*) FROM pending_phone_removals").Scan(&retained); err != nil || retained != 200 {
		t.Fatal(retained, err)
	}
}
