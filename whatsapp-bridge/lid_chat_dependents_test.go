package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestLIDDependentPollVotes(t *testing.T) {
	for _, sourceNewer := range []bool{false, true} {
		t.Run(fmt.Sprint(sourceNewer), func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			for _, stmt := range []string{
				`INSERT INTO chats(jid) VALUES ('111@lid')`,
				`INSERT INTO messages(id,chat_jid,media_type) VALUES ('POLL','111@lid','poll')`,
				`INSERT INTO messages(id,chat_jid,media_type,sender,sender_server,target_message_id) VALUES ('VOTE','111@lid','poll_vote','111','lid','POLL')`,
				`INSERT INTO polls VALUES ('POLL','111@lid','source','["A","B"]',1,'2026-03-01 10:00:00+00:00')`,
				`INSERT INTO polls VALUES ('POLL','222@s.whatsapp.net','phone','["A","B"]',1,'2026-03-01 10:00:00+00:00')`,
			} {
				if _, err := ms.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			old := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
			source, phone := old, old.Add(time.Hour)
			if sourceNewer {
				source, phone = phone, source
			}
			if err := ms.StorePollVote("POLL", "111@lid", "111", []string{"A"}, source); err != nil {
				t.Fatal(err)
			}
			if err := ms.StorePollVote("POLL", "222@s.whatsapp.net", "222", []string{"B"}, phone); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
					t.Fatal(err)
				}
			}
			rec := httptest.NewRecorder()
			handlePollResults(ms, parseChatPolicy(""))(rec, httptest.NewRequest("GET", "/api/poll?message_id=POLL&chat_jid=222@s.whatsapp.net", nil))
			var result PollResultsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			want := "B"
			if sourceNewer {
				want = "A"
			}
			if rec.Code != 200 || result.Question != "phone" || result.TotalVoters != 1 || len(result.Votes) != 1 || result.Votes[0].Voter != "222" || result.Votes[0].Selected[0] != want {
				t.Fatal(rec.Code, rec.Body.String())
			}
		})
	}
}

func TestLIDDependentLeftoversRequireMessage(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	for _, stmt := range []string{
		`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net')`,
		`INSERT INTO messages(id,chat_jid,media_type) VALUES ('FOUND','222@s.whatsapp.net','poll')`,
		`INSERT INTO polls VALUES ('FOUND','111@lid','found','[]',1,NULL),('MISSING','111@lid','missing','[]',1,NULL)`,
		`INSERT INTO poll_votes VALUES ('FOUND','111@lid','111','[]',NULL),('MISSING','111@lid','111','[]',NULL)`,
	} {
		if _, err := ms.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"polls", "poll_votes"} {
		var phone, lid int
		if err := ms.db.QueryRow(`SELECT COUNT(CASE WHEN chat_jid='222@s.whatsapp.net' THEN 1 END),COUNT(CASE WHEN chat_jid='111@lid' THEN 1 END) FROM `+table).Scan(&phone, &lid); err != nil || phone != 1 || lid != 1 {
			t.Fatal(table, phone, lid, err)
		}
	}
}

func TestLIDPhonePeerUndecodableVoteMerges(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	now := time.Now().Truncate(time.Second)
	if err := ms.StorePoll("POLL", "222@s.whatsapp.net", &pollCreation{Question: "question", Options: []string{"A"}, SelectableCount: 1}, now); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreUndecodablePollVote("POLL", "222@s.whatsapp.net", "111", now); err != nil {
		t.Fatal(err)
	}
	if err := ms.StorePollVote("POLL", "222@s.whatsapp.net", "222", []string{"A"}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	result, err := ms.PollResults("POLL", "222@s.whatsapp.net")
	if err != nil || result.TotalVoters != 1 || len(result.Votes) != 1 || result.Votes[0].Voter != "222" || result.Votes[0].Selected[0] != "A" || result.UndecodableVotes != 0 {
		t.Fatal(result, err)
	}
}

func TestLIDDependentDestinationNinthDigit(t *testing.T) {
	for _, mapped := range []string{"551199999999", "5511999999999"} {
		for _, sourcePhoneChat := range []bool{false, true} {
			for _, emptyExactChat := range []bool{false, true} {
				t.Run(fmt.Sprint(mapped, sourcePhoneChat, emptyExactChat), func(t *testing.T) {
					ms := newTestMessageStore(t)
					path := lidCollisionMapping(t)
					changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn=? WHERE lid='111'`, mapped)
					phone := brMobileAlternate(mapped)
					chat := phone + "@s.whatsapp.net"
					if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES (?); INSERT INTO messages(id,chat_jid,media_type) VALUES ('POLL',?,'poll')`, chat, chat); err != nil {
						t.Fatal(err)
					}
					if emptyExactChat {
						if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES (?)`, mapped+"@s.whatsapp.net"); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := ms.db.Exec(`INSERT INTO polls(message_id,chat_jid,question,options_json,selectable_count) VALUES ('POLL','111@lid','question','["A","B"]',1)`); err != nil {
						t.Fatal(err)
					}
					now := time.Now().Truncate(time.Second)
					sourceChat := "111@lid"
					if sourcePhoneChat {
						sourceChat = chat
					}
					if err := ms.StoreUndecodablePollVote("POLL", sourceChat, "111", now); err != nil {
						t.Fatal(err)
					}
					if err := ms.StorePollVote("POLL", chat, phone, []string{"B"}, now.Add(time.Minute)); err != nil {
						t.Fatal(err)
					}
					if err := ms.StoreCallOffer("CALL", "111@lid", "111@lid", now, false, "voice", false); err != nil {
						t.Fatal(err)
					}
					for range 2 {
						if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
							t.Fatal(err)
						}
					}
					result, err := ms.PollResults("POLL", chat)
					if err != nil || result.Question != "question" || result.TotalVoters != 1 || len(result.Votes) != 1 || result.Votes[0].Voter != phone || result.Votes[0].Selected[0] != "B" {
						t.Fatal("poll or vote missed the existing spelling", result, err)
					}
					wantCall := chat
					if emptyExactChat {
						wantCall = mapped + "@s.whatsapp.net"
					}
					if row := queryCall(t, ms, "CALL"); row.chatJID != wantCall {
						t.Fatal("call missed the existing spelling", row)
					}
				})
			}
		}
	}
}

func TestLIDDependentAuxiliaryRowsNeverCreateChat(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	if _, err := ms.db.Exec(`INSERT INTO polls VALUES ('POLL','111@lid','question','[]',1,NULL); INSERT INTO calls(call_id,chat_jid) VALUES ('CALL','111@lid')`); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	var chats, records int
	if err := ms.db.QueryRow(`SELECT (SELECT COUNT(*) FROM chats),(SELECT COUNT(*) FROM lid_chat_migrations)`).Scan(&chats, &records); err != nil || chats != 0 || records != 0 {
		t.Fatal(chats, records, err)
	}
}

func TestLIDDependentCallsAcrossRestart(t *testing.T) {
	for _, destinationChat := range []bool{false, true} {
		t.Run(fmt.Sprint(destinationChat), func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			lid, pn := types.NewJID("111", types.HiddenUserServer), types.NewJID("222", types.DefaultUserServer)
			b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: pn}}), ms, testLogger())
			now := time.Now().Truncate(time.Second)
			if err := ms.StoreCallOffer("CALL", lid.String(), lid.String(), now, false, "voice", false); err != nil {
				t.Fatal(err)
			}
			if destinationChat {
				if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net')`); err != nil {
					t.Fatal(err)
				}
			}
			if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
				t.Fatal(err)
			}
			meta := types.BasicCallMeta{CallID: "CALL", CallCreator: lid, From: pn, Timestamp: now.Add(time.Minute)}
			b.handleEvent(&events.CallAccept{BasicCallMeta: meta}, nil)
			b.handleEvent(&events.CallTerminate{BasicCallMeta: meta, Reason: "ended"}, nil)
			var result string
			if err := ms.db.QueryRow(`SELECT result FROM calls WHERE call_id='CALL'`).Scan(&result); err != nil || result != "ended" {
				t.Fatal(result, err)
			}
			if destinationChat && queryCall(t, ms, "CALL").chatJID != pn.String() {
				t.Fatal("call not rekeyed")
			}
			if queryCall(t, ms, "CALL").fromJID != lid.String() {
				t.Fatal("migration rewrote the wire sender namespace")
			}
			meta.CallID = "NEW"
			b.handleCallOffer(meta, "voice", false)
			if row := queryCall(t, ms, "NEW"); row.chatJID != pn.String() || row.fromJID != lid.String() {
				t.Fatal("new call lost canonical chat or wire sender", row)
			}
		})
	}
}

func TestLIDDependentLabelsStayRemovedAcrossRestarts(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	lid, pn := types.NewJID("111", types.HiddenUserServer), types.NewJID("222", types.DefaultUserServer)
	b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: pn}}), ms, testLogger())
	now := time.Now()
	if err := ms.storeLabel(labelEvent("1", "Alice", now, false)); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid')`); err != nil {
		t.Fatal(err)
	}
	for step, labeled := range []bool{true, false} {
		b.recordChatLabel(&events.LabelAssociationChat{JID: lid, LabelID: "1", Timestamp: now.Add(time.Duration(step) * time.Second), Action: &waSyncAction.LabelAssociationAction{Labeled: proto.Bool(labeled)}})
		if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
			t.Fatal(err)
		}
	}
	for _, chats := range [][]string{{pn.String(), lid.String()}, {lid.String()}} {
		labels, err := ms.listLabels(chats, false)
		if err != nil || len(labels) != 0 {
			t.Fatal(labels, err)
		}
	}
}

func TestLIDReverseGuard(t *testing.T) {
	for _, phone := range []string{"5511999999999", "551199999999"} {
		t.Run(phone, func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			changeLIDMap(t, path, `DELETE FROM whatsmeow_lid_map; INSERT INTO whatsmeow_lid_map VALUES ('333',?)`, phone)
			for _, stmt := range []string{
				`INSERT INTO lid_chat_migrations VALUES ('111@lid','5511999999999@s.whatsapp.net','2026-03-01 10:00:00+00:00')`,
				`INSERT INTO chats(jid) VALUES ('333@lid')`,
				`INSERT INTO messages(id,chat_jid,sender,sender_server) VALUES ('KEEP','333@lid','333','lid')`,
				`INSERT INTO polls VALUES ('KEEP','333@lid','question','[]',1,NULL)`,
			} {
				if _, err := ms.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			log := &recordingLogger{}
			now := time.Now()
			if _, err := ms.db.Exec(`INSERT INTO pending_edits(chat_jid,target_id,sender,sender_server,is_from_me,edit_timestamp,content,mentions,arrived_ms,expires_ms) VALUES ('333@lid','LATER','333','lid',0,10,'edit','[]',?,?)`, now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, log); err != nil {
				t.Fatal(err)
			}
			if err := ms.MigrateLegacyLIDSendersToPhones(path, log); err != nil {
				t.Fatal(err)
			}
			var sender, chat string
			if err := ms.db.QueryRow(`SELECT sender,chat_jid FROM messages WHERE id='KEEP'`).Scan(&sender, &chat); err != nil || sender != "333" || chat != "333@lid" {
				t.Fatal(sender, chat, err)
			}
			if strings.Count(log.String(), "[WARN]") != 1 || strings.Contains(log.String(), phone) {
				t.Fatal(log.String())
			}
			if !strings.Contains(log.String(), "phone number recorded for another LID") || strings.Contains(log.String(), "mapping changed") {
				t.Fatal("wrong reverse guard reason", log.String())
			}
			var pending int
			if err := ms.db.QueryRow(`SELECT COUNT(*) FROM pending_edits WHERE chat_jid='333@lid'`).Scan(&pending); err != nil || pending != 1 {
				t.Fatal("reverse guard moved pending edit", pending, err)
			}
			var polls int
			if err := ms.db.QueryRow(`SELECT COUNT(*) FROM polls WHERE chat_jid='333@lid'`).Scan(&polls); err != nil || polls != 1 {
				t.Fatal("guard moved poll", polls, err)
			}
		})
	}
}

func TestLIDDependentRecoveryQueryPlans(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	tx, finish, err := ms.beginMessageMigration("plan")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if _, err := tx.Exec(`ATTACH DATABASE ? AS plan`, path); err != nil {
		t.Fatal(err)
	}
	if err := prepareLIDMigrationGuard(tx, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := prepareLIDDependentAlternates(tx, "plan"); err != nil {
		t.Fatal(err)
	}
	// Match the pinned whatsmeow schema: pn is UNIQUE NOT NULL there.
	if _, err := tx.Exec(`CREATE UNIQUE INDEX plan.idx_plan_pn ON whatsmeow_lid_map(pn)`); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{fmt.Sprintf(lidPollMovesSQL, "plan"), fmt.Sprintf(lidCallMovesSQL, "plan"), fmt.Sprintf(lidVoteRekeysSQL, guardedLIDChatsSQL, "plan", "plan", "plan", guardedLIDChatsSQL)} {
		rows, err := tx.Query("EXPLAIN QUERY PLAN " + query)
		if err != nil {
			t.Fatal(err)
		}
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(details, "\n")
		t.Log(plan)
		if strings.Contains(plan, "SCAN lm") || strings.Contains(plan, "SCAN cm") || strings.Contains(plan, "SCAN vm") || strings.Contains(plan, "SCAN known") || strings.Contains(plan, "SCAN author") || strings.Contains(plan, "SCAN migrated") || strings.Contains(plan, "SCAN number") || !strings.Contains(plan, "SEARCH") {
			t.Fatal("map-driven recovery", plan)
		}
	}
}

func TestLIDDependentMarkersAndGuards(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		t.Run(fmt.Sprint(guarded), func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			now := time.Now()
			ms.pendingNow = func() time.Time { return now }
			for _, stmt := range []string{
				`INSERT INTO chats(jid) VALUES ('111@lid'),('222@s.whatsapp.net')`,
				`INSERT INTO messages(id,chat_jid,media_type) VALUES ('POLL','111@lid','poll')`,
				`INSERT INTO polls VALUES ('POLL','111@lid','question','[]',1,NULL)`,
				`INSERT INTO poll_votes VALUES ('POLL','111@lid','111','[]',NULL)`,
				`INSERT INTO calls(call_id,chat_jid) VALUES ('CALL','111@lid')`,
				`INSERT INTO send_contacts VALUES ('111@lid'),('222@s.whatsapp.net')`,
			} {
				if _, err := ms.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ms.db.Exec(`INSERT INTO receipt_nonoriginals VALUES ('111@lid','IGNORED',?),('222@s.whatsapp.net','IGNORED',?)`, now.Add(time.Minute).UnixMilli(), now.Add(2*time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if guarded {
				if _, err := ms.db.Exec(`INSERT INTO lid_chat_migrations VALUES ('111@lid','444@s.whatsapp.net',?)`, dbTime(now)); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
					t.Fatal(err)
				}
			}
			for _, table := range []string{"polls", "poll_votes", "calls", "send_contacts", "receipt_nonoriginals"} {
				var count int
				if err := ms.db.QueryRow("SELECT COUNT(*) FROM " + table + " WHERE chat_jid='111@lid'").Scan(&count); err != nil || (count == 1) != guarded {
					t.Fatal(table, count, guarded, err)
				}
			}
			if !guarded {
				var expiry int64
				if err := ms.db.QueryRow(`SELECT expires_ms FROM receipt_nonoriginals WHERE chat_jid='222@s.whatsapp.net'`).Scan(&expiry); err != nil || expiry != now.Add(time.Minute).UnixMilli() {
					t.Fatal("negative cache TTL extended", expiry, err)
				}
			}
		})
	}
}
