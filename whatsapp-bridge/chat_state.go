package main

// Phone chat state: archived, muted (until timestamp or indefinitely) and
// explicitly marked unread. Fed by WhatsApp app-state events (Archive, Mute,
// MarkChatAsRead), HistorySync backfill, and a single bounded startup full
// sync of regular_low and regular_high so state set before upgrade arrives
// without re-pairing.

import (
	"context"
	"fmt"
	"math"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Unix timestamps >= 1e12 are milliseconds (2001-09-09+); finite unix seconds
// fit well below year 9999 (253402300799, matching whatsmeow's MutedForever).
const (
	muteMillisThreshold  int64 = 1_000_000_000_000
	maxFiniteMuteSeconds int64 = 253402300799
)

type ChatState struct {
	Archived              bool
	ArchivedUpdatedAt     int64
	MutedUntil            int64
	MutedUpdatedAt        int64
	MarkedUnread          bool
	MarkedUnreadUpdatedAt int64
}

func chatStateCollections() [2]appstate.WAPatchName {
	return [2]appstate.WAPatchName{appstate.WAPatchRegularLow, appstate.WAPatchRegularHigh}
}

func ensureChatStateColumns(db schemaWriter) error {
	for _, col := range []struct{ name, spec string }{
		{"archived", "BOOLEAN NOT NULL DEFAULT 0"},
		{"archived_updated_at", "INTEGER NOT NULL DEFAULT 0"},
		{"muted_until", "INTEGER NOT NULL DEFAULT 0"},
		{"muted_updated_at", "INTEGER NOT NULL DEFAULT 0"},
		{"marked_unread", "BOOLEAN NOT NULL DEFAULT 0"},
		{"marked_unread_updated_at", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := ensureColumn(db, "chats", col.name, col.spec); err != nil {
			return fmt.Errorf("failed to ensure chats.%s column: %w", col.name, err)
		}
	}
	return nil
}

func eventTimestampMilli(ts time.Time) int64 {
	if ts.IsZero() {
		return 0
	}
	ms := ts.UnixMilli()
	if ms < 0 {
		return 0
	}
	return ms
}

func normalizeMuteSeconds(raw int64) int64 {
	if raw < 0 {
		return -1
	}
	if raw == 0 {
		return 0
	}
	sec := raw
	if sec >= muteMillisThreshold {
		sec /= 1000
	}
	if sec >= maxFiniteMuteSeconds {
		return -1
	}
	return sec
}

func muteUntilFromAction(act *waSyncAction.MuteAction) int64 {
	if !act.GetMuted() {
		return 0
	}
	if act.MuteEndTimestamp == nil {
		return -1
	}
	raw := act.GetMuteEndTimestamp()
	if raw <= 0 {
		return -1
	}
	return normalizeMuteSeconds(raw)
}

func muteUntilFromHistory(raw uint64) int64 {
	if raw == 0 {
		return 0
	}
	if raw >= math.MaxInt64 {
		return -1
	}
	return normalizeMuteSeconds(int64(raw))
}

func markReadTime(action *waSyncAction.MarkChatAsReadAction, eventTime time.Time) time.Time {
	if !action.GetRead() {
		return time.Time{}
	}
	var maxTS time.Time
	consider := func(raw int64) {
		if raw <= 0 {
			return
		}
		var t time.Time
		if raw >= muteMillisThreshold {
			t = time.UnixMilli(raw).UTC()
		} else {
			t = time.Unix(raw, 0).UTC()
		}
		if t.After(maxTS) {
			maxTS = t
		}
	}
	if r := action.GetMessageRange(); r != nil {
		consider(r.GetLastMessageTimestamp())
		consider(r.GetLastSystemMessageTimestamp())
		for _, msg := range r.GetMessages() {
			if msg != nil {
				consider(msg.GetTimestamp())
			}
		}
	}
	if !maxTS.IsZero() {
		return maxTS
	}
	if !eventTime.IsZero() && eventTime.Unix() > 0 {
		return eventTime.UTC()
	}
	return time.Time{}
}

// UpdateChatArchive persists the chat's archived state monotonically by unix
// millisecond mutation timestamp. Like UpdateChatEphemeralSettings, it leaves
// name and last_message_time NULL when inserting a previously unseen chat.
func (store *MessageStore) UpdateChatArchive(jid string, archived bool, updatedAtMs int64) error {
	if jid == "" {
		return nil
	}
	if updatedAtMs < 0 {
		updatedAtMs = 0
	}
	_, err := store.db.Exec(
		`INSERT INTO chats (jid, archived, archived_updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			archived = excluded.archived,
			archived_updated_at = excluded.archived_updated_at
		WHERE excluded.archived_updated_at >= chats.archived_updated_at`,
		jid, archived, updatedAtMs,
	)
	return err
}

// UpdateChatMute persists the chat's mute state (0 = unmuted, -1 = indefinite,
// >0 = unix seconds until unmuted) monotonically by mutation timestamp.
func (store *MessageStore) UpdateChatMute(jid string, mutedUntil, updatedAtMs int64) error {
	if jid == "" {
		return nil
	}
	if updatedAtMs < 0 {
		updatedAtMs = 0
	}
	_, err := store.db.Exec(
		`INSERT INTO chats (jid, muted_until, muted_updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			muted_until = excluded.muted_until,
			muted_updated_at = excluded.muted_updated_at
		WHERE excluded.muted_updated_at >= chats.muted_updated_at`,
		jid, mutedUntil, updatedAtMs,
	)
	return err
}

// UpdateChatMarkedUnread persists the chat's explicit marked-unread flag
// monotonically by mutation timestamp and, when readAt is non-zero, advances
// chats.last_read_time monotonically using the canonical UTC format.
func (store *MessageStore) UpdateChatMarkedUnread(jid string, markedUnread bool, updatedAtMs int64, readAt time.Time) error {
	if jid == "" {
		return nil
	}
	if updatedAtMs < 0 {
		updatedAtMs = 0
	}
	var readMarker any
	if !readAt.IsZero() {
		readMarker = dbTime(readAt)
	}
	_, err := store.db.Exec(
		`INSERT INTO chats (jid, marked_unread, marked_unread_updated_at, last_read_time)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			marked_unread = CASE
				WHEN excluded.marked_unread_updated_at >= chats.marked_unread_updated_at
				THEN excluded.marked_unread
				ELSE chats.marked_unread
			END,
			marked_unread_updated_at = CASE
				WHEN excluded.marked_unread_updated_at >= chats.marked_unread_updated_at
				THEN excluded.marked_unread_updated_at
				ELSE chats.marked_unread_updated_at
			END,
			last_read_time = CASE
				WHEN excluded.last_read_time IS NULL THEN chats.last_read_time
				WHEN chats.last_read_time IS NULL THEN excluded.last_read_time
				WHEN excluded.last_read_time > chats.last_read_time THEN excluded.last_read_time
				ELSE chats.last_read_time
			END`,
		jid, markedUnread, updatedAtMs, readMarker,
	)
	return err
}

// BackfillHistoryChatState writes explicit HistorySync flags only when no
// authoritative app-state mutation timestamp (*_updated_at > 0) has been
// recorded for that flag yet. Nil fields are left untouched.
func (store *MessageStore) BackfillHistoryChatState(jid string, archived *bool, mutedUntil *int64, markedUnread *bool) error {
	if jid == "" || (archived == nil && mutedUntil == nil && markedUnread == nil) {
		return nil
	}
	var archVal, muteVal, unreadVal any
	if archived != nil {
		archVal = *archived
	}
	if mutedUntil != nil {
		muteVal = *mutedUntil
	}
	if markedUnread != nil {
		unreadVal = *markedUnread
	}
	_, err := store.db.Exec(
		`INSERT INTO chats (jid, archived, muted_until, marked_unread)
		VALUES (?, COALESCE(?, 0), COALESCE(?, 0), COALESCE(?, 0))
		ON CONFLICT(jid) DO UPDATE SET
			archived = CASE
				WHEN ? IS NOT NULL AND chats.archived_updated_at = 0 THEN ?
				ELSE chats.archived
			END,
			muted_until = CASE
				WHEN ? IS NOT NULL AND chats.muted_updated_at = 0 THEN ?
				ELSE chats.muted_until
			END,
			marked_unread = CASE
				WHEN ? IS NOT NULL AND chats.marked_unread_updated_at = 0 THEN ?
				ELSE chats.marked_unread
			END`,
		jid, archVal, muteVal, unreadVal,
		archVal, archVal,
		muteVal, muteVal,
		unreadVal, unreadVal,
	)
	return err
}

// BackfillExistingHistoryChatState applies HistorySync state only to an
// already-stored chat row, used for message-less metadata conversations so
// they never fabricate empty chat rows.
func (store *MessageStore) BackfillExistingHistoryChatState(jid string, archived *bool, mutedUntil *int64, markedUnread *bool) error {
	if jid == "" || (archived == nil && mutedUntil == nil && markedUnread == nil) {
		return nil
	}
	var archVal, muteVal, unreadVal any
	if archived != nil {
		archVal = *archived
	}
	if mutedUntil != nil {
		muteVal = *mutedUntil
	}
	if markedUnread != nil {
		unreadVal = *markedUnread
	}
	_, err := store.db.Exec(
		`UPDATE chats SET
			archived = CASE
				WHEN ? IS NOT NULL AND archived_updated_at = 0 THEN ?
				ELSE archived
			END,
			muted_until = CASE
				WHEN ? IS NOT NULL AND muted_updated_at = 0 THEN ?
				ELSE muted_until
			END,
			marked_unread = CASE
				WHEN ? IS NOT NULL AND marked_unread_updated_at = 0 THEN ?
				ELSE marked_unread
			END
		WHERE jid = ?`,
		archVal, archVal,
		muteVal, muteVal,
		unreadVal, unreadVal,
		jid,
	)
	return err
}

func (store *MessageStore) GetChatState(jid string) (ChatState, error) {
	var state ChatState
	err := store.db.QueryRow(
		`SELECT archived, archived_updated_at, muted_until, muted_updated_at, marked_unread, marked_unread_updated_at
		FROM chats WHERE jid = ?`,
		jid,
	).Scan(
		&state.Archived,
		&state.ArchivedUpdatedAt,
		&state.MutedUntil,
		&state.MutedUpdatedAt,
		&state.MarkedUnread,
		&state.MarkedUnreadUpdatedAt,
	)
	if err != nil {
		return ChatState{}, err
	}
	return state, nil
}

func (b *Bridge) resolveChatStateJID(jid types.JID) string {
	ctx := b.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return resolveLIDChatContext(ctx, b.currentClient(), jid.ToNonAD(), types.EmptyJID, types.EmptyJID, false).String()
}

func (b *Bridge) recordChatArchive(e *events.Archive) {
	if e == nil || e.Action == nil || e.JID.User == "" || e.JID.Server == "" {
		return
	}
	chatJID := b.resolveChatStateJID(e.JID)
	updatedAt := eventTimestampMilli(e.Timestamp)
	b.storeLive("chat archive", "", chatJID, func() error {
		return b.Store.UpdateChatArchive(chatJID, e.Action.GetArchived(), updatedAt)
	})
}

func (b *Bridge) recordChatMute(e *events.Mute) {
	if e == nil || e.Action == nil || e.JID.User == "" || e.JID.Server == "" {
		return
	}
	chatJID := b.resolveChatStateJID(e.JID)
	mutedUntil := muteUntilFromAction(e.Action)
	updatedAt := eventTimestampMilli(e.Timestamp)
	b.storeLive("chat mute", "", chatJID, func() error {
		return b.Store.UpdateChatMute(chatJID, mutedUntil, updatedAt)
	})
}

func (b *Bridge) recordChatMarkRead(e *events.MarkChatAsRead) {
	if e == nil || e.Action == nil || e.JID.User == "" || e.JID.Server == "" {
		return
	}
	chatJID := b.resolveChatStateJID(e.JID)
	markedUnread := !e.Action.GetRead()
	updatedAt := eventTimestampMilli(e.Timestamp)
	readAt := markReadTime(e.Action, e.Timestamp)
	b.storeLive("chat mark read", "", chatJID, func() error {
		return b.Store.UpdateChatMarkedUnread(chatJID, markedUnread, updatedAt, readAt)
	})
}

func (b *Bridge) backfillHistoryChatState(chatJID string, conv *waHistorySync.Conversation, createIfMissing bool) {
	if conv == nil {
		return
	}
	var archived *bool
	if conv.Archived != nil {
		v := conv.GetArchived()
		archived = &v
	}
	var mutedUntil *int64
	if conv.MuteEndTime != nil {
		v := muteUntilFromHistory(conv.GetMuteEndTime())
		mutedUntil = &v
	}
	var markedUnread *bool
	if conv.MarkedAsUnread != nil {
		v := conv.GetMarkedAsUnread()
		markedUnread = &v
	}
	if archived == nil && mutedUntil == nil && markedUnread == nil {
		return
	}
	var err error
	if createIfMissing {
		err = b.Store.BackfillHistoryChatState(chatJID, archived, mutedUntil, markedUnread)
	} else {
		err = b.Store.BackfillExistingHistoryChatState(chatJID, archived, mutedUntil, markedUnread)
	}
	if err != nil {
		b.Log.Warnf("Failed to store history sync chat state for %s: %v", chatJID, err)
	}
}

// startChatStateSync schedules one bounded startup full sync of regular_low
// and regular_high per connected client so pre-existing archive, mute and
// marked-unread state (and future regular_high collections) arrives without
// re-pairing. It serializes each collection with outbound app-state writes.
func (b *Bridge) startChatStateSync() {
	if b.ChatStateResync == nil || !b.isPaired() || !b.Connected() || b.operatorLogout.Load() {
		return
	}
	client := b.currentClient()
	if client == nil {
		return
	}
	b.chatStateSyncMu.Lock()
	if b.chatStateSyncStopped || b.chatStateSyncClient == client {
		b.chatStateSyncMu.Unlock()
		return
	}
	b.chatStateSyncClient = client
	b.chatStateSyncWait.Add(1)
	b.chatStateSyncMu.Unlock()

	fetch, timeout := b.ChatStateResync, b.ChatStateResyncTimeout
	if timeout <= 0 {
		timeout = actionDeadline
	}
	baseCtx := b.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	go func() {
		defer b.chatStateSyncWait.Done()
		allOK := true
		for _, name := range chatStateCollections() {
			ok, cont := b.syncChatStateCollection(baseCtx, client, fetch, timeout, name)
			if !ok {
				allOK = false
			}
			if !cont {
				return
			}
		}
		if allOK {
			b.Log.Infof("Startup chat-state sync completed")
		}
	}()
}

func (b *Bridge) syncChatStateCollection(
	baseCtx context.Context,
	client *whatsmeow.Client,
	fetch func(context.Context, appstate.WAPatchName) error,
	timeout time.Duration,
	name appstate.WAPatchName,
) (ok, cont bool) {
	b.clientGate.RLock()
	defer b.clientGate.RUnlock()
	active := func() bool {
		return !b.operatorLogout.Load() &&
			b.currentClient() == client &&
			b.operatorRetiredClient.Load() != client &&
			b.isPaired() &&
			b.Connected()
	}
	if !active() || baseCtx.Err() != nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(baseCtx, timeout)
	defer cancel()
	attempted := false
	err := b.withAppStateWriter(ctx, func(ctx context.Context) error {
		if !active() || ctx.Err() != nil {
			return nil
		}
		attempted = true
		return fetch(ctx, name)
	})
	if err != nil {
		if baseCtx.Err() == nil && !b.operatorLogout.Load() && b.operatorRetiredClient.Load() != client {
			b.Log.Warnf("Startup chat-state sync (%s) failed: %v", name, err)
		}
		return false, baseCtx.Err() == nil && active()
	}
	if !attempted {
		return false, false
	}
	return true, true
}
