package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type retryCallLIDs struct {
	*mockLIDStore
	failures, lookups int
	err               error
}

func (s *retryCallLIDs) GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error) {
	s.lookups++
	if s.failures > 0 {
		s.failures--
		if s.err != nil {
			return types.EmptyJID, s.err
		}
		return types.EmptyJID, codedError(sqliteBusy)
	}
	return s.mockLIDStore.GetLIDForPN(ctx, pn)
}

func TestCallTwinLookupFailureRetriesOrReportsOnce(t *testing.T) {
	for _, offer := range []bool{false, true} {
		for _, failures := range []int{1, 2} {
			t.Run(fmt.Sprint(offer, failures), func(t *testing.T) {
				ms := newTestMessageStore(t)
				now := time.Now().Truncate(time.Second)
				lid, pn := types.NewJID("111", types.HiddenUserServer), types.NewJID("222", types.DefaultUserServer)
				if err := ms.StoreCallOffer("CALL", lid.String(), lid.String(), now, false, "voice", false); err != nil {
					t.Fatal(err)
				}
				if err := ms.MarkCallAnswered("CALL", lid.String()); err != nil {
					t.Fatal(err)
				}
				if !offer {
					if err := ms.StoreCallOffer("CALL", pn.String(), lid.String(), now, false, "voice", false); err != nil {
						t.Fatal(err)
					}
				}
				lids := &retryCallLIDs{mockLIDStore: &mockLIDStore{lidByPN: map[types.JID]types.JID{pn: lid}}}
				log := &recordingLogger{}
				b := testBridge(t, newTestClient(lids), ms, log)
				b.StoreRetryDelays = []time.Duration{0}
				b.storeRetryWait = func(time.Duration) bool { return true }
				lids.failures, lids.lookups = failures, 0
				meta := types.BasicCallMeta{CallID: "CALL", CallCreator: pn, From: pn, Timestamp: now.Add(90 * time.Second)}
				if offer {
					b.handleCallOffer(meta, "voice", false)
				} else {
					b.handleEvent(&events.CallTerminate{BasicCallMeta: meta, Reason: "ended"}, nil)
				}
				var count int
				if err := ms.db.QueryRow(`SELECT COUNT(*) FROM calls WHERE call_id='CALL'`).Scan(&count); err != nil || count != 2 {
					t.Fatal("canonical call not preserved", count, err)
				}
				var canonical, alias string
				if err := ms.db.QueryRow(`SELECT result FROM calls WHERE call_id='CALL' AND chat_jid=?`, pn.String()).Scan(&canonical); err != nil {
					t.Fatal(err)
				}
				if err := ms.db.QueryRow(`SELECT result FROM calls WHERE call_id='CALL' AND chat_jid=?`, lid.String()).Scan(&alias); err != nil {
					t.Fatal(err)
				}
				wantErrors, wantInfo := 0, 1
				if failures == 2 {
					wantErrors, wantInfo = 1, 0
					if !strings.Contains(log.String(), "alias leg failed (canonical row written)") {
						t.Fatal("failure scope missing", log.String())
					}
				}
				if lids.lookups != 2 || strings.Count(log.String(), "[ERROR]") != wantErrors || strings.Count(log.String(), "[INFO]") != wantInfo {
					t.Fatal("lookup failure swallowed or repeated", lids.lookups, log.String())
				}
				wantResult := "answered"
				if !offer && failures == 1 {
					wantResult = "ended"
				}
				wantCanonical := "missed"
				if offer {
					wantCanonical = "in_progress"
				}
				if alias != wantResult || canonical != wantCanonical {
					t.Fatal("wrong lifecycle after lookup", canonical, alias)
				}
			})
		}
	}
}

func TestCallNonBusyAliasFailurePreservesCanonicalWrite(t *testing.T) {
	for _, offer := range []bool{false, true} {
		t.Run(fmt.Sprint(offer), func(t *testing.T) {
			ms := newTestMessageStore(t)
			lid, pn := types.NewJID("111", types.HiddenUserServer), types.NewJID("222", types.DefaultUserServer)
			now := time.Now()
			lids := &retryCallLIDs{mockLIDStore: &mockLIDStore{lidByPN: map[types.JID]types.JID{pn: lid}}, err: errors.New("session read failed")}
			log := &recordingLogger{}
			b := testBridge(t, newTestClient(lids), ms, log)
			lids.failures = 1
			meta := types.BasicCallMeta{CallID: "CALL", CallCreator: pn, Timestamp: now}
			if !offer {
				for _, chat := range []string{pn.String(), lid.String()} {
					if err := ms.StoreCallOffer("CALL", chat, lid.String(), now, false, "voice", false); err != nil {
						t.Fatal(err)
					}
				}
			}
			deliver := func() {
				if offer {
					b.handleCallOffer(meta, "voice", false)
				} else {
					b.handleEvent(&events.CallTerminate{BasicCallMeta: meta, Reason: "ended"}, nil)
				}
			}
			deliver()
			var result string
			if err := ms.db.QueryRow(`SELECT result FROM calls WHERE call_id='CALL' AND chat_jid=?`, pn.String()).Scan(&result); err != nil || (!offer && result != "missed") {
				t.Fatal("canonical write lost", result, err)
			}
			if strings.Count(log.String(), "[ERROR]") != 1 || !strings.Contains(log.String(), "alias leg failed (canonical row written)") {
				t.Fatal(log.String())
			}
			if !offer {
				deliver()
				if err := ms.db.QueryRow(`SELECT result FROM calls WHERE call_id='CALL' AND chat_jid=?`, lid.String()).Scan(&result); err != nil || result != "missed" {
					t.Fatal("recovered alias not updated", result, err)
				}
			}
		})
	}
}

func TestCallOfferRedeliveryAcrossLIDResolution(t *testing.T) {
	for _, phoneCreator := range []bool{false, true} {
		t.Run(fmt.Sprint(phoneCreator), func(t *testing.T) {
			ms := newTestMessageStore(t)
			lid, pn := types.NewJID("111", types.HiddenUserServer), types.NewJID("222", types.DefaultUserServer)
			now := time.Now()
			if err := ms.StoreCallOffer("CALL", lid.String(), lid.String(), now, false, "voice", false); err != nil {
				t.Fatal(err)
			}
			b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: pn}, lidByPN: map[types.JID]types.JID{pn: lid}}), ms, testLogger())
			creator := lid
			if phoneCreator {
				creator = pn
			}
			meta := types.BasicCallMeta{CallID: "CALL", CallCreator: creator, From: pn, Timestamp: now}
			b.handleCallOffer(meta, "video", false)
			var count int
			if err := ms.db.QueryRow(`SELECT COUNT(*) FROM calls WHERE call_id='CALL'`).Scan(&count); err != nil || count != 1 {
				t.Fatal("offer duplicated across aliases", count, err)
			}
			row := queryCall(t, ms, "CALL")
			if row.chatJID != lid.String() || row.callType != "voice" {
				t.Fatal("old offer changed", row)
			}
			meta.CallCreator = types.NewJID("444", types.DefaultUserServer)
			b.handleCallOffer(meta, "voice", false)
			if err := ms.db.QueryRow(`SELECT COUNT(*) FROM calls WHERE call_id='CALL'`).Scan(&count); err != nil || count != 2 {
				t.Fatal("unrelated chat was deduplicated", count, err)
			}
		})
	}
}

func TestCallCreatorAltWorksWithoutLocalMapping(t *testing.T) {
	ms := newTestMessageStore(t)
	lid, pn := types.NewJID("123456789012345", types.HiddenUserServer), types.NewJID("5511999999999", types.DefaultUserServer)
	lids := &retryCallLIDs{mockLIDStore: &mockLIDStore{}, failures: 99}
	b := testBridge(t, newTestClient(lids), ms, testLogger())
	lids.lookups = 0
	now := time.Now()
	meta := types.BasicCallMeta{CallID: "NEW", CallCreator: lid, CallCreatorAlt: pn, Timestamp: now}
	b.handleCallOffer(meta, "voice", false)
	if row := queryCall(t, ms, "NEW"); row.chatJID != pn.String() || row.fromJID != lid.String() {
		t.Fatal("wire hint did not resolve the offer", row)
	}
	if err := ms.StoreCallOffer("OLD", lid.String(), lid.String(), now, false, "voice", false); err != nil {
		t.Fatal(err)
	}
	meta.CallID, meta.CallCreator, meta.CallCreatorAlt = "OLD", pn, lid
	b.handleEvent(&events.CallAccept{BasicCallMeta: meta}, nil)
	if row := queryCall(t, ms, "OLD"); row.result != "answered" || lids.lookups != 0 {
		t.Fatal("hint did not update the old twin without a lookup", row, lids.lookups)
	}
}

func TestLIDStrandedPeerVoteSharesPhoneVoter(t *testing.T) {
	for _, sourceNewer := range []bool{false, true} {
		for _, undecodable := range []bool{false, true} {
			t.Run(fmt.Sprint(sourceNewer, undecodable), func(t *testing.T) {
				ms := newTestMessageStore(t)
				path := lidCollisionMapping(t)
				if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net'); INSERT INTO messages(id,chat_jid) VALUES ('POLL','222@s.whatsapp.net'); INSERT INTO polls VALUES ('POLL','111@lid','question','["A","B","C"]',1,NULL)`); err != nil {
					t.Fatal(err)
				}
				now := time.Now().Truncate(time.Second)
				source, phone := now, now.Add(time.Hour)
				if sourceNewer {
					source, phone = phone, source
				}
				var err error
				if undecodable {
					err = ms.StoreUndecodablePollVote("POLL", "111@lid", "111", source)
				} else {
					err = ms.StorePollVote("POLL", "111@lid", "111", []string{"A"}, source)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := ms.StorePollVote("POLL", "222@s.whatsapp.net", "222", []string{"B"}, phone); err != nil {
					t.Fatal(err)
				}
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
					t.Fatal(err)
				}
				var voter string
				var selected sql.NullString
				var count int
				if err := ms.db.QueryRow(`SELECT COUNT(*),voter,selected_json FROM poll_votes WHERE poll_message_id='POLL'`).Scan(&count, &voter, &selected); err != nil || count != 1 || voter != "222" {
					t.Fatal(count, voter, selected, err)
				}
				want := `["B"]`
				if sourceNewer {
					want = `["A"]`
				}
				if sourceNewer && undecodable {
					if selected.Valid {
						t.Fatal("newer undecodable vote lost", selected)
					}
				} else if !selected.Valid || selected.String != want {
					t.Fatal(selected, want)
				}
				if err := ms.StorePollVote("POLL", "222@s.whatsapp.net", "222", []string{"C"}, now.Add(2*time.Hour)); err != nil {
					t.Fatal(err)
				}
				result, err := ms.PollResults("POLL", "222@s.whatsapp.net")
				if err != nil || result.TotalVoters != 1 || len(result.Votes) != 1 || result.Votes[0].Selected[0] != "C" {
					t.Fatal(result, err)
				}
			})
		}
	}
}

func TestLIDVoteEqualTimeRetainsDecodedSelection(t *testing.T) {
	for _, canonical := range []bool{false, true} {
		for _, sourceDecoded := range []bool{false, true} {
			for _, sourceFirst := range []bool{false, true} {
				t.Run(fmt.Sprint(canonical, sourceDecoded, sourceFirst), func(t *testing.T) {
					ms := newTestMessageStore(t)
					path := lidCollisionMapping(t)
					if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net'); INSERT INTO messages(id,chat_jid) VALUES ('POLL','222@s.whatsapp.net')`); err != nil {
						t.Fatal(err)
					}
					stamp := time.Now().Truncate(time.Second)
					write := func(source bool) {
						chat, voter := "222@s.whatsapp.net", "111@lid"
						if source {
							chat = "111@lid"
						} else if canonical {
							voter = "222"
						}
						var err error
						if source == sourceDecoded {
							err = ms.StorePollVote("POLL", chat, voter, []string{"A"}, stamp)
						} else {
							err = ms.StoreUndecodablePollVote("POLL", chat, voter, stamp)
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					write(sourceFirst)
					write(!sourceFirst)
					if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
						t.Fatal(err)
					}
					var selected string
					if err := ms.db.QueryRow(`SELECT selected_json FROM poll_votes WHERE poll_message_id='POLL' AND chat_jid='222@s.whatsapp.net' AND voter='222'`).Scan(&selected); err != nil || selected != `["A"]` {
						t.Fatal(selected, err)
					}
				})
			}
		}
	}
}

func TestLIDCallCollisionRetainsProgressedOutcome(t *testing.T) {
	for _, phoneResult := range []string{"in_progress", "missed", "ended"} {
		t.Run(phoneResult, func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			now := time.Now().Truncate(time.Second)
			if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net')`); err != nil {
				t.Fatal(err)
			}
			for _, chat := range []string{"111@lid", "222@s.whatsapp.net"} {
				if err := ms.StoreCallOffer("CALL", chat, chat, now, false, "voice", false); err != nil {
					t.Fatal(err)
				}
			}
			if err := ms.MarkCallAnswered("CALL", "111@lid"); err != nil {
				t.Fatal(err)
			}
			if err := ms.MarkCallTerminated("CALL", "111@lid", "source end", now.Add(90*time.Second)); err != nil {
				t.Fatal(err)
			}
			if phoneResult != "in_progress" {
				if phoneResult == "ended" {
					if err := ms.MarkCallAnswered("CALL", "222@s.whatsapp.net"); err != nil {
						t.Fatal(err)
					}
				}
				if err := ms.MarkCallTerminated("CALL", "222@s.whatsapp.net", "phone end", now.Add(120*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
					t.Fatal(err)
				}
			}
			var count int
			if err := ms.db.QueryRow(`SELECT COUNT(*) FROM calls WHERE call_id='CALL'`).Scan(&count); err != nil || count != 1 {
				t.Fatal(count, err)
			}
			var result, reason, ended string
			var duration int
			if err := ms.db.QueryRow(`SELECT result,reason,CAST(ended_at AS TEXT),duration_sec FROM calls WHERE call_id='CALL' AND chat_jid='222@s.whatsapp.net'`).Scan(&result, &reason, &ended, &duration); err != nil {
				t.Fatal(err)
			}
			wantDuration, wantReason := 90, "source end"
			if phoneResult == "ended" {
				wantDuration, wantReason = 120, "phone end"
			}
			if result != "ended" || duration != wantDuration || reason != wantReason || ended != dbTime(now.Add(time.Duration(wantDuration)*time.Second)) {
				t.Fatal(result, reason, ended, duration)
			}
		})
	}
}

func TestLIDDependentInsertsTolerateAddedColumns(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	for _, stmt := range []string{
		`INSERT INTO chats(jid) VALUES ('111@lid')`,
		`INSERT INTO messages(id,chat_jid,media_type) VALUES ('POLL','111@lid','poll')`,
		`INSERT INTO polls(message_id,chat_jid,question,options_json,selectable_count) VALUES ('POLL','111@lid','question','[]',1)`,
		`INSERT INTO calls(call_id,chat_jid,result) VALUES ('CALL','111@lid','in_progress')`,
		`ALTER TABLE polls ADD COLUMN future_column TEXT DEFAULT 'default'`,
		`ALTER TABLE calls ADD COLUMN future_column TEXT DEFAULT 'default'`,
	} {
		if _, err := ms.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"polls", "calls"} {
		var chat, extra string
		if err := ms.db.QueryRow(`SELECT chat_jid,future_column FROM `+table).Scan(&chat, &extra); err != nil || chat != "222@s.whatsapp.net" || extra != "default" {
			t.Fatal(table, chat, extra, err)
		}
	}
}

func TestLIDGroupVoteUsesMigratedPointerWithoutPhoneCollision(t *testing.T) {
	for _, ownPhonePointer := range []bool{false, true} {
		for _, knownPhone := range []bool{false, true} {
			for _, sourceNewer := range []bool{false, true} {
				t.Run(fmt.Sprint(ownPhonePointer, knownPhone, sourceNewer), func(t *testing.T) {
					ms := newTestMessageStore(t)
					path := lidCollisionMapping(t)
					const group = "120363000000000001@g.us"
					const voter = "123456789012345"
					changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES (?,'444')`, voter)
					if knownPhone {
						changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES ('333',?)`, voter)
					}
					if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES (?)`, group); err != nil {
						t.Fatal(err)
					}
					if _, err := ms.db.Exec(`INSERT INTO polls VALUES ('POLL',?,'question','["A","B"]',1,NULL)`, group); err != nil {
						t.Fatal(err)
					}
					if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,media_type,sender,sender_server,target_message_id) VALUES ('MIGRATED',?,'poll_vote','444','s.whatsapp.net','POLL')`, group); err != nil {
						t.Fatal(err)
					}
					if ownPhonePointer {
						if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,media_type,sender,sender_server,target_message_id) VALUES ('PHONE',?,'poll_vote',?,'s.whatsapp.net','POLL')`, group, voter); err != nil {
							t.Fatal(err)
						}
					}
					now := time.Now().Truncate(time.Second)
					source, phone := now, now.Add(time.Hour)
					if sourceNewer {
						source, phone = phone, source
					}
					if err := ms.StorePollVote("POLL", group, voter, []string{"A"}, source); err != nil {
						t.Fatal(err)
					}
					if err := ms.StorePollVote("POLL", group, "444", []string{"B"}, phone); err != nil {
						t.Fatal(err)
					}
					for range 2 {
						if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
							t.Fatal(err)
						}
					}
					result, err := ms.PollResults("POLL", group)
					if err != nil {
						t.Fatal(err)
					}
					if ownPhonePointer || knownPhone {
						if result.TotalVoters != 2 || len(result.Votes) != 2 {
							t.Fatal("phone identity collapsed", result)
						}
					} else {
						want := "B"
						if sourceNewer {
							want = "A"
						}
						if result.TotalVoters != 1 || len(result.Votes) != 1 || result.Votes[0].Voter != "444" || result.Votes[0].Selected[0] != want {
							t.Fatal("upgraded voter not merged", result)
						}
					}
				})
			}
		}
	}
}

func TestLIDGroupLegacyPointerRekeysInOneStartup(t *testing.T) {
	for _, deny := range []string{"", "phone_pointer", "known_phone", "guarded"} {
		t.Run(deny, func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			const group = "120363000000000001@g.us"
			const voter = "123456789012345"
			if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES (?)`, group); err != nil {
				t.Fatal(err)
			}
			changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES (?,'444')`, voter)
			if deny == "known_phone" {
				changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES ('333',?)`, voter)
			}
			if deny == "guarded" {
				if _, err := ms.db.Exec(`INSERT INTO lid_chat_migrations VALUES (?,'222@s.whatsapp.net',?)`, voter+"@lid", dbTime(time.Now())); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ms.db.Exec(`INSERT INTO polls(message_id,chat_jid,question,options_json,selectable_count) VALUES ('POLL',?,'question','["A","B"]',1)`, group); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,media_type,sender,sender_server,target_message_id) VALUES ('LEGACY',?,'poll_vote',?,NULL,'POLL')`, group, voter); err != nil {
				t.Fatal(err)
			}
			if deny == "phone_pointer" {
				if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,media_type,sender,sender_server,target_message_id) VALUES ('PHONE',?,'poll_vote',?,'s.whatsapp.net','POLL')`, group, voter); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().Truncate(time.Second)
			if err := ms.StorePollVote("POLL", group, voter, []string{"A"}, now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if err := ms.StorePollVote("POLL", group, "444", []string{"B"}, now); err != nil {
				t.Fatal(err)
			}
			if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
				t.Fatal(err)
			}
			result, err := ms.PollResults("POLL", group)
			if err != nil {
				t.Fatal(err)
			}
			if deny == "" {
				if result.TotalVoters != 1 || len(result.Votes) != 1 || result.Votes[0].Voter != "444" || result.Votes[0].Selected[0] != "A" {
					t.Fatal("legacy vote requires a second startup", result)
				}
			} else if result.TotalVoters != 2 {
				t.Fatal("identity exclusion ignored", result)
			}
		})
	}
}

func TestLIDGuardHelperRejectsChangedOwnBinding(t *testing.T) {
	ms := newTestMessageStore(t)
	if _, err := ms.db.Exec(`INSERT INTO lid_chat_migrations VALUES ('111@lid','222@s.whatsapp.net',?)`, dbTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	for _, current := range []string{"222@s.whatsapp.net", "444@s.whatsapp.net"} {
		guarded, err := reverseLIDMigrationGuard(ms.db, "111@lid", current)
		if err != nil || guarded != (current == "444@s.whatsapp.net") {
			t.Fatal(current, guarded, err)
		}
	}
	var recorded string
	if err := ms.db.QueryRow(`SELECT phone_jid FROM lid_chat_migrations WHERE lid_jid='111@lid'`).Scan(&recorded); err != nil || recorded != "222@s.whatsapp.net" {
		t.Fatal("changed own binding was overwritten", recorded, err)
	}
}

func TestLIDMigratedArchiveMaterializesNoVoteRows(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net'); INSERT INTO messages(id,chat_jid) VALUES ('POLL','222@s.whatsapp.net');
 WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<200)
 INSERT INTO poll_votes SELECT 'POLL'||x,'222@s.whatsapp.net','222','[]',NULL FROM n`); err != nil {
		t.Fatal(err)
	}
	tx, finish, err := ms.beginMessageMigration("materialized")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if _, err := tx.Exec(`ATTACH DATABASE ? AS materialized`, path); err != nil {
		t.Fatal(err)
	}
	if err := prepareLIDMigrationGuard(tx, "materialized"); err != nil {
		t.Fatal(err)
	}
	query := fmt.Sprintf(lidVoteRekeysSQL, guardedLIDChatsSQL, "materialized", "materialized", "materialized", guardedLIDChatsSQL)
	if _, err := tx.Exec(`CREATE TEMP TABLE materialized_votes AS ` + query); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM materialized_votes`).Scan(&count); err != nil || count != 0 {
		t.Fatal("canonical votes materialized", count, err)
	}
	if _, err := tx.Exec(`INSERT INTO poll_votes VALUES ('POLL','111@lid','111','[]',NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM (` + query + `)`).Scan(&count); err != nil || count != 1 {
		t.Fatal("changed peer vote not selected", count, err)
	}
}

func TestLiveVoteSameSecondCanBecomeUndecodable(t *testing.T) {
	ms := newTestMessageStore(t)
	stamp := time.Now().Truncate(time.Second)
	if err := ms.StorePoll("POLL", "222@s.whatsapp.net", &pollCreation{Question: "question", Options: []string{"A"}, SelectableCount: 1}, stamp); err != nil {
		t.Fatal(err)
	}
	if err := ms.StorePollVote("POLL", "222@s.whatsapp.net", "222", []string{"A"}, stamp); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreUndecodablePollVote("POLL", "222@s.whatsapp.net", "222", stamp.Add(500*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var selected sql.NullString
	if err := ms.db.QueryRow(`SELECT selected_json FROM poll_votes WHERE poll_message_id='POLL'`).Scan(&selected); err != nil || selected.Valid {
		t.Fatal(selected, err)
	}
	result, err := ms.PollResults("POLL", "222@s.whatsapp.net")
	if err != nil || result.UndecodableVotes != 1 || result.TotalVoters != 0 {
		t.Fatal(result, err)
	}
}

func TestLIDDependentCountsReplaceFalseNoopLog(t *testing.T) {
	for _, current := range []bool{false, true} {
		t.Run(fmt.Sprint(current), func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			for _, stmt := range []string{
				`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net')`,
				`INSERT INTO messages(id,chat_jid) VALUES ('POLL','222@s.whatsapp.net')`,
				`INSERT INTO polls VALUES ('POLL','111@lid','question','[]',1,NULL)`,
				`INSERT INTO poll_votes VALUES ('POLL','111@lid','111@lid','[]',NULL)`,
				`INSERT INTO calls(call_id,chat_jid) VALUES ('CALL','111@lid')`,
			} {
				if _, err := ms.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			if current {
				if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid'); INSERT INTO send_contacts VALUES ('111@lid')`); err != nil {
					t.Fatal(err)
				}
				if _, err := ms.db.Exec(`INSERT INTO receipt_nonoriginals VALUES ('111@lid','IGNORED',?)`, time.Now().Add(time.Minute).UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			log := &recordingLogger{}
			if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, log); err != nil {
				t.Fatal(err)
			}
			markers := 0
			if current {
				markers = 1
			}
			want := fmt.Sprintf("LID dependent migration complete: polls=1 poll_votes=1 calls=1 receipt_nonoriginals=%d send_contacts=%d", markers, markers)
			if !strings.Contains(log.String(), want) || strings.Contains(log.String(), "nothing to migrate") {
				t.Fatal(log.String())
			}
			quiet := &recordingLogger{}
			if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, quiet); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(quiet.String(), "nothing to migrate") || strings.Contains(quiet.String(), "dependent migration complete") {
				t.Fatal(quiet.String())
			}
		})
	}
}

func TestLIDEmptyAlternateNeverMatchesEmptyPhone(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES ('333','')`)
	if _, err := ms.db.Exec(`INSERT INTO lid_chat_migrations VALUES ('111@lid','222@s.whatsapp.net',?)`, dbTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	tx, finish, err := ms.beginMessageMigration("empty_alt")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if _, err := tx.Exec(`ATTACH DATABASE ? AS empty_alt`, path); err != nil {
		t.Fatal(err)
	}
	if err := prepareLIDMigrationGuard(tx, "empty_alt"); err != nil {
		t.Fatal(err)
	}
	var guards int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tmp_lid_migration_guard`).Scan(&guards); err != nil || guards != 0 {
		t.Fatal("empty alternate guarded unmapped row", guards, err)
	}
	if _, err := tx.Exec(`UPDATE lid_chat_migrations SET phone_jid='@s.whatsapp.net'`); err != nil {
		t.Fatal(err)
	}
	guarded, err := reverseLIDMigrationGuard(tx, "333@lid", "444@s.whatsapp.net")
	if err != nil || guarded {
		t.Fatal("fabricated alternate matched malformed ledger phone", guarded, err)
	}
}

func TestLIDBareVoterRequiresNamespaceEvidenceAndNeverRewritesKnownPhone(t *testing.T) {
	for _, knownPhone := range []bool{false, true} {
		for _, pointer := range []bool{false, true} {
			t.Run(fmt.Sprint(knownPhone, pointer), func(t *testing.T) {
				ms := newTestMessageStore(t)
				path := lidCollisionMapping(t)
				voter := "123456789012345"
				changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES (?,'444')`, voter)
				if knownPhone {
					changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES ('333',?)`, voter)
				}
				if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net'); INSERT INTO messages(id,chat_jid) VALUES ('POLL','222@s.whatsapp.net')`); err != nil {
					t.Fatal(err)
				}
				if pointer {
					if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,media_type,sender,sender_server,target_message_id) VALUES ('VOTE','222@s.whatsapp.net','poll_vote',?,'lid','POLL')`, voter); err != nil {
						t.Fatal(err)
					}
				}
				if err := ms.StorePollVote("POLL", "222@s.whatsapp.net", voter, []string{"A"}, time.Now()); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
						t.Fatal(err)
					}
				}
				var got string
				if err := ms.db.QueryRow(`SELECT voter FROM poll_votes WHERE poll_message_id='POLL'`).Scan(&got); err != nil {
					t.Fatal(err)
				}
				want := voter
				if pointer && !knownPhone {
					want = "444"
				}
				if got != want {
					t.Fatal("unsafe or missing voter rewrite", got, want)
				}
			})
		}
	}
}

func TestLIDOwnLedgerMatchExemptsReverseGuardInEitherOrder(t *testing.T) {
	for _, reverseOrder := range []bool{false, true} {
		for _, active := range []string{"111", "333"} {
			for _, phone := range []string{"5511999999999", "551199999999"} {
				t.Run(fmt.Sprint(reverseOrder, active, phone), func(t *testing.T) {
					ms := newTestMessageStore(t)
					path := lidCollisionMapping(t)
					now := time.Now()
					order := []string{"111", "333"}
					if reverseOrder {
						order[0], order[1] = order[1], order[0]
					}
					changeLIDMap(t, path, `DELETE FROM whatsmeow_lid_map`)
					for _, lid := range order {
						if _, err := ms.db.Exec(`INSERT INTO lid_chat_migrations VALUES (?, '5511999999999@s.whatsapp.net', ?)`, lid+"@lid", dbTime(now)); err != nil {
							t.Fatal(err)
						}
						current := "444"
						if lid == active {
							current = phone
						}
						changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES (?,?)`, lid, current)
						if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES (?)`, lid+"@lid"); err != nil {
							t.Fatal(err)
						}
						if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server) VALUES (?,?,?,'lid')`, lid, lid+"@lid", lid); err != nil {
							t.Fatal(err)
						}
						if _, err := ms.db.Exec(`INSERT INTO pending_edits VALUES (?,'LATER',?,'lid',0,10,'edit','[]',?,?)`, lid+"@lid", lid, now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
							t.Fatal(err)
						}
					}
					if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
						t.Fatal(err)
					}
					if err := ms.MigrateLegacyLIDSendersToPhones(path, testLogger()); err != nil {
						t.Fatal(err)
					}
					for _, lid := range order {
						var chat, sender, pending string
						if err := ms.db.QueryRow(`SELECT chat_jid,sender FROM messages WHERE id=?`, lid).Scan(&chat, &sender); err != nil {
							t.Fatal(err)
						}
						if err := ms.db.QueryRow(`SELECT chat_jid FROM pending_edits WHERE sender=?`, lid).Scan(&pending); err != nil {
							t.Fatal(err)
						}
						wantChat, wantSender := lid+"@lid", lid
						if lid == active {
							wantChat, wantSender = phone+"@s.whatsapp.net", phone
						}
						if chat != wantChat || sender != wantSender || pending != wantChat {
							t.Fatal(lid, chat, sender, pending)
						}
					}
					guarded, err := reverseLIDMigrationGuard(ms.db, active+"@lid", phone+"@s.whatsapp.net")
					if err != nil || guarded {
						t.Fatal("matching own record reverse-guarded", guarded, err)
					}
				})
			}
		}
	}
}
