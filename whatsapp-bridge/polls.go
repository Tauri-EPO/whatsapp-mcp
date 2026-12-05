package main

// Native WhatsApp polls.
//
// A poll is two message kinds: PollCreationMessage (question + options,
// several proto versions) and PollUpdateMessage (a vote, encrypted with the
// poll's key; whatsmeow keeps the key in its message-secret store when it
// sees the creation and DecryptPollVote turns the update back into option
// hashes). Options are identified by SHA-256 of their text, so the bridge
// keeps the option list per poll to map votes back to names.
//
// Storage:
//   - messages: the creation is a normal row (media_type "poll", content
//     "📊 <question> — options: a | b | c") so it shows up in list_messages
//     and search; each vote is a row with media_type "poll_vote", content
//     "🗳️ <options>" and filename = the poll's message ID (same convention
//     as reactions).
//   - polls / poll_votes: structured copies used by /api/poll to tally
//     results. One row per voter per poll (latest vote wins). A vote whose
//     payload could not be decrypted is kept with selected_json NULL so
//     /api/poll can report undecodable_votes instead of silently
//     under-counting (issue #59).
//   - outbound creation is POST /api/poll/send (poll_send.go), which stores
//     both rows itself because this client's own sends are not echoed back.
//
// Polls created before the bridge ran: whatsmeow persists message secrets
// delivered by history sync (storeHistoricalMessageSecrets), so votes for
// any poll the phone included in the sync decode normally. Votes cast
// while the bridge was down arrive in the same sync as PollUpdateMessage
// rows and are decoded after the conversation is stored (the poll row must
// exist first, and whatsmeow writes the secrets asynchronously, hence the
// short retry). Only polls the phone never synced stay undecodable.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const pollsSchema = `
	CREATE TABLE IF NOT EXISTS polls (
		message_id TEXT,
		chat_jid TEXT,
		question TEXT,
		options_json TEXT,
		selectable_count INTEGER,
		created_at TIMESTAMP,
		PRIMARY KEY (message_id, chat_jid)
	);
	CREATE TABLE IF NOT EXISTS poll_votes (
		poll_message_id TEXT,
		chat_jid TEXT,
		voter TEXT,
		selected_json TEXT,
		voted_at TIMESTAMP,
		PRIMARY KEY (poll_message_id, chat_jid, voter)
	);
`

// pollCreation is the version-independent view of a poll creation message.
type pollCreation struct {
	Question        string
	Options         []string
	SelectableCount int
}

// extractPollCreation returns the poll if msg carries one (any proto version).
func extractPollCreation(msg *waE2E.Message) *pollCreation {
	if msg == nil {
		return nil
	}
	var pc *waE2E.PollCreationMessage
	for _, candidate := range []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(), msg.GetPollCreationMessageV2(), msg.GetPollCreationMessageV3(),
		msg.GetPollCreationMessageV5(), msg.GetPollCreationMessageV6(),
	} {
		if candidate != nil {
			pc = candidate
			break
		}
	}
	if pc == nil {
		return nil
	}
	p := &pollCreation{Question: strings.TrimSpace(pc.GetName()), SelectableCount: int(pc.GetSelectableOptionsCount())}
	for _, opt := range pc.GetOptions() {
		if name := strings.TrimSpace(opt.GetOptionName()); name != "" {
			p.Options = append(p.Options, name)
		}
	}
	return p
}

// pollContent renders the creation as message text.
func pollContent(p *pollCreation) string {
	return fmt.Sprintf("📊 %s — options: %s", p.Question, strings.Join(p.Options, " | "))
}

func (store *MessageStore) StorePoll(messageID, chatJID string, p *pollCreation, createdAt time.Time) error {
	return storePollWith(store.db, messageID, chatJID, p, createdAt)
}

func storePollWith(ex sqlExecer, messageID, chatJID string, p *pollCreation, createdAt time.Time) error {
	opts, err := json.Marshal(p.Options)
	if err != nil {
		return err
	}
	_, err = ex.Exec(`INSERT INTO polls (message_id, chat_jid, question, options_json, selectable_count, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id, chat_jid) DO UPDATE SET question = excluded.question, options_json = excluded.options_json,
			selectable_count = excluded.selectable_count`,
		messageID, chatJID, p.Question, string(opts), p.SelectableCount, dbTime(createdAt))
	return err
}

func (store *MessageStore) GetPoll(messageID, chatJID string) (*pollCreation, error) {
	var question, optsJSON string
	var selectable int
	err := store.db.QueryRow(`SELECT question, options_json, selectable_count FROM polls WHERE message_id = ? AND chat_jid = ?`,
		messageID, chatJID).Scan(&question, &optsJSON, &selectable)
	if err != nil {
		return nil, err
	}
	p := &pollCreation{Question: question, SelectableCount: selectable}
	if err := json.Unmarshal([]byte(optsJSON), &p.Options); err != nil {
		return nil, err
	}
	return p, nil
}

func (store *MessageStore) StorePollVote(pollMessageID, chatJID, voter string, selected []string, votedAt time.Time) error {
	sel, err := json.Marshal(selected)
	if err != nil {
		return err
	}
	return store.upsertPollVote(pollMessageID, chatJID, voter, sql.NullString{String: string(sel), Valid: true}, votedAt)
}

// StoreUndecodablePollVote records that voter cast a vote we could not
// decrypt (selected_json NULL). A later decodable vote from the same voter
// replaces it.
func (store *MessageStore) StoreUndecodablePollVote(pollMessageID, chatJID, voter string, votedAt time.Time) error {
	return store.upsertPollVote(pollMessageID, chatJID, voter, sql.NullString{}, votedAt)
}

func (store *MessageStore) upsertPollVote(pollMessageID, chatJID, voter string, selected sql.NullString, votedAt time.Time) error {
	_, err := store.db.Exec(`INSERT INTO poll_votes (poll_message_id, chat_jid, voter, selected_json, voted_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(poll_message_id, chat_jid, voter) DO UPDATE SET selected_json = excluded.selected_json, voted_at = excluded.voted_at
		WHERE excluded.voted_at >= poll_votes.voted_at`,
		pollMessageID, chatJID, voter, selected, dbTime(votedAt))
	return err
}

// optionNamesForHashes maps the SHA-256 option hashes of a vote back to names.
// Unknown hashes are reported as "?<hex-prefix>" rather than dropped so a
// stale option list is visible instead of silently losing votes.
func optionNamesForHashes(options []string, hashes [][]byte) []string {
	byHash := make(map[string]string, len(options))
	for _, name := range options {
		sum := sha256.Sum256([]byte(name))
		byHash[hex.EncodeToString(sum[:])] = name
	}
	out := make([]string, 0, len(hashes))
	for _, h := range hashes {
		key := hex.EncodeToString(h)
		if name, ok := byHash[key]; ok {
			out = append(out, name)
		} else if len(key) >= 8 {
			out = append(out, "?"+key[:8])
		}
	}
	return out
}

// pollVoteDecrypter abstracts whatsmeow's DecryptPollVote for tests.
type pollVoteDecrypter func(ctx context.Context, evt *events.Message) ([][]byte, error)

func whatsmeowPollVoteDecrypter(client *whatsmeow.Client) pollVoteDecrypter {
	return func(ctx context.Context, evt *events.Message) ([][]byte, error) {
		vote, err := client.DecryptPollVote(ctx, evt)
		if err != nil {
			return nil, err
		}
		return vote.GetSelectedOptions(), nil
	}
}

var errNoPollVoteDecrypter = errors.New("no poll vote decrypter configured")

// decodePollVote decrypts a PollUpdateMessage and maps the selection to option
// names. pollID is empty when evt is not a poll vote (or carries no poll key).
func decodePollVote(ctx context.Context, decrypt pollVoteDecrypter, store *MessageStore, evt *events.Message, chatJID string, logger waLog.Logger) (pollID string, names []string, err error) {
	update := evt.Message.GetPollUpdateMessage()
	if update == nil {
		return "", nil, nil
	}
	pollID = update.GetPollCreationMessageKey().GetID()
	if pollID == "" {
		return "", nil, nil
	}
	if decrypt == nil {
		return pollID, nil, errNoPollVoteDecrypter
	}
	hashes, err := decrypt(ctx, evt)
	if err != nil {
		return pollID, nil, err
	}
	poll, err := store.GetPoll(pollID, chatJID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			logger.Warnf("Poll lookup failed for %s: %v", pollID, err)
		}
		return pollID, optionNamesForHashes(nil, hashes), nil
	}
	return pollID, optionNamesForHashes(poll.Options, hashes), nil
}

// pollVoteContent renders a decoded vote as message text.
func pollVoteContent(names []string) string {
	if len(names) == 0 {
		return "🗳️ vote retracted"
	}
	return "🗳️ voted: " + strings.Join(names, ", ")
}

// handlePollVote processes a live PollUpdateMessage event: decrypts it, maps
// the selection to option names and stores the structured vote. Returns
// (handled, pollID, content) — handled=false means evt is not a poll vote;
// an empty content with handled=true means the vote was recorded as
// undecodable and no message row should be written. Both writes go through
// storeLive: what /api/poll reads is retried, counted and named like the
// message row is (store_failures.go).
func (b *Bridge) handlePollVote(ctx context.Context, evt *events.Message, chatJID, sender string, ts time.Time) (handled bool, pollID string, content string) {
	if evt.Message.GetPollUpdateMessage() == nil {
		return false, "", ""
	}
	live := *evt
	live.Info.Timestamp = ts
	b.observeHistoryVote(&historyVoteWork{event: &live, key: historyVoteKey{
		client: b.currentClient(), chat: chatJID, poll: evt.Message.GetPollUpdateMessage().GetPollCreationMessageKey().GetID(), voter: sender,
	}}, false)
	pollID, names, err := decodePollVote(ctx, b.PollVoteDecrypt, b.Store, evt, chatJID, b.Log)
	if pollID == "" {
		return true, "", ""
	}
	if err != nil {
		b.Log.Warnf("Could not decrypt poll vote for %s in %s: %v", pollID, chatJID, err)
		b.storeLive("undecodable vote on poll "+pollID+", message", evt.Info.ID, chatJID, func() error {
			return b.Store.StoreUndecodablePollVote(pollID, chatJID, sender, ts)
		})
		return true, pollID, ""
	}
	b.storeLive("vote on poll "+pollID+", message", evt.Info.ID, chatJID, func() error {
		return b.Store.StorePollVote(pollID, chatJID, sender, names, ts)
	})
	return true, pollID, pollVoteContent(names)
}

// storePollVoteMessage writes the message row for a decoded vote (media_type
// poll_vote, target = the poll's message ID), shared by live and history
// paths. sender is the voter's full resolved JID (see StoreMessage). The error
// is the row's: the caller reports it (store_failures.go), with a retry on the
// live path.
func (store *MessageStore) storePollVoteMessage(id, chatJID, sender, content string, ts time.Time, fromMe bool, pollID string, logger waLog.Logger) error {
	_, err := store.storePollVoteMessageResult(id, chatJID, sender, content, ts, fromMe, pollID, logger)
	return err
}

type historyVoteMarkers struct {
	name string
	read bool
}

type historyVoteJob struct {
	client  *whatsmeow.Client
	chat    types.JID
	chatJID string
	votes   []*waWeb.WebMessageInfo
	markers historyVoteMarkers
}

// Initial attempts follow payload/conversation order outside the SDK callback.
// Missing secrets share one retry budget per payload; releasing the FIFO before
// those waits lets later ready votes proceed while their secrets arrive.
func (b *Bridge) queueHistoryPollVotes(jobs []historyVoteJob) {
	if len(jobs) == 0 {
		return
	}
	b.historyVoteMu.Lock()
	if b.historyVoteStopped || b.ctx.Err() != nil || b.operatorLogout.Load() {
		b.historyVoteMu.Unlock()
		return
	}
	previous, done := b.historyVoteTail, make(chan struct{})
	b.historyVoteTail = done
	b.historyVotes.Add(1)
	b.historyVoteMu.Unlock()
	go func() {
		defer b.historyVotes.Done()
		pending := b.initialHistoryVotePass(previous, done, jobs)
		defer b.releaseHistoryVotes(pending)
		for attempt, delay := range b.HistoryVoteRetryDelays {
			if len(pending) == 0 || !b.sleep(delay) {
				return
			}
			pending = b.storeHistoryVotePass(pending, attempt+1 < len(b.HistoryVoteRetryDelays))
		}
	}()
}

type historyVoteWork struct {
	client     *whatsmeow.Client
	event      *events.Message
	chatJID    string
	sender     types.JID
	markers    historyVoteMarkers
	key        historyVoteKey
	superseded bool // guarded by historyVoteOrderMu
}

type historyVoteKey struct {
	client            *whatsmeow.Client
	chat, poll, voter string
}

// Initial attempts define arrival order at equal timestamps. A pending older
// vote can still become an archive message, but cannot replace a later tally.
func (b *Bridge) observeHistoryVote(vote *historyVoteWork, register bool) {
	b.historyVoteOrderMu.Lock()
	defer b.historyVoteOrderMu.Unlock()
	if previous := b.historyPendingVotes[vote.key]; previous != nil {
		if vote.event.Info.Timestamp.Before(previous.event.Info.Timestamp) {
			vote.superseded = true
		} else {
			previous.superseded = true
			delete(b.historyPendingVotes, vote.key)
		}
	}
	if register && !vote.superseded {
		if b.historyPendingVotes == nil {
			b.historyPendingVotes = make(map[historyVoteKey]*historyVoteWork)
		}
		b.historyPendingVotes[vote.key] = vote
	}
}

func (b *Bridge) releaseHistoryVotes(votes []*historyVoteWork) {
	b.historyVoteOrderMu.Lock()
	defer b.historyVoteOrderMu.Unlock()
	for _, vote := range votes {
		if b.historyPendingVotes[vote.key] == vote {
			delete(b.historyPendingVotes, vote.key)
		}
	}
	if len(b.historyPendingVotes) == 0 {
		b.historyPendingVotes = nil
	}
}

func (b *Bridge) initialHistoryVotePass(previous <-chan struct{}, done chan<- struct{}, jobs []historyVoteJob) []*historyVoteWork {
	defer close(done)
	if previous != nil {
		select {
		case <-previous:
		case <-b.ctx.Done():
			return nil
		}
	}
	b.historyVoteSessionGate.RLock()
	defer b.historyVoteSessionGate.RUnlock()
	if b.operatorLogout.Load() {
		return nil
	}
	var pending []*historyVoteWork
	_, entries := b.Store.undecryptableContext(b.ctx)
	for _, job := range jobs {
		if job.client == nil || b.currentClient() != job.client {
			continue
		}
		for _, web := range job.votes {
			if b.ctx.Err() != nil {
				b.releaseHistoryVotes(pending)
				return nil
			}
			if b.currentClient() != job.client || b.operatorLogout.Load() {
				break
			}
			evt, err := job.client.ParseWebMessage(job.chat, web)
			if err != nil {
				b.Log.Warnf("Could not parse history poll vote %s: %v", web.GetKey().GetID(), err)
				continue
			}
			sender := resolveUserJIDContext(b.ctx, job.client, evt.Info.Sender, types.EmptyJID)
			evt.Info.Timestamp = entries.original(undecryptableMessageKey{id: evt.Info.ID, chat: job.chatJID, alias: receiptChatHint(job.chat, evt.Info.Chat), sender: storedSender(sender), own: evt.Info.IsFromMe}, evt.Info.Timestamp)
			work := &historyVoteWork{client: job.client, event: evt, chatJID: job.chatJID, sender: sender, markers: job.markers,
				key: historyVoteKey{client: job.client, chat: job.chatJID, poll: evt.Message.GetPollUpdateMessage().GetPollCreationMessageKey().GetID(), voter: sender.User}}
			b.observeHistoryVote(work, true)
			pending = append(pending, b.storeHistoryVotePassGated([]*historyVoteWork{work}, len(b.HistoryVoteRetryDelays) > 0)...)
		}
	}
	return pending
}

func (store *MessageStore) storePollVoteMessageResult(id, chatJID, sender, content string, ts time.Time, fromMe bool, pollID string, logger waLog.Logger, markers ...historyVoteMarkers) (consumed bool, err error) {
	ctx, entries := store.undecryptableContext(context.Background())
	entries.point(id)
	ts = entries.original(undecryptableMessageKey{id: id, chat: chatJID, sender: sender, own: fromMe}, ts)
	err = store.BatchContext(ctx, func(batch *messageBatch) error {
		ex := extractedMessage{content: content, mediaType: "poll_vote", filename: pollID, hasLength: true}
		consumed, err = persistMessageResult(batch, id, chatJID, sender, ts, fromMe, ex, false, logger)
		if err != nil || consumed {
			return err
		}
		if err := batch.write(func() error { return setTargetMessageIDWith(batch.tx, id, chatJID, pollID) }); err != nil {
			return err
		}
		if len(markers) > 0 {
			return batch.storeHistoryActivity(chatJID, markers[0].name, map[string]struct{}{id: {}}, markers[0].read)
		}
		return nil
	})
	return consumed, err
}

// defaultHistoryVoteRetryDelays paces retries while whatsmeow is still writing
// the secrets it received in the same history-sync chunk (it stores them
// asynchronously). It is the default of Bridge.HistoryVoteRetryDelays, which is
// what the decode loop reads; a function rather than a package variable so no
// two bridges share the slice and no test can shorten it under a running
// goroutine (issue #382).
func defaultHistoryVoteRetryDelays() []time.Duration {
	return []time.Duration{2 * time.Second, 10 * time.Second}
}

// A pass never sleeps. Missing secrets retain their original order for the
// next shared pass; ready votes persist immediately. A handoff retires queued
// work like a late SDK event; decryption never holds the handoff gate.
func (b *Bridge) storeHistoryVotePass(work []*historyVoteWork, retryMissing bool) []*historyVoteWork {
	b.historyVoteSessionGate.RLock()
	defer b.historyVoteSessionGate.RUnlock()
	return b.storeHistoryVotePassGated(work, retryMissing)
}

func (b *Bridge) storeHistoryVotePassGated(work []*historyVoteWork, retryMissing bool) []*historyVoteWork {
	var pending []*historyVoteWork
	for _, vote := range work {
		client, evt, chatJID := vote.client, vote.event, vote.chatJID
		if b.ctx.Err() != nil || b.operatorLogout.Load() {
			b.releaseHistoryVotes(work)
			return nil
		}
		if b.currentClient() != client {
			b.releaseHistoryVotes([]*historyVoteWork{vote})
			continue
		}
		pollID, names, derr := decodePollVote(b.ctx, b.PollVoteDecrypt, b.Store, evt, chatJID, b.Log)
		if b.ctx.Err() != nil || b.operatorLogout.Load() {
			b.releaseHistoryVotes(work)
			return nil
		}
		if b.currentClient() != client || pollID == "" {
			b.releaseHistoryVotes([]*historyVoteWork{vote})
			continue
		}
		if retryMissing && errors.Is(derr, whatsmeow.ErrOriginalMessageSecretNotFound) {
			pending = append(pending, vote)
			continue
		}
		b.writeHistoryVoteForClient(client, func() {
			b.historyVoteOrderMu.Lock()
			defer b.historyVoteOrderMu.Unlock()
			if b.historyPendingVotes[vote.key] == vote {
				delete(b.historyPendingVotes, vote.key)
			}
			if derr == nil {
				// Decryption finished outside any archive write transaction.
				if !vote.superseded {
					b.storeLive("history vote on poll "+pollID+", message", evt.Info.ID, chatJID, func() error {
						return b.Store.StorePollVote(pollID, chatJID, vote.sender.User, names, evt.Info.Timestamp)
					})
				}
				b.storeLive("history poll vote", evt.Info.ID, chatJID, func() error {
					_, err := b.Store.storePollVoteMessageResult(evt.Info.ID, chatJID, storedSender(vote.sender),
						pollVoteContent(names), evt.Info.Timestamp, evt.Info.IsFromMe, pollID, b.Log, vote.markers)
					return err
				})
			} else {
				b.Log.Warnf("History poll vote %s for %s in %s is undecodable: %v", evt.Info.ID, pollID, chatJID, derr)
				if !vote.superseded {
					b.storeLive("undecodable history vote on poll "+pollID+", message", evt.Info.ID, chatJID, func() error {
						return b.Store.StoreUndecodablePollVote(pollID, chatJID, vote.sender.User, evt.Info.Timestamp)
					})
				}
			}
		})
		b.releaseHistoryVotes([]*historyVoteWork{vote})
	}
	return pending
}

func (b *Bridge) writeHistoryVoteForClient(client *whatsmeow.Client, write func()) bool {
	b.clientGate.RLock()
	defer b.clientGate.RUnlock()
	if b.ctx.Err() != nil || b.currentClient() != client || b.operatorLogout.Load() {
		return false
	}
	write()
	return true
}

// --- /api/poll --------------------------------------------------------------

type PollResultsResponse struct {
	Success         bool   `json:"success"`
	Message         string `json:"message,omitempty"`
	MessageID       string `json:"message_id,omitempty"`
	ChatJID         string `json:"chat_jid,omitempty"`
	Question        string `json:"question,omitempty"`
	SelectableCount int    `json:"selectable_count,omitempty"`
	TotalVoters     int    `json:"total_voters"`
	// UndecodableVotes counts voters whose vote could not be decrypted (the
	// poll's secret was never seen by this bridge). They are excluded from
	// TotalVoters and the option tallies.
	UndecodableVotes int               `json:"undecodable_votes"`
	Options          []PollOptionTally `json:"options"`
	Votes            []PollVoteEntry   `json:"votes"`
}

type PollOptionTally struct {
	Name   string   `json:"name"`
	Count  int      `json:"count"`
	Voters []string `json:"voters"`
}

type PollVoteEntry struct {
	Voter    string    `json:"voter"`
	Selected []string  `json:"selected"`
	VotedAt  time.Time `json:"voted_at"`
}

func (store *MessageStore) PollResults(messageID, chatJID string) (*PollResultsResponse, error) {
	poll, err := store.GetPoll(messageID, chatJID)
	if err != nil {
		return nil, err
	}
	resp := &PollResultsResponse{Success: true, MessageID: messageID, ChatJID: chatJID, Question: poll.Question,
		SelectableCount: poll.SelectableCount, Options: make([]PollOptionTally, 0, len(poll.Options)), Votes: []PollVoteEntry{}}
	tally := map[string]*PollOptionTally{}
	for _, name := range poll.Options {
		resp.Options = append(resp.Options, PollOptionTally{Name: name, Voters: []string{}})
		tally[name] = &resp.Options[len(resp.Options)-1]
	}
	rows, err := store.db.Query(`SELECT voter, selected_json, voted_at FROM poll_votes WHERE poll_message_id = ? AND chat_jid = ? ORDER BY voted_at`, messageID, chatJID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var entry PollVoteEntry
		var selJSON sql.NullString
		if err := rows.Scan(&entry.Voter, &selJSON, &entry.VotedAt); err != nil {
			return nil, err
		}
		if !selJSON.Valid {
			resp.UndecodableVotes++
			continue
		}
		_ = json.Unmarshal([]byte(selJSON.String), &entry.Selected)
		if entry.Selected == nil {
			entry.Selected = []string{}
		}
		resp.Votes = append(resp.Votes, entry)
		if len(entry.Selected) > 0 {
			resp.TotalVoters++
		}
		for _, name := range entry.Selected {
			if t, ok := tally[name]; ok {
				t.Count++
				t.Voters = append(t.Voters, entry.Voter)
			}
		}
	}
	return resp, rows.Err()
}

// handlePollResults serves GET /api/poll?message_id=...&chat_jid=...
func handlePollResults(store *MessageStore, policy chatPolicyResolver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		policy := policy.effective(r.Context())
		w.Header().Set("Content-Type", jsonContentType)
		messageID := strings.TrimSpace(r.URL.Query().Get("message_id"))
		chatJID := strings.TrimSpace(r.URL.Query().Get("chat_jid"))
		if messageID == "" || chatJID == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(PollResultsResponse{Message: "message_id and chat_jid are required", Options: []PollOptionTally{}, Votes: []PollVoteEntry{}})
			return
		}
		chat, ok := authorizeChat(w, policy, chatJID, false)
		if !ok {
			return
		}
		chatJID = chat.String()
		resp, err := store.PollResults(messageID, chatJID)
		if errors.Is(err, sql.ErrNoRows) {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(PollResultsResponse{Message: "no poll with that message_id in this chat", Options: []PollOptionTally{}, Votes: []PollVoteEntry{}})
			return
		}
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(PollResultsResponse{Message: err.Error(), Options: []PollOptionTally{}, Votes: []PollVoteEntry{}})
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}
