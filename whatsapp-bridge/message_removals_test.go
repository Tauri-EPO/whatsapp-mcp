package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMessageRemovalOperations(t *testing.T) {
	paths := removalPaths()
	for index, path := range paths[:3] {
		t.Run(path, func(t *testing.T) {
			store := newTestMessageStore(t)
			const chat = "5511999999999@s.whatsapp.net"
			seedMessage(t, store, "original", chat, true)
			seedMessage(t, store, "pointer", chat, false)
			if _, err := store.db.Exec(`UPDATE messages SET media_type='reaction', target_message_id='original' WHERE id='pointer'`); err != nil {
				t.Fatal(err)
			}
			rec := installRecordingLogger(t)
			var err error
			switch path {
			case "local_delete":
				err = store.DeleteMessageRow("original", chat)
			case "chat_delete":
				_, err = store.deleteChatRows(context.Background(), []string{chat}, time.Now().Add(time.Hour), nil)
			case "delete_for_me":
				_, err = store.deleteMessageRows(context.Background(), []mediaRow{{ID: "original", ChatJID: chat}})
			}
			if err != nil {
				t.Fatal(err)
			}
			var count int
			wantRows := 2
			if path == "local_delete" {
				wantRows = 1
			}
			if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_removals`).Scan(&count); err != nil || count != wantRows {
				t.Fatalf("tombstones=%d err=%v", count, err)
			}
			wantPrimary, wantOrphan := int64(1), int64(1)
			if path == "local_delete" {
				wantOrphan = 0
			}
			if path == "chat_delete" {
				wantPrimary, wantOrphan = 2, 0
			}
			if store.removals.counts[index].Load() != wantPrimary || store.removals.counts[3].Load() != wantOrphan {
				t.Fatal("wrong counters")
			}
			if strings.Count(rec.String(), "[INFO]") != 1 || strings.Contains(rec.String(), "hello") {
				t.Fatal(rec.String())
			}
		})
	}
}

func TestLocalDeletePreservesReactionAndVotePointers(t *testing.T) {
	store := newTestMessageStore(t)
	const chat = "5511999999999@s.whatsapp.net"
	for _, id := range []string{"original", "reaction", "poll_vote"} {
		seedMessage(t, store, id, chat, true)
	}
	if _, err := store.db.Exec(`UPDATE messages SET media_type=id, target_message_id='original' WHERE id <> 'original'`); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteMessageRow("original", chat); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id IN ('reaction','poll_vote')`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("pointers=%d err=%v", count, err)
	}
	if store.removals.counts[0].Load() != 1 || store.removals.counts[3].Load() != 0 {
		t.Fatal("local deletion cascaded")
	}
}

func TestChatRangeRemovalKeepsPointerPath(t *testing.T) {
	store := newTestMessageStore(t)
	const chat = "5511999999999@s.whatsapp.net"
	seedMessage(t, store, "kept-target", chat, true)
	seedMessage(t, store, "pointer", chat, false)
	if _, err := store.db.Exec(`UPDATE messages SET media_type=CASE id WHEN 'kept-target' THEN 'image' ELSE 'reaction' END, target_message_id='kept-target'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.deleteChatRows(context.Background(), []string{chat}, time.Now().Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	var path string
	if err := store.db.QueryRow(`SELECT path FROM message_removals WHERE id='pointer'`).Scan(&path); err != nil || path != "chat_delete" {
		t.Fatalf("path=%s err=%v", path, err)
	}
}

func TestRemovalSummariesPerChat(t *testing.T) {
	for _, path := range []string{"chat_delete", "delete_for_me"} {
		t.Run(path, func(t *testing.T) {
			store := newTestMessageStore(t)
			chats := []string{"5511999999999@s.whatsapp.net", "123456789012345@lid"}
			var keys []mediaRow
			for i, chat := range chats {
				for n := 0; n <= i; n++ {
					id := fmt.Sprintf("id-%d", n)
					seedMessage(t, store, id, chat, true)
					keys = append(keys, mediaRow{ID: id, ChatJID: chat})
				}
			}
			rec := installRecordingLogger(t)
			var err error
			if path == "chat_delete" {
				_, err = store.deleteChatRows(context.Background(), chats, time.Now().Add(time.Hour), nil)
			} else {
				_, err = store.deleteMessageRows(context.Background(), keys)
			}
			if err != nil {
				t.Fatal(err)
			}
			for i, chat := range chats {
				if !strings.Contains(rec.String(), fmt.Sprintf("chat=%s count=%d", chat, i+1)) {
					t.Fatal(rec.String())
				}
			}
			if strings.Count(rec.String(), "[INFO]") != 2 || strings.Contains(rec.String(), "hello") {
				t.Fatal(rec.String())
			}
			index := 1
			if path == "delete_for_me" {
				index = 2
			}
			if store.removals.counts[index].Load() != 3 {
				t.Fatal("counter differs from chat totals")
			}
		})
	}
}

func TestLargeRemovalCleanupWorkBound(t *testing.T) {
	for _, path := range []string{"chat_delete", "delete_for_me"} {
		t.Run(path, func(t *testing.T) {
			store := newTestMessageStore(t)
			installRecordingLogger(t)
			const chat = "5511999999999@s.whatsapp.net"
			at := time.Now()
			if err := store.StoreChat(chat, "Alice", at); err != nil {
				t.Fatal(err)
			}
			keys := make([]mediaRow, 0, 4000)
			var media []mediaRow
			if err := store.Batch(func(batch *messageBatch) error {
				for i := range 4000 {
					id := fmt.Sprintf("row-%04d", i)
					kind := ""
					if i < 3000 {
						kind = "image"
					}
					if err := batch.StoreMessage(storedMessage{ID: id, ChatJID: chat, Sender: "5511999999999", Content: "bulk sample", Timestamp: at, MediaType: kind, FileLength: 0}); err != nil {
						return err
					}
					key := mediaRow{ID: id, ChatJID: chat}
					keys = append(keys, key)
					if kind != "" {
						media = append(media, key)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var statements atomic.Int64
			ctx := context.WithValue(context.Background(), removalStatementCounterKey{}, &statements)
			var n int64
			var err error
			if path == "chat_delete" {
				n, err = store.deleteChatRows(ctx, []string{chat}, at.Add(time.Second), media)
			} else {
				n, err = store.deleteMessageRows(ctx, keys)
			}
			if err != nil || n != 4000 {
				t.Fatalf("removed=%d error=%v", n, err)
			}
			if count := statements.Load(); count > 100 || count == 0 {
				t.Fatalf("audited SQL statements=%d, want 1..100 for 4000 rows", count)
			}
			var tombstones int
			if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_removals`).Scan(&tombstones); err != nil || tombstones != 4000 {
				t.Fatalf("audit rows=%d error=%v", tombstones, err)
			}
		})
	}
}

func TestRemovalInfoSkipsSampleAndCountReads(t *testing.T) {
	store := newTestMessageStore(t)
	const chat = "5511999999999@s.whatsapp.net"
	seedMessage(t, store, "one", chat, true)
	installRecordingLogger(t)
	bridgeLog = newTextWriter("Test", "INFO", io.Discard, false)
	var statements atomic.Int64
	ctx := context.WithValue(context.Background(), removalStatementCounterKey{}, &statements)
	n, err := store.deleteChatRows(ctx, []string{chat}, time.Now().Add(time.Second), nil)
	if err != nil || n != 1 {
		t.Fatalf("removed=%d err=%v", n, err)
	}
	if got := statements.Load(); got != 3 {
		t.Fatalf("audit statements=%d, want relabel UPDATE, INSERT and DELETE only", got)
	}
	var indexes int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND tbl_name='message_removals'`).Scan(&indexes); err != nil || indexes != 2 {
		t.Fatalf("indexes=%d err=%v", indexes, err)
	}
	for _, logger := range []interface{ DebugEnabled() bool }{newTextWriter("Test", "DEBUG", io.Discard, false), newJSONLogger("Test", "DEBUG", io.Discard)} {
		if !logger.DebugEnabled() {
			t.Fatal("debug logger reports disabled")
		}
	}
	if newJSONLogger("Test", "INFO", io.Discard).DebugEnabled() {
		t.Fatal("INFO JSON logger reports DEBUG enabled")
	}
}

func TestRemovalPathValidationIsOwnedByGo(t *testing.T) {
	store := newTestMessageStore(t)
	const chat = "5511999999999@s.whatsapp.net"
	seedMessage(t, store, "one", chat, true)
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := recordMessageRemoval(context.Background(), tx, &removalAudit{}, "unrecognized", []string{chat}, "id=? AND chat_jid=?", "one", chat); err == nil {
		t.Fatal("unknown path accepted")
	}
	// A future release may add a path without rebuilding old archive tables.
	if _, err := tx.Exec(`INSERT INTO message_removals VALUES ('future', ?, ?, 'future_path', ?)`, chat, dbTime(time.Now()), dbTime(time.Now())); err != nil {
		t.Fatal(err)
	}
}

func TestRemovalDebugSamplePerChat(t *testing.T) {
	store := newTestMessageStore(t)
	chats := []string{"5511999999999@s.whatsapp.net", "123456789012345@lid"}
	for _, chat := range chats {
		for i := range 30 {
			seedMessage(t, store, fmt.Sprintf("sample-%02d", i), chat, true)
		}
	}
	rec := installRecordingLogger(t)
	if _, err := store.deleteChatRows(context.Background(), chats, time.Now().Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	for _, chat := range chats {
		matched := false
		for _, line := range strings.Split(rec.String(), "\n") {
			if !strings.Contains(line, "[DEBUG]") || !strings.Contains(line, "chat="+chat+" ") {
				continue
			}
			_, ids, ok := strings.Cut(line, "ids=")
			if !ok || !strings.HasSuffix(ids, " +10 more") {
				t.Fatal(line)
			}
			sample := strings.TrimSuffix(ids, " +10 more")
			if len(strings.Split(sample, ",")) != 20 || sample == "" {
				t.Fatal(line)
			}
			matched = true
		}
		if !matched {
			t.Fatal("missing chat sample", chat)
		}
	}
}

func TestMessageRemovalUnknownTimestamp(t *testing.T) {
	for _, path := range []string{"local_delete", "delete_for_me"} {
		t.Run(path, func(t *testing.T) {
			store := newTestMessageStore(t)
			const chat = "5511999999999@s.whatsapp.net"
			seedMessage(t, store, "unknown-time", chat, true)
			if _, err := store.db.Exec(`UPDATE messages SET timestamp=NULL WHERE id='unknown-time'`); err != nil {
				t.Fatal(err)
			}
			var err error
			if path == "local_delete" {
				err = store.DeleteMessageRow("unknown-time", chat)
			} else {
				_, err = store.deleteMessageRows(context.Background(), []mediaRow{{ID: "unknown-time", ChatJID: chat}})
			}
			if err != nil {
				t.Fatal(err)
			}
			var n int
			if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_removals WHERE id='unknown-time' AND message_timestamp IS NULL`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("unknown time lost: %d %v", n, err)
			}
		})
	}
}

func TestMessageRemovalBoundedIDsAndRepeat(t *testing.T) {
	store := newTestMessageStore(t)
	const chat = "5511999999999@s.whatsapp.net"
	for i := range 25 {
		seedMessage(t, store, fmt.Sprintf("id-%02d", i), chat, true)
	}
	rec := installRecordingLogger(t)
	if _, err := store.deleteChatRows(context.Background(), []string{chat}, time.Now().Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.String(), "+5 more") || strings.Contains(rec.String(), "id-24") {
		t.Fatal(rec.String())
	}
	seedMessage(t, store, "id-00", chat, true)
	if err := store.DeleteMessageRow("id-00", chat); err != nil {
		t.Fatal(err)
	}
	var path, removed, stamp string
	if err := store.db.QueryRow(`SELECT path, CAST(removed_at AS TEXT), CAST(message_timestamp AS TEXT) FROM message_removals WHERE id='id-00'`).Scan(&path, &removed, &stamp); err != nil {
		t.Fatal(err)
	}
	if path != "local_delete" || len(removed) != len(dbTime(time.Now())) || len(stamp) != len(dbTime(time.Now())) {
		t.Fatalf("path=%s times=%s %s", path, removed, stamp)
	}
}

func TestMessageRemovalMetricsAndHTTPMissing(t *testing.T) {
	store := newTestMessageStore(t)
	b := testBridge(t, nil, store, installRecordingLogger(t))
	for _, path := range removalPaths() {
		if !strings.Contains(b.renderMetrics(), fmt.Sprintf(`whatsapp_bridge_messages_removed_total{path=%q} 0`, path)) {
			t.Fatal("missing zero label", path)
		}
	}
	h := handleDeleteMessage(store, nil, parseChatPolicy(""), storeWriteOwner(t, store))
	response, _ := postDelete(h, `{"chat_jid":"5511999999999@s.whatsapp.net","message_id":"missing"}`)
	if response.Code != 404 || store.removals.counts[0].Load() != 0 {
		t.Fatal("missing key changed counter", response.Code)
	}
}

func TestMessageRemovalRollbackAndMissing(t *testing.T) {
	store := newTestMessageStore(t)
	const chat = "5511999999999@s.whatsapp.net"
	seedMessage(t, store, "original", chat, true)
	rec := installRecordingLogger(t)
	if err := store.DeleteMessageRow("missing", chat); err != sql.ErrNoRows {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER refuse_removal BEFORE DELETE ON messages BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteMessageRow("original", chat); err == nil {
		t.Fatal("expected rollback")
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_removals`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("tombstones=%d err=%v", count, err)
	}
	if store.removals.counts[0].Load() != 0 || strings.Contains(rec.String(), "[INFO]") {
		t.Fatal("rollback published effects")
	}
}

func TestMessageRemovalBulkSelectionAndRevoke(t *testing.T) {
	store := newTestMessageStore(t)
	const chat = "5511999999999@s.whatsapp.net"
	at := time.Now().UTC().Truncate(time.Second)
	for _, id := range []string{"old", "new", "kept", "gone"} {
		seedMessage(t, store, id, chat, true)
	}
	if _, err := store.db.Exec(`UPDATE messages SET timestamp=?`, dbTime(at)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET timestamp=? WHERE id='new'`, dbTime(at.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE messages SET media_type='image' WHERE id IN ('kept','gone')`); err != nil {
		t.Fatal(err)
	}
	n, err := store.deleteChatRows(context.Background(), []string{chat}, at, []mediaRow{{ID: "gone", ChatJID: chat}})
	if err != nil || n != 2 {
		t.Fatalf("removed=%d err=%v", n, err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_removals WHERE id IN ('new','kept')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("kept rows tombstoned: %d %v", count, err)
	}
	if err := store.MarkMessageDeleted("new", chat, at); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateChatEphemeralSettings(chat, 1, at.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id='new' AND deleted_at IS NOT NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("revoke removed row: %d %v", count, err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_removals WHERE id='new'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("revoke tombstoned: %d %v", count, err)
	}
}

// Reviewed statements live in the helper, or move rows to the phone chat.
func TestEveryMessageDeleteRecordsRemoval(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`(?i)DELETE\s+FROM\s+messages\b`)
	dynamic := regexp.MustCompile("(?i)DELETE\\s+FROM\\s*[`\"]\\s*\\+\\s*([a-zA-Z_][a-zA-Z_0-9]*)")
	reviewedDynamic := map[string]struct {
		tables string
		reason string
	}{
		"delete_message.go": {`[]string{"pending_receipts", "receipt_nonoriginals"}`, "single-row pending receipt bookkeeping; neither table contains message rows"},
		"chat_delete.go":    {`[]string{"pending_receipts", "receipt_nonoriginals"}`, "orphan pending receipt bookkeeping; neither table contains message rows"},
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file) //nolint:gosec // Only Go sources from the fixed current-directory glob are read.
		if err != nil {
			t.Fatal(err)
		}
		dynamicSites := dynamic.FindAllSubmatch(source, -1)
		review, reviewed := reviewedDynamic[file]
		if len(dynamicSites) != 0 || reviewed {
			if !reviewed || len(dynamicSites) != 1 || string(dynamicSites[0][1]) != "table" || !strings.Contains(string(source), review.tables) {
				t.Errorf("%s: concatenated DELETE table: record the removal with recordMessageRemoval or add the site here with a reason and its fixed tables", file)
			} else {
				t.Logf("%s: reviewed dynamic tables %s: %s", file, review.tables, review.reason)
			}
		}
		matches := pattern.FindAllIndex(source, -1)
		allowed := 0
		switch file {
		case "message_removals.go":
			allowed = 1 // audited transactional helper
		case "lid_chat_migration.go":
			allowed = 1 // LID rows are merged/moved into the phone twin; the message survives, so this is not a removal
		}
		if len(matches) != allowed {
			t.Errorf("%s: record the removal with recordMessageRemoval or add the site here with a reason (got %d sites, reviewed %d)", file, len(matches), allowed)
		}
	}
}

func TestChatErasureRelabelsEarlierLocalRemovals(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprint(rollback), func(t *testing.T) {
			store := newTestMessageStore(t)
			chats := []string{"5511999999999@s.whatsapp.net", "123456789012345@lid"}
			anchor := time.Now()
			for _, chat := range chats {
				for _, id := range []string{"old", "unknown", "newer"} {
					var at any = dbTime(anchor.Add(-time.Hour))
					if id == "unknown" {
						at = nil
					}
					if id == "newer" {
						at = dbTime(anchor.Add(time.Hour))
					}
					if _, err := store.db.Exec(`INSERT INTO message_removals VALUES (?, ?, ?, 'local_delete', ?)`, id, chat, dbTime(anchor), at); err != nil {
						t.Fatal(err)
					}
				}
			}
			seedMessage(t, store, "live", chats[0], true)
			if rollback {
				if _, err := store.db.Exec(`CREATE TRIGGER fail_erasure BEFORE DELETE ON messages BEGIN SELECT RAISE(ABORT, 'test rollback'); END`); err != nil {
					t.Fatal(err)
				}
			}
			_, err := store.deleteChatRows(context.Background(), chats, anchor.Add(time.Second), nil)
			if (err != nil) != rollback {
				t.Fatalf("rollback=%v error=%v", rollback, err)
			}
			for _, chat := range chats {
				for _, id := range []string{"old", "unknown", "newer"} {
					want := "chat_delete"
					if rollback || id == "newer" {
						want = "local_delete"
					}
					var path string
					if err := store.db.QueryRow(`SELECT path FROM message_removals WHERE id=? AND chat_jid=?`, id, chat).Scan(&path); err != nil || path != want {
						t.Fatalf("%s %s: path=%s want=%s err=%v", chat, id, path, want, err)
					}
				}
			}
		})
	}
}

func TestDeleteForMeRelabelsEarlierLocalTwin(t *testing.T) {
	store := newTestMessageStore(t)
	chats := []string{"5511999999999@s.whatsapp.net", "123456789012345@lid"}
	seedMessage(t, store, "same", chats[0], true)
	seedMessage(t, store, "other", chats[0], true)
	for _, id := range []string{"same", "other"} {
		if err := store.DeleteMessageRow(id, chats[0]); err != nil {
			t.Fatal(err)
		}
	}
	seedMessage(t, store, "same", chats[1], true)
	_, refs, missing, err := store.deleteForMeRefs(context.Background(), chats, []string{"same"})
	if err != nil || len(missing) != 0 {
		t.Fatalf("refs error=%v missing=%v", err, missing)
	}
	b := testBridge(t, nil, store, nil)
	if _, err := b.deleteForMeLocal(context.Background(), refs); err != nil {
		t.Fatal(err)
	}
	for _, chat := range chats {
		var path string
		if err := store.db.QueryRow(`SELECT path FROM message_removals WHERE id='same' AND chat_jid=?`, chat).Scan(&path); err != nil || path != "delete_for_me" {
			t.Fatalf("%s: path=%s err=%v", chat, path, err)
		}
	}
	var path string
	if err := store.db.QueryRow(`SELECT path FROM message_removals WHERE id='other'`).Scan(&path); err != nil || path != "local_delete" {
		t.Fatalf("unlisted path=%s err=%v", path, err)
	}
}

func TestLIDMigrationPreservesExistingRemovalAudit(t *testing.T) {
	store := newTestMessageStore(t)
	mapping := lidCollisionMapping(t)
	const lid = "111@lid"
	const phone = "222@s.whatsapp.net"
	for _, id := range []string{"restored", "still-gone"} {
		seedMessage(t, store, id, lid, true)
		if err := store.DeleteMessageRow(id, lid); err != nil {
			t.Fatal(err)
		}
	}
	seedMessage(t, store, "restored", lid, true)
	seedMessage(t, store, "moved", lid, true)
	if err := store.MigrateLegacyLIDChatsToPhoneJIDs(mapping, testLogger()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_removals WHERE chat_jid=?`, lid).Scan(&count); err != nil || count != 2 {
		t.Fatalf("LID audit=%d err=%v", count, err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM message_removals WHERE id='moved'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("moved row was tombstoned: %d err=%v", count, err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid=? AND id IN ('restored','moved')`, phone).Scan(&count); err != nil || count != 2 {
		t.Fatalf("phone rows=%d err=%v", count, err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid=?`, lid).Scan(&count); err != nil || count != 0 {
		t.Fatalf("LID rows=%d err=%v", count, err)
	}
}
