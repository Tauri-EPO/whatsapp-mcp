package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func unreadableInfo(id string, chat types.JID, stamp time.Time) types.MessageInfo {
	return types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: id, Timestamp: stamp}
}
func unreadableCount(t *testing.T, ms *MessageStore) int {
	t.Helper()
	var count int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM undecryptable_messages WHERE recovered_at IS NULL`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}
func unreadableBridge(t *testing.T, mapping *mockLIDStore) (*Bridge, *recordingLogger) {
	t.Helper()
	rec := installRecordingLogger(t)
	b := testBridge(t, newTestClient(mapping), newTestMessageStore(t), rec)
	b.UndecryptableDelay = time.Hour
	return b, rec
}

func TestUndecryptableEntryCanonicalAndIsolated(t *testing.T) {
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	for _, chat := range []types.JID{phone, lid} {
		t.Run(chat.Server, func(t *testing.T) {
			b, rec := unreadableBridge(t, &mockLIDStore{pnByLID: map[types.JID]types.JID{lid: phone}})
			stamp := time.Now().Truncate(time.Second)
			info := unreadableInfo("entry", chat, stamp)
			info.PushName = "name-must-not-be-logged"
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			var storedChat, sender, server, reason string
			var raw any
			if err := b.Store.db.QueryRow(`SELECT chat_jid,sender,sender_server,reason,timestamp FROM undecryptable_messages`).Scan(&storedChat, &sender, &server, &reason, &raw); err != nil {
				t.Fatal(err)
			}
			if storedChat != phone.String() || sender != phone.User || server != phone.Server || reason != "decrypt_failed" || !anchorTime(raw).Equal(stamp) {
				t.Fatal(storedChat, sender, server, reason, raw)
			}
			var messages, chats int
			if err := b.Store.db.QueryRow(`SELECT (SELECT COUNT(*) FROM messages),(SELECT COUNT(*) FROM chats)`).Scan(&messages, &chats); err != nil || messages != 0 || chats != 0 {
				t.Fatal(messages, chats, err)
			}
			if strings.Contains(rec.String(), info.PushName) || strings.Count(rec.String(), "[WARN]") != 1 || b.metrics.undecryptable[2].Load() != 1 || b.metrics.messagesStored.Load() != 0 {
				t.Fatal(rec.String())
			}
			info.Timestamp = stamp.Add(time.Hour)
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			if err := b.Store.db.QueryRow(`SELECT timestamp FROM undecryptable_messages`).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) {
				t.Fatal(raw, err)
			}
		})
	}
}

func TestUndecryptableRecoveredRows(t *testing.T) {
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	for _, history := range []bool{false, true} {
		for _, media := range []bool{false, true} {
			for _, twin := range []bool{false, true} {
				t.Run(fmt.Sprintf("history=%t/media=%t/twin=%t", history, media, twin), func(t *testing.T) {
					mapping := &mockLIDStore{}
					b, _ := unreadableBridge(t, mapping)
					chat := phone
					if twin {
						chat = lid
					}
					stamp := time.Now().Truncate(time.Second)
					info := unreadableInfo("recovered", chat, stamp)
					b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
					mapping.pnByLID = map[types.JID]types.JID{lid: phone}
					mapping.lidByPN = map[types.JID]types.JID{phone: lid}
					b.origTimes = newOriginalTimestamps()
					info.Chat = phone
					info.Sender = phone
					info.Timestamp = stamp.Add(time.Hour)
					payload := &waE2E.Message{Conversation: proto.String("readable")}
					kind := ""
					if media {
						kind = "image"
						payload = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("readable")}}
					}
					if history {
						wireTimestamp := uint64(info.Timestamp.Unix()) //nolint:gosec // fixture is after the Unix epoch
						b.handleHistorySync(&events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{{ID: proto.String(phone.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(info.ID)}, MessageTimestamp: proto.Uint64(wireTimestamp), Message: payload}}}}}}})
					} else {
						b.handleMessage(&events.Message{Info: info, Message: payload})
					}
					var content, gotKind string
					var raw any
					if err := b.Store.db.QueryRow(`SELECT content,media_type,timestamp FROM messages WHERE id=? AND chat_jid=?`, info.ID, phone.String()).Scan(&content, &gotKind, &raw); err != nil || content != "readable" || gotKind != kind || !anchorTime(raw).Equal(stamp) || unreadableCount(t, b.Store) != 0 {
						t.Fatal(content, gotKind, raw, err)
					}
					if err := b.Store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid=?`, phone.String()).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) {
						t.Fatal("recovered chat activity", raw, err)
					}
					if media {
						var filename string
						if err := b.Store.db.QueryRow(`SELECT filename FROM messages WHERE id=? AND chat_jid=?`, info.ID, phone.String()).Scan(&filename); err != nil || filename != mediaFileName(kind, stamp, info.ID, "") {
							t.Fatal("persisted cache name differs from local file name", filename, err)
						}
					}
					b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
					if unreadableCount(t, b.Store) != 0 {
						t.Fatal("late failure shadowed real row")
					}
				})
			}
		}
	}
}

func TestUndecryptableRecoveredRetryKeepsOriginalTime(t *testing.T) {
	for _, history := range []bool{false, true} {
		for _, media := range []bool{false, true} {
			t.Run(fmt.Sprintf("history=%t/media=%t", history, media), func(t *testing.T) {
				b, _ := unreadableBridge(t, &mockLIDStore{})
				b.MediaAutoDownload = false
				var announcements atomic.Int32
				receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					announcements.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}))
				defer receiver.Close()
				b.Webhook = newWebhookSender("", true)
				b.Webhook.url = receiver.URL
				chat := types.NewJID("5511999999999", types.DefaultUserServer)
				stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
				info := unreadableInfo("two-readable-copies", chat, stamp)
				b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
				payload := &waE2E.Message{Conversation: proto.String("readable")}
				if media {
					payload = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("readable")}}
				}
				info.Timestamp = stamp.Add(30 * time.Second)
				firstAnnouncements := int32(1)
				if history {
					firstAnnouncements = 0
					stampWire := uint64(info.Timestamp.Unix()) //nolint:gosec // fixture is after the Unix epoch
					b.handleHistorySync(&events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{{ID: proto.String(chat.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(info.ID)}, MessageTimestamp: proto.Uint64(stampWire), Message: payload}}}}}}})
				} else {
					b.handleMessage(&events.Message{Info: info, Message: payload, UnavailableRequestID: "phone-response"})
				}
				if announcements.Load() != firstAnnouncements || unreadableCount(t, b.Store) != 0 {
					t.Fatal("first recovery", announcements.Load())
				}
				b.origTimes = newOriginalTimestamps()
				if err := b.Store.reconcileUndecryptable(context.Background()); err != nil {
					t.Fatal(err)
				}
				info.Timestamp = stamp.Add(time.Minute)
				b.handleMessage(&events.Message{Info: info, Message: payload})
				var raw any
				var filename string
				if err := b.Store.db.QueryRow(`SELECT timestamp,filename FROM messages WHERE id=?`, info.ID).Scan(&raw, &filename); err != nil || !anchorTime(raw).Equal(stamp) {
					t.Fatal("later retry moved timestamp", raw, err)
				}
				if media && filename != mediaFileName("image", stamp, info.ID, "") {
					t.Fatal("later retry moved media name", filename)
				}
				if err := b.Store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid=?`, chat.String()).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) || announcements.Load() != firstAnnouncements+1 {
					t.Fatal("later retry moved chat or missed webhook", raw, announcements.Load(), err)
				}
				b.resetUndecryptableRequests()
				b.loadUndecryptableEntries()
				b.undecryptableRequests.mu.Lock()
				queued := len(b.undecryptableRequests.jobs)
				b.undecryptableRequests.mu.Unlock()
				if queued != 0 || unreadableCount(t, b.Store) != 0 {
					t.Fatal("recovered entry restored or counted")
				}
				if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET recovered_at=?`, dbTime(time.Now().Add(-undecryptableRecoveredRetention-time.Hour))); err != nil {
					t.Fatal(err)
				}
				if err := b.Store.reconcileUndecryptable(context.Background()); err != nil {
					t.Fatal(err)
				}
				var retained int
				if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM undecryptable_messages`).Scan(&retained); err != nil || retained != 0 {
					t.Fatal("old recovered timestamp retained", retained, err)
				}
			})
		}
	}
}

func TestUndecryptableCleanupAfterCommit(t *testing.T) {
	b, rec := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	for _, id := range []string{"first", "second"} {
		b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo(id, chat, time.Now())})
	}
	if err := b.Store.EnsureChat(chat.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.db.Exec(`CREATE TRIGGER rollback_cleanup BEFORE UPDATE ON undecryptable_messages BEGIN SELECT RAISE(ROLLBACK,'cleanup rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.Batch(func(batch *messageBatch) error {
		for _, id := range []string{"first", "second"} {
			if err := batch.StoreMessage(storedMessage{ID: id, ChatJID: chat.String(), Sender: chat.String(), Content: "readable", Timestamp: time.Now()}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&count); err != nil || count != 2 || unreadableCount(t, b.Store) != 2 {
		t.Fatal(count, err)
	}
	if !strings.Contains(rec.String(), "entry cleanup failed") {
		t.Fatal("cleanup error not logged")
	}
}

func TestUndecryptableEmptyControlNeedsNoWriteLock(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	conn, err := b.Store.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err = conn.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `ROLLBACK`) }()
	done := make(chan struct{})
	go func() { b.clearUndecryptableEntry("5511999999999@s.whatsapp.net", "absent", "", false); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("empty cleanup waited for the writer")
	}
}

func TestUndecryptablePreparationHonorsBatchCancellation(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	b.Store.db.SetMaxOpenConns(1)
	conn, err := b.Store.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- b.Store.BatchContext(ctx, func(*messageBatch) error { t.Error("canceled batch ran"); return nil })
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		_ = conn.Close()
		<-done
		t.Fatal("entry preparation ignored caller cancellation while the pool was occupied")
	}
}

func TestUndecryptableHistoryStubsRetainEvidence(t *testing.T) {
	for _, shared := range []bool{false, true} {
		for _, revoke := range []bool{false, true} {
			t.Run(fmt.Sprintf("shared=%t/revoke=%t", shared, revoke), func(t *testing.T) {
				b, _ := unreadableBridge(t, &mockLIDStore{})
				chat := types.NewJID("120363000000000001", types.GroupServer)
				stamp := time.Now().Truncate(time.Second)
				info := unreadableInfo("target", chat, stamp)
				info.Sender = types.NewJID("5511999999999", types.DefaultUserServer)
				b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
				var payload *waE2E.Message
				if revoke {
					payload = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String(info.ID)}}}
				}
				wireTimestamp := uint64(stamp.Unix()) //nolint:gosec // fixture timestamp is after the Unix epoch
				history := &events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{{ID: proto.String(chat.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(info.ID)}, MessageTimestamp: proto.Uint64(wireTimestamp), Message: payload}}}}}}}
				b.handleHistorySyncWithShares(history, false, shared)
				if unreadableCount(t, b.Store) != 1 {
					t.Fatal("history control erased evidence")
				}
			})
		}
	}
}

func TestUndecryptableBookkeepingFailureDoesNotLoseMessage(t *testing.T) {
	for _, failure := range []string{"read", "delete"} {
		t.Run(failure, func(t *testing.T) {
			b, rec := unreadableBridge(t, &mockLIDStore{})
			chat := types.NewJID("5511999999999", types.DefaultUserServer)
			info := unreadableInfo("fault", chat, time.Now())
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			b.origTimes = newOriginalTimestamps()
			sql := `CREATE TRIGGER refuse_entry_delete BEFORE UPDATE ON undecryptable_messages BEGIN SELECT RAISE(ABORT,'entry bookkeeping fault'); END`
			if failure == "read" {
				sql = `ALTER TABLE undecryptable_messages RENAME TO unavailable_bookkeeping`
			}
			if _, err := b.Store.db.Exec(sql); err != nil {
				t.Fatal(err)
			}
			b.handleMessage(&events.Message{Info: info, Message: &waE2E.Message{Conversation: proto.String("must survive")}})
			var content string
			if err := b.Store.db.QueryRow(`SELECT content FROM messages WHERE id=?`, info.ID).Scan(&content); err != nil || content != "must survive" || b.metrics.messagesStored.Load() != 1 {
				t.Fatal(content, err)
			}
			if !strings.Contains(rec.String(), "Undecryptable") || !strings.Contains(rec.String(), "failed") {
				t.Fatal("bookkeeping error not logged")
			}
		})
	}
}

func TestUndecryptableControlAndRevokeCleanup(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		b, _ := unreadableBridge(t, &mockLIDStore{})
		chat := types.NewJID("5511999999999", types.DefaultUserServer)
		info := unreadableInfo("target", chat, time.Now())
		b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
		payload := &waE2E.Message{}
		if revoke {
			info.ID = "revoke"
			payload = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("target")}}}
		}
		b.handleMessage(&events.Message{Info: info, Message: payload})
		if unreadableCount(t, b.Store) != 0 {
			t.Fatal("resolved control retained entry")
		}
	}
}

func TestUndecryptableFailedEditRetainsEvidence(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	stamp := time.Now().Truncate(time.Second)
	original := unreadableInfo("edit-target", chat, stamp)
	b.handleMessage(&events.Message{Info: original, Message: &waE2E.Message{Conversation: proto.String("before")}})
	info := unreadableInfo("edit-delivery", chat, stamp.Add(time.Minute))
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	if _, err := b.Store.db.Exec(`CREATE TRIGGER refuse_edit BEFORE UPDATE OF content ON messages WHEN OLD.id='edit-target' BEGIN SELECT RAISE(ABORT,'edit write failed'); END`); err != nil {
		t.Fatal(err)
	}
	edit := &events.Message{Info: info, Message: incomingEdit(original.ID, "after", info.Timestamp.UnixMilli())}
	b.handleMessage(edit)
	var content string
	if err := b.Store.db.QueryRow(`SELECT content FROM messages WHERE id=?`, original.ID).Scan(&content); err != nil || content != "before" || unreadableCount(t, b.Store) != 1 || b.metrics.storeFailures.Load() != 1 {
		t.Fatal("failed edit lost recovery evidence", content, err)
	}
	if _, err := b.Store.db.Exec(`DROP TRIGGER refuse_edit`); err != nil {
		t.Fatal(err)
	}
	b.handleMessage(edit)
	if err := b.Store.db.QueryRow(`SELECT content FROM messages WHERE id=?`, original.ID).Scan(&content); err != nil || content != "after" || unreadableCount(t, b.Store) != 0 {
		t.Fatal("successful edit did not clear evidence", content, err)
	}
}

func TestUndecryptableDoesNotChangeMessageConsumers(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	stamp := time.Now()
	info := unreadableInfo("unreadable", chat, stamp)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	rec := &markReadRecorder{}
	w := postMarkRead(t, newMarkReadDeps(t, b.Store, rec), map[string]any{"chat_jid": chat.String(), "up_to": stamp.Add(time.Hour).Format(time.RFC3339)})
	if w.Code != http.StatusOK || len(rec.allIDs()) != 0 {
		t.Fatal("unreadable delivery generated blue ticks", w.Code, rec.allIDs())
	}
	if _, found, err := b.Store.messageContentLookup(info.ID, chat.String()); err != nil || found {
		t.Fatal("entry became a forwarding source", found, err)
	}
	if err := b.Store.Batch(func(batch *messageBatch) error {
		exists, err := batch.historyRowExists(info.ID, chat.String())
		if exists {
			t.Error("entry blocked peer history")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.ApplyMessageEdit(chat.String(), chat.String(), false, incomingEdit(info.ID, "edited", stamp.Add(time.Minute).UnixMilli()).EditedMessage.Message.ProtocolMessage, stamp); err != nil {
		t.Fatal(err)
	}
	if pendingCount(t, b.Store) != 1 {
		t.Fatal("entry treated as editable original")
	}
	b.storePeerReceipts(&events.Receipt{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, MessageIDs: []types.MessageID{info.ID}, Timestamp: stamp, Type: types.ReceiptTypeRead})
	var receipts int
	if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM message_receipts`).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatal(receipts, err)
	}
}

func TestUndecryptableScopeAndPolicy(t *testing.T) {
	for _, tc := range []struct {
		chat          string
		mode          string
		entry, queued bool
	}{
		{"status@broadcast", "", false, false}, {"123456789@broadcast", "", false, false}, {"123456789@newsletter", "", false, false},
		{"5511999999999@s.whatsapp.net", "", true, true}, {"123456789@lid", "", true, true}, {"120363000000000001@g.us", "", true, true},
		{"5511999999999@s.whatsapp.net", "hidden", false, false}, {"5511999999999@s.whatsapp.net", "peer", false, false}, {"5511999999999@s.whatsapp.net", "view_once", true, false}, {"5511999999999@s.whatsapp.net", "sender_drop", true, false}, {"5511999999999@s.whatsapp.net", "denied", true, false},
	} {
		t.Run(tc.chat+tc.mode, func(t *testing.T) {
			b, _ := unreadableBridge(t, &mockLIDStore{})
			chat, err := types.ParseJID(tc.chat)
			if err != nil {
				t.Fatal(err)
			}
			v := &events.UndecryptableMessage{Info: unreadableInfo("scope", chat, time.Now())}
			switch tc.mode {
			case "hidden":
				v.DecryptFailMode = events.DecryptFailHide
			case "peer":
				v.Info.Category = "peer"
			case "view_once":
				v.IsUnavailable = true
				v.UnavailableType = events.UnavailableTypeViewOnce
			case "sender_drop":
				v.IsUnavailable = true
				v.UnavailableType = events.UnavailableTypeSenderDrop
			case "denied":
				b.Policy = chatPolicyHandle{resolve: func() chatPolicy { return parseChatPolicy("120363000000000001@g.us") }}
			}
			b.handleUndecryptable(v)
			r := &b.undecryptableRequests
			r.mu.Lock()
			queued := len(r.jobs) > 0
			r.mu.Unlock()
			if (unreadableCount(t, b.Store) > 0) != tc.entry || queued != tc.queued {
				t.Fatal(tc.mode, queued)
			}
		})
	}
}

func TestUndecryptableRequestDurableOnceAndRetry(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := unreadableInfo("request", chat, time.Now())
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	job := undecryptableRequest{info: info, chat: chat.String()}
	calls := 0
	b.sessionReady = func() bool { return false }
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error {
		calls++
		if calls == 1 {
			return errors.New("transient")
		}
		return nil
	}
	if b.requestUndecryptable(&job) || calls != 0 {
		t.Fatal("unauthenticated send")
	}
	b.sessionReady = func() bool { return true }
	if b.requestUndecryptable(&job) {
		t.Fatal("transient send settled")
	}
	if !b.requestUndecryptable(&job) || calls != 2 {
		t.Fatal("retry not sent")
	}
	b.Shutdown(2 * time.Second)
	restarted := testBridge(t, newTestClient(&mockLIDStore{}), b.Store, installRecordingLogger(t))
	restarted.sessionReady = func() bool { return true }
	restarted.UnavailableRequest = func(context.Context, types.MessageInfo) error { t.Fatal("sent ID requested after restart"); return nil }
	again := undecryptableRequest{info: info, chat: chat.String()}
	if !restarted.requestUndecryptable(&again) {
		t.Fatal("persisted sent entry not settled")
	}
	restarted.loadUndecryptableEntries()
	if len(restarted.undecryptableRequests.jobs) != 0 {
		t.Fatal("restore queued requested entry")
	}
}

func TestUndecryptableLimitsExpiryAndRestore(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	b.sessionReady = func() bool { return true }
	calls := 0
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { calls++; return nil }
	for i := range 6 {
		info := unreadableInfo(fmt.Sprint(i), chat, time.Now())
		b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
		job := undecryptableRequest{info: info, chat: chat.String()}
		done := b.requestUndecryptable(&job)
		if done {
			r := &b.undecryptableRequests
			r.mu.Lock()
			delete(r.jobs, chat.String()+"\x00"+info.ID)
			r.mu.Unlock()
		}
		if i == 5 {
			if done {
				t.Fatal("limit ignored")
			}
			b.requestUndecryptable(&job)
		}
	}
	if calls != 5 || b.metrics.undecryptableRequests[2].Load() != 1 {
		t.Fatal(calls)
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	for key, job := range r.jobs {
		job.expires = time.Now().Add(-time.Hour)
		r.jobs[key] = job
	}
	b.expireUndecryptableLocked(time.Now())
	remaining := len(r.jobs)
	r.mu.Unlock()
	if remaining != 0 || b.metrics.undecryptableRequests[4].Load() != 1 {
		t.Fatal("expiry", remaining)
	}
	if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET observed_at=? WHERE requested_at IS NULL`, dbTime(time.Now().Add(-undecryptableRequestLifetime-time.Hour))); err != nil {
		t.Fatal(err)
	}
	b.loadUndecryptableEntries()
	r.mu.Lock()
	restored := len(r.jobs)
	r.mu.Unlock()
	if restored != 0 {
		t.Fatal("restore re-admitted expired evidence", restored)
	}
}

func TestUndecryptableRateLimitWaitsBeforeStorageReads(t *testing.T) {
	b := newSettingsBridge(t)
	b.UndecryptableDelay = time.Hour
	recorder := installRecordingLogger(t)
	b.Log = recorder
	var inspect atomic.Bool
	idle := make(chan struct{}, 1)
	b.undecryptableWait = func(ctx context.Context, _ time.Duration, wake <-chan struct{}) bool {
		if inspect.Load() && b.metrics.undecryptableRequests[2].Load() > 0 {
			select {
			case idle <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-wake:
			return true
		}
	}
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	for _, id := range []string{"waiting-first", "waiting-second", "expired"} {
		b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo(id, chat, time.Now())})
	}
	if _, err := b.Store.db.Exec(`ALTER TABLE runtime_settings RENAME TO unavailable_settings`); err != nil {
		t.Fatal(err)
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	r.tokens, r.refilled = 0, time.Now()
	for key, job := range r.jobs {
		job.ready = time.Now().Add(-time.Second)
		if job.info.ID == "expired" {
			job.expires = time.Now().Add(-time.Second)
		}
		r.jobs[key] = job
	}
	r.mu.Unlock()
	inspect.Store(true)
	r.wake <- struct{}{}
	select {
	case <-idle:
	case <-time.After(5 * time.Second):
		t.Fatal("rate-limited worker did not stop walking the queue")
	}
	r.mu.Lock()
	remaining, limited := len(r.jobs), 0
	for _, job := range r.jobs {
		if job.limited {
			limited++
		}
	}
	r.mu.Unlock()
	if remaining != 2 || limited != 1 || b.metrics.undecryptableRequests[4].Load() != 1 || strings.Contains(recorder.String(), "recovery policy lookup failed") {
		t.Fatal("limited tick read settings, walked other jobs or missed expiry", remaining, limited, recorder.String())
	}
}

func TestUndecryptableAuthenticatedRestoreWorker(t *testing.T) {
	ms := newTestMessageStore(t)
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	stamp := time.Now()
	if _, err := ms.db.Exec(`INSERT INTO undecryptable_messages(id,chat_jid,sender,sender_server,is_from_me,timestamp,reason,rerequest,wire_chat,wire_sender,observed_at) VALUES('before-connect',?,?,?,0,?,'decrypt_failed',1,?,?,?)`, chat.String(), chat.User, chat.Server, dbTime(stamp), chat.String(), chat.String(), dbTime(stamp)); err != nil {
		t.Fatal(err)
	}
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))
	b.Connected = func() bool { return true }
	b.sessionReady = func() bool { return true }
	b.UndecryptableDelay = -time.Second
	sent := make(chan struct{}, 1)
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { sent <- struct{}{}; return nil }
	b.handleEvent(&events.Connected{}, nil)
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("restored worker did not send")
	}
}

func TestUndecryptableObservedLifetimeSurvivesRestart(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := unreadableInfo("offline-backlog", chat, time.Now().Add(-6*time.Hour))
	firstObserved := time.Now().Add(-3*time.Hour - 50*time.Minute).Truncate(time.Second)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET observed_at=? WHERE id=?`, dbTime(firstObserved), info.ID); err != nil {
		t.Fatal(err)
	}
	b.resetUndecryptableRequests()
	// A repeated failure must preserve the first observed time, including for
	// an entry whose send time is too old to have passed the previous filter.
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	for range 2 {
		b.resetUndecryptableRequests()
		b.loadUndecryptableEntries()
		b.undecryptableRequests.mu.Lock()
		job, found := b.undecryptableRequests.jobs[chat.String()+"\x00"+info.ID]
		b.undecryptableRequests.mu.Unlock()
		if !found || !job.expires.Equal(firstObserved.Add(undecryptableRequestLifetime)) || !job.queued.Equal(firstObserved) {
			t.Fatal("restart lost or renewed pending lifetime", found, job)
		}
	}
	if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET observed_at=? WHERE id=?`, dbTime(time.Now().Add(-undecryptableRequestLifetime-time.Minute)), info.ID); err != nil {
		t.Fatal(err)
	}
	b.resetUndecryptableRequests()
	b.loadUndecryptableEntries()
	b.undecryptableRequests.mu.Lock()
	remaining := len(b.undecryptableRequests.jobs)
	b.undecryptableRequests.mu.Unlock()
	if remaining != 0 {
		t.Fatal("expired observation restored", remaining)
	}
}

func TestUndecryptableTwinWritesDuringShutdown(t *testing.T) {
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	for _, kind := range []string{"", "reaction", "poll_vote"} {
		t.Run(kind, func(t *testing.T) {
			b, _ := unreadableBridge(t, &mockLIDStore{})
			stamp := time.Now().Truncate(time.Second)
			b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("reverse-twin", phone, stamp)})
			b.Store.undecryptableTwin = func(ctx context.Context, chat string) (string, error) {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				return phone.String(), nil
			}
			b.origTimes = newOriginalTimestamps()
			b.cancel()
			if err := b.Store.EnsureChat(lid.String(), ""); err != nil {
				t.Fatal(err)
			}
			if err := b.Store.StoreMessage(storedMessage{ID: "reverse-twin", ChatJID: lid.String(), Sender: lid.String(), Content: "decoded", MediaType: kind, Timestamp: stamp.Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			var raw any
			if err := b.Store.db.QueryRow(`SELECT timestamp FROM messages WHERE id='reverse-twin'`).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) || unreadableCount(t, b.Store) != 0 {
				t.Fatal(raw, err)
			}
		})
	}
}

func TestUndecryptableRestoreOldestCapacity(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	stamp := time.Now().Add(-time.Hour)
	tx, err := b.Store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range undecryptableRequestCapacity + 1 {
		if _, err := tx.Exec(`INSERT INTO undecryptable_messages(id,chat_jid,sender,is_from_me,timestamp,reason,rerequest,wire_chat,wire_sender,observed_at) VALUES(?,?,?,0,?,'decrypt_failed',1,?,?,?)`, fmt.Sprintf("restore-%03d", i), chat.String(), chat.User, dbTime(stamp.Add(time.Duration(i)*time.Second)), chat.String(), chat.String(), dbTime(stamp.Add(time.Duration(i)*time.Second))); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	b.loadUndecryptableEntries()
	r := &b.undecryptableRequests
	r.mu.Lock()
	count := len(r.jobs)
	_, first := r.jobs[chat.String()+"\x00restore-000"]
	_, overflow := r.jobs[chat.String()+"\x00restore-256"]
	r.mu.Unlock()
	if count != 256 || !first || overflow || b.metrics.undecryptableRequests[3].Load() != 0 || unreadableCount(t, b.Store) != 257 {
		t.Fatal(count, first, overflow)
	}
}

func TestUndecryptableCapacityRecoversWithoutReconnect(t *testing.T) {
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprint(expire), func(t *testing.T) {
			b, _ := unreadableBridge(t, &mockLIDStore{})
			chat := types.NewJID("5511999999999", types.DefaultUserServer)
			var authenticated atomic.Bool
			b.sessionReady = authenticated.Load
			admitted := make(chan struct{}, 1)
			overflowKey := chat.String() + "\x00capacity-256"
			b.undecryptableWait = func(ctx context.Context, _ time.Duration, wake <-chan struct{}) bool {
				b.undecryptableRequests.mu.Lock()
				_, found := b.undecryptableRequests.jobs[overflowKey]
				restore := b.undecryptableRequests.restore
				b.undecryptableRequests.mu.Unlock()
				if restore && !found {
					return true
				}
				if found {
					select {
					case admitted <- struct{}{}:
					default:
					}
				}
				select {
				case <-ctx.Done():
					return false
				case <-wake:
					return true
				}
			}
			for i := range undecryptableRequestCapacity + 1 {
				b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo(fmt.Sprintf("capacity-%03d", i), chat, time.Now())})
			}
			if b.metrics.undecryptableRequests[3].Load() != 1 {
				t.Fatal("capacity refusal missing")
			}
			if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET recovered_at=? WHERE id='capacity-000'`, dbTime(time.Now())); err != nil {
				t.Fatal(err)
			}
			r := &b.undecryptableRequests
			r.mu.Lock()
			key := chat.String() + "\x00capacity-000"
			job := r.jobs[key]
			if expire {
				job.expires = time.Now().Add(-time.Second)
			} else {
				job.ready = time.Now().Add(-time.Second)
			}
			r.jobs[key] = job
			r.mu.Unlock()
			authenticated.Store(true)
			r.wake <- struct{}{}
			select {
			case <-admitted:
			case <-time.After(5 * time.Second):
				t.Fatal("overflow evidence was not restored on stable connection")
			}
		})
	}
}

func TestUndecryptableMetricsFixedLabels(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	metrics := b.renderMetrics()
	for _, reason := range []string{"unavailable", "unavailable_view_once", "decrypt_failed", "decrypt_failed_hidden"} {
		if !strings.Contains(metrics, fmt.Sprintf("whatsapp_bridge_undecryptable_total{reason=%q} 0", reason)) {
			t.Fatal(reason)
		}
	}
	for _, result := range []string{"sent", "failed", "rate_limited", "dropped", "expired", "policy", "blocked"} {
		if !strings.Contains(metrics, fmt.Sprintf("whatsapp_bridge_undecryptable_rerequests_total{result=%q} 0", result)) {
			t.Fatal(result)
		}
	}
	if strings.Index(metrics, `whatsapp_bridge_undecryptable_total{reason="decrypt_failed_hidden"}`) > strings.Index(metrics, "# HELP whatsapp_bridge_undecryptable_rerequests_total") {
		t.Fatal("interleaved metric families")
	}
}

func TestUndecryptableSendHasBoundedClientGate(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := unreadableInfo("bounded-send", chat, time.Now())
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	b.sessionReady = func() bool { return true }
	b.UnavailableRequest = func(ctx context.Context, _ types.MessageInfo) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 10*time.Second {
			t.Error("request timeout exceeds logout bound")
		}
		if b.clientGate.TryLock() {
			b.clientGate.Unlock()
			t.Error("request released client gate during send")
		}
		return nil
	}
	job := undecryptableRequest{info: info, chat: chat.String()}
	if !b.requestUndecryptable(&job) {
		t.Fatal("request not sent")
	}
}

func TestUndecryptablePolicyCountsEntryOnceAcrossRestore(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	b.ReadOnly.enabled = true
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := unreadableInfo("refused", chat, time.Now())
	for range 2 {
		b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
		b.loadUndecryptableEntries()
	}
	b.ReadOnly.enabled = false
	b.enqueueUndecryptableForClient(info, chat.String(), true, b.currentClient(), time.Now())
	b.ReadOnly.enabled = true
	job := undecryptableRequest{info: info, chat: chat.String()}
	b.requestUndecryptable(&job)
	b.requestUndecryptable(&job)
	if b.metrics.undecryptableRequests[5].Load() != 1 {
		t.Fatal("entry policy refusal recounted", b.metrics.undecryptableRequests[5].Load())
	}
}

func TestUndecryptableSettingsReadFailureRemainsPending(t *testing.T) {
	b := newSettingsBridge(t)
	b.UndecryptableDelay = time.Hour
	recorder := installRecordingLogger(t)
	b.Log = recorder
	b.sessionReady = func() bool { return true }
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	if _, err := b.Store.db.Exec(`ALTER TABLE runtime_settings RENAME TO temporarily_unreadable_settings`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"settings-first", "settings-second"} {
		b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo(id, chat, time.Now())})
	}
	b.undecryptableRequests.mu.Lock()
	job, found := b.undecryptableRequests.jobs[chat.String()+"\x00settings-first"]
	queued := len(b.undecryptableRequests.jobs)
	b.undecryptableRequests.mu.Unlock()
	if !found || queued != 2 || b.requestUndecryptable(&job) || b.requestUndecryptable(&job) {
		t.Fatal("settings error discarded request", found, queued)
	}
	if b.metrics.undecryptableRequests[5].Load() != 0 || strings.Count(recorder.String(), "recovery policy lookup failed") != 1 {
		t.Fatal("read error treated as denial or warning repeated", recorder.String())
	}
	if _, err := b.Store.db.Exec(`ALTER TABLE temporarily_unreadable_settings RENAME TO runtime_settings`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { calls++; return nil }
	if !b.requestUndecryptable(&job) || calls != 1 || b.metrics.undecryptableRequests[5].Load() != 0 {
		t.Fatal("recovery did not resume", calls)
	}
}

func TestUndecryptableFailedAccountCleanupBlocksRestore(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := unreadableInfo("previous-account", chat, time.Now())
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	if _, err := b.Store.db.Exec(`CREATE TRIGGER block_account_cleanup BEFORE DELETE ON undecryptable_messages BEGIN SELECT RAISE(ABORT,'account cleanup fault'); END`); err != nil {
		t.Fatal(err)
	}
	client := newTestClientWithSelf(&mockLIDStore{}, types.NewJID("5511888888888", types.DefaultUserServer))
	b.installClient(client, false, make(chan bool, 1))
	b.sessionReady = func() bool { return true }
	calls := 0
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { calls++; return nil }
	b.loadUndecryptableEntries()
	b.enqueueUndecryptableForClient(info, chat.String(), true, b.currentClient(), time.Now())
	r := &b.undecryptableRequests
	r.mu.Lock()
	queued := len(r.jobs)
	r.mu.Unlock()
	if !b.undecryptableBlocked.Load() || queued != 0 {
		t.Fatal("failed cleanup allowed restore", queued)
	}
	if _, err := b.Store.db.Exec(`DROP TRIGGER block_account_cleanup`); err != nil {
		t.Fatal(err)
	}
	if err := b.clearUndecryptableAccount(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.undecryptableBlocked.Load() || unreadableCount(t, b.Store) != 0 {
		t.Fatal("cleanup did not reopen recovery")
	}
	info.ID = "current-account"
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	job := undecryptableRequest{client: client, info: info, chat: chat.String()}
	if !b.requestUndecryptable(&job) || calls != 1 {
		t.Fatal("clean account did not recover", calls)
	}
}

func TestUndecryptableBlockedCleanupRetriesAndDropsNewEvidence(t *testing.T) {
	for _, tick := range []bool{false, true} {
		t.Run(fmt.Sprint(tick), func(t *testing.T) {
			b, rec := unreadableBridge(t, &mockLIDStore{})
			var expected atomic.Bool
			cleaned := make(chan struct{}, 1)
			b.undecryptableWait = func(ctx context.Context, _ time.Duration, wake <-chan struct{}) bool {
				if expected.Load() && !b.undecryptableBlocked.Load() {
					select {
					case cleaned <- struct{}{}:
					default:
					}
				}
				select {
				case <-ctx.Done():
					return false
				case <-wake:
					return true
				}
			}
			chat := types.NewJID("5511999999999", types.DefaultUserServer)
			b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("old-account", chat, time.Now())})
			if _, err := b.Store.db.Exec(`CREATE TRIGGER block_cleanup BEFORE DELETE ON undecryptable_messages BEGIN SELECT RAISE(ABORT,'account busy'); END`); err != nil {
				t.Fatal(err)
			}
			if err := b.clearUndecryptableAccount(context.Background()); err == nil {
				t.Fatal("expected failed account cleanup")
			}
			for i := range 2 {
				event := &events.UndecryptableMessage{Info: unreadableInfo("new-account", chat, time.Now())}
				if i == 1 {
					event.UnavailableType = "view_once"
				}
				b.handleUndecryptable(event)
			}
			if unreadableCount(t, b.Store) != 1 || b.metrics.undecryptableRequests[6].Load() != 2 || b.metrics.undecryptableRequests[3].Load() != 0 || strings.Count(rec.String(), "evidence dropped while account cleanup")+strings.Count(rec.String(), "account cleanup still pending") != 1 {
				t.Fatal("blocked cleanup mixed accounts or repeated warnings", rec.String())
			}
			if _, err := b.Store.db.Exec(`DROP TRIGGER block_cleanup`); err != nil {
				t.Fatal(err)
			}
			expected.Store(true)
			if tick {
				// The previous worker may already be waiting. Waking the queue
				// drives its normal tick without another Connected event.
				b.restoreUndecryptableRequests()
				select {
				case <-cleaned:
				case <-time.After(5 * time.Second):
					t.Fatal("worker tick did not retry account cleanup")
				}
			} else {
				b.Connected = func() bool { return true }
				b.handleClientEvent(b.currentClient(), &events.Connected{}, nil)
			}
			if b.undecryptableBlocked.Load() || unreadableCount(t, b.Store) != 0 {
				t.Fatal("cleanup retry left recovery fenced")
			}
		})
	}
}

func TestUndecryptableLiveReadsOnlyItsID(t *testing.T) {
	for _, reaction := range []bool{false, true} {
		t.Run(fmt.Sprint(reaction), func(t *testing.T) {
			b, rec := unreadableBridge(t, &mockLIDStore{})
			chat := types.NewJID("5511999999999", types.DefaultUserServer)
			stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
			b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("point", chat, stamp)})
			if _, err := b.Store.db.Exec(`INSERT INTO undecryptable_messages(id,chat_jid,sender,is_from_me,timestamp,reason,rerequest,observed_at) VALUES('unrelated',?,'','not-a-bool',?,'decrypt_failed',0,?)`, chat.String(), dbTime(stamp), dbTime(stamp)); err != nil {
				t.Fatal(err)
			}
			b.origTimes = newOriginalTimestamps()
			info := unreadableInfo("point", chat, stamp.Add(time.Hour))
			payload := &waE2E.Message{Conversation: proto.String("readable")}
			if reaction {
				payload = &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String("target")}, Text: proto.String("👍")}}
			}
			b.handleMessage(&events.Message{Info: info, Message: payload})
			var raw any
			if err := b.Store.db.QueryRow(`SELECT timestamp FROM messages WHERE id='point'`).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) || unreadableCount(t, b.Store) != 1 || strings.Contains(rec.String(), "entry read failed") {
				t.Fatal(raw, err, rec.String())
			}
		})
	}
}

func seedUndecryptableLimit(t *testing.T, b *Bridge, count int, stamp time.Time) {
	t.Helper()
	if _, err := b.Store.db.Exec(`WITH RECURSIVE n(x) AS (SELECT 0 UNION ALL SELECT x+1 FROM n WHERE x+1<?)
 INSERT INTO undecryptable_messages(id,chat_jid,sender,sender_server,is_from_me,timestamp,reason,rerequest,observed_at)
 SELECT 'keep-' || x,'5511999999999@s.whatsapp.net','5511999999999','s.whatsapp.net',0,?,'decrypt_failed',0,? FROM n`, count, dbTime(stamp), dbTime(stamp)); err != nil {
		t.Fatal(err)
	}
}

func TestUndecryptableRetentionAndInsertLimit(t *testing.T) {
	for _, startup := range []bool{false, true} {
		t.Run(fmt.Sprint(startup), func(t *testing.T) {
			b, _ := unreadableBridge(t, &mockLIDStore{})
			chat := types.NewJID("5511999999999", types.DefaultUserServer)
			stamp := time.Now().Truncate(time.Second)
			count := undecryptableRowLimit
			if startup {
				count += 3
			}
			seedUndecryptableLimit(t, b, count, stamp.Add(-time.Hour))
			if startup {
				if _, err := b.Store.db.Exec(`INSERT INTO undecryptable_messages(id,chat_jid,sender,is_from_me,timestamp,reason,rerequest,observed_at) VALUES('ancient',?,'',0,?,'decrypt_failed',0,?)`, chat.String(), dbTime(stamp.Add(-undecryptableRetention-time.Hour)), dbTime(stamp)); err != nil {
					t.Fatal(err)
				}
				if err := b.Store.reconcileUndecryptable(context.Background()); err != nil {
					t.Fatal(err)
				}
				var removed int
				if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM undecryptable_messages WHERE id IN ('ancient','keep-0','keep-1','keep-2')`).Scan(&removed); err != nil || removed != 0 {
					t.Fatal(removed, err)
				}
			} else {
				for i := range 10 {
					b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo(fmt.Sprintf("new-%d", i), chat, stamp.Add(time.Duration(i)*time.Second))})
				}
				if b.undecryptableRows != undecryptableRowLimit {
					t.Fatal("memory count drifted", b.undecryptableRows)
				}
			}
			if unreadableCount(t, b.Store) != undecryptableRowLimit {
				t.Fatal("unbounded evidence")
			}
			if !startup {
				// Ordinary recovery can lower the table without touching the estimate.
				if _, err := b.Store.db.Exec(`DELETE FROM undecryptable_messages`); err != nil {
					t.Fatal(err)
				}
				b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("after-healing", chat, stamp)})
				if unreadableCount(t, b.Store) != 1 || b.undecryptableRows != 1 {
					t.Fatal("estimate did not recalibrate", b.undecryptableRows)
				}
			}
		})
	}
}

func TestUndecryptableTrimPrefersRecoveredRows(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	stamp := time.Now().Truncate(time.Second)
	seedUndecryptableLimit(t, b, undecryptableRowLimit, stamp.Add(-time.Hour))
	for i := range 2 {
		if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET timestamp=?,recovered_at=? WHERE id=?`, dbTime(stamp), dbTime(stamp.Add(-time.Duration(i+1)*time.Minute)), fmt.Sprintf("keep-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("new-failure", chat, stamp.Add(-24*time.Hour))})
	var total, unresolved, oldRecovered, newRecovered, oldUnresolved int
	if err := b.Store.db.QueryRow(`SELECT COUNT(*),SUM(recovered_at IS NULL),SUM(id='keep-1'),SUM(id='keep-0'),SUM(id LIKE 'keep-%' AND recovered_at IS NULL) FROM undecryptable_messages`).Scan(&total, &unresolved, &oldRecovered, &newRecovered, &oldUnresolved); err != nil {
		t.Fatal(err)
	}
	if total != undecryptableRowLimit || unresolved != undecryptableRowLimit-1 || oldRecovered != 0 || newRecovered != 1 || oldUnresolved != undecryptableRowLimit-2 {
		t.Fatal("trim lost unresolved evidence", total, unresolved, oldRecovered, newRecovered, oldUnresolved)
	}
}

func TestUndecryptableDailyRetention(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	now := time.Now().Truncate(time.Second)
	seedUndecryptableLimit(t, b, 1, now.Add(-undecryptableRetention-time.Hour))
	if _, err := b.Store.db.Exec(`INSERT INTO undecryptable_messages(id,chat_jid,sender,is_from_me,timestamp,observed_at,reason,rerequest,recovered_at) VALUES('old-recovery','5511999999999@s.whatsapp.net','5511999999999',0,?,?,'decrypt_failed',0,?)`, dbTime(now), dbTime(now), dbTime(now.Add(-undecryptableRecoveredRetention-time.Hour))); err != nil {
		t.Fatal(err)
	}
	b.sweepUndecryptable(now)
	var retained int
	if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM undecryptable_messages`).Scan(&retained); err != nil || retained != 0 {
		t.Fatal("daily retention kept old evidence", retained, err)
	}
	seedUndecryptableLimit(t, b, 1, now.Add(-undecryptableRetention-time.Hour))
	b.sweepUndecryptable(now.Add(23 * time.Hour))
	if unreadableCount(t, b.Store) != 1 {
		t.Fatal("swept more than once a day")
	}
	b.sweepUndecryptable(now.Add(24 * time.Hour))
	if unreadableCount(t, b.Store) != 0 {
		t.Fatal("next daily sweep did not run")
	}
}

func TestUndecryptablePhoneStubRetainsEvidence(t *testing.T) {
	for _, resend := range []bool{false, true} {
		for _, kind := range []string{"nil", "empty", "control", "real"} {
			t.Run(fmt.Sprintf("resend=%t/%s", resend, kind), func(t *testing.T) {
				b, _ := unreadableBridge(t, &mockLIDStore{})
				chat := types.NewJID("5511999999999", types.DefaultUserServer)
				stamp := time.Now().Truncate(time.Second)
				info := unreadableInfo("stub", chat, stamp)
				b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
				var payload *waE2E.Message
				switch kind {
				case "empty":
					payload = &waE2E.Message{}
				case "control":
					payload = &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum()}}
				case "real":
					payload = &waE2E.Message{Conversation: proto.String("readable")}
				}
				wireTimestamp := uint64(stamp.Add(time.Minute).Unix()) //nolint:gosec // positive fixture timestamp
				event, err := b.currentClient().ParseWebMessage(types.EmptyJID, &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(info.ID), RemoteJID: proto.String(chat.String())}, MessageTimestamp: proto.Uint64(wireTimestamp), Message: payload})
				if err != nil {
					t.Fatal("SDK could not parse placeholder response", err)
				}
				if resend {
					event.UnavailableRequestID = "phone-request"
				}
				b.handleMessage(event)
				retained := resend && kind != "real"
				if (unreadableCount(t, b.Store) == 1) != retained {
					t.Fatal("unexpected stub/control cleanup", resend, kind)
				}
			})
		}
	}
}

func TestUndecryptableLogoutCleanupCannotPreventSessionWipe(t *testing.T) {
	b := newSettingsBridge(t)
	rec := installRecordingLogger(t)
	b.Log = rec
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("wipe", chat, time.Now())})
	if _, err := b.Store.db.Exec(`CREATE TRIGGER fail_logout_evidence BEFORE DELETE ON undecryptable_messages BEGIN SELECT RAISE(ABORT,'evidence cleanup fault'); END`); err != nil {
		t.Fatal(err)
	}
	wiped := false
	b.logoutClient = func(context.Context) error { return nil }
	b.wipeSession = func(ctx context.Context) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wiped = true
		return nil
	}
	p := newOperatorPairing(b.ctx, b, newFakeOperatorClient(), func() (operatorPairingClient, error) { return newFakeOperatorClient(), nil }, func() bool { return true }, b.Connected, io.Discard, make(chan bool, 1))
	b.operatorPairing = p
	w := httptest.NewRecorder()
	p.logout(w, httptest.NewRequest("POST", "/operator/v1/logout", strings.NewReader(`{"after":"idle"}`)))
	var saved bool
	if err := b.Store.db.QueryRow(`SELECT local_session_wiped FROM operator_state WHERE id=1`).Scan(&saved); err != nil || !saved || !wiped || !b.operatorSessionWiped.Load() || w.Code != http.StatusOK {
		t.Fatal("evidence failure prevented session wipe", saved, wiped, w.Code, w.Body.String(), err)
	}
	if !strings.Contains(rec.String(), "account cleanup after session wipe failed") {
		t.Fatal(rec.String())
	}
}

func TestUndecryptableRequestStampKeepsReplacementAuthorPending(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("120363000000000001", types.GroupServer)
	info := unreadableInfo("inflight-author", chat, time.Now())
	info.Sender = types.NewJID("5511999999999", types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	b.sessionReady = func() bool { return true }
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error {
		if _, err := b.Store.db.Exec(`DELETE FROM undecryptable_messages WHERE id=?`, info.ID); err != nil {
			return err
		}
		other := info
		other.Sender = types.NewJID("123456789", types.DefaultUserServer)
		b.handleUndecryptable(&events.UndecryptableMessage{Info: other})
		return nil
	}
	job := undecryptableRequest{info: info, chat: chat.String()}
	if !b.requestUndecryptable(&job) {
		t.Fatal("sent request did not settle")
	}
	var requested any
	if err := b.Store.db.QueryRow(`SELECT requested_at FROM undecryptable_messages WHERE id=?`, info.ID).Scan(&requested); err != nil || requested != nil {
		t.Fatal("different author's evidence was stamped", requested, err)
	}
}

func TestUndecryptableEntryWriteIsNotMessageLoss(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprint(busy), func(t *testing.T) {
			var b *Bridge
			var rec *recordingLogger
			waits := 0
			if busy {
				ms, lock := lockedProductionStore(t)
				rec = installRecordingLogger(t)
				b = testBridge(t, newTestClient(&mockLIDStore{}), ms, rec)
				b.UndecryptableDelay = time.Hour
				release := lock()
				released := false
				defer func() {
					if !released {
						release()
					}
				}()
				b.StoreRetryDelays = []time.Duration{time.Millisecond}
				b.storeRetryWait = func(time.Duration) bool { waits++; release(); released = true; return true }
			} else {
				b, rec = unreadableBridge(t, &mockLIDStore{})
				if _, err := b.Store.db.Exec(`CREATE TRIGGER fail_evidence BEFORE INSERT ON undecryptable_messages BEGIN SELECT RAISE(ABORT,'evidence fault'); END`); err != nil {
					t.Fatal(err)
				}
			}
			chat := types.NewJID("5511999999999", types.DefaultUserServer)
			b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("write-fault", chat, time.Now())})
			if b.metrics.storeFailures.Load() != 0 || strings.Contains(rec.String(), "[ERROR]") || b.metrics.undecryptable[2].Load() != 1 {
				t.Fatal(rec.String())
			}
			if busy {
				if waits != 1 || unreadableCount(t, b.Store) != 1 {
					t.Fatal("entry write was not retried", waits)
				}
			} else if !strings.Contains(rec.String(), "Undecryptable entry write failed") || unreadableCount(t, b.Store) != 0 {
				t.Fatal(rec.String())
			}
		})
	}
}

func TestUndecryptableNamespaceChangeReusesEntryAndRequest(t *testing.T) {
	mapping := &mockLIDStore{}
	b, _ := unreadableBridge(t, mapping)
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	stamp := time.Now().Truncate(time.Second)
	first := unreadableInfo("one-delivery", lid, stamp)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: first})
	mapping.pnByLID = map[types.JID]types.JID{lid: phone}
	mapping.lidByPN = map[types.JID]types.JID{phone: lid}
	second := unreadableInfo(first.ID, phone, stamp.Add(-time.Minute))
	b.handleUndecryptable(&events.UndecryptableMessage{Info: second})
	var chat, wire string
	var raw any
	if err := b.Store.db.QueryRow(`SELECT chat_jid,wire_chat,timestamp FROM undecryptable_messages`).Scan(&chat, &wire, &raw); err != nil || unreadableCount(t, b.Store) != 1 || chat != lid.String() || wire != lid.String() || !anchorTime(raw).Equal(second.Timestamp) {
		t.Fatal(chat, wire, raw, err)
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	queued := len(r.jobs)
	job := r.jobs[lid.String()+"\x00"+first.ID]
	r.mu.Unlock()
	if queued != 1 {
		t.Fatal("namespace change created another queued request", queued)
	}
	b.sessionReady = func() bool { return true }
	calls := 0
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { calls++; return nil }
	if !b.requestUndecryptable(&job) {
		t.Fatal("request not sent")
	}
	b.handleUndecryptable(&events.UndecryptableMessage{Info: second})
	duplicate := undecryptableRequest{info: second, chat: lid.String()}
	if !b.requestUndecryptable(&duplicate) || calls != 1 {
		t.Fatal("namespace change repeated sent request", calls)
	}
}

func TestUndecryptableBatchCacheSkipsPointReadsAndOtherBatches(t *testing.T) {
	b, rec := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("persistent-view-once", chat, time.Now()), UnavailableType: "view_once"})
	ctx, entries := b.Store.undecryptableContext(context.Background())
	entries.original(undecryptableMessageKey{id: "unrelated", chat: chat.String(), sender: chat.String()}, time.Now())
	if err := b.Store.EnsureChat(chat.String(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.db.Exec(`ALTER TABLE undecryptable_messages RENAME TO unavailable_entries`); err != nil {
		t.Fatal(err)
	}
	before := rec.String()
	if err := b.Store.BatchContext(ctx, func(batch *messageBatch) error {
		for _, id := range []string{"one", "two", "three"} {
			if err := batch.StoreMessage(storedMessage{ID: id, ChatJID: chat.String(), Sender: chat.String(), Content: "readable", Timestamp: time.Now()}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.Batch(func(batch *messageBatch) error {
		return batch.excludeNonOriginalReceipts(chat.String(), "", "receipt-only")
	}); err != nil {
		t.Fatal(err)
	}
	if rec.String() != before {
		t.Fatal("cached or non-message batch read entry table", rec.String())
	}
}

func TestUndecryptableBatchCacheFallsBackAboveCap(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	if _, err := b.Store.db.Exec(`WITH RECURSIVE n(x) AS (SELECT 0 UNION ALL SELECT x+1 FROM n WHERE x<?)
 INSERT INTO undecryptable_messages(id,chat_jid,sender,sender_server,is_from_me,timestamp,reason,rerequest,observed_at)
 SELECT 'cache-' || x,?,?,?,0,?,'decrypt_failed',0,? FROM n`, undecryptableEntryCacheLimit, chat.String(), chat.User, chat.Server, dbTime(stamp), dbTime(stamp)); err != nil {
		t.Fatal(err)
	}
	_, entries := b.Store.undecryptableContext(context.Background())
	key := undecryptableMessageKey{id: fmt.Sprintf("cache-%d", undecryptableEntryCacheLimit), chat: chat.String(), sender: chat.String()}
	if got := entries.original(key, stamp.Add(time.Hour)); !got.Equal(stamp) {
		t.Fatal(got)
	}
	later := stamp.Add(time.Minute)
	if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET timestamp=? WHERE id=?`, dbTime(later), key.id); err != nil {
		t.Fatal(err)
	}
	if got := entries.original(key, stamp.Add(time.Hour)); !got.Equal(later) {
		t.Fatal("over-cap reader retained a partial cache", got)
	}
}

func TestUndecryptableCancellationIsQuiet(t *testing.T) {
	b, rec := unreadableBridge(t, &mockLIDStore{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, entries := b.Store.undecryptableContext(ctx)
	entries.original(undecryptableMessageKey{id: "cancelled", chat: "5511999999999@s.whatsapp.net"}, time.Now())
	b.Store.undecryptableWarning("presence read", "", "", context.DeadlineExceeded)
	if strings.Contains(rec.String(), "[WARN]") {
		t.Fatal(rec.String())
	}
	b.Store.undecryptableWarning("presence read", "", "", errors.New("database unavailable"))
	if !strings.Contains(rec.String(), "Undecryptable presence read failed: database unavailable") || strings.Contains(rec.String(), "for  in") {
		t.Fatal(rec.String())
	}
}

func TestUndecryptableCleanupRetriesAfterCancellation(t *testing.T) {
	ms, lock := lockedProductionStore(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))
	b.UndecryptableDelay = time.Hour
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("retry-cleanup", chat, time.Now())})
	ctx, cancel := context.WithCancel(context.Background())
	_, entries := ms.undecryptableContext(ctx)
	release := lock()
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	b.StoreRetryDelays = []time.Duration{time.Millisecond}
	waits := 0
	b.storeRetryWait = func(time.Duration) bool { waits++; release(); released = true; return true }
	cancel()
	b.cancel()
	entries.clear(undecryptableMessageKey{id: "retry-cleanup", chat: chat.String(), sender: chat.String()})
	if waits != 1 || unreadableCount(t, ms) != 0 {
		t.Fatal("canceled cleanup did not retry", waits)
	}
}

func TestUndecryptableStartupSweepIncludesRequestedEntries(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	for _, id := range []string{"healed", "other-author", "unresolved"} {
		b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo(id, chat, time.Now())})
	}
	if err := b.Store.EnsureChat(chat.String(), ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"healed", "other-author"} {
		sender := chat.User
		if id == "other-author" {
			sender = "123456789"
		}
		if _, err := b.Store.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,is_from_me,content,timestamp) VALUES(?,?,?,?,0,'decoded',?)`, id, chat.String(), sender, chat.Server, dbTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET requested_at=?`, dbTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.reconcileUndecryptable(context.Background()); err != nil {
		t.Fatal(err)
	}
	if unreadableCount(t, b.Store) != 2 {
		t.Fatal("startup sweep removed unresolved or other-author evidence")
	}
}

func TestUndecryptableDifferentSenderKeepsEvidence(t *testing.T) {
	for _, path := range []string{"live", "history", "shared", "live-unknown", "history-unknown", "shared-unknown"} {
		t.Run(path, func(t *testing.T) {
			b, _ := unreadableBridge(t, &mockLIDStore{})
			chat := types.NewJID("120363000000000001", types.GroupServer)
			alice := types.NewJID("5511999999999", types.DefaultUserServer)
			bob := types.NewJID("123456789", types.DefaultUserServer)
			original := time.Now().Add(-time.Hour).Truncate(time.Second)
			now := original.Add(time.Hour)
			info := unreadableInfo("collision", chat, original)
			info.Sender = alice
			unknown := strings.HasSuffix(path, "-unknown")
			actualPath := strings.TrimSuffix(path, "-unknown")
			if unknown {
				info.Sender = types.EmptyJID
			}
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			payload := &waE2E.Message{Conversation: proto.String("Bob")}
			if actualPath == "live" {
				other := info
				other.Sender = bob
				other.Timestamp = now
				b.handleMessage(&events.Message{Info: other, Message: payload})
			} else {
				wireTimestamp := uint64(now.Unix()) //nolint:gosec // positive fixture timestamp
				web := &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(info.ID), RemoteJID: proto.String(chat.String())}, Participant: proto.String(bob.String()), MessageTimestamp: proto.Uint64(wireTimestamp), Message: payload}
				b.handleHistorySyncWithShares(&events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{{ID: proto.String(chat.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: web}}}}}}, false, actualPath == "shared")
			}
			var raw any
			if err := b.Store.db.QueryRow(`SELECT timestamp FROM messages WHERE id=?`, info.ID).Scan(&raw); err != nil || !anchorTime(raw).Equal(now) || unreadableCount(t, b.Store) != 1 {
				t.Fatal("another sender consumed evidence", raw, err)
			}
			if unknown {
				return
			}
			b.sessionReady = func() bool { return true }
			calls := 0
			b.UnavailableRequest = func(_ context.Context, got types.MessageInfo) error {
				calls++
				if got.Sender != alice {
					t.Error("wrong recovery author")
				}
				return nil
			}
			job := undecryptableRequest{info: info, chat: chat.String()}
			if !b.requestUndecryptable(&job) || calls != 1 || unreadableCount(t, b.Store) != 1 {
				t.Fatal("another sender ended recovery", calls)
			}
		})
	}
}

func TestUndecryptableOriginalCacheUnlocksForTwinLookup(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint(replace), func(t *testing.T) {
			b, _ := unreadableBridge(t, &mockLIDStore{})
			chat := "120363000000000001@g.us"
			phone := "5511999999999@s.whatsapp.net"
			lid := "123456789@lid"
			stamp := time.Now().Add(-time.Hour)
			source := undecryptableMessageKey{id: "cache-twin", chat: chat, sender: lid}
			b.origTimes.remember(source.id, stamp, source)
			b.Store.undecryptableTwin = func(context.Context, string) (string, error) {
				if !b.origTimes.mu.TryLock() {
					t.Fatal("original cache held across session identity lookup")
				}
				b.origTimes.mu.Unlock()
				if replace {
					replacement := source
					replacement.sender = "5511888888888@s.whatsapp.net"
					b.origTimes.remember(source.id, stamp.Add(-time.Minute), replacement)
				}
				return lid, nil
			}
			_, reader := b.Store.undecryptableContext(context.Background())
			got, found := reader.takeOriginal(b.origTimes, undecryptableMessageKey{id: source.id, chat: chat, sender: phone})
			if replace {
				if found {
					t.Fatal("consumed changed candidate", got)
				}
				if preserved, ok := b.origTimes.take(source.id); !ok || !preserved.Equal(stamp.Add(-time.Minute)) {
					t.Fatal("concurrent replacement removed", preserved, ok)
				}
			} else if !found || !got.Equal(stamp) {
				t.Fatal("unchanged twin candidate not consumed", got, found)
			} else if _, ok := b.origTimes.take(source.id); ok {
				t.Fatal("candidate not removed")
			}
		})
	}
}

func TestUndecryptableRequestUsesLogoutGate(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := unreadableInfo("gated", chat, time.Now())
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	ready, sent, done := make(chan struct{}, 1), make(chan struct{}, 1), make(chan bool, 1)
	b.sessionReady = func() bool {
		select {
		case ready <- struct{}{}:
		default:
		}
		return true
	}
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { sent <- struct{}{}; return nil }
	b.clientGate.Lock()
	go func() {
		job := undecryptableRequest{client: b.currentClient(), info: info, chat: chat.String()}
		done <- b.requestUndecryptable(&job)
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		b.clientGate.Unlock()
		t.Fatal("request did not reach readiness gate")
	}
	b.operatorLogout.Store(true)
	select {
	case <-sent:
		b.clientGate.Unlock()
		t.Fatal("request escaped logout gate")
	default:
	}
	b.clientGate.Unlock()
	select {
	case settled := <-done:
		if !settled {
			t.Fatal("retired request retained")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not stop")
	}
	select {
	case <-sent:
		t.Fatal("request sent after logout")
	default:
	}
}

func TestUndecryptableAccountChangeDropsRecovery(t *testing.T) {
	for _, mode := range []string{"replace", "logged-out", "operator-wipe"} {
		t.Run(mode, func(t *testing.T) {
			first := newTestClientWithSelf(&mockLIDStore{}, types.NewJID("5511999999999", types.DefaultUserServer))
			b := testBridge(t, first, newTestMessageStore(t), installRecordingLogger(t))
			b.UndecryptableDelay = time.Hour
			info := unreadableInfo("old-account", types.NewJID("123456789", types.HiddenUserServer), time.Now())
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			oldJob := undecryptableRequest{client: first, info: info, chat: info.Chat.String()}
			switch mode {
			case "logged-out":
				b.handleEvent(&events.LoggedOut{}, nil)
			case "operator-wipe":
				b.wipeSession = func(context.Context) error { return nil }
				if err := b.wipeOperatorSession(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			second := newTestClientWithSelf(&mockLIDStore{}, types.NewJID("5511888888888", types.DefaultUserServer))
			b.installClient(second, true, make(chan bool, 1))
			b.sessionReady = func() bool { return true }
			b.UnavailableRequest = func(context.Context, types.MessageInfo) error {
				t.Error("new account asked about old message")
				return nil
			}
			b.loadUndecryptableEntries()
			r := &b.undecryptableRequests
			r.mu.Lock()
			queued := len(r.jobs)
			r.mu.Unlock()
			if queued != 0 || unreadableCount(t, b.Store) != 0 || !b.requestUndecryptable(&oldJob) {
				t.Fatal("account evidence survived", queued)
			}
		})
	}
}

func TestUndecryptableHistoryVoteTimestamp(t *testing.T) {
	b := testBridge(t, newTestClientWithSelf(&mockLIDStore{}, selfPhone), newTestMessageStore(t), installRecordingLogger(t))
	b.UndecryptableDelay = time.Hour
	b.HistoryVoteRetryDelays = nil
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	original := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("HVOTE1", chat, original)})
	b.origTimes = newOriginalTimestamps()
	var decodedAt time.Time
	b.PollVoteDecrypt = func(_ context.Context, event *events.Message) ([][]byte, error) {
		decodedAt = event.Info.Timestamp
		return [][]byte{hashOf("Sushi")}, nil
	}
	b.handleHistorySync(historySyncWithPoll(chat, time.Now()))
	b.historyVotes.Wait()
	var raw any
	if err := b.Store.db.QueryRow(`SELECT timestamp FROM messages WHERE id='HVOTE1'`).Scan(&raw); err != nil || !anchorTime(raw).Equal(original) || !decodedAt.Equal(original) || unreadableCount(t, b.Store) != 0 {
		t.Fatal(raw, decodedAt, err)
	}
}

func TestUndecryptableExpiredInflightJobStaysRemoved(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	b.UndecryptableDelay = -time.Second
	b.sessionReady = func() bool { return true }
	entered, release, idle := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	b.UnavailableRequest = func(ctx context.Context, _ types.MessageInfo) error {
		close(entered)
		select {
		case <-release:
			return errors.New("transient in-flight error")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b.undecryptableWait = func(ctx context.Context, _ time.Duration, wake <-chan struct{}) bool {
		select {
		case idle <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return false
		case <-wake:
			return true
		}
	}
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: unreadableInfo("inflight", chat, time.Now())})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	b.expireUndecryptableLocked(time.Now().Add(5 * time.Hour))
	r.mu.Unlock()
	close(release)
	select {
	case <-idle:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not finish attempt")
	}
	r.mu.Lock()
	remaining := len(r.jobs)
	r.mu.Unlock()
	if remaining != 0 || b.metrics.undecryptableRequests[4].Load() != 1 {
		t.Fatal("expired job resurrected", remaining)
	}
}

func TestUndecryptableRecoveryPolicy(t *testing.T) {
	for _, mode := range []string{"read-only", "deploy-deny", "deploy-allow", "runtime-deny", "runtime-allow"} {
		for _, admission := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/admission=%t", mode, admission), func(t *testing.T) {
				var b *Bridge
				if strings.HasPrefix(mode, "runtime") {
					b = newSettingsBridge(t)
					b.UndecryptableDelay = time.Hour
				} else {
					b, _ = unreadableBridge(t, &mockLIDStore{})
				}
				deny := func() {
					switch mode {
					case "read-only":
						b.ReadOnly.enabled = true
					case "deploy-deny":
						b.Tools = toolPolicy{deny: map[string]bool{"request_history": true}}
					case "deploy-allow":
						b.Tools = toolPolicy{allow: map[string]bool{"send_message": true}}
					case "runtime-deny", "runtime-allow":
						body := `{"tools.deny":["request_history"]}`
						if mode == "runtime-allow" {
							body = `{"tools.allow":["send_message"]}`
						}
						if status, _ := settingsRequest(t, settingsServer(t, b), "PATCH", body); status != http.StatusOK {
							t.Fatal(status)
						}
					}
				}
				if admission {
					deny()
				}
				chat := types.NewJID("5511999999999", types.DefaultUserServer)
				info := unreadableInfo("policy", chat, time.Now())
				b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
				if unreadableCount(t, b.Store) != 1 || b.metrics.undecryptable[2].Load() != 1 {
					t.Fatal("policy hid delivery evidence")
				}
				r := &b.undecryptableRequests
				r.mu.Lock()
				queued := len(r.jobs)
				r.mu.Unlock()
				if admission {
					if queued != 0 || b.metrics.undecryptableRequests[5].Load() != 1 {
						t.Fatal("policy took a queue slot", queued)
					}
				} else {
					if queued != 1 {
						t.Fatal("allowed job not queued")
					}
					deny()
					b.UnavailableRequest = func(context.Context, types.MessageInfo) error { t.Fatal("policy-denied request sent"); return nil }
					b.sessionReady = func() bool { return true }
					job := undecryptableRequest{info: info, chat: chat.String()}
					first := b.requestUndecryptable(&job)
					second := b.requestUndecryptable(&job)
					if !first || !second || b.metrics.undecryptableRequests[5].Load() != 1 {
						t.Fatal("policy did not settle once")
					}
				}
				var stamp any
				if err := b.Store.db.QueryRow(`SELECT requested_at FROM undecryptable_messages`).Scan(&stamp); err != nil || stamp != nil {
					t.Fatal(stamp, err)
				}
			})
		}
	}
}

func TestUndecryptableOutsideChatNeverCountsToolPolicy(t *testing.T) {
	for _, runtime := range []bool{false, true} {
		for _, mode := range []string{"writable", "read-only", "tool-denied"} {
			t.Run(fmt.Sprintf("runtime=%t/%s", runtime, mode), func(t *testing.T) {
				var b *Bridge
				if runtime {
					b = newSettingsBridge(t)
					b.RuntimeDefaults["chats.allowed"] = runtimeSetting{Value: []string{"120363000000000001@g.us"}}
				} else {
					b, _ = unreadableBridge(t, &mockLIDStore{})
					b.Policy = chatPolicyHandle{resolve: func() chatPolicy { return parseChatPolicy("120363000000000001@g.us") }}
				}
				b.UndecryptableDelay = time.Hour
				b.ReadOnly.enabled = mode == "read-only"
				if mode == "tool-denied" {
					b.Tools = toolPolicy{deny: map[string]bool{"request_history": true}}
				}
				chat := types.NewJID("5511999999999", types.DefaultUserServer)
				info := unreadableInfo("outside-chat", chat, time.Now())
				b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
				job := undecryptableRequest{info: info, chat: chat.String()}
				settled := b.requestUndecryptable(&job)
				b.undecryptableRequests.mu.Lock()
				queued := len(b.undecryptableRequests.jobs)
				b.undecryptableRequests.mu.Unlock()
				if !settled || queued != 0 || b.metrics.undecryptableRequests[5].Load() != 0 || unreadableCount(t, b.Store) != 1 {
					t.Fatal("outside chat counted as tool refusal", settled, queued, b.metrics.undecryptableRequests[5].Load())
				}
			})
		}
	}
}

func TestUndecryptableChatDeleteClearsAliasesUpToAnchor(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	anchor := time.Now().Truncate(time.Second)
	var jobs []undecryptableRequest
	for _, chat := range []types.JID{phone, lid} {
		for _, later := range []bool{false, true} {
			stamp := anchor
			if later {
				stamp = stamp.Add(time.Hour)
			}
			info := unreadableInfo(fmt.Sprintf("deleted-%t", later), chat, stamp)
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			if !later {
				jobs = append(jobs, undecryptableRequest{info: info, chat: chat.String()})
			}
		}
	}
	if _, err := b.Store.deleteChatRows(context.Background(), []string{phone.String(), lid.String()}, anchor, nil); err != nil {
		t.Fatal(err)
	}
	if unreadableCount(t, b.Store) != 2 {
		t.Fatal("chat deletion removed newer evidence or missed aliases")
	}
	b.sessionReady = func() bool { return true }
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { t.Fatal("deleted chat request sent"); return nil }
	for i := range jobs {
		if !b.requestUndecryptable(&jobs[i]) {
			t.Fatal("deleted entry stayed queued")
		}
	}
}

func TestUndecryptableWireIdentityAcrossRestart(t *testing.T) {
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	mapping := &mockLIDStore{pnByLID: map[types.JID]types.JID{lid: phone}, lidByPN: map[types.JID]types.JID{phone: lid}}
	b, _ := unreadableBridge(t, mapping)
	info := unreadableInfo("wire", lid, time.Now())
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	b.Shutdown(2 * time.Second)
	restarted := testBridge(t, newTestClient(mapping), b.Store, installRecordingLogger(t))
	restarted.UndecryptableDelay = time.Hour
	restarted.sessionReady = func() bool { return true }
	restarted.loadUndecryptableEntries()
	r := &restarted.undecryptableRequests
	r.mu.Lock()
	job, found := r.jobs[phone.String()+"\x00wire"]
	r.mu.Unlock()
	if !found {
		t.Fatal("canonical entry not restored")
	}
	job.info.Chat, job.info.Sender = phone, phone // every send must reload the persisted wire identity
	restarted.UnavailableRequest = func(_ context.Context, got types.MessageInfo) error {
		if got.Chat != lid || got.Sender != lid {
			t.Fatalf("wire key changed: %+v", got)
		}
		return nil
	}
	if !restarted.requestUndecryptable(&job) {
		t.Fatal("request not sent")
	}
}

func TestUndecryptableRevokeAuthor(t *testing.T) {
	for _, mode := range []string{"other-user", "self-id-other-user", "wrong-namespace", "wrong-direction", "matching", "twin-author"} {
		t.Run(mode, func(t *testing.T) {
			mapping := &mockLIDStore{}
			b, _ := unreadableBridge(t, mapping)
			chat := types.NewJID("120363000000000001", types.GroupServer)
			phone := types.NewJID("5511999999999", types.DefaultUserServer)
			lid := types.NewJID("123456789", types.HiddenUserServer)
			original := unreadableInfo("target", chat, time.Now())
			original.Sender = phone
			if mode == "twin-author" {
				original.Sender = lid
			}
			b.handleUndecryptable(&events.UndecryptableMessage{Info: original})
			revoke := unreadableInfo("revoke", chat, time.Now())
			revoke.Sender = phone
			switch mode {
			case "self-id-other-user":
				revoke.ID = original.ID
				revoke.Sender = types.NewJID("123456789", types.DefaultUserServer)
			case "other-user":
				revoke.Sender = types.NewJID("123456789", types.DefaultUserServer)
			case "wrong-namespace":
				revoke.Sender = types.NewJID(phone.User, types.HiddenUserServer)
			case "wrong-direction":
				revoke.IsFromMe = true
			case "twin-author":
				mapping.pnByLID = map[types.JID]types.JID{lid: phone}
				mapping.lidByPN = map[types.JID]types.JID{phone: lid}
			}
			b.handleMessage(&events.Message{Info: revoke, Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String(original.ID)}}}})
			cleared := mode == "matching" || mode == "twin-author"
			if (unreadableCount(t, b.Store) == 0) != cleared {
				t.Fatal("unauthorized or missed revoke", mode)
			}
		})
	}
}

func TestUndecryptableInvalidWireAndStaleEntries(t *testing.T) {
	for _, mode := range []string{"invalid", "recovered", "twin-recovered"} {
		t.Run(mode, func(t *testing.T) {
			mapping := &mockLIDStore{}
			b, _ := unreadableBridge(t, mapping)
			phone := types.NewJID("5511999999999", types.DefaultUserServer)
			lid := types.NewJID("123456789", types.HiddenUserServer)
			chat := phone
			if mode == "twin-recovered" {
				chat = lid
			}
			info := unreadableInfo("skip", chat, time.Now())
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			if mode == "invalid" {
				if _, err := b.Store.db.Exec(`UPDATE undecryptable_messages SET wire_sender='user@'`); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := b.Store.EnsureChat(phone.String(), ""); err != nil {
					t.Fatal(err)
				}
				// Model a crash before post-commit cleanup by writing the real row directly.
				if _, err := b.Store.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me) VALUES(?,?,?,?,?,?,0)`, info.ID, phone.String(), phone.User, phone.Server, "decoded", dbTime(info.Timestamp)); err != nil {
					t.Fatal(err)
				}
				mapping.pnByLID = map[types.JID]types.JID{lid: phone}
				mapping.lidByPN = map[types.JID]types.JID{phone: lid}
			}
			b.sessionReady = func() bool { return true }
			b.UnavailableRequest = func(context.Context, types.MessageInfo) error { t.Fatal("ineligible request sent"); return nil }
			job := undecryptableRequest{info: info, chat: chat.String()}
			if !b.requestUndecryptable(&job) {
				t.Fatal("ineligible job not settled")
			}
			if mode == "invalid" {
				var requested any
				if err := b.Store.db.QueryRow(`SELECT requested_at FROM undecryptable_messages`).Scan(&requested); err != nil || requested != nil {
					t.Fatal(requested, err)
				}
			} else if unreadableCount(t, b.Store) != 0 {
				t.Fatal("stale evidence not cleared")
			}
		})
	}
}

func TestUndecryptableSenderDropSkipsRerequest(t *testing.T) {
	b, _ := unreadableBridge(t, &mockLIDStore{})
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := unreadableInfo("sender-drop-1", chat, time.Now())
	b.sessionReady = func() bool { return true }
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error {
		t.Fatal("sender_drop must not trigger a phone rerequest")
		return nil
	}
	b.handleUndecryptable(&events.UndecryptableMessage{
		Info:            info,
		IsUnavailable:   true,
		UnavailableType: events.UnavailableTypeSenderDrop,
	})
	var reason string
	var rerequest bool
	if err := b.Store.db.QueryRow(`SELECT reason, rerequest FROM undecryptable_messages WHERE id=? AND chat_jid=?`, info.ID, chat.String()).Scan(&reason, &rerequest); err != nil {
		t.Fatal(err)
	}
	if reason != "unavailable" || rerequest {
		t.Fatalf("reason=%q rerequest=%v, want unavailable/false", reason, rerequest)
	}
	b.undecryptableRequests.mu.Lock()
	queued := len(b.undecryptableRequests.jobs)
	b.undecryptableRequests.mu.Unlock()
	if queued != 0 {
		t.Fatalf("sender_drop queued %d rerequest(s)", queued)
	}
	job := undecryptableRequest{info: info, chat: chat.String()}
	if !b.requestUndecryptable(&job) {
		t.Fatal("ineligible sender_drop job not settled")
	}
	b.restoreUndecryptableRequests()
	b.undecryptableRequests.mu.Lock()
	restored := len(b.undecryptableRequests.jobs)
	b.undecryptableRequests.mu.Unlock()
	if restored != 0 {
		t.Fatalf("sender_drop restored %d rerequest(s)", restored)
	}
}
