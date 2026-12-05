package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
)

const legacyCacheChat = "111@lid"
const phoneCacheChat = "222@s.whatsapp.net"

func migratedCacheFixture(t *testing.T) (*Bridge, mediaRow, string) {
	t.Helper()
	t.Setenv(storeDirEnv, t.TempDir())
	ms := newTestMessageStore(t)
	b := testBridge(t, nil, ms, testLogger())
	b.Connected = func() bool { return true }
	stamp := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := ms.StoreChat(legacyCacheChat, "Alice", stamp); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreMessage(storedMessage{ID: "CACHED", ChatJID: legacyCacheChat, MediaType: "image", Timestamp: stamp}); err != nil {
		t.Fatal(err)
	}
	name := mediaFileName("image", stamp, "CACHED", "")
	dir := filepath.Join(storeDir(), legacyCacheChat)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte("legacy bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(lidCollisionMapping(t), testLogger()); err != nil {
		t.Fatal(err)
	}
	row, err := ms.MediaRow("CACHED", phoneCacheChat)
	if err != nil {
		t.Fatal(err)
	}
	return b, row, file
}

func TestMigratedCacheDownloadAndRead(t *testing.T) {
	b, row, file := migratedCacheFixture(t)
	// No CDN credentials or connected SDK: a network fetch cannot succeed.
	rec := httptest.NewRecorder()
	b.handleDownload()(rec, downloadRequest("", `{"message_id":"CACHED","chat_jid":"222@s.whatsapp.net"}`))
	var response DownloadMediaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != 200 || !response.Success || response.Path != file {
		t.Fatal(rec.Code, rec.Body.String(), err)
	}
	f, _, err := b.mediaStorage().Open(context.Background(), row, "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || string(data) != "legacy bytes" {
		t.Fatal(string(data), err)
	}
	if err := b.StoreRoot.MkdirAll(phoneCacheChat, storeDirMode); err != nil {
		t.Fatal(err)
	}
	_, err = b.mediaStorage().Write(t.Context(), row, func(rel string) (int64, error) {
		if filepath.Dir(rel) != phoneCacheChat {
			t.Fatal("new write targeted legacy directory", rel)
		}
		return writeMediaFile(b.StoreRoot, rel, func(f *os.File) error { _, err := io.WriteString(f, "new phone bytes"); return err })
	})
	if err != nil {
		t.Fatal(err)
	}
	if original, err := os.ReadFile(file); err != nil || string(original) != "legacy bytes" { //nolint:gosec // file is created by migratedCacheFixture inside this test's temporary store.
		t.Fatal("new write changed the legacy file", string(original), err)
	}
}

func TestMigratedCacheRelativeStoreDownloadPath(t *testing.T) {
	b, row, legacy := migratedCacheFixture(t)
	root := storeDir()
	t.Chdir(filepath.Dir(root))
	t.Setenv(storeDirEnv, filepath.Base(root))
	if err := b.StoreRoot.Remove(filepath.Join(legacyCacheChat, filepath.Base(legacy))); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.db.Exec(`UPDATE messages SET direct_path='/fake',media_key=x'01',file_sha256=x'02',file_enc_sha256=x'03',file_length=12 WHERE id=?`, row.ID); err != nil {
		t.Fatal(err)
	}
	b.Client = newTestClient(&mockLIDStore{})
	transfers := 0
	b.mediaTransfer = func(ctx context.Context, _ whatsmeow.DownloadableMessage, rel string) (int64, error) {
		transfers++
		return writeMediaDownload(ctx, b.StoreRoot, rel, func(_ context.Context, f whatsmeow.File) error { _, err := f.Write([]byte("legacy bytes")); return err })
	}
	want := filepath.Join(root, phoneCacheChat, filepath.Base(legacy))
	for attempt := range 3 {
		if attempt == 2 {
			if err := b.StoreRoot.Rename(filepath.Join(phoneCacheChat, filepath.Base(legacy)), filepath.Join(legacyCacheChat, filepath.Base(legacy))); err != nil {
				t.Fatal(err)
			}
			want = legacy
		}
		rec := httptest.NewRecorder()
		b.handleDownload()(rec, downloadRequest("", `{"message_id":"CACHED","chat_jid":"222@s.whatsapp.net"}`))
		var response DownloadMediaResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != 200 || response.Path != want || !filepath.IsAbs(response.Path) || transfers != 1 {
			t.Fatal(attempt, rec.Code, rec.Body.String(), transfers, err)
		}
	}
}

func TestMigratedCachePurgeAndDuplicates(t *testing.T) {
	for _, criteria := range []bool{false, true} {
		for _, duplicate := range []bool{false, true} {
			t.Run(strings.Join([]string{map[bool]string{true: "criteria", false: "id"}[criteria], map[bool]string{true: "duplicate", false: "legacy"}[duplicate]}, "/"), func(t *testing.T) {
				b, row, legacy := migratedCacheFixture(t)
				phone := filepath.Join(storeDir(), phoneCacheChat, filepath.Base(legacy))
				if duplicate {
					if err := os.MkdirAll(filepath.Dir(phone), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(phone, []byte("phone"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				usage, err := b.mediaStorage().Usage(t.Context())
				wantBytes := int64(len("legacy bytes"))
				if duplicate {
					wantBytes += 5
				}
				wantFiles := 1
				if duplicate {
					wantFiles++
				}
				if err != nil || usage.Files != wantFiles || usage.Bytes != wantBytes {
					t.Fatal(usage, err)
				}
				entry, err := b.mediaStorage().Lookup(t.Context(), row)
				if err != nil || entry == nil || (duplicate && entry.Bytes != 5) {
					t.Fatal(entry, err)
				}
				body := `{"items":[{"message_id":"CACHED","chat_jid":"222@s.whatsapp.net"}],"dry_run":false}`
				if criteria {
					body = `{"chat_jid":"222@s.whatsapp.net","dry_run":false}`
				}
				code, result := purgeCall(t, b, body)
				if code != 200 || result.PurgedFiles != 1 || result.PurgedBytes != wantBytes || fileExists(legacy) || fileExists(phone) {
					t.Fatal(code, result)
				}
			})
		}
	}
}

type countedCacheReader struct {
	*sql.DB
	queries int
}

func (r *countedCacheReader) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.queries++
	return r.DB.QueryContext(ctx, query, args...)
}

func TestLegacyCacheAccountingWalkBounded(t *testing.T) {
	b, _, _ := migratedCacheFixture(t)
	for i := range 50 {
		name := mediaFileName("image", time.Now(), fmt.Sprintf("FILE%d", i), "")
		if _, err := writeMediaFile(b.StoreRoot, filepath.Join(legacyCacheChat, name), func(f *os.File) error { _, err := f.Write([]byte("x")); return err }); err != nil {
			t.Fatal(err)
		}
	}
	reader := &countedCacheReader{DB: b.Store.db}
	legacy, err := readMediaCacheLegacy(t.Context(), reader, true)
	if err != nil || reader.queries != 2 {
		t.Fatal("ownership must be one ledger and one batch query", reader.queries, err)
	}
	for _, attributed := range []bool{false, true} {
		opens := map[string]int{}
		openDir := func(root *os.Root, chat string) (*os.Root, error) {
			opens[chat]++
			return openChatMediaDir(root, chat)
		}
		files := 0
		callback := func(_ string, _ *cachedMedia) { files++ }
		if attributed {
			err = legacy.eachWithOpener(t.Context(), b.StoreRoot, openDir, callback)
		} else {
			err = eachCachedMediaWithOpener(t.Context(), b.StoreRoot, openDir, callback)
		}
		if err != nil || files != 51 || opens[legacyCacheChat] != 1 || opens[phoneCacheChat] > 1 || reader.queries != 2 {
			t.Fatal(attributed, files, opens, reader.queries, err)
		}
	}
	// A nil database would panic if either physical totals or an ordinary
	// quota admission attempted any ledger/ownership SQL.
	b.Store = &MessageStore{}
	usage, err := b.mediaStorage().Usage(t.Context())
	if err != nil || usage.Files != 51 || usage.Bytes != 62 {
		t.Fatal(usage, err)
	}
	b.MediaQuotaBytes = 10000
	_, release, err := b.acquireMediaQuota(t.Context(), 1)
	release()
	if err != nil {
		t.Fatal("plain quota admission consulted the database", err)
	}
}

func TestMigratedCacheDuplicateRemovalBytes(t *testing.T) {
	for _, action := range []string{"operator", "eviction", "vanished_copy"} {
		t.Run(action, func(t *testing.T) {
			b, row, legacyFile := migratedCacheFixture(t)
			phoneFile := filepath.Join(phoneCacheChat, filepath.Base(legacyFile))
			if err := b.StoreRoot.MkdirAll(phoneCacheChat, storeDirMode); err != nil {
				t.Fatal(err)
			}
			if _, err := writeMediaFile(b.StoreRoot, phoneFile, func(f *os.File) error { _, err := f.Write([]byte("phone")); return err }); err != nil {
				t.Fatal(err)
			}
			switch action {
			case "operator":
				for _, dry := range []bool{true, false} {
					result, err := b.purgeOperatorMedia(t.Context(), operatorMediaPurge{Type: "image", Chat: phoneCacheChat, DryRun: &dry})
					if err != nil || result.Files != 1 || result.FreedBytes != 17 || result.Failed != 0 {
						t.Fatal(dry, result, err)
					}
				}
			case "eviction":
				b.MediaQuotaBytes, b.MediaEvictTypes = 17, []string{"image"}
				_, release, err := b.acquireMediaQuota(t.Context(), 1)
				release()
				if err != nil || b.metrics.mediaEvicted["image"] != 17 {
					t.Fatal(b.metrics.mediaEvicted, err)
				}
			case "vanished_copy":
				legacy, err := b.Store.mediaCacheLegacy(t.Context(), true)
				if err != nil {
					t.Fatal(err)
				}
				found, err := legacy.find(b.StoreRoot, phoneCacheChat, mediaFileNames(row.MediaType, row.Timestamp, row.ID, row.Filename))
				if err != nil || found == nil {
					t.Fatal(found, err)
				}
				defer found.Close()
				if err := b.StoreRoot.Remove(filepath.Join(legacyCacheChat, filepath.Base(legacyFile))); err != nil {
					t.Fatal(err)
				}
				if bytes, err := found.Remove(); err != nil || bytes != 5 {
					t.Fatal("counted bytes of an already absent copy", bytes, err)
				}
			}
			if fileExists(legacyFile) || fileExists(storePath(phoneFile)) {
				t.Fatal("duplicate survived removal")
			}
		})
	}
}

func TestMigratedCacheMixedDirectoryOwnership(t *testing.T) {
	b, row, migrated := migratedCacheFixture(t)
	stamp := time.Now().Truncate(time.Second)
	if err := b.Store.StoreChat(legacyCacheChat, "Alice", stamp); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.StoreMessage(storedMessage{ID: "RETAINED", ChatJID: legacyCacheChat, MediaType: "image", Timestamp: stamp}); err != nil {
		t.Fatal(err)
	}
	retained := filepath.Join(filepath.Dir(migrated), mediaFileName("image", stamp, "RETAINED", ""))
	if err := os.WriteFile(retained, []byte("retained"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := lidCollisionMapping(t)
	changeLIDMap(t, changed, `UPDATE whatsmeow_lid_map SET pn='444' WHERE lid='111'`)
	if err := b.Store.MigrateLegacyLIDChatsToPhoneJIDs(changed, testLogger()); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	if err := b.eachCachedMedia(t.Context(), func(chat string, _ *cachedMedia) { counts[chat]++ }); err != nil || counts[phoneCacheChat] != 1 || counts[legacyCacheChat] != 1 {
		t.Fatal(counts, err)
	}
	if entry, err := b.mediaStorage().Lookup(t.Context(), row); err != nil || entry == nil {
		t.Fatal(entry, err)
	}
	b.Store.db.SetMaxOpenConns(1)
	if err := b.eachCachedMedia(t.Context(), func(_ string, _ *cachedMedia) {
		if inUse := b.Store.db.Stats().InUse; inUse != 0 {
			t.Error("ownership cursor was not drained before disk callbacks", inUse)
		}
	}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	b.handleOperatorMediaUsage(rec, httptest.NewRequest("GET", "/operator/v1/media/usage", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), phoneCacheChat) || !strings.Contains(rec.Body.String(), legacyCacheChat) {
		t.Fatal("operator attribution lost a namespace", rec.Code, rec.Body.String())
	}
	code, result := purgeCall(t, b, `{"chat_jid":"222@s.whatsapp.net","dry_run":false}`)
	if code != 200 || result.PurgedFiles != 1 || fileExists(migrated) || !fileExists(retained) {
		t.Fatal(code, result)
	}
}

func TestMigratedCacheRetentionAndEviction(t *testing.T) {
	for _, eviction := range []bool{false, true} {
		t.Run(map[bool]string{true: "eviction", false: "retention"}[eviction], func(t *testing.T) {
			b, _, file := migratedCacheFixture(t)
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(file, old, old); err != nil {
				t.Fatal(err)
			}
			if eviction {
				b.MediaQuotaBytes, b.MediaEvictTypes = 12, []string{"image"}
				_, release, err := b.acquireMediaQuota(t.Context(), 1)
				release()
				if err != nil {
					t.Fatal(err)
				}
			} else {
				removed, _, failed := b.mediaStorage().Sweep(t.Context(), 24*time.Hour, nil, time.Now())
				if removed != 1 || failed != 0 {
					t.Fatal(removed, failed)
				}
			}
			if fileExists(file) {
				t.Fatal("legacy cache file survived cleanup")
			}
		})
	}
}

func TestMigratedCacheRetainedTwinKeepsDirectoryOwnership(t *testing.T) {
	b, row, file := migratedCacheFixture(t)
	if err := b.Store.StoreChat(legacyCacheChat, "Alice", row.Timestamp); err != nil {
		t.Fatal(err)
	}
	if err := b.Store.StoreMessage(storedMessage{ID: row.ID, ChatJID: legacyCacheChat, MediaType: row.MediaType, Timestamp: row.Timestamp}); err != nil {
		t.Fatal(err)
	}
	owners := map[string]int{}
	if err := b.eachCachedMedia(t.Context(), func(chat string, _ *cachedMedia) { owners[chat]++ }); err != nil || owners[legacyCacheChat] != 1 || owners[phoneCacheChat] != 0 {
		t.Fatal(owners, err)
	}
	code, result := purgeCall(t, b, `{"chat_jid":"222@s.whatsapp.net","dry_run":false}`)
	if code != 200 || result.PurgedFiles != 0 || !fileExists(file) {
		t.Fatal("criteria purge crossed into a retained LID twin", code, result)
	}
	code, result = purgeCall(t, b, `{"items":[{"message_id":"CACHED","chat_jid":"222@s.whatsapp.net"}],"dry_run":false}`)
	if code != 200 || result.PurgedFiles != 0 || !fileExists(file) {
		t.Fatal("by-ID purge crossed into a retained LID twin", code, result)
	}
	// The offline migration preloads a read snapshot but deletion must resolve
	// ownership too, preserving a retained LID row's readable cache.
	readSnapshot, err := b.Store.mediaCacheLegacy(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	storage := localMediaStorage{root: b.StoreRoot, store: b.Store, legacy: readSnapshot}
	results, err := storage.Delete(t.Context(), []mediaRow{row}, false)
	if err != nil || len(results) != 1 || results[0].Purged || !fileExists(file) {
		t.Fatal(results, err)
	}
	row.ChatJID = legacyCacheChat
	if entry, err := storage.Lookup(t.Context(), row); err != nil || entry == nil {
		t.Fatal("retained LID row lost its cached bytes", entry, err)
	}
	// Offline migration shares a wide snapshot across its workers: reading
	// remains permissive while removal is guarded, with no per-file SQL.
	snapshot, err := b.Store.mediaCacheLegacy(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	storage = localMediaStorage{root: b.StoreRoot, legacy: snapshot, store: &MessageStore{}}
	row.ChatJID = phoneCacheChat
	if entry, err := storage.Lookup(t.Context(), row); err != nil || entry == nil {
		t.Fatal("wide snapshot prevented a read of shared bytes", entry, err)
	}
	results, err = storage.Delete(t.Context(), []mediaRow{row}, false)
	if err != nil || results[0].Purged || !fileExists(file) {
		t.Fatal("preloaded snapshot did not preserve the retained twin", results, err)
	}
}

func TestMigratedCacheLedgerPhoneAlternate(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(map[bool]string{true: "mixed", false: "whole"}[mixed], func(t *testing.T) {
			b, _, file := migratedCacheFixture(t)
			const actual = "5511999999999@s.whatsapp.net"
			if err := b.Store.StoreChat(actual, "Alice", time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Store.db.Exec(`UPDATE messages SET chat_jid=? WHERE chat_jid=?`, actual, phoneCacheChat); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Store.db.Exec(`UPDATE lid_chat_migrations SET phone_jid='551199999999@s.whatsapp.net'`); err != nil {
				t.Fatal(err)
			}
			if mixed {
				if err := b.Store.StoreChat(legacyCacheChat, "Alice", time.Now()); err != nil {
					t.Fatal(err)
				}
				if err := b.Store.StoreMessage(storedMessage{ID: "RETAINED", ChatJID: legacyCacheChat, Timestamp: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			row, err := b.Store.MediaRow("CACHED", actual)
			if err != nil {
				t.Fatal(err)
			}
			if entry, err := b.mediaStorage().Lookup(t.Context(), row); err != nil || entry == nil {
				t.Fatal(entry, err)
			}
			owners := map[string]int{}
			if err := b.eachCachedMedia(t.Context(), func(chat string, _ *cachedMedia) { owners[chat]++ }); err != nil || owners[actual] != 1 || owners[legacyCacheChat] != 0 {
				t.Fatal(owners, err)
			}
			code, result := purgeCall(t, b, `{"chat_jid":"5511999999999@s.whatsapp.net","dry_run":false}`)
			if code != 200 || result.PurgedFiles != 1 || fileExists(file) {
				t.Fatal(code, result)
			}
		})
	}
}

func TestLegacyCacheOwnershipFastPathAndPlan(t *testing.T) {
	b, _, _ := migratedCacheFixture(t)
	// The minimal message fixture omits this production store.go index.
	if _, err := b.Store.db.Exec(`CREATE INDEX idx_messages_chat_timestamp ON messages(chat_jid,timestamp)`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.db.Exec(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<250)
 INSERT INTO messages(id,chat_jid) SELECT 'SIBLING'||x,'222@s.whatsapp.net' FROM n`); err != nil {
		t.Fatal(err)
	}
	legacy, err := b.Store.mediaCacheLegacy(t.Context(), true)
	if err != nil || len(legacy.rows) != 0 {
		t.Fatal("unambiguous directory loaded per-ID ownership", legacy, err)
	}
	rows, err := b.Store.db.Query(`EXPLAIN QUERY PLAN `+mediaCacheOwnershipSQL, `[["111@lid","222@s.whatsapp.net",""]]`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "\n")
	t.Log(joined)
	if strings.Contains(joined, "SCAN m ") || strings.Contains(joined, "SCAN messages") || !strings.Contains(joined, "SEARCH m USING") {
		t.Fatal("ownership lookup scans archive rows", joined)
	}
}

func TestLegacyCacheFinderKeepsUnrelatedChatPinned(t *testing.T) {
	b, _, file := migratedCacheFixture(t)
	legacy, err := b.Store.mediaCacheLegacy(t.Context(), true)
	if err != nil || legacy == nil {
		t.Fatal(legacy, err)
	}
	const group = "120363000000000001@g.us"
	if err := b.StoreRoot.MkdirAll(group, storeDirMode); err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(file)
	if _, err := writeMediaFile(b.StoreRoot, filepath.Join(group, name), func(f *os.File) error { _, err := io.WriteString(f, "group bytes"); return err }); err != nil {
		t.Fatal(err)
	}
	finder := &cachedMediaFinder{root: b.StoreRoot, legacy: legacy}
	defer finder.Close()
	first, err := finder.find(group, []string{name})
	if err != nil || first == nil || finder.dir == nil {
		t.Fatal("unrelated chat lost the pinned-directory fast path", first, err)
	}
	pinned := finder.dir
	first.Close()
	second, err := finder.find(group, []string{name})
	if err != nil || second == nil || second.dir != pinned {
		t.Fatal("unrelated directory was reopened for each row", second, err)
	}
	second.Close()
}

func TestMigratedCacheUnrecordedAndSymlinks(t *testing.T) {
	for _, kind := range []string{"unrecorded", "old_schema", "file_link", "directory_link"} {
		t.Run(kind, func(t *testing.T) {
			b, row, file := migratedCacheFixture(t)
			if kind == "unrecorded" || kind == "old_schema" {
				statement := `DELETE FROM lid_chat_migrations`
				if kind == "old_schema" {
					statement = `DROP TABLE lid_chat_migrations`
				}
				if _, err := b.Store.db.Exec(statement); err != nil {
					t.Fatal(err)
				}
				owners := map[string]int{}
				if err := b.eachCachedMedia(t.Context(), func(chat string, _ *cachedMedia) { owners[chat]++ }); err != nil || owners[phoneCacheChat] != 0 || owners[legacyCacheChat] != 1 {
					t.Fatal("unrecorded directory was aliased", owners, err)
				}
			} else {
				if runtime.GOOS == "windows" {
					t.Skip("symlink fixture requires Unix")
				}
				target := filepath.Join(t.TempDir(), "outside")
				if kind == "directory_link" {
					if err := os.Rename(filepath.Dir(file), target); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, filepath.Dir(file)); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Rename(file, target); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, file); err != nil {
						t.Fatal(err)
					}
				}
			}
			if entry, err := b.mediaStorage().Lookup(t.Context(), row); entry != nil || (kind == "old_schema" && err != nil) {
				t.Fatal("unowned or linked file accepted, or old schema rejected", entry, err)
			}
			_, err := b.mediaStorage().Delete(t.Context(), []mediaRow{row}, false)
			if err != nil {
				t.Fatal(err)
			}
			if !fileExists(file) {
				t.Fatal("unowned or linked file removed")
			}
		})
	}
}
