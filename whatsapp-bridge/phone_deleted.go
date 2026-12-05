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

type phoneRemovalObservation struct {
	kind, id, origin       string
	chat, wireChat, sender types.JID
	own, fullSync          bool
	at, bound              time.Time
	pendingRow             int64
}

// A range contains anchors, not every removed ID. The SDK encodes these
// timestamps with Unix(), while the action/event timestamp is decoded to Time.
func phoneRemovalBound(r *waSyncAction.SyncActionMessageRange, at time.Time, replay bool) time.Time {
	if r != nil && r.LastMessageTimestamp != nil && r.GetLastMessageTimestamp() > 0 {
		return time.Unix(r.GetLastMessageTimestamp(), 0)
	}
	if !replay {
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
 PRIMARY KEY(kind,chat_jid,message_id,is_from_me)
);`

// Admission tolerates transient writer locks within one fixed wall-clock budget.
// A busy writer/pool may refuse admission; the caller logs that one loss. Once
// admitted, work lives in SQLite independently of the current SDK client.
func (b *Bridge) enqueuePhoneRemoval(v phoneRemovalObservation) error {
	ctx, cancel := context.WithTimeout(b.ctx, phoneRemovalAdmission)
	defer cancel()
	conn, err := b.Store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err = conn.ExecContext(ctx, "PRAGMA busy_timeout=1000"); err != nil {
		return err
	}
	defer func() {
		// Restore before this connection returns to the writer pool, including when
		// the short admission context has expired. A failed reset discards it.
		if _, resetErr := conn.ExecContext(context.Background(), "PRAGMA busy_timeout=5000"); resetErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	bound := v.bound
	if v.kind == "delete_for_me" {
		bound = v.at
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO pending_phone_removals
 (kind,chat_jid,message_id,is_from_me,bound,observed_at,full_sync,origin)
 VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(kind,chat_jid,message_id,is_from_me) DO UPDATE SET
 observed_at=CASE WHEN excluded.bound>bound THEN excluded.observed_at ELSE observed_at END,
 bound=MAX(bound,excluded.bound),full_sync=MIN(full_sync,excluded.full_sync),
 origin=excluded.origin,version=version+1`, v.kind, v.wireChat.String(), v.id, v.own, dbTime(bound), dbTime(v.at), v.fullSync, v.origin)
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

// Idle work is signal-driven. Errors retry with the existing lifecycle-aware
// wait; there is no polling when no pending rows exist.
func (b *Bridge) phoneRemovalLoop() {
	defer b.phoneRemovalWait.Done()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.phoneRemovalWake:
		}
		for b.ctx.Err() == nil {
			worked, err := b.drainPhoneRemoval()
			if err != nil {
				if b.ctx.Err() != nil {
					return
				}
				b.Log.Warnf("Phone removal marking deferred; pending work retained: %v", err)
				if !b.waitStoreRetry(time.Second) {
					return
				}
				continue
			}
			if !worked {
				break
			}
		}
	}
}

func (b *Bridge) drainPhoneRemoval() (bool, error) {
	var v phoneRemovalObservation
	var chat, at, bound string
	var version int64
	err := b.Store.db.QueryRowContext(b.ctx, `SELECT rowid,kind,chat_jid,message_id,is_from_me,
 CAST(bound AS TEXT),CAST(observed_at AS TEXT),full_sync,origin,version
 FROM pending_phone_removals ORDER BY rowid LIMIT 1`).Scan(&v.pendingRow, &v.kind, &chat, &v.id, &v.own, &bound, &at, &v.fullSync, &v.origin, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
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
		tx, err := b.Store.db.BeginTx(b.ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err = tx.QueryRowContext(b.ctx, "SELECT marked FROM pending_phone_removals WHERE rowid=?", v.pendingRow).Scan(&marked); err != nil {
			return err
		}
		result, err := tx.ExecContext(b.ctx, "DELETE FROM pending_phone_removals WHERE rowid=? AND version=?", v.pendingRow, version)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		completed = count == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	if completed {
		if v.fullSync || v.kind == "delete_for_me" {
			b.Log.Debugf("Phone removal complete: kind=%s chat=%s message_id=%s marked=%d", v.kind, v.chat, v.id, marked)
		} else {
			b.Log.Infof("Phone removal complete: kind=%s chat=%s marked=%d", v.kind, v.chat, marked)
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
	if err == nil && b.phoneDeletionAfterBatch != nil {
		b.phoneDeletionAfterBatch()
	}
	return marked, err
}
