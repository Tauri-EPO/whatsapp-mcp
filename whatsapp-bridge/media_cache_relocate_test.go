package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const relocateLID = "111@lid"
const relocatePhone = "222@s.whatsapp.net"

func relocationFixture(t *testing.T) (*Bridge, *recordingLogger, mediaRow, string) {
	t.Helper()
	t.Setenv(storeDirEnv, t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	log := &recordingLogger{}
	b := testBridge(t, nil, store, log)
	b.Connected = func() bool { return true }
	session, err := sql.Open("sqlite", filepath.Join(storeDir(), "whatsapp.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Exec("CREATE TABLE whatsmeow_lid_map(lid TEXT PRIMARY KEY,pn TEXT); INSERT INTO whatsmeow_lid_map VALUES ('111','222')"); err != nil {
		t.Fatal(err)
	}
	if err = session.Close(); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
	if err = store.StoreChat(relocateLID, "Alice", stamp); err != nil {
		t.Fatal(err)
	}
	if err = store.StoreMessage(storedMessage{ID: "MOVED", ChatJID: relocateLID, MediaType: "image", Timestamp: stamp}); err != nil {
		t.Fatal(err)
	}
	name := mediaFileName("image", stamp, "MOVED", "")
	relocationWrite(t, b, relocateLID, name, "legacy bytes")
	if err = store.MigrateLegacyLIDChatsToPhoneJIDs(whatsmeowDBPath(), testLogger()); err != nil {
		t.Fatal(err)
	}
	row, err := store.MediaRow("MOVED", relocatePhone)
	if err != nil {
		t.Fatal(err)
	}
	// Schema/startup chatter is irrelevant to relocation log assertions.
	log.mu.Lock()
	log.buf.Reset()
	log.mu.Unlock()
	return b, log, row, name
}

func relocationWrite(t *testing.T, b *Bridge, chat, name, data string) {
	t.Helper()
	if err := b.StoreRoot.MkdirAll(chat, storeDirMode); err != nil {
		t.Fatal(err)
	}
	if _, err := writeMediaFile(b.StoreRoot, path.Join(chat, name), func(f *os.File) error { _, err := io.WriteString(f, data); return err }); err != nil {
		t.Fatal(err)
	}
}

func relocationRead(t *testing.T, b *Bridge, rel string) string {
	t.Helper()
	file, err := b.StoreRoot.Open(rel)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRelocateLIDMediaDownloadAndUsage(t *testing.T) {
	b, log, _, name := relocationFixture(t)
	if counts := b.relocateLIDMedia(t.Context()); counts.Moved != 1 || counts.Left != 0 || counts.Failures != 0 {
		t.Fatal(counts)
	}
	if got := relocationRead(t, b, path.Join(relocatePhone, name)); got != "legacy bytes" {
		t.Fatal(got)
	}
	if _, err := b.StoreRoot.Lstat(relocateLID); !os.IsNotExist(err) {
		t.Fatal("empty LID directory survived", err)
	}
	rec := httptest.NewRecorder()
	b.handleDownload()(rec, downloadRequest("", `{"message_id":"MOVED","chat_jid":"222@s.whatsapp.net"}`))
	var response DownloadMediaResponse
	want := storePath(relocatePhone, name)
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != 200 || !response.Success || response.Path != want {
		t.Fatal(rec.Code, rec.Body.String(), err)
	}
	// No SDK client or CDN credentials exist: the unchanged download path must
	// return the cached bytes. Operator usage also remains the main consumer.
	rec = httptest.NewRecorder()
	b.handleOperatorMediaUsage(rec, httptest.NewRequest("GET", "/operator/v1/media/usage", nil))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), relocateLID) || !strings.Contains(rec.Body.String(), relocatePhone) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	usage, err := b.mediaStorage().Usage(t.Context())
	if err != nil || usage.Files != 1 || usage.Bytes != 12 {
		t.Fatal(usage, err)
	}
	info := 0
	for _, line := range strings.Split(log.String(), "\n") {
		if strings.HasPrefix(line, "[INFO]") {
			info++
			if strings.Contains(line, "@") || !strings.Contains(line, "directories=1 moved=1 kept_duplicate=0 left=0") {
				t.Fatal(line)
			}
		}
	}
	if info != 1 {
		t.Fatal(log.String())
	}
	// Fast path: with no LID directory, even an unavailable archive is unused.
	b.Store = nil
	log.mu.Lock()
	log.buf.Reset()
	log.mu.Unlock()
	if counts := b.relocateLIDMedia(t.Context()); counts != (mediaRelocationCounts{}) || log.String() != "" {
		t.Fatal(counts, log.String())
	}
}

func TestRelocateLIDMediaOlderArchiveWithoutLedger(t *testing.T) {
	b, _, _, name := relocationFixture(t)
	if _, err := b.Store.db.Exec("DELETE FROM lid_chat_migrations"); err != nil {
		t.Fatal(err)
	}
	if counts := b.relocateLIDMedia(t.Context()); counts.Moved != 1 || counts.Failures != 0 {
		t.Fatal(counts)
	}
	if got := relocationRead(t, b, path.Join(relocatePhone, name)); got != "legacy bytes" {
		t.Fatal(got)
	}
}

func TestRelocateLIDMediaUsesLedgerAfterSessionReadFailure(t *testing.T) {
	for _, kind := range []string{"symlink", "invalid_database", "missing_map"} {
		t.Run(kind, func(t *testing.T) {
			b, _, _, name := relocationFixture(t)
			if err := b.StoreRoot.Rename("whatsapp.db", "session-original.db"); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				if runtime.GOOS == "windows" {
					t.Skip("symlink fixture requires unprivileged POSIX links")
				}
				if err := b.StoreRoot.Symlink("session-original.db", "whatsapp.db"); err != nil {
					t.Fatal(err)
				}
			case "invalid_database":
				if _, err := writeMediaFile(b.StoreRoot, "whatsapp.db", func(f *os.File) error { _, err := io.WriteString(f, "invalid database"); return err }); err != nil {
					t.Fatal(err)
				}
			case "missing_map":
				db, err := sql.Open("sqlite", whatsmeowDBPath())
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec("CREATE TABLE placeholder(id INTEGER)")
				_ = db.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			counts := b.relocateLIDMedia(t.Context())
			if counts.Moved != 1 || counts.Failures != 1 || relocationRead(t, b, path.Join(relocatePhone, name)) != "legacy bytes" {
				t.Fatal(counts)
			}
		})
	}
}

func TestRelocateLIDMediaLedgerAndGuard(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		t.Run(fmt.Sprint(recorded), func(t *testing.T) {
			b, _, _, name := relocationFixture(t)
			session, err := sql.Open("sqlite", whatsmeowDBPath())
			if err != nil {
				t.Fatal(err)
			}
			if recorded {
				_, err = session.Exec("UPDATE whatsmeow_lid_map SET pn='444'")
			} else {
				_, err = b.Store.db.Exec("UPDATE lid_chat_migrations SET lid_jid='333@lid'")
			}
			_ = session.Close()
			if err != nil {
				t.Fatal(err)
			}
			counts := b.relocateLIDMedia(t.Context())
			if recorded {
				if counts.Moved != 1 || relocationRead(t, b, path.Join(relocatePhone, name)) != "legacy bytes" {
					t.Fatal(counts)
				}
			} else {
				if counts.Moved != 0 || counts.Left != 1 || relocationRead(t, b, path.Join(relocateLID, name)) != "legacy bytes" {
					t.Fatal(counts)
				}
			}
		})
	}
}

func TestRelocateLIDMediaMixedAndRetainedTwin(t *testing.T) {
	b, _, row, name := relocationFixture(t)
	if err := b.Store.StoreChat(relocateLID, "Alice", row.Timestamp); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"RETAINED", "TWIN"} {
		if err := b.Store.StoreMessage(storedMessage{ID: id, ChatJID: relocateLID, MediaType: "image", Timestamp: row.Timestamp}); err != nil {
			t.Fatal(err)
		}
		relocationWrite(t, b, relocateLID, mediaFileName("image", row.Timestamp, id, ""), id)
	}
	if err := b.Store.StoreMessage(storedMessage{ID: "TWIN", ChatJID: relocatePhone, MediaType: "image", Timestamp: row.Timestamp}); err != nil {
		t.Fatal(err)
	}
	session, err := sql.Open("sqlite", whatsmeowDBPath())
	if err != nil {
		t.Fatal(err)
	}
	_, err = session.Exec("UPDATE whatsmeow_lid_map SET pn='444'")
	_ = session.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Store.MigrateLegacyLIDChatsToPhoneJIDs(whatsmeowDBPath(), testLogger()); err != nil {
		t.Fatal(err)
	}
	counts := b.relocateLIDMedia(t.Context())
	if counts.Moved != 1 || counts.Left != 2 || counts.Failures != 0 {
		t.Fatal(counts)
	}
	if relocationRead(t, b, path.Join(relocatePhone, name)) != "legacy bytes" {
		t.Fatal("migrated file not moved")
	}
	for _, id := range []string{"RETAINED", "TWIN"} {
		if relocationRead(t, b, path.Join(relocateLID, mediaFileName("image", row.Timestamp, id, ""))) != id {
			t.Fatal(id)
		}
	}
}

func TestRelocateLIDMediaKeepsDuplicatesAndUnownedFiles(t *testing.T) {
	b, _, row, name := relocationFixture(t)
	relocationWrite(t, b, relocatePhone, name, "phone wins")
	for _, extra := range []string{"orphan.txt", name + ".part", mediaFileName("image", row.Timestamp, profilePictureID, "")} {
		relocationWrite(t, b, relocateLID, extra, "untouched")
	}
	if err := b.Store.StoreMessage(storedMessage{ID: profilePictureID, ChatJID: relocatePhone, MediaType: "image", Timestamp: row.Timestamp}); err != nil {
		t.Fatal(err)
	}
	counts := b.relocateLIDMedia(t.Context())
	if counts.Moved != 0 || counts.KeptDuplicate != 1 || counts.Left != 3 || counts.Failures != 0 {
		t.Fatal(counts)
	}
	if relocationRead(t, b, path.Join(relocatePhone, name)) != "phone wins" || relocationRead(t, b, path.Join(relocateLID, name)) != "legacy bytes" {
		t.Fatal("duplicate was overwritten")
	}
}

func TestRelocateLIDMediaOnlyRegularDestinationsAreDuplicates(t *testing.T) {
	for _, kind := range []string{"regular", "dangling_symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			b, _, _, name := relocationFixture(t)
			if err := b.StoreRoot.Mkdir(relocatePhone, storeDirMode); err != nil {
				t.Fatal(err)
			}
			dest := path.Join(relocatePhone, name)
			switch kind {
			case "regular":
				relocationWrite(t, b, relocatePhone, name, "existing")
			case "dangling_symlink":
				if runtime.GOOS == "windows" {
					t.Skip("symlink fixture requires unprivileged POSIX links")
				}
				if err := b.StoreRoot.Symlink("missing", dest); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := b.StoreRoot.Mkdir(dest, storeDirMode); err != nil {
					t.Fatal(err)
				}
			}
			counts := b.relocateLIDMedia(t.Context())
			duplicates, failures := 0, 1
			if kind == "regular" {
				duplicates, failures = 1, 0
				if relocationRead(t, b, dest) != "existing" {
					t.Fatal("existing destination changed")
				}
			}
			if counts.Moved != 0 || counts.KeptDuplicate != duplicates || counts.Failures != failures || relocationRead(t, b, path.Join(relocateLID, name)) != "legacy bytes" {
				t.Fatal(counts)
			}
		})
	}
}

func TestRelocateLIDMediaNinthDigitAndExactNames(t *testing.T) {
	b, _, row, _ := relocationFixture(t)
	const actual = "5511999999999@s.whatsapp.net"
	if err := b.Store.StoreChat(actual, "Alice", row.Timestamp); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.db.Exec("UPDATE messages SET chat_jid=? WHERE chat_jid=?", actual, relocatePhone); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Store.db.Exec("UPDATE lid_chat_migrations SET phone_jid='551199999999@s.whatsapp.net'"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ID_WITH_UNDERSCORE", "ID.WITH.DOT"} {
		if err := b.Store.StoreMessage(storedMessage{ID: id, ChatJID: actual, MediaType: "document", Timestamp: row.Timestamp, Filename: "report.final.pdf"}); err != nil {
			t.Fatal(err)
		}
		for _, name := range mediaFileNames("document", row.Timestamp, id, "report.final.pdf") {
			relocationWrite(t, b, relocateLID, name, "document")
		}
	}
	counts := b.relocateLIDMedia(t.Context())
	if counts.Moved != 5 || counts.Left != 0 || counts.Failures != 0 {
		t.Fatal(counts)
	}
}

func TestRelocateLIDMediaRejectsLinksAndNonregular(t *testing.T) {
	for _, kind := range []string{"directory_link", "directory_file", "file_link", "file_directory", "destination_link"} {
		t.Run(kind, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("symlink fixture requires unprivileged POSIX links")
			}
			b, log, _, name := relocationFixture(t)
			switch kind {
			case "directory_link":
				if err := b.StoreRoot.Rename(relocateLID, "outside"); err != nil {
					t.Fatal(err)
				}
				if err := b.StoreRoot.Symlink("outside", relocateLID); err != nil {
					t.Fatal(err)
				}
			case "directory_file":
				if err := b.StoreRoot.Remove(path.Join(relocateLID, name)); err != nil {
					t.Fatal(err)
				}
				if err := b.StoreRoot.Remove(relocateLID); err != nil {
					t.Fatal(err)
				}
				if _, err := writeMediaFile(b.StoreRoot, relocateLID, func(f *os.File) error { _, err := io.WriteString(f, "not a directory"); return err }); err != nil {
					t.Fatal(err)
				}
			case "file_link":
				if err := b.StoreRoot.Rename(path.Join(relocateLID, name), "outside"); err != nil {
					t.Fatal(err)
				}
				if err := b.StoreRoot.Symlink("../outside", path.Join(relocateLID, name)); err != nil {
					t.Fatal(err)
				}
			case "file_directory":
				if err := b.StoreRoot.Remove(path.Join(relocateLID, name)); err != nil {
					t.Fatal(err)
				}
				if err := b.StoreRoot.Mkdir(path.Join(relocateLID, name), storeDirMode); err != nil {
					t.Fatal(err)
				}
			case "destination_link":
				if err := b.StoreRoot.Mkdir("outside", storeDirMode); err != nil {
					t.Fatal(err)
				}
				if err := b.StoreRoot.Symlink("outside", relocatePhone); err != nil {
					t.Fatal(err)
				}
			}
			counts := b.relocateLIDMedia(t.Context())
			if counts.Moved != 0 || counts.Failures != 1 || !strings.Contains(log.String(), "[WARN]") {
				t.Fatal(counts, log.String())
			}
		})
	}
}

func TestRelocateLIDMediaResumesAfterCancellationOrFailure(t *testing.T) {
	for _, cancelRun := range []bool{true, false} {
		t.Run(fmt.Sprint(cancelRun), func(t *testing.T) {
			b, _, row, _ := relocationFixture(t)
			for _, id := range []string{"SECOND", "THIRD"} {
				if err := b.Store.StoreMessage(storedMessage{ID: id, ChatJID: relocatePhone, MediaType: "image", Timestamp: row.Timestamp}); err != nil {
					t.Fatal(err)
				}
				relocationWrite(t, b, relocateLID, mediaFileName("image", row.Timestamp, id, ""), id)
			}
			b.Store.db.SetMaxOpenConns(1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			attempts := 0
			counts := b.relocateLIDMediaUsing(ctx, func(from, to string) error {
				if inUse := b.Store.db.Stats().InUse; inUse != 0 {
					t.Fatal("cursor held during rename", inUse)
				}
				attempts++
				if !cancelRun && attempts == 1 {
					return errors.New("fixture rename failure")
				}
				err := b.StoreRoot.Rename(from, to)
				if cancelRun && attempts == 1 {
					cancel()
				}
				return err
			}, nil)
			want := 2
			if cancelRun {
				want = 1
			}
			if counts.Moved != want || counts.Failures != 1 {
				t.Fatal(counts)
			}
			if next := b.relocateLIDMedia(t.Context()); next.Moved != 3-want || next.Failures != 0 {
				t.Fatal(next)
			}
			if _, err := b.StoreRoot.Lstat(relocateLID); !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}

func TestRelocateLIDMediaFinishesListingBeforeRenames(t *testing.T) {
	b, _, row, _ := relocationFixture(t)
	for i := range 259 {
		id := fmt.Sprintf("PAGE_%03d", i)
		if err := b.Store.StoreMessage(storedMessage{ID: id, ChatJID: relocatePhone, MediaType: "image", Timestamp: row.Timestamp}); err != nil {
			t.Fatal(err)
		}
		relocationWrite(t, b, relocateLID, mediaFileName("image", row.Timestamp, id, ""), id)
	}
	renamed, listingClosed := 0, false
	list := func(ctx context.Context, root *os.Root, visit func(fs.DirEntry) error) error {
		if filepath.Base(root.Name()) != relocateLID {
			return eachMediaDirEntry(ctx, root, visit)
		}
		var entries []fs.DirEntry
		if err := eachMediaDirEntry(ctx, root, func(entry fs.DirEntry) error { entries = append(entries, entry); return nil }); err != nil {
			return err
		}
		defer func() { listingClosed = true }()
		for i, entry := range entries {
			// Simulate a filesystem that drops the next page after removals.
			if i == 256 && renamed > 0 {
				return nil
			}
			if err := visit(entry); err != nil {
				return err
			}
		}
		return nil
	}
	counts := b.relocateLIDMediaUsing(t.Context(), func(from, to string) error {
		if !listingClosed {
			t.Fatal("rename ran while the directory listing was still open")
		}
		renamed++
		return b.StoreRoot.Rename(from, to)
	}, list)
	if counts.Moved != 260 || renamed != 260 || counts.Failures != 0 {
		t.Fatal(counts, renamed)
	}
	if _, err := b.StoreRoot.Lstat(relocateLID); !os.IsNotExist(err) {
		t.Fatal("owned files were skipped", err)
	}
}

func TestRelocateLIDMediaWarnsOnceWithFailureTotal(t *testing.T) {
	b, log, row, _ := relocationFixture(t)
	for _, id := range []string{"SECOND", "THIRD"} {
		if err := b.Store.StoreMessage(storedMessage{ID: id, ChatJID: relocatePhone, MediaType: "image", Timestamp: row.Timestamp}); err != nil {
			t.Fatal(err)
		}
		relocationWrite(t, b, relocateLID, mediaFileName("image", row.Timestamp, id, ""), id)
	}
	counts := b.relocateLIDMediaUsing(t.Context(), func(string, string) error { return errors.New("fixture failure") }, nil)
	output := log.String()
	if counts.Failures != 3 || counts.Moved != 0 || strings.Count(output, "[WARN]") != 1 ||
		!strings.Contains(output, "[WARN] LID media relocation: failures=3, those files stay where they are") ||
		strings.Contains(output, "retry at next startup") || strings.Count(output, "[DEBUG] LID media relocation: moving") != 3 {
		t.Fatal(counts, output)
	}
}

type relocationRemoteStorage struct{ mediaStorage }

func (relocationRemoteStorage) Backend() string { return "s3" }

func TestRelocateLIDMediaNoCandidatesOrS3DoesNoSQL(t *testing.T) {
	b, log, _, name := relocationFixture(t)
	if err := b.StoreRoot.Remove(path.Join(relocateLID, name)); err != nil {
		t.Fatal(err)
	}
	if err := b.StoreRoot.Remove(relocateLID); err != nil {
		t.Fatal(err)
	}
	for i := range 600 {
		if err := b.StoreRoot.Mkdir(fmt.Sprintf("chat-%d", i), storeDirMode); err != nil {
			t.Fatal(err)
		}
	}
	b.Store = nil
	if counts := b.relocateLIDMedia(t.Context()); counts != (mediaRelocationCounts{}) || log.String() != "" {
		t.Fatal(counts, log.String())
	}
	if _, err := writeMediaFile(b.StoreRoot, relocateLID, func(f *os.File) error { _, err := io.WriteString(f, "not a directory"); return err }); err != nil {
		t.Fatal(err)
	}
	if counts := b.relocateLIDMedia(t.Context()); counts.Directories != 1 || counts.Failures != 1 || counts.Moved != 0 {
		t.Fatal("an unsafe entry should not need SQL", counts)
	}
	b.MediaStorage = relocationRemoteStorage{}
	b.StoreRoot = nil
	if counts := b.relocateLIDMedia(t.Context()); counts != (mediaRelocationCounts{}) {
		t.Fatal(counts)
	}
}
