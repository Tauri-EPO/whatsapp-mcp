package main

import (
	"context"
	"database/sql"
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
		return commitLIDMigration(tx)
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

	if err := prepareLIDMigrationGuard(tx, alias); err != nil {
		return err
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

	// The chat pass runs first at startup. Warn once here for either retained
	// chat rows or guarded sender rows in any chat, including sender-only LIDs.
	// Drain the warning cursor before further writes on this connection.
	rows, err := tx.Query(`SELECT guarded.lid_jid,guarded.reason,
 EXISTS(SELECT 1 FROM tmp_lid_to_phone candidate WHERE candidate.lid_jid=guarded.lid_jid)
 FROM tmp_lid_migration_guard guarded
 WHERE EXISTS(SELECT 1 FROM tmp_lid_to_phone candidate WHERE candidate.lid_jid=guarded.lid_jid)
 OR EXISTS(SELECT 1 FROM messages m WHERE m.sender=substr(guarded.lid_jid,1,length(guarded.lid_jid)-4)
 AND (m.sender_server IS NULL OR m.sender_server='lid'))`)
	if err != nil {
		return err
	}
	type guardedWarning struct {
		lid    string
		reason string
		chat   bool
	}
	var changed []guardedWarning
	for rows.Next() {
		var warning guardedWarning
		if err := rows.Scan(&warning.lid, &warning.reason, &warning.chat); err != nil {
			_ = rows.Close()
			return err
		}
		changed = append(changed, warning)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, warning := range changed {
		kind, detail := "chat", "archive rows remain under the LID chat"
		if !warning.chat {
			kind, detail = "sender", "archived sender identity remains unchanged"
		}
		reason := "mapping changed"
		if warning.reason == "phone_reassigned" {
			reason = "phone number recorded for another LID"
		}
		logger.Warnf("Skipping LID %s %s: %s; %s", kind, warning.lid, reason, detail)
	}
	if _, err := tx.Exec("DELETE FROM tmp_lid_to_phone WHERE lid_jid IN (" + guardedLIDChatsSQL + ")"); err != nil {
		return err
	}

	var mappedChats int
	if err := tx.QueryRow("SELECT COUNT(*) FROM tmp_lid_to_phone;").Scan(&mappedChats); err != nil {
		return fmt.Errorf("failed to count mapped LID chats: %w", err)
	}

	if mappedChats == 0 {
		counts, err := migrateLIDChatDependents(tx, alias)
		if err != nil {
			return fmt.Errorf("recover LID dependent rows: %w", err)
		}
		if _, err := tx.Exec("DROP TABLE IF EXISTS tmp_lid_to_phone;"); err != nil {
			return fmt.Errorf("failed to clean temporary LID mapping table: %w", err)
		}
		if err := commit(); err != nil {
			return fmt.Errorf("failed to commit no-op LID chat migration: %w", err)
		}
		if !counts.log(logger) {
			logger.Infof("LID chat migration: nothing to migrate")
		}
		return nil
	}

	// Direct-chat metadata is preserved below. The remaining chats columns
	// (group_announce/locked/join_approval_required/topic and their timestamps)
	// apply only to group JIDs, which never migrate from LID to phone chats.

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
			c.last_read_time AS source_last_read_time,
			COALESCE(c.ephemeral_expiration,0) AS source_ephemeral_expiration,
			COALESCE(c.ephemeral_setting_timestamp,0) AS source_ephemeral_setting_timestamp,
			COALESCE(c.archived,0) AS source_archived,
			COALESCE(c.archived_updated_at,0) AS source_archived_updated_at,
			COALESCE(c.muted_until,0) AS source_muted_until,
			COALESCE(c.muted_updated_at,0) AS source_muted_updated_at,
			COALESCE(c.marked_unread,0) AS source_marked_unread,
			COALESCE(c.marked_unread_updated_at,0) AS source_marked_unread_updated_at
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
			MAX(c.source_last_read_time) AS source_last_read_time,
			(SELECT c2.source_ephemeral_expiration FROM tmp_lid_chat_candidates c2
			 WHERE c2.phone_jid=c.phone_jid ORDER BY c2.source_ephemeral_setting_timestamp DESC,c2.lid_jid ASC LIMIT 1) AS source_ephemeral_expiration,
			MAX(c.source_ephemeral_setting_timestamp) AS source_ephemeral_setting_timestamp,
			(SELECT c2.source_archived FROM tmp_lid_chat_candidates c2
			 WHERE c2.phone_jid=c.phone_jid ORDER BY c2.source_archived_updated_at DESC,c2.source_archived DESC,c2.lid_jid ASC LIMIT 1) AS source_archived,
			MAX(c.source_archived_updated_at) AS source_archived_updated_at,
			(SELECT c2.source_muted_until FROM tmp_lid_chat_candidates c2
			 WHERE c2.phone_jid=c.phone_jid ORDER BY c2.source_muted_updated_at DESC,CASE WHEN c2.source_muted_until < 0 THEN 2 WHEN c2.source_muted_until > 0 THEN 1 ELSE 0 END DESC,c2.source_muted_until DESC,c2.lid_jid ASC LIMIT 1) AS source_muted_until,
			MAX(c.source_muted_updated_at) AS source_muted_updated_at,
			(SELECT c2.source_marked_unread FROM tmp_lid_chat_candidates c2
			 WHERE c2.phone_jid=c.phone_jid ORDER BY c2.source_marked_unread_updated_at DESC,c2.source_marked_unread DESC,c2.lid_jid ASC LIMIT 1) AS source_marked_unread,
			MAX(c.source_marked_unread_updated_at) AS source_marked_unread_updated_at
		FROM tmp_lid_chat_candidates c
		GROUP BY c.phone_jid;
	`); err != nil {
		return fmt.Errorf("failed to build temporary chat metadata table: %w", err)
	}

	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO chats (
			jid, name, last_message_time, last_read_time, ephemeral_expiration, ephemeral_setting_timestamp,
			archived, archived_updated_at, muted_until, muted_updated_at, marked_unread, marked_unread_updated_at
		)
		SELECT
			phone_jid, source_name, source_last_message_time, source_last_read_time, source_ephemeral_expiration, source_ephemeral_setting_timestamp,
			source_archived, source_archived_updated_at, source_muted_until, source_muted_updated_at, source_marked_unread, source_marked_unread_updated_at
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
			END,
			ephemeral_expiration = CASE WHEN
			 (SELECT source_ephemeral_setting_timestamp FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)>COALESCE(ephemeral_setting_timestamp,0)
			 THEN (SELECT source_ephemeral_expiration FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid) ELSE ephemeral_expiration END,
			ephemeral_setting_timestamp = MAX(COALESCE(ephemeral_setting_timestamp,0),
			 (SELECT source_ephemeral_setting_timestamp FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)),
			archived = CASE WHEN
			 (SELECT source_archived_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)>COALESCE(archived_updated_at,0)
			 OR ((SELECT source_archived_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)=0 AND COALESCE(archived_updated_at,0)=0
			     AND COALESCE(archived,0)=0 AND (SELECT source_archived FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)!=0)
			 THEN (SELECT source_archived FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid) ELSE archived END,
			archived_updated_at = MAX(COALESCE(archived_updated_at,0),
			 (SELECT source_archived_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)),
			muted_until = CASE WHEN
			 (SELECT source_muted_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)>COALESCE(muted_updated_at,0)
			 OR ((SELECT source_muted_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)=COALESCE(muted_updated_at,0)
			     AND ((CASE WHEN (SELECT source_muted_until FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)<0 THEN 2 WHEN (SELECT source_muted_until FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)>0 THEN 1 ELSE 0 END)
			          > (CASE WHEN COALESCE(muted_until,0)<0 THEN 2 WHEN COALESCE(muted_until,0)>0 THEN 1 ELSE 0 END)
			          OR ((SELECT source_muted_until FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)>0 AND COALESCE(muted_until,0)>0
			              AND (SELECT source_muted_until FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)>COALESCE(muted_until,0))))
			 THEN (SELECT source_muted_until FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid) ELSE muted_until END,
			muted_updated_at = MAX(COALESCE(muted_updated_at,0),
			 (SELECT source_muted_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)),
			marked_unread = CASE WHEN
			 (SELECT source_marked_unread_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)>COALESCE(marked_unread_updated_at,0)
			 OR ((SELECT source_marked_unread_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)=0 AND COALESCE(marked_unread_updated_at,0)=0
			     AND COALESCE(marked_unread,0)=0 AND (SELECT source_marked_unread FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid)!=0)
			 THEN (SELECT source_marked_unread FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid) ELSE marked_unread END,
			marked_unread_updated_at = MAX(COALESCE(marked_unread_updated_at,0),
			 (SELECT source_marked_unread_updated_at FROM tmp_lid_chat_meta WHERE phone_jid=chats.jid))
		WHERE jid IN (SELECT phone_jid FROM tmp_lid_chat_meta);
	`); err != nil {
		return fmt.Errorf("failed to merge destination chat metadata: %w", err)
	}

	collisions, merged, err := mergeLIDChatCollisions(tx)
	if err != nil {
		return fmt.Errorf("merge LID chat collisions: %w", err)
	}

	insertResult, err := tx.Exec(`
		INSERT OR IGNORE INTO messages (
			id, chat_jid, sender, sender_server, content, timestamp, is_from_me,
			media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, direct_path, media_presentation, location, interactive_options,
			quoted_message_id, mentions, deleted_at, phone_deleted_at, view_once, target_message_id, message_edit_timestamp, original_content, media_retry_chat, media_retry_sender, read_receipt_sent, forwarding_score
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
			msg.interactive_options,
			msg.quoted_message_id,
			msg.mentions,
			msg.deleted_at,
			msg.phone_deleted_at,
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
		ON CONFLICT(id,chat_jid) DO UPDATE SET sha256=excluded.sha256`); err != nil {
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
	counts, err := migrateLIDChatDependents(tx, alias)
	if err != nil {
		return fmt.Errorf("migrate LID dependent rows: %w", err)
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

	if _, err := tx.Exec(`INSERT INTO lid_chat_migrations(lid_jid,phone_jid,migrated_at)
		SELECT lid_jid,phone_jid,? FROM tmp_lid_to_phone WHERE true
		ON CONFLICT(lid_jid) DO NOTHING`, dbTime(time.Now())); err != nil {
		return err
	}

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

	counts.log(logger)
	logger.Infof(
		"LID chat migration complete: mapped_chats=%d inserted_messages=%d deleted_lid_messages=%d deleted_lid_chats=%d collisions=%d merged=%d",
		mappedChats,
		insertedMessages,
		deletedMessages,
		deletedChats,
		collisions, merged,
	)
	return nil
}

const lidChatMigrationsSchema = `CREATE TABLE IF NOT EXISTS lid_chat_migrations (
	lid_jid TEXT PRIMARY KEY, phone_jid TEXT NOT NULL, migrated_at TIMESTAMP NOT NULL
)`

// Only an unedited empty stub may adopt a payload. Content, edit provenance,
// type, pointer/location and presentation flags travel together; existing typed
// or nonempty destinations keep their payload. Same-type rows without a media
// key may separately recover the credential group, timestamp and retry identity.
// Process source chats in stable order, draining the small mapping cursor first.
// Every adopted snapshot includes its timestamp (the local cache filename) and
// retry identity. relocateLIDMedia moves proven local cache files at startup;
// S3 references are copied below only when the adopted hash matches.
func mergeLIDChatCollisions(tx *sql.Tx) (collisions, merged int64, err error) {
	rows, err := tx.Query("SELECT lid_jid,phone_jid FROM tmp_lid_to_phone ORDER BY lid_jid")
	if err != nil {
		return 0, 0, err
	}
	var pairs [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			_ = rows.Close()
			return 0, 0, err
		}
		pairs = append(pairs, pair)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, 0, err
	}
	for _, pair := range pairs {
		var n int64
		if err := tx.QueryRow(`SELECT COUNT(*) FROM messages d JOIN messages s ON s.id=d.id
			WHERE d.chat_jid=? AND s.chat_jid=?`, pair[1], pair[0]).Scan(&n); err != nil {
			return 0, 0, err
		}
		collisions += n
		result, err := tx.Exec(`UPDATE messages AS d SET
			sender=CASE WHEN (`+adoptLIDPayloadSQL+`) AND COALESCE(d.sender,'')='' THEN s.sender ELSE d.sender END,
			is_from_me=CASE WHEN (`+adoptLIDPayloadSQL+`) AND COALESCE(d.sender,'')='' THEN s.is_from_me ELSE d.is_from_me END,
			content=CASE WHEN `+adoptLIDTextSQL+` THEN s.content ELSE d.content END,
			message_edit_timestamp=CASE WHEN `+adoptLIDTextSQL+` THEN s.message_edit_timestamp ELSE d.message_edit_timestamp END,
			original_content=CASE WHEN `+adoptLIDTextSQL+` THEN s.original_content ELSE d.original_content END,
			mentions=CASE WHEN `+adoptLIDTextSQL+` THEN s.mentions ELSE d.mentions END,
			interactive_options=CASE WHEN `+adoptLIDTextSQL+` THEN s.interactive_options ELSE d.interactive_options END,
			media_type=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.media_type ELSE d.media_type END,
			location=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.location ELSE d.location END,
			target_message_id=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.target_message_id ELSE d.target_message_id END,
			view_once=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.view_once ELSE d.view_once END,
			forwarding_score=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.forwarding_score ELSE d.forwarding_score END,
			filename=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.filename ELSE d.filename END,
			url=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.url ELSE d.url END,
			media_key=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.media_key ELSE d.media_key END,
			file_sha256=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.file_sha256 ELSE d.file_sha256 END,
			file_enc_sha256=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.file_enc_sha256 ELSE d.file_enc_sha256 END,
			file_length=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.file_length ELSE d.file_length END,
			direct_path=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.direct_path ELSE d.direct_path END,
			media_presentation=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.media_presentation ELSE d.media_presentation END,
			timestamp=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.timestamp ELSE d.timestamp END,
			media_retry_chat=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.media_retry_chat ELSE d.media_retry_chat END,
			media_retry_sender=CASE WHEN `+adoptLIDCredentialsSQL+` THEN s.media_retry_sender ELSE d.media_retry_sender END,
			quoted_message_id=CASE WHEN COALESCE(d.quoted_message_id,'')='' AND COALESCE(s.quoted_message_id,'')!='' THEN s.quoted_message_id ELSE d.quoted_message_id END,
			sender_server=CASE WHEN (`+adoptLIDPayloadSQL+`) AND COALESCE(d.sender,'')='' THEN s.sender_server WHEN COALESCE(d.sender_server,'')='' AND COALESCE(s.sender_server,'')!='' AND d.sender=s.sender THEN s.sender_server ELSE d.sender_server END,
			deleted_at=CASE WHEN COALESCE(d.deleted_at,'')='' AND COALESCE(s.deleted_at,'')!='' THEN s.deleted_at ELSE d.deleted_at END,
			phone_deleted_at=COALESCE(d.phone_deleted_at,s.phone_deleted_at),
			read_receipt_sent=CASE WHEN COALESCE(d.read_receipt_sent,0)=0 AND s.read_receipt_sent=1 THEN s.read_receipt_sent ELSE d.read_receipt_sent END
		FROM messages s WHERE d.id=s.id AND d.chat_jid=? AND s.chat_jid=?
		AND ((`+adoptLIDTextSQL+`) OR (`+adoptLIDCredentialsSQL+`) OR (COALESCE(d.quoted_message_id,'')='' AND COALESCE(s.quoted_message_id,'')!='') OR (COALESCE(d.sender_server,'')='' AND COALESCE(s.sender_server,'')!='' AND d.sender=s.sender) OR (COALESCE(d.deleted_at,'')='' AND COALESCE(s.deleted_at,'')!='') OR (d.phone_deleted_at IS NULL AND s.phone_deleted_at IS NOT NULL) OR (COALESCE(d.read_receipt_sent,0)=0 AND s.read_receipt_sent=1))`, pair[1], pair[0])
		if err != nil {
			return 0, 0, err
		}
		n, err = result.RowsAffected()
		if err != nil {
			return 0, 0, err
		}
		merged += n
	}
	return collisions, merged, nil
}

// The guarded set is computed in Go using the shared Brazilian mobile spelling
// rule. All startup SQL reads the same transaction-local LID set.
const guardedLIDChatsSQL = `SELECT lid_jid FROM tmp_lid_migration_guard`

func reconcileLIDMigrationPair(ex sqlExecer, lid, previous, current string) (bool, error) {
	if previous == current {
		return false, nil
	}
	oldPhone, oldOK := strings.CutSuffix(previous, "@s.whatsapp.net")
	newPhone, newOK := strings.CutSuffix(current, "@s.whatsapp.net")
	alternate := brMobileAlternate(oldPhone)
	if !oldOK || !newOK || alternate == "" || alternate != newPhone {
		return true, nil
	}
	_, err := ex.Exec("UPDATE lid_chat_migrations SET phone_jid=? WHERE lid_jid=?", current, lid)
	return false, err
}

// An own binding decides first; only unrecorded LIDs need a reverse lookup.
func reverseLIDMigrationGuard(ex locationWriter, lid, phone string) (bool, error) {
	var previous string
	err := ex.QueryRow(`SELECT phone_jid FROM lid_chat_migrations WHERE lid_jid=?`, lid).Scan(&previous)
	if err == nil {
		return reconcileLIDMigrationPair(ex, lid, previous, phone)
	} else if err != sql.ErrNoRows {
		return false, err
	}
	user := strings.TrimSuffix(phone, "@s.whatsapp.net")
	match := "phone_jid=?"
	args := []any{lid, phone}
	if alternate := brMobileAlternate(user); alternate != "" {
		match = "phone_jid IN (?,?)"
		args = append(args, alternate+"@s.whatsapp.net")
	}
	var guarded bool
	err = ex.QueryRow(`SELECT EXISTS(SELECT 1 FROM lid_chat_migrations
 WHERE lid_jid!=? AND `+match+`)`, args...).Scan(&guarded)
	return guarded, err
}

func prepareLIDMigrationGuard(tx *sql.Tx, alias string) error {
	if _, err := tx.Exec(`CREATE TEMP TABLE tmp_lid_migration_guard(lid_jid TEXT PRIMARY KEY,reason TEXT NOT NULL)`); err != nil {
		return err
	}
	// Only recorded pairs drive current-map lookups; drain before writes.
	rows, err := tx.Query(`SELECT lid_jid,phone_jid FROM lid_chat_migrations`)
	if err != nil {
		return err
	}
	var pairs [][2]string
	for rows.Next() {
		var pair [2]string
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			_ = rows.Close()
			return err
		}
		pairs = append(pairs, pair)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, pair := range pairs {
		var current string
		err := tx.QueryRow(fmt.Sprintf(`SELECT pn FROM %s.whatsmeow_lid_map WHERE lid=? AND pn!=''`, alias), strings.TrimSuffix(pair[0], "@lid")).Scan(&current)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			guarded, err := reconcileLIDMigrationPair(tx, pair[0], pair[1], current+"@s.whatsapp.net")
			if err != nil {
				return err
			}
			if guarded {
				if _, err := tx.Exec(`INSERT OR IGNORE INTO tmp_lid_migration_guard VALUES (?,'mapping_changed')`, pair[0]); err != nil {
					return err
				}
			}
		}
	}
	// Normalize every matching own record before testing reverse conflicts;
	// ledger insertion order must not freeze an already accepted identity.
	for _, pair := range pairs {
		user := strings.TrimSuffix(pair[1], "@s.whatsapp.net")
		match := "lm.pn=?"
		args := []any{user}
		if alternate := brMobileAlternate(user); alternate != "" {
			match = "lm.pn IN (?,?)"
			args = append(args, alternate)
		}
		args = append(args, pair[0])
		if _, err := tx.Exec(fmt.Sprintf(`INSERT OR IGNORE INTO tmp_lid_migration_guard
 SELECT lm.lid||'@lid','phone_reassigned' FROM %s.whatsmeow_lid_map lm WHERE %s AND lm.lid||'@lid'!=?
 AND NOT EXISTS(SELECT 1 FROM lid_chat_migrations own WHERE own.lid_jid=lm.lid||'@lid' AND own.phone_jid=lm.pn||'@s.whatsapp.net')`, alias, match), args...); err != nil {
			return err
		}
	}
	return nil
}

func commitLIDMigration(tx *sql.Tx) error {
	if _, err := tx.Exec(`DROP TABLE IF EXISTS tmp_lid_migration_guard`); err != nil {
		return err
	}
	return tx.Commit()
}

// Adopt a source payload only as a whole, into a credential-free empty stub.
const adoptLIDPayloadSQL = `COALESCE(d.content,'')='' AND COALESCE(d.media_type,'')='' AND COALESCE(d.message_edit_timestamp,0)=0 AND COALESCE(length(d.media_key),0)=0 AND (COALESCE(s.content,'')!='' OR COALESCE(s.media_type,'')!='' OR COALESCE(length(s.media_key),0)>0)`

// A newer edit carries its text, provenance and mentions without changing media.
const adoptLIDTextSQL = `(` + adoptLIDPayloadSQL + `) OR s.message_edit_timestamp>COALESCE(d.message_edit_timestamp,0)`

// Same-type stubs may recover credentials without grafting content or identity.
const adoptLIDCredentialsSQL = `(` + adoptLIDPayloadSQL + `) OR (d.media_type=s.media_type AND COALESCE(d.media_type,'')!='' AND COALESCE(length(d.media_key),0)=0 AND COALESCE(length(s.media_key),0)>0)`
