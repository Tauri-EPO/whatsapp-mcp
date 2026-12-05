package main

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const messageRemovalsSchema = `CREATE TABLE IF NOT EXISTS message_removals (
 id TEXT NOT NULL, chat_jid TEXT NOT NULL, removed_at TIMESTAMP NOT NULL,
 path TEXT NOT NULL CHECK(path IN ('local_delete','chat_delete','delete_for_me','orphan')),
 message_timestamp TIMESTAMP, PRIMARY KEY(id, chat_jid)
); CREATE INDEX IF NOT EXISTS message_removals_chat_time ON message_removals(chat_jid, message_timestamp);
CREATE INDEX IF NOT EXISTS message_removals_time_chat ON message_removals(message_timestamp, chat_jid);`

type removalCounters struct{ counts [4]atomic.Int64 }

func removalPaths() [4]string {
	return [4]string{"local_delete", "chat_delete", "delete_for_me", "orphan"}
}

type removalChatAudit struct {
	counts [4]int64
	ids    []string
}

type removalAudit struct{ chats map[string]*removalChatAudit }

// Optional context instrumentation counts the helper's actual SQL operations
// in work-bound tests without adding a timing assumption or shared state.
type removalStatementCounterKey struct{}

type removalSQL struct {
	tx         *sql.Tx
	statements *atomic.Int64
}

func (q removalSQL) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if q.statements != nil {
		q.statements.Add(1)
	}
	return q.tx.ExecContext(ctx, query, args...)
}

func (q removalSQL) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if q.statements != nil {
		q.statements.Add(1)
	}
	return q.tx.QueryContext(ctx, query, args...)
}

// recordMessageRemoval copies metadata and deletes exactly the same selection.
// Callers own the transaction and publish the audit only after a successful commit.
// Predicates are internal SQL; all caller values must be bound in args.
func recordMessageRemoval(ctx context.Context, tx *sql.Tx, audit *removalAudit, path, predicate string, args ...any) (int64, error) {
	statements, _ := ctx.Value(removalStatementCounterKey{}).(*atomic.Int64)
	queries := removalSQL{tx: tx, statements: statements}
	index := -1
	for i, candidate := range removalPaths() {
		if path == candidate {
			index = i
		}
	}
	if index < 0 {
		return 0, fmt.Errorf("unknown removal path %q", path)
	}

	// The audit write reserves the writer before reads, avoiding a deferred
	// read transaction upgrade after another connection commits.

	_, err := queries.ExecContext(ctx, `INSERT OR REPLACE INTO message_removals (id, chat_jid, removed_at, path, message_timestamp) SELECT id, chat_jid, ?, ?, timestamp FROM messages WHERE `+predicate, append([]any{dbTime(time.Now()), path}, args...)...)
	if err != nil {
		return 0, err
	}
	// Drain both bounded metadata cursors before deleting on this transaction.
	rows, err := queries.QueryContext(ctx, `SELECT chat_jid, COUNT(*) FROM messages WHERE `+predicate+` GROUP BY chat_jid`, args...)
	if err != nil {
		return 0, err
	}
	counts := map[string]int64{}
	var expected int64
	for rows.Next() {
		var chat string
		var n int64
		if err := rows.Scan(&chat, &n); err != nil {
			_ = rows.Close()
			return 0, err
		}
		counts[chat] = n
		expected += n
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, err
	}
	if expected == 0 {
		return 0, nil
	}
	// The SDK logger has no enabled-level probe. Sample at most 20 IDs per
	// chat over the whole operation, independently of the deleted row count.
	ids := map[string][]string{}
	for chat := range counts {
		remaining := 20
		if previous := audit.chats[chat]; previous != nil {
			remaining -= len(previous.ids)
		}
		if remaining == 0 {
			continue
		}
		sampleArgs := append(append([]any(nil), args...), chat, remaining)
		rows, err = queries.QueryContext(ctx, `SELECT id FROM messages WHERE (`+predicate+`) AND chat_jid=? LIMIT ?`, sampleArgs...)
		if err != nil {
			return 0, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return 0, err
			}
			ids[chat] = append(ids[chat], id)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return 0, err
		}
	}

	result, err := queries.ExecContext(ctx, `DELETE FROM messages WHERE `+predicate, args...)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n != expected {
		return 0, fmt.Errorf("removal count changed within transaction: got %d want %d", n, expected)
	}
	if audit.chats == nil {
		audit.chats = make(map[string]*removalChatAudit)
	}
	for chat, count := range counts {
		summary := audit.chats[chat]
		if summary == nil {
			summary = &removalChatAudit{}
			audit.chats[chat] = summary
		}
		summary.counts[index] += count
		remaining := 20 - len(summary.ids)
		summary.ids = append(summary.ids, ids[chat][:min(remaining, len(ids[chat]))]...)
	}
	return n, nil
}

func (store *MessageStore) publishRemovals(audit *removalAudit, path string) {
	chats := make([]string, 0, len(audit.chats))
	for chat := range audit.chats {
		chats = append(chats, chat)
	}
	sort.Strings(chats)
	for _, chat := range chats {
		summary := audit.chats[chat]
		var total int64
		for i, n := range summary.counts {
			store.removals.counts[i].Add(n)
			total += n
		}
		if total == 0 {
			continue
		}
		bridgeLog.Infof("Message removal: path=%s chat=%s count=%d orphan=%d", path, chat, total, summary.counts[3])
		more := ""
		if total > int64(len(summary.ids)) {
			more = fmt.Sprintf(" +%d more", total-int64(len(summary.ids)))
		}
		bridgeLog.Debugf("Message removal IDs: path=%s chat=%s ids=%s%s", path, chat, strings.Join(summary.ids, ","), more)
	}
}
