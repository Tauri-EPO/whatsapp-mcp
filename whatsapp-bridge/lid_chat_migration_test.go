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

func TestLIDSameTypeCredentialsLeavePayloadAlone(t *testing.T) {
	for _, phoneType := range []string{"image", "video"} {
		t.Run(phoneType, func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid'),('222@s.whatsapp.net')`); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,is_from_me,content,media_type,filename,timestamp,location,target_message_id,view_once,forwarding_score,message_edit_timestamp,original_content,mentions,quoted_message_id) VALUES ('MEDIA','222@s.whatsapp.net','222','s.whatsapp.net',0,'phone caption',?,'phone.png','2026-03-01 10:00:00+00:00','phone location','PHONE',0,3,40,'phone original','[]','PHONE')`, phoneType); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,is_from_me,content,media_type,filename,timestamp,url,media_key,file_sha256,file_enc_sha256,file_length,direct_path,media_presentation,media_retry_chat,media_retry_sender) VALUES ('MEDIA','111@lid','111','lid',0,'source caption','image','source.png','2026-03-01 11:00:00+00:00','https://example.com/media',x'01',x'02',x'03',42,'/source','{}','111@lid','111@lid')`); err != nil {
				t.Fatal(err)
			}
			credentials := func(chat string) string {
				var value string
				if err := ms.db.QueryRow(`SELECT json_array(url,hex(media_key),hex(file_sha256),hex(file_enc_sha256),file_length,direct_path,media_presentation,CAST(timestamp AS TEXT),media_retry_chat,media_retry_sender) FROM messages WHERE id='MEDIA' AND chat_jid=?`, chat).Scan(&value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			payload := func() string {
				var value string
				if err := ms.db.QueryRow(`SELECT json_array(sender,sender_server,is_from_me,content,media_type,filename,location,target_message_id,view_once,forwarding_score,message_edit_timestamp,original_content,mentions,quoted_message_id) FROM messages WHERE id='MEDIA' AND chat_jid='222@s.whatsapp.net'`).Scan(&value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			beforePayload, beforeCredentials, sourceCredentials := payload(), credentials("222@s.whatsapp.net"), credentials("111@lid")
			for range 2 {
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
					t.Fatal(err)
				}
			}
			want := beforeCredentials
			if phoneType == "image" {
				want = sourceCredentials
			}
			if got := credentials("222@s.whatsapp.net"); got != want {
				t.Fatal("wrong credential snapshot", got, want)
			}
			if payload() != beforePayload {
				t.Fatal("phone payload changed")
			}
		})
	}
}

func TestLIDPayloadAdoptionCarriesMissingSenderIdentity(t *testing.T) {
	for _, emptySender := range []any{nil, ""} {
		for _, own := range []bool{false, true} {
			t.Run(fmt.Sprintf("sender=%v/own=%v", emptySender, own), func(t *testing.T) {
				ms := newTestMessageStore(t)
				path := lidCollisionMapping(t)
				if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid'),('222@s.whatsapp.net')`); err != nil {
					t.Fatal(err)
				}
				if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,is_from_me,content) VALUES ('IDENTITY','111@lid','5511999999999','s.whatsapp.net',?,'payload')`, own); err != nil {
					t.Fatal(err)
				}
				if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,is_from_me,content) VALUES ('IDENTITY','222@s.whatsapp.net',?,NULL,'')`, emptySender); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
						t.Fatal(err)
					}
				}
				var sender, server, content string
				var fromMe bool
				if err := ms.db.QueryRow(`SELECT sender,sender_server,is_from_me,content FROM messages WHERE id='IDENTITY'`).Scan(&sender, &server, &fromMe, &content); err != nil || sender != "5511999999999" || server != "s.whatsapp.net" || fromMe != own || content != "payload" {
					t.Fatal("adopted payload lost identity", sender, server, fromMe, content, err)
				}
			})
		}
	}
}

func TestLIDChatMigrationPreservesEphemeralSetting(t *testing.T) {
	for _, tc := range []struct {
		name            string
		lidExpiration   uint32
		lidStamp        int64
		phoneExpiration uint32
		phoneStamp      int64
		phoneExists     bool
		wantExpiration  uint32
		wantStamp       int64
	}{
		{"new destination", 86400, 10, 0, 0, false, 86400, 10},
		{"newer LID", 86400, 30, 604800, 20, true, 86400, 30},
		{"newer phone disabled", 86400, 20, 0, 30, true, 0, 30},
		{"LID disables", 0, 40, 86400, 30, true, 0, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			if err := ms.UpdateChatEphemeralSettings("111@lid", tc.lidExpiration, tc.lidStamp); err != nil {
				t.Fatal(err)
			}
			if tc.phoneExists {
				if err := ms.UpdateChatEphemeralSettings("222@s.whatsapp.net", tc.phoneExpiration, tc.phoneStamp); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
					t.Fatal(err)
				}
			}
			var expiration uint32
			var stamp int64
			if err := ms.db.QueryRow(`SELECT ephemeral_expiration,ephemeral_setting_timestamp FROM chats WHERE jid='222@s.whatsapp.net'`).Scan(&expiration, &stamp); err != nil || expiration != tc.wantExpiration || stamp != tc.wantStamp {
				t.Fatal("timer pair lost", expiration, stamp, err)
			}
		})
	}
}

func TestLIDChatMigrationSelectsNewestSourceTimerPair(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	changeLIDMap(t, path, `INSERT INTO whatsmeow_lid_map VALUES ('333','222')`)
	if err := ms.UpdateChatEphemeralSettings("111@lid", 604800, 10); err != nil {
		t.Fatal(err)
	}
	if err := ms.UpdateChatEphemeralSettings("333@lid", 0, 20); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	var expiration, stamp int64
	if err := ms.db.QueryRow(`SELECT ephemeral_expiration,ephemeral_setting_timestamp FROM chats WHERE jid='222@s.whatsapp.net'`).Scan(&expiration, &stamp); err != nil || expiration != 0 || stamp != 20 {
		t.Fatal("mixed source timer pairs", expiration, stamp, err)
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

func TestGuardedChatClassifiesOtherSenderNamespaces(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	for _, stmt := range []string{
		`INSERT INTO lid_chat_migrations VALUES ('111@lid','222@s.whatsapp.net','2026-03-01 10:00:00+00:00')`,
		`INSERT INTO chats(jid) VALUES ('111@lid'),('5511999999999@s.whatsapp.net')`,
		`INSERT INTO messages(id,chat_jid,sender,sender_server,is_from_me) VALUES ('OWN','111@lid','5511999999999',NULL,1),('GUARDED','111@lid','111',NULL,0)`,
	} {
		if _, err := ms.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn='444'`)
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDSendersToPhones(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateSenderNamespaces(path, testLogger()); err != nil {
		t.Fatal(err)
	}
	var ownServer string
	var guardedServer sql.NullString
	if err := ms.db.QueryRow(`SELECT sender_server FROM messages WHERE id='OWN'`).Scan(&ownServer); err != nil || ownServer != "s.whatsapp.net" {
		t.Fatal("own sender left unclassified", ownServer, err)
	}
	if err := ms.db.QueryRow(`SELECT sender_server FROM messages WHERE id='GUARDED'`).Scan(&guardedServer); err != nil || guardedServer.String != "lid" {
		t.Fatal("guarded sender namespace not classified as LID", guardedServer, err)
	}
	quiet := &recordingLogger{}
	if err := ms.MigrateSenderNamespaces(path, quiet); err != nil {
		t.Fatal(err)
	}
	if quiet.String() != "" {
		t.Fatal("classified backfill was not quiet", quiet.String())
	}
	var sender string
	if err := ms.db.QueryRow(`SELECT sender FROM messages WHERE id='GUARDED'`).Scan(&sender); err != nil || sender != "111" {
		t.Fatal("guarded identity rewritten", sender, err)
	}
}

func TestLIDGuardRecognizesBrazilianMobileSpellings(t *testing.T) {
	for _, tc := range []struct {
		previous, current string
		guarded           bool
	}{
		{"551199999999", "5511999999999", false},
		{"5511999999999", "551199999999", false},
		{"5511999999999", "5511888888888", true},
	} {
		t.Run(tc.previous+"/"+tc.current, func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			now := time.Now()
			ms.pendingNow = func() time.Time { return now }
			log := &recordingLogger{}
			changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn=?`, tc.current)
			if _, err := ms.db.Exec(`INSERT INTO lid_chat_migrations VALUES ('111@lid',?,'2026-03-01 10:00:00+00:00')`, tc.previous+"@s.whatsapp.net"); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid'),('120363000000000001@g.us')`); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,sender,sender_server,is_from_me,content) VALUES ('ORIGINAL','111@lid','111','lid',0,'text'),('GROUP','120363000000000001@g.us','111',NULL,0,'text')`); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO pending_edits(chat_jid,target_id,sender,sender_server,is_from_me,edit_timestamp,content,mentions,arrived_ms,expires_ms) VALUES ('111@lid','LATER','111','lid',0,10,'edit','[]',?,?)`, now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO pending_receipts VALUES ('111@lid','LATER','111','lid','read',?,?,?)`, dbTime(now), now.UnixMilli(), now.Add(time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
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
			wantChat, wantRecord, wantSender := tc.current+"@s.whatsapp.net", tc.current+"@s.whatsapp.net", tc.current
			if tc.guarded {
				wantChat, wantRecord, wantSender = "111@lid", tc.previous+"@s.whatsapp.net", "111"
			}
			var chat, record, at, sender string
			var namespace sql.NullString
			if err := ms.db.QueryRow(`SELECT chat_jid FROM messages WHERE id='ORIGINAL'`).Scan(&chat); err != nil || chat != wantChat {
				t.Fatal("wrong chat guard", chat, err)
			}
			if err := ms.db.QueryRow(`SELECT phone_jid,CAST(migrated_at AS TEXT) FROM lid_chat_migrations WHERE lid_jid='111@lid'`).Scan(&record, &at); err != nil || record != wantRecord || at != "2026-03-01 10:00:00+00:00" {
				t.Fatal("record not reconciled", record, at, err)
			}
			if err := ms.db.QueryRow(`SELECT sender,sender_server FROM messages WHERE id='GROUP'`).Scan(&sender, &namespace); err != nil || sender != wantSender || (tc.guarded && namespace.String != "lid") || (!tc.guarded && namespace.String != "s.whatsapp.net") {
				t.Fatal("wrong sender guard", sender, namespace, err)
			}
			for _, table := range []string{"pending_edits", "pending_receipts"} {
				if err := ms.db.QueryRow(`SELECT chat_jid FROM ` + table).Scan(&chat); err != nil || chat != wantChat {
					t.Fatal("wrong pending guard", table, chat, err)
				}
			}
			if strings.Contains(log.String(), "[WARN]") != tc.guarded {
				t.Fatal("wrong warning", log.String())
			}
		})
	}
}

func TestLIDIdentityMigrationsNormalizeRecordedPhoneIndependently(t *testing.T) {
	for _, namespaceOnly := range []bool{false, true} {
		ms := newTestMessageStore(t)
		path := lidCollisionMapping(t)
		changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn='5511999999999'`)
		if _, err := ms.db.Exec(`INSERT INTO lid_chat_migrations VALUES ('111@lid','551199999999@s.whatsapp.net','2026-03-01 10:00:00+00:00'); INSERT INTO chats(jid) VALUES ('120363000000000001@g.us'); INSERT INTO messages(id,chat_jid,sender,sender_server) VALUES ('GROUP','120363000000000001@g.us','111',NULL)`); err != nil {
			t.Fatal(err)
		}
		if namespaceOnly {
			if err := ms.MigrateSenderNamespaces(path, testLogger()); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := ms.MigrateLegacyLIDSendersToPhones(path, testLogger()); err != nil {
				t.Fatal(err)
			}
		}
		var record, namespace string
		if err := ms.db.QueryRow(`SELECT phone_jid FROM lid_chat_migrations WHERE lid_jid='111@lid'`).Scan(&record); err != nil || record != "5511999999999@s.whatsapp.net" {
			t.Fatal(record, err)
		}
		want := "s.whatsapp.net"
		if namespaceOnly {
			want = "lid"
		}
		if err := ms.db.QueryRow(`SELECT sender_server FROM messages WHERE id='GROUP'`).Scan(&namespace); err != nil || namespace != want {
			t.Fatal(namespace, err)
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
	if _, err := ms.db.Exec(`INSERT INTO pending_edits(chat_jid,target_id,sender,sender_server,is_from_me,edit_timestamp,content,mentions,arrived_ms,expires_ms) VALUES ('120363000000000001@g.us','LATER','111','lid',0,10,'edit','[]',?,?)`, now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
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
	if strings.Count(log.String(), "[WARN]") != 2 || strings.Count(log.String(), "Skipping LID sender 111@lid: mapping changed") != 2 {
		t.Fatal(log.String())
	}
	for _, line := range strings.Split(log.String(), "\n") {
		if strings.Contains(line, "[WARN]") && (strings.Contains(line, "222") || strings.Contains(line, "444")) {
			t.Fatal("phone numbers in guard warning")
		}
	}

	var n int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE sender='111' AND ((id='KNOWN' AND sender_server='lid') OR (id='UNKNOWN' AND sender_server='lid'))`).Scan(&n); err != nil || n != 2 {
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

func changeLIDMap(t *testing.T, path, statement string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	boundPool(db, sessionPoolConns)
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(statement, args...); err != nil {
		t.Fatal(err)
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

func TestLIDCollisionNewerEditWinsWithoutChangingMedia(t *testing.T) {
	for _, phoneEdit := range []int64{0, 3000} {
		t.Run(fmt.Sprint(phoneEdit), func(t *testing.T) {
			ms := newTestMessageStore(t)
			path := lidCollisionMapping(t)
			log := &recordingLogger{}
			if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('111@lid'),('222@s.whatsapp.net')`); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,content,message_edit_timestamp,original_content,mentions,media_type,media_key,url,timestamp) VALUES ('EDIT','111@lid','hello2',2000,'hello','["111@lid"]','image',x'01','https://example.com/source','2026-03-01 10:00:00+00:00'),('EDIT','222@s.whatsapp.net','hello',?,'phone original','["222@s.whatsapp.net"]','video',x'02','https://example.com/phone','2026-03-01 11:00:00+00:00')`, phoneEdit); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, log); err != nil {
					t.Fatal(err)
				}
			}
			var content, original, mentions, media string
			var stamp int64
			if err := ms.db.QueryRow(`SELECT content,message_edit_timestamp,original_content,mentions,json_array(media_type,hex(media_key),url,CAST(timestamp AS TEXT)) FROM messages WHERE id='EDIT'`).Scan(&content, &stamp, &original, &mentions, &media); err != nil {
				t.Fatal(err)
			}
			wantContent, wantOriginal, wantMentions, wantStamp, merged := "hello", "phone original", `["222@s.whatsapp.net"]`, phoneEdit, 0
			if phoneEdit == 0 {
				wantContent, wantOriginal, wantMentions, wantStamp, merged = "hello2", "hello", `["111@lid"]`, 2000, 1
			}
			if content != wantContent || original != wantOriginal || mentions != wantMentions || stamp != wantStamp || media != `["video","02","https://example.com/phone","2026-03-01 11:00:00+00:00"]` {
				t.Fatal("wrong edit or changed media", content, original, mentions, stamp, media)
			}
			if queryMessageCount(ms, "111@lid") != 0 || !strings.Contains(log.String(), fmt.Sprintf("collisions=1 merged=%d", merged)) {
				t.Fatal("twin survived or wrong merge count", log.String())
			}
		})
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
	changeLIDMap(t, path, `UPDATE whatsmeow_lid_map SET pn='444' WHERE lid='111'; INSERT INTO whatsmeow_lid_map VALUES ('333','5511999999999')`)
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, log); err != nil {
		t.Fatal(err)
	}
	if queryMessageCount(ms, "111@lid") != 1 || queryMessageCount(ms, "444@s.whatsapp.net") != 0 || queryMessageCount(ms, "222@s.whatsapp.net") != 1 || queryMessageCount(ms, "5511999999999@s.whatsapp.net") != 1 {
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
