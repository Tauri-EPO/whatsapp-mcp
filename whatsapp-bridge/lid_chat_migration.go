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

	// Drain warnings before further writes on the transaction connection.
	//nolint:gosec // Fixed SQL and an internally generated attachment alias; no user input.
	rows, err := tx.Query("SELECT lid_jid FROM tmp_lid_to_phone WHERE lid_jid IN (" + guardedLIDChatsSQL(alias+".whatsmeow_lid_map") + ")")
	if err != nil {
		return err
	}
	var changed []string
	for rows.Next() {
		var lid string
		if err := rows.Scan(&lid); err != nil {
			_ = rows.Close()
			return err
		}
		changed = append(changed, lid)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, lid := range changed {
		logger.Warnf("Skipping LID chat %s: mapping changed; archive rows remain under the LID chat", lid)
	}
	//nolint:gosec // Fixed SQL and an internally generated attachment alias; no user input.
	if _, err := tx.Exec("DELETE FROM tmp_lid_to_phone WHERE lid_jid IN (" + guardedLIDChatsSQL(alias+".whatsmeow_lid_map") + ")"); err != nil {
		return err
	}

	if err := prepareLIDChatDependents(tx, alias); err != nil {
		return fmt.Errorf("prepare LID dependent mappings: %w", err)
	}

	var mappedChats int
	if err := tx.QueryRow("SELECT COUNT(*) FROM tmp_lid_to_phone;").Scan(&mappedChats); err != nil {
		return fmt.Errorf("failed to count mapped LID chats: %w", err)
	}

	if mappedChats == 0 {
		if err := migrateLIDChatDependents(tx); err != nil {
			return fmt.Errorf("migrate LID leftovers: %w", err)
		}
		if _, err := tx.Exec("DROP TABLE tmp_lid_dependent_map"); err != nil {
			return err
		}
		if _, err := tx.Exec("DROP TABLE IF EXISTS tmp_lid_to_phone;"); err != nil {
			return fmt.Errorf("failed to clean temporary LID mapping table: %w", err)
		}
		if err := commit(); err != nil {
			return fmt.Errorf("failed to commit no-op LID chat migration: %w", err)
		}
		logger.Infof("LID chat migration: no legacy chats to migrate; dependent leftovers checked")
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

	collisions, merged, err := mergeLIDChatCollisions(tx)
	if err != nil {
		return fmt.Errorf("merge LID chat collisions: %w", err)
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
	if err := migrateLIDChatDependents(tx); err != nil {
		return fmt.Errorf("migrate LID chat dependents: %w", err)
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

	if _, err := tx.Exec("DROP TABLE tmp_lid_dependent_map"); err != nil {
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
// or nonempty destinations keep their payload, even without a media key.
// Process source chats in stable order, draining the small mapping cursor first.
// Every adopted snapshot includes its timestamp (the local cache filename) and
// retry identity. Local cache files stay in the legacy directory, as before;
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
			content=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.content ELSE d.content END,
			message_edit_timestamp=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.message_edit_timestamp ELSE d.message_edit_timestamp END,
			original_content=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.original_content ELSE d.original_content END,
			mentions=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.mentions ELSE d.mentions END,
			media_type=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.media_type ELSE d.media_type END,
			location=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.location ELSE d.location END,
			target_message_id=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.target_message_id ELSE d.target_message_id END,
			view_once=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.view_once ELSE d.view_once END,
			forwarding_score=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.forwarding_score ELSE d.forwarding_score END,
			filename=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.filename ELSE d.filename END,
			url=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.url ELSE d.url END,
			media_key=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.media_key ELSE d.media_key END,
			file_sha256=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.file_sha256 ELSE d.file_sha256 END,
			file_enc_sha256=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.file_enc_sha256 ELSE d.file_enc_sha256 END,
			file_length=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.file_length ELSE d.file_length END,
			direct_path=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.direct_path ELSE d.direct_path END,
			media_presentation=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.media_presentation ELSE d.media_presentation END,
			timestamp=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.timestamp ELSE d.timestamp END,
			media_retry_chat=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.media_retry_chat ELSE d.media_retry_chat END,
			media_retry_sender=CASE WHEN `+adoptLIDPayloadSQL+` THEN s.media_retry_sender ELSE d.media_retry_sender END,
			quoted_message_id=CASE WHEN COALESCE(d.quoted_message_id,'')='' AND COALESCE(s.quoted_message_id,'')!='' THEN s.quoted_message_id ELSE d.quoted_message_id END,
			sender_server=CASE WHEN COALESCE(d.sender_server,'')='' AND COALESCE(s.sender_server,'')!='' AND d.sender=s.sender THEN s.sender_server ELSE d.sender_server END,
			deleted_at=CASE WHEN COALESCE(d.deleted_at,'')='' AND COALESCE(s.deleted_at,'')!='' THEN s.deleted_at ELSE d.deleted_at END,
			read_receipt_sent=CASE WHEN COALESCE(d.read_receipt_sent,0)=0 AND s.read_receipt_sent=1 THEN s.read_receipt_sent ELSE d.read_receipt_sent END
		FROM messages s WHERE d.id=s.id AND d.chat_jid=? AND s.chat_jid=?
		AND ((`+adoptLIDPayloadSQL+`) OR (COALESCE(d.quoted_message_id,'')='' AND COALESCE(s.quoted_message_id,'')!='') OR (COALESCE(d.sender_server,'')='' AND COALESCE(s.sender_server,'')!='' AND d.sender=s.sender) OR (COALESCE(d.deleted_at,'')='' AND COALESCE(s.deleted_at,'')!='') OR (COALESCE(d.read_receipt_sent,0)=0 AND s.read_receipt_sent=1))`, pair[1], pair[0])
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

// guardedLIDChatsSQL returns LIDs whose current phone differs from their recorded
// migration. Startup preserves those chat keys (including pending metadata and
// dependent archive tables) and those sender identities/namespaces in ANY chat.
// Pending rekeying never rewrites sender/recipient identities. Live routing is
// separate. mapping is fixed internal SQL, never a caller-provided identifier.
func guardedLIDChatsSQL(mapping string) string {
	return `SELECT old.lid_jid FROM lid_chat_migrations old JOIN ` + mapping + ` lm ON old.lid_jid=lm.lid||'@lid' WHERE old.phone_jid!=lm.pn||'@s.whatsapp.net'`
}

// Adopt a source payload only as a whole, into a credential-free empty stub.
const adoptLIDPayloadSQL = `COALESCE(d.content,'')='' AND COALESCE(d.media_type,'')='' AND COALESCE(d.message_edit_timestamp,0)=0 AND COALESCE(length(d.media_key),0)=0 AND (COALESCE(s.content,'')!='' OR COALESCE(s.media_type,'')!='' OR COALESCE(length(s.media_key),0)>0)`

// These tables have no chat/message FK cascade. Rekey current migrations and
// eligible leftovers; phone keys win except votes follow the live recency rule.
// Labels deliberately keep their namespace and action ordering across twins.
// The mapping excludes guarded chats. Historical send quota totals
// are accounting records and remain unchanged when send_contacts deduplicates.
func migrateLIDChatDependents(tx *sql.Tx) error {
	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM tmp_lid_dependent_map").Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	for _, statement := range []string{
		`INSERT OR IGNORE INTO polls (message_id,chat_jid,question,options_json,selectable_count,created_at)
		 SELECT source.message_id,map.phone_jid,source.question,source.options_json,source.selectable_count,source.created_at FROM polls source JOIN tmp_lid_dependent_map map ON map.lid_jid=source.chat_jid ORDER BY map.lid_jid`,
		`DELETE FROM polls WHERE chat_jid IN (SELECT lid_jid FROM tmp_lid_dependent_map)`,
		`INSERT INTO poll_votes (poll_message_id,chat_jid,voter,selected_json,voted_at)
		 SELECT source.poll_message_id,map.phone_jid,source.voter,source.selected_json,source.voted_at FROM poll_votes source JOIN tmp_lid_dependent_map map ON map.lid_jid=source.chat_jid ORDER BY map.lid_jid
 ON CONFLICT(poll_message_id,chat_jid,voter) DO UPDATE SET selected_json=excluded.selected_json,voted_at=excluded.voted_at
 WHERE excluded.voted_at>=poll_votes.voted_at`,
		`DELETE FROM poll_votes WHERE chat_jid IN (SELECT lid_jid FROM tmp_lid_dependent_map)`,
		`INSERT OR IGNORE INTO calls (call_id,chat_jid,from_jid,timestamp,is_from_me,call_type,is_group,result,duration_sec,ended_at,reason)
		 SELECT source.call_id,map.phone_jid,source.from_jid,source.timestamp,source.is_from_me,source.call_type,source.is_group,source.result,source.duration_sec,source.ended_at,source.reason FROM calls source JOIN tmp_lid_dependent_map map ON map.lid_jid=source.chat_jid ORDER BY map.lid_jid`,
		`DELETE FROM calls WHERE chat_jid IN (SELECT lid_jid FROM tmp_lid_dependent_map)`,
		`INSERT OR IGNORE INTO receipt_nonoriginals (chat_jid,message_id,expires_ms)
		 SELECT map.phone_jid,source.message_id,source.expires_ms FROM receipt_nonoriginals source JOIN tmp_lid_dependent_map map ON map.lid_jid=source.chat_jid ORDER BY map.lid_jid`,
		`DELETE FROM receipt_nonoriginals WHERE chat_jid IN (SELECT lid_jid FROM tmp_lid_dependent_map)`,
		`INSERT OR IGNORE INTO send_contacts (chat_jid)
		 SELECT map.phone_jid FROM send_contacts source JOIN tmp_lid_dependent_map map ON map.lid_jid=source.chat_jid ORDER BY map.lid_jid`,
		`DELETE FROM send_contacts WHERE chat_jid IN (SELECT lid_jid FROM tmp_lid_dependent_map)`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// Scan each dependent table once for leftovers. CROSS JOIN fixes the join order:
// candidates drive indexed LID-map and existing-destination lookups, never the
// other way around. No destination chat or migration guard record is created.
const lidDependentChatsSQL = `SELECT chat_jid FROM polls WHERE chat_jid LIKE '%@lid'
 UNION SELECT chat_jid FROM poll_votes WHERE chat_jid LIKE '%@lid'
 UNION SELECT chat_jid FROM calls WHERE chat_jid LIKE '%@lid'
 UNION SELECT chat_jid FROM receipt_nonoriginals WHERE chat_jid LIKE '%@lid'
 UNION SELECT chat_jid FROM send_contacts WHERE chat_jid LIKE '%@lid'`

func lidDependentMappingsSQL(alias string) string {
	return `WITH dependent_chats AS (` + lidDependentChatsSQL + `)
 SELECT source.chat_jid,lm.pn||'@s.whatsapp.net' FROM dependent_chats source
 CROSS JOIN ` + alias + `.whatsmeow_lid_map lm CROSS JOIN chats dest
 WHERE lm.lid=substr(source.chat_jid,1,length(source.chat_jid)-4)
 AND lm.lid!='' AND lm.pn!='' AND dest.jid=lm.pn||'@s.whatsapp.net'
 AND NOT EXISTS (SELECT 1 FROM lid_chat_migrations old
 WHERE old.lid_jid=source.chat_jid AND old.phone_jid!=lm.pn||'@s.whatsapp.net')`
}

func prepareLIDChatDependents(tx *sql.Tx, alias string) error {
	if _, err := tx.Exec(`CREATE TEMP TABLE tmp_lid_dependent_map(lid_jid TEXT PRIMARY KEY,phone_jid TEXT NOT NULL);
 INSERT INTO tmp_lid_dependent_map SELECT lid_jid,phone_jid FROM tmp_lid_to_phone`); err != nil {
		return err
	}
	//nolint:gosec // Fixed SQL and an internally generated attachment alias; no user input.
	_, err := tx.Exec(`INSERT OR IGNORE INTO tmp_lid_dependent_map ` + lidDependentMappingsSQL(alias))
	return err
}
