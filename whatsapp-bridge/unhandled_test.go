package main

import (
	"database/sql"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestDescribeUnhandled_NilAndHousekeepingSkipped(t *testing.T) {
	if typ, text := describeUnhandled(nil); typ != "" || text != "" {
		t.Fatalf("nil message = (%q, %q), want empty", typ, text)
	}
	if typ, text := describeUnhandled(&waE2E.Message{}); typ != "" || text != "" {
		t.Fatalf("empty message = (%q, %q), want empty", typ, text)
	}

	// Verify every skipped field name exists on waE2E.Message and produces no
	// fallback when populated alone (or alongside messageContextInfo).
	desc := (&waE2E.Message{}).ProtoReflect().Descriptor().Fields()
	for name := range unhandledHousekeepingFields {
		fd := desc.ByName(protoreflect.Name(name))
		if fd == nil {
			t.Fatalf("housekeeping skip list names non-existent waE2E.Message field %q", name)
		}
		m := &waE2E.Message{
			MessageContextInfo: &waE2E.MessageContextInfo{DeviceListMetadataVersion: proto.Int32(2)},
		}
		switch fd.Kind() {
		case protoreflect.StringKind:
			m.ProtoReflect().Set(fd, protoreflect.ValueOfString(""))
		case protoreflect.MessageKind:
			m.ProtoReflect().Mutable(fd)
		default:
			t.Fatalf("unexpected kind %v for %s", fd.Kind(), name)
		}
		if typ, text := describeUnhandled(m); typ != "" || text != "" {
			t.Errorf("housekeeping field %s = (%q, %q), want empty", name, typ, text)
		}
	}

	// A housekeeping payload combined with an unparsed payload still reports the unparsed payload.
	mixed := &waE2E.Message{
		SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{GroupID: proto.String("120363000000000001@g.us")},
		MessageContextInfo:           &waE2E.MessageContextInfo{DeviceListMetadataVersion: proto.Int32(2)},
		StickerPackMessage:           &waE2E.StickerPackMessage{Name: proto.String("Cats"), Publisher: proto.String("Studio")},
	}
	typ, text := describeUnhandled(mixed)
	if typ != "stickerPackMessage" || text != "Cats\nStudio" {
		t.Fatalf("mixed housekeeping+unparsed = (%q, %q), want (stickerPackMessage, Cats\\nStudio)", typ, text)
	}
}

func TestDescribeUnhandled_CollectsReadableTextAndSkipsContextInfo(t *testing.T) {
	t.Run("sticker pack skips contextInfo quoted text and opaque fields", func(t *testing.T) {
		msg := &waE2E.Message{
			StickerPackMessage: &waE2E.StickerPackMessage{
				StickerPackID:   proto.String("opaque-pack-id"),
				Name:            proto.String("Weekend Pack"),
				Publisher:       proto.String("Alice"),
				Caption:         proto.String("Fresh stickers"),
				PackDescription: proto.String("Ten cozy icons"),
				DirectPath:      proto.String("/v/secret-direct-path"),
				ContextInfo: &waE2E.ContextInfo{
					StanzaID: proto.String("QUOTE1"),
					QuotedMessage: &waE2E.Message{
						Conversation: proto.String("QUOTED-SECRET-NEVER-INCLUDE"),
					},
				},
			},
		}
		typ, text := describeUnhandled(msg)
		if typ != "stickerPackMessage" {
			t.Fatalf("type = %q, want stickerPackMessage", typ)
		}
		want := "Weekend Pack\nAlice\nFresh stickers\nTen cozy icons"
		if text != want {
			t.Fatalf("fallback = %q, want %q", text, want)
		}
		for _, forbidden := range []string{"QUOTED-SECRET-NEVER-INCLUDE", "opaque-pack-id", "secret-direct-path", "QUOTE1"} {
			if strings.Contains(text, forbidden) {
				t.Errorf("fallback leaked %q: %q", forbidden, text)
			}
		}
	})

	t.Run("business interactive carousel card collects cards in deterministic order", func(t *testing.T) {
		msg := &waE2E.Message{
			InteractiveMessage: &waE2E.InteractiveMessage{
				Header: &waE2E.InteractiveMessage_Header{Title: proto.String("Seasonal Catalog")},
				Footer: &waE2E.InteractiveMessage_Footer{Text: proto.String("Reply for details")},
				ContextInfo: &waE2E.ContextInfo{
					QuotedMessage: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("DO-NOT-COPY-QUOTE")}},
				},
				InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{
					CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
						Cards: []*waE2E.InteractiveMessage{
							{
								Header: &waE2E.InteractiveMessage_Header{Title: proto.String("Card One")},
								Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Blue mug")},
								ContextInfo: &waE2E.ContextInfo{
									QuotedMessage: &waE2E.Message{Conversation: proto.String("CARD-QUOTE-IGNORED")},
								},
							},
							{
								Header: &waE2E.InteractiveMessage_Header{Title: proto.String("Card Two")},
								Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Green notebook")},
							},
						},
					},
				},
			},
		}
		ex := extractMessage(msg, time.Now(), "CAROUSEL1")
		if ex.unhandledType != "interactiveMessage" || ex.unhandledPlaceholder {
			t.Fatalf("extract = (%q, placeholder=%v)", ex.unhandledType, ex.unhandledPlaceholder)
		}
		want := "Seasonal Catalog\nReply for details\nCard One\nBlue mug\nCard Two\nGreen notebook"
		if ex.content != want {
			t.Fatalf("content = %q, want %q", ex.content, want)
		}
		if strings.Contains(ex.content, "DO-NOT-COPY-QUOTE") || strings.Contains(ex.content, "CARD-QUOTE-IGNORED") {
			t.Fatalf("quoted text leaked into carousel fallback: %q", ex.content)
		}
	})

	t.Run("newsletter invite omits JID and keeps name and caption", func(t *testing.T) {
		msg := &waE2E.Message{
			NewsletterAdminInviteMessage: &waE2E.NewsletterAdminInviteMessage{
				NewsletterJID:  proto.String("example@newsletter"),
				NewsletterName: proto.String("Community Updates"),
				Caption:        proto.String("Manage channel posts"),
				ContextInfo: &waE2E.ContextInfo{
					QuotedMessage: &waE2E.Message{Conversation: proto.String("NEVER-QUOTED")},
				},
			},
		}
		typ, text := describeUnhandled(msg)
		if typ != "newsletterAdminInviteMessage" || text != "Community Updates\nManage channel posts" {
			t.Fatalf("got (%q, %q)", typ, text)
		}
	})
}

func TestDescribeUnhandled_PlaceholderWhenNoReadableText(t *testing.T) {
	msg := &waE2E.Message{
		RequestLocationMessage: &waE2E.RequestLocationMessage{
			ContextInfo: &waE2E.ContextInfo{
				QuotedMessage: &waE2E.Message{Conversation: proto.String("quoted words must not fill placeholder")},
			},
		},
	}
	typ, text, placeholder := extractUnhandled(msg)
	if typ != "requestLocationMessage" || !placeholder {
		t.Fatalf("got (%q, %q, placeholder=%v)", typ, text, placeholder)
	}
	if want := "[unsupported WhatsApp message: requestLocationMessage]"; text != want {
		t.Fatalf("fallback = %q, want %q", text, want)
	}

	blank := &waE2E.Message{
		QuestionResponseMessage: &waE2E.QuestionResponseMessage{Text: proto.String("   \t\n  ")},
	}
	typ, text, placeholder = extractUnhandled(blank)
	if typ != "questionResponseMessage" || !placeholder || text != "[unsupported WhatsApp message: questionResponseMessage]" {
		t.Fatalf("whitespace-only = (%q, %q, placeholder=%v)", typ, text, placeholder)
	}
}

func TestDescribeUnhandled_EnvelopesAndBounds(t *testing.T) {
	t.Run("ephemeral wrapped unparsed message", func(t *testing.T) {
		raw := &waE2E.Message{
			EphemeralMessage: &waE2E.FutureProofMessage{
				Message: &waE2E.Message{
					QuestionResponseMessage: &waE2E.QuestionResponseMessage{
						Text: proto.String("Yes, Saturday works"),
					},
				},
			},
		}
		typ, text := describeUnhandled(raw)
		if typ != "questionResponseMessage" || text != "Yes, Saturday works" {
			t.Fatalf("ephemeral describeUnhandled = (%q, %q)", typ, text)
		}
		ex := extractMessage(raw, time.Now(), "EPH1")
		if ex.unhandledType != "questionResponseMessage" || ex.content != "Yes, Saturday works" || ex.viewOnce {
			t.Fatalf("ephemeral extractMessage = %+v", ex)
		}
	})

	t.Run("view-once wrapped unparsed message preserves view-once marker", func(t *testing.T) {
		raw := &waE2E.Message{
			ViewOnceMessageV2: &waE2E.FutureProofMessage{
				Message: &waE2E.Message{
					StickerPackMessage: &waE2E.StickerPackMessage{
						Name: proto.String("One-time pack"),
					},
				},
			},
		}
		ex := extractMessage(raw, time.Now(), "VO1")
		if ex.unhandledType != "stickerPackMessage" || !ex.viewOnce || ex.content != "🔒 One-time pack" {
			t.Fatalf("view-once extractMessage = %+v", ex)
		}
	})

	t.Run("bounds total rune length safely for ASCII and multi-byte UTF-8", func(t *testing.T) {
		for name, payload := range map[string]string{
			"ascii":   strings.Repeat("a", 10000),
			"unicode": strings.Repeat("界", 5000),
		} {
			t.Run(name, func(t *testing.T) {
				msg := &waE2E.Message{
					QuestionResponseMessage: &waE2E.QuestionResponseMessage{Text: proto.String(payload)},
				}
				typ, text := describeUnhandled(msg)
				if typ != "questionResponseMessage" {
					t.Fatalf("type = %q", typ)
				}
				if got := utf8.RuneCountInString(text); got != unhandledMaxRunes {
					t.Fatalf("rune count = %d, want %d", got, unhandledMaxRunes)
				}
				if !utf8.ValidString(text) || !strings.HasSuffix(text, unhandledTruncatedSuffix) {
					t.Fatalf("invalid or untruncated output: valid=%v suffix=%q", utf8.ValidString(text), text[max(0, len(text)-20):])
				}
			})
		}
	})

	t.Run("bounds recursion depth on deeply nested messages", func(t *testing.T) {
		deep := &waE2E.Message{Conversation: proto.String("too deep")}
		for range unhandledMaxDepth + 4 {
			deep = &waE2E.Message{CommentMessage: &waE2E.CommentMessage{Message: deep}}
		}
		typ, text, placeholder := extractUnhandled(deep)
		if typ != "commentMessage" || !placeholder || text != "[unsupported WhatsApp message: commentMessage]" {
			t.Fatalf("deep recursion = (%q, %q, placeholder=%v)", typ, text, placeholder)
		}
	})
}

func TestHandleMessage_UnhandledStoredWarnedAndHousekeepingSkipped(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Close() }()

	rec := installRecordingLogger(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, rec)
	b.MediaAutoDownload = false
	srv, posts, payloads := contentKindsWebhook(t)
	b.Webhook = newWebhookSender("", true)
	b.Webhook.url = srv.URL

	// 1. Housekeeping-only message stores no row, creates no chat, logs no WARN, sends no webhook.
	hk := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
	hk.Info.ID = "HK1"
	hk.Message = &waE2E.Message{
		SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{GroupID: proto.String("120363000000000001@g.us")},
	}
	b.handleMessage(hk)
	var rows int
	if err := ms.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("housekeeping stored %d rows (err=%v)", rows, err)
	}
	if strings.Contains(rec.String(), "[WARN]") || posts.Load() != 0 {
		t.Fatalf("housekeeping emitted WARN or webhook: posts=%d log=%s", posts.Load(), rec.String())
	}

	// 2. Unparsed message with readable text: stored, FTS-indexed, webhook forwarded,
	// and exactly one WARN naming type, ID and chat without leaking content.
	bodyText := "unique-unparsed-body-phrase"
	readable := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
	readable.Info.ID = "UNH1"
	readable.Message = &waE2E.Message{
		EphemeralMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{
				StickerPackMessage: &waE2E.StickerPackMessage{
					Name:    proto.String(bodyText),
					Caption: proto.String("Pack caption"),
					ContextInfo: &waE2E.ContextInfo{
						QuotedMessage: &waE2E.Message{Conversation: proto.String("never-attribute-quoted")},
					},
				},
			},
		},
	}
	b.handleMessage(readable)
	var content string
	var mediaType sql.NullString
	if err := ms.db.QueryRow("SELECT content, media_type FROM messages WHERE id='UNH1' AND chat_jid=?", phonePN.String()).Scan(&content, &mediaType); err != nil {
		t.Fatalf("readable unhandled row missing: %v", err)
	}
	if content != bodyText+"\nPack caption" || mediaType.String != "" {
		t.Fatalf("stored = (%q, %q)", content, mediaType.String)
	}
	var ftsMatches int
	if err := ms.db.QueryRow("SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?", "caption").Scan(&ftsMatches); err != nil || ftsMatches != 1 {
		t.Fatalf("FTS matches = %d (err=%v)", ftsMatches, err)
	}
	if posts.Load() != 1 {
		t.Fatalf("readable unhandled webhook POSTs = %d, want 1", posts.Load())
	}
	if got := (<-payloads).Content; got != bodyText+"\nPack caption" {
		t.Fatalf("webhook content = %q", got)
	}
	warns := warnLines(rec.String())
	if len(warns) != 1 {
		t.Fatalf("want 1 WARN line, got %q", warns)
	}
	for _, want := range []string{"stickerPackMessage", "UNH1", phonePN.String()} {
		if !strings.Contains(warns[0], want) {
			t.Errorf("WARN missing %q: %s", want, warns[0])
		}
	}
	if strings.Contains(warns[0], bodyText) || strings.Contains(warns[0], "Pack caption") {
		t.Errorf("WARN leaked message content: %s", warns[0])
	}

	// 3. Unparsed message with no readable text: stored with placeholder, WARN logged,
	// and bare placeholder withheld from webhooks (like bareContentEnvelope).
	bare := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
	bare.Info.ID = "UNH2"
	bare.Message = &waE2E.Message{RequestLocationMessage: &waE2E.RequestLocationMessage{}}
	b.handleMessage(bare)
	if err := ms.db.QueryRow("SELECT content FROM messages WHERE id='UNH2' AND chat_jid=?", phonePN.String()).Scan(&content); err != nil {
		t.Fatalf("placeholder unhandled row missing: %v", err)
	}
	if want := "[unsupported WhatsApp message: requestLocationMessage]"; content != want {
		t.Fatalf("placeholder content = %q, want %q", content, want)
	}
	if posts.Load() != 1 {
		t.Fatalf("bare placeholder must not reach webhook, posts=%d", posts.Load())
	}
	warns = warnLines(rec.String())
	if len(warns) != 2 || !strings.Contains(warns[1], "requestLocationMessage") || !strings.Contains(warns[1], "UNH2") {
		t.Fatalf("want second WARN for UNH2, got %q", warns)
	}

	// 4. Ordinary text literally matching the placeholder still reaches the webhook without WARN.
	literal := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "[unsupported WhatsApp message: requestLocationMessage]")
	literal.Info.ID = "LIT1"
	b.handleMessage(literal)
	if posts.Load() != 2 || (<-payloads).Content != "[unsupported WhatsApp message: requestLocationMessage]" {
		t.Fatalf("ordinary literal text must reach webhook, posts=%d", posts.Load())
	}
	if got := len(warnLines(rec.String())); got != 2 {
		t.Fatalf("ordinary text emitted unexpected WARN: %d", got)
	}

	// 5. View-once wrapped unparsed message (SDK-unwrapped live path) keeps view_once flag and WARN.
	vo := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "")
	vo.Info.ID = "UNHVO1"
	vo.IsViewOnce = true
	vo.Message = &waE2E.Message{
		QuestionResponseMessage: &waE2E.QuestionResponseMessage{Text: proto.String("view-once answer")},
	}
	b.handleMessage(vo)
	var viewOnce bool
	if err := ms.db.QueryRow("SELECT content, view_once FROM messages WHERE id='UNHVO1' AND chat_jid=?", phonePN.String()).Scan(&content, &viewOnce); err != nil {
		t.Fatalf("view-once unhandled row missing: %v", err)
	}
	if !viewOnce || content != "🔒 view-once answer" {
		t.Fatalf("view-once stored = (%q, view_once=%v)", content, viewOnce)
	}
	warns = warnLines(rec.String())
	if len(warns) != 3 || !strings.Contains(warns[2], "questionResponseMessage") || !strings.Contains(warns[2], "UNHVO1") || strings.Contains(warns[2], "view-once answer") {
		t.Fatalf("want WARN for UNHVO1 without content, got %q", warns)
	}
}

func TestHandleHistorySync_UnhandledStoredWarnedAndHousekeepingSkipped(t *testing.T) {
	ms := newTestMessageStore(t)
	rec := installRecordingLogger(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, rec)

	chat := phonePN.String()
	bodyText := "history-only-unparsed-body"
	history := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_RECENT.Enum(),
			Conversations: []*waHistorySync.Conversation{{
				ID: proto.String(chat),
				Messages: []*waHistorySync.HistorySyncMsg{
					{
						Message: &waWeb.WebMessageInfo{
							Key:              &waCommon.MessageKey{ID: proto.String("HIST_HK"), RemoteJID: proto.String(chat), FromMe: proto.Bool(false)},
							MessageTimestamp: proto.Uint64(1772359203),
							Message:          &waE2E.Message{KeepInChatMessage: &waE2E.KeepInChatMessage{}},
						},
					},
					{
						Message: &waWeb.WebMessageInfo{
							Key:              &waCommon.MessageKey{ID: proto.String("HIST_TEXT"), RemoteJID: proto.String(chat), FromMe: proto.Bool(false)},
							MessageTimestamp: proto.Uint64(1772359202),
							Message: &waE2E.Message{
								EphemeralMessage: &waE2E.FutureProofMessage{
									Message: &waE2E.Message{
										NewsletterFollowerInviteMessageV2: &waE2E.NewsletterFollowerInviteMessage{
											NewsletterName: proto.String(bodyText),
											Caption:        proto.String("Follow along"),
											ContextInfo: &waE2E.ContextInfo{
												QuotedMessage: &waE2E.Message{Conversation: proto.String("history-quoted-ignored")},
											},
										},
									},
								},
							},
						},
					},
					{
						Message: &waWeb.WebMessageInfo{
							Key:              &waCommon.MessageKey{ID: proto.String("HIST_BARE"), RemoteJID: proto.String(chat), FromMe: proto.Bool(false)},
							MessageTimestamp: proto.Uint64(1772359201),
							Message: &waE2E.Message{
								ViewOnceMessageV2: &waE2E.FutureProofMessage{
									Message: &waE2E.Message{RequestPhoneNumberMessage: &waE2E.RequestPhoneNumberMessage{}},
								},
							},
						},
					},
				},
			}},
		},
	}

	b.handleHistorySync(history)

	var total int
	if err := ms.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid=?", chat).Scan(&total); err != nil || total != 2 {
		t.Fatalf("stored history rows = %d (err=%v), want 2", total, err)
	}
	var content string
	if err := ms.db.QueryRow("SELECT content FROM messages WHERE id='HIST_TEXT' AND chat_jid=?", chat).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != bodyText+"\nFollow along" {
		t.Fatalf("HIST_TEXT content = %q", content)
	}
	var viewOnce bool
	if err := ms.db.QueryRow("SELECT content, view_once FROM messages WHERE id='HIST_BARE' AND chat_jid=?", chat).Scan(&content, &viewOnce); err != nil {
		t.Fatal(err)
	}
	if !viewOnce || content != "🔒 [unsupported WhatsApp message: requestPhoneNumberMessage]" {
		t.Fatalf("HIST_BARE = (%q, view_once=%v)", content, viewOnce)
	}

	warns := warnLines(rec.String())
	if len(warns) != 2 {
		t.Fatalf("want 2 WARN lines from history sync, got %q", warns)
	}
	joinedWarns := strings.Join(warns, "\n")
	for _, want := range []string{"newsletterFollowerInviteMessageV2", "HIST_TEXT", "requestPhoneNumberMessage", "HIST_BARE", chat} {
		if !strings.Contains(joinedWarns, want) {
			t.Errorf("history WARN missing %q:\n%s", want, joinedWarns)
		}
	}
	if strings.Contains(joinedWarns, bodyText) || strings.Contains(joinedWarns, "Follow along") {
		t.Errorf("history WARN leaked message content:\n%s", joinedWarns)
	}
}

func warnLines(logOutput string) []string {
	var out []string
	for _, line := range strings.Split(logOutput, "\n") {
		if strings.HasPrefix(line, "[WARN]") {
			out = append(out, line)
		}
	}
	return out
}
