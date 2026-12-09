package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

const (
	pendingEditTTL       = 24 * time.Hour
	pendingEditGlobalCap = 1024
	pendingEditChatCap   = 128
	pendingEditSenderCap = 32
	pendingEditMaxBytes  = 64 << 10
)

type pendingMetadataPreparation struct {
	identities string
	readAt     int64
}

type pendingMetadataPreparationError string

func (e pendingMetadataPreparationError) Error() string { return string(e) }

const errPendingMetadataPreparationChanged pendingMetadataPreparationError = "pending edit identities changed before original persistence"

// Only edits require a writer-side identity recheck. Resolve a DM twin once
// when relevant metadata needs it; unrelated messages must not depend on SDK
// availability. Late receipt candidates settle after commit, never by rejecting
// or retrying the original.
const pendingEditIdentitiesSQL = `SELECT json_group_array(json_array(chat_jid,sender,sender_server)) FROM (
 SELECT chat_jid,sender,sender_server FROM pending_edits
 WHERE target_id=? AND is_from_me=? AND expires_ms>? ORDER BY chat_jid,sender,sender_server)`

func (b *Bridge) preparePendingMetadata(ctx context.Context, id, chat, sender string, own bool) (string, string, *pendingMetadataPreparation, error) {
	prepared := &pendingMetadataPreparation{readAt: b.Store.pendingMetadataNow().UnixMilli()}
	ids, _ := json.Marshal([]string{id})
	suffix := pendingReceiptCandidateSuffix(chat)
	var receiptCandidate bool
	if err := b.Store.db.QueryRowContext(ctx, `SELECT (`+pendingEditIdentitiesSQL+`), (`+pendingReceiptCandidatesSQL+`)`, id, own, prepared.readAt, string(ids), prepared.readAt, suffix, suffix).Scan(&prepared.identities, &receiptCandidate); err != nil {
		return "", "", nil, err
	}
	var candidates [][3]string
	if err := json.Unmarshal([]byte(prepared.identities), &candidates); err != nil {
		return "", "", nil, err
	}
	needsChat := receiptCandidate
	current, chatOK := pendingMetadataUserJID(chat)
	author, authorOK := pendingMetadataUserJID(sender)
	for _, key := range candidates {
		if !authorOK || (key[2] == author.Server && key[1] != author.User) {
			continue
		}
		other, otherOK := pendingMetadataUserJID(key[0])
		if chatOK && otherOK && current.Server != other.Server {
			needsChat = true
		}
		if sender == chat && key[0] == chat && key[2] != author.Server {
			needsChat = true
		}
	}
	chatAlias := ""
	if needsChat {
		var err error
		chatAlias, err = b.pendingMetadataAlt(ctx, chat)
		if err != nil {
			if ctx.Err() != nil {
				return "", "", nil, ctx.Err()
			}
			chatAlias = "" // an unverified alternative cannot block the original
		}
	}
	authorAlias, err := b.pendingEditAuthorAlias(ctx, sender, chat, chatAlias, candidates)
	return authorAlias, chatAlias, prepared, err
}

func retryPendingMetadataPreparation(write func() error) error {
	var err error
	for range 3 {
		err = write()
		if !errors.Is(err, errPendingMetadataPreparationChanged) {
			return err
		}
	}
	return err // preserve pending state and report one bounded persistence failure
}

// No chat FK: an edit alone must not create an archive chat or message.
// Arrival/expiry are epoch milliseconds, independent of the protocol timestamp.
const pendingEditsSchema = `CREATE TABLE IF NOT EXISTS pending_edits (
	chat_jid TEXT NOT NULL, target_id TEXT NOT NULL,
	sender TEXT NOT NULL, sender_server TEXT NOT NULL, is_from_me BOOLEAN NOT NULL,
	edit_timestamp INTEGER NOT NULL, content TEXT NOT NULL, mentions TEXT NOT NULL,
	interactive_options TEXT,
	arrived_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
	PRIMARY KEY(chat_jid, target_id, sender, sender_server, is_from_me)
);
CREATE INDEX IF NOT EXISTS idx_pending_edits_expiry ON pending_edits(expires_ms);
CREATE INDEX IF NOT EXISTS idx_pending_edits_target ON pending_edits(target_id);
CREATE INDEX IF NOT EXISTS idx_pending_edits_arrival ON pending_edits(arrived_ms);
CREATE INDEX IF NOT EXISTS idx_pending_edits_chat_arrival ON pending_edits(chat_jid,arrived_ms);`

func (s *MessageStore) pendingMetadataNow() time.Time {
	if s.pendingNow != nil {
		return s.pendingNow()
	}
	return time.Now()
}

func prunePendingEdits(ex sqlExecer, now time.Time) error {
	_, err := ex.Exec("DELETE FROM pending_edits WHERE expires_ms <= ?", now.UnixMilli())
	return err
}

// Match the namespace stored on messages, including hosted business senders.
// The SDK's alternate-JID lookup also requires these canonical PN/LID servers.
func pendingMetadataUserJID(sender string) (types.JID, bool) {
	jid, err := types.ParseJID(sender)
	if err != nil || jid.User == "" {
		return types.EmptyJID, false
	}
	_, server := splitSenderJID(storedSender(jid))
	namespace, ok := server.(string)
	if !ok {
		return types.EmptyJID, false
	}
	jid = jid.ToNonAD()
	jid.Server = namespace
	return jid, true
}

func applyOrDeferMessageEdit(ex locationWriter, chat, sender string, own bool, edit *waE2E.ProtocolMessage, fallback, now time.Time) error {
	if chat == "" || edit.GetKey().GetID() == "" || edit.GetEditedMessage() == nil {
		return nil
	}
	if err := prunePendingEdits(ex, now); err != nil {
		return err
	}
	var exists bool
	if err := ex.QueryRow("SELECT EXISTS(SELECT 1 FROM messages WHERE id=? AND chat_jid=?)", edit.GetKey().GetID(), chat).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return applyMessageEditWith(ex, chat, sender, own, edit, fallback)
	}
	jid, ok := pendingMetadataUserJID(sender)
	if !ok {
		return nil // an unattributed/group author cannot authorize a later edit
	}
	stamp := edit.GetTimestampMS()
	if stamp <= 0 {
		stamp = fallback.UnixMilli()
	}
	if stamp <= 0 {
		return nil
	}
	replacement := extractMessage(edit.GetEditedMessage(), fallback, edit.GetKey().GetID())
	mentions := mentionsColumn(replacement.mentions)
	interactiveCol := replacement.interactiveOptions.column()
	interactiveBytes := 0
	if raw, ok := interactiveCol.(string); ok {
		interactiveBytes = len(raw)
	}
	if len(chat)+len(sender)+len(edit.GetKey().GetID())+len(replacement.content)+len(mentions)+interactiveBytes > pendingEditMaxBytes {
		return nil // bounded pending payloads; never truncate an eventual edit
	}
	_, err := ex.Exec(`INSERT INTO pending_edits
		(chat_jid,target_id,sender,sender_server,is_from_me,edit_timestamp,content,mentions,interactive_options,arrived_ms,expires_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(chat_jid,target_id,sender,sender_server,is_from_me)
		DO UPDATE SET edit_timestamp=excluded.edit_timestamp,content=excluded.content,mentions=excluded.mentions,interactive_options=excluded.interactive_options
		WHERE excluded.edit_timestamp > pending_edits.edit_timestamp`, chat, edit.GetKey().GetID(), jid.User, jid.Server, own,
		stamp, replacement.content, mentions, interactiveCol, now.UnixMilli(), now.Add(pendingEditTTL).UnixMilli())
	if err != nil {
		return err
	}
	// Keep newest arrivals; replay/newer versions never refresh the first TTL.
	return capPendingEdits(ex, chat)
}

func capPendingEdits(ex sqlExecer, chat string) error {
	// Reduce one member's burst before chat/global eviction can reach edits
	// belonging to other authors. Author identity includes its namespace.
	if _, err := ex.Exec(`DELETE FROM pending_edits WHERE rowid IN (
		SELECT rowid FROM (SELECT rowid,ROW_NUMBER() OVER (
		PARTITION BY sender,sender_server,is_from_me ORDER BY arrived_ms DESC,rowid DESC) AS position
		FROM pending_edits WHERE chat_jid=?) WHERE position>?)`, chat, pendingEditSenderCap); err != nil {
		return err
	}
	if _, err := ex.Exec(`DELETE FROM pending_edits WHERE rowid IN (
		SELECT rowid FROM pending_edits WHERE chat_jid=? ORDER BY arrived_ms DESC,rowid DESC LIMIT -1 OFFSET ?)`, chat, pendingEditChatCap); err != nil {
		return err
	}
	_, err := ex.Exec(`DELETE FROM pending_edits WHERE rowid IN (
		SELECT rowid FROM pending_edits ORDER BY arrived_ms DESC,rowid DESC LIMIT -1 OFFSET ?)`, pendingEditGlobalCap)
	return err
}

// The prepared, drained edit snapshot determines whether its author needs an
// alternate. Chat identity was resolved once for both metadata kinds already.
func (b *Bridge) pendingEditAuthorAlias(ctx context.Context, sender, chat, chatAlias string, candidates [][3]string) (string, error) {
	author, ok := pendingMetadataUserJID(sender)
	if !ok {
		return "", nil
	}
	for _, key := range candidates {
		if key[0] != chat && (chatAlias == "" || key[0] != chatAlias) {
			continue
		}
		if key[2] == author.Server {
			continue
		}
		if key[2] != types.DefaultUserServer && key[2] != types.HiddenUserServer {
			continue
		}
		if sender == chat {
			return chatAlias, nil
		}
		alias, err := b.pendingMetadataAlt(ctx, sender)
		if err != nil && ctx.Err() == nil {
			return "", nil
		}
		return alias, err
	}
	return "", nil
}

func (b *Bridge) pendingMetadataAlt(ctx context.Context, sender string) (string, error) {
	jid, ok := pendingMetadataUserJID(sender)
	if !ok {
		return "", nil
	}
	alt, err := lookupAltJID(ctx, b.currentClient(), jid.ToNonAD())
	if errors.Is(err, errLIDStoreUnavailable) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	normalizedAlt, valid := pendingMetadataUserJID(alt.String())
	if valid && ((jid.Server == types.DefaultUserServer && normalizedAlt.Server == types.HiddenUserServer) ||
		(jid.Server == types.HiddenUserServer && normalizedAlt.Server == types.DefaultUserServer)) {
		return normalizedAlt.String(), nil
	}
	return "", nil
}

func consumePendingEdits(ex locationWriter, message storedMessage, now time.Time) error {
	if err := prunePendingEdits(ex, now); err != nil {
		return err
	}
	user, server := splitSenderJID(message.Sender)
	aliasUser, aliasServer := splitSenderJID(message.EditAuthorAlias)
	const candidate = `SELECT p.%s FROM pending_edits p WHERE (p.chat_jid=messages.chat_jid OR (:chat_alias<>'' AND p.chat_jid=:chat_alias)) AND p.target_id=messages.id
		AND p.is_from_me=messages.is_from_me AND ((p.sender=messages.sender AND p.sender_server IS messages.sender_server)
		OR (p.sender=:alias_user AND p.sender_server IS :alias_server))
		ORDER BY p.edit_timestamp DESC LIMIT 1`
	// All edit fields select the same newest candidate. FTS triggers and the
	// pending deletion participate in the original message's transaction.
	_, err := ex.Exec(`UPDATE messages SET
		original_content=CASE WHEN COALESCE(message_edit_timestamp,0)=0 THEN COALESCE(original_content,content) ELSE original_content END,
		content=(`+fmt.Sprintf(candidate, "content")+`),
		mentions=(`+fmt.Sprintf(candidate, "mentions")+`),
		interactive_options=(`+fmt.Sprintf(candidate, "interactive_options")+`),
		message_edit_timestamp=(`+fmt.Sprintf(candidate, "edit_timestamp")+`)
		WHERE id=:id AND chat_jid=:chat AND sender=:sender AND sender_server IS :server
		AND is_from_me=:own AND deleted_at IS NULL
		AND COALESCE(message_edit_timestamp,0) < (`+fmt.Sprintf(candidate, "edit_timestamp")+`)`,
		sql.Named("id", message.ID), sql.Named("chat", message.ChatJID), sql.Named("sender", user), sql.Named("server", server),
		sql.Named("own", message.IsFromMe), sql.Named("alias_user", aliasUser), sql.Named("alias_server", aliasServer), sql.Named("chat_alias", message.PendingChatAlias))
	if err != nil {
		return err
	}
	_, err = ex.Exec("DELETE FROM pending_edits WHERE target_id=? AND (chat_jid=? OR (?<>'' AND chat_jid=?))", message.ID, message.ChatJID, message.PendingChatAlias, message.PendingChatAlias)
	return err
}

// Startup uses verified session mappings too, without attaching/reading that
// database inside the pending-metadata archive writer. Drain both readers first.
func (s *MessageStore) migratePendingMetadataChats(ctx context.Context, sessionPath string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT chat_jid FROM pending_edits WHERE chat_jid LIKE '%@lid'
	 UNION SELECT chat_jid FROM pending_receipts WHERE chat_jid LIKE '%@lid' ORDER BY chat_jid`)
	if err != nil {
		return err
	}
	var chats []string
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			_ = rows.Close()
			return err
		}
		chats = append(chats, chat)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(chats) == 0 {
		return err
	}
	session, err := openWhatsmeowContactsDB(sessionPath)
	if err != nil || session == nil {
		return err
	}
	defer func() { _ = session.Close() }()
	var table bool
	if err := session.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='whatsmeow_lid_map')").Scan(&table); err != nil || !table {
		return err
	}
	prepared := make(map[string]string)
	for _, chat := range chats {
		jid, err := types.ParseJID(chat)
		if err != nil {
			continue
		}
		var phone string
		err = session.QueryRowContext(ctx, "SELECT pn FROM whatsmeow_lid_map WHERE lid=?", jid.User).Scan(&phone)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if isPhoneDigits(phone) {
			prepared[chat] = types.NewJID(phone, types.DefaultUserServer).String()
		}
	}
	return s.BatchContext(ctx, func(batch *messageBatch) error {
		return batch.write(func() error {
			now := s.pendingMetadataNow()
			if err := prunePendingEdits(batch.tx, now); err != nil {
				return err
			}
			if err := prunePendingReceipts(batch.tx, now); err != nil {
				return err
			}
			for _, chat := range chats {
				phone, ok := prepared[chat]
				if !ok {
					continue
				}
				guarded, err := reverseLIDMigrationGuard(batch.tx, chat, phone)
				if err != nil {
					return err
				}
				if guarded {
					continue
				}
				if _, err := batch.tx.Exec(`INSERT INTO pending_edits
					(chat_jid,target_id,sender,sender_server,is_from_me,edit_timestamp,content,mentions,interactive_options,arrived_ms,expires_ms)
					SELECT ?,target_id,sender,sender_server,is_from_me,edit_timestamp,content,mentions,interactive_options,arrived_ms,expires_ms
					FROM pending_edits WHERE chat_jid=?
					ON CONFLICT(chat_jid,target_id,sender,sender_server,is_from_me) DO UPDATE SET
					content=CASE WHEN excluded.edit_timestamp>pending_edits.edit_timestamp THEN excluded.content ELSE pending_edits.content END,
					mentions=CASE WHEN excluded.edit_timestamp>pending_edits.edit_timestamp THEN excluded.mentions ELSE pending_edits.mentions END,
					interactive_options=CASE WHEN excluded.edit_timestamp>pending_edits.edit_timestamp THEN excluded.interactive_options ELSE pending_edits.interactive_options END,
					edit_timestamp=MAX(pending_edits.edit_timestamp,excluded.edit_timestamp),
					arrived_ms=MIN(pending_edits.arrived_ms,excluded.arrived_ms),expires_ms=MIN(pending_edits.expires_ms,excluded.expires_ms)`, phone, chat); err != nil {
					return err
				}
				if _, err := batch.tx.Exec("DELETE FROM pending_edits WHERE chat_jid=?", chat); err != nil {
					return err
				}
				if err := capPendingEdits(batch.tx, phone); err != nil {
					return err
				}
				if err := migratePendingReceiptChat(batch.tx, chat, phone, now); err != nil {
					return err
				}
			}
			return nil
		})
	})
}
