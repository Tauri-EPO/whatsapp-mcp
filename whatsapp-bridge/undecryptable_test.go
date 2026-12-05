package main

import (
	"context"
	"database/sql"
	"fmt"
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

func TestUndecryptableCanonicalMarkerAndReplacement(t *testing.T) {
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	for _, address := range []types.JID{phone, lid} {
		for _, history := range []bool{false, true} {
			for _, media := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/history=%t/media=%t", address.Server, history, media), func(t *testing.T) {
					rec := installRecordingLogger(t)
					b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: phone}}), newTestMessageStore(t), rec)
					stamp := time.Now().UTC().Truncate(time.Second)
					info := types.MessageInfo{MessageSource: types.MessageSource{Chat: address, Sender: address}, ID: "marker", Timestamp: stamp}
					b.handleEvent(&events.UndecryptableMessage{Info: info, IsUnavailable: true}, nil)
					var kind, content, sender, server string
					if err := b.Store.db.QueryRow(`SELECT media_type, content, sender, sender_server FROM messages WHERE id='marker' AND chat_jid=?`, phone.String()).Scan(&kind, &content, &sender, &server); err != nil {
						t.Fatal(err)
					}
					if kind != "undecryptable" || content != "" || sender != phone.User || server != phone.Server {
						t.Fatalf("bad marker: %q %q %q %q", kind, content, sender, server)
					}
					if strings.Count(rec.String(), "[WARN]") != 1 || b.metrics.undecryptable[0].Load() != 1 || b.metrics.messagesStored.Load() != 0 {
						t.Fatal(rec.String())
					}
					// Simulate restart: the durable timestamp must suffice alone.
					b.origTimes = newOriginalTimestamps()
					payload := &waE2E.Message{Conversation: proto.String("hello")}
					wantKind := ""
					if media {
						payload = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("hello")}}
						wantKind = "image"
					}
					later := stamp.Add(time.Hour)
					if history {
						b.handleHistorySync(&events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{{ID: proto.String(phone.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(info.ID), FromMe: proto.Bool(false)}, MessageTimestamp: proto.Uint64(uint64(later.Unix())), Message: payload}}}}}}}) //nolint:gosec // positive fixture timestamp
					} else {
						info.Timestamp = later
						b.handleMessage(&events.Message{Info: info, Message: payload})
					}
					var raw any
					if err := b.Store.db.QueryRow(`SELECT media_type, content, timestamp FROM messages WHERE id='marker' AND chat_jid=?`, phone.String()).Scan(&kind, &content, &raw); err != nil {
						t.Fatal(err)
					}
					if kind != wantKind || content != "hello" || !anchorTime(raw).Equal(stamp) {
						t.Fatalf("replacement %q %q %v", kind, content, raw)
					}
					b.handleUndecryptable(&events.UndecryptableMessage{Info: info, IsUnavailable: true})
					if err := b.Store.db.QueryRow(`SELECT media_type FROM messages WHERE id='marker' AND chat_jid=?`, phone.String()).Scan(&kind); err != nil || kind != wantKind {
						t.Fatalf("duplicate changed real row: %q %v", kind, err)
					}
				})
			}
		}
	}
}

func TestUndecryptableRequests(t *testing.T) {
	for _, mode := range []string{"sent", "unavailable", "view_once", "hidden", "replaced", "disconnected", "denied", "limited", "failed"} {
		t.Run(mode, func(t *testing.T) {
			b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
			phone := types.NewJID("5511999999999", types.DefaultUserServer)
			info := types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: phone}, ID: "request", Timestamp: time.Now()}
			b.Connected = func() bool { return mode != "disconnected" }
			b.sessionReady = b.Connected
			b.UndecryptableDelay = time.Hour // explicitly invoke the post-delay check below
			calls := 0
			b.UnavailableRequest = func(_ context.Context, got types.MessageInfo) error {
				calls++
				if got.Chat != phone {
					t.Error("wire chat changed")
				}
				if mode == "failed" {
					return fmt.Errorf("test failure")
				}
				return nil
			}
			v := &events.UndecryptableMessage{Info: info, IsUnavailable: mode == "unavailable"}
			if mode == "view_once" {
				v.UnavailableType = "view_once"
			}
			if mode == "hidden" {
				v.DecryptFailMode = events.DecryptFailHide
			}
			b.handleUndecryptable(v)
			b.handleUndecryptable(v)
			if mode == "view_once" || mode == "hidden" {
				if len(b.undecryptableRequests.jobs) != 0 {
					t.Fatal("queued excluded request")
				}
				return
			}
			if len(b.undecryptableRequests.jobs) != 1 {
				t.Fatal("request not deduplicated")
			}
			if mode == "replaced" {
				if _, err := b.Store.db.Exec(`UPDATE messages SET media_type='', content='hello'`); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "denied" {
				b.Policy = chatPolicyHandle{resolve: func() chatPolicy { return parseChatPolicy("120363000000000001@g.us") }}
			}
			if mode == "limited" {
				b.undecryptableRequests.refilled = time.Now()
				b.undecryptableRequests.tokens = 0
			}
			b.requestUndecryptable(info, phone.String())
			want := 0
			if mode == "sent" || mode == "failed" || mode == "unavailable" {
				want = 1
			}
			if calls != want {
				t.Fatalf("calls %d want %d", calls, want)
			}
			index := map[string]int{"sent": 0, "failed": 1, "limited": 2}
			if i, ok := index[mode]; ok && b.metrics.undecryptableRequests[i].Load() != 1 {
				t.Fatal("missing result metric")
			}
		})
	}
}

func TestUndecryptableDelayedRequest(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	b.Connected = func() bool { return true }
	b.sessionReady = b.Connected
	b.ReadOnly = readOnlyPolicy{enabled: true}
	b.UndecryptableDelay = time.Nanosecond
	sent := make(chan struct{}, 1)
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { sent <- struct{}{}; return nil }
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: phone}, ID: "delay", Timestamp: time.Now()}})
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not run")
	}
}

func TestUndecryptableBurstAndFixedMetrics(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	b.Connected = func() bool { return true }
	b.sessionReady = b.Connected
	b.UndecryptableDelay = time.Hour
	calls := 0
	b.UnavailableRequest = func(context.Context, types.MessageInfo) error { calls++; return nil }
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	for i := range 6 {
		info := types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: phone}, ID: fmt.Sprintf("burst-%d", i), Timestamp: time.Now()}
		b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
		b.requestUndecryptable(info, phone.String())
	}
	if calls != 5 || b.metrics.undecryptableRequests[2].Load() != 1 {
		t.Fatalf("burst calls=%d", calls)
	}
	for _, label := range []string{`reason="unavailable"`, `reason="unavailable_view_once"`, `reason="decrypt_failed"`, `reason="decrypt_failed_hidden"`, `result="sent"`, `result="failed"`, `result="rate_limited"`} {
		if !strings.Contains(b.renderMetrics(), label) {
			t.Errorf("missing metric label %s", label)
		}
	}
}

func TestUndecryptableDoesNotEstablishReceiptOriginal(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: phone, IsFromMe: true}, ID: "own-marker", Timestamp: time.Now()}
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info, IsUnavailable: true})
	b.storePeerReceipts(&events.Receipt{MessageSource: types.MessageSource{Chat: phone, Sender: phone}, MessageIDs: []types.MessageID{info.ID}, Type: types.ReceiptTypeRead, Timestamp: time.Now()})
	var count int
	if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM message_receipts`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("marker receipts=%d err=%v", count, err)
	}
	if err := settleArchivedPendingReceipts(b.Store.db, phone.String(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM pending_receipts`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("pending evidence=%d err=%v", count, err)
	}
	b.handleMessage(&events.Message{Info: info, Message: &waE2E.Message{Conversation: proto.String("hello")}})
	if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM message_receipts`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("real receipts=%d err=%v", count, err)
	}
}

func TestUndecryptableControlStanzaCleanup(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: phone}, ID: "control", Timestamp: time.Now()}
	info.Category = "peer"
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	if b.isUndecryptable(phone.String(), info.ID) {
		t.Fatal("peer marker")
	}
	info.Category = ""
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	b.handleMessage(&events.Message{Info: info, Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_APP_STATE_SYNC_KEY_SHARE.Enum()}}})
	if b.isUndecryptable(phone.String(), info.ID) {
		t.Fatal("control marker survived decryption")
	}
	b.handleMessage(&events.Message{Info: info, Message: &waE2E.Message{Conversation: proto.String("hello")}})
	b.clearUndecryptableMarker(phone.String(), info.ID)
	var content string
	if err := b.Store.db.QueryRow(`SELECT content FROM messages WHERE id=? AND chat_jid=?`, info.ID, phone.String()).Scan(&content); err != nil || content != "hello" {
		t.Fatal(content, err)
	}
}

func TestUndecryptableOriginalDefersEdit(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	stamp := time.Now()
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: phone}, ID: "original", Timestamp: stamp}
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	editInfo := info
	editInfo.ID = "edit"
	b.handleMessage(&events.Message{Info: editInfo, Message: pendingEditMessage(info.ID, "edited", stamp.Add(time.Minute), true)})
	var content string
	if err := b.Store.db.QueryRow(`SELECT content FROM messages WHERE id=?`, info.ID).Scan(&content); err != nil || content != "" {
		t.Fatal(content, err)
	}
	b.handleMessage(&events.Message{Info: info, Message: &waE2E.Message{Conversation: proto.String("original")}})
	var original string
	if err := b.Store.db.QueryRow(`SELECT content,original_content FROM messages WHERE id=?`, info.ID).Scan(&content, &original); err != nil || content != "edited" || original != "original" {
		t.Fatal(content, original, err)
	}
}

func TestUndecryptableTwinReplacement(t *testing.T) {
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("123456789", types.HiddenUserServer)
	for _, history := range []bool{false, true} {
		t.Run(fmt.Sprint(history), func(t *testing.T) {
			mapping := &mockLIDStore{}
			b := testBridge(t, newTestClient(mapping), newTestMessageStore(t), installRecordingLogger(t))
			stamp := time.Now().Truncate(time.Second)
			info := types.MessageInfo{MessageSource: types.MessageSource{Chat: lid, Sender: lid}, ID: "late-map", Timestamp: stamp}
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			mapping.pnByLID = map[types.JID]types.JID{lid: phone}
			mapping.lidByPN = map[types.JID]types.JID{phone: lid}
			info.Chat, info.Sender, info.Timestamp = phone, phone, stamp.Add(time.Hour)
			payload := &waE2E.Message{Conversation: proto.String("recovered")}
			if history {
				b.handleHistorySync(&events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_RECENT.Enum(), Conversations: []*waHistorySync.Conversation{{ID: proto.String(phone.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(info.ID)}, MessageTimestamp: proto.Uint64(uint64(info.Timestamp.Unix())), Message: payload}}}}}}}) //nolint:gosec // positive fixture timestamp
			} else {
				b.handleMessage(&events.Message{Info: info, Message: payload})
			}
			var count int
			var raw any
			if err := b.Store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id=?`, info.ID).Scan(&count); err != nil || count != 1 {
				t.Fatal(count, err)
			}
			if err := b.Store.db.QueryRow(`SELECT timestamp FROM messages WHERE id=? AND chat_jid=?`, info.ID, phone.String()).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) {
				t.Fatal(raw, err)
			}
		})
	}
	for _, chats := range [][2]string{{phone.String(), lid.String()}, {lid.String(), phone.String()}} {
		b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
		seedChats(t, b.Store, chats[0], chats[1])
		stamp := time.Now().Truncate(time.Second)
		if err := b.Store.StoreMessage(storedMessage{ID: "twin", ChatJID: chats[0], MediaType: "undecryptable", Timestamp: stamp}); err != nil {
			t.Fatal(err)
		}
		if err := b.Store.StoreMessage(storedMessage{ID: "twin", ChatJID: chats[1], PendingChatAlias: chats[0], Content: "real", Timestamp: stamp.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if b.isUndecryptable(chats[0], "twin") {
			t.Fatal("twin marker remained")
		}
	}
}

func TestUndecryptableSenderNamespace(t *testing.T) {
	for _, server := range []string{types.DefaultUserServer, types.HiddenUserServer, "hosted", ""} {
		rec := installRecordingLogger(t)
		b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), rec)
		phone := types.NewJID("5511999999999", types.DefaultUserServer)
		sender := types.NewJID("123456789", server)
		info := types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: sender}, ID: "namespace", Timestamp: time.Now()}
		b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
		var gotUser string
		var gotServer sql.NullString
		if err := b.Store.db.QueryRow(`SELECT sender,sender_server FROM messages WHERE id=?`, info.ID).Scan(&gotUser, &gotServer); err != nil {
			t.Fatal(err)
		}
		logged := gotUser
		if gotServer.Valid {
			logged += "@" + gotServer.String
		}
		if !strings.Contains(rec.String(), "sender="+logged+" unavailable=") {
			t.Fatal("logged sender differs from stored namespace")
		}
		user, namespace := splitSenderJID(storedSender(resolveUserJID(b.currentClient(), sender, senderAltForMessage(b.currentClient(), info))))
		if gotUser != user || (namespace == nil && gotServer.Valid) || (namespace != nil && gotServer.String != namespace) {
			t.Fatalf("namespace %q %v", gotUser, gotServer)
		}
	}
}

func TestUndecryptableDuplicateDoesNotAdvanceChat(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	phone := types.NewJID("5511999999999", types.DefaultUserServer)
	stamp := time.Now().Truncate(time.Second)
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: phone}, ID: "duplicate", Timestamp: stamp}
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	info.Timestamp = stamp.Add(time.Hour)
	b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
	var raw any
	if err := b.Store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid=?`, phone.String()).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) {
		t.Fatal(raw, err)
	}
}

func TestUndecryptableQueueRetainsRefusedRequests(t *testing.T) {
	for _, refusal := range []string{"offline", "tokens", "expired"} {
		t.Run(refusal, func(t *testing.T) {
			b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
			var connected atomic.Bool
			connected.Store(refusal != "offline")
			b.Connected = connected.Load
			b.sessionReady = connected.Load
			b.UndecryptableDelay = -time.Second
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
			sent := make(chan struct{}, 1)
			b.UnavailableRequest = func(context.Context, types.MessageInfo) error { sent <- struct{}{}; return nil }
			b.undecryptableRequests.refilled = time.Now()
			phone := types.NewJID("5511999999999", types.DefaultUserServer)
			info := types.MessageInfo{MessageSource: types.MessageSource{Chat: phone, Sender: phone}, ID: "queued", Timestamp: time.Now()}
			b.handleUndecryptable(&events.UndecryptableMessage{Info: info})
			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not reach wait")
			}
			r := &b.undecryptableRequests
			r.mu.Lock()
			if len(r.jobs) != 1 {
				t.Error("refused job lost")
			}
			for key, job := range r.jobs {
				job.ready = time.Now().Add(-time.Second)
				if refusal == "expired" {
					job.expires = time.Now().Add(-time.Second)
				}
				r.jobs[key] = job
			}
			r.tokens = 5
			r.refilled = time.Now()
			r.mu.Unlock()
			connected.Store(true)
			resume <- struct{}{}
			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not settle")
			}
			if refusal == "expired" {
				select {
				case <-sent:
					t.Fatal("expired request sent")
				default:
				}
			} else {
				select {
				case <-sent:
				default:
					t.Fatal("refused request never resumed")
				}
			}
			r.mu.Lock()
			remaining := len(r.jobs)
			r.mu.Unlock()
			if remaining != 0 {
				t.Fatal("settled job retained")
			}
		})
	}
}

func TestUndecryptableQueueCapacityDrop(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	r := &b.undecryptableRequests
	r.jobs = map[string]undecryptableRequest{}
	for i := range undecryptableRequestCapacity {
		id := fmt.Sprint(i)
		seedChats(t, b.Store, "5511999999999@s.whatsapp.net")
		if err := b.Store.StoreMessage(storedMessage{ID: id, ChatJID: "5511999999999@s.whatsapp.net", MediaType: "undecryptable", Timestamp: time.Now()}); err != nil {
			t.Fatal(err)
		}
		r.jobs[id] = undecryptableRequest{info: types.MessageInfo{ID: id}, chat: "5511999999999@s.whatsapp.net", expires: time.Now().Add(time.Hour)}
	}
	b.queueUndecryptableRequest(types.MessageInfo{ID: "overflow"}, "5511999999999@s.whatsapp.net")
	if b.metrics.undecryptableRequests[3].Load() != 1 || len(r.jobs) != undecryptableRequestCapacity || r.running {
		t.Fatal("capacity drop not bounded and counted")
	}
}

func TestUndecryptablePeerHistoryGuard(t *testing.T) {
	for _, marker := range []bool{false, true} {
		t.Run(fmt.Sprint(marker), func(t *testing.T) {
			b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
			fixture := shareHistoryFixture(1)
			conv := fixture.Data.Conversations[0]
			row := conv.Messages[0].Message
			seedChats(t, b.Store, conv.GetID())
			kind, content := "", "authoritative"
			if marker {
				kind, content = "undecryptable", ""
			}
			if err := b.Store.StoreMessage(storedMessage{ID: row.Key.GetID(), ChatJID: conv.GetID(), Content: content, MediaType: kind, Timestamp: time.Now()}); err != nil {
				t.Fatal(err)
			}
			row.Message = &waE2E.Message{Conversation: proto.String("peer recovered")}
			b.handleHistorySyncWithSharesContext(b.ctx, fixture, false, true)
			if err := b.Store.db.QueryRow(`SELECT content,media_type FROM messages WHERE id=? AND chat_jid=?`, row.Key.GetID(), conv.GetID()).Scan(&content, &kind); err != nil {
				t.Fatal(err)
			}
			if marker {
				if content != "peer recovered" || kind != "" {
					t.Fatal(content, kind)
				}
			} else if content != "authoritative" {
				t.Fatal("peer replaced real row")
			}
		})
	}
}

func TestUndecryptableMetricFamilyOrdering(t *testing.T) {
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
	text := b.renderMetrics()
	firstEnd := strings.LastIndex(text, "whatsapp_bridge_undecryptable_total{")
	secondStart := strings.Index(text, "# HELP whatsapp_bridge_undecryptable_rerequests_total")
	if firstEnd < 0 || secondStart < firstEnd {
		t.Fatal("metric families interleaved")
	}
	if !strings.Contains(text, `result="dropped"} 0`) {
		t.Fatal("missing zero drop series")
	}
}

func TestUndecryptableChatTimeRetryAndDiagnostic(t *testing.T) {
	ms, lock := lockedProductionStore(t)
	rec := installRecordingLogger(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, rec)
	chat := "5511999999999@s.whatsapp.net"
	seedChats(t, ms, chat)
	release := lock()
	attempts := 0
	b.storeRetryWait = func(time.Duration) bool { attempts++; release(); return true }
	stamp := time.Now().Truncate(time.Second)
	b.storeMarkerChatTime(chat, stamp)
	if attempts != 1 {
		t.Fatalf("retry waits=%d", attempts)
	}
	var raw any
	if err := ms.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid=?`, chat).Scan(&raw); err != nil || !anchorTime(raw).Equal(stamp) {
		t.Fatal(raw, err)
	}
	if _, err := ms.db.Exec(`CREATE TRIGGER refuse_marker_time BEFORE UPDATE ON chats BEGIN SELECT RAISE(ABORT,'controlled marker time failure'); END`); err != nil {
		t.Fatal(err)
	}
	b.storeMarkerChatTime(chat, stamp.Add(time.Hour))
	if !strings.Contains(rec.String(), "controlled marker time failure") {
		t.Fatal("chat-time diagnostic omitted error")
	}
}

func TestUndecryptableOutboundEditRefused(t *testing.T) {
	ms := seedEditStore(t)
	if _, err := ms.db.Exec(`UPDATE messages SET media_type='undecryptable',content='' WHERE id='MINE'`); err != nil {
		t.Fatal(err)
	}
	h := handleEditMessage(ms, func(context.Context, types.JID, types.MessageID, string) (int64, error) {
		t.Fatal("marker edited remotely")
		return 0, nil
	}, chatPolicy{}, storeWriteOwner(t, ms))
	code, _ := efPost(t, h, `{"chat_jid":"`+efChat+`","message_id":"MINE","text":"edited"}`)
	if code != 404 {
		t.Fatalf("marker edit status=%d", code)
	}
}
