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
 path TEXT NOT NULL,
 message_timestamp TIMESTAMP, PRIMARY KEY(id, chat_jid)
); CREATE INDEX IF NOT EXISTS message_removals_chat_time ON message_removals(chat_jid, message_timestamp);`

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

func countRemovalStatement(statements *atomic.Int64) {
	if statements != nil {
		statements.Add(1)
	}
}

// recordMessageRemoval copies metadata and deletes exactly the same selection.
// Callers own the transaction and publish the audit only after a successful commit.
// Predicates are internal SQL; all caller values must be bound in args.
func recordMessageRemoval(ctx context.Context, tx *sql.Tx, audit *removalAudit, path string, chats []string, predicate string, args ...any) (int64, error) {
	statements, _ := ctx.Value(removalStatementCounterKey{}).(*atomic.Int64)
	index := -1
	for i, candidate := range removalPaths() {
		if path == candidate {
			index = i
		}
	}
	if index < 0 {
		return 0, fmt.Errorf("unknown removal path %q", path)
	}

	counts := map[string]int64{}
	var expected int64
	// INSERT reserves the writer and provides counts without a second scan.
	for _, chat := range chats {
		if _, seen := counts[chat]; seen {
			continue
		}
		insertArgs := append([]any{dbTime(time.Now()), path}, args...)
		insertArgs = append(insertArgs, chat)
		countRemovalStatement(statements)
		result, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO message_removals (id, chat_jid, removed_at, path, message_timestamp) SELECT id, chat_jid, ?, ?, timestamp FROM messages WHERE (`+predicate+`) AND chat_jid=?`, insertArgs...) //nolint:gosec // Only fixed bridge predicates and generated placeholders are concatenated; request values are bound.
		if err != nil {
			return 0, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		counts[chat] = n
		expected += n
	}
	if expected == 0 {
		return 0, nil
	}
	ids := map[string][]string{}
	for chat := range counts {
		if counts[chat] == 0 || !bridgeDebugEnabled() {
			continue
		}
		remaining := 20
		if previous := audit.chats[chat]; previous != nil {
			remaining -= len(previous.ids)
		}
		if remaining == 0 {
			continue
		}
		sampleArgs := append(append([]any(nil), args...), chat, remaining)
		countRemovalStatement(statements)
		rows, err := tx.QueryContext(ctx, `SELECT id FROM messages WHERE (`+predicate+`) AND chat_jid=? LIMIT ?`, sampleArgs...) //nolint:gosec // Only fixed bridge predicates and generated placeholders are concatenated; request values are bound.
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

	countRemovalStatement(statements)
	result, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE `+predicate, args...) //nolint:gosec // Only fixed bridge predicates and generated placeholders are concatenated; request values are bound.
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

// relabelChatRemovals keeps earlier local-only audit entries from advertising
// recoverable history after WhatsApp accepted erasure of the same range.
func relabelChatRemovals(ctx context.Context, tx *sql.Tx, chats []string, upTo time.Time) error {
	statements, _ := ctx.Value(removalStatementCounterKey{}).(*atomic.Int64)
	countRemovalStatement(statements)
	_, err := tx.ExecContext(ctx, `UPDATE message_removals SET path='chat_delete' WHERE path='local_delete' AND chat_jid IN `+placeholders(len(chats))+` AND (message_timestamp <= ? OR message_timestamp IS NULL)`, stringArgs(chats, dbTime(upTo))...) //nolint:gosec // Only generated placeholders are concatenated; chat JIDs and the anchor are bound.
	return err
}

// relabelKeyRemovals applies an accepted delete-for-me to earlier local-only
// copies, including aliases whose message row was already removed.
func relabelKeyRemovals(ctx context.Context, tx *sql.Tx, keys []mediaRow) error {
	const chunkSize = 200
	for start := 0; start < len(keys); start += chunkSize {
		chunk := keys[start:min(start+chunkSize, len(keys))]
		values := make([]string, 0, len(chunk))
		args := make([]any, 0, 2*len(chunk))
		for _, key := range chunk {
			values = append(values, "(?,?)")
			args = append(args, key.ID, key.ChatJID)
		}
		statements, _ := ctx.Value(removalStatementCounterKey{}).(*atomic.Int64)
		countRemovalStatement(statements)
		if _, err := tx.ExecContext(ctx, `UPDATE message_removals SET path='delete_for_me' WHERE path='local_delete' AND (id, chat_jid) IN (VALUES `+strings.Join(values, ",")+`)`, args...); err != nil { //nolint:gosec // Only generated placeholders are concatenated; IDs and chat JIDs are bound.
			return err
		}
	}
	return nil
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
