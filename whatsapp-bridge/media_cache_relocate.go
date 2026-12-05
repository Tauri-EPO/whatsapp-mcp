package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
)

type mediaRelocationCounts struct {
	Directories, Moved, KeptDuplicate, Left, Failures int
}

// Run before client events or REST can write the local cache. Each rename is
// independent: cancellation or a failed file leaves the next startup to resume.
func (b *Bridge) relocateLIDMedia(ctx context.Context) mediaRelocationCounts {
	return b.relocateLIDMediaUsing(ctx, nil, nil)
}

func (b *Bridge) relocateLIDMediaUsing(ctx context.Context, rename func(string, string) error, list func(context.Context, *os.Root, func(fs.DirEntry) error) error) (counts mediaRelocationCounts) {
	if b.mediaStorage().Backend() != "local" {
		return
	}
	fail := func() {
		counts.Failures++
		b.Log.Warnf("LID media relocation incomplete: failures=%d; retry at next startup", counts.Failures)
	}
	defer func() {
		if counts.Directories > 0 {
			b.Log.Infof("LID media relocation: directories=%d moved=%d kept_duplicate=%d left=%d", counts.Directories, counts.Moved, counts.KeptDuplicate, counts.Left)
		}
	}()
	if list == nil {
		list = eachMediaDirEntry
	}
	// os.Root cannot glob just LID directories: read root entries in bounded
	// pages, once. No candidates means no database reads and no completion log.
	var candidates []string
	if err := list(ctx, b.StoreRoot, func(entry fs.DirEntry) error {
		if strings.HasSuffix(entry.Name(), "@lid") {
			counts.Directories++
			if checkMediaPathComponents(entry.Name(), "probe") != nil || !entry.IsDir() {
				fail()
				return nil
			}
			candidates = append(candidates, entry.Name())
		}
		return nil
	}); err != nil {
		fail()
		return
	}
	if counts.Directories == 0 {
		return
	}
	if len(candidates) == 0 {
		return
	}
	ledger, current, err := b.mediaRelocationMappings(ctx)
	if err != nil {
		fail()
		return
	}
	// This is the migration's reverse guard: an unrecorded LID cannot claim a
	// phone already accepted for another LID. An own ledger pair takes precedence.
	recorded := map[string]bool{}
	for _, phone := range ledger {
		recorded[phone] = true
		if alt := relocationPhoneAlternate(phone); alt != "" {
			recorded[alt] = true
		}
	}
	if rename == nil {
		rename = b.StoreRoot.Rename
	}
	for _, lid := range candidates {
		if ctx.Err() != nil {
			fail()
			break
		}
		b.Log.Debugf("LID media relocation directory: %s", lid)
		if checkMediaPathComponents(lid, "probe") != nil {
			fail()
			continue
		}
		source, err := openChatMediaDir(b.StoreRoot, lid)
		if err != nil {
			fail()
			continue
		}
		phone := ledger[lid]
		if phone == "" {
			phone = current[lid]
			if recorded[phone] {
				phone = ""
			}
		}
		expected, err := b.mediaRelocationNames(ctx, lid, phone)
		if err != nil {
			_ = source.Close()
			fail()
			continue
		}
		// Close the listing before renames: removing entries while paging a
		// directory can reshuffle it and skip later names on some filesystems.
		var names []string
		err = list(ctx, source, func(entry fs.DirEntry) error {
			if expected[entry.Name()] == "" {
				counts.Left++
			} else {
				names = append(names, entry.Name())
			}
			return nil
		})
		if err != nil {
			_ = source.Close()
			fail()
			continue
		}
		for _, name := range names {
			if ctx.Err() != nil {
				fail()
				break
			}
			dest := expected[name]
			if _, err := statCachedMedia(source, name); err != nil {
				counts.Left++
				fail()
				continue
			}
			if err := b.StoreRoot.Mkdir(dest, storeDirMode); err != nil && !errors.Is(err, fs.ErrExist) {
				fail()
				continue
			}
			target, err := openChatMediaDir(b.StoreRoot, dest)
			if err != nil {
				fail()
				continue
			}
			_, err = target.Lstat(name)
			_ = target.Close()
			if err == nil {
				counts.KeptDuplicate++
				continue
			}
			if !errors.Is(err, fs.ErrNotExist) {
				fail()
				continue
			}
			// The instance lock and startup ordering exclude other bridge cache
			// writers between the absence check and rename. Both parents were checked
			// through the root; no existing destination is replaced.
			if err := rename(path.Join(lid, name), path.Join(dest, name)); err != nil {
				fail()
				continue
			}
			counts.Moved++
		}
		_ = source.Close()
		// Nonempty directories (unowned files, duplicates, or interrupted work)
		// intentionally survive; a plain Remove never descends into them.
		_ = b.StoreRoot.Remove(lid)
		if ctx.Err() != nil {
			break
		}
	}
	return
}

func relocationPhoneAlternate(jid string) string {
	user, ok := strings.CutSuffix(jid, "@s.whatsapp.net")
	if ok {
		if alternate := brMobileAlternate(user); alternate != "" {
			return alternate + "@s.whatsapp.net"
		}
	}
	return ""
}

// Both lists are read once and drained before directory callbacks. The session
// handle is read-only and anchored to StoreRoot, with a single pooled reader.
func (b *Bridge) mediaRelocationMappings(ctx context.Context) (map[string]string, map[string]string, error) {
	read := func(db *sql.DB, query string) (map[string]string, error) {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		result := map[string]string{}
		for rows.Next() {
			var key, value string
			if err := rows.Scan(&key, &value); err != nil {
				return nil, err
			}
			result[key] = value
		}
		return result, rows.Err()
	}
	ledger, err := read(b.Store.db, "SELECT lid_jid,phone_jid FROM lid_chat_migrations")
	if err != nil {
		return nil, nil, err
	}
	session, err := openArchiveDB(b.StoreRoot, "whatsapp.db", true)
	if err != nil {
		return nil, nil, err
	}
	if session == nil {
		return ledger, map[string]string{}, nil
	}
	defer func() { _ = session.Close() }()
	current, err := read(session.DB, "SELECT lid||'@lid',pn||'@s.whatsapp.net' FROM whatsmeow_lid_map WHERE lid!='' AND pn!=''")
	if err != nil && strings.Contains(err.Error(), "no such table: whatsmeow_lid_map") {
		return ledger, map[string]string{}, nil
	}
	return ledger, current, err
}

// Build exact names from archived media snapshots, never infer an ID by parsing
// a directory entry. A retained LID twin takes precedence over either spelling.
func (b *Bridge) mediaRelocationNames(ctx context.Context, lid, phone string) (map[string]string, error) {
	expected := map[string]string{}
	user, ok := strings.CutSuffix(phone, "@s.whatsapp.net")
	if !ok || user == "" || checkMediaPathComponents(phone, "probe") != nil {
		return expected, nil
	}
	alternate := relocationPhoneAlternate(phone)
	if alternate == "" {
		alternate = phone
	}
	rows, err := b.Store.db.QueryContext(ctx, `SELECT p.id,p.chat_jid,p.media_type,p.timestamp,COALESCE(p.filename,'')
 FROM messages p WHERE p.chat_jid IN (?,?) AND p.media_type IN ('image','video','audio','document','sticker')
 AND p.timestamp IS NOT NULL AND p.id!=?
 AND NOT EXISTS(SELECT 1 FROM messages l WHERE l.chat_jid=? AND l.id=p.id)
 ORDER BY CASE WHEN p.chat_jid=? THEN 0 ELSE 1 END,p.id`, phone, alternate, profilePictureID, lid, phone)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row mediaRow
		if err := rows.Scan(&row.ID, &row.ChatJID, &row.MediaType, &row.Timestamp, &row.Filename); err != nil {
			return nil, err
		}
		for _, name := range mediaFileNames(row.MediaType, row.Timestamp, row.ID, row.Filename) {
			if checkMediaPathComponents(row.ChatJID, name) == nil && !strings.HasSuffix(name, ".part") && expected[name] == "" {
				expected[name] = row.ChatJID
			}
		}
	}
	return expected, rows.Err()
}
