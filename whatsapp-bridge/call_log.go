package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	callSourceLive           = "live"
	callSourceCallLog        = "call_log"
	callLogSkipLogLimit      = 5
	callLogMillisThreshold   = 1e11
	callLogMaxArchiveUnixSec = 253402300799 // 9999-12-31T23:59:59Z
)

func ensureCallLogColumns(db *sql.DB) error {
	if err := ensureColumn(db, "calls", "source", "TEXT NOT NULL DEFAULT 'live'"); err != nil {
		return fmt.Errorf("failed to ensure calls.source column: %w", err)
	}
	return nil
}

type callLogRow struct {
	callID      string
	chatJID     string
	fromJID     string
	timestamp   time.Time
	isFromMe    bool
	callType    string
	isGroup     bool
	result      string
	durationSec int64
}

type existingCallRow struct {
	chatJID   string
	fromJID   sql.NullString
	timestamp sql.NullString
	reason    sql.NullString
	source    string
	result    sql.NullString
}

// callLogTimes normalizes startTime and duration from a CallLogRecord.
// WhatsApp does not document the wire unit: values above 1e11 (year 5138 in
// seconds) are milliseconds, and duration follows the same unit.
func callLogTimes(start, duration int64) (time.Time, int64) {
	if duration < 0 {
		duration = 0
	}
	if start <= 0 {
		return time.Time{}, duration
	}
	if start > callLogMillisThreshold {
		dur := duration / 1000
		if start/1000 > callLogMaxArchiveUnixSec {
			return time.Time{}, dur
		}
		return time.UnixMilli(start).UTC(), dur
	}
	if start > callLogMaxArchiveUnixSec {
		return time.Time{}, duration
	}
	return time.Unix(start, 0).UTC(), duration
}

// callLogResult maps CallLogRecord_CallResult onto the calls.result vocabulary.
// Nil must map to "unknown" because GetCallResult() returns the zero enum (CONNECTED).
func callLogResult(r *waSyncAction.CallLogRecord_CallResult, incoming bool) string {
	if r == nil {
		return "unknown"
	}
	switch *r {
	case waSyncAction.CallLogRecord_CONNECTED, waSyncAction.CallLogRecord_ACCEPTEDELSEWHERE:
		return "ended"
	case waSyncAction.CallLogRecord_ONGOING:
		return "answered"
	case waSyncAction.CallLogRecord_REJECTED:
		return "rejected"
	case waSyncAction.CallLogRecord_MISSED, waSyncAction.CallLogRecord_CANCELLED:
		if incoming {
			return "missed"
		}
		return "unanswered"
	case waSyncAction.CallLogRecord_UPCOMING:
		return "scheduled"
	default:
		return "failed"
	}
}

func normalizeCallLogJID(j types.JID) types.JID {
	j = j.ToNonAD()
	switch j.Server {
	case types.HostedServer:
		j.Server = types.DefaultUserServer
	case types.HostedLIDServer:
		j.Server = types.HiddenUserServer
	}
	return j
}

func parseCallLogJID(raw string) types.JID {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return types.EmptyJID
	}
	jid, err := types.ParseJID(raw)
	if err != nil || jid.User == "" || jid.Server == "" {
		return types.EmptyJID
	}
	return normalizeCallLogJID(jid)
}

func callLogSelfMatcher(ctx context.Context, client *whatsmeow.Client) func(types.JID) bool {
	phone, lid := clientIdentity(client)(ctx)
	phone = normalizeCallLogJID(phone)
	lid = normalizeCallLogJID(lid)
	if phone.IsEmpty() && lid.IsEmpty() {
		return nil
	}
	return func(jid types.JID) bool {
		jid = normalizeCallLogJID(jid)
		if jid.IsEmpty() {
			return false
		}
		return (!phone.IsEmpty() && jid == phone) || (!lid.IsEmpty() && jid == lid)
	}
}

func newCallLogRow(
	rec *waSyncAction.CallLogRecord,
	isSelf func(types.JID) bool,
	resolvePeer func(types.JID) types.JID,
) (callLogRow, bool) {
	if rec == nil {
		return callLogRow{}, false
	}
	callID := strings.TrimSpace(rec.GetCallID())
	if callID == "" {
		return callLogRow{}, false
	}
	resolve := func(j types.JID) types.JID {
		j = normalizeCallLogJID(j)
		if j.IsEmpty() || resolvePeer == nil {
			return j
		}
		if resolved := normalizeCallLogJID(resolvePeer(j)); !resolved.IsEmpty() {
			return resolved
		}
		return j
	}
	incoming := rec.GetIsIncoming()
	start, duration := callLogTimes(rec.GetStartTime(), rec.GetDuration())
	creatorJID := parseCallLogJID(rec.GetCallCreatorJID())
	groupJID := parseCallLogJID(rec.GetGroupJID())

	// For outgoing calls, CallCreatorJID is always the local account even when
	// Store.LID is unset and has no phone->LID mapping.
	var ownCreator, ownCreatorResolved types.JID
	if !incoming && !creatorJID.IsEmpty() {
		ownCreator = creatorJID
		ownCreatorResolved = resolve(creatorJID)
	}
	isOwn := func(j types.JID) bool {
		if j.IsEmpty() {
			return false
		}
		if isSelf != nil && isSelf(j) {
			return true
		}
		return (!ownCreator.IsEmpty() && j == ownCreator) ||
			(!ownCreatorResolved.IsEmpty() && j == ownCreatorResolved)
	}

	callType := "voice"
	if rec.GetIsVideo() {
		callType = "video"
	}

	var otherPeers []types.JID
	seenPeers := make(map[string]struct{})
	addPeer := func(raw types.JID) {
		if raw.IsEmpty() || isOwn(raw) {
			return
		}
		resolved := resolve(raw)
		if resolved.IsEmpty() || isOwn(resolved) {
			return
		}
		key := resolved.String()
		if _, dup := seenPeers[key]; dup {
			return
		}
		seenPeers[key] = struct{}{}
		otherPeers = append(otherPeers, resolved)
	}
	if incoming {
		addPeer(creatorJID)
	}
	for _, p := range rec.GetParticipants() {
		addPeer(parseCallLogJID(p.GetUserJID()))
	}

	var chatJID types.JID
	switch {
	case !groupJID.IsEmpty():
		chatJID = groupJID
	case len(otherPeers) > 0:
		chatJID = otherPeers[0]
	}
	if chatJID.IsEmpty() {
		return callLogRow{}, false
	}

	return callLogRow{
		callID:      callID,
		chatJID:     chatJID.String(),
		fromJID:     creatorJID.String(),
		timestamp:   start,
		isFromMe:    !incoming,
		callType:    callType,
		isGroup:     !groupJID.IsEmpty() || len(otherPeers) > 1,
		result:      callLogResult(rec.CallResult, incoming),
		durationSec: duration,
	}, true
}

func isLIDCallChat(chatJID string) bool {
	return strings.HasSuffix(chatJID, "@"+types.HiddenUserServer)
}

func preferredCallChatJID(incoming string, existing []existingCallRow) string {
	if !isLIDCallChat(incoming) {
		return incoming
	}
	for _, e := range existing {
		if !isLIDCallChat(e.chatJID) && e.chatJID != "" {
			return e.chatJID
		}
	}
	for _, e := range existing {
		if e.chatJID == incoming {
			return incoming
		}
	}
	if len(existing) > 0 && existing[0].chatJID != "" {
		return existing[0].chatJID
	}
	return incoming
}

func isTerminalCallResult(result string) bool {
	switch result {
	case "ended", "missed", "unanswered", "rejected", "failed":
		return true
	default:
		return false
	}
}

func existingCallLogIsMoreFinal(existing []existingCallRow, incomingResult string) bool {
	if isTerminalCallResult(incomingResult) {
		return false
	}
	for _, e := range existing {
		if e.source == callSourceCallLog && isTerminalCallResult(e.result.String) {
			return true
		}
	}
	return false
}

func firstExistingCallValue(existing []existingCallRow, preferredChat string, pick func(existingCallRow) string) string {
	for _, e := range existing {
		if e.chatJID == preferredChat {
			if v := pick(e); v != "" {
				return v
			}
		}
	}
	for _, e := range existing {
		if v := pick(e); v != "" {
			return v
		}
	}
	return ""
}

// StoreCallLogRow upserts a phone call-log record into calls under one row per
// call_id. An existing live row for the same call_id is upgraded to
// source='call_log' with real talk duration while keeping any live terminate
// reason, and LID rows are promoted to a canonical phone JID when available.
func (store *MessageStore) StoreCallLogRow(row callLogRow) error {
	return store.StoreCallLogRowContext(context.Background(), row)
}

func (store *MessageStore) StoreCallLogRowContext(ctx context.Context, row callLogRow) error {
	if ctx == nil {
		ctx = context.Background()
	}

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT chat_jid, from_jid, CAST(timestamp AS TEXT), reason, source, result
		 FROM calls WHERE call_id = ? ORDER BY chat_jid`,
		row.callID,
	)
	if err != nil {
		return err
	}
	var existing []existingCallRow
	for rows.Next() {
		var item existingCallRow
		if err := rows.Scan(&item.chatJID, &item.fromJID, &item.timestamp, &item.reason, &item.source, &item.result); err != nil {
			_ = rows.Close()
			return err
		}
		existing = append(existing, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if existingCallLogIsMoreFinal(existing, row.result) {
		return tx.Commit()
	}

	targetChat := preferredCallChatJID(row.chatJID, existing)
	fromJID := row.fromJID
	if fromJID == "" {
		fromJID = firstExistingCallValue(existing, targetChat, func(e existingCallRow) string { return e.fromJID.String })
	}

	var ts any
	effectiveTS := row.timestamp
	if !effectiveTS.IsZero() {
		ts = dbTime(effectiveTS)
	} else if prevTS := firstExistingCallValue(existing, targetChat, func(e existingCallRow) string { return e.timestamp.String }); prevTS != "" {
		ts = prevTS
		if parsed, parseErr := parseDBTime(prevTS); parseErr == nil {
			effectiveTS = parsed.UTC()
			ts = dbTime(effectiveTS)
		}
	}
	var endedAt any
	if !effectiveTS.IsZero() && row.durationSec > 0 {
		startSec := effectiveTS.Unix()
		if endSec := startSec + row.durationSec; endSec > startSec && endSec <= callLogMaxArchiveUnixSec {
			endedAt = dbTime(time.Unix(endSec, 0).UTC())
		}
	}

	var reason any
	if prevReason := firstExistingCallValue(existing, targetChat, func(e existingCallRow) string { return e.reason.String }); prevReason != "" {
		reason = prevReason
	}

	hasOther := false
	for _, e := range existing {
		if e.chatJID != targetChat {
			hasOther = true
			break
		}
	}
	if hasOther {
		if _, err := tx.ExecContext(ctx, `DELETE FROM calls WHERE call_id = ? AND chat_jid <> ?`, row.callID, targetChat); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO calls
		 (call_id, chat_jid, from_jid, timestamp, is_from_me, call_type, is_group,
		  result, duration_sec, ended_at, reason, source)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(call_id, chat_jid) DO UPDATE SET
		  from_jid = excluded.from_jid,
		  timestamp = excluded.timestamp,
		  is_from_me = excluded.is_from_me,
		  call_type = excluded.call_type,
		  is_group = excluded.is_group,
		  result = excluded.result,
		  duration_sec = excluded.duration_sec,
		  ended_at = excluded.ended_at,
		  reason = excluded.reason,
		  source = excluded.source`,
		row.callID, targetChat, fromJID, ts, row.isFromMe, row.callType, row.isGroup,
		row.result, row.durationSec, endedAt, reason, callSourceCallLog,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (b *Bridge) logSkippedCallLogRecord(rec *waSyncAction.CallLogRecord) {
	if n := b.callLogSkipped.Add(1); n <= callLogSkipLogLimit {
		b.Log.Infof(
			"Skipping unattributable call-log record (%d): has_id=%t incoming=%t has_group=%t has_creator=%t participants=%d",
			n,
			strings.TrimSpace(rec.GetCallID()) != "",
			rec.GetIsIncoming(),
			strings.TrimSpace(rec.GetGroupJID()) != "",
			strings.TrimSpace(rec.GetCallCreatorJID()) != "",
			len(rec.GetParticipants()),
		)
	}
}

func (b *Bridge) mapCallLogRecord(
	ctx context.Context,
	client *whatsmeow.Client,
	rec *waSyncAction.CallLogRecord,
	isSelf func(types.JID) bool,
) (callLogRow, bool) {
	resolvePeer := func(j types.JID) types.JID {
		return resolveUserJIDContext(ctx, client, j, types.EmptyJID)
	}
	return newCallLogRow(rec, isSelf, resolvePeer)
}

func (b *Bridge) handleCallLogEvent(evt *events.AppState) {
	if evt == nil || evt.SyncActionValue == nil {
		return
	}
	rec := evt.GetCallLogAction().GetCallLogRecord()
	if rec == nil {
		return
	}
	lookupCtx := b.ctx
	if lookupCtx == nil {
		lookupCtx = context.Background()
	}
	if lookupCtx.Err() != nil {
		return
	}
	client := b.currentClient()
	isSelf := callLogSelfMatcher(lookupCtx, client)
	row, ok := b.mapCallLogRecord(lookupCtx, client, rec, isSelf)
	if lookupCtx.Err() != nil {
		return
	}
	if !ok {
		b.logSkippedCallLogRecord(rec)
		return
	}
	writeCtx := context.WithoutCancel(lookupCtx)
	if b.storeLive("call log", row.callID, row.chatJID, func() error {
		return b.Store.StoreCallLogRowContext(writeCtx, row)
	}) {
		b.Log.Debugf(
			"Call log stored: id=%s type=%s incoming=%t group=%t result=%s duration_sec=%d",
			row.callID, row.callType, !row.isFromMe, row.isGroup, row.result, row.durationSec,
		)
	}
}

func (b *Bridge) storeHistoryCallLogRecords(
	ctx context.Context,
	records []*waSyncAction.CallLogRecord,
	retry func(func() error) error,
) int {
	if len(records) == 0 {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client := b.currentClient()
	isSelf := callLogSelfMatcher(ctx, client)
	if b.historyStopping() || ctx.Err() != nil {
		return 0
	}
	stored := 0
	for _, rec := range records {
		if b.historyStopping() || ctx.Err() != nil {
			return stored
		}
		row, ok := b.mapCallLogRecord(ctx, client, rec, isSelf)
		if b.historyStopping() || ctx.Err() != nil {
			return stored
		}
		if !ok {
			b.logSkippedCallLogRecord(rec)
			continue
		}
		if err := retry(func() error {
			return b.Store.StoreCallLogRowContext(ctx, row)
		}); err != nil {
			if b.historyStopping() || ctx.Err() != nil {
				return stored
			}
			b.noteStoreFailure("history call log", row.callID, row.chatJID, err)
			continue
		}
		stored++
	}
	b.Log.Infof("History sync: stored %d of %d call-log records", stored, len(records))
	return stored
}
