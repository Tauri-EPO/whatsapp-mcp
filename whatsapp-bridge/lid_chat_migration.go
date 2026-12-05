package main

import (
"context"
"fmt"
"os"
"strings"
"time"
waLog "go.mau.fi/whatsmeow/util/log"
)

// MigrateLegacyLIDChatsToPhoneJIDs rewrites message/chat rows stored under
// legacy @lid chat JIDs into phone-based @s.whatsapp.net chat JIDs using the
// whatsmeow LID map in whatsapp.db.
func (store *MessageStore) MigrateLegacyLIDChatsToPhoneJIDs(whatsappDBPath string, logger waLog.Logger) error {
	if _, err := os.Stat(whatsappDBPath); err != nil {
		if os.IsNotExist(err) {
			logger.Infof("Skipping LID chat migration: %s not found", whatsappDBPath)
			return nil
		}
		return fmt.Errorf("failed to stat WhatsApp DB %s: %w", whatsappDBPath, err)
	}

	if err := store.migratePendingMetadataChats(context.Background(), whatsappDBPath); err != nil {
		return fmt.Errorf("migrate pending metadata chats: %w", err)
	}
	alias := fmt.Sprintf("wa_mig_%d", time.Now().UnixNano())
	tx, finish, err := store.beginMessageMigration(alias)
	if err != nil {
		return fmt.Errorf("failed to start LID chat migration transaction: %w", err)
	}
	defer finish()
	// The legacy copy below may create the canonical original after pending
	// chat rekeying. Settle all now-exact keys in the same archive transaction.
	commit := func() error {
		now := store.pendingMetadataNow()
		if err := prunePendingReceipts(tx, now); err != nil {
			return err
		}
		if err := settleArchivedPendingReceipts(tx, "", now); err != nil {
			return err
		}
		return tx.Commit()
	}

	escapedPath := strings.ReplaceAll(whatsappDBPath, "'", "''")
	if _, err := tx.Exec(fmt.Sprintf("ATTACH DATABASE '%s' AS %s;", escapedPath, alias)); err != nil {
		return fmt.Errorf("failed to attach WhatsApp DB for LID chat migration: %w", err)
	}

	var lidMapTableExists int
	if err := tx.QueryRow(fmt.Sprintf(
		"SELECT COUNT(1) FROM %s.sqlite_master WHERE type='table' AND name='whatsmeow_lid_map';",
		alias,
	)).Scan(&lidMapTableExists); err != nil {
		return fmt.Errorf("failed to inspect WhatsApp DB schema for LID migration: %w", err)
	}
	if lidMapTableExists == 0 {
		if err := commit(); err != nil {
			return fmt.Errorf("failed to commit no-op LID chat migration: %w", err)
		}
		logger.Infof("Skipping LID chat migration: whatsmeow_lid_map table not found")
		return nil
	}

	if _, err := tx.Exec(fmt.Sprintf(`
		CREATE TEMP TABLE tmp_lid_to_phone AS
		SELECT DISTINCT
			lm.lid || '@lid' AS lid_jid,
			lm.pn || '@s.whatsapp.net' AS phone_jid
		FROM %s.whatsmeow_lid_map lm
		WHERE lm.lid != '' AND lm.pn != ''
		  AND (
		  	EXISTS (SELECT 1 FROM chats c WHERE c.jid = lm.lid || '@lid')
		  	OR EXISTS (SELECT 1 FROM messages m WHERE m.chat_jid = lm.lid || '@lid')
		  );
	`, alias)); err != nil {
		return fmt.Errorf("failed to build temporary LID mapping table: %w", err)
	}

	var mappedChats int
	if err := tx.QueryRow("SELECT COUNT(*) FROM tmp_lid_to_phone;").Scan(&mappedChats); err != nil {
		return fmt.Errorf("failed to count mapped LID chats: %w", err)
	}

	if mappedChats == 0 {
		if _, err := tx.Exec("DROP TABLE IF EXISTS tmp_lid_to_phone;"); err != nil {
			return fmt.Errorf("failed to clean temporary LID mapping table: %w", err)
		}
		if err := commit(); err != nil {
			return fmt.Errorf("failed to commit no-op LID chat migration: %w", err)
		}
		logger.Infof("LID chat migration: nothing to migrate")
		return nil
	}

	if _, err := tx.Exec(`
		CREATE TEMP TABLE tmp_lid_chat_candidates AS
		SELECT
			m.phone_jid AS phone_jid,
			m.lid_jid AS lid_jid,
			NULLIF(TRIM(c.name), '') AS source_name,
			COALESCE(
				c.last_message_time,
				(
					SELECT MAX(msg.timestamp)
					FROM messages msg
					WHERE msg.chat_jid = m.lid_jid
				)
			) AS source_last_message_time,
			c.last_read_time AS source_last_read_time
		FROM tmp_lid_to_phone m
		LEFT JOIN chats c ON c.jid = m.lid_jid;
	`); err != nil {
		return fmt.Errorf("failed to build temporary chat candidate table: %w", err)
	}

	if _, err := tx.Exec(`
		CREATE TEMP TABLE tmp_lid_chat_meta AS
		SELECT
			c.phone_jid AS phone_jid,
			COALESCE(
				(
					SELECT c2.source_name
					FROM tmp_lid_chat_candidates c2
					WHERE c2.phone_jid = c.phone_jid
						AND c2.source_name IS NOT NULL
					ORDER BY
						CASE WHEN c2.source_last_message_time IS NULL THEN 1 ELSE 0 END,
						c2.source_last_message_time DESC,
						c2.lid_jid ASC
					LIMIT 1
				),
				substr(c.phone_jid, 1, instr(c.phone_jid, '@') - 1)
			) AS source_name,
			MAX(c.source_last_message_time) AS source_last_message_time,
			MAX(c.source_last_read_time) AS source_last_read_time
		FROM tmp_lid_chat_candidates c
		GROUP BY c.phone_jid;
	`); err != nil {
		return fmt.Errorf("failed to build temporary chat metadata table: %w", err)
	}

	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO chats (jid, name, last_message_time, last_read_time)
		SELECT phone_jid, source_name, source_last_message_time, source_last_read_time
		FROM tmp_lid_chat_meta;
	`); err != nil {
		return fmt.Errorf("failed to upsert destination chat rows: %w", err)
	}

	if _, err := tx.Exec(`
		UPDATE chats
		SET
			name = CASE
				WHEN (name IS NULL OR TRIM(name) = '') THEN (
					SELECT m.source_name
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				)
				ELSE name
			END,
			last_message_time = CASE
				WHEN (
					SELECT m.source_last_message_time
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				) IS NULL THEN last_message_time
				WHEN last_message_time IS NULL THEN (
					SELECT m.source_last_message_time
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				)
				WHEN (
					SELECT m.source_last_message_time
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				) > last_message_time THEN (
					SELECT m.source_last_message_time
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				)
				ELSE last_message_time
			END,
			last_read_time = CASE
				WHEN (
					SELECT m.source_last_read_time
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				) IS NULL THEN last_read_time
				WHEN last_read_time IS NULL THEN (
					SELECT m.source_last_read_time
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				)
				WHEN (
					SELECT m.source_last_read_time
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				) > last_read_time THEN (
					SELECT m.source_last_read_time
					FROM tmp_lid_chat_meta m
					WHERE m.phone_jid = chats.jid
				)
				ELSE last_read_time
			END
		WHERE jid IN (SELECT phone_jid FROM tmp_lid_chat_meta);
	`); err != nil {
		return fmt.Errorf("failed to merge destination chat metadata: %w", err)
	}

	insertResult, err := tx.Exec(`
		INSERT OR IGNORE INTO messages (
			id, chat_jid, sender, sender_server, content, timestamp, is_from_me,
			media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, direct_path, media_presentation, location,
			quoted_message_id, mentions, deleted_at, view_once, target_message_id, message_edit_timestamp, original_content, media_retry_chat, media_retry_sender, read_receipt_sent, forwarding_score
		)
		SELECT
			msg.id,
			m.phone_jid,
			msg.sender,
			msg.sender_server,
			msg.content,
			msg.timestamp,
			msg.is_from_me,
			msg.media_type,
			msg.filename,
			msg.url,
			msg.media_key,
			msg.file_sha256,
			msg.file_enc_sha256,
			msg.file_length,
			msg.direct_path,
			msg.media_presentation,
			msg.location,
			msg.quoted_message_id,
			msg.mentions,
			msg.deleted_at,
			msg.view_once,
			msg.target_message_id,
			msg.message_edit_timestamp,
			msg.original_content,
			msg.media_retry_chat,
			msg.media_retry_sender,
			msg.read_receipt_sent,
			msg.forwarding_score
		FROM messages msg
		JOIN tmp_lid_to_phone m ON m.lid_jid = msg.chat_jid;
	`)
	if err != nil {
		return fmt.Errorf("failed to copy legacy LID messages into phone chats: %w", err)
	}

	insertedMessages, _ := insertResult.RowsAffected()
	// A PN row wins metadata collisions, but either source's acknowledged
	// receipt must survive so a partial refusal does not resend that receipt.
	if _, err := tx.Exec(`
		UPDATE messages SET read_receipt_sent = 1
		WHERE chat_jid IN (SELECT phone_jid FROM tmp_lid_to_phone)
		AND EXISTS (
			SELECT 1 FROM messages source
			JOIN tmp_lid_to_phone m ON m.lid_jid = source.chat_jid
			WHERE m.phone_jid = messages.chat_jid AND source.id = messages.id
			AND source.read_receipt_sent = 1
		);
	`); err != nil {
		return fmt.Errorf("failed to merge migrated receipt progress: %w", err)
	}

	// Preserve cache references before deleting source rows (the FK cascades).
	// A colliding destination message may receive a ref only for its own hash.
	if _, err := tx.Exec(`INSERT INTO media_cache_refs(id,chat_jid,sha256)
		SELECT r.id,map.phone_jid,r.sha256 FROM media_cache_refs r
		JOIN tmp_lid_to_phone map ON map.lid_jid=r.chat_jid
		JOIN messages dest ON dest.id=r.id AND dest.chat_jid=map.phone_jid
		WHERE dest.file_sha256=r.sha256
		ON CONFLICT(id,chat_jid) DO NOTHING`); err != nil {
		return fmt.Errorf("failed to migrate media cache references: %w", err)
	}
	// The DELETE trigger removes source receipts, so carry them to the same
	// owned destination message first and retain the latest colliding receipt.
	if _, err := tx.Exec(`INSERT INTO message_receipts(chat_jid,message_id,recipient,recipient_server,type,at)
		SELECT map.phone_jid,r.message_id,r.recipient,r.recipient_server,r.type,r.at
		FROM message_receipts r JOIN tmp_lid_to_phone map ON map.lid_jid=r.chat_jid
		JOIN messages dest ON dest.id=r.message_id AND dest.chat_jid=map.phone_jid
		WHERE dest.is_from_me=1
		ON CONFLICT(chat_jid,message_id,recipient,recipient_server,type)
		DO UPDATE SET at=MAX(message_receipts.at,excluded.at)`); err != nil {
		return fmt.Errorf("failed to migrate message receipts: %w", err)
	}
	deleteMessagesResult, err := tx.Exec(`
		DELETE FROM messages
		WHERE chat_jid IN (SELECT lid_jid FROM tmp_lid_to_phone);
	`)
	if err != nil {
		return fmt.Errorf("failed to delete migrated LID messages: %w", err)
	}
	deletedMessages, _ := deleteMessagesResult.RowsAffected()

	deleteChatsResult, err := tx.Exec(`
		DELETE FROM chats
		WHERE jid IN (SELECT lid_jid FROM tmp_lid_to_phone);
	`)
	if err != nil {
		return fmt.Errorf("failed to delete migrated LID chats: %w", err)
	}
	deletedChats, _ := deleteChatsResult.RowsAffected()

	if _, err := tx.Exec("DROP TABLE IF EXISTS tmp_lid_to_phone;"); err != nil {
		return fmt.Errorf("failed to clean temporary LID mapping table: %w", err)
	}
	if _, err := tx.Exec("DROP TABLE IF EXISTS tmp_lid_chat_meta;"); err != nil {
		return fmt.Errorf("failed to clean temporary chat metadata table: %w", err)
	}
	if _, err := tx.Exec("DROP TABLE IF EXISTS tmp_lid_chat_candidates;"); err != nil {
		return fmt.Errorf("failed to clean temporary chat candidate table: %w", err)
	}

	if err := commit(); err != nil {
		return fmt.Errorf("failed to commit LID chat migration: %w", err)
	}

	logger.Infof(
		"LID chat migration complete: mapped_chats=%d inserted_messages=%d deleted_lid_messages=%d deleted_lid_chats=%d",
		mappedChats,
		insertedMessages,
		deletedMessages,
		deletedChats,
	)
	return nil
}

