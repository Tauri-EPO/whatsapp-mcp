package main

import (
	"fmt"
	"testing"
	"time"
)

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

func TestLiveVoteEqualTimeRetainsDecodedSelection(t *testing.T) {
	ms := newTestMessageStore(t)
	stamp := time.Now()
	if err := ms.StorePollVote("POLL", "222@s.whatsapp.net", "222", []string{"A"}, stamp); err != nil {
		t.Fatal(err)
	}
	if err := ms.StoreUndecodablePollVote("POLL", "222@s.whatsapp.net", "222", stamp); err != nil {
		t.Fatal(err)
	}
	var selected string
	if err := ms.db.QueryRow(`SELECT selected_json FROM poll_votes WHERE poll_message_id='POLL'`).Scan(&selected); err != nil || selected != `["A"]` {
		t.Fatal(selected, err)
	}
}
