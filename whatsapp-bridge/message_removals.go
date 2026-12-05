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

	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO message_removals (id, chat_jid, removed_at, path, message_timestamp) SELECT id, chat_jid, ?, ?, timestamp FROM messages WHERE `+predicate, append([]any{dbTime(time.Now()), path}, args...)...) //nolint:gosec // Same internal predicate as DELETE; values bound.
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM messages WHERE `+predicate+` RETURNING chat_jid, id`, args...) //nolint:gosec // Internal predicates only; values bound.
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	if audit.chats == nil {
		audit.chats = make(map[string]*removalChatAudit)
	}
	var n int64
	for rows.Next() {
		var chat, id string
		if err := rows.Scan(&chat, &id); err != nil {
			return 0, err
		}
		summary := audit.chats[chat]
		if summary == nil {
			summary = &removalChatAudit{}
			audit.chats[chat] = summary
		}
		summary.counts[index]++
		if len(summary.ids) < 20 {
			summary.ids = append(summary.ids, id)
		}
		n++
	}
	return n, rows.Err()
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
