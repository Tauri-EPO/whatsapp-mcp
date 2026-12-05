package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
)

const phoneDeletionBatch = 256

// Optional context instrumentation observes a drained page before its write.
type phoneDeletionBatchObserverKey struct{}

type phoneRemovalObservation struct {
	kind, id, origin       string
	chat, wireChat, sender types.JID
	own, fullSync          bool
	at, bound              time.Time
}

// A range contains anchors, not every removed ID. The SDK encodes these
// timestamps with Unix(), while the action/event timestamp is decoded to Time.
func phoneRemovalBound(r *waSyncAction.SyncActionMessageRange, at time.Time, replay bool) time.Time {
	if r != nil && r.LastMessageTimestamp != nil && r.GetLastMessageTimestamp() >= 0 {
		return time.Unix(r.GetLastMessageTimestamp(), 0)
	}
	if !replay {
		return at
	}
	return time.Time{}
}

// Resolve only the local session map; include both Brazilian spellings before
// looking up their LIDs. No network recipient lookup or policy filter belongs
// on inbound archive bookkeeping.
func phoneRemovalIdentities(ctx context.Context, client *whatsmeow.Client, starts ...types.JID) []types.JID {
	var out []types.JID
	seen := map[types.JID]bool{}
	add := func(j types.JID) {
		j = j.ToNonAD()
		if j.IsEmpty() || seen[j] {
			return
		}
		seen[j] = true
		out = append(out, j)
	}
	for _, j := range starts {
		add(j)
	}
	for i := 0; i < len(out) && i < 8; i++ {
		j := out[i]
		if j.Server == types.DefaultUserServer {
			if alternate := brMobileAlternate(j.User); alternate != "" {
				add(types.NewJID(alternate, types.DefaultUserServer))
			}
		}
		if j.Server == types.DefaultUserServer || j.Server == types.HiddenUserServer {
			if alt, err := lookupAltJID(ctx, client, j); err == nil {
				add(alt)
			}
		}
	}
	return out
}

func (b *Bridge) markPhoneRemoval(v phoneRemovalObservation, client *whatsmeow.Client) (int64, error) {
	if b.Store == nil || v.at.IsZero() {
		return 0, nil
	}
	ctx := b.ctx
	chats := phoneRemovalIdentities(ctx, client, v.wireChat, v.chat)
	names := make([]string, 0, len(chats))
	for _, chat := range chats {
		names = append(names, chat.String())
	}
	if len(names) == 0 {
		return 0, nil
	}
	if v.kind == "delete_for_me" {
		if v.id == "" {
			return 0, nil
		}
		// Direction must match. In groups a missing stored sender falls back to
		// ID/chat without inventing a namespace for a legacy row.
		predicate := "id=? AND chat_jid IN " + placeholders(len(names)) + " AND is_from_me=? AND phone_deleted_at IS NULL"
		args := []any{dbTime(v.at), v.id}
		args = append(args, stringArgs(names, v.own)...)
		if v.chat.Server == types.GroupServer {
			starts := []types.JID{v.sender}
			if v.own && v.sender.IsEmpty() {
				phone, lid := clientIdentity(client)(ctx)
				starts = append(starts, phone, lid)
			}
			senders := phoneRemovalIdentities(ctx, client, starts...)
			type identity struct {
				User   string `json:"user"`
				Server string `json:"server"`
			}
			ids := make([]identity, 0, len(senders))
			for _, sender := range senders {
				if sender.Server == types.DefaultUserServer || sender.Server == types.HiddenUserServer {
					ids = append(ids, identity{sender.User, sender.Server})
				}
			}
			encoded, err := json.Marshal(ids)
			if err != nil {
				return 0, err
			}
			predicate += ` AND (COALESCE(sender,'')='' OR EXISTS(SELECT 1 FROM json_each(?) peer
    WHERE json_extract(peer.value,'$.user')=messages.sender
    AND (messages.sender_server IS NULL OR messages.sender_server='' OR messages.sender_server=json_extract(peer.value,'$.server'))))`
			args = append(args, string(encoded))
		}
		var marked int64
		err := b.retryBusy(func() error {
			result, err := b.Store.db.ExecContext(ctx, "UPDATE messages SET phone_deleted_at=? WHERE "+predicate, args...) //nolint:gosec // Fixed internal predicates and generated placeholders; all event values are bound.
			if err == nil {
				marked, err = result.RowsAffected()
			}
			return err
		})
		return marked, err
	}
	if v.bound.IsZero() {
		return 0, nil
	}
	// Split the timestamp tie from later timestamps so SQLite can seek the
	// existing (chat_jid,timestamp,rowid) index even for many same-second rows.
	// Update by the primary key, avoiding a full chat scan for every page.
	var marked int64
	for _, chat := range names {
		var cursor string
		var lastRow int64
		for {
			var ids []string
			nextCursor, nextRow := cursor, lastRow
			err := b.retryBusy(func() error {
				nextCursor, nextRow = cursor, lastRow
				rows, err := b.Store.db.QueryContext(ctx, `WITH same_time AS (
 SELECT id,CAST(timestamp AS TEXT) stamp,rowid FROM messages
 WHERE chat_jid=:chat AND timestamp=:cursor AND rowid>:row AND phone_deleted_at IS NULL
 ORDER BY rowid LIMIT 256
), later AS (
 SELECT id,CAST(timestamp AS TEXT) stamp,rowid FROM messages
 WHERE chat_jid=:chat AND timestamp>:cursor AND timestamp<=:bound AND phone_deleted_at IS NULL
 ORDER BY timestamp,rowid LIMIT 256
)
 SELECT * FROM same_time UNION ALL SELECT * FROM later ORDER BY stamp,rowid LIMIT 256`,
					sql.Named("chat", chat), sql.Named("cursor", cursor), sql.Named("row", lastRow), sql.Named("bound", dbTime(v.bound)))
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				ids = nil
				for rows.Next() {
					var id string
					if err := rows.Scan(&id, &nextCursor, &nextRow); err != nil {
						return err
					}
					ids = append(ids, id)
				}
				return rows.Err()
			})
			if err != nil {
				return marked, err
			}
			if len(ids) == 0 {
				break
			}
			cursor, lastRow = nextCursor, nextRow
			if observe, _ := ctx.Value(phoneDeletionBatchObserverKey{}).(func(int)); observe != nil {
				observe(len(ids))
			}
			encoded, err := json.Marshal(ids)
			if err != nil {
				return marked, err
			}
			var count int64
			err = b.retryBusy(func() error {
				result, err := b.Store.db.ExecContext(ctx, `UPDATE messages SET phone_deleted_at=?
     WHERE (id,chat_jid) IN (SELECT value,? FROM json_each(?))
     AND timestamp<=? AND phone_deleted_at IS NULL`, dbTime(v.at), chat, string(encoded), dbTime(v.bound))
				if err == nil {
					count, err = result.RowsAffected()
				}
				return err
			})
			if err != nil {
				return marked, err
			}
			marked += count
			if len(ids) < phoneDeletionBatch {
				break
			}
		}
	}
	return marked, nil
}
