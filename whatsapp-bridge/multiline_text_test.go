package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// The body a phone shows for the report in issue #877: a title, a list, a
// blank line and a second list. The archive used to keep only the title.
const multilineBody = "Compras\n- pao\n- leite\n\n- cafe"

func TestReceivedMultilineTextKeepsEveryLine(t *testing.T) {
	full := multilineBody
	wrap := func(m *waE2E.Message) *waE2E.FutureProofMessage {
		return &waE2E.FutureProofMessage{Message: m}
	}
	extended := &waE2E.ExtendedTextMessage{Text: proto.String(full), ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("QUOTE1")}}
	extendedMsg := &waE2E.Message{ExtendedTextMessage: extended}
	cases := []struct {
		name, want string
		msg        *waE2E.Message
	}{
		{name: "conversation", want: full, msg: &waE2E.Message{Conversation: proto.String(full)}},
		{name: "extended text", want: full, msg: extendedMsg},
		{
			name: "conversation fallback",
			want: full,
			msg:  &waE2E.Message{Conversation: proto.String("Compras"), ExtendedTextMessage: extended},
		},
		{
			name: "ephemeral",
			want: full,
			msg:  &waE2E.Message{EphemeralMessage: wrap(&waE2E.Message{Conversation: proto.String(full)})},
		},
		{
			name: "device sent",
			want: full,
			msg:  &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{Message: &waE2E.Message{Conversation: proto.String(full)}}},
		},
		{
			name: "document caption",
			want: full,
			msg:  &waE2E.Message{DocumentWithCaptionMessage: wrap(&waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String(full)}})},
		},
		{
			name: "view once",
			want: "🔒 " + full,
			msg:  &waE2E.Message{ViewOnceMessage: wrap(&waE2E.Message{Conversation: proto.String(full)})},
		},
		{
			// Edited is peeled before an ephemeral layer that was checked
			// earlier, so one pass leaves the first-line conversation in place.
			name: "edit envelope around ephemeral",
			want: full,
			msg: &waE2E.Message{EditedMessage: wrap(&waE2E.Message{
				Conversation:     proto.String("Compras"),
				EphemeralMessage: wrap(extendedMsg),
			})},
		},
		{
			name: "caption envelope around ephemeral",
			want: full,
			msg: &waE2E.Message{DocumentWithCaptionMessage: wrap(&waE2E.Message{
				Conversation:     proto.String("Compras"),
				EphemeralMessage: wrap(extendedMsg),
			})},
		},
		{
			name: "view once around device sent",
			want: "🔒 " + full,
			msg: &waE2E.Message{ViewOnceMessageV2: wrap(&waE2E.Message{
				Conversation:      proto.String("Compras"),
				DeviceSentMessage: &waE2E.DeviceSentMessage{Message: extendedMsg},
			})},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := newTestMessageStore(t)
			b := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger())
			event := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
			event.Info.ID = "MULTI"
			event.Info.Timestamp = time.Unix(1772359200, 0)
			event.Message = tc.msg
			before := proto.Clone(tc.msg)
			b.handleEvent(event, nil)
			var content string
			if err := ms.db.QueryRow("SELECT content FROM messages WHERE id=?", event.Info.ID).Scan(&content); err != nil {
				t.Fatal(err)
			}
			if content != tc.want || !proto.Equal(before, tc.msg) {
				t.Fatalf("content=%q want=%q mutated=%t", content, tc.want, !proto.Equal(before, tc.msg))
			}
		})
	}
}

func TestOuterTextSurvivesUncaptionedInnerMedia(t *testing.T) {
	full := multilineBody
	image := &waE2E.ImageMessage{URL: proto.String("https://example.invalid/photo.jpg"), Mimetype: proto.String("image/jpeg")}
	cases := []struct {
		name, want string
		msg        *waE2E.Message
	}{
		{
			name: "outer text and inner image without caption",
			want: full,
			msg: &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
				Conversation:     proto.String(full),
				EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: image}},
			}}},
		},
		{
			name: "inner caption is the body",
			want: full,
			msg: &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
				Conversation: proto.String("Compras"),
				EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
					Caption: proto.String(full), URL: image.URL, Mimetype: image.Mimetype,
				}}},
			}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := newTestMessageStore(t)
			b := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger())
			event := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
			event.Info.ID = "MULTI-MEDIA"
			event.Info.Timestamp = time.Unix(1772359200, 0)
			event.Message = tc.msg
			before := proto.Clone(tc.msg)
			b.handleEvent(event, nil)
			var content, kind string
			if err := ms.db.QueryRow("SELECT content, media_type FROM messages WHERE id=?", event.Info.ID).Scan(&content, &kind); err != nil {
				t.Fatal(err)
			}
			if content != tc.want || kind != "image" || !proto.Equal(before, tc.msg) {
				t.Fatalf("content=%q kind=%q want=%q mutated=%t", content, kind, tc.want, !proto.Equal(before, tc.msg))
			}
		})
	}
}

func TestSameLinePrefixKeepsConversation(t *testing.T) {
	cases := []struct {
		name, conversation, extended, want string
	}{
		{name: "same line", conversation: "Compras", extended: "Compras da feira", want: "Compras"},
		{name: "same line then a break", conversation: "Compras", extended: "Compras da feira\n- pao", want: "Compras"},
		{name: "following lines", conversation: "Compras\n- pao", extended: multilineBody, want: multilineBody},
		{
			name:         "crlf after two lines",
			conversation: "Compras\r\n- pao",
			extended:     "Compras\r\n- pao\r\n- leite\n\n- cafe",
			want:         "Compras\r\n- pao\r\n- leite\n\n- cafe",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := newTestMessageStore(t)
			b := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger())
			event := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
			event.Info.ID = "MULTI-PREFIX"
			event.Info.Timestamp = time.Unix(1772359200, 0)
			event.Message = &waE2E.Message{
				Conversation:        proto.String(tc.conversation),
				ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(tc.extended)},
			}
			b.handleEvent(event, nil)
			var content string
			if err := ms.db.QueryRow("SELECT content FROM messages WHERE id=?", event.Info.ID).Scan(&content); err != nil {
				t.Fatal(err)
			}
			if content != tc.want {
				t.Fatalf("content=%q want=%q", content, tc.want)
			}
		})
	}
}

func TestHistoryMultilineFallbackKeepsEveryLine(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger())
	full := multilineBody
	fixture := largeHistoryFixture(1)
	msg := &waE2E.Message{
		Conversation:        proto.String("Compras"),
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(full)},
	}
	fixture.Data.Conversations[0].Messages[0].Message.Message = msg
	before := proto.Clone(msg)
	b.handleHistorySync(fixture)
	var content string
	if err := ms.db.QueryRow("SELECT content FROM messages WHERE id='H0'").Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != full || !proto.Equal(before, msg) {
		t.Fatalf("history content=%q mutated=%t", content, !proto.Equal(before, msg))
	}
}

func TestSenderEditReplacesStoredTextWithMultilineBody(t *testing.T) {
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger())
	stamp := time.Unix(1772359200, 0)
	full := multilineBody
	original := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "Compras")
	original.Info.ID = "MULTI-EDIT"
	original.Info.Timestamp = stamp
	b.handleEvent(original, nil)

	// The edit is nested against the SDK unwrap order, and the replacement
	// repeats the first line in conversation while the phone shows the rest
	// in extendedTextMessage.
	edit := incomingEdit(original.Info.ID, "Compras", stamp.Add(time.Minute).UnixMilli())
	protocol := edit.EditedMessage.Message.ProtocolMessage
	protocol.EditedMessage = &waE2E.Message{
		Conversation:        proto.String("Compras"),
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(full)},
	}
	edit.EditedMessage.Message = &waE2E.Message{
		Conversation:     proto.String("Compras"),
		EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ProtocolMessage: protocol}},
	}
	event := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
	event.Info.ID = "MULTI-EDIT-EVENT"
	event.Info.Timestamp = stamp.Add(time.Minute)
	event.Message = edit
	b.handleEvent(event, nil)

	var content, previous string
	var edited int64
	var rows int
	if err := ms.db.QueryRow("SELECT content, original_content, message_edit_timestamp FROM messages WHERE id=?", original.Info.ID).Scan(&content, &previous, &edited); err != nil {
		t.Fatal(err)
	}
	if err := ms.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if content != full || previous != "Compras" || edited != stamp.Add(time.Minute).UnixMilli() || rows != 1 {
		t.Fatalf("content=%q previous=%q edited=%d rows=%d", content, previous, edited, rows)
	}
}
