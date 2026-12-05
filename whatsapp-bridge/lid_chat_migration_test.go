package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLIDCollisionMerge(t *testing.T) {
	for _, tc := range []struct {
		name, phoneContent, phoneKey string
		edited                       bool
		merged                       int
	}{
		{"fill", "", "", false, 1},
		{"complete", "phone text", "phone key", false, 0},
		{"credential_stub", "", "phone key", false, 0},
		{"edited", "", "phone key", true, 0},
		{"edited_empty_stub", "", "", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			log := &recordingLogger{}
			for _, chat := range []string{"111@lid", "222@s.whatsapp.net"} {
				if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES (?)`, chat); err != nil {
					t.Fatal(err)
				}
				if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,content,timestamp) VALUES ('COLLISION',?,'alice','','2026-03-01 10:00:00+00:00')`, chat); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ms.db.Exec(`UPDATE messages SET content='source text',media_type='document',filename='source.pdf',url='https://example.com/source',media_key=x'01',file_sha256=x'02',file_enc_sha256=x'03',file_length=42,direct_path='/source',media_presentation='{}',media_retry_chat='111@lid',media_retry_sender='111@lid',timestamp='2026-03-01 11:00:00+00:00' WHERE chat_jid='111@lid'`); err != nil {
				t.Fatal(err)
			}
			edit := 0
			if tc.edited {
				edit = 1
			}
			if _, err := ms.db.Exec(`UPDATE messages SET content=?,media_key=?,message_edit_timestamp=? WHERE chat_jid='222@s.whatsapp.net'`, tc.phoneContent, tc.phoneKey, edit); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, log); err != nil {
					t.Fatal(err)
				}
			}
			var content, snapshot string
			if err := ms.db.QueryRow(`SELECT content,COALESCE(media_type,'')||'|'||COALESCE(filename,'')||'|'||COALESCE(url,'')||'|'||hex(media_key)||'|'||hex(file_sha256)||'|'||hex(file_enc_sha256)||'|'||COALESCE(file_length,'')||'|'||COALESCE(direct_path,'')||'|'||COALESCE(media_presentation,'')||'|'||timestamp||'|'||COALESCE(media_retry_chat,'')||'|'||COALESCE(media_retry_sender,'') FROM messages WHERE id='COLLISION' AND chat_jid='222@s.whatsapp.net'`).Scan(&content, &snapshot); err != nil {
				t.Fatal(err)
			}
			if tc.name == "fill" {
				if content != "source text" || snapshot != "document|source.pdf|https://example.com/source|01|02|03|42|/source|{}|2026-03-01 11:00:00+00:00|111@lid|111@lid" {
					t.Fatalf("incomplete merge: %q %q", content, snapshot)
				}
			} else if content != tc.phoneContent || !strings.Contains(snapshot, "2026-03-01 10:00:00+00:00") || strings.Contains(snapshot, "source") {
				t.Fatalf("changed complete/edited row: %q %q", content, snapshot)
			}
			if queryMessageCount(ms, "111@lid") != 0 {
				t.Fatal("LID twin survived")
			}
			want := "collisions=1 merged=0"
			if tc.merged == 1 {
				want = "collisions=1 merged=1"
			}
			if !strings.Contains(log.String(), want) {
				t.Fatal(log.String())
			}
		})
	}
}

func TestGuardedLIDStartupPreservesAllIdentities(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	now := time.Now()
	ms.pendingNow = func() time.Time { return now }
	for _, statement := range []string{
		`INSERT INTO lid_chat_migrations VALUES ('111@lid','222@s.whatsapp.net','2026-03-01 10:00:00+00:00')`,
		`INSERT INTO chats(jid) VALUES ('111@lid')`,
		`INSERT INTO messages(id,chat_jid,sender,sender_server) VALUES ('KEEP','111@lid','111','lid')`,
	} {
		if _, err := ms.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ms.db.Exec(`INSERT INTO pending_edits(chat_jid,target_id,sender,sender_server,is_from_me,edit_timestamp,content,mentions,arrived_ms,expires_ms) VALUES ('111@lid','LATER','111','lid',0,10,'edit','[]',?,?)`, now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO pending_receipts VALUES ('111@lid','LATER','111','lid','read',?,?,?)`, dbTime(now), now.UnixMilli(), now.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn='444'`)
	if err := ms.migratePendingMetadataChats(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDSendersToPhones(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateSenderNamespaces(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	var sender, server string
	if err := ms.db.QueryRow(`SELECT sender,sender_server FROM messages WHERE id='KEEP' AND chat_jid='111@lid'`).Scan(&sender, &server); err != nil || sender != "111" || server != "lid" {
		t.Fatalf("rewritten identity: %s %s %v", sender, server, err)
	}
	for _, table := range []string{"pending_edits", "pending_receipts"} {
		var total, kept int
		if err := ms.db.QueryRow(`SELECT COUNT(*),COUNT(CASE WHEN chat_jid='111@lid' THEN 1 END) FROM `+table).Scan(&total, &kept); err != nil || total != 1 || kept != 1 {
			t.Fatalf("%s moved: %d/%d %v", table, kept, total, err)
		}
	}
}

func TestGuardedLIDSenderInGroupAndQuietRestart(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	log := &recordingLogger{}
	now := time.Now()
	ms.pendingNow = func() time.Time { return now }
	for _, stmt := range []string{
		`INSERT INTO lid_chat_migrations VALUES ('111@lid','222@s.whatsapp.net','2026-03-01 10:00:00+00:00')`,
		`INSERT INTO chats(jid) VALUES ('120363000000000001@g.us')`,
		`INSERT INTO messages(id,chat_jid,sender,sender_server) VALUES ('KNOWN','120363000000000001@g.us','111','lid'),('UNKNOWN','120363000000000001@g.us','111',NULL)`,
	} {
		if _, err := ms.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ms.db.Exec(`INSERT INTO pending_edits VALUES ('120363000000000001@g.us','LATER','111','lid',0,10,'edit','[]',?,?)`, now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO pending_receipts VALUES ('120363000000000001@g.us','LATER','111','lid','read',?,?,?)`, dbTime(now), now.UnixMilli(), now.Add(time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn='444'`)
	for range 2 {
		if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, log); err != nil {
			t.Fatal(err)
		}
		if err := ms.MigrateLegacyLIDSendersToPhones(path, log); err != nil {
			t.Fatal(err)
		}
		if err := ms.MigrateSenderNamespaces(path, log); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE sender='111' AND ((id='KNOWN' AND sender_server='lid') OR (id='UNKNOWN' AND sender_server IS NULL))`).Scan(&n); err != nil || n != 2 {
		t.Fatal("guarded group senders changed", n, err)
	}
	if strings.Contains(log.String(), "LID sender migration complete") || strings.Count(log.String(), "LID sender migration: nothing to migrate") != 2 {
		t.Fatal(log.String())
	}
	for _, query := range []string{
		`SELECT COUNT(*) FROM pending_edits WHERE chat_jid='120363000000000001@g.us' AND sender='111' AND sender_server='lid'`,
		`SELECT COUNT(*) FROM pending_receipts WHERE chat_jid='120363000000000001@g.us' AND recipient='111' AND recipient_server='lid'`,
	} {
		if err := ms.db.QueryRow(query).Scan(&n); err != nil || n != 1 {
			t.Fatal("pending identity changed", n, err)
		}
	}
}

func TestLIDChatDependentTables(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		for _, withMessages := range []bool{false, true} {
			for _, existingDest := range []bool{false, true} {
				t.Run(fmt.Sprintf("guarded=%v/messages=%v/destination=%v", guarded, withMessages, existingDest), func(t *testing.T) {
					ms := newTestMessageStore(t)
					path := lidCollisionMapping(t)
					now := time.Now()
					ms.pendingNow = func() time.Time { return now }
					if guarded {
						if _, err := ms.db.Exec(`INSERT INTO lid_chat_migrations VALUES ('111@lid','444@s.whatsapp.net','2026-03-01 10:00:00+00:00')`); err != nil {
							t.Fatal(err)
						}
					}
					canMove := !guarded && (withMessages || existingDest)
					if existingDest {
						if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net')`); err != nil {
							t.Fatal(err)
						}
					}
					if withMessages {
						if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid')`); err != nil {
							t.Fatal(err)
						}
						if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,media_type,content) VALUES ('ONLY','111@lid','poll','question')`); err != nil {
							t.Fatal(err)
						}
					}
					for _, chat := range []string{"111@lid", "222@s.whatsapp.net"} {
						ids := []string{"DUP"}
						question := "phone"
						option := "B"
						labeled := 0
						expires := now.Add(time.Minute).UnixMilli()
						if chat == "111@lid" {
							ids = append(ids, "ONLY")
							question = "source"
							option = "A"
							labeled = 1
							expires = now.Add(90 * time.Second).UnixMilli()
						}
						for _, id := range ids {
							if err := ms.StorePoll(id, chat, &pollCreation{Question: question, Options: []string{option}, SelectableCount: 1}, now); err != nil {
								t.Fatal(err)
							}
							voteAt := now
							if chat == "222@s.whatsapp.net" {
								voteAt = now.Add(time.Second)
							}
							if err := ms.StorePollVote(id, chat, "alice", []string{option}, voteAt); err != nil {
								t.Fatal(err)
							}
							for _, write := range []struct {
								query string
								args  []any
							}{
								{`INSERT INTO calls(call_id,chat_jid,result,timestamp) VALUES (?,?,?,?)`, []any{id, chat, question, dbTime(now)}},
								{`INSERT INTO chat_labels VALUES (?,?,?,?,?)`, []any{chat, id, labeled, dbTime(now), now.UnixMilli()}},
								{`INSERT INTO receipt_nonoriginals VALUES (?,?,?)`, []any{chat, id, expires}},
							} {
								if _, err := ms.db.Exec(write.query, write.args...); err != nil {
									t.Fatal(err)
								}
							}
						}
						if _, err := ms.db.Exec(`INSERT INTO send_contacts VALUES (?)`, chat); err != nil {
							t.Fatal(err)
						}
					}
					for range 2 {
						if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
							t.Fatal(err)
						}
					}
					if !withMessages {
						var chats, pairs int
						if err := ms.db.QueryRow(`SELECT COUNT(*) FROM chats`).Scan(&chats); err != nil || chats != map[bool]int{false: 0, true: 1}[existingDest] {
							t.Fatal("phantom chat", chats, err)
						}
						if err := ms.db.QueryRow(`SELECT COUNT(*) FROM lid_chat_migrations`).Scan(&pairs); err != nil || (!guarded && pairs != 0) {
							t.Fatal("phantom migrated pair", pairs, err)
						}
					}
					for _, table := range []string{"polls", "poll_votes", "calls", "chat_labels", "receipt_nonoriginals", "send_contacts"} {
						var source, dest int
						if err := ms.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE chat_jid='111@lid'`).Scan(&source); err != nil {
							t.Fatal(err)
						}
						if err := ms.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE chat_jid='222@s.whatsapp.net'`).Scan(&dest); err != nil {
							t.Fatal(err)
						}
						wantSource, wantDest := 0, 2
						if table == "send_contacts" {
							wantDest = 1
						}
						if !canMove || table == "chat_labels" {
							wantSource, wantDest = 2, 1
							if table == "send_contacts" {
								wantSource = 1
							}
						}
						if source != wantSource || dest != wantDest {
							t.Fatalf("%s: source/destination %d/%d want %d/%d", table, source, dest, wantSource, wantDest)
						}
					}
					dup, err := ms.PollResults("DUP", "222@s.whatsapp.net")
					if err != nil || dup.Question != "phone" || len(dup.Votes) != 1 || dup.Votes[0].Selected[0] != "B" {
						t.Fatal("phone poll collision changed", dup, err)
					}
					if canMove {
						only, err := ms.PollResults("ONLY", "222@s.whatsapp.net")
						if err != nil || only.Question != "source" || only.TotalVoters != 1 {
							t.Fatal("migrated poll/votes not found", only, err)
						}
					}
					var result string
					var labeled int
					var expiry int64
					if err := ms.db.QueryRow(`SELECT result FROM calls WHERE call_id='DUP' AND chat_jid='222@s.whatsapp.net'`).Scan(&result); err != nil || result != "phone" {
						t.Fatal(result, err)
					}
					if err := ms.db.QueryRow(`SELECT labeled FROM chat_labels WHERE label_id='DUP' AND chat_jid='222@s.whatsapp.net'`).Scan(&labeled); err != nil || labeled != 0 {
						t.Fatal(labeled, err)
					}
					if err := ms.db.QueryRow(`SELECT expires_ms FROM receipt_nonoriginals WHERE message_id='DUP' AND chat_jid='222@s.whatsapp.net'`).Scan(&expiry); err != nil || expiry != now.Add(time.Minute).UnixMilli() {
						t.Fatal(expiry, err)
					}
				})
			}
		}
	}
}

func changeLIDMap(t *testing.T, path, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	boundPool(db, sessionPoolConns)
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

func TestLIDDependentRecoveryQueryPlan(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	conn, err := ms.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(context.Background(), `ATTACH DATABASE ? AS plan_session`, path); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `DETACH DATABASE plan_session`) }()
	rows, err := conn.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+lidDependentMappingsSQL("plan_session"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "\n")
	t.Log(joined)
	if strings.Contains(joined, "SCAN lm") || strings.Contains(joined, "SCAN dest") || !strings.Contains(joined, "SEARCH lm") || !strings.Contains(joined, "SEARCH dest") {
		t.Fatal("leftovers must drive indexed lookups", joined)
	}
	for _, table := range []string{"polls", "poll_votes", "calls", "receipt_nonoriginals", "send_contacts"} {
		if strings.Count(joined, "SCAN "+table+"\n")+strings.Count(joined, "SCAN "+table+" USING") != 1 {
			t.Fatal("expected one scan per dependent table", table, joined)
		}
	}
}

func TestLIDVoteMigrationKeepsNewest(t *testing.T) {
	for _, lidNewer := range []bool{false, true} {
		for _, leftover := range []bool{false, true} {
			t.Run(fmt.Sprintf("lidNewer=%v/leftover=%v", lidNewer, leftover), func(t *testing.T) {
				ms := newTestMessageStore(t)
				path := lidCollisionMapping(t)
				at := time.Now().Truncate(time.Second)
				chat := "111@lid"
				if leftover {
					chat = "222@s.whatsapp.net"
				}
				if err := ms.StoreChat(chat, "Alice", at); err != nil {
					t.Fatal(err)
				}
				for _, target := range []string{"111@lid", "222@s.whatsapp.net"} {
					if err := ms.StorePoll("VOTE", target, &pollCreation{Question: "question", Options: []string{"A", "B"}, SelectableCount: 1}, at); err != nil {
						t.Fatal(err)
					}
				}
				lidAt, phoneAt := at, at.Add(time.Second)
				want := "B"
				if lidNewer {
					lidAt, phoneAt = phoneAt, lidAt
					want = "A"
				}
				if err := ms.StorePollVote("VOTE", "111@lid", "alice", []string{"A"}, lidAt); err != nil {
					t.Fatal(err)
				}
				if err := ms.StorePollVote("VOTE", "222@s.whatsapp.net", "alice", []string{"B"}, phoneAt); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
						t.Fatal(err)
					}
				}
				got, err := ms.PollResults("VOTE", "222@s.whatsapp.net")
				if err != nil || len(got.Votes) != 1 || len(got.Votes[0].Selected) != 1 || got.Votes[0].Selected[0] != want {
					t.Fatal("newer vote lost", got, err)
				}
			})
		}
	}
}

func TestLIDCollisionRetainsEditStateAndFTS(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	if _, err := ensureMessagesFTS(ms.db); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO chats(jid) VALUES ('111@lid'),('222@s.whatsapp.net')`,
		`INSERT INTO messages(id,chat_jid,sender,sender_server,content,timestamp,is_from_me,message_edit_timestamp,original_content,mentions) VALUES ('EDIT','111@lid','222','s.whatsapp.net','newword','2026-03-01 10:00:00+00:00',0,2000,'oldword','[]'),('EDIT','222@s.whatsapp.net','222','s.whatsapp.net','','2026-03-01 10:00:00+00:00',0,0,NULL,NULL)`,
	} {
		if _, err := ms.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	older := incomingEdit("EDIT", "olderword", 1000).EditedMessage.Message.ProtocolMessage
	if err := ms.ApplyMessageEdit("222@s.whatsapp.net", "222@s.whatsapp.net", false, older, time.Now()); err != nil {
		t.Fatal(err)
	}
	var content, original string
	var stamp int64
	if err := ms.db.QueryRow(`SELECT content,original_content,message_edit_timestamp FROM messages WHERE id='EDIT'`).Scan(&content, &original, &stamp); err != nil || content != "newword" || original != "oldword" || stamp != 2000 {
		t.Fatalf("lost edit state: %q %q %d %v", content, original, stamp, err)
	}
	var found int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'oldword'`).Scan(&found); err != nil || found != 1 {
		t.Fatalf("pre-edit FTS lost: %d %v", found, err)
	}
}

func TestLIDCollisionTypedPayload(t *testing.T) {
	for _, kind := range []string{"reaction", "location", "poll_vote", "poll"} {
		for _, typed := range []bool{false, true} {
			t.Run(kind+fmt.Sprint(typed), func(t *testing.T) {
				ms := newTestMessageStore(t)
				path := lidCollisionMapping(t)
				for _, stmt := range []string{
					`INSERT INTO chats(jid) VALUES ('111@lid'),('222@s.whatsapp.net')`,
					`INSERT INTO messages(id,chat_jid,content) VALUES ('TYPE','111@lid','payload'),('TYPE','222@s.whatsapp.net','')`,
				} {
					if _, err := ms.db.Exec(stmt); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := ms.db.Exec(`UPDATE messages SET media_type=?,target_message_id='TARGET',location='{"latitude":1}',view_once=1,forwarding_score=2 WHERE chat_jid='111@lid'`, kind); err != nil {
					t.Fatal(err)
				}
				if typed {
					if _, err := ms.db.Exec(`UPDATE messages SET media_type='location',content='',location='{"latitude":2}',target_message_id='OWN',view_once=0,forwarding_score=3 WHERE chat_jid='222@s.whatsapp.net'`); err != nil {
						t.Fatal(err)
					}
				}
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
					t.Fatal(err)
				}
				var content, media, pointer, location string
				var once, forward int
				if err := ms.db.QueryRow(`SELECT content,media_type,target_message_id,location,view_once,forwarding_score FROM messages WHERE id='TYPE'`).Scan(&content, &media, &pointer, &location, &once, &forward); err != nil {
					t.Fatal(err)
				}
				if typed {
					if content != "" || media != "location" || pointer != "OWN" || location != `{"latitude":2}` || once != 0 || forward != 3 {
						t.Fatal("typed destination changed")
					}
				} else if content != "payload" || media != kind || pointer != "TARGET" || location != `{"latitude":1}` || once != 1 || forward != 2 {
					t.Fatal("hybrid payload", content, media, pointer, location, once, forward)
				}
			})
		}
	}
}

func TestLIDGuardResolutionAfterConfirmedMapping(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	for _, stmt := range []string{
		`INSERT INTO lid_chat_migrations VALUES ('111@lid','222@s.whatsapp.net','2026-03-01 10:00:00+00:00')`,
		`INSERT INTO chats(jid) VALUES ('111@lid')`,
		`INSERT INTO messages(id,chat_jid,content) VALUES ('RESOLVE','111@lid','retained')`,
	} {
		if _, err := ms.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn='444'`)
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	if queryMessageCount(ms, "111@lid") != 1 {
		t.Fatal("guard did not hold")
	}
	// Operator action with the bridge stopped, after backup and confirmation.
	if _, err := ms.db.Exec(`DELETE FROM lid_chat_migrations WHERE lid_jid='111@lid'`); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	var phone string
	if err := ms.db.QueryRow(`SELECT phone_jid FROM lid_chat_migrations WHERE lid_jid='111@lid'`).Scan(&phone); err != nil || phone != "444@s.whatsapp.net" || queryMessageCount(ms, phone) != 1 || queryMessageCount(ms, "111@lid") != 0 {
		t.Fatal("confirmed mapping not recorded", phone, err)
	}
}

func TestLIDMigrationRefusesChangedMapping(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	log := &recordingLogger{}
	if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid'),('333@lid')`); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid) VALUES ('old','111@lid')`); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, log); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid')`); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid) VALUES ('stay','111@lid'),('move','333@lid')`); err != nil {
		t.Fatal(err)
	}
	// Mutate the session file on its own bounded handle; no pooled ATTACH state.
	changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn='444' WHERE lid='111'; INSERT INTO whatsmeow_lid_map VALUES ('333','222')`)
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, log); err != nil {
		t.Fatal(err)
	}
	if queryMessageCount(ms, "111@lid") != 1 || queryMessageCount(ms, "444@s.whatsapp.net") != 0 || queryMessageCount(ms, "222@s.whatsapp.net") != 2 {
		t.Fatal("changed mapping moved rows or blocked another chat")
	}
	if strings.Count(log.String(), "[WARN]") != 1 || !strings.Contains(log.String(), "mapping changed") || strings.Contains(log.String(), "444@s.whatsapp.net") {
		t.Fatal(log.String())
	}
	var at string
	if err := ms.db.QueryRow(`SELECT CAST(migrated_at AS TEXT) FROM lid_chat_migrations WHERE lid_jid='111@lid'`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(at, "+00:00") {
		t.Fatal(at)
	}
}

func lidCollisionMapping(t *testing.T) string {
	t.Helper()
	path := receiptSessionMapping(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	boundPool(db, sessionPoolConns)
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE whatsmeow_lid_map SET lid='111',pn='222'`); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLIDCollisionCacheReference(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	for _, statement := range []string{
		`INSERT INTO chats(jid) VALUES ('111@lid'),('222@s.whatsapp.net')`,
		`INSERT INTO messages(id,chat_jid,media_key,file_sha256) VALUES ('CACHE','111@lid',x'01',zeroblob(32)),('CACHE','222@s.whatsapp.net',NULL,NULL)`,
		`INSERT INTO media_cache(sha256,bytes,media_type,backend,stored_at,last_access_at) VALUES (zeroblob(32),42,'document','s3','2026-03-01 10:00:00+00:00','2026-03-01 10:00:00+00:00')`,
		`INSERT INTO media_cache_refs(id,chat_jid,sha256) VALUES ('CACHE','111@lid',zeroblob(32))`,
	} {
		if _, err := ms.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM media_cache_refs r JOIN messages m USING(id,chat_jid) WHERE r.chat_jid='222@s.whatsapp.net' AND r.sha256=m.file_sha256`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("lost matching cache reference: %d %v", n, err)
	}
}
