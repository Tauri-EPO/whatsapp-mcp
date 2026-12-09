package main

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const undecryptableSchema = `CREATE TABLE IF NOT EXISTS undecryptable_messages (
 id TEXT NOT NULL, chat_jid TEXT NOT NULL, sender TEXT NOT NULL, sender_server TEXT,
 is_from_me BOOLEAN NOT NULL, timestamp TIMESTAMP NOT NULL, reason TEXT NOT NULL,
 rerequest BOOLEAN NOT NULL, requested_at TIMESTAMP, recovered_at TIMESTAMP,
 observed_at TIMESTAMP NOT NULL,
 wire_chat TEXT NOT NULL DEFAULT '', wire_sender TEXT NOT NULL DEFAULT '', PRIMARY KEY(id,chat_jid));
 CREATE INDEX IF NOT EXISTS idx_undecryptable_chat_time ON undecryptable_messages(chat_jid,timestamp);`

const (
	undecryptableRetention          = 90 * 24 * time.Hour
	undecryptableRecoveredRetention = 7 * 24 * time.Hour
	undecryptableRowLimit           = 10000
)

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
func undecryptableCanRerequest(v *events.UndecryptableMessage) bool {
	return v.UnavailableType != events.UnavailableTypeViewOnce && v.UnavailableType != events.UnavailableTypeSenderDrop
}
func (b *Bridge) handleUndecryptable(v *events.UndecryptableMessage) {
	b.undecryptableMu.Lock()
	defer b.undecryptableMu.Unlock()
	client := b.currentClient()
	chat := resolveLIDChat(client, v.Info.Chat, v.Info.SenderAlt, v.Info.RecipientAlt, v.Info.IsFromMe)
	sender := resolveUserJID(client, v.Info.Sender, senderAltForMessage(client, v.Info))
	reasons := []string{"unavailable", "unavailable_view_once", "decrypt_failed", "decrypt_failed_hidden"}
	reason := 2
	if v.IsUnavailable {
		reason = 0
		if v.UnavailableType == events.UnavailableTypeViewOnce {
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
	if b.operatorLogout.Load() || (client != nil && b.operatorRetiredClient.Load() == client) {
		return
	}
	b.origTimes.remember(v.Info.ID, v.Info.Timestamp, undecryptableMessageKey{id: v.Info.ID, chat: chat.String(), sender: storedSender(sender), own: v.Info.IsFromMe})
	if b.Store == nil || v.Info.ID == "" || v.Info.Category == "peer" || v.DecryptFailMode == events.DecryptFailHide || !undecryptableConversation(chat) {
		return
	}
	if b.undecryptableBlocked.Load() {
		b.metrics.undecryptableRequests[6].Add(1)
		b.warnUndecryptable("Undecryptable evidence dropped while account cleanup is pending")
		return
	}
	ctx := context.WithoutCancel(b.ctx)
	alias := b.undecryptableAlias(ctx, chat, v.Info.Chat)
	reader := &undecryptableReader{store: b.Store, ctx: ctx, aliases: map[string]string{chat.String(): alias}}
	namespace, _ := server.(string)
	entry := undecryptableEntry{id: v.Info.ID, chat: chat.String(), sender: user, server: sql.NullString{String: namespace, Valid: server != nil}, own: v.Info.IsFromMe}
	exists, err := reader.realMessageExists(entry)
	if err != nil {
		b.Log.Warnf("Undecryptable original lookup failed for %s in %s: %v", v.Info.ID, chat, err)
	} else if exists {
		return
	}
	observed := time.Now()
	key := undecryptableMessageKey{id: v.Info.ID, chat: chat.String(), alias: alias, sender: storedSender(sender), own: v.Info.IsFromMe}
	var previous *undecryptableEntry
	for _, candidate := range reader.readEntries(`SELECT id,chat_jid,timestamp,sender,sender_server,is_from_me,recovered_at,observed_at FROM undecryptable_messages WHERE id=?`, key.id) {
		if reader.matches(candidate, key) {
			copy := candidate
			previous = &copy
			observed = candidate.observed
			entry.chat = candidate.chat
			break
		}
	}
	rerequest := undecryptableCanRerequest(v)
	if err := b.retryBusy(func() error {
		if !b.undecryptableRowsKnown {
			if err := b.Store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM undecryptable_messages`).Scan(&b.undecryptableRows); err != nil {
				return err
			}
			b.undecryptableRowsKnown = true
		}
		result, err := b.Store.db.ExecContext(ctx, `INSERT INTO undecryptable_messages(id,chat_jid,sender,sender_server,is_from_me,timestamp,reason,rerequest,wire_chat,wire_sender,observed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id,chat_jid) DO NOTHING`, v.Info.ID, entry.chat, user, server, v.Info.IsFromMe, dbTime(v.Info.Timestamp), reasons[reason], rerequest, v.Info.Chat.String(), v.Info.Sender.String(), dbTime(observed))
		if err != nil {
			return err
		}
		added, err := result.RowsAffected()
		if err != nil {
			b.undecryptableRowsKnown = false
			return err
		}
		b.undecryptableRows += added
		if b.undecryptableRows > undecryptableRowLimit {
			trim, err := b.Store.db.ExecContext(ctx, `DELETE FROM undecryptable_messages WHERE rowid IN (SELECT rowid FROM undecryptable_messages ORDER BY (recovered_at IS NULL) DESC,CASE WHEN recovered_at IS NULL THEN timestamp ELSE recovered_at END DESC,rowid DESC LIMIT -1 OFFSET ?)`, undecryptableRowLimit)
			if err != nil {
				return err
			}
			removed, err := trim.RowsAffected()
			if err != nil {
				b.undecryptableRowsKnown = false
				return err
			}
			b.undecryptableRows -= removed
			// Normal recovery only lowers the table size. Recount after a
			// no-op trim, never on each insert at a full table.
			if removed == 0 {
				if err := b.Store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM undecryptable_messages`).Scan(&b.undecryptableRows); err != nil {
					b.undecryptableRowsKnown = false
					return err
				}
			}
		}
		if previous == nil || !v.Info.Timestamp.Before(previous.timestamp) {
			return err
		}
		_, err = b.Store.db.ExecContext(ctx, `UPDATE undecryptable_messages SET timestamp=? WHERE id=? AND chat_jid=? AND timestamp>? AND sender=? AND sender_server IS ? AND is_from_me=?`, dbTime(v.Info.Timestamp), key.id, entry.chat, dbTime(v.Info.Timestamp), previous.sender, previous.server, previous.own)
		return err
	}); err != nil {
		b.Store.undecryptableWarning("entry write", v.Info.ID, entry.chat, err)
		return
	}
	if rerequest {
		b.enqueueUndecryptableForClient(v.Info, entry.chat, true, client, observed)
	}
}
func (s *MessageStore) undecryptableWarning(action, id, chat string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	logger := s.undecryptableLog
	if logger == nil {
		logger = bridgeLog
	}
	identity := ""
	if id != "" {
		identity += " id=" + id
	}
	if chat != "" {
		identity += " chat=" + chat
	}
	logger.Warnf("Undecryptable %s failed%s: %v", action, identity, err)
}

// The reader is prepared before Begin and shared by timestamp recovery and
// post-commit cleanup. No entry SQL runs inside a message transaction.
type undecryptableReaderKey struct{}
type undecryptableReader struct {
	store    *MessageStore
	ctx      context.Context
	loaded   bool
	fallback bool
	entries  map[string][]undecryptableEntry
	aliases  map[string]string
}
type undecryptableEntry struct {
	id        string
	chat      string
	timestamp time.Time
	sender    string
	server    sql.NullString
	own       bool
	recovered any
	observed  time.Time
}
type undecryptableMessageKey struct {
	id, chat, alias, sender string
	own                     bool
}

func (s *MessageStore) undecryptableContext(ctx context.Context) (context.Context, *undecryptableReader) {
	if reader, ok := ctx.Value(undecryptableReaderKey{}).(*undecryptableReader); ok && reader.store == s {
		return ctx, reader
	}
	reader := &undecryptableReader{store: s, ctx: ctx, aliases: make(map[string]string)}
	return context.WithValue(ctx, undecryptableReaderKey{}, reader), reader
}

func (r *undecryptableReader) point(id string) {
	r.loaded, r.fallback = true, false
	r.entries = map[string][]undecryptableEntry{id: r.readEntries(`SELECT id,chat_jid,timestamp,sender,sender_server,is_from_me,recovered_at,observed_at FROM undecryptable_messages WHERE id=?`, id)}
}

const undecryptableEntryCacheLimit = 4096

func (r *undecryptableReader) readEntries(query string, args ...any) []undecryptableEntry {
	rows, err := r.store.db.QueryContext(r.ctx, query, args...)
	if err != nil {
		r.store.undecryptableWarning("entry read", "", "", err)
		return nil
	}
	var entries []undecryptableEntry
	for rows.Next() {
		var entry undecryptableEntry
		var raw, observed any
		if err = rows.Scan(&entry.id, &entry.chat, &raw, &entry.sender, &entry.server, &entry.own, &entry.recovered, &observed); err != nil {
			break
		}
		entry.timestamp = anchorTime(raw)
		entry.observed = anchorTime(observed)
		entries = append(entries, entry)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		r.store.undecryptableWarning("entry read", "", "", err)
		return nil
	}
	return entries
}

// Lazy loading keeps receipt/edit/mark-read batches entirely off this table.
// Normal message batches take one bounded read, including when it is empty.
func (r *undecryptableReader) load() {
	if r.loaded {
		return
	}
	r.loaded = true
	entries := r.readEntries(`SELECT id,chat_jid,timestamp,sender,sender_server,is_from_me,recovered_at,observed_at FROM undecryptable_messages LIMIT ?`, undecryptableEntryCacheLimit+1)
	if len(entries) > undecryptableEntryCacheLimit {
		r.fallback = true
		return
	}
	r.entries = make(map[string][]undecryptableEntry, len(entries))
	for _, entry := range entries {
		r.entries[entry.id] = append(r.entries[entry.id], entry)
	}
}
func (r *undecryptableReader) matching(key undecryptableMessageKey) []undecryptableEntry {
	if key.id == "" {
		return nil
	}
	r.load()
	entries := r.entries[key.id]
	if r.fallback {
		entries = r.readEntries(`SELECT id,chat_jid,timestamp,sender,sender_server,is_from_me,recovered_at,observed_at FROM undecryptable_messages WHERE id=?`, key.id)
	}
	var matched []undecryptableEntry
	for _, entry := range entries {
		if r.matches(entry, key) {
			matched = append(matched, entry)
		}
	}
	return matched
}
func (r *undecryptableReader) original(key undecryptableMessageKey, incoming time.Time) time.Time {
	for _, entry := range r.matching(key) {
		if !entry.timestamp.IsZero() && entry.timestamp.Before(incoming) {
			incoming = entry.timestamp.Local()
		}
	}
	return incoming
}
func (r *undecryptableReader) recover(key undecryptableMessageKey) {
	cleanup := *r
	cleanup.ctx = context.WithoutCancel(r.ctx)
	if !r.loaded {
		cleanup.load()
		r.loaded, r.fallback, r.entries = cleanup.loaded, cleanup.fallback, cleanup.entries
	}
	for _, entry := range cleanup.matching(key) {
		cleanup.markRecovered(entry)
	}
}
func (r *undecryptableReader) clear(key undecryptableMessageKey) {
	cleanup := *r
	cleanup.ctx = context.WithoutCancel(r.ctx)
	if !r.loaded {
		cleanup.load()
		r.loaded, r.fallback, r.entries = cleanup.loaded, cleanup.fallback, cleanup.entries
	}
	for _, entry := range cleanup.matching(key) {
		cleanup.delete(entry)
	}
}
func (b *Bridge) clearUndecryptableEntry(chat, id, sender string, own bool) {
	if b.Store == nil || id == "" {
		return
	}
	_, reader := b.Store.undecryptableContext(context.WithoutCancel(b.ctx))
	reader.point(id)
	reader.clear(undecryptableMessageKey{id: id, chat: chat, sender: sender, own: own})
}

// A group member cannot cancel another member's recovery by naming its ID.
// This applies only to the side table; archived revoke behavior stays unchanged.
func (b *Bridge) clearUndecryptableRevoke(message *waE2E.Message, chat, sender string, own bool) {
	protocol := message.GetProtocolMessage()
	if protocol == nil || protocol.GetType() != waE2E.ProtocolMessage_REVOKE {
		return
	}
	b.clearUndecryptableEntry(chat, protocol.GetKey().GetID(), sender, own)
}

func (r *undecryptableReader) alias(identity, hint string) string {
	if hint != "" {
		r.aliases[identity] = hint
		return hint
	}
	if alias := r.aliases[identity]; alias != "" {
		return alias
	}
	if r.store.undecryptableTwin == nil {
		return ""
	}
	alias, err := r.store.undecryptableTwin(r.ctx, identity)
	if err != nil {
		r.store.undecryptableWarning("twin read", "", identity, err)
	}
	if alias != "" {
		r.aliases[identity] = alias
	}
	return alias
}

// All time recovery and cleanup use the same chat, author and direction check.
func (r *undecryptableReader) matches(entry undecryptableEntry, key undecryptableMessageKey) bool {
	if entry.own != key.own {
		return false
	}
	if entry.chat != key.chat {
		alias := r.alias(key.chat, key.alias)
		if alias == "" || entry.chat != alias {
			return false
		}
	}
	matchesSender := func(sender string) bool {
		user, namespace := splitSenderJID(sender)
		server, _ := namespace.(string)
		return entry.sender == user && entry.server.Valid == (namespace != nil) && entry.server.String == server
	}
	if matchesSender(key.sender) {
		return true
	}
	alias := r.alias(key.sender, "")
	return alias != "" && matchesSender(alias)
}
func (r *undecryptableReader) delete(entry undecryptableEntry) {
	r.cleanup(entry, `DELETE FROM undecryptable_messages WHERE id=? AND chat_jid=? AND sender=? AND sender_server IS ? AND is_from_me=?`, entry.id, entry.chat, entry.sender, entry.server, entry.own)
}
func (r *undecryptableReader) markRecovered(entry undecryptableEntry) {
	if entry.recovered == nil {
		r.cleanup(entry, `UPDATE undecryptable_messages SET recovered_at=? WHERE id=? AND chat_jid=? AND sender=? AND sender_server IS ? AND is_from_me=? AND recovered_at IS NULL`, dbTime(time.Now()), entry.id, entry.chat, entry.sender, entry.server, entry.own)
	}
}
func (r *undecryptableReader) cleanup(entry undecryptableEntry, query string, args ...any) {
	write := func() error {
		_, err := r.store.db.ExecContext(context.WithoutCancel(r.ctx), query, args...)
		return err
	}
	retry := r.store.undecryptableRetry
	if retry == nil {
		retry = func(write func() error) error {
			return retryBusyWithWait(write, defaultStoreRetryDelays(), waitUndecryptableCleanup)
		}
	}
	if err := retry(write); err != nil {
		r.store.undecryptableWarning("entry cleanup", entry.id, entry.chat, err)
	}
}

func waitUndecryptableCleanup(delay time.Duration) bool { time.Sleep(delay); return true }
func (b *Bridge) retryUndecryptableCleanup(write func() error) error {
	wait := b.storeRetryWait
	if wait == nil {
		wait = waitUndecryptableCleanup
	}
	return retryBusyWithWait(write, b.StoreRetryDelays, wait)
}

// Reconciliation retains bounded evidence and recent
// recovery timestamps, without SDK lookups.
func (s *MessageStore) reconcileUndecryptable(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE undecryptable_messages AS u SET recovered_at=? WHERE recovered_at IS NULL AND EXISTS (
 SELECT 1 FROM messages m WHERE m.id=u.id AND m.chat_jid=u.chat_jid
 AND m.sender=u.sender AND m.sender_server IS u.sender_server AND m.is_from_me=u.is_from_me)`, dbTime(time.Now())); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `WITH retained AS MATERIALIZED (
 SELECT u.rowid FROM undecryptable_messages u WHERE u.timestamp>=? AND (u.recovered_at IS NULL OR u.recovered_at>=?)
 ORDER BY (u.recovered_at IS NULL) DESC,CASE WHEN u.recovered_at IS NULL THEN u.timestamp ELSE u.recovered_at END DESC,u.rowid DESC LIMIT ?)
 DELETE FROM undecryptable_messages WHERE rowid NOT IN (SELECT rowid FROM retained)`, dbTime(time.Now().Add(-undecryptableRetention)), dbTime(time.Now().Add(-undecryptableRecoveredRetention)), undecryptableRowLimit)
	return err
}
func (r *undecryptableReader) realMessageExists(entry undecryptableEntry) (bool, error) {
	rows, err := r.store.db.QueryContext(r.ctx, `SELECT chat_jid,CASE WHEN sender_server IS NULL THEN sender ELSE sender || '@' || sender_server END,is_from_me FROM messages WHERE id=?`, entry.id)
	if err != nil {
		return false, err
	}
	var keys []undecryptableMessageKey
	for rows.Next() {
		key := undecryptableMessageKey{id: entry.id}
		if err = rows.Scan(&key.chat, &key.sender, &key.own); err != nil {
			break
		}
		keys = append(keys, key)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return false, err
	}
	for _, key := range keys {
		if r.matches(entry, key) {
			return true, nil
		}
	}
	return false, nil
}
func (r *undecryptableReader) takeOriginal(cache *originalTimestamps, key undecryptableMessageKey) (time.Time, bool) {
	if cache == nil {
		return time.Time{}, false
	}
	cache.mu.Lock()
	stamp, ok := cache.m[key.id]
	source, hasSource := cache.sources[key.id]
	cache.mu.Unlock()
	if !ok {
		return time.Time{}, false
	}
	if hasSource {
		user, namespace := splitSenderJID(source.sender)
		server, valid := namespace.(string)
		if !r.matches(undecryptableEntry{chat: source.chat, sender: user, server: sql.NullString{String: server, Valid: valid}, own: source.own}, key) {
			return time.Time{}, false
		}
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	currentSource, currentHasSource := cache.sources[key.id]
	if cache.m[key.id] != stamp || currentSource != source || currentHasSource != hasSource {
		return time.Time{}, false
	}
	delete(cache.m, key.id)
	delete(cache.sources, key.id)
	return stamp, ok
}

type undecryptableRequests struct {
	mu                        sync.Mutex
	stopped, running, restore bool
	overflow                  bool
	wait                      sync.WaitGroup
	jobs                      map[string]undecryptableRequest
	refused                   map[string]struct{}
	wake                      chan struct{}
	tokens                    float64
	refilled                  time.Time
	swept                     time.Time
}
type undecryptableRequest struct {
	client                         *whatsmeow.Client
	info                           types.MessageInfo
	chat                           string
	ready, expires, queued, sentAt time.Time
	limited                        bool
}

const (
	undecryptableRequestCapacity = 256
	undecryptableRequestBurst    = 5
	undecryptableRequestsPerHour = 20
	undecryptableRequestLifetime = 4 * time.Hour
	undecryptableRequestTimeout  = 10 * time.Second
)

func (b *Bridge) enqueueUndecryptableForClient(info types.MessageInfo, chat string, countDrop bool, client *whatsmeow.Client, observed time.Time) {
	if b.undecryptableBlocked.Load() || b.operatorLogout.Load() || b.currentClient() != client || b.operatorRetiredClient.Load() == client {
		return
	}
	canonical, err := types.ParseJID(chat)
	if err != nil || !undecryptableConversation(canonical) {
		return
	}
	r := &b.undecryptableRequests
	key := chat + "\x00" + info.ID
	r.mu.Lock()
	_, pending := r.jobs[key]
	stopped := r.stopped
	r.mu.Unlock()
	if pending || stopped || b.ctx.Err() != nil {
		return
	}
	toolAllowed, chatAllowed, policyErr := b.undecryptablePolicyAllowed(canonical, info.Chat)
	if policyErr == nil {
		if !chatAllowed {
			return
		}
		if !toolAllowed {
			b.noteUndecryptablePolicy(key)
			return
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || b.ctx.Err() != nil || !observed.Add(undecryptableRequestLifetime).After(time.Now()) {
		return
	}
	now := time.Now()
	b.expireUndecryptableLocked(now)
	if _, exists := r.jobs[key]; exists {
		return
	}
	if len(r.jobs) >= undecryptableRequestCapacity {
		r.overflow = true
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
	if b.currentClient() != client || b.operatorLogout.Load() {
		return
	}
	r.jobs[key] = undecryptableRequest{client: client, info: info, chat: chat, ready: now.Add(delay), queued: observed, expires: observed.Add(undecryptableRequestLifetime)}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Only retained entry keys need refusal memory. Prune retired keys only when
// that bounded set fills, outside the queue lock and before recording a new key.
func (b *Bridge) noteUndecryptablePolicy(key string) {
	r := &b.undecryptableRequests
	r.mu.Lock()
	if _, seen := r.refused[key]; seen {
		r.mu.Unlock()
		return
	}
	var old []string
	if len(r.refused) >= undecryptableRowLimit {
		for k := range r.refused {
			old = append(old, k)
		}
	}
	r.mu.Unlock()
	var active map[string]bool
	if len(old) > 0 {
		rows, err := b.Store.db.QueryContext(b.ctx, `SELECT id,chat_jid FROM undecryptable_messages`)
		if err != nil {
			b.Store.undecryptableWarning("policy memory read", "", "", err)
			return
		}
		active = make(map[string]bool)
		for rows.Next() {
			var id, chat string
			if err = rows.Scan(&id, &chat); err != nil {
				break
			}
			active[chat+"\x00"+id] = true
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			b.Store.undecryptableWarning("policy memory read", "", "", err)
			return
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range old {
		if !active[k] {
			delete(r.refused, k)
		}
	}
	if _, seen := r.refused[key]; seen {
		return
	}
	if r.refused == nil {
		r.refused = make(map[string]struct{})
	}
	r.refused[key] = struct{}{}
	b.metrics.undecryptableRequests[5].Add(1)
}
func (b *Bridge) expireUndecryptableLocked(now time.Time) {
	for key, job := range b.undecryptableRequests.jobs {
		if !job.expires.After(now) && job.sentAt.IsZero() {
			delete(b.undecryptableRequests.jobs, key)
			b.undecryptableRequests.restore, b.undecryptableRequests.overflow = b.undecryptableRequests.restore || b.undecryptableRequests.overflow, false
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
		if r.swept.IsZero() {
			r.swept = time.Now() // startup already reconciled the store
		}
		r.running = true
		r.wait.Add(1)
		go b.undecryptableRequestLoop()
	}
}
func (b *Bridge) undecryptableRequestLoop() {
	r := &b.undecryptableRequests
	defer r.wait.Done()
	for b.ctx.Err() == nil {
		b.sweepUndecryptable(time.Now())
		if b.undecryptableBlocked.Load() {
			b.clientGate.RLock()
			b.retryBlockedUndecryptableAccount()
			b.clientGate.RUnlock()
		}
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
			if _, pending := r.jobs[key]; pending {
				if done {
					delete(r.jobs, key)
					r.restore, r.overflow = r.restore || r.overflow, false
				} else {
					job.ready = time.Now().Add(30 * time.Second)
					r.jobs[key] = job
				}
			}
			r.mu.Unlock()
			if done || !job.limited || b.undecryptableTokenAvailable() {
				continue
			}
			delay = 30 * time.Second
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

func (b *Bridge) sweepUndecryptable(now time.Time) {
	if b.Store == nil {
		return
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	if now.Sub(r.swept) < 24*time.Hour {
		r.mu.Unlock()
		return
	}
	r.swept = now
	r.mu.Unlock()
	b.undecryptableMu.Lock()
	defer b.undecryptableMu.Unlock()
	if err := b.retryBusy(func() error { return b.Store.reconcileUndecryptable(b.ctx) }); err != nil {
		b.Store.undecryptableWarning("retention sweep", "", "", err)
	} else {
		b.undecryptableRowsKnown = false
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

func (b *Bridge) undecryptablePolicyAllowed(chat, wire types.JID) (toolAllowed, chatAllowed bool, err error) {
	toolAllowed = !b.ReadOnly.enabled && b.Tools.allowsTool("request_history")
	if b.RuntimeDefaults == nil {
		chatAllowed = b.webhookIdentityAllowed(b.Policy.effective(b.ctx), chat, wire)
		return toolAllowed && chatAllowed, chatAllowed, nil
	}
	snapshot, err := b.settingsSnapshot(b.ctx)
	if err != nil {
		b.warnUndecryptable("Undecryptable recovery policy lookup failed; pending requests will retry: %v", err)
		return false, false, err
	}
	chatAllowed = b.webhookIdentityAllowed(snapshot.chats, chat, wire)
	return toolAllowed && chatAllowed && snapshot.policy.allowsTool("request_history"), chatAllowed, nil
}
func (b *Bridge) warnUndecryptable(format string, args ...any) {
	b.settingsWarnMu.Lock()
	defer b.settingsWarnMu.Unlock()
	if time.Since(b.undecryptableWarned) >= time.Minute {
		b.undecryptableWarned = time.Now()
		b.Log.Warnf(format, args...)
	}
}

// The callback or worker caller holds the client gate.
func (b *Bridge) retryBlockedUndecryptableAccount() {
	if !b.undecryptableBlocked.Load() || b.operatorLogout.Load() || b.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, 2*time.Second)
	defer cancel()
	if err := b.clearUndecryptableAccount(ctx); err != nil {
		b.warnUndecryptable("Undecryptable account cleanup still pending: %v", err)
	}
}
func (b *Bridge) requestUndecryptable(job *undecryptableRequest) bool {
	if b.undecryptableBlocked.Load() {
		return true
	}
	if job.client == nil {
		job.client = b.currentClient()
	}
	if b.operatorLogout.Load() || b.currentClient() != job.client || b.operatorRetiredClient.Load() == job.client {
		return true
	}
	if job.sentAt.IsZero() && !b.undecryptableTokenAvailable() {
		b.limitUndecryptable(job)
		return false
	}
	ready := b.undecryptableReady()
	b.clientGate.RLock()
	defer b.clientGate.RUnlock()
	if b.undecryptableBlocked.Load() {
		return true
	}
	if b.operatorLogout.Load() || b.currentClient() != job.client || b.operatorRetiredClient.Load() == job.client {
		return true
	}
	if !job.sentAt.IsZero() {
		return b.recordUndecryptableRequest(job)
	}
	chat, err := types.ParseJID(job.chat)
	if err != nil || b.ctx.Err() != nil {
		return true
	}
	toolAllowed, chatAllowed, policyErr := b.undecryptablePolicyAllowed(chat, job.info.Chat)
	if policyErr != nil {
		return false
	}
	if !chatAllowed {
		return true
	}
	if !toolAllowed {
		b.noteUndecryptablePolicy(job.chat + "\x00" + job.info.ID)
		return true
	}
	var requested any
	var eligible bool
	var wireChat, wireSender string
	entry := undecryptableEntry{id: job.info.ID, chat: job.chat}
	err = b.Store.db.QueryRowContext(b.ctx, `SELECT requested_at,rerequest,wire_chat,wire_sender,sender,sender_server,is_from_me FROM undecryptable_messages WHERE id=? AND chat_jid=? AND recovered_at IS NULL`, job.info.ID, job.chat).Scan(&requested, &eligible, &wireChat, &wireSender, &entry.sender, &entry.server, &entry.own)
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err != nil {
		return false
	}
	if requested != nil || !eligible {
		return true
	}
	info, valid := undecryptableWireInfo(job.info, wireChat, wireSender)
	if !valid {
		b.Log.Warnf("Undecryptable recovery skipped invalid wire identity for %s in %s", job.info.ID, job.chat)
		return true
	}
	reader := &undecryptableReader{store: b.Store, ctx: b.ctx, aliases: map[string]string{job.chat: b.undecryptableAlias(b.ctx, chat, info.Chat)}}
	recovered, err := reader.realMessageExists(entry)
	if err != nil {
		b.Store.undecryptableWarning("original read", info.ID, job.chat, err)
		return false
	}
	if recovered {
		reader.markRecovered(entry)
		return true
	}
	if !ready || !b.undecryptableReady() {
		return false
	}
	r := &b.undecryptableRequests
	r.mu.Lock()
	allowed := r.tokens >= 1
	if allowed {
		r.tokens--
	}
	r.mu.Unlock()
	if !allowed {
		b.limitUndecryptable(job)
		return false
	}
	ctx, cancel := context.WithTimeout(b.ctx, undecryptableRequestTimeout)
	defer cancel()
	if b.operatorLogout.Load() || b.currentClient() != job.client || b.operatorRetiredClient.Load() == job.client {
		return true
	}
	if !b.undecryptableReady() {
		return false
	}
	info.IsFromMe = entry.own
	job.info = info
	send := b.UnavailableRequest
	if send == nil {
		send = func(ctx context.Context, info types.MessageInfo) error {
			client := job.client
			_, err := client.SendPeerMessage(ctx, client.BuildUnavailableMessageRequest(info.Chat, info.Sender, info.ID))
			return err
		}
	}
	if err := send(ctx, info); err != nil {
		b.metrics.undecryptableRequests[1].Add(1)
		return false
	}
	b.metrics.undecryptableRequests[0].Add(1)
	job.sentAt = time.Now()
	return b.recordUndecryptableRequest(job)
}

func (b *Bridge) undecryptableTokenAvailable() bool {
	r := &b.undecryptableRequests
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.refilled.IsZero() {
		r.tokens = undecryptableRequestBurst
	} else {
		r.tokens = min(undecryptableRequestBurst, r.tokens+now.Sub(r.refilled).Hours()*undecryptableRequestsPerHour)
	}
	r.refilled = now
	return r.tokens >= 1
}

func (b *Bridge) limitUndecryptable(job *undecryptableRequest) {
	if !job.limited {
		job.limited = true
		b.metrics.undecryptableRequests[2].Add(1)
	}
}

// Both fresh and restored jobs use the persisted wire key, never a reconstructed
// canonical sender. Empty namespaces from older entries are not requestable.
func undecryptableWireInfo(info types.MessageInfo, chatRaw, senderRaw string) (types.MessageInfo, bool) {
	chat, chatErr := types.ParseJID(chatRaw)
	sender, senderErr := types.ParseJID(senderRaw)
	if chatErr != nil || senderErr != nil || !undecryptableConversation(chat) || sender.User == "" || sender.Server == "" {
		return types.MessageInfo{}, false
	}
	info.Chat, info.Sender = chat, sender
	return info, true
}
func (b *Bridge) recordUndecryptableRequest(job *undecryptableRequest) bool {
	_, err := b.Store.db.ExecContext(context.WithoutCancel(b.ctx), `UPDATE undecryptable_messages SET requested_at=? WHERE id=? AND chat_jid=? AND wire_chat=? AND wire_sender=? AND is_from_me=? AND requested_at IS NULL`, dbTime(job.sentAt), job.info.ID, job.chat, job.info.Chat.String(), job.info.Sender.String(), job.info.IsFromMe)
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
	if b.undecryptableBlocked.Load() {
		return
	}
	client := b.currentClient()
	const page = 256
	for offset := 0; b.ctx.Err() == nil; offset += page {
		rows, err := b.Store.db.QueryContext(b.ctx, `SELECT id,chat_jid,wire_chat,wire_sender,timestamp,is_from_me,observed_at FROM undecryptable_messages WHERE rerequest=1 AND requested_at IS NULL AND recovered_at IS NULL AND observed_at>=? ORDER BY observed_at,chat_jid,id LIMIT ? OFFSET ?`, dbTime(time.Now().Add(-undecryptableRequestLifetime)), page, offset)
		if err != nil {
			b.Log.Warnf("Undecryptable restore failed: %v", err)
			return
		}
		type restoredEntry struct {
			info     types.MessageInfo
			chat     string
			observed time.Time
		}
		batch := make([]restoredEntry, 0, page)
		read := 0
		for rows.Next() {
			var info types.MessageInfo
			var chat, wireChat, wireSender string
			var stamp, observed any
			if err = rows.Scan(&info.ID, &chat, &wireChat, &wireSender, &stamp, &info.IsFromMe, &observed); err != nil {
				break
			}
			read++
			info.Timestamp = anchorTime(stamp)
			if wire, valid := undecryptableWireInfo(info, wireChat, wireSender); valid {
				batch = append(batch, restoredEntry{wire, chat, anchorTime(observed)})
			}
		}
		if err == nil {
			err = rows.Err()
		}
		_ = rows.Close()
		if err != nil {
			b.Log.Warnf("Undecryptable restore read failed: %v", err)
			return
		}
		for _, entry := range batch {
			r := &b.undecryptableRequests
			r.mu.Lock()
			full := len(r.jobs) >= undecryptableRequestCapacity
			if full {
				r.overflow = true
			}
			r.mu.Unlock()
			if full {
				return
			}
			b.enqueueUndecryptableForClient(entry.info, entry.chat, false, client, entry.observed)
		}
		if read < page {
			return
		}
	}
}

func (b *Bridge) resetUndecryptableRequests() {
	r := &b.undecryptableRequests
	r.mu.Lock()
	clear(r.jobs)
	r.restore = false
	r.overflow = false
	r.mu.Unlock()
	if b.origTimes != nil {
		b.origTimes.mu.Lock()
		clear(b.origTimes.m)
		clear(b.origTimes.sources)
		b.origTimes.mu.Unlock()
	}
}
func (b *Bridge) clearUndecryptableAccount(ctx context.Context) error {
	b.undecryptableBlocked.Store(true)
	b.undecryptableMu.Lock()
	defer b.undecryptableMu.Unlock()
	b.resetUndecryptableRequests()
	if b.Store == nil {
		return nil
	}
	err := b.retryBusy(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := b.Store.db.ExecContext(ctx, `DELETE FROM undecryptable_messages`)
		return err
	})
	if err == nil {
		b.undecryptableRows = 0
		b.undecryptableRowsKnown = true
		b.undecryptableBlocked.Store(false)
		r := &b.undecryptableRequests
		r.mu.Lock()
		clear(r.refused)
		r.mu.Unlock()
	}
	return err
}
