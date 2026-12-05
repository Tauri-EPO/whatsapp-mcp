package main

// Batched writes for history sync.
//
// A pair-time backfill stores tens of thousands of rows. One db.Exec per row
// means one implicit transaction and one fsync per message (plus the FTS
// triggers); prepared inserts in bounded history chunks amortize fsyncs
// without holding the write lock for an entire conversation.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// storedMessage names one archive snapshot, including its two distinct hashes.
// Empty Mentions preserves an existing value; media and location remain atomic.
type storedMessage struct {
	ID, ChatJID, Sender, Content        string
	Timestamp                           time.Time
	IsFromMe                            bool
	MediaType, Filename, URL            string
	MediaKey, FileSHA256, FileEncSHA256 []byte
	FileLength                          any
	ForwardingScore                     *uint32
	QuotedMessageID                     string
	Media                               messageMediaOptions
	Mentions                            string
	EditAuthorAlias                     string // verified outside the writer, never inferred from digits
	PendingChatAlias                    string // verified alternative DM chat for pending metadata, prepared before the writer
	PendingPreparation                  *pendingMetadataPreparation
	HistoryReplay                       bool // history preserves complete stored snapshots with another locator
}

// sqlExecer is satisfied by *sql.DB and *sql.Tx.
type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Replace a snapshot only with complete incoming credentials or when the old
// row has no media fields yet. Partial replays must not combine different keys
// and hashes. A history replay preserves a complete stored snapshot when its
// locator differs or is omitted, but can repair an incomplete snapshot atomically.
// Stored completeness mirrors mediaComplete, including unencrypted newsletters;
// file length is deliberately excluded because an empty file is complete.
const replaceMediaSQL = `((:complete_media AND NOT (:history_replay AND COALESCE(messages.direct_path, '') <> ''
	AND COALESCE(length(messages.file_sha256), 0) > 0
	AND ((COALESCE(length(messages.media_key), 0) > 0 AND COALESCE(length(messages.file_enc_sha256), 0) > 0)
		OR (substr(messages.chat_jid, -11) = '@newsletter'
			AND COALESCE(length(messages.media_key), 0) = 0 AND COALESCE(length(messages.file_enc_sha256), 0) = 0))
	AND excluded.direct_path IS NOT messages.direct_path)) OR (
	COALESCE(messages.url, '') = '' AND COALESCE(messages.direct_path, '') = ''
	AND COALESCE(length(messages.media_key), 0) = 0
	AND COALESCE(length(messages.file_sha256), 0) = 0
	AND COALESCE(length(messages.file_enc_sha256), 0) = 0
	AND COALESCE(messages.file_length, 0) = 0))`

// CASE avoids JSON functions on corrupt stored text. Only an object with the
// field types the Go decoder accepts can be merged into a new snapshot.
const validPresentationSQL = `(CASE
	WHEN length(messages.media_presentation) > 4096 THEN 0
	WHEN NOT json_valid(messages.media_presentation) THEN 0
	ELSE json_type(messages.media_presentation) = 'object'
	AND COALESCE(json_type(messages.media_presentation, '$.sha256'), 'null') IN ('text', 'null')
	AND COALESCE(json_type(messages.media_presentation, '$.mime'), 'null') IN ('text', 'null')
	AND COALESCE(json_type(messages.media_presentation, '$.name'), 'null') IN ('text', 'null')
	AND COALESCE(json_type(messages.media_presentation, '$.title'), 'null') IN ('text', 'null')
	AND COALESCE(json_type(messages.media_presentation, '$.ptt'), 'null') IN ('true', 'false', 'null')
	AND COALESCE(json_type(messages.media_presentation, '$.animated'), 'null') IN ('true', 'false', 'null')
	AND (COALESCE(json_type(messages.media_presentation, '$.seconds'), 'null') = 'null'
		OR (json_type(messages.media_presentation, '$.seconds') = 'integer' AND json_extract(messages.media_presentation, '$.seconds') BETWEEN 0 AND 86400))
	AND (COALESCE(json_type(messages.media_presentation, '$.waveform'), 'null') = 'null'
		OR (json_type(messages.media_presentation, '$.waveform') = 'text' AND length(json_extract(messages.media_presentation, '$.waveform')) = 88
			AND substr(json_extract(messages.media_presentation, '$.waveform'), -2) = '=='
			AND json_extract(messages.media_presentation, '$.waveform') NOT GLOB '*[^A-Za-z0-9+/=]*'))
	END)`

// A text write does not turn a reaction/poll pointer into a text row: blank
// media_type/filename keep their old values. Such a conversion needs an UPDATE.
const insertMessageSQL = `INSERT INTO messages
		(id, chat_jid, sender, sender_server, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, quoted_message_id, direct_path, media_presentation, location, media_retry_chat, media_retry_sender, mentions, forwarding_score)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?)
		ON CONFLICT(id, chat_jid) DO UPDATE SET
			sender = excluded.sender,
			-- Keep a namespace the row already has only while the user part it
			-- describes stays the same; a caller with a different bare sender
			-- and no namespace leaves it unknown rather than mislabelled.
			sender_server = CASE
				WHEN excluded.sender_server IS NOT NULL THEN excluded.sender_server
				WHEN excluded.sender = messages.sender THEN messages.sender_server
			END,
			-- Incomplete media stubs carry no replacement caption. Reaction
			-- removal still writes empty content; complete media may do so too.
			content = CASE WHEN messages.message_edit_timestamp > 0 THEN messages.content
				WHEN NOT :complete_media AND excluded.content = '' AND messages.media_type IN
				('image', 'video', 'audio', 'document', 'sticker')
				THEN messages.content ELSE excluded.content END,
			-- The timestamp also names the cached file. Move it with the
			-- snapshot when a row can accept its first partial credentials.
			timestamp = CASE WHEN messages.media_type = 'undecryptable' AND messages.timestamp < excluded.timestamp THEN messages.timestamp
				WHEN NOT ` + replaceMediaSQL + ` AND messages.media_type IN
				('image', 'video', 'audio', 'document', 'sticker')
				THEN messages.timestamp ELSE excluded.timestamp END,
			is_from_me = excluded.is_from_me,
			media_type = CASE WHEN messages.media_type = 'undecryptable' THEN excluded.media_type
				WHEN ` + replaceMediaSQL + ` THEN COALESCE(NULLIF(excluded.media_type, ''), messages.media_type) ELSE messages.media_type END,
			filename = CASE WHEN ` + replaceMediaSQL + ` THEN CASE
				WHEN excluded.media_type = 'document' AND :complete_media AND excluded.file_sha256 IS NOT messages.file_sha256
				THEN excluded.filename ELSE COALESCE(NULLIF(excluded.filename, ''), messages.filename) END ELSE messages.filename END,
			url = CASE WHEN ` + replaceMediaSQL + ` THEN excluded.url ELSE messages.url END,
			direct_path = CASE WHEN ` + replaceMediaSQL + ` THEN excluded.direct_path ELSE messages.direct_path END,
			media_retry_chat = COALESCE(messages.media_retry_chat, excluded.media_retry_chat),
			media_retry_sender = COALESCE(messages.media_retry_sender, excluded.media_retry_sender),
			media_key = CASE WHEN ` + replaceMediaSQL + ` THEN excluded.media_key ELSE messages.media_key END,
			file_sha256 = CASE WHEN ` + replaceMediaSQL + ` THEN excluded.file_sha256 ELSE messages.file_sha256 END,
			file_enc_sha256 = CASE WHEN ` + replaceMediaSQL + ` THEN excluded.file_enc_sha256 ELSE messages.file_enc_sha256 END,
			file_length = CASE WHEN ` + replaceMediaSQL + ` THEN CASE WHEN excluded.file_length IS NULL AND excluded.file_sha256 = messages.file_sha256 THEN messages.file_length ELSE excluded.file_length END ELSE messages.file_length END,
			-- Presentation belongs to the same snapshot. A same-file replay
			-- can add fields; missing metadata must not erase its old fields.
			media_presentation = CASE WHEN ` + replaceMediaSQL + ` THEN CASE
				WHEN excluded.file_sha256 = messages.file_sha256 AND ` + validPresentationSQL + ` THEN CASE
					WHEN excluded.media_presentation IS NULL THEN messages.media_presentation
					WHEN json_extract(messages.media_presentation, '$.sha256') = json_extract(excluded.media_presentation, '$.sha256')
					THEN json_patch(messages.media_presentation, excluded.media_presentation)
					ELSE excluded.media_presentation END
				ELSE excluded.media_presentation END ELSE messages.media_presentation END,
			forwarding_score = COALESCE(excluded.forwarding_score, messages.forwarding_score),
			quoted_message_id = COALESCE(excluded.quoted_message_id, messages.quoted_message_id),
			-- History is newest-first: an initial sample replayed after a later
			-- same-key sample supplies the original metadata, not an older position.
			location = CASE WHEN excluded.media_type = 'location' AND messages.media_type = 'location'
				AND CASE WHEN json_valid(messages.location) AND json_valid(excluded.location)
					THEN json_extract(messages.location, '$.live') = 1
					AND json_extract(excluded.location, '$.live') = 1
					AND json_extract(messages.location, '$.sequence') > COALESCE(json_extract(excluded.location, '$.sequence'), 0) ELSE 0 END
				THEN json_patch(excluded.location, json_object(
					'latitude', COALESCE(json_extract(messages.location, '$.latitude'), json_extract(excluded.location, '$.latitude')),
					'longitude', COALESCE(json_extract(messages.location, '$.longitude'), json_extract(excluded.location, '$.longitude')),
					'accuracy_meters', COALESCE(json_extract(messages.location, '$.accuracy_meters'), json_extract(excluded.location, '$.accuracy_meters')),
					'speed_mps', COALESCE(json_extract(messages.location, '$.speed_mps'), json_extract(excluded.location, '$.speed_mps')),
					'bearing_degrees', COALESCE(json_extract(messages.location, '$.bearing_degrees'), json_extract(excluded.location, '$.bearing_degrees')),
					'sequence', json_extract(messages.location, '$.sequence'),
					'time_offset_seconds', json_extract(messages.location, '$.time_offset_seconds')))
				ELSE COALESCE(excluded.location, messages.location) END,
			mentions = CASE WHEN messages.message_edit_timestamp > 0 THEN messages.mentions
				ELSE COALESCE(excluded.mentions, messages.mentions) END`

// messageBatch groups message writes in one transaction. Obtain one through
// MessageStore.Batch; it is not safe for concurrent use.
type messageBatch struct {
	store            *MessageStore
	tx               *contextTransaction
	ctx              context.Context
	stmt             *sql.Stmt
	failure          error // first failed write; never issue more SQL after a possible rollback
	pendingChecked   bool
	pendingActive    bool
	receiptsActive   bool
	metadataPrepared map[pendingOriginalKey]bool
	historyReplay    bool
	markersChecked   bool
	markersActive    bool
}

type pendingOriginalKey struct {
	id  string
	own bool
}

// Batch runs fn inside a transaction with a prepared message insert and
// commits when fn and every write succeed (rolls back otherwise).
func (store *MessageStore) Batch(fn func(b *messageBatch) error) error {
	return store.BatchContext(context.Background(), fn)
}

// BatchContext retains the normal transaction/replay contract while allowing
// peer imports to cancel connection waits and every statement on shutdown.
func (store *MessageStore) BatchContext(ctx context.Context, fn func(b *messageBatch) error) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin batch: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, insertMessageSQL)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("prepare batch insert: %w", err)
	}
	b := &messageBatch{store: store, tx: &contextTransaction{Tx: tx, ctx: ctx}, ctx: ctx, stmt: stmt}
	err = fn(b)
	if err == nil {
		err = b.failure
	}
	if err != nil {
		_ = stmt.Close()
		_ = tx.Rollback()
		return err
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit batch: %w", err)
	}
	return nil
}

type contextTransaction struct {
	*sql.Tx
	ctx context.Context
}

func (tx *contextTransaction) Exec(query string, args ...any) (sql.Result, error) {
	return tx.ExecContext(tx.ctx, query, args...)
}

func (tx *contextTransaction) QueryRow(query string, args ...any) *sql.Row {
	return tx.QueryRowContext(tx.ctx, query, args...)
}

type contextExecer struct {
	db  *sql.DB
	ctx context.Context
}

func (ex contextExecer) Exec(query string, args ...any) (sql.Result, error) {
	return ex.db.ExecContext(ex.ctx, query, args...)
}

// SQLite can roll back a transaction on a write error without invalidating
// the driver Tx. Remember it so ignored side-table errors cannot turn later
// statements into autocommits; Batch also refuses to commit after such an error.
func (b *messageBatch) write(fn func() error) error {
	if b.failure == nil {
		b.failure = fn()
	}
	return b.failure
}

// StoreMessage is MessageStore.StoreMessage inside the batch.
func (b *messageBatch) StoreMessage(message storedMessage) error {
	if message.Content == "" && message.MediaType == "" {
		return nil
	}
	message.HistoryReplay = b.historyReplay
	return b.write(func() error {
		stamp, err := b.markerTime(message.ChatJID, message.ID, message.Timestamp, message.PendingChatAlias)
		if err != nil {
			return err
		}
		message.Timestamp = stamp
		key := pendingOriginalKey{id: message.ID, own: message.IsFromMe}
		if prepared := message.PendingPreparation; prepared != nil && !b.metadataPrepared[key] {
			var current string
			if err := b.tx.QueryRow(pendingEditIdentitiesSQL, message.ID, message.IsFromMe, prepared.readAt).Scan(&current); err != nil {
				return err
			}
			if current != prepared.identities {
				return errPendingMetadataPreparationChanged
			}
			if b.metadataPrepared == nil {
				b.metadataPrepared = make(map[pendingOriginalKey]bool)
			}
			b.metadataPrepared[key] = true // later same-key rows see only this batch's effects
		}
		_, err = b.stmt.ExecContext(b.ctx, messageArgs(message)...)
		if err != nil {
			return err
		}
		if message.MediaType == "undecryptable" {
			b.markersActive = true
		}
		if b.markersActive && message.PendingChatAlias != "" && message.PendingChatAlias != message.ChatJID {
			// A twin marker is diagnostic state, not a removed archive message.
			if _, err := b.tx.Exec(`DELETE FROM messages WHERE chat_jid = ? AND id = ? AND media_type = 'undecryptable'`, message.PendingChatAlias, message.ID); err != nil {
				return err
			}
			if err := clearMarkerOnlyChat(b.tx, message.PendingChatAlias); err != nil {
				return err
			}
		}
		now := b.store.pendingMetadataNow()
		if !b.pendingChecked {
			if err := prunePendingEdits(b.tx, now); err != nil {
				return err
			}
			if err := b.tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pending_edits)").Scan(&b.pendingActive); err != nil {
				return err
			}
			if err := prunePendingReceipts(b.tx, now); err != nil {
				return err
			}
			if err := b.tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pending_receipts)").Scan(&b.receiptsActive); err != nil {
				return err
			}
			b.pendingChecked = true
		}
		if b.pendingActive {
			if err := consumePendingEdits(b.tx, message, now); err != nil {
				return err
			}
		}
		if b.receiptsActive {
			return consumePendingReceipts(b.tx, message, now)
		}
		return nil // Without pending metadata or markers, only the row upsert runs per message.
	})
}

func (b *messageBatch) markerTime(chat, id string, incoming time.Time, aliases ...string) (time.Time, error) {
	if !b.markersChecked {
		if err := b.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE media_type='undecryptable')`).Scan(&b.markersActive); err != nil {
			return incoming, err
		}
		b.markersChecked = true
	}
	if !b.markersActive {
		return incoming, nil
	}
	return markerTimestamp(b.tx, chat, id, incoming, aliases...)
}

// A phone replay can normalize a formerly unmapped LID to the phone chat.
// Repair an existing twin after the canonical chunk commits. An optional alias
// failure must never roll back that chunk. Never create an alias or consume edits.
func (store *MessageStore) repairHistoryMediaAlias(ctx context.Context, message storedMessage, alias string, logger waLog.Logger) {
	if alias == "" || alias == message.ChatJID || message.Media.directPath == "" ||
		!mediaComplete(message.ChatJID, message.URL, message.Media.directPath, message.MediaKey, message.FileSHA256, message.FileEncSHA256) {
		return
	}
	err := store.BatchContext(ctx, func(b *messageBatch) error {
		var rawTS any
		err := b.tx.QueryRow(`SELECT COALESCE(CASE WHEN sender_server IS NULL THEN sender
			ELSE sender || '@' || sender_server END, ''), COALESCE(content, ''), timestamp,
			COALESCE(quoted_message_id, ''), COALESCE(mentions, '')
			FROM messages WHERE id = ? AND chat_jid = ? AND is_from_me = ?
			AND media_type IN ('image', 'video', 'audio', 'document', 'sticker')`,
			message.ID, alias, message.IsFromMe).Scan(&message.Sender, &message.Content, &rawTS, &message.QuotedMessageID, &message.Mentions)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		message.ChatJID = alias
		message.Timestamp = anchorTime(rawTS)
		if message.Timestamp.IsZero() {
			return fmt.Errorf("stored media alias has an unreadable timestamp")
		}
		// Reuse #695's atomic snapshot replacement/preservation rules.
		message.HistoryReplay = true
		_, err = b.stmt.ExecContext(b.ctx, messageArgs(message)...)
		return err
	})
	if err != nil {
		logger.Warnf("Failed optional history media alias repair for %s in %s: %v", message.ID, alias, err)
	}
}

// One bounded discovery read per committed chunk, scoped to the verified twin.
func (store *MessageStore) historyMediaAliasExists(ctx context.Context, alias string, media []storedMessage) (bool, error) {
	args := make([]any, 1, len(media)+1)
	args[0] = alias
	for _, message := range media {
		args = append(args, message.ID)
	}
	var found bool
	// Only placeholder count enters SQL; all chat/message values are bound.
	query := `SELECT EXISTS(SELECT 1 FROM messages WHERE chat_jid = ? AND media_type
		IN ('image', 'video', 'audio', 'document', 'sticker') AND id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(media)), ",") + `))`
	err := store.db.QueryRowContext(ctx, query, args...).Scan(&found)
	return found, err
}

// MarkViewOnce is MessageStore.MarkViewOnce inside the batch.
func (b *messageBatch) MarkViewOnce(messageID, chatJID string) error {
	return b.write(func() error { return markViewOnceWith(b.tx, messageID, chatJID) })
}

// StorePoll is MessageStore.StorePoll inside the batch.
func (b *messageBatch) StorePoll(messageID, chatJID string, p *pollCreation, createdAt time.Time) error {
	return b.write(func() error { return storePollWith(b.tx, messageID, chatJID, p, createdAt) })
}

// messageArgs builds the bound parameters for insertMessageSQL. An empty
// quoted_message_id is stored as NULL so the COALESCE in the upsert keeps a
// previously stored ID; the sender is split into its user part and its
// namespace the same way (splitSenderJID, sender_namespace.go), so a caller
// that only has the bare user part does not erase a namespace already stored.
// The timestamp goes in through dbTime (store_time.go) so every row carries
// the same UTC spelling. The optional direct path is inserted atomically with
// the credentials and recipient-visible presentation; an omitted/empty path
// becomes NULL for URL-only snapshots.
// On a complete live write, omitting the optional path clears direct_path.
// History replays preserve an existing path and its matching credentials;
// incomplete writes keep the previous snapshot, including its path.
func messageArgs(m storedMessage) []any {
	length := m.FileLength
	switch m.MediaType {
	case "image", "video", "audio", "document", "sticker":
		if value, ok := length.(uint64); ok {
			length = storedMediaLength(value)
		}
	default:
		length = nil
	}
	var quote, path, mentions any
	if m.QuotedMessageID != "" {
		quote = m.QuotedMessageID
	}
	if m.Media.directPath != "" {
		path = m.Media.directPath
	}
	if m.Mentions != "" {
		mentions = m.Mentions
	}
	// A group fallback is not an attributed delivery participant.
	retrySender := m.Media.retrySender
	if wire, err := types.ParseJID(retrySender); err != nil ||
		(wire.Server != types.DefaultUserServer && wire.Server != types.HiddenUserServer) {
		retrySender = ""
	}
	sender, server := splitSenderJID(m.Sender)
	return []any{m.ID, m.ChatJID, sender, server, m.Content, dbTime(m.Timestamp), m.IsFromMe,
		m.MediaType, m.Filename, m.URL, m.MediaKey, m.FileSHA256, m.FileEncSHA256, length, quote,
		path, m.Media.presentation.forFile(m.MediaType, m.FileSHA256).column(), m.Media.location.column(), m.Media.retryChat, retrySender, mentions, m.ForwardingScore,
		sql.Named("complete_media", mediaComplete(m.ChatJID, m.URL, m.Media.directPath, m.MediaKey, m.FileSHA256, m.FileEncSHA256)),
		sql.Named("history_replay", m.HistoryReplay)}
}
