package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type chatStateSnapshotStore struct {
	store.AppStateStore
	mu    sync.Mutex
	names []string
	err   error
}

func (s *chatStateSnapshotStore) DeleteAppStateVersion(_ context.Context, name string) error {
	s.mu.Lock()
	s.names = append(s.names, name)
	s.mu.Unlock()
	return s.err
}

func TestChatStateSchemaMigrationIdempotent(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	dbPath := filepath.Join(storeDir(), "messages.db")
	db, err := openMessagesDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`
		CREATE TABLE chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		CREATE TABLE messages (
			id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
			is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT,
			media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
			PRIMARY KEY (id, chat_jid)
		);
		CREATE TABLE calls (
			call_id TEXT, chat_jid TEXT, from_jid TEXT, timestamp TIMESTAMP,
			is_from_me BOOLEAN, call_type TEXT, is_group BOOLEAN, result TEXT,
			duration_sec INTEGER, ended_at TIMESTAMP, reason TEXT,
			PRIMARY KEY (call_id, chat_jid)
		);
		INSERT INTO chats (jid, name, last_message_time)
		VALUES ('5511999999999@s.whatsapp.net', 'Alice', '2026-09-04 10:00:00+00:00');
	`); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := ensureMessageStoreSchema(db); err != nil {
			t.Fatal(err)
		}
	}

	ms := &MessageStore{db: db}
	state, err := ms.GetChatState("5511999999999@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}
	if state != (ChatState{}) {
		t.Fatalf("unexpected default state: %+v", state)
	}
	var name string
	if err := db.QueryRow(`SELECT name FROM chats WHERE jid = '5511999999999@s.whatsapp.net'`).Scan(&name); err != nil || name != "Alice" {
		t.Fatalf("existing chat name damaged: name=%q err=%v", name, err)
	}
}

func TestChatStateArchiveMonotonicAndPreservesMetadata(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(nil), ms, testLogger())
	chatJID := types.NewJID("5511999999999", types.DefaultUserServer)
	msgTime := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
	if err := ms.StoreChat(chatJID.String(), "Alice", msgTime); err != nil {
		t.Fatal(err)
	}

	t2 := time.UnixMilli(1770000002000)
	b.handleEvent(&events.Archive{
		JID:       chatJID,
		Timestamp: t2,
		Action:    &waSyncAction.ArchiveChatAction{Archived: proto.Bool(true)},
	}, nil)

	state, err := ms.GetChatState(chatJID.String())
	if err != nil || !state.Archived || state.ArchivedUpdatedAt != t2.UnixMilli() {
		t.Fatalf("got %+v err=%v", state, err)
	}

	// Stale replay must not overwrite newer archive state.
	t1 := time.UnixMilli(1770000001000)
	b.handleEvent(&events.Archive{
		JID:          chatJID,
		Timestamp:    t1,
		FromFullSync: true,
		Action:       &waSyncAction.ArchiveChatAction{Archived: proto.Bool(false)},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || !state.Archived || state.ArchivedUpdatedAt != t2.UnixMilli() {
		t.Fatalf("stale replay overwrote state: %+v err=%v", state, err)
	}

	// Equal timestamp updates (eventTs >= storedUpdatedAt).
	b.handleEvent(&events.Archive{
		JID:       chatJID,
		Timestamp: t2,
		Action:    &waSyncAction.ArchiveChatAction{Archived: proto.Bool(false)},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || state.Archived || state.ArchivedUpdatedAt != t2.UnixMilli() {
		t.Fatalf("equal timestamp did not apply: %+v err=%v", state, err)
	}

	// Newer archive applies and preserves chat name/last_message_time.
	t3 := time.UnixMilli(1770000003000)
	b.handleEvent(&events.Archive{
		JID:       chatJID,
		Timestamp: t3,
		Action:    &waSyncAction.ArchiveChatAction{Archived: proto.Bool(true)},
	}, nil)
	var name, lastMsg string
	if err := ms.db.QueryRow(`SELECT name, CAST(last_message_time AS TEXT) FROM chats WHERE jid = ?`, chatJID.String()).Scan(&name, &lastMsg); err != nil {
		t.Fatal(err)
	}
	if name != "Alice" || lastMsg != dbTime(msgTime) {
		t.Fatalf("chat metadata overwritten: name=%q last_message_time=%q", name, lastMsg)
	}

	// Event arriving before StoreChat leaves name/last_message_time NULL; StoreChat preserves archive state.
	unseen := types.NewJID("5511888888888", types.DefaultUserServer)
	b.handleEvent(&events.Archive{
		JID:       unseen,
		Timestamp: t3,
		Action:    &waSyncAction.ArchiveChatAction{Archived: proto.Bool(true)},
	}, nil)
	var nullName, nullTime *string
	if err := ms.db.QueryRow(`SELECT name, last_message_time FROM chats WHERE jid = ?`, unseen.String()).Scan(&nullName, &nullTime); err != nil {
		t.Fatal(err)
	}
	if nullName != nil || nullTime != nil {
		t.Fatalf("unseen chat fabricated metadata: name=%v time=%v", nullName, nullTime)
	}
	if err := ms.StoreChat(unseen.String(), "Bob", msgTime); err != nil {
		t.Fatal(err)
	}
	state, err = ms.GetChatState(unseen.String())
	if err != nil || !state.Archived || state.ArchivedUpdatedAt != t3.UnixMilli() {
		t.Fatalf("StoreChat clobbered archive state: %+v err=%v", state, err)
	}
}

func TestChatStateMuteSemanticsAndMonotonicity(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(nil), ms, testLogger())
	chatJID := types.NewJID("5511999999999", types.DefaultUserServer)

	t1 := time.UnixMilli(1770000010000)
	// Indefinite mute via -1.
	b.handleEvent(&events.Mute{
		JID:       chatJID,
		Timestamp: t1,
		Action:    &waSyncAction.MuteAction{Muted: proto.Bool(true), MuteEndTimestamp: proto.Int64(-1)},
	}, nil)
	state, err := ms.GetChatState(chatJID.String())
	if err != nil || state.MutedUntil != -1 || state.MutedUpdatedAt != t1.UnixMilli() {
		t.Fatalf("indefinite mute (-1): %+v err=%v", state, err)
	}

	// Timed mute with millisecond timestamp converts to unix seconds.
	t2 := time.UnixMilli(1770000020000)
	futureSec := int64(1893456000) // 2030-01-01T00:00:00Z
	b.handleEvent(&events.Mute{
		JID:       chatJID,
		Timestamp: t2,
		Action:    &waSyncAction.MuteAction{Muted: proto.Bool(true), MuteEndTimestamp: proto.Int64(futureSec * 1000)},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || state.MutedUntil != futureSec || state.MutedUpdatedAt != t2.UnixMilli() {
		t.Fatalf("timed mute (ms): %+v err=%v", state, err)
	}

	// Expired finite mute timestamp is preserved in seconds (MCP evaluates expiry vs now).
	t3 := time.UnixMilli(1770000030000)
	pastSec := int64(1577836800) // 2020-01-01T00:00:00Z
	b.handleEvent(&events.Mute{
		JID:       chatJID,
		Timestamp: t3,
		Action:    &waSyncAction.MuteAction{Muted: proto.Bool(true), MuteEndTimestamp: proto.Int64(pastSec * 1000)},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || state.MutedUntil != pastSec || state.MutedUpdatedAt != t3.UnixMilli() {
		t.Fatalf("expired finite mute: %+v err=%v", state, err)
	}

	// Unmute sets muted_until = 0.
	t4 := time.UnixMilli(1770000040000)
	b.handleEvent(&events.Mute{
		JID:       chatJID,
		Timestamp: t4,
		Action:    &waSyncAction.MuteAction{Muted: proto.Bool(false)},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || state.MutedUntil != 0 || state.MutedUpdatedAt != t4.UnixMilli() {
		t.Fatalf("unmute: %+v err=%v", state, err)
	}

	// Stale mute replay must not re-mute.
	b.handleEvent(&events.Mute{
		JID:          chatJID,
		Timestamp:    t2,
		FromFullSync: true,
		Action:       &waSyncAction.MuteAction{Muted: proto.Bool(true), MuteEndTimestamp: proto.Int64(-1)},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || state.MutedUntil != 0 || state.MutedUpdatedAt != t4.UnixMilli() {
		t.Fatalf("stale replay re-muted chat: %+v err=%v", state, err)
	}

	// Muted=true with nil or 0 MuteEndTimestamp normalizes to indefinite (-1).
	t5 := time.UnixMilli(1770000050000)
	b.handleEvent(&events.Mute{
		JID:       chatJID,
		Timestamp: t5,
		Action:    &waSyncAction.MuteAction{Muted: proto.Bool(true)},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || state.MutedUntil != -1 || state.MutedUpdatedAt != t5.UnixMilli() {
		t.Fatalf("nil end timestamp mute: %+v err=%v", state, err)
	}
}

func TestChatStateMarkChatAsRead(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(nil), ms, testLogger())
	chatJID := types.NewJID("5511999999999", types.DefaultUserServer)

	// Mark unread leaves last_read_time NULL.
	t1 := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)
	b.handleEvent(&events.MarkChatAsRead{
		JID:       chatJID,
		Timestamp: t1,
		Action:    &waSyncAction.MarkChatAsReadAction{Read: proto.Bool(false)},
	}, nil)
	state, err := ms.GetChatState(chatJID.String())
	if err != nil || !state.MarkedUnread || state.MarkedUnreadUpdatedAt != t1.UnixMilli() {
		t.Fatalf("mark unread: %+v err=%v", state, err)
	}
	var lastRead *string
	if err := ms.db.QueryRow(`SELECT CAST(last_read_time AS TEXT) FROM chats WHERE jid = ?`, chatJID.String()).Scan(&lastRead); err != nil {
		t.Fatal(err)
	}
	if lastRead != nil {
		t.Fatalf("mark unread should not set last_read_time, got %q", *lastRead)
	}

	// Mark read clears marked_unread and advances last_read_time from MessageRange.
	rangeTime := time.Date(2026, 9, 4, 11, 45, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 4, 12, 5, 0, 0, time.UTC)
	b.handleEvent(&events.MarkChatAsRead{
		JID:       chatJID,
		Timestamp: t2,
		Action: &waSyncAction.MarkChatAsReadAction{
			Read: proto.Bool(true),
			MessageRange: &waSyncAction.SyncActionMessageRange{
				LastMessageTimestamp: proto.Int64(rangeTime.Unix()),
			},
		},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || state.MarkedUnread || state.MarkedUnreadUpdatedAt != t2.UnixMilli() {
		t.Fatalf("mark read: %+v err=%v", state, err)
	}
	if err := ms.db.QueryRow(`SELECT CAST(last_read_time AS TEXT) FROM chats WHERE jid = ?`, chatJID.String()).Scan(&lastRead); err != nil {
		t.Fatal(err)
	}
	if lastRead == nil || *lastRead != dbTime(rangeTime) {
		t.Fatalf("expected last_read_time=%q, got %v", dbTime(rangeTime), lastRead)
	}

	// Older mark-unread replay must not overwrite newer mark-read.
	b.handleEvent(&events.MarkChatAsRead{
		JID:       chatJID,
		Timestamp: t1,
		Action:    &waSyncAction.MarkChatAsReadAction{Read: proto.Bool(false)},
	}, nil)
	state, err = ms.GetChatState(chatJID.String())
	if err != nil || state.MarkedUnread || state.MarkedUnreadUpdatedAt != t2.UnixMilli() {
		t.Fatalf("stale mark-unread overwrote newer read: %+v err=%v", state, err)
	}

	// Older mark-read must not move last_read_time backwards.
	olderRange := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 9, 4, 12, 6, 0, 0, time.UTC)
	b.handleEvent(&events.MarkChatAsRead{
		JID:       chatJID,
		Timestamp: t3,
		Action: &waSyncAction.MarkChatAsReadAction{
			Read: proto.Bool(true),
			MessageRange: &waSyncAction.SyncActionMessageRange{
				LastMessageTimestamp: proto.Int64(olderRange.Unix()),
			},
		},
	}, nil)
	if err := ms.db.QueryRow(`SELECT CAST(last_read_time AS TEXT) FROM chats WHERE jid = ?`, chatJID.String()).Scan(&lastRead); err != nil {
		t.Fatal(err)
	}
	if lastRead == nil || *lastRead != dbTime(rangeTime) {
		t.Fatalf("last_read_time regressed: got %v want %q", lastRead, dbTime(rangeTime))
	}

	// Mark read without MessageRange falls back to event timestamp and advances monotonically.
	t4 := time.Date(2026, 9, 4, 12, 10, 0, 0, time.FixedZone("BRT", -3*3600))
	b.handleEvent(&events.MarkChatAsRead{
		JID:       chatJID,
		Timestamp: t4,
		Action:    &waSyncAction.MarkChatAsReadAction{Read: proto.Bool(true)},
	}, nil)
	if err := ms.db.QueryRow(`SELECT CAST(last_read_time AS TEXT) FROM chats WHERE jid = ?`, chatJID.String()).Scan(&lastRead); err != nil {
		t.Fatal(err)
	}
	if lastRead == nil || *lastRead != dbTime(t4) {
		t.Fatalf("fallback last_read_time mismatch: got %v want %q", lastRead, dbTime(t4))
	}
}

func TestChatStateResolvesLIDChat(t *testing.T) {
	pn := types.NewJID("5511999999999", types.DefaultUserServer)
	lid := types.NewJID("100000000000001", types.HiddenUserServer)
	lidAD := lid
	lidAD.Device = 2

	ms := newTestMessageStore(t)
	client := newTestClient(&mockLIDStore{
		pnByLID: map[types.JID]types.JID{lid: pn},
		lidByPN: map[types.JID]types.JID{pn: lid},
	})
	b := testBridge(t, client, ms, testLogger())

	ts := time.UnixMilli(1770000100000)
	b.handleEvent(&events.Archive{JID: lidAD, Timestamp: ts, Action: &waSyncAction.ArchiveChatAction{Archived: proto.Bool(true)}}, nil)
	b.handleEvent(&events.Mute{JID: lid, Timestamp: ts, Action: &waSyncAction.MuteAction{Muted: proto.Bool(true), MuteEndTimestamp: proto.Int64(-1)}}, nil)
	b.handleEvent(&events.MarkChatAsRead{JID: lid, Timestamp: ts, Action: &waSyncAction.MarkChatAsReadAction{Read: proto.Bool(false)}}, nil)

	state, err := ms.GetChatState(pn.String())
	if err != nil {
		t.Fatal(err)
	}
	if !state.Archived || state.MutedUntil != -1 || !state.MarkedUnread {
		t.Fatalf("LID events not resolved to phone JID: %+v", state)
	}
	var lidRows int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid LIKE '%@lid'`).Scan(&lidRows); err != nil || lidRows != 0 {
		t.Fatalf("unexpected LID chat rows: %d err=%v", lidRows, err)
	}
}

func TestChatStateHistorySyncBackfillAndBoundedHistory(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger())
	b.HistoryLimits.MaxAge = 7 * 24 * time.Hour

	now := time.Now().UTC().Truncate(time.Second)
	chatA := "5511999999999@s.whatsapp.net"
	chatB := "5511888888888@s.whatsapp.net"
	chatC := "5511777777777@s.whatsapp.net"
	futureMute := uint64(1893456000) // unix seconds

	// Seed chatB with an authoritative app-state event first so history sync cannot clobber it.
	appTS := time.UnixMilli(1770000200000)
	b.handleEvent(&events.Archive{
		JID:       types.NewJID("5511888888888", types.DefaultUserServer),
		Timestamp: appTS,
		Action:    &waSyncAction.ArchiveChatAction{Archived: proto.Bool(false)},
	}, nil)

	// Seed chatC as an existing chat to verify message-less metadata backfill.
	if err := ms.StoreChat(chatC, "Carol", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	makeMsg := func(id, jid string, ts time.Time) *waHistorySync.HistorySyncMsg {
		return &waHistorySync.HistorySyncMsg{
			Message: &waWeb.WebMessageInfo{
				Key:              &waCommon.MessageKey{ID: proto.String(id), RemoteJID: proto.String(jid), FromMe: proto.Bool(false)},
				MessageTimestamp: proto.Uint64(uint64(ts.Unix())), //nolint:gosec // Synthetic current-date timestamp is positive.
				Message:          &waE2E.Message{Conversation: proto.String("hello")},
			},
		}
	}

	b.handleHistorySync(&events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
			Conversations: []*waHistorySync.Conversation{
				{
					ID:             proto.String(chatA),
					Archived:       proto.Bool(true),
					MuteEndTime:    proto.Uint64(math.MaxUint64), // indefinite
					MarkedAsUnread: proto.Bool(true),
					Messages: []*waHistorySync.HistorySyncMsg{
						makeMsg("recent-a", chatA, now.Add(-time.Hour)),
						makeMsg("old-a", chatA, now.Add(-30*24*time.Hour)),
					},
				},
				{
					ID:             proto.String(chatB),
					Archived:       proto.Bool(true), // must NOT clobber app-state false
					MuteEndTime:    proto.Uint64(futureMute),
					MarkedAsUnread: proto.Bool(false),
					Messages:       []*waHistorySync.HistorySyncMsg{makeMsg("recent-b", chatB, now.Add(-time.Hour))},
				},
				{
					// Message-less conversation for existing chatC (only runs when MaxAge is disabled, tested below).
					ID:       proto.String(chatC),
					Archived: proto.Bool(true),
				},
			},
		},
	})

	stateA, err := ms.GetChatState(chatA)
	if err != nil {
		t.Fatal(err)
	}
	if !stateA.Archived || stateA.ArchivedUpdatedAt != 0 || stateA.MutedUntil != -1 || stateA.MutedUpdatedAt != 0 || !stateA.MarkedUnread || stateA.MarkedUnreadUpdatedAt != 0 {
		t.Fatalf("chatA backfill through boundedHistory failed: %+v", stateA)
	}

	stateB, err := ms.GetChatState(chatB)
	if err != nil {
		t.Fatal(err)
	}
	if stateB.Archived || stateB.ArchivedUpdatedAt != appTS.UnixMilli() {
		t.Fatalf("history sync clobbered newer archive state on chatB: %+v", stateB)
	}
	if stateB.MutedUntil != int64(futureMute) || stateB.MutedUpdatedAt != 0 {
		t.Fatalf("chatB mute backfill failed: %+v", stateB)
	}

	// Sparse chunk omitting Archived/MuteEndTime/MarkedAsUnread must preserve existing backfill.
	b.handleHistorySync(&events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(),
			Conversations: []*waHistorySync.Conversation{{
				ID:       proto.String(chatA),
				Messages: []*waHistorySync.HistorySyncMsg{makeMsg("recent-a-2", chatA, now.Add(-30*time.Minute))},
			}},
		},
	})
	stateA, err = ms.GetChatState(chatA)
	if err != nil || !stateA.Archived || stateA.MutedUntil != -1 || !stateA.MarkedUnread {
		t.Fatalf("sparse history chunk cleared backfilled state: %+v err=%v", stateA, err)
	}

	// Peer history share (preserveExisting=true) must never overwrite chat state.
	b.handleHistorySyncWithShares(&events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(),
			Conversations: []*waHistorySync.Conversation{{
				ID:             proto.String(chatA),
				Archived:       proto.Bool(false),
				MuteEndTime:    proto.Uint64(0),
				MarkedAsUnread: proto.Bool(false),
				Messages:       []*waHistorySync.HistorySyncMsg{makeMsg("peer-a", chatA, now.Add(-15*time.Minute))},
			}},
		},
	}, false, true)
	stateA, err = ms.GetChatState(chatA)
	if err != nil || !stateA.Archived || stateA.MutedUntil != -1 || !stateA.MarkedUnread {
		t.Fatalf("peer history share modified chat state: %+v err=%v", stateA, err)
	}

	// Authoritative app-state event supersedes HistorySync backfill (updated_at 0 -> >0).
	b.handleEvent(&events.Archive{
		JID:       types.NewJID("5511999999999", types.DefaultUserServer),
		Timestamp: appTS,
		Action:    &waSyncAction.ArchiveChatAction{Archived: proto.Bool(false)},
	}, nil)
	stateA, err = ms.GetChatState(chatA)
	if err != nil || stateA.Archived || stateA.ArchivedUpdatedAt != appTS.UnixMilli() {
		t.Fatalf("app-state event did not supersede backfill: %+v err=%v", stateA, err)
	}

	// Message-less conversation updates existing chatC without fabricating unknown chatD.
	b.HistoryLimits.MaxAge = 0
	chatD := "5511666666666@s.whatsapp.net"
	b.handleHistorySync(&events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
			Conversations: []*waHistorySync.Conversation{
				{ID: proto.String(chatC), Archived: proto.Bool(true), MarkedAsUnread: proto.Bool(true)},
				{ID: proto.String(chatD), Archived: proto.Bool(true)},
			},
		},
	})
	stateC, err := ms.GetChatState(chatC)
	if err != nil || !stateC.Archived || !stateC.MarkedUnread {
		t.Fatalf("message-less backfill missed existing chatC: %+v err=%v", stateC, err)
	}
	var countD int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid = ?`, chatD).Scan(&countD); err != nil || countD != 0 {
		t.Fatalf("message-less conversation fabricated unknown chatD: count=%d err=%v", countD, err)
	}
}

func chatStateLIDMapDB(t *testing.T, pairs map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "whatsapp.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	boundPool(db, sessionPoolConns)
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT)`); err != nil {
		t.Fatal(err)
	}
	for lid, pn := range pairs {
		if _, err := db.Exec(`INSERT INTO whatsmeow_lid_map (lid, pn) VALUES (?, ?)`, lid, pn); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestChatStateLIDChatMigrationMerge(t *testing.T) {
	ms := newTestMessageStore(t)
	waDB := chatStateLIDMapDB(t, map[string]string{
		"100000000000001": "5511999999999",
		"100000000000002": "5511888888888",
		"100000000000003": "5511888888888",
	})

	// Case 1: LID-only chat moves all chat-state columns onto a brand-new phone row.
	if _, err := ms.db.Exec(`
		INSERT INTO chats (jid, name, archived, archived_updated_at, muted_until, muted_updated_at, marked_unread, marked_unread_updated_at)
		VALUES ('100000000000001@lid', 'Alice', 1, 5000, -1, 6000, 1, 7000);
	`); err != nil {
		t.Fatal(err)
	}

	// Case 2 & 3: Existing phone chat plus two LID rows with mixed timestamps and backfill.
	if _, err := ms.db.Exec(`
		INSERT INTO chats (jid, name, archived, archived_updated_at, muted_until, muted_updated_at, marked_unread, marked_unread_updated_at)
		VALUES
			('5511888888888@s.whatsapp.net', 'Bob', 0, 2000, 1893456000, 9000, 0, 0),
			('100000000000002@lid', 'Bob LID1', 1, 4000, -1, 3000, 0, 0),
			('100000000000003@lid', 'Bob LID2', 0, 1000, 0, 1000, 1, 0);
	`); err != nil {
		t.Fatal(err)
	}

	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(waDB, testLogger()); err != nil {
		t.Fatal(err)
	}

	state1, err := ms.GetChatState("5511999999999@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}
	if !state1.Archived || state1.ArchivedUpdatedAt != 5000 || state1.MutedUntil != -1 || state1.MutedUpdatedAt != 6000 || !state1.MarkedUnread || state1.MarkedUnreadUpdatedAt != 7000 {
		t.Fatalf("LID-only migration lost state: %+v", state1)
	}

	state2, err := ms.GetChatState("5511888888888@s.whatsapp.net")
	if err != nil {
		t.Fatal(err)
	}
	// Archived: LID1 (4000, true) beats phone (2000, false) and LID2 (1000, false).
	// Muted: phone (9000, 1893456000) beats LID1 (3000, -1) and LID2 (1000, 0).
	// MarkedUnread: all timestamps 0 -> LID2 backfill (true) is preserved over default false.
	if !state2.Archived || state2.ArchivedUpdatedAt != 4000 {
		t.Fatalf("archived merge mismatch: %+v", state2)
	}
	if state2.MutedUntil != 1893456000 || state2.MutedUpdatedAt != 9000 {
		t.Fatalf("muted merge mismatch: %+v", state2)
	}
	if !state2.MarkedUnread || state2.MarkedUnreadUpdatedAt != 0 {
		t.Fatalf("marked_unread backfill merge mismatch: %+v", state2)
	}
}

func TestChatStateProductionWiringAndClientHandoff(t *testing.T) {
	first, second := newTestClient(nil), newTestClient(nil)
	oldStore := &chatStateSnapshotStore{err: errors.New("retired store")}
	activeStore := &chatStateSnapshotStore{err: errors.New("active store")}
	first.Store.AppState, second.Store.AppState = oldStore, activeStore

	b := newBridge(first, newTestMessageStore(t), testLogger(), "", nil, testSwitches())
	defer b.Shutdown(time.Second)

	if !first.EmitAppStateEventsOnFullSync || b.ChatStateResync == nil || b.ChatStateResyncTimeout <= 0 {
		t.Fatal("missing production chat-state startup sync wiring")
	}

	b.installClient(second, true, make(chan bool, 1))
	for _, col := range []appstate.WAPatchName{appstate.WAPatchRegularLow, appstate.WAPatchRegularHigh} {
		if err := b.ChatStateResync(context.Background(), col); !errors.Is(err, activeStore.err) {
			t.Fatalf("resync %s did not target active client: err=%v", col, err)
		}
	}
	if len(oldStore.names) != 0 || !slices.Equal(activeStore.names, []string{string(appstate.WAPatchRegularLow), string(appstate.WAPatchRegularHigh)}) {
		t.Fatalf("old=%v active=%v", oldStore.names, activeStore.names)
	}
}

func TestChatStateStartupSyncLifecycle(t *testing.T) {
	client := newTestClientWithSelf(nil, types.NewJID("5511999999999", types.DefaultUserServer))
	log := &recordingLogger{}
	b := testBridge(t, client, newTestMessageStore(t), log)
	b.Connected = func() bool { return true }

	var mu sync.Mutex
	var synced []appstate.WAPatchName
	done := make(chan struct{})
	b.ChatStateResync = func(_ context.Context, name appstate.WAPatchName) error {
		mu.Lock()
		synced = append(synced, name)
		n := len(synced)
		mu.Unlock()
		if n == 2 {
			close(done)
		}
		if name == appstate.WAPatchRegularLow {
			return errors.New("transient low error")
		}
		return nil
	}

	b.handleEvent(&events.Connected{}, nil)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("startup chat-state sync did not run both collections")
	}
	b.chatStateSyncWait.Wait()

	// Second Connected for the same client does not re-trigger full sync.
	b.handleEvent(&events.Connected{}, nil)
	b.chatStateSyncWait.Wait()

	mu.Lock()
	got := append([]appstate.WAPatchName(nil), synced...)
	mu.Unlock()
	if !slices.Equal(got, []appstate.WAPatchName{appstate.WAPatchRegularLow, appstate.WAPatchRegularHigh}) {
		t.Fatalf("unexpected sync sequence: %v", got)
	}
	if !strings.Contains(log.String(), "Startup chat-state sync (regular_low) failed") {
		t.Fatalf("missing WARN on collection failure: %s", log.String())
	}

	// Installing a new paired client gets its own single startup sync.
	nextClient := newTestClientWithSelf(nil, types.NewJID("5511888888888", types.DefaultUserServer))
	b.installClient(nextClient, true, make(chan bool, 1))
	var nextCalls atomic.Int32
	nextDone := make(chan struct{})
	b.ChatStateResync = func(_ context.Context, _ appstate.WAPatchName) error {
		if nextCalls.Add(1) == 2 {
			close(nextDone)
		}
		return nil
	}
	b.handleEvent(&events.Connected{}, nil)
	select {
	case <-nextDone:
	case <-time.After(time.Second):
		t.Fatal("replacement paired client did not sync")
	}
	b.chatStateSyncWait.Wait()
	if nextCalls.Load() != 2 {
		t.Fatalf("expected 2 collections for replacement client, got %d", nextCalls.Load())
	}
}

func TestChatStateStartupSyncEligibilityShutdownAndSerialization(t *testing.T) {
	// Unpaired and disconnected clients are skipped without consuming their one-shot slot.
	for _, tc := range []struct {
		name              string
		paired, connected bool
	}{
		{"unpaired", false, true},
		{"disconnected", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(nil)
			if tc.paired {
				client = newTestClientWithSelf(nil, types.NewJID("5511999999999", types.DefaultUserServer))
			}
			b := testBridge(t, client, newTestMessageStore(t), testLogger())
			b.Connected = func() bool { return tc.connected }
			b.ChatStateResync = func(context.Context, appstate.WAPatchName) error {
				t.Error("ineligible client ran chat-state sync")
				return nil
			}
			b.startChatStateSync()
			b.chatStateSyncWait.Wait()
		})
	}

	// Serializes with outbound app-state writes and cancels cleanly on Shutdown.
	client := newTestClientWithSelf(nil, types.NewJID("5511999999999", types.DefaultUserServer))
	b := testBridge(t, client, newTestMessageStore(t), testLogger())
	b.Connected = func() bool { return true }
	entered, finished := make(chan struct{}), make(chan struct{})
	b.ChatStateResync = func(ctx context.Context, _ appstate.WAPatchName) error {
		close(entered)
		<-ctx.Done()
		close(finished)
		return ctx.Err()
	}
	sends := 0
	b.SendAppState = func(context.Context, appstate.PatchInfo) error { sends++; return nil }

	b.startChatStateSync()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("sync did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := b.sendAppState(ctx, appstate.PatchInfo{}); !errors.Is(err, context.DeadlineExceeded) || sends != 0 {
		t.Fatalf("outbound app-state write bypassed serialization: err=%v sends=%d", err, sends)
	}

	b.Shutdown(time.Second)
	select {
	case <-finished:
	default:
		t.Fatal("Shutdown did not wait for cancelled chat-state sync")
	}
	// Calls after Shutdown are no-ops.
	b.startChatStateSync()
}

func TestChatStateStoreFailureIsCounted(t *testing.T) {
	ms := newTestMessageStore(t)
	log := &recordingLogger{}
	b := testBridge(t, newTestClient(nil), ms, log)
	if err := ms.db.Close(); err != nil {
		t.Fatal(err)
	}
	b.recordChatArchive(&events.Archive{
		JID:       types.NewJID("5511999999999", types.DefaultUserServer),
		Timestamp: time.Now(),
		Action:    &waSyncAction.ArchiveChatAction{Archived: proto.Bool(true)},
	})
	if !strings.Contains(log.String(), "[ERROR]") || b.metrics.storeFailures.Load() != 1 {
		t.Fatalf("expected 1 counted store failure, count=%d log=%s", b.metrics.storeFailures.Load(), log.String())
	}
}
