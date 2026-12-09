package main

// Phone chat state: archived, muted (until timestamp or indefinitely) and
// explicitly marked unread. Fed by WhatsApp app-state events (Archive, Mute,
// MarkChatAsRead) onto stored chats, HistorySync backfill, and a bounded
// startup sync of regular_low and regular_high (one-time durable full backfill
// per collection, then incremental syncs) so state set before upgrade arrives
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

func chatStateSyncMarker(name appstate.WAPatchName) string {
	return "chat_state_sync_" + string(name)
}

// chatStateSyncMarkers lists every durable full-sync backfill marker required
// for a collection before startup sync switches to incremental fetches.
// regular_high carries both mute and starred-message mutations, so stores that
// synced chat state before starred-message support get one full backfill too.
func chatStateSyncMarkers(name appstate.WAPatchName) []string {
	if name == appstate.WAPatchRegularHigh {
		return []string{chatStateSyncMarker(name), starredMessagesSyncMarker}
	}
	return []string{chatStateSyncMarker(name)}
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

// UpdateChatArchive persists an existing chat's archived state monotonically
// by unix millisecond mutation timestamp without creating unseen chats or
// resurrecting locally deleted ones.
func (store *MessageStore) UpdateChatArchive(jid string, archived bool, updatedAtMs int64) error {
	if jid == "" {
		return nil
	}
	if updatedAtMs < 0 {
		updatedAtMs = 0
	}
	_, err := store.db.Exec(
		`UPDATE chats
		SET archived = ?, archived_updated_at = ?
		WHERE jid = ? AND archived_updated_at <= ?`,
		archived, updatedAtMs, jid, updatedAtMs,
	)
	return err
}

// UpdateChatMute persists an existing chat's mute state (0 = unmuted, -1 =
// indefinite, >0 = unix seconds until unmuted) monotonically by mutation
// timestamp without creating unseen chats or resurrecting deleted ones.
func (store *MessageStore) UpdateChatMute(jid string, mutedUntil, updatedAtMs int64) error {
	if jid == "" {
		return nil
	}
	if updatedAtMs < 0 {
		updatedAtMs = 0
	}
	_, err := store.db.Exec(
		`UPDATE chats
		SET muted_until = ?, muted_updated_at = ?
		WHERE jid = ? AND muted_updated_at <= ?`,
		mutedUntil, updatedAtMs, jid, updatedAtMs,
	)
	return err
}

// UpdateChatMarkedUnread persists an existing chat's explicit marked-unread
// flag monotonically by mutation timestamp and, when readAt is non-zero,
// advances chats.last_read_time monotonically using the canonical UTC format.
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
		`UPDATE chats SET
			marked_unread = CASE
				WHEN ? >= marked_unread_updated_at THEN ?
				ELSE marked_unread
			END,
			marked_unread_updated_at = CASE
				WHEN ? >= marked_unread_updated_at THEN ?
				ELSE marked_unread_updated_at
			END,
			last_read_time = CASE
				WHEN ? IS NULL THEN last_read_time
				WHEN last_read_time IS NULL THEN ?
				WHEN ? > last_read_time THEN ?
				ELSE last_read_time
			END
		WHERE jid = ?`,
		updatedAtMs, markedUnread,
		updatedAtMs, updatedAtMs,
		readMarker, readMarker, readMarker, readMarker,
		jid,
	)
	return err
}

// BackfillHistoryChatState applies explicit HistorySync flags to an already
// stored chat row only when no authoritative app-state mutation timestamp
// (*_updated_at > 0) has been recorded for that flag yet. Nil fields are left
// untouched and unknown chats are never fabricated.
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
	if e == nil || e.Action == nil || e.Action.Read == nil || e.JID.User == "" || e.JID.Server == "" {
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

func (b *Bridge) backfillHistoryChatState(chatJID string, conv *waHistorySync.Conversation) {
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
	if err := b.Store.BackfillHistoryChatState(chatJID, archived, mutedUntil, markedUnread); err != nil {
		b.Log.Warnf("Failed to store history sync chat state for %s: %v", chatJID, err)
	}
}

func (b *Bridge) cancelChatStateSync() {
	b.chatStateSyncMu.Lock()
	cancel := b.chatStateSyncCancel
	b.chatStateSyncMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// startChatStateSync schedules bounded startup sync of regular_low and
// regular_high so pre-existing archive, mute and marked-unread state (and
// future regular_high collections) arrives without re-pairing. Each collection
// performs a full reset once, tracked durably in schema_migrations, and uses
// incremental fetches thereafter. Incomplete collections retry on the next
// Connected event for the same client.
func (b *Bridge) startChatStateSync() {
	if b.ChatStateResync == nil || !b.isPaired() || !b.socketConnected() || b.operatorLogout.Load() || b.clientHandoffPending.Load() > 0 {
		return
	}
	client := b.currentClient()
	if client == nil {
		return
	}
	baseCtx := b.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	b.chatStateSyncMu.Lock()
	if b.chatStateSyncStopped || b.operatorLogout.Load() || b.currentClient() != client {
		b.chatStateSyncMu.Unlock()
		return
	}
	if b.chatStateSyncClient != client {
		b.chatStateSyncClient = client
		b.chatStateSyncDone = nil
		b.chatStateSyncRunning = false
	}
	if b.chatStateSyncRunning {
		b.chatStateSyncMu.Unlock()
		return
	}
	collections := chatStateCollections()
	var pending []appstate.WAPatchName
	for _, name := range collections {
		if !b.chatStateSyncDone[name] {
			pending = append(pending, name)
		}
	}
	if len(pending) == 0 {
		b.chatStateSyncMu.Unlock()
		return
	}
	syncCtx, syncCancel := context.WithCancel(baseCtx)
	b.chatStateSyncRun++
	runID := b.chatStateSyncRun
	b.chatStateSyncRunning = true
	b.chatStateSyncCancel = syncCancel
	b.chatStateSyncWait.Add(1)
	b.chatStateSyncMu.Unlock()

	fetch, timeout := b.ChatStateResync, b.ChatStateResyncTimeout
	if timeout <= 0 {
		timeout = actionDeadline
	}
	go func() {
		defer func() {
			syncCancel()
			b.chatStateSyncMu.Lock()
			if b.chatStateSyncRun == runID {
				b.chatStateSyncRunning = false
				b.chatStateSyncCancel = nil
			}
			b.chatStateSyncMu.Unlock()
			b.chatStateSyncWait.Done()
		}()
		for _, name := range pending {
			ok, cont := b.syncChatStateCollection(syncCtx, baseCtx, client, fetch, timeout, name)
			if ok {
				b.chatStateSyncMu.Lock()
				if b.chatStateSyncClient == client {
					if b.chatStateSyncDone == nil {
						b.chatStateSyncDone = make(map[appstate.WAPatchName]bool, len(collections))
					}
					b.chatStateSyncDone[name] = true
				}
				b.chatStateSyncMu.Unlock()
			}
			if !cont {
				return
			}
		}
		b.chatStateSyncMu.Lock()
		allDone := b.chatStateSyncClient == client && len(b.chatStateSyncDone) == len(collections)
		b.chatStateSyncMu.Unlock()
		if allDone && b.Log != nil {
			b.Log.Infof("Startup chat-state sync completed")
		}
	}()
}

func (b *Bridge) syncChatStateCollection(
	syncCtx context.Context,
	baseCtx context.Context,
	client *whatsmeow.Client,
	fetch func(context.Context, appstate.WAPatchName, bool) error,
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
			b.socketConnected()
	}
	if !active() || syncCtx.Err() != nil || b.clientHandoffPending.Load() > 0 {
		return false, false
	}
	ctx, cancel := context.WithTimeout(syncCtx, timeout)
	defer cancel()
	attempted := false
	err := b.withAppStateWriter(ctx, func(ctx context.Context) error {
		if !active() || ctx.Err() != nil || b.clientHandoffPending.Load() > 0 {
			return nil
		}
		fullSync := true
		var missingMarkers []string
		if b.Store != nil && b.Store.db != nil {
			for _, marker := range chatStateSyncMarkers(name) {
				applied, err := migrationAppliedContext(ctx, b.Store.db, marker)
				if err != nil {
					return err
				}
				if !applied {
					missingMarkers = append(missingMarkers, marker)
				}
			}
			fullSync = len(missingMarkers) > 0
		}
		attempted = true
		if err := b.withSyncClientCallback(func() error { return fetch(ctx, name, fullSync) }); err != nil {
			return err
		}
		if fullSync && b.Store != nil && b.Store.db != nil {
			recordCtx, recordCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer recordCancel()
			for _, marker := range missingMarkers {
				if err := b.retryBusy(func() error {
					_, execErr := b.Store.db.ExecContext(recordCtx, "INSERT OR IGNORE INTO schema_migrations(name) VALUES (?)", marker)
					return execErr
				}); err != nil {
					return fmt.Errorf("record chat-state sync marker %s: %w", marker, err)
				}
			}
		}
		return nil
	})
	if err != nil {
		if baseCtx.Err() == nil && syncCtx.Err() == nil && !b.operatorLogout.Load() && b.operatorRetiredClient.Load() != client && b.clientHandoffPending.Load() == 0 && b.Log != nil {
			b.Log.Warnf("Startup chat-state sync (%s) failed: %v", name, err)
		}
		return false, baseCtx.Err() == nil && syncCtx.Err() == nil && active() && b.clientHandoffPending.Load() == 0
	}
	if !attempted {
		return false, false
	}
	return true, syncCtx.Err() == nil && active() && b.clientHandoffPending.Load() == 0
}
