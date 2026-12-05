package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
)

const phoneDeletionBatch = 256
const phoneRemovalAdmission = time.Second
const phoneRemovalMaxFailures = 16

var errPhoneRemovalAccountChanged = errors.New("phone removal account changed")

type phoneRemovalObservation struct {
	kind, id, origin       string
	chat, wireChat, sender types.JID
	own, fullSync          bool
	at, bound              time.Time
	pendingRow             int64
	epoch                  uint64
}

// A range contains anchors, not every removed ID. The SDK encodes these
// timestamps with Unix(), while the action/event timestamp is decoded to Time.
func phoneRemovalBound(r *waSyncAction.SyncActionMessageRange, at, now time.Time, replay bool) time.Time {
	if r != nil && r.LastMessageTimestamp != nil && r.GetLastMessageTimestamp() > 0 {
		return time.Unix(r.GetLastMessageTimestamp(), 0)
	}
	if !replay {
		if at.After(now) {
			return now
		}
		return at
	}
	return time.Time{}
}

// Resolve only the local session map; include both Brazilian spellings before
// looking up their LIDs. No network recipient lookup or policy filter belongs
// on inbound archive bookkeeping.
func phoneRemovalIdentities(ctx context.Context, client *whatsmeow.Client, starts ...types.JID) ([]types.JID, error) {
	var out []types.JID
	seen := map[types.JID]bool{}
	add := func(j types.JID) {
		j = j.ToNonAD()
		if j.IsEmpty() || seen[j] {
			return
		}
		seen[j] = true
		out = append(out, j)
	}
	for _, j := range starts {
		add(j)
	}
	for i := 0; i < len(out) && i < 8; i++ {
		j := out[i]
		if j.Server == types.DefaultUserServer {
			if alternate := brMobileAlternate(j.User); alternate != "" {
				add(types.NewJID(alternate, types.DefaultUserServer))
			}
		}
		if j.Server == types.DefaultUserServer || j.Server == types.HiddenUserServer {
			alt, err := lookupAltJID(ctx, client, j)
			if err != nil && !errors.Is(err, errLIDStoreUnavailable) {
				return nil, err
			}
			add(alt)
		}
	}
	return out, nil
}

func (b *Bridge) markPhoneRemoval(v phoneRemovalObservation, client *whatsmeow.Client) (int64, error) {
	if b.Store == nil || v.at.IsZero() {
		return 0, nil
	}
	ctx := b.ctx
	chats, err := phoneRemovalIdentities(ctx, client, v.wireChat, v.chat)
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(chats))
	for _, chat := range chats {
		names = append(names, chat.String())
	}
	if len(names) == 0 {
		return 0, nil
	}
	if v.kind == "delete_for_me" {
		if v.id == "" {
			return 0, nil
		}
		// Owner app-state identifies the archived primary key. Sender metadata
		// may be absent or in an unresolved namespace; it cannot veto this key.
		predicate := "id=? AND chat_jid IN " + placeholders(len(names)) + " AND is_from_me=? AND phone_deleted_at IS NULL"
		args := []any{dbTime(v.at), v.id}
		args = append(args, stringArgs(names, v.own)...)
		marked, err := b.commitPhoneRemovalBatch(v, "UPDATE messages SET phone_deleted_at=? WHERE "+predicate, args...)

		return marked, err
	}
	if v.bound.IsZero() {
		return 0, nil
	}
	// Split the timestamp tie from later timestamps so SQLite can seek the
	// existing (chat_jid,timestamp,rowid) index even for many same-second rows.
	// Update by the primary key, avoiding a full chat scan for every page.
	batchSize := b.phoneDeletionBatchSize
	if batchSize <= 0 || batchSize > phoneDeletionBatch {
		batchSize = phoneDeletionBatch
	}
	var marked int64
	for _, chat := range names {
		var cursor string
		var lastRow int64
		for {
			var ids []string
			nextCursor, nextRow := cursor, lastRow
			err := b.retryBusy(func() error {
				nextCursor, nextRow = cursor, lastRow
				rows, err := b.Store.db.QueryContext(ctx, `WITH same_time AS (
 SELECT id,CAST(timestamp AS TEXT) stamp,rowid FROM messages
 WHERE chat_jid=:chat AND timestamp=:cursor AND rowid>:row AND phone_deleted_at IS NULL
 ORDER BY rowid LIMIT :batch
), later AS (
 SELECT id,CAST(timestamp AS TEXT) stamp,rowid FROM messages
 WHERE chat_jid=:chat AND timestamp>:cursor AND timestamp<=:bound AND phone_deleted_at IS NULL
 ORDER BY timestamp,rowid LIMIT :batch
)
 SELECT * FROM same_time UNION ALL SELECT * FROM later ORDER BY stamp,rowid LIMIT :batch`,
					sql.Named("chat", chat), sql.Named("cursor", cursor), sql.Named("row", lastRow), sql.Named("bound", dbTime(v.bound)), sql.Named("batch", batchSize))
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				ids = nil
				for rows.Next() {
					var id string
					if err := rows.Scan(&id, &nextCursor, &nextRow); err != nil {
						return err
					}
					ids = append(ids, id)
				}
				return rows.Err()
			})
			if err != nil {
				return marked, err
			}
			if len(ids) == 0 {
				break
			}
			cursor, lastRow = nextCursor, nextRow
			if b.phoneDeletionBeforeBatch != nil {
				b.phoneDeletionBeforeBatch(len(ids))
			}
			encoded, err := json.Marshal(ids)
			if err != nil {
				return marked, err
			}
			count, err := b.commitPhoneRemovalBatch(v, `UPDATE messages SET phone_deleted_at=?
 WHERE (id,chat_jid) IN (SELECT value,? FROM json_each(?))
 AND timestamp<=? AND phone_deleted_at IS NULL`, dbTime(v.at), chat, string(encoded), dbTime(v.bound))

			if err != nil {
				return marked, err
			}
			marked += count
			if len(ids) < batchSize {
				break
			}
		}
	}
	return marked, nil
}

// New dbTime-only state needs no historical timestamp rewrite. Version prevents
// a worker finishing an older bound from deleting a newly widened request.
const pendingPhoneRemovalsSchema = `CREATE TABLE IF NOT EXISTS pending_phone_removals (
 kind TEXT NOT NULL, chat_jid TEXT NOT NULL, message_id TEXT NOT NULL,
 is_from_me BOOLEAN NOT NULL, bound TIMESTAMP NOT NULL, observed_at TIMESTAMP NOT NULL,
 full_sync BOOLEAN NOT NULL, origin TEXT NOT NULL,
 version INTEGER NOT NULL DEFAULT 1, marked INTEGER NOT NULL DEFAULT 0,
 failures INTEGER NOT NULL DEFAULT 0, retry_at TIMESTAMP,
 PRIMARY KEY(kind,chat_jid,message_id,is_from_me)
);`

func ensurePendingPhoneRemovals(db *sql.DB) error {
	_, err := db.Exec(pendingPhoneRemovalsSchema + `CREATE INDEX IF NOT EXISTS idx_phone_removals_retry ON pending_phone_removals(retry_at);`)
	return err
}

func (b *Bridge) phoneRemovalTime() time.Time {
	if b.phoneRemovalNow != nil {
		return b.phoneRemovalNow()
	}
	return time.Now()
}

// Admission tolerates transient writer locks within one fixed wall-clock budget.
// A busy writer/pool may refuse admission; the caller logs that one loss. Once
// admitted, work lives in SQLite independently of the current SDK client.
func (b *Bridge) enqueuePhoneRemoval(observations ...phoneRemovalObservation) error {
	if !b.phoneRemovalAccountMu.TryRLock() {
		return errPhoneRemovalAccountChanged
	}
	defer b.phoneRemovalAccountMu.RUnlock()
	if b.phoneRemovalBlocked {
		return errPhoneRemovalAccountChanged
	}
	budget := b.phoneRemovalAdmissionTimeout
	if budget <= 0 {
		budget = phoneRemovalAdmission
	}
	ctx, cancel := context.WithTimeout(b.ctx, budget)
	defer cancel()
	conn, err := b.Store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", max(budget.Milliseconds(), 1))); err != nil {
		return err
	}
	defer func() {
		// Restore before this connection returns to the writer pool, including when
		// the short admission context has expired. A failed reset discards it.
		if _, resetErr := conn.ExecContext(context.Background(), "PRAGMA busy_timeout="+sqliteBusyTimeoutMillis); resetErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	type admission struct {
		Kind   string `json:"kind"`
		Chat   string `json:"chat"`
		ID     string `json:"id"`
		Own    bool   `json:"own"`
		Bound  string `json:"bound"`
		At     string `json:"at"`
		Replay bool   `json:"replay"`
		Origin string `json:"origin"`
	}
	batch := make([]admission, 0, len(observations))
	for _, v := range observations {
		bound := v.bound
		if v.kind == "delete_for_me" {
			bound = v.at
		}
		batch = append(batch, admission{v.kind, v.wireChat.String(), v.id, v.own, dbTime(bound), dbTime(v.at), v.fullSync, v.origin})
	}
	encoded, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO pending_phone_removals
 (kind,chat_jid,message_id,is_from_me,bound,observed_at,full_sync,origin)
 SELECT json_extract(value,'$.kind'),json_extract(value,'$.chat'),json_extract(value,'$.id'),json_extract(value,'$.own'),
 json_extract(value,'$.bound'),json_extract(value,'$.at'),json_extract(value,'$.replay'),json_extract(value,'$.origin')
 FROM json_each(?) WHERE 1
 ON CONFLICT(kind,chat_jid,message_id,is_from_me) DO UPDATE SET
 observed_at=CASE WHEN excluded.bound>bound THEN excluded.observed_at ELSE observed_at END,
 bound=MAX(bound,excluded.bound),full_sync=MIN(full_sync,excluded.full_sync),
 origin=excluded.origin,version=version+1,failures=0,retry_at=NULL`, string(encoded))
	return err
}

func (b *Bridge) startPhoneRemovalWorker() {
	if b.Store == nil {
		return
	}
	b.phoneRemovalMu.Lock()
	defer b.phoneRemovalMu.Unlock()
	if b.phoneRemovalStopped || b.ctx.Err() != nil {
		return
	}
	if b.phoneRemovalWake == nil {
		b.phoneRemovalWake = make(chan struct{}, 1)
		b.phoneRemovalWait.Add(1)
		go b.phoneRemovalLoop()
	}
	select {
	case b.phoneRemovalWake <- struct{}{}:
	default:
	}
}

// Retirement fences in-flight pages before removing queued work. If SQLite
// refuses the clear, marking stays blocked until client installation retries it.
func (b *Bridge) clearPhoneRemovals(ctx context.Context) error {
	b.phoneRemovalAccountMu.Lock()
	defer b.phoneRemovalAccountMu.Unlock()
	b.phoneRemovalEpoch++
	b.phoneRemovalBlocked = true
	if b.Store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, phoneRemovalAdmission)
	defer cancel()
	return b.retryBusy(func() error {
		_, err := b.Store.db.ExecContext(ctx, "DELETE FROM pending_phone_removals")
		return err
	})
}

// Idle work waits for a signal; scheduled retry work waits for its earliest
// deadline, and a new observation can wake it sooner.
func (b *Bridge) phoneRemovalLoop() {
	defer b.phoneRemovalWait.Done()
	var retry <-chan time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	globalDelay := time.Second
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.phoneRemovalWake:
		case <-retry:
		}
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		retry = nil
		for b.ctx.Err() == nil {
			var worked bool
			var err error
			worked, err = b.drainPhoneRemoval()
			if err != nil {
				if b.ctx.Err() != nil {
					return
				}
				b.Log.Warnf("Phone removal marking deferred; pending work retained: %v", err)
				if !b.waitStoreRetry(globalDelay) {
					return
				}
				globalDelay = min(globalDelay*2, time.Minute)
				continue
			}
			globalDelay = time.Second
			if worked {
				continue
			}
			b.phoneRemovalAccountMu.RLock()
			blocked := b.phoneRemovalBlocked
			b.phoneRemovalAccountMu.RUnlock()
			if blocked {
				break // Account retirement waits for installation, not retry timers.
			}
			var due sql.NullString
			err = b.Store.db.QueryRowContext(b.ctx, `SELECT CAST(MIN(retry_at) AS TEXT) FROM pending_phone_removals`).Scan(&due)
			if err != nil {
				if !b.waitStoreRetry(globalDelay) {
					return
				}
				continue
			}
			if due.Valid {
				when, err := parseDBTime(due.String)
				if err != nil {
					b.Log.Warnf("Phone removal retry deadline unreadable: %v", err)
					break
				}
				timer = time.NewTimer(max(when.Sub(b.phoneRemovalTime()), time.Millisecond))
				retry = timer.C
			}
			break
		}
	}
}

func phoneRemovalBackoff(failures int) time.Duration {
	return min(time.Second<<min(failures, 6), time.Minute)
}

func (b *Bridge) deferPhoneRemoval(v phoneRemovalObservation, version int64, failures int, chat string, cause error) error {
	if failures+1 >= phoneRemovalMaxFailures {
		result, err := b.Store.db.ExecContext(b.ctx, `DELETE FROM pending_phone_removals WHERE rowid=? AND version=?`, v.pendingRow, version)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			if b.metrics != nil {
				b.metrics.storeFailures.Add(1)
			}
			b.Log.Errorf("Phone removal mark abandoned after %d failed attempts: kind=%s chat=%s", failures+1, v.kind, chat)
			if v.kind == "delete_for_me" {
				b.Log.Debugf("Abandoned phone removal: kind=%s chat=%s message_id=%s", v.kind, chat, v.id)
			}
		}
		return nil
	}
	due := b.phoneRemovalTime().Add(phoneRemovalBackoff(failures))
	_, err := b.Store.db.ExecContext(b.ctx, `UPDATE pending_phone_removals SET failures=failures+1,retry_at=? WHERE rowid=? AND version=?`, dbTime(due), v.pendingRow, version)
	if err == nil {
		b.Log.Warnf("Phone removal job deferred; retry in %s: %v", phoneRemovalBackoff(failures), cause)
	}
	return err
}

func (b *Bridge) drainPhoneRemoval() (worked bool, resultErr error) {
	var v phoneRemovalObservation
	var chat, at, bound string
	var version int64
	var failures int
	b.phoneRemovalAccountMu.RLock()
	if b.phoneRemovalBlocked {
		b.phoneRemovalAccountMu.RUnlock()
		return false, nil
	}
	v.epoch = b.phoneRemovalEpoch
	err := b.Store.db.QueryRowContext(b.ctx, `SELECT rowid,kind,chat_jid,message_id,is_from_me,
 CAST(bound AS TEXT),CAST(observed_at AS TEXT),full_sync,origin,version,failures
 FROM pending_phone_removals WHERE (retry_at IS NULL OR retry_at<=:now) ORDER BY rowid LIMIT 1`, sql.Named("now", dbTime(b.phoneRemovalTime()))).Scan(&v.pendingRow, &v.kind, &chat, &v.id, &v.own, &bound, &at, &v.fullSync, &v.origin, &version, &failures)
	b.phoneRemovalAccountMu.RUnlock()
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() {
		if resultErr != nil && b.ctx.Err() == nil {
			b.phoneRemovalAccountMu.RLock()
			defer b.phoneRemovalAccountMu.RUnlock()
			if b.phoneRemovalBlocked || v.epoch != b.phoneRemovalEpoch {
				worked, resultErr = true, nil
				return
			}
			if err := b.deferPhoneRemoval(v, version, failures, chat, resultErr); err == nil {
				worked, resultErr = true, nil // Other ready jobs can proceed immediately.
			}
		}
	}()
	v.wireChat, err = types.ParseJID(chat)
	if err != nil {
		return false, err
	}
	v.at, err = parseDBTime(at)
	if err != nil {
		return false, err
	}
	v.bound, err = parseDBTime(bound)
	if err != nil {
		return false, err
	}
	client := b.currentClient()
	v.chat = resolveUserJIDContext(b.ctx, client, v.wireChat, types.EmptyJID)
	if _, err = b.markPhoneRemoval(v, client); err != nil {
		return false, err
	}
	var marked int64
	completed := false
	err = b.retryBusy(func() error {
		b.phoneRemovalAccountMu.RLock()
		defer b.phoneRemovalAccountMu.RUnlock()
		if b.phoneRemovalBlocked || v.epoch != b.phoneRemovalEpoch {
			return errPhoneRemovalAccountChanged
		}
		tx, err := b.Store.db.BeginTx(b.ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		rows, err := tx.QueryContext(b.ctx, `DELETE FROM pending_phone_removals WHERE rowid=? AND version=? RETURNING marked`, v.pendingRow, version)
		if err != nil {
			return err
		}
		deleted := false
		for rows.Next() {
			if err = rows.Scan(&marked); err != nil {
				break
			}
			deleted = true
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			return err
		}
		if !deleted {
			return nil // A widened request still needs another pass.
		}
		if b.phoneRemovalCompletionRead != nil {
			b.phoneRemovalCompletionRead()
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		completed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if completed {
		if v.kind == "delete_for_me" {
			b.Log.Debugf("Phone removal complete: kind=%s chat=%s wire_chat=%s message_id=%s marked=%d", v.kind, v.chat, v.wireChat, v.id, marked)
		} else if v.fullSync {
			b.Log.Debugf("Phone removal complete: kind=%s chat=%s wire_chat=%s marked=%d", v.kind, v.chat, v.wireChat, marked)
		} else {
			b.Log.Infof("Phone removal complete: kind=%s chat=%s wire_chat=%s marked=%d", v.kind, v.chat, v.wireChat, marked)
		}
		if b.phoneRemovalProcessed != nil {
			b.phoneRemovalProcessed()
		}
	}
	return true, nil
}

func (b *Bridge) commitPhoneRemovalBatch(v phoneRemovalObservation, query string, args ...any) (int64, error) {
	var marked int64
	err := b.retryBusy(func() error {
		b.phoneRemovalAccountMu.RLock()
		defer b.phoneRemovalAccountMu.RUnlock()
		if v.pendingRow != 0 && (b.phoneRemovalBlocked || v.epoch != b.phoneRemovalEpoch) {
			return errPhoneRemovalAccountChanged
		}
		tx, err := b.Store.db.BeginTx(b.ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		result, err := tx.ExecContext(b.ctx, query, args...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		} // No WAL commit or metadata write for a no-op.
		if v.pendingRow != 0 {
			result, err = tx.ExecContext(b.ctx, "UPDATE pending_phone_removals SET marked=marked+? WHERE rowid=?", count, v.pendingRow)
			if err != nil {
				return err
			}
			rows, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if rows != 1 {
				return fmt.Errorf("pending phone removal disappeared")
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		marked = count
		return nil
	})
	if err == nil && marked > 0 && b.phoneDeletionAfterBatch != nil {
		b.phoneDeletionAfterBatch()
	}
	return marked, err
}

// REST invokes these cleanups only after WhatsApp accepted the patch. Enqueue
// after the local write finishes so marking cannot interfere with that cleanup;
// rows it removed need no mark, while errors/media failures leave markable rows.
func (b *Bridge) deleteChatWithPhoneMarks(ctx context.Context, chats []string, upTo time.Time) (chatDeleteCleanup, error) {
	result, err := b.deleteChatLocal(ctx, chats, upTo)
	var marks []phoneRemovalObservation
	for _, chat := range chats {
		jid, parseErr := types.ParseJID(chat)
		if parseErr != nil {
			continue
		}
		marks = append(marks, phoneRemovalObservation{kind: "delete_chat", wireChat: jid, chat: jid, at: b.phoneRemovalTime(), bound: upTo, origin: "bridge", fullSync: true})
	}
	b.queuePhoneRemovalMark(marks...)
	return result, err
}

func (b *Bridge) deleteForMeWithPhoneMarks(ctx context.Context, refs []deleteForMeRef) (chatDeleteCleanup, error) {
	result, err := b.deleteForMeLocal(ctx, refs)
	var marks []phoneRemovalObservation
	seen := map[phoneRemovalKey]bool{}
	for _, ref := range refs {
		key := phoneRemovalKey{"delete_for_me", ref.row.ChatJID, ref.row.ID}
		if seen[key] {
			continue
		}
		seen[key] = true
		jid, parseErr := types.ParseJID(ref.row.ChatJID)
		if parseErr != nil {
			continue
		}
		marks = append(marks, phoneRemovalObservation{kind: key.kind, id: key.id, wireChat: jid, chat: jid, own: ref.fromMe, at: b.phoneRemovalTime(), origin: "bridge", fullSync: true})
	}
	b.queuePhoneRemovalMark(marks...)
	return result, err
}
