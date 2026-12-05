package main

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Read before extraction as media cache names also contain the send time.
func markerTimestamp(q interface{ QueryRow(string, ...any) *sql.Row }, chat, id string, incoming time.Time, aliases ...string) (time.Time, error) {
	for _, alias := range aliases {
		if alias != "" && alias != chat {
			var err error
			incoming, err = markerTimestamp(q, alias, id, incoming)
			if err != nil {
				return incoming, err
			}
		}
	}
	var raw any
	err := q.QueryRow(`SELECT timestamp FROM messages WHERE chat_jid=? AND id=? AND media_type='undecryptable'`, chat, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return incoming, nil
	}
	if err != nil {
		return incoming, err
	}
	if original := anchorTime(raw); !original.IsZero() && original.Before(incoming) {
		incoming = original
	}
	return incoming, nil
}

// Pending work and successful-send memory have separate bounded maps.
// Expiry permits recovery after a long outage without retaining sent IDs forever.
type undecryptableRequests struct {
	mu       sync.Mutex
	stopped  bool
	wait     sync.WaitGroup
	seen     map[string]time.Time
	jobs     map[string]undecryptableRequest
	wake     chan struct{}
	running  bool
	restore  bool
	tokens   float64
	refilled time.Time
}

type undecryptableRequest struct {
	info           types.MessageInfo
	chat           string
	ready, expires time.Time
	queued         time.Time
	limited        bool
}

const (
	undecryptableRequestCapacity = 256
	undecryptableRequestBurst    = 5
	undecryptableRequestsPerHour = 20
)

func undecryptableConversation(chat types.JID) bool {
	return chat.User != "" && (chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer || chat.Server == types.GroupServer)
}

func (b *Bridge) handleUndecryptable(v *events.UndecryptableMessage) {
	b.origTimes.remember(v.Info.ID, v.Info.Timestamp)
	client := b.currentClient()
	chat := resolveLIDChat(client, v.Info.Chat, v.Info.SenderAlt, v.Info.RecipientAlt, v.Info.IsFromMe)
	sender := resolveUserJID(client, v.Info.Sender, senderAltForMessage(client, v.Info))
	reason := 2
	if v.IsUnavailable {
		reason = 0
		if v.UnavailableType == "view_once" {
			reason = 1
		}
	} else if v.DecryptFailMode == events.DecryptFailHide {
		reason = 3
	}
	b.metrics.undecryptable[reason].Add(1)
	senderUser, senderServer := splitSenderJID(storedSender(sender))
	logSender := senderUser
	if namespace, ok := senderServer.(string); ok {
		logSender += "@" + namespace
	}
	b.Log.Warnf("Undecryptable delivery chat=%s id=%s sender=%s unavailable=%t unavailable_type=%s decrypt_fail_mode=%s", chat, v.Info.ID, logSender, v.IsUnavailable, v.UnavailableType, v.DecryptFailMode)
	if v.Info.Category == "peer" || v.DecryptFailMode == events.DecryptFailHide || !undecryptableConversation(chat) || v.Info.ID == "" || b.Store == nil {
		return
	}
	if !b.storeLive("undecryptable marker", v.Info.ID, chat.String(), func() error {
		tx, err := b.Store.db.BeginTx(context.WithoutCancel(b.ctx), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err = tx.Exec(`INSERT INTO chats(jid,name,undecryptable_only) VALUES (? ,'',1) ON CONFLICT(jid) DO NOTHING`, chat.String()); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me,media_type,undecryptable_rerequest) VALUES (?,?,?,?,'',?,?,'undecryptable',?) ON CONFLICT(id,chat_jid) DO NOTHING`, v.Info.ID, chat.String(), senderUser, senderServer, dbTime(v.Info.Timestamp), v.Info.IsFromMe, v.UnavailableType != "view_once"); err != nil {
			return err
		}
		return tx.Commit()
	}) {
		return
	}
	if v.UnavailableType != "view_once" {
		b.queueUndecryptableRequest(v.Info, chat.String())
	}
}

func (b *Bridge) isUndecryptable(chat, id string) bool {
	found, err := b.readUndecryptable(chat, id)
	return err == nil && found
}

func (b *Bridge) readUndecryptable(chat, id string) (bool, error) {
	return b.readUndecryptableContext(b.ctx, chat, id)
}

func (b *Bridge) readUndecryptableContext(ctx context.Context, chat, id string) (bool, error) {
	var found bool
	err := b.Store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE chat_jid = ? AND id = ? AND media_type = 'undecryptable')`, chat, id).Scan(&found)
	return found, err
}

func (b *Bridge) queueUndecryptableRequest(info types.MessageInfo, chat string) {
	canonical, err := types.ParseJID(chat)
	if err != nil || !undecryptableConversation(canonical) || !b.webhookIdentityAllowed(b.Policy.effective(b.ctx), canonical, info.Chat) {
		return
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || b.ctx == nil || b.ctx.Err() != nil {
		return
	}
	now := time.Now()
	for key, expiry := range r.seen {
		if !expiry.After(now) {
			delete(r.seen, key)
		}
	}
	key := chat + "\x00" + info.ID
	if _, exists := r.seen[key]; exists {
		return
	}
	if _, exists := r.jobs[key]; exists {
		return
	}
	if len(r.jobs) >= undecryptableRequestCapacity {
		for k, job := range r.jobs {
			marker, err := b.readUndecryptable(job.chat, job.info.ID)
			if !job.expires.After(now) || (err == nil && !marker) {
				if !job.expires.After(now) {
					b.metrics.undecryptableRequests[4].Add(1)
				}
				delete(r.jobs, k)
			}
		}
	}
	if len(r.jobs) >= undecryptableRequestCapacity {
		b.metrics.undecryptableRequests[3].Add(1)
		return
	}
	if r.seen == nil {
		r.seen = make(map[string]time.Time)
	}
	delay := b.UndecryptableDelay
	if delay == 0 {
		delay = 30 * time.Second
	}
	b.startUndecryptableWorkerLocked()
	r.jobs[key] = undecryptableRequest{info: info, chat: chat, ready: now.Add(delay), expires: now.Add(4 * time.Hour), queued: now}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// A single lifecycle-owned worker retains offline/throttled jobs for four hours.
// At most one timer and one phone request exist, independent of queue length.
func (b *Bridge) undecryptableRequestLoop() {
	r := &b.undecryptableRequests
	defer r.wait.Done()
	for {
		if b.ctx.Err() != nil {
			return
		}
		r.mu.Lock()
		restore := r.restore && b.undecryptableReady()
		if restore {
			r.restore = false
		}
		r.mu.Unlock()
		if restore {
			b.loadUndecryptableMarkers()
		}
		now := time.Now()
		delay := 30 * time.Second
		r.mu.Lock()
		var key string
		var job undecryptableRequest
		for k, candidate := range r.jobs {
			if !candidate.expires.After(now) {
				b.metrics.undecryptableRequests[4].Add(1)
				delete(r.jobs, k)
				continue
			}
			if !candidate.ready.After(now) {
				if key == "" || candidate.queued.Before(job.queued) || (candidate.queued.Equal(job.queued) && k < key) {
					key, job = k, candidate
				}
			}
			delay = min(delay, candidate.ready.Sub(now))
		}
		r.mu.Unlock()
		if key != "" {
			finished, sent := b.requestUndecryptable(job.info, job.chat)
			r.mu.Lock()
			if finished {
				delete(r.jobs, key)
				if sent {
					if len(r.seen) >= undecryptableRequestCapacity {
						var oldest string
						for k, expiry := range r.seen {
							if oldest == "" || expiry.Before(r.seen[oldest]) {
								oldest = k
							}
						}
						delete(r.seen, oldest)
					}
					r.seen[key] = time.Now().Add(4 * time.Hour)
				}
			} else {
				if current, exists := r.jobs[key]; exists {
					current.ready = time.Now().Add(30 * time.Second)
					r.jobs[key] = current
				}
			}
			r.mu.Unlock()
			continue
		}
		wait := b.undecryptableWait
		if wait == nil {
			wait = waitUndecryptableQueue
		}
		if !wait(b.ctx, delay, r.wake) {
			return
		}
	}
}

func waitUndecryptableQueue(ctx context.Context, delay time.Duration, wake <-chan struct{}) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}

// true means the job is settled; false retains it until connectivity or tokens return.
func (b *Bridge) requestUndecryptable(info types.MessageInfo, chat string) (finished, sent bool) {
	canonical, err := types.ParseJID(chat)
	if err != nil {
		return true, false
	}
	if b.ctx.Err() != nil || !b.webhookIdentityAllowed(b.Policy.effective(b.ctx), canonical, info.Chat) {
		return true, false
	}
	marker, err := b.readUndecryptable(chat, info.ID)
	if err != nil {
		return false, false
	} // a transient database refusal is not recovery
	if !marker {
		return true, false
	}
	if !b.undecryptableReady() {
		return false, false
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	now := time.Now()
	if r.refilled.IsZero() {
		r.tokens = undecryptableRequestBurst
	} else {
		r.tokens = min(undecryptableRequestBurst, r.tokens+now.Sub(r.refilled).Hours()*undecryptableRequestsPerHour)
	}
	r.refilled = now
	allowed := r.tokens >= 1
	if allowed {
		r.tokens--
	}
	r.mu.Unlock()
	if !allowed {
		r.mu.Lock()
		key := chat + "\x00" + info.ID
		job, exists := r.jobs[key]
		if exists && !job.limited {
			job.limited = true
			r.jobs[key] = job
			b.metrics.undecryptableRequests[2].Add(1)
		}
		r.mu.Unlock()
		return false, false
	}
	ctx, cancel := context.WithTimeout(b.ctx, 30*time.Second)
	defer cancel()
	send := b.UnavailableRequest
	if send == nil {
		send = func(ctx context.Context, info types.MessageInfo) error {
			client := b.currentClient()
			_, err := client.SendPeerMessage(ctx, client.BuildUnavailableMessageRequest(info.Chat, info.Sender, info.ID))
			return err
		}
	}
	if err := send(ctx, info); err != nil {
		b.metrics.undecryptableRequests[1].Add(1)
		return false, false
	} else {
		b.metrics.undecryptableRequests[0].Add(1)
	}
	return true, true
}

// A decrypted control stanza is not an archive message: discard only its marker,
// never a real message, so this cleanup needs no removal tombstone.
func (b *Bridge) clearUndecryptableMarker(chat, id string, aliases ...string) {
	for _, alias := range aliases {
		if alias != "" && alias != chat {
			b.clearUndecryptableMarker(alias, id)
		}
	}
	// Ordinary control stanzas have no marker. Avoid taking a writer lock (or
	// spending a second busy retry budget) just to delete a nonexistent row.
	writeCtx := context.WithoutCancel(b.ctx)
	marker, err := b.readUndecryptableContext(writeCtx, chat, id)
	if err != nil {
		b.Log.Warnf("Failed to read undecryptable cleanup marker %s in %s: %v", id, chat, err)
		return
	}
	if !marker {
		return
	}
	if err := b.retryBusy(func() error {
		return b.Store.BatchContext(writeCtx, func(batch *messageBatch) error {
			if _, err := batch.tx.Exec(`DELETE FROM messages WHERE chat_jid = ? AND id = ? AND media_type = 'undecryptable'`, chat, id); err != nil {
				return err
			}
			return clearMarkerOnlyChat(batch.tx, chat)
		})
	}); err != nil {
		b.Log.Warnf("Failed to clear undecryptable marker %s in %s: %v", id, chat, err)
	}
}

// Use the same verified opposite-namespace hint and local twin lookup as receipts.
func (b *Bridge) markerAlias(ctx context.Context, chat types.JID, wire types.JID, id string) (string, error) {
	if alias := receiptChatHint(chat, wire); alias != "" {
		return alias, nil
	}
	var candidate bool
	if err := b.Store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id=? AND chat_jid<>? AND media_type='undecryptable')`, id, chat.String()).Scan(&candidate); err != nil {
		return "", err
	}
	if !candidate {
		return "", nil
	}
	alias, err := b.pendingMetadataAlt(ctx, chat.String())
	if err != nil {
		return "", err
	}
	return alias, nil
}

func (b *Bridge) undecryptableReady() bool {
	if b.sessionReady != nil {
		return b.sessionReady()
	}
	client := b.currentClient()
	return client != nil && client.IsConnected() && client.IsLoggedIn()
}

func (b *Bridge) startUndecryptableWorkerLocked() {
	r := &b.undecryptableRequests
	if r.jobs == nil {
		r.jobs = make(map[string]undecryptableRequest)
	}
	if r.seen == nil {
		r.seen = make(map[string]time.Time)
	}
	if r.wake == nil {
		r.wake = make(chan struct{}, 1)
	}
	if !r.running {
		r.running = true
		r.wait.Add(1)
		go b.undecryptableRequestLoop()
	}
}

func (b *Bridge) restoreUndecryptableRequests() {
	r := &b.undecryptableRequests
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || b.ctx.Err() != nil || b.Store == nil {
		return
	}
	r.restore = true
	b.startUndecryptableWorkerLocked()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (b *Bridge) loadUndecryptableMarkers() {
	const page = 256
	for offset := 0; b.ctx.Err() == nil; offset += page {
		rows, err := b.Store.db.QueryContext(b.ctx, `SELECT id,chat_jid,sender,COALESCE(sender_server,''),timestamp,is_from_me FROM messages WHERE media_type='undecryptable' AND undecryptable_rerequest=1 AND timestamp>=? ORDER BY timestamp DESC,chat_jid,id LIMIT ? OFFSET ?`, dbTime(time.Now().Add(-24*time.Hour)), page, offset)
		if err != nil {
			b.Log.Warnf("Failed to restore undecryptable recovery queue: %v", err)
			return
		}
		batch := make([]types.MessageInfo, 0, page)
		for rows.Next() {
			var info types.MessageInfo
			var chat, user, server string
			var stamp any
			if err = rows.Scan(&info.ID, &chat, &user, &server, &stamp, &info.IsFromMe); err != nil {
				break
			}
			info.Chat, err = types.ParseJID(chat)
			if err != nil {
				break
			}
			info.Sender = types.NewJID(user, server)
			info.Timestamp = anchorTime(stamp)
			batch = append(batch, info)
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			b.Log.Warnf("Failed to read undecryptable recovery queue: %v", err)
			return
		}
		for _, info := range batch {
			b.queueUndecryptableRequest(info, info.Chat.String())
		}
		r := &b.undecryptableRequests
		r.mu.Lock()
		full := len(r.jobs) >= undecryptableRequestCapacity
		r.mu.Unlock()
		if full || len(batch) < page {
			return
		}
	}
}

// Only rows created anonymously for a marker are disposable; normal chat
// writes clear the ownership bit, and metadata/time or other rows preserve it.
func clearMarkerOnlyChat(ex sqlExecer, chat string) error {
	_, err := ex.Exec(`DELETE FROM chats WHERE jid=? AND undecryptable_only=1 AND COALESCE(name,'')='' AND last_message_time IS NULL AND last_read_time IS NULL AND ephemeral_setting_timestamp=0 AND group_announce_updated_at IS NULL AND group_locked_updated_at IS NULL AND group_join_approval_required_updated_at IS NULL AND group_topic_updated_at IS NULL AND NOT EXISTS(SELECT 1 FROM messages WHERE chat_jid=chats.jid) AND NOT EXISTS(SELECT 1 FROM calls WHERE chat_jid=chats.jid)`, chat)
	return err
}
