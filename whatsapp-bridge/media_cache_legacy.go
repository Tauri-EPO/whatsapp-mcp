package main

import (
	"context"
	"database/sql"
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
	query := `SELECT l.lid_jid,l.phone_jid,NULL,NULL FROM lid_chat_migrations l ORDER BY l.lid_jid`
	if wide {
		// No retained LID rows means the whole legacy directory belongs to the
		// phone chat. Only mixed directories need message-ID ownership sets.
		query = `SELECT l.lid_jid,l.phone_jid,m.id,m.chat_jid FROM lid_chat_migrations l
 LEFT JOIN messages m ON m.chat_jid IN (l.lid_jid,l.phone_jid)
 AND EXISTS(SELECT 1 FROM messages retained WHERE retained.chat_jid=l.lid_jid)
 ORDER BY l.lid_jid`
	}
	rows, err := reader.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	legacy := &mediaCacheLegacy{phones: map[string]string{}, dirs: map[string][]string{}, rows: map[string]map[string]bool{}, wide: wide}
	for rows.Next() {
		var lid, phone string
		var id, chat sql.NullString
		if err := rows.Scan(&lid, &phone, &id, &chat); err != nil {
			return nil, err
		}
		lid, phone = chatMediaRel(lid), chatMediaRel(phone)
		if checkMediaPathComponents(lid, "probe") != nil || checkMediaPathComponents(phone, "probe") != nil {
			continue
		}
		if _, exists := legacy.phones[lid]; !exists {
			legacy.phones[lid] = phone
			legacy.dirs[phone] = append(legacy.dirs[phone], lid)
		}
		if id.Valid && chat.Valid {
			if legacy.rows[lid] == nil {
				legacy.rows[lid] = map[string]bool{}
			}
			legacy.rows[lid][chatMediaRel(chat.String)+"/"+id.String] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(legacy.phones) == 0 {
		return nil, nil
	}
	return legacy, nil
}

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
	if !ids[chat+"/"+id] && ids[phone+"/"+id] {
		return phone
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

// Walk physical directories once; attribute mixed files by their archived row,
// and expose one preferred copy (phone first) to accounting and eviction.
func (l *mediaCacheLegacy) each(ctx context.Context, root *os.Root, fn func(string, *cachedMedia)) error {
	return eachCachedMediaContext(ctx, root, func(chat string, file *cachedMedia) {
		owner := l.owner(chat, file.name)
		if l == nil || (owner == chat && len(l.dirs[chat]) == 0) {
			fn(owner, file)
			return
		}
		found, _ := l.find(root, owner, []string{file.name})
		if found == nil {
			return
		}
		defer found.Close()
		if found.chat == chat {
			fn(owner, found)
		}
	})
}

func (b *Bridge) eachCachedMedia(ctx context.Context, fn func(string, *cachedMedia)) error {
	legacy, err := b.Store.mediaCacheLegacy(ctx, true)
	if err != nil {
		return err
	}
	return legacy.each(ctx, b.StoreRoot, fn)
}
