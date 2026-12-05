package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

const messageRemovalsSchema = `CREATE TABLE IF NOT EXISTS message_removals (
 id TEXT NOT NULL, chat_jid TEXT NOT NULL, removed_at TIMESTAMP NOT NULL,
 path TEXT NOT NULL CHECK(path IN ('local_delete','chat_delete','delete_for_me','orphan')),
 message_timestamp TIMESTAMP NOT NULL, PRIMARY KEY(id, chat_jid)
); CREATE INDEX IF NOT EXISTS message_removals_chat_time ON message_removals(chat_jid, message_timestamp);`

type removalCounters struct{ counts [4]atomic.Int64 }

func removalPaths() [4]string {
	return [4]string{"local_delete", "chat_delete", "delete_for_me", "orphan"}
}

type removalAudit struct {
	counts [4]int64
	ids    []string
}

// recordMessageRemoval copies metadata and deletes exactly the same selection.
// Callers own the transaction and publish the audit only after a successful commit.
// Predicates are internal SQL; all caller values must be bound in args.
func recordMessageRemoval(ctx context.Context, tx *sql.Tx, audit *removalAudit, path, predicate string, args ...any) (int64, error) {
	index := -1
	for i, candidate := range removalPaths() {
		if path == candidate {
			index = i
		}
	}
	if index < 0 {
		return 0, fmt.Errorf("unknown removal path %q", path)
	}
	if len(audit.ids) < 20 {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM messages WHERE `+predicate+` LIMIT ?`, append(append([]any(nil), args...), 20-len(audit.ids))...) //nolint:gosec // Internal predicates only; values bound.
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return 0, err
			}
			audit.ids = append(audit.ids, id)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return 0, err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO message_removals (id, chat_jid, removed_at, path, message_timestamp) SELECT id, chat_jid, ?, ?, timestamp FROM messages WHERE `+predicate, append([]any{dbTime(time.Now()), path}, args...)...) //nolint:gosec // Same internal predicate as DELETE; values bound.
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE `+predicate, args...) //nolint:gosec // Internal predicates only; values bound.
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	audit.counts[index] += n
	return n, nil
}

func (store *MessageStore) publishRemovals(audit *removalAudit, path, chat string) {
	var total int64
	for i, n := range audit.counts {
		store.removals.counts[i].Add(n)
		total += n
	}
	if total == 0 {
		return
	}
	bridgeLog.Infof("Message removal: path=%s chat=%s count=%d orphan=%d", path, chat, total, audit.counts[3])
	more := ""
	if total > int64(len(audit.ids)) {
		more = fmt.Sprintf(" +%d more", total-int64(len(audit.ids)))
	}
	bridgeLog.Debugf("Message removal IDs: path=%s chat=%s ids=%s%s", path, chat, strings.Join(audit.ids, ","), more)
}
