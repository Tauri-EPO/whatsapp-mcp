package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestExtractMessageDoesNotMutateInput(t *testing.T) {
	inner := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("secret"), URL: proto.String("https://x/enc"), MediaKey: []byte("k"), FileSHA256: []byte("s"), FileEncSHA256: []byte("e"), FileLength: proto.Uint64(9)}}
	wrapper := &waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: inner}}
	ex := extractMessage(wrapper, time.Now(), "ID1")
	if !ex.viewOnce || ex.mediaType != "image" || ex.inner != inner || ex.fileLen != 9 {
		t.Fatalf("extract = %+v", ex)
	}
	if wrapper.ViewOnceMessageV2 == nil {
		t.Fatal("input message must not be mutated")
	}
	if ex.empty() {
		t.Fatal("image is not empty")
	}
	if extractMessage(&waE2E.Message{}, time.Now(), "x").empty() != true {
		t.Fatal("empty message must be empty")
	}
	if extractMessage(nil, time.Now(), "x").empty() != true {
		t.Fatal("nil message must be empty")
	}
}

func TestPersistMessageWritesSideTables(t *testing.T) {
	ms := newTestMessageStore(t)
	const chat = "5511999999999@s.whatsapp.net"
	_ = ms.StoreChat(chat, "A", time.Now())
	poll := extractMessage(pollCreationMsg("Q?", "a", "b"), time.Now(), "P1")
	if err := persistMessage(ms, "P1", chat, "x", time.Now(), false, poll, true, testLogger()); err != nil {
		t.Fatal(err)
	}
	if p, err := ms.GetPoll("P1", chat); err != nil || len(p.Options) != 2 {
		t.Fatalf("poll side table: %v %+v", err, p)
	}
	vo := extractMessage(&waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: &waE2E.Message{Conversation: proto.String("once")}}}, time.Now(), "V1")
	if err := persistMessage(ms, "V1", chat, "x", time.Now(), false, vo, true, testLogger()); err != nil {
		t.Fatal(err)
	}
	var flag bool
	_ = ms.db.QueryRow(`SELECT view_once FROM messages WHERE id = 'V1'`).Scan(&flag)
	if !flag {
		t.Fatal("view_once flag not set")
	}
	// Inside a batch the same function works against the transaction.
	err := ms.Batch(func(b *messageBatch) error {
		return persistMessage(b, "B1", chat, "x", time.Now(), false, extractMessage(&waE2E.Message{Conversation: proto.String("hi")}, time.Now(), "B1"), false, testLogger())
	})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	_ = ms.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = 'B1'`).Scan(&n)
	if n != 1 {
		t.Fatal("batched row missing")
	}
}

func TestPeelUnwrapNewEnvelopes(t *testing.T) {
	wrap := func(m *waE2E.Message) *waE2E.FutureProofMessage { return &waE2E.FutureProofMessage{Message: m} }

	t.Run("quoted single-layer", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			quoted *waE2E.Message
			want   string
		}{
			{
				name:   "spoiler",
				quoted: &waE2E.Message{SpoilerMessage: wrap(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("hidden spoiler")}})},
				want:   "hidden spoiler",
			},
			{
				name:   "group mentioned",
				quoted: &waE2E.Message{GroupMentionedMessage: wrap(&waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("team ping")}})},
				want:   "team ping",
			},
			{
				name:   "audio sticker",
				quoted: &waE2E.Message{AudioStickerMessage: wrap(&waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("audio sticker note")}})},
				want:   "audio sticker note",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reply := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
					Text: proto.String("reply"),
					ContextInfo: &waE2E.ContextInfo{
						StanzaID:      proto.String("Q1"),
						Participant:   proto.String("5511999999999@s.whatsapp.net"),
						QuotedMessage: tc.quoted,
					},
				}}
				_, _, got := extractQuotedMessageInfo(reply)
				if got != tc.want {
					t.Fatalf("quoted content = %q, want %q", got, tc.want)
				}
			})
		}
		sticker := &waE2E.StickerMessage{URL: proto.String("https://example.invalid/s")}
		peeled, _ := peelRemaining(&waE2E.Message{AudioStickerMessage: wrap(&waE2E.Message{StickerMessage: sticker})})
		if peeled.GetStickerMessage() != sticker {
			t.Fatalf("audio sticker not peeled: %+v", peeled)
		}
	})

	t.Run("reverse-nested history sync", func(t *testing.T) {
		ms := newTestMessageStore(t)
		b := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger())
		fixture := shareHistoryFixture(3)
		chat := "120363000000000001@g.us"
		fixture.Data.Conversations[0].ID = proto.String(chat)
		fixture.Data.Conversations[0].Messages[0].Message.Message = &waE2E.Message{
			DocumentWithCaptionMessage: wrap(&waE2E.Message{
				SpoilerMessage: wrap(&waE2E.Message{
					DocumentMessage: &waE2E.DocumentMessage{
						Caption:  proto.String("nested spoiler doc"),
						FileName: proto.String("report.pdf"),
						URL:      proto.String("https://example.invalid/doc"),
					},
				}),
			}),
		}
		fixture.Data.Conversations[0].Messages[1].Message.Message = &waE2E.Message{
			DocumentWithCaptionMessage: wrap(&waE2E.Message{
				Conversation: proto.String("first line"),
				GroupMentionedMessage: wrap(&waE2E.Message{
					ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("first line\nsecond line")},
				}),
			}),
		}
		fixture.Data.Conversations[0].Messages[2].Message.Message = &waE2E.Message{
			LottieStickerMessage: wrap(&waE2E.Message{
				AudioStickerMessage: wrap(&waE2E.Message{
					StickerMessage: &waE2E.StickerMessage{URL: proto.String("https://example.invalid/sticker")},
				}),
			}),
		}
		b.handleHistorySync(fixture)
		for i, tc := range []struct {
			content, media string
		}{
			{"nested spoiler doc", "document"},
			{"first line\nsecond line", ""},
			{"", "sticker"},
		} {
			id := fixture.Data.Conversations[0].Messages[i].GetMessage().GetKey().GetID()
			var content, media string
			if err := ms.db.QueryRow(`SELECT content, COALESCE(media_type, '') FROM messages WHERE id=? AND chat_jid=?`, id, chat).Scan(&content, &media); err != nil {
				t.Fatalf("row %s missing: %v", id, err)
			}
			if content != tc.content || media != tc.media {
				t.Fatalf("row %s = (%q, %q), want (%q, %q)", id, content, media, tc.content, tc.media)
			}
		}
	})

	t.Run("nested edit", func(t *testing.T) {
		editProto := &waE2E.ProtocolMessage{
			Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
			Key:           &waCommon.MessageKey{ID: proto.String("ORIG1")},
			EditedMessage: &waE2E.Message{Conversation: proto.String("edited body")},
		}
		for _, tc := range []struct {
			name string
			msg  *waE2E.Message
		}{
			{
				name: "edited around spoiler",
				msg:  &waE2E.Message{EditedMessage: wrap(&waE2E.Message{SpoilerMessage: wrap(&waE2E.Message{ProtocolMessage: editProto})})},
			},
			{
				name: "document around group mentioned",
				msg:  &waE2E.Message{DocumentWithCaptionMessage: wrap(&waE2E.Message{GroupMentionedMessage: wrap(&waE2E.Message{ProtocolMessage: editProto})})},
			},
			{
				name: "edited around audio sticker",
				msg:  &waE2E.Message{EditedMessage: wrap(&waE2E.Message{AudioStickerMessage: wrap(&waE2E.Message{ProtocolMessage: editProto})})},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ex := extractMessage(tc.msg, time.Now(), "EDIT1")
				if ex.edit == nil || ex.edit.GetKey().GetID() != "ORIG1" {
					t.Fatalf("nested edit not extracted: %+v", ex)
				}
			})
		}
	})
}
