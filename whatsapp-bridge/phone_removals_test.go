package main

import (
	"fmt"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestPhoneRemovalsObserveOnly(t *testing.T) {
	for _, kind := range []string{"delete_for_me", "delete_chat", "clear_chat"} {
		t.Run(kind, func(t *testing.T) {
			ms := newTestMessageStore(t)
			log := &recordingLogger{}
			chat := types.NewJID("222", types.DefaultUserServer)
			lid := types.NewJID("111", types.HiddenUserServer)
			b := testBridge(t, newTestClient(&mockLIDStore{pnByLID: map[types.JID]types.JID{lid: chat}}), ms, log)
			if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES (?)`, chat.String()); err != nil {
				t.Fatal(err)
			}
			if _, err := ms.db.Exec(`INSERT INTO messages(id,chat_jid,content) VALUES ('PRIVATEID',?,'private text')`, chat.String()); err != nil {
				t.Fatal(err)
			}
			for _, replay := range []bool{false, true} {
				switch kind {
				case "delete_for_me":
					b.handleEvent(&events.DeleteForMe{ChatJID: lid, MessageID: "PRIVATEID", FromFullSync: replay}, nil)
				case "delete_chat":
					b.handleEvent(&events.DeleteChat{JID: lid, FromFullSync: replay}, nil)
				case "clear_chat":
					b.handleEvent(&events.ClearChat{JID: lid, FromFullSync: replay}, nil)
				}
			}
			text := log.String()
			if strings.Count(text, "[INFO]") != 1 || !strings.Contains(text, "kind="+kind+" chat="+chat.String()) || strings.Contains(text, "private text") {
				t.Fatal(text)
			}
			for _, line := range strings.Split(text, "\n") {
				if strings.Contains(line, "[INFO]") && strings.Contains(line, "PRIVATEID") {
					t.Fatal(line)
				}
			}
			var content string
			var deleted any
			if err := ms.db.QueryRow(`SELECT content,deleted_at FROM messages WHERE id='PRIVATEID'`).Scan(&content, &deleted); err != nil || content != "private text" || deleted != nil {
				t.Fatalf("archive changed: %q %v %v", content, deleted, err)
			}
			metrics := b.renderMetrics()
			for _, label := range []string{"delete_for_me", "delete_chat", "clear_chat"} {
				want := 0
				if label == kind {
					want = 1
				}
				if !strings.Contains(metrics, fmt.Sprintf(`whatsapp_bridge_phone_removals_total{kind="%s"} %d`, label, want)) {
					t.Fatal(metrics)
				}
			}
		})
	}
}

func TestPhoneRemovalEmptyChatIgnored(t *testing.T) {
	log := &recordingLogger{}
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), log)
	for _, event := range []any{&events.ClearChat{}, &events.DeleteChat{}, &events.DeleteForMe{}} {
		b.handleEvent(event, nil)
	}
	if log.String() != "" || b.metrics.phoneDeleteForMe.Load()+b.metrics.phoneDeleteChat.Load()+b.metrics.phoneClearChat.Load() != 0 {
		t.Fatal("empty chat produced an observation", log.String())
	}
}
