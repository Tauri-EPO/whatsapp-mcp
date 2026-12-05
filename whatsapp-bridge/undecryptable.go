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

const undecryptableSchema = `CREATE TABLE IF NOT EXISTS undecryptable_messages (
 id TEXT NOT NULL, chat_jid TEXT NOT NULL, sender TEXT NOT NULL, sender_server TEXT,
 is_from_me BOOLEAN NOT NULL, timestamp TIMESTAMP NOT NULL, reason TEXT NOT NULL,
 rerequest BOOLEAN NOT NULL, requested_at TIMESTAMP, PRIMARY KEY(id,chat_jid));
 CREATE INDEX IF NOT EXISTS idx_undecryptable_chat_time ON undecryptable_messages(chat_jid,timestamp);`

func undecryptableConversation(chat types.JID) bool {
	return chat.User != "" && (chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer || chat.Server == types.GroupServer)
}
func (b *Bridge) undecryptableAlias(ctx context.Context, chat, wire types.JID) string {
	if alias := receiptChatHint(chat, wire); alias != "" {
		return alias
	}
	alias, err := b.pendingMetadataAlt(ctx, chat.String())
	if err != nil {
		b.Log.Warnf("Undecryptable identity lookup failed for %s: %v", chat, err)
	}
	return alias
}
func (b *Bridge) handleUndecryptable(v *events.UndecryptableMessage) {
	b.origTimes.remember(v.Info.ID, v.Info.Timestamp)
	client := b.currentClient()
	chat := resolveLIDChat(client, v.Info.Chat, v.Info.SenderAlt, v.Info.RecipientAlt, v.Info.IsFromMe)
	sender := resolveUserJID(client, v.Info.Sender, senderAltForMessage(client, v.Info))
	reasons := []string{"unavailable", "unavailable_view_once", "decrypt_failed", "decrypt_failed_hidden"}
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
	user, server := splitSenderJID(storedSender(sender))
	logged := user
	if namespace, ok := server.(string); ok {
		logged += "@" + namespace
	}
	b.Log.Warnf("Undecryptable delivery chat=%s id=%s sender=%s unavailable=%t unavailable_type=%s decrypt_fail_mode=%s", chat, v.Info.ID, logged, v.IsUnavailable, v.UnavailableType, v.DecryptFailMode)
	if b.Store == nil || v.Info.ID == "" || v.Info.Category == "peer" || v.DecryptFailMode == events.DecryptFailHide || !undecryptableConversation(chat) {
		return
	}
	ctx := context.WithoutCancel(b.ctx)
	alias := b.undecryptableAlias(ctx, chat, v.Info.Chat)
	var exists bool
	err := b.Store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE id=? AND (chat_jid=? OR chat_jid=?))`, v.Info.ID, chat.String(), alias).Scan(&exists)
	if err != nil {
		b.Log.Warnf("Undecryptable original lookup failed for %s in %s: %v", v.Info.ID, chat, err)
	} else if exists {
		return
	}
	if !b.storeLive("undecryptable entry", v.Info.ID, chat.String(), func() error {
		_, err := b.Store.db.ExecContext(ctx, `INSERT INTO undecryptable_messages(id,chat_jid,sender,sender_server,is_from_me,timestamp,reason,rerequest) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(id,chat_jid) DO NOTHING`, v.Info.ID, chat.String(), user, server, v.Info.IsFromMe, dbTime(v.Info.Timestamp), reasons[reason], v.UnavailableType != "view_once")
		return err
	}) {
		return
	}
	if v.UnavailableType != "view_once" {
		b.queueUndecryptableRequest(v.Info, chat.String())
	}
}
func (s *MessageStore) undecryptableWarning(action, id, chat string, err error) {
	logger := s.undecryptableLog
	if logger == nil {
		logger = bridgeLog
	}
	logger.Warnf("Undecryptable %s failed for %s in %s: %v", action, id, chat, err)
}

// Bookkeeping is best effort and cannot reject the ordinary message upsert.
func (b *messageBatch) undecryptableBeforeStore(message *storedMessage) (string, bool) {
	if !b.hasUndecryptableEntries(message.ID, message.ChatJID) {
		return "", false
	}
	// Unrelated unresolved deliveries must not cause identity lookups or deletes.
	var exists bool
	if err := b.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM undecryptable_messages WHERE id=?)`, message.ID).Scan(&exists); err != nil {
		b.store.undecryptableWarning("entry read", message.ID, message.ChatJID, err)
		return "", false
	}
	if !exists {
		return "", false
	}
	alias := message.PendingChatAlias
	if alias == "" && b.store.undecryptableTwin != nil {
		var err error
		alias, err = b.store.undecryptableTwin(b.ctx, message.ChatJID)
		if err != nil {
			b.store.undecryptableWarning("twin read", message.ID, message.ChatJID, err)
		}
	}
	var raw any
	if err := b.tx.QueryRow(`SELECT MIN(timestamp) FROM undecryptable_messages WHERE id=? AND (chat_jid=? OR chat_jid=?)`, message.ID, message.ChatJID, alias).Scan(&raw); err != nil {
		b.store.undecryptableWarning("timestamp read", message.ID, message.ChatJID, err)
		return alias, true
	}
	if original := anchorTime(raw); !original.IsZero() && original.Before(message.Timestamp) {
		message.Timestamp = original
		switch message.MediaType {
		case "image", "video", "audio", "sticker":
			message.Filename = mediaFileName(message.MediaType, original, message.ID, "")
		}
	}
	return alias, true
}

func (b *messageBatch) hasUndecryptableEntries(id, chat string) bool {
	if !b.undecryptableChecked {
		b.undecryptableChecked = true
		if err := b.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM undecryptable_messages)`).Scan(&b.undecryptableActive); err != nil {
			b.store.undecryptableWarning("presence read", id, chat, err)
		}
	}
	return b.undecryptableActive
}
func (b *messageBatch) discardUndecryptable(id, chat, alias string) {
	if id == "" || !b.hasUndecryptableEntries(id, chat) {
		return
	}
	if alias == "" && b.store.undecryptableTwin != nil {
		var err error
		alias, err = b.store.undecryptableTwin(b.ctx, chat)
		if err != nil {
			b.store.undecryptableWarning("twin read", id, chat, err)
		}
	}
	b.undecryptableAfterStore(id, chat, alias)
}
func (b *messageBatch) undecryptableAfterStore(id, chat, alias string) {
	if !b.undecryptableActive {
		return
	}
	if _, err := b.tx.Exec(`DELETE FROM undecryptable_messages WHERE id=? AND (chat_jid=? OR chat_jid=?)`, id, chat, alias); err != nil {
		b.store.undecryptableWarning("entry cleanup", id, chat, err)
	}
}
func (b *Bridge) clearUndecryptableEntry(chat, id string) {
	if b.Store == nil || id == "" {
		return
	}
	ctx := context.WithoutCancel(b.ctx)
	jid, err := types.ParseJID(chat)
	if err != nil {
		return
	}
	alias := b.undecryptableAlias(ctx, jid, types.EmptyJID)
	if _, err := b.Store.db.ExecContext(ctx, `DELETE FROM undecryptable_messages WHERE id=? AND (chat_jid=? OR chat_jid=?)`, id, chat, alias); err != nil {
		b.Store.undecryptableWarning("control cleanup", id, chat, err)
	}
}

type undecryptableRequests struct {
	mu                        sync.Mutex
	stopped, running, restore bool
	wait                      sync.WaitGroup
	jobs                      map[string]undecryptableRequest
	wake                      chan struct{}
	tokens                    float64
	refilled                  time.Time
}
type undecryptableRequest struct {
	info                           types.MessageInfo
	chat                           string
	ready, expires, queued, sentAt time.Time
	limited                        bool
}

const (
	undecryptableRequestCapacity = 256
	undecryptableRequestBurst    = 5
	undecryptableRequestsPerHour = 20
)

func (b *Bridge) queueUndecryptableRequest(info types.MessageInfo, chat string) {
	b.enqueueUndecryptable(info, chat, true)
}
func (b *Bridge) enqueueUndecryptable(info types.MessageInfo, chat string, countDrop bool) {
	canonical, err := types.ParseJID(chat)
	if err != nil || !undecryptableConversation(canonical) || !b.webhookIdentityAllowed(b.Policy.effective(b.ctx), canonical, info.Chat) {
		return
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || b.ctx.Err() != nil {
		return
	}
	now := time.Now()
	b.expireUndecryptableLocked(now)
	key := chat + "\x00" + info.ID
	if _, exists := r.jobs[key]; exists {
		return
	}
	if len(r.jobs) >= undecryptableRequestCapacity {
		if countDrop {
			b.metrics.undecryptableRequests[3].Add(1)
		}
		return
	}
	delay := b.UndecryptableDelay
	if delay == 0 {
		delay = 30 * time.Second
	}
	b.startUndecryptableWorkerLocked()
	r.jobs[key] = undecryptableRequest{info: info, chat: chat, ready: now.Add(delay), queued: now, expires: now.Add(4 * time.Hour)}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}
func (b *Bridge) expireUndecryptableLocked(now time.Time) {
	for key, job := range b.undecryptableRequests.jobs {
		if !job.expires.After(now) && job.sentAt.IsZero() {
			delete(b.undecryptableRequests.jobs, key)
			b.metrics.undecryptableRequests[4].Add(1)
		}
	}
}
func (b *Bridge) startUndecryptableWorkerLocked() {
	r := &b.undecryptableRequests
	if r.jobs == nil {
		r.jobs = make(map[string]undecryptableRequest)
		r.wake = make(chan struct{}, 1)
	}
	if !r.running {
		r.running = true
		r.wait.Add(1)
		go b.undecryptableRequestLoop()
	}
}
func (b *Bridge) undecryptableRequestLoop() {
	r := &b.undecryptableRequests
	defer r.wait.Done()
	for b.ctx.Err() == nil {
		r.mu.Lock()
		restore := r.restore && b.undecryptableReady()
		if restore {
			r.restore = false
		}
		r.mu.Unlock()
		if restore {
			b.loadUndecryptableEntries()
		}
		now := time.Now()
		delay := 30 * time.Second
		r.mu.Lock()
		b.expireUndecryptableLocked(now)
		key := ""
		var job undecryptableRequest
		for k, candidate := range r.jobs {
			if !candidate.ready.After(now) && (key == "" || candidate.queued.Before(job.queued) || (candidate.queued.Equal(job.queued) && k < key)) {
				key, job = k, candidate
			}
			delay = min(delay, candidate.ready.Sub(now))
		}
		r.mu.Unlock()
		if key != "" {
			done := b.requestUndecryptable(&job)
			r.mu.Lock()
			if done {
				delete(r.jobs, key)
			} else {
				job.ready = time.Now().Add(30 * time.Second)
				r.jobs[key] = job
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
func (b *Bridge) undecryptableReady() bool {
	if b.sessionReady != nil {
		return b.sessionReady()
	}
	client := b.currentClient()
	return client != nil && client.IsConnected() && client.IsLoggedIn()
}
func (b *Bridge) requestUndecryptable(job *undecryptableRequest) bool {
	if !job.sentAt.IsZero() {
		return b.recordUndecryptableRequest(job)
	}
	chat, err := types.ParseJID(job.chat)
	if err != nil || b.ctx.Err() != nil || !b.webhookIdentityAllowed(b.Policy.effective(b.ctx), chat, job.info.Chat) {
		return true
	}
	var requested any
	var eligible bool
	err = b.Store.db.QueryRowContext(b.ctx, `SELECT requested_at,rerequest FROM undecryptable_messages WHERE id=? AND chat_jid=?`, job.info.ID, job.chat).Scan(&requested, &eligible)
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err != nil {
		return false
	}
	if requested != nil || !eligible {
		return true
	}
	if !b.undecryptableReady() {
		return false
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
		if !job.limited {
			job.limited = true
			b.metrics.undecryptableRequests[2].Add(1)
		}
		return false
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
	if err := send(ctx, job.info); err != nil {
		b.metrics.undecryptableRequests[1].Add(1)
		return false
	}
	b.metrics.undecryptableRequests[0].Add(1)
	job.sentAt = time.Now()
	return b.recordUndecryptableRequest(job)
}
func (b *Bridge) recordUndecryptableRequest(job *undecryptableRequest) bool {
	_, err := b.Store.db.ExecContext(context.WithoutCancel(b.ctx), `UPDATE undecryptable_messages SET requested_at=? WHERE id=? AND chat_jid=? AND requested_at IS NULL`, dbTime(job.sentAt), job.info.ID, job.chat)
	if err != nil {
		b.Store.undecryptableWarning("request stamp", job.info.ID, job.chat, err)
	}
	return err == nil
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
func (b *Bridge) loadUndecryptableEntries() {
	const page = 256
	for offset := 0; b.ctx.Err() == nil; offset += page {
		rows, err := b.Store.db.QueryContext(b.ctx, `SELECT id,chat_jid,sender,COALESCE(sender_server,''),timestamp,is_from_me FROM undecryptable_messages WHERE rerequest=1 AND requested_at IS NULL AND timestamp>=? ORDER BY timestamp,chat_jid,id LIMIT ? OFFSET ?`, dbTime(time.Now().Add(-24*time.Hour)), page, offset)
		if err != nil {
			b.Log.Warnf("Undecryptable restore failed: %v", err)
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
			b.Log.Warnf("Undecryptable restore read failed: %v", err)
			return
		}
		for _, info := range batch {
			r := &b.undecryptableRequests
			r.mu.Lock()
			full := len(r.jobs) >= undecryptableRequestCapacity
			r.mu.Unlock()
			if full {
				return
			}
			b.enqueueUndecryptable(info, info.Chat.String(), false)
		}
		if len(batch) < page {
			return
		}
	}
}
