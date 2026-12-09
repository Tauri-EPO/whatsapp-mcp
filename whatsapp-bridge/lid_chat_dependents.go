package main

import (
	"database/sql"
	"fmt"

	waLog "go.mau.fi/whatsmeow/util/log"
)

const lidPollVoterIndex = `CREATE INDEX IF NOT EXISTS idx_messages_poll_voter
 ON messages(chat_jid,target_message_id,sender,sender_server) WHERE media_type='poll_vote'`

// Recover polls only with evidence in the destination archive, including rows
// stranded by older migrations. CROSS JOIN keeps the small dependent table on
// the outside: never probe the poll tables for every roster LID.
const lidPollMovesSQL = `SELECT * FROM (SELECT p.rowid AS source_rowid,
 COALESCE((SELECT m.chat_jid FROM messages m WHERE m.id=p.message_id AND m.chat_jid=lm.pn||'@s.whatsapp.net'),
 (SELECT m.chat_jid FROM messages m WHERE m.id=p.message_id AND m.chat_jid=a.alternate||'@s.whatsapp.net')) AS phone_jid
 FROM polls p CROSS JOIN %s.whatsmeow_lid_map lm
 LEFT JOIN tmp_lid_phone_alternates a ON a.pn=lm.pn
 WHERE p.chat_jid LIKE '%%@lid' AND lm.lid=substr(p.chat_jid,1,length(p.chat_jid)-4)
 AND lm.pn!='' AND p.chat_jid NOT IN (` + guardedLIDChatsSQL + `)
 ) WHERE phone_jid IS NOT NULL`

const lidCallMovesSQL = `SELECT * FROM (SELECT c.rowid AS source_rowid,
 COALESCE((SELECT dest.jid FROM chats dest WHERE dest.jid=lm.pn||'@s.whatsapp.net'),
 (SELECT dest.jid FROM chats dest WHERE dest.jid=a.alternate||'@s.whatsapp.net')) AS phone_jid
 FROM calls c CROSS JOIN %s.whatsmeow_lid_map lm
 LEFT JOIN tmp_lid_phone_alternates a ON a.pn=lm.pn
 WHERE c.chat_jid LIKE '%%@lid' AND lm.lid=substr(c.chat_jid,1,length(c.chat_jid)-4)
 AND lm.pn!='' AND c.chat_jid NOT IN (` + guardedLIDChatsSQL + `)
 ) WHERE phone_jid IS NOT NULL`

const lidStarMovesSQL = `SELECT * FROM (SELECT s.rowid AS source_rowid,
 COALESCE(
  (SELECT m.chat_jid FROM messages m WHERE m.id=s.message_id AND m.chat_jid=lm.pn||'@s.whatsapp.net'),
  (SELECT m.chat_jid FROM messages m WHERE m.id=s.message_id AND m.chat_jid=a.alternate||'@s.whatsapp.net'),
  (SELECT dest.jid FROM chats dest WHERE dest.jid=lm.pn||'@s.whatsapp.net'),
  (SELECT dest.jid FROM chats dest WHERE dest.jid=a.alternate||'@s.whatsapp.net'),
  (SELECT dest.chat_jid FROM starred_messages dest WHERE dest.message_id=s.message_id AND dest.chat_jid=lm.pn||'@s.whatsapp.net'),
  (SELECT dest.chat_jid FROM starred_messages dest WHERE dest.message_id=s.message_id AND dest.chat_jid=a.alternate||'@s.whatsapp.net')
 ) AS phone_jid
 FROM starred_messages s CROSS JOIN %s.whatsmeow_lid_map lm
 LEFT JOIN tmp_lid_phone_alternates a ON a.pn=lm.pn
 WHERE s.chat_jid LIKE '%%@lid' AND lm.lid=substr(s.chat_jid,1,length(s.chat_jid)-4)
 AND lm.pn!='' AND s.chat_jid NOT IN (` + guardedLIDChatsSQL + `)
 ) WHERE phone_jid IS NOT NULL`

// Filter computed identities before materializing: a migrated archive creates
// no temporary vote rows, while bare voters with namespace proof still work.
const lidVoteRekeysSQL = `SELECT source_rowid,poll_message_id,chat_jid,voter,selected_json,voted_at FROM (
 SELECT v.rowid AS source_rowid,v.poll_message_id,
 COALESCE((SELECT m.chat_jid FROM messages m WHERE m.id=v.poll_message_id AND m.chat_jid=cm.pn||'@s.whatsapp.net'),
 (SELECT m.chat_jid FROM messages m WHERE m.id=v.poll_message_id AND m.chat_jid=ca.alternate||'@s.whatsapp.net'),v.chat_jid) AS chat_jid,
 CASE WHEN vm.pn IS NOT NULL AND vm.pn!='' AND vm.lid||'@lid' NOT IN (%s)
 AND NOT EXISTS(SELECT 1 FROM %s.whatsmeow_lid_map known WHERE known.pn=vm.lid)
 AND (v.voter LIKE '%%@lid' OR (v.voter=vm.lid AND v.chat_jid IN (vm.lid||'@lid',vm.pn||'@s.whatsapp.net',va.alternate||'@s.whatsapp.net'))
 OR EXISTS(SELECT 1 FROM messages author
 WHERE author.chat_jid=v.chat_jid AND author.media_type='poll_vote'
 AND author.sender=v.voter AND author.target_message_id=v.poll_message_id
 AND (author.sender_server='lid' OR (author.sender_server IS NULL
 AND NOT EXISTS(SELECT 1 FROM messages number
 WHERE number.chat_jid=v.chat_jid AND number.media_type='poll_vote' AND number.target_message_id=v.poll_message_id
 AND number.sender=v.voter AND number.sender_server='s.whatsapp.net'))))
 OR (v.voter=vm.lid AND EXISTS(SELECT 1 FROM messages migrated
 WHERE migrated.chat_jid=v.chat_jid AND migrated.media_type='poll_vote' AND migrated.target_message_id=v.poll_message_id
 AND migrated.sender=vm.pn AND migrated.sender_server='s.whatsapp.net')
 AND NOT EXISTS(SELECT 1 FROM messages number
 WHERE number.chat_jid=v.chat_jid AND number.media_type='poll_vote' AND number.target_message_id=v.poll_message_id
 AND number.sender=v.voter AND number.sender_server='s.whatsapp.net')))
 THEN CASE WHEN v.chat_jid IN (vm.lid||'@lid',vm.pn||'@s.whatsapp.net',va.alternate||'@s.whatsapp.net')
 THEN replace(COALESCE(
 CASE WHEN v.chat_jid IN (vm.pn||'@s.whatsapp.net',va.alternate||'@s.whatsapp.net') THEN v.chat_jid END,
 (SELECT m.chat_jid FROM messages m WHERE m.id=v.poll_message_id AND m.chat_jid=vm.pn||'@s.whatsapp.net'),
 (SELECT m.chat_jid FROM messages m WHERE m.id=v.poll_message_id AND m.chat_jid=va.alternate||'@s.whatsapp.net'),
 vm.pn||'@s.whatsapp.net'),'@s.whatsapp.net','')
 ELSE vm.pn END ELSE v.voter END AS voter,v.selected_json,v.voted_at,
 v.chat_jid AS original_chat,v.voter AS original_voter
 FROM poll_votes v
 LEFT JOIN %s.whatsmeow_lid_map cm ON cm.lid=CASE WHEN v.chat_jid LIKE '%%@lid' THEN substr(v.chat_jid,1,length(v.chat_jid)-4) END
 LEFT JOIN %s.whatsmeow_lid_map vm ON vm.lid=CASE WHEN v.voter LIKE '%%@lid' THEN substr(v.voter,1,length(v.voter)-4) ELSE v.voter END
 LEFT JOIN tmp_lid_phone_alternates ca ON ca.pn=cm.pn
 LEFT JOIN tmp_lid_phone_alternates va ON va.pn=vm.pn
 WHERE v.chat_jid NOT IN (%s)
 AND (v.chat_jid NOT LIKE '%%@lid' OR EXISTS(SELECT 1 FROM messages m WHERE m.id=v.poll_message_id
 AND m.chat_jid IN (cm.pn||'@s.whatsapp.net',ca.alternate||'@s.whatsapp.net')))
 ) WHERE chat_jid IS NOT original_chat OR voter IS NOT original_voter`

// A newer vote wins, but an equal-time undecodable copy cannot erase a
// decoded selection. This only merges archived copies, not separate live events.
const lidPollVoteWinsSQL = `excluded.voted_at > poll_votes.voted_at OR
 (excluded.voted_at = poll_votes.voted_at AND
 (excluded.selected_json IS NOT NULL OR poll_votes.selected_json IS NULL))`

// A call_log row beats a live row. Within the same source, terminal outcomes
// beat non-terminal ones, ended beats other terminal outcomes, and equal ranks
// prefer a non-null or longer duration.
const lidCallConflictWinsSQL = `(excluded.source='call_log' AND calls.source!='call_log')
 OR (excluded.source=calls.source AND (
  CASE excluded.result WHEN 'ended' THEN 3 WHEN 'missed' THEN 2 WHEN 'unanswered' THEN 2 WHEN 'rejected' THEN 2 WHEN 'failed' THEN 2 WHEN 'answered' THEN 1 ELSE 0 END
  > CASE calls.result WHEN 'ended' THEN 3 WHEN 'missed' THEN 2 WHEN 'unanswered' THEN 2 WHEN 'rejected' THEN 2 WHEN 'failed' THEN 2 WHEN 'answered' THEN 1 ELSE 0 END
  OR (
   CASE excluded.result WHEN 'ended' THEN 3 WHEN 'missed' THEN 2 WHEN 'unanswered' THEN 2 WHEN 'rejected' THEN 2 WHEN 'failed' THEN 2 WHEN 'answered' THEN 1 ELSE 0 END
   = CASE calls.result WHEN 'ended' THEN 3 WHEN 'missed' THEN 2 WHEN 'unanswered' THEN 2 WHEN 'rejected' THEN 2 WHEN 'failed' THEN 2 WHEN 'answered' THEN 1 ELSE 0 END
   AND excluded.duration_sec IS NOT NULL AND (calls.duration_sec IS NULL OR excluded.duration_sec > calls.duration_sec)
  )
 ))`

type lidDependentCounts struct{ polls, votes, calls, receipts, contacts, starred int64 }

func (c lidDependentCounts) log(logger waLog.Logger) bool {
	if c.polls+c.votes+c.calls+c.receipts+c.contacts+c.starred == 0 {
		return false
	}
	logger.Infof("LID dependent migration complete: polls=%d poll_votes=%d calls=%d receipt_nonoriginals=%d send_contacts=%d starred_messages=%d", c.polls, c.votes, c.calls, c.receipts, c.contacts, c.starred)
	return true
}

func migrateLIDChatDependents(tx *sql.Tx, alias string) (lidDependentCounts, error) {
	var counts lidDependentCounts
	if err := prepareLIDDependentAlternates(tx, alias); err != nil {
		return counts, err
	}
	if _, err := tx.Exec(`CREATE TEMP TABLE tmp_lid_poll_moves AS ` + fmt.Sprintf(lidPollMovesSQL, alias)); err != nil {
		return counts, err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tmp_lid_poll_moves`).Scan(&counts.polls); err != nil {
		return counts, err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO polls(message_id,chat_jid,question,options_json,selectable_count,created_at)
 SELECT p.message_id,m.phone_jid,p.question,p.options_json,p.selectable_count,p.created_at
 FROM tmp_lid_poll_moves m JOIN polls p ON p.rowid=m.source_rowid;
 DELETE FROM polls WHERE rowid IN (SELECT source_rowid FROM tmp_lid_poll_moves);
 DROP TABLE tmp_lid_poll_moves;`); err != nil {
		return counts, err
	}
	// Live/history votes store the resolved bare User, not a full JID. Resolve
	// explicit LIDs, or bare voters backed by a matching LID-authored pointer.
	// A direct chat's own LID user is also namespace evidence when rekeying
	// that chat, even if an undecodable vote never had a pointer message.
	// A mapped phone author's pointer can prove an earlier sender rewrite,
	// unless the bare voter also has a phone-namespace pointer for that poll.
	// Legacy NULL-namespace pointers are evidence under that same exclusion.
	// A known phone user always stays in its own namespace.
	if _, err := tx.Exec(`CREATE TEMP TABLE tmp_lid_votes AS ` + fmt.Sprintf(lidVoteRekeysSQL, guardedLIDChatsSQL, alias, alias, alias, guardedLIDChatsSQL)); err != nil {
		return counts, err
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tmp_lid_votes`).Scan(&counts.votes); err != nil {
		return counts, err
	}
	if _, err := tx.Exec(`DELETE FROM poll_votes WHERE rowid IN (SELECT source_rowid FROM tmp_lid_votes);
 INSERT INTO poll_votes(poll_message_id,chat_jid,voter,selected_json,voted_at)
 SELECT poll_message_id,chat_jid,voter,selected_json,voted_at FROM tmp_lid_votes WHERE true ORDER BY voted_at,selected_json IS NOT NULL,source_rowid
 ON CONFLICT(poll_message_id,chat_jid,voter) DO UPDATE SET selected_json=excluded.selected_json,voted_at=excluded.voted_at
 WHERE ` + lidPollVoteWinsSQL + `;
 DROP TABLE tmp_lid_votes;`); err != nil {
		return counts, err
	}
	if _, err := tx.Exec(`CREATE TEMP TABLE tmp_lid_call_moves AS ` + fmt.Sprintf(lidCallMovesSQL, alias)); err != nil {
		return counts, err
	}
	if _, err := tx.Exec(`CREATE TEMP TABLE tmp_lid_star_moves AS ` + fmt.Sprintf(lidStarMovesSQL, alias)); err != nil {
		return counts, err
	}
	if err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM tmp_lid_call_moves),
 (SELECT COUNT(*) FROM receipt_nonoriginals n JOIN tmp_lid_to_phone m ON m.lid_jid=n.chat_jid),
 (SELECT COUNT(*) FROM send_contacts s JOIN tmp_lid_to_phone m ON m.lid_jid=s.chat_jid),
 (SELECT COUNT(*) FROM tmp_lid_star_moves)`).Scan(&counts.calls, &counts.receipts, &counts.contacts, &counts.starred); err != nil {
		return counts, err
	}
	// from_jid keeps the received wire namespace; only chat_jid becomes canonical.
	if _, err := tx.Exec(`INSERT INTO calls(call_id,chat_jid,from_jid,timestamp,is_from_me,call_type,is_group,result,duration_sec,ended_at,reason,source)
 SELECT c.call_id,m.phone_jid,c.from_jid,c.timestamp,c.is_from_me,c.call_type,c.is_group,c.result,c.duration_sec,c.ended_at,c.reason,c.source
 FROM tmp_lid_call_moves m JOIN calls c ON c.rowid=m.source_rowid WHERE true
 ON CONFLICT(call_id,chat_jid) DO UPDATE SET
  from_jid=CASE WHEN excluded.source='call_log' THEN COALESCE(NULLIF(excluded.from_jid,''),calls.from_jid) ELSE calls.from_jid END,
  timestamp=CASE WHEN excluded.source='call_log' THEN COALESCE(excluded.timestamp,calls.timestamp) ELSE calls.timestamp END,
  is_from_me=CASE WHEN excluded.source='call_log' THEN excluded.is_from_me ELSE calls.is_from_me END,
  call_type=CASE WHEN excluded.source='call_log' THEN excluded.call_type ELSE calls.call_type END,
  is_group=CASE WHEN excluded.source='call_log' THEN excluded.is_group ELSE calls.is_group END,
  result=excluded.result,ended_at=excluded.ended_at,duration_sec=excluded.duration_sec,
  reason=CASE WHEN excluded.source='call_log' THEN COALESCE(NULLIF(excluded.reason,''),calls.reason) ELSE excluded.reason END,
  source=excluded.source
 WHERE ` + lidCallConflictWinsSQL + `;
 DELETE FROM calls WHERE rowid IN (SELECT source_rowid FROM tmp_lid_call_moves);
 DROP TABLE tmp_lid_call_moves;
 INSERT INTO starred_messages(chat_jid,message_id,starred,updated_at)
 SELECT m.phone_jid,s.message_id,s.starred,s.updated_at
 FROM tmp_lid_star_moves m JOIN starred_messages s ON s.rowid=m.source_rowid WHERE true
 ORDER BY s.updated_at ASC, s.starred DESC, m.source_rowid ASC
 ON CONFLICT(chat_jid,message_id) DO UPDATE SET starred=excluded.starred,updated_at=excluded.updated_at
 WHERE excluded.updated_at > starred_messages.updated_at
    OR (excluded.updated_at = starred_messages.updated_at AND excluded.starred = 0);
 DELETE FROM starred_messages WHERE rowid IN (SELECT source_rowid FROM tmp_lid_star_moves);
 DROP TABLE tmp_lid_star_moves;
 INSERT INTO receipt_nonoriginals(chat_jid,message_id,expires_ms)
 SELECT m.phone_jid,n.message_id,n.expires_ms FROM receipt_nonoriginals n JOIN tmp_lid_to_phone m ON m.lid_jid=n.chat_jid WHERE true
 ON CONFLICT(chat_jid,message_id) DO UPDATE SET expires_ms=MIN(receipt_nonoriginals.expires_ms,excluded.expires_ms);
 DELETE FROM receipt_nonoriginals WHERE chat_jid IN (SELECT lid_jid FROM tmp_lid_to_phone);
 INSERT OR IGNORE INTO send_contacts(chat_jid)
 SELECT m.phone_jid FROM send_contacts s JOIN tmp_lid_to_phone m ON m.lid_jid=s.chat_jid;
 DELETE FROM send_contacts WHERE chat_jid IN (SELECT lid_jid FROM tmp_lid_to_phone);`); err != nil {
		return counts, err
	}
	// chat_labels deliberately retains its source namespace: readers choose
	// the highest action_ms across permitted twins, including removal tombstones.
	// Old nonoriginal receipt keys expire normally after two minutes; old send
	// contact keys remain readable through the send-budget path's twin lookup.
	_, err := tx.Exec(`DROP TABLE tmp_lid_phone_alternates`)
	return counts, err
}

// Apply the existing Go ninth-digit rule only to mapped dependent candidates.
// Drain the cursor before creating/writing the temp table in this transaction.
func prepareLIDDependentAlternates(tx *sql.Tx, alias string) error {
	rows, err := tx.Query(fmt.Sprintf(`SELECT DISTINCT lm.pn FROM (
 SELECT substr(chat_jid,1,length(chat_jid)-4) AS lid FROM polls WHERE chat_jid LIKE '%%@lid'
 UNION SELECT substr(chat_jid,1,length(chat_jid)-4) FROM calls WHERE chat_jid LIKE '%%@lid'
 UNION SELECT substr(chat_jid,1,length(chat_jid)-4) FROM starred_messages WHERE chat_jid LIKE '%%@lid'
 UNION SELECT substr(chat_jid,1,length(chat_jid)-4) FROM poll_votes WHERE chat_jid LIKE '%%@lid'
 UNION SELECT CASE WHEN voter LIKE '%%@lid' THEN substr(voter,1,length(voter)-4) ELSE voter END FROM poll_votes
 ) candidate CROSS JOIN %s.whatsmeow_lid_map lm WHERE lm.lid=candidate.lid AND lm.pn!=''`, alias))
	if err != nil {
		return err
	}
	var phones []string
	for rows.Next() {
		var phone string
		if err := rows.Scan(&phone); err != nil {
			_ = rows.Close()
			return err
		}
		phones = append(phones, phone)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TEMP TABLE tmp_lid_phone_alternates(pn TEXT PRIMARY KEY,alternate TEXT NOT NULL)`); err != nil {
		return err
	}
	for _, phone := range phones {
		if alternate := brMobileAlternate(phone); alternate != "" {
			if _, err := tx.Exec(`INSERT INTO tmp_lid_phone_alternates VALUES (?,?)`, phone, alternate); err != nil {
				return err
			}
		}
	}
	return nil
}
