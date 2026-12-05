package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
)

// The migration ledger records archive ownership, independently of today's
// live LID map. A snapshot is drained before filesystem callbacks or writes.
type mediaCacheLegacy struct {
	phones map[string]string
	dirs   map[string][]string
	rows   map[string]map[string]bool
	wide   bool
}

func (s *MessageStore) mediaCacheLegacy(ctx context.Context, wide bool) (*mediaCacheLegacy, error) {
	if s == nil {
		return nil, nil
	}
	return readMediaCacheLegacy(ctx, s.db, wide)
}

func readMediaCacheLegacy(ctx context.Context, reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, wide bool) (*mediaCacheLegacy, error) {
	rows, err := reader.QueryContext(ctx, `SELECT lid_jid,phone_jid FROM lid_chat_migrations ORDER BY lid_jid`)
	if err != nil {
		// Offline read-only exports/migrations may open a pre-ledger archive.
		if strings.Contains(err.Error(), "no such table: lid_chat_migrations") {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	legacy := &mediaCacheLegacy{phones: map[string]string{}, dirs: map[string][]string{}, rows: map[string]map[string]bool{}, wide: wide}
	var pairs [][3]string
	for rows.Next() {
		var lid, phone string
		if err := rows.Scan(&lid, &phone); err != nil {
			return nil, err
		}
		lid, phone = chatMediaRel(lid), chatMediaRel(phone)
		if checkMediaPathComponents(lid, "probe") != nil || checkMediaPathComponents(phone, "probe") != nil {
			continue
		}
		alternate := cachePhoneAlternate(phone)
		legacy.phones[lid] = phone
		legacy.dirs[phone] = append(legacy.dirs[phone], lid)
		if alternate != "" {
			legacy.dirs[alternate] = append(legacy.dirs[alternate], lid)
		}
		pairs = append(pairs, [3]string{lid, phone, alternate})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(legacy.phones) == 0 {
		return nil, nil
	}
	_ = rows.Close()
	if wide {
		encoded, err := json.Marshal(pairs)
		if err != nil {
			return nil, err
		}
		ownership, err := reader.QueryContext(ctx, mediaCacheOwnershipSQL, string(encoded))
		if err != nil {
			return nil, err
		}
		defer func() { _ = ownership.Close() }()
		for ownership.Next() {
			var lid, phone string
			var id, chat sql.NullString
			if err := ownership.Scan(&lid, &phone, &id, &chat); err != nil {
				return nil, err
			}
			legacy.phones[lid] = phone
			if id.Valid && chat.Valid {
				if legacy.rows[lid] == nil {
					legacy.rows[lid] = map[string]bool{}
				}
				legacy.rows[lid][chat.String+"/"+id.String] = true
				if chat.String == lid {
					legacy.rows[lid][lid+"/"] = true
				}
			}
		}
		if err := ownership.Err(); err != nil {
			return nil, err
		}
	}
	return legacy, nil
}

func cachePhoneAlternate(phone string) string {
	user, ok := strings.CutSuffix(phone, "@s.whatsapp.net")
	if ok {
		if alternate := brMobileAlternate(user); alternate != "" {
			return alternate + "@s.whatsapp.net"
		}
	}
	return ""
}

// Bind the small ledger candidate set, including ninth-digit alternates. The
// indexed EXISTS fast path avoids loading IDs for an unambiguous directory.
const mediaCacheOwnershipSQL = `WITH pairs AS (
 SELECT CAST(json_extract(value,'$[0]') AS TEXT) AS lid,CAST(json_extract(value,'$[1]') AS TEXT) AS phone,CAST(NULLIF(json_extract(value,'$[2]'),'') AS TEXT) AS alternate FROM json_each(?)
 ) SELECT p.lid,CASE WHEN EXISTS(SELECT 1 FROM messages WHERE chat_jid=p.phone) THEN p.phone
 WHEN EXISTS(SELECT 1 FROM messages WHERE chat_jid=p.alternate) THEN p.alternate ELSE p.phone END,m.id,m.chat_jid
 FROM pairs p LEFT JOIN messages m ON m.chat_jid IN (
 SELECT value FROM json_each(json_array(p.lid,p.phone,p.alternate))
 WHERE EXISTS(SELECT 1 FROM messages WHERE chat_jid=p.lid)
 OR (EXISTS(SELECT 1 FROM messages WHERE chat_jid=p.phone) AND EXISTS(SELECT 1 FROM messages WHERE chat_jid=p.alternate)))`

func cachedMediaMessageID(name string) string {
	parts := strings.SplitN(name, "_", 4)
	if len(parts) != 4 {
		return ""
	}
	id, _, _ := strings.Cut(parts[3], ".")
	return id
}

func (l *mediaCacheLegacy) owner(chat, name string) string {
	if l == nil || l.phones[chat] == "" {
		return chat
	}
	phone := l.phones[chat]
	ids := l.rows[chat]
	if ids == nil {
		return phone
	}
	id := cachedMediaMessageID(name)
	if !ids[chat+"/"+id] {
		if ids[phone+"/"+id] {
			return phone
		}
		if alternate := cachePhoneAlternate(phone); alternate != "" && ids[alternate+"/"+id] {
			return alternate
		}
		if !ids[chat+"/"] {
			return phone
		}
	}
	return chat
}

func (l *mediaCacheLegacy) find(root *os.Root, chat string, names []string) (*cachedMedia, error) {
	dirs := []string{chat}
	if l != nil {
		dirs = append(dirs, l.dirs[chat]...)
	}
	var first *cachedMedia
	var refused error
	for _, dir := range dirs {
		allowed := names
		if l != nil && l.wide {
			allowed = nil
			for _, name := range names {
				if l.owner(dir, name) == chat {
					allowed = append(allowed, name)
				}
			}
		}
		if len(allowed) == 0 {
			continue
		}
		file, err := findCachedMedia(root, dir, allowed)
		if err != nil {
			refused = err
		}
		if file == nil {
			continue
		}
		if first == nil {
			first = file
		} else {
			first.copies = append(first.copies, file)
		}
	}
	if first != nil {
		return first, nil
	}
	return nil, refused
}

// Per-chat attribution walks physical directories once, borrowing the walk's
// pinned file handle. Other directories are opened only to check duplicates,
// once per operation. Instance totals use the physical walk directly.
func (l *mediaCacheLegacy) each(ctx context.Context, root *os.Root, fn func(string, *cachedMedia)) error {
	return l.eachWithOpener(ctx, root, openChatMediaDir, fn)
}

func (l *mediaCacheLegacy) eachWithOpener(ctx context.Context, root *os.Root, openDir func(*os.Root, string) (*os.Root, error), fn func(string, *cachedMedia)) error {
	probes := map[string]*os.Root{}
	defer func() {
		for _, dir := range probes {
			if dir != nil {
				_ = dir.Close()
			}
		}
	}()
	return eachCachedMediaWithOpener(ctx, root, openDir, func(chat string, file *cachedMedia) {
		owner := l.owner(chat, file.name)
		if owner == chat {
			fn(owner, file)
			return
		}
		for _, earlier := range append([]string{owner}, l.dirs[owner]...) {
			if earlier == chat {
				break
			}
			if l.owner(earlier, file.name) != owner {
				continue
			}
			dir, tried := probes[earlier]
			if !tried {
				dir, _ = openDir(root, earlier)
				probes[earlier] = dir
			}
			if dir != nil {
				if _, err := statCachedMedia(dir, file.name); err == nil {
					return
				}
			}
		}
		fn(owner, file)
	})
}

func (b *Bridge) eachCachedMedia(ctx context.Context, fn func(string, *cachedMedia)) error {
	legacy, err := b.Store.mediaCacheLegacy(ctx, true)
	if err != nil {
		return err
	}
	return legacy.each(ctx, b.StoreRoot, fn)
}
