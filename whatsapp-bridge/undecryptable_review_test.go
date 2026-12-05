package main

import (
	"context"
	"errors"
	"fmt"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"google.golang.org/protobuf/proto"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestUndecryptableConversationScope(t *testing.T) {
	for _, tc := range []struct {
		chat string
		want bool
	}{{"status@broadcast", false}, {"123456789@broadcast", false}, {"123456789@newsletter", false}, {"5511999999999@s.whatsapp.net", true}, {"123456789@lid", true}, {"120363000000000001@g.us", true}} {
		chat, want := tc.chat, tc.want
		t.Run(chat, func(t *testing.T) {
			b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
			jid, err := types.ParseJID(chat)
			if err != nil {
				t.Fatal(err)
			}
			b.handleUndecryptable(&events.UndecryptableMessage{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: jid, Sender: jid}, ID: "scope", Timestamp: time.Now()}})
			if b.isUndecryptable(chat, "scope") != want {
				t.Fatal("marker scope")
			}
			b.undecryptableRequests.mu.Lock()
			queued := len(b.undecryptableRequests.jobs) > 0
			b.undecryptableRequests.mu.Unlock()
			if queued != want || b.metrics.undecryptable[2].Load() != 1 {
				t.Fatal("request or metric scope")
			}
		})
	}
}

func TestUndecryptableSettledJobsReleaseCapacity(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	r := &b.undecryptableRequests
	r.jobs = map[string]undecryptableRequest{}
	for i := range undecryptableRequestCapacity {
		r.jobs[time.Unix(int64(i), 0).String()] = undecryptableRequest{chat: "5511999999999@s.whatsapp.net", info: types.MessageInfo{ID: "healed"}, expires: time.Now().Add(time.Hour)}
	}
	r.wake = make(chan struct{}, 1)
	b.undecryptableWait = func(ctx context.Context, _ time.Duration, _ <-chan struct{}) bool { <-ctx.Done(); return false }
	b.queueUndecryptableRequest(types.MessageInfo{ID: "still-unreadable"}, "5511999999999@s.whatsapp.net")
	r.mu.Lock()
	size := len(r.jobs)
	remembered := len(r.seen)
	r.mu.Unlock()
	if size != 1 || remembered != 0 || b.metrics.undecryptableRequests[3].Load() != 0 {
		t.Fatal("healed jobs occupied recovery capacity")
	}
}

func TestUndecryptableDeniedChatDoesNotQueue(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	b.Policy = chatPolicyHandle{resolve: func() chatPolicy { return parseChatPolicy("120363000000000001@g.us") }}
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: "denied", Timestamp: time.Now()}})
	if !b.isUndecryptable(chat.String(), "denied") || len(b.undecryptableRequests.jobs) != 0 {
		t.Fatal("denied chat must archive without taking a queue slot")
	}
}

func TestUndecryptableAuthenticatedSendRetries(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	b.UndecryptableDelay = time.Hour
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: "transient", Timestamp: time.Now()}
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	calls := 0
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error {
		calls++
		if calls == 1 {
			return errors.New("transient")
		}
		return nil
	}
	b.Connected = func() bool { return true }
	b.sessionReady = func() bool { return false }
	if done, _ := b.requestUndecryptable(info, chat.String()); done || calls != 0 {
		t.Fatal("socket alone admitted send")
	}
	b.sessionReady = func() bool { return true }
	if done, _ := b.requestUndecryptable(info, chat.String()); done {
		t.Fatal("failed attempt settled")
	}
	if done, sent := b.requestUndecryptable(info, chat.String()); !done || !sent || calls != 2 {
		t.Fatal("transient failure not retried")
	}
	if b.metrics.undecryptableRequests[1].Load() != 1 || b.undecryptableRequests.tokens > 3.01 {
		t.Fatal("failed attempts must count and spend their token")
	}
}

func TestUndecryptableRestartRestoresRecentMarkers(t *testing.T) {
	ms, _ := lockedProductionStore(t)
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	seedChats(t, ms, chat.String())
	for _, id := range []string{"recent", "old", "view-once"} {
		stamp := time.Now()
		if id == "old" {
			stamp = stamp.Add(-25 * time.Hour)
		}
		if err := ms.StoreMessage(storedMessage{ID: id, ChatJID: chat.String(), Sender: chat.String(), MediaType: "undecryptable", Timestamp: stamp}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ms.db.Exec(`UPDATE messages SET undecryptable_rerequest=0 WHERE id='view-once'`); err != nil {
		t.Fatal(err)
	}
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))
	b.sessionReady = func() bool { return true }
	b.UndecryptableDelay = -time.Second
	sent := make(chan string, 1)
	b.UnavailableRequest = func(_ context.Context, info types.MessageInfo) error { sent <- info.ID; return nil }
	b.handleEvent(&events.Connected{}, nil)
	select {
	case id := <-sent:
		if id != "recent" {
			t.Fatal(id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup marker not recovered")
	}
	for _, query := range []string{`SELECT EXISTS(SELECT 1 FROM messages WHERE media_type='undecryptable')`, `SELECT COUNT(*) FROM messages WHERE media_type='undecryptable' AND timestamp>'2026-01-01'`, `SELECT id FROM messages WHERE media_type='undecryptable' ORDER BY timestamp DESC,chat_jid,id LIMIT 256`} {
		rows, err := ms.db.Query("EXPLAIN QUERY PLAN " + query)
		if err != nil {
			t.Fatal(err)
		}
		used := false
		for rows.Next() {
			var a, c, d int
			var detail string
			if err := rows.Scan(&a, &c, &d, &detail); err != nil {
				t.Fatal(err)
			}
			used = used || strings.Contains(detail, "idx_messages_undecryptable")
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil || !used {
			t.Fatal("marker query did not use partial index", err)
		}
	}
}

func TestUndecryptableRedeliveryAfterCancel(t *testing.T) {
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	for _, control := range []bool{false, true} {
		mapping := &mockLIDStore{}
		b := testBridge(t, newTestClient(mapping), newTestMessageStore(t), installRecordingLogger(t))
		stamp := time.Now().Truncate(time.Second)
		info := types.MessageInfo{MessageSource: types.MessageSource{Chat: lid, Sender: lid}, ID: "shutdown", Timestamp: stamp}
		b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
		mapping.pnByLID = map[types.JID]types.JID{lid: phone}
		mapping.lidByPN = map[types.JID]types.JID{phone: lid}
		b.cancel()
		info.Chat = phone
		info.Sender = phone
		info.Timestamp = stamp.Add(time.Hour)
		payload := &waE2E.Message{Conversation: proto.String("recovered")}
		if control {
			payload = &waE2E.Message{}
		}
		b.handleMessage(&events.Message{Info: info, Message: payload})
		var markers int
		if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE media_type='undecryptable'`).Scan(&markers); err != nil || markers != 0 {
			t.Fatal(markers, err)
		}
		if !control {
			var raw any
			if err := b.Store.db.QueryRow(`SELECT timestamp FROM messages WHERE id=?`, info.ID).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) {
				t.Fatal(raw, err)
			}
		}
	}
}

func TestUndecryptableMarkerOnlyChatLifecycle(t *testing.T) {
	for _, preserve := range []bool{false, true} {
		b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
		chat := types.NewJID("5511999999999", types.DefaultUserServer)
		info := types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: "anonymous", Timestamp: time.Now()}
		b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
		var raw any
		if err := b.Store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid=?`, chat.String()).Scan(&raw); err != nil || raw != nil {
			t.Fatal(raw, err)
		}
		if preserve {
			if err := b.Store.EnsureChat(chat.String(), "Alice"); err != nil {
				t.Fatal(err)
			}
		}
		b.handleMessage(&events.Message{Info: info, Message: &waE2E.Message{}})
		var count int
		if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid=?`, chat.String()).Scan(&count); err != nil || (count == 1) != preserve {
			t.Fatal(count, err)
		}
	}
}

func TestUndecryptableReactionAndHistoryRetryTwins(t *testing.T) {
	for _, history := range []bool{false, true} {
		phone := types.NewJID("5511999999999", types.DefaultUserServer)
		lid := types.NewJID("123456789", types.HiddenUserServer)
		mapping := &mockLIDStore{}
		b := testBridge(t, newTestClient(mapping), newTestMessageStore(t), installRecordingLogger(t))
		stamp := time.Now().Truncate(time.Second)
		info := types.MessageInfo{MessageSource: types.MessageSource{Chat: lid, Sender: lid}, ID: "pointer", Timestamp: stamp}
		b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
		mapping.pnByLID = map[types.JID]types.JID{lid: phone}
		mapping.lidByPN = map[types.JID]types.JID{phone: lid}
		info.Chat = phone
		info.Sender = phone
		info.Timestamp = stamp.Add(time.Hour)
		if history {
			attempts := 0
			b.StoreRetryDelays = []time.Duration{0}
			b.historyBatchWriter = func(fn func(*messageBatch) error) error {
				attempts++
				if attempts == 1 {
					return codedError(5)
				}
				return b.Store.Batch(fn)
			}
			b.handleHistorySync(&events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{{ID: proto.String(phone.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(info.ID)}, MessageTimestamp: proto.Uint64(uint64(info.Timestamp.Unix())), Message: &waE2E.Message{Conversation: proto.String("replayed")}}}}}}}}) //nolint:gosec // positive fixture timestamp
			if attempts < 2 {
				t.Fatal("history did not retry")
			}
		} else {
			b.handleMessage(&events.Message{Info: info, Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String("original")}, Text: proto.String("👍")}}})
		}
		var count int
		var raw any
		if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id=?`, info.ID).Scan(&count); err != nil || count != 1 {
			t.Fatal(count, err)
		}
		if err := b.Store.db.QueryRow(`SELECT timestamp FROM messages WHERE id=? AND chat_jid=?`, info.ID, phone.String()).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) {
			t.Fatal(raw, err)
		}
	}
}

func TestUndecryptableBatchFastPathAndNewMarker(t *testing.T) {
	ms := newTestMessageStore(t)
	chat := "5511999999999@s.whatsapp.net"
	seedChats(t, ms, chat)
	stamp := time.Now().Truncate(time.Second)
	if err := ms.Batch(func(batch *messageBatch) error {
		for _, id := range []string{"first", "second"} {
			if err := batch.StoreMessage(storedMessage{ID: id, ChatJID: chat, Content: "text", Timestamp: stamp}); err != nil {
				return err
			}
		}
		if !batch.markersChecked || batch.markersActive {
			t.Fatal("normal batch did not cache marker absence")
		}
		if err := batch.StoreMessage(storedMessage{ID: "new-marker", ChatJID: chat, MediaType: "undecryptable", Timestamp: stamp}); err != nil {
			return err
		}
		if !batch.markersActive {
			t.Fatal("same-batch marker not detected")
		}
		return batch.StoreMessage(storedMessage{ID: "new-marker", ChatJID: chat, Content: "real", Timestamp: stamp.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	var raw any
	if err := ms.db.QueryRow(`SELECT timestamp FROM messages WHERE id='new-marker'`).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) {
		t.Fatal(raw, err)
	}
}

func TestUndecryptableLimitCountsJobOnce(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	b.sessionReady = func() bool { return true }
	b.UndecryptableDelay = time.Hour
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: "limited-once", Timestamp: time.Now()}
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	b.undecryptableRequests.refilled = time.Now()
	b.requestUndecryptable(info, chat.String())
	b.requestUndecryptable(info, chat.String())
	if b.metrics.undecryptableRequests[2].Load() != 1 {
		t.Fatal("rate-limit counter counts polls")
	}
	if !strings.Contains(b.renderMetrics(), `result="expired"} 0`) {
		t.Fatal("missing expired zero series")
	}
}

func TestUndecryptableFIFOAndSentMemory(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	b.sessionReady = func() bool { return true }
	b.UndecryptableDelay = time.Hour
	waiting := make(chan struct{}, 1)
	resume := make(chan struct{})
	b.undecryptableWait = func(ctx context.Context, _ time.Duration, _ <-chan struct{}) bool {
		select {
		case waiting <- struct{}{}:
		case <-ctx.Done():
			return false
		}
		select {
		case <-resume:
			return true
		case <-ctx.Done():
			return false
		}
	}
	sent := make(chan string, 2)
	b.UnavailableRequest = func(_ context.Context, info types.MessageInfo) error { sent <- info.ID; return nil }
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	for _, id := range []string{"old", "new"} {
		b.handleUndecryptable(&events.UndecryptableMessage{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: id, Timestamp: time.Now()}})
	}
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("worker not waiting")
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	for key, job := range r.jobs {
		job.ready = time.Now().Add(-time.Hour)
		job.queued = time.Unix(1, 0)
		if job.info.ID == "new" {
			job.queued = time.Unix(2, 0)
		}
		r.jobs[key] = job
	}
	r.mu.Unlock()
	resume <- struct{}{}
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("worker not settled")
	}
	for _, want := range []string{"old", "new"} {
		select {
		case got := <-sent:
			if got != want {
				t.Fatal("pending jobs not FIFO", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("queued send missing")
		}
	}
	r.mu.Lock()
	pending, remembered := len(r.jobs), len(r.seen)
	r.mu.Unlock()
	if pending != 0 || remembered != 2 {
		t.Fatal(pending, remembered)
	}
	b.queueUndecryptableRequest(types.MessageInfo{ID: "old"}, chat.String())
	r.mu.Lock()
	pending = len(r.jobs)
	r.mu.Unlock()
	if pending != 0 {
		t.Fatal("sent ID requested twice")
	}
}

func TestUndecryptableRestoreNewestCapacity(t *testing.T) {
	ms := newTestMessageStore(t)
	chat := "5511999999999@s.whatsapp.net"
	seedChats(t, ms, chat)
	now := time.Now()
	if err := ms.Batch(func(batch *messageBatch) error {
		for i := range undecryptableRequestCapacity + 4 {
			if err := batch.StoreMessage(storedMessage{ID: fmt.Sprintf("restore-%03d", i), ChatJID: chat, MediaType: "undecryptable", Timestamp: now.Add(-time.Duration(i) * time.Second)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))
	b.UndecryptableDelay = time.Hour
	b.undecryptableWait = func(ctx context.Context, _ time.Duration, _ <-chan struct{}) bool { <-ctx.Done(); return false }
	b.loadUndecryptableMarkers()
	r := &b.undecryptableRequests
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.jobs) != undecryptableRequestCapacity {
		t.Fatal(len(r.jobs))
	}
	if _, old := r.jobs[chat+"\x00restore-259"]; old {
		t.Fatal("restore preferred older marker")
	}
	if _, newest := r.jobs[chat+"\x00restore-000"]; !newest {
		t.Fatal("newest marker omitted")
	}
}
