package main

import (
	"testing"
	"time"
)

func TestPhoneDeletedSchemaUpgradeAndUpsert(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.db.Exec("ALTER TABLE messages DROP COLUMN phone_deleted_at"); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	stamp := time.Date(2026, 12, 5, 12, 0, 0, 0, time.FixedZone("fixture", 3*3600))
	if err = store.StoreChat("222@s.whatsapp.net", "Alice", stamp); err != nil {
		t.Fatal(err)
	}
	message := storedMessage{ID: "MARKED", ChatJID: "222@s.whatsapp.net", Timestamp: stamp, Content: "before", PhoneDeletedAt: &stamp}
	if err = store.StoreMessage(message); err != nil {
		t.Fatal(err)
	}
	message.PhoneDeletedAt = nil
	message.HistoryReplay = true
	message.Content = "after"
	if err = store.StoreMessage(message); err != nil {
		t.Fatal(err)
	}
	var marked, content string
	if err = store.db.QueryRow("SELECT CAST(phone_deleted_at AS TEXT),content FROM messages WHERE id='MARKED'").Scan(&marked, &content); err != nil || marked != dbTime(stamp) || content != "after" {
		t.Fatal(marked, content, err)
	}
}

func TestPhoneDeletedLIDCopyAndCollision(t *testing.T) {
	for _, which := range []string{"copy", "lid", "phone", "both"} {
		t.Run(which, func(t *testing.T) {
			store := newTestMessageStore(t)
			stamp := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
			later := stamp.Add(time.Hour)
			for _, chat := range []string{"111@lid", "222@s.whatsapp.net"} {
				if which == "copy" && chat == "222@s.whatsapp.net" {
					continue
				}
				if err := store.StoreChat(chat, "Alice", stamp); err != nil {
					t.Fatal(err)
				}
				message := storedMessage{ID: "MARKED", ChatJID: chat, Timestamp: stamp, Content: "kept"}
				if (chat == "111@lid" && which != "phone") || (chat == "222@s.whatsapp.net" && (which == "phone" || which == "both")) {
					message.PhoneDeletedAt = &stamp
					if chat == "222@s.whatsapp.net" {
						message.PhoneDeletedAt = &later
					}
				}
				if err := store.StoreMessage(message); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := store.MigrateLegacyLIDChatsToPhoneJIDs(lidCollisionMapping(t), testLogger()); err != nil {
					t.Fatal(err)
				}
			}
			want := dbTime(stamp)
			if which == "phone" || which == "both" {
				want = dbTime(later)
			}
			var got string
			if err := store.db.QueryRow("SELECT CAST(phone_deleted_at AS TEXT) FROM messages WHERE id='MARKED' AND chat_jid='222@s.whatsapp.net'").Scan(&got); err != nil || got != want {
				t.Fatal(got, want, err)
			}
		})
	}
}
