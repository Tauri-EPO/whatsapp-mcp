package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

// --- Test helpers ---

// mockLIDStore implements store.LIDStore with a simple in-memory map.
type mockLIDStore struct {
	store.NoopStore
	lidByPN map[types.JID]types.JID
	pnByLID map[types.JID]types.JID
}

func (m *mockLIDStore) GetLIDForPN(_ context.Context, pn types.JID) (types.JID, error) {
	if lid, ok := m.lidByPN[pn]; ok {
		return lid, nil
	}
	return types.EmptyJID, nil
}

func (m *mockLIDStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	if pn, ok := m.pnByLID[lid]; ok {
		return pn, nil
	}
	return types.EmptyJID, nil
}

func newTestClient(lidStore store.LIDStore) *whatsmeow.Client {
	noop := &store.NoopStore{}
	return &whatsmeow.Client{
		Store: &store.Device{
			LIDs:     lidStore,
			Contacts: noop,
		},
	}
}

// newTestClientWithSelf builds a test client with the user's own phone JID set
// on Store.ID, which the production code uses as the sender-alt hint for
// outgoing messages. Tests that exercise sender resolution for outgoing
// messages must use this constructor.
func newTestClientWithSelf(lidStore store.LIDStore, selfPhone types.JID) *whatsmeow.Client {
	c := newTestClient(lidStore)
	pn := selfPhone.ToNonAD()
	c.Store.ID = &pn
	return c
}

// querySender returns the sender column for the first message stored under a
// chat JID, or empty string if none.
func querySender(ms *MessageStore, chatJID string) string {
	var s string
	_ = ms.db.QueryRow("SELECT sender FROM messages WHERE chat_jid = ? LIMIT 1", chatJID).Scan(&s)
	return s
}

// testMemoryDSN is an in-memory database with the production time format,
// so raw timestamp text in tests matches what a real store holds.
const testMemoryDSN = "file::memory:?" + sqliteTimeFormat

func newTestMessageStore(t testing.TB) *MessageStore {
	t.Helper()
	testStoreDir(t)
	// The production opener, on a file: every pooled connection sees the same
	// database. Each `:memory:` connection used to be a separate, empty one, so
	// code under test that took a second connection (a background worker) got
	// "no such table" (#737, and main broken on arm64 by #818). One option
	// differs from production: synchronous(OFF), because a test never survives
	// a power cut and an fsync per commit made each store ~20x slower to set
	// up. Foreign keys are on, as in production (#864): a message needs its
	// chat row first.
	options := messagesWriterOptions + "&_pragma=synchronous(OFF)"
	db, err := openMessagesDBWithOptions(filepath.Join(t.TempDir(), "messages.db"), options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(undecryptableSchema); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP,
			last_read_time TIMESTAMP,
			ephemeral_expiration INTEGER NOT NULL DEFAULT 0,
			ephemeral_setting_timestamp INTEGER NOT NULL DEFAULT 0,
			archived BOOLEAN NOT NULL DEFAULT 0,
			archived_updated_at INTEGER NOT NULL DEFAULT 0,
			muted_until INTEGER NOT NULL DEFAULT 0,
			muted_updated_at INTEGER NOT NULL DEFAULT 0,
			marked_unread BOOLEAN NOT NULL DEFAULT 0,
			marked_unread_updated_at INTEGER NOT NULL DEFAULT 0,
            group_announce BOOLEAN,
            group_announce_updated_at TIMESTAMP,
            group_locked BOOLEAN,
            group_locked_updated_at TIMESTAMP,
            group_join_approval_required BOOLEAN,
            group_join_approval_required_updated_at TIMESTAMP,
            group_topic TEXT,
            group_topic_updated_at TIMESTAMP
		);
		CREATE TABLE messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
            read_receipt_sent INTEGER NOT NULL DEFAULT 0,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			deleted_at TIMESTAMP,
			phone_deleted_at TIMESTAMP,
			view_once BOOLEAN NOT NULL DEFAULT 0,
			target_message_id TEXT,
			quoted_message_id TEXT,
			forwarding_score INTEGER,
			mentions TEXT,
			sender_server TEXT,
			direct_path TEXT,
			media_presentation TEXT,
			location TEXT,
			interactive_options TEXT,
			message_edit_timestamp INTEGER NOT NULL DEFAULT 0,
			original_content TEXT,
			media_retry_chat TEXT,
			media_retry_sender TEXT,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
		CREATE INDEX idx_messages_sender_server_null ON messages(sender) WHERE sender_server IS NULL;
		CREATE TABLE calls (
			call_id TEXT,
			chat_jid TEXT,
			from_jid TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			call_type TEXT,
			is_group BOOLEAN,
			result TEXT,
			duration_sec INTEGER,
			ended_at TIMESTAMP,
			reason TEXT,
			source TEXT NOT NULL DEFAULT 'live',
			PRIMARY KEY (call_id, chat_jid)
		);
	`)
	if err != nil {
		t.Fatalf("failed to create tables: %v", err)
	}
	if _, err := db.Exec(lidChatMigrationsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(pendingEditsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(lidPollVoterIndex); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(pollsSchema); err != nil {
		t.Fatalf("failed to create poll tables: %v", err)
	}
	if _, err := db.Exec(runtimeSettingsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(mediaCacheSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(sendLimitsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(operatorLogoutSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(labelsSchema); err != nil {
		t.Fatal(err)
	}
	if err := ensureLabelMetadata(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(groupMembersSchema); err != nil {
		t.Fatalf("failed to create group_members table: %v", err)
	}
	if _, err := db.Exec(messageRemovalsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(pendingPhoneRemovalsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(messageReceiptsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(pendingReceiptsSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(starredMessagesSchema); err != nil {
		t.Fatal(err)
	}
	return &MessageStore{db: db}
}

// seedChats creates chat rows the way a live message does (EnsureChat), for
// fixtures that store messages directly: messages.chat_jid is a foreign key,
// enforced in the test store as in production (#864).
func seedChats(t testing.TB, ms *MessageStore, jids ...string) {
	t.Helper()
	for _, jid := range jids {
		if err := ms.EnsureChat(jid, ""); err != nil {
			t.Fatalf("seed chat %s: %v", jid, err)
		}
	}
}

func TestOpenWhatsmeowContactsDB_MissingPathDoesNotCreateDB(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "whatsapp.db")

	db, err := openWhatsmeowContactsDB(missingPath)
	if err != nil {
		t.Fatalf("openWhatsmeowContactsDB returned error: %v", err)
	}
	if db != nil {
		t.Fatalf("expected missing DB to return nil handle")
	}
	if _, err := os.Stat(missingPath); !os.IsNotExist(err) {
		t.Fatalf("expected missing DB path to stay absent, stat error: %v", err)
	}
}

func TestOpenWhatsmeowContactsDB_ReadOnly(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "whatsapp.db")
	seedDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	if _, err := seedDB.Exec("CREATE TABLE marker (id INTEGER)"); err != nil {
		t.Fatalf("create marker table: %v", err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seed db: %v", err)
	}

	db, err := openWhatsmeowContactsDB(dbPath)
	if err != nil {
		t.Fatalf("openWhatsmeowContactsDB returned error: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec("INSERT INTO marker (id) VALUES (1)"); err == nil {
		t.Fatalf("expected read-only whatsmeow DB handle to reject writes")
	}
}

func TestExtractDirectPathFromURL(t *testing.T) {
	cases := []struct {
		name                   string
		input                  string
		want                   string
		requireSingleSlashPath bool
	}{
		{
			name:                   "preserves WhatsApp CDN auth query",
			input:                  "https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=01_Q5Aa&oe=6854A1B2",
			want:                   "/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=01_Q5Aa&oe=6854A1B2",
			requireSingleSlashPath: true,
		},
		{
			name:  "keeps fallback for URLs without WhatsApp CDN marker",
			input: "https://example.com/v/t62.7118-24/file.enc?ccb=11-4&oh=01_Q5Aa&oe=6854A1B2",
			want:  "https://example.com/v/t62.7118-24/file.enc?ccb=11-4&oh=01_Q5Aa&oe=6854A1B2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractDirectPathFromURL(tc.input)
			if got != tc.want {
				t.Fatalf("extractDirectPathFromURL(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if tc.requireSingleSlashPath && (!strings.HasPrefix(got, "/") || strings.HasPrefix(got, "//")) {
				t.Fatalf("expected exactly one leading slash in %q", got)
			}
		})
	}
}

func TestSendHandlerLogsCallerBeforeDecode(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"

	rec := installRecordingLogger(t)

	// Handlers log through b.Log; route it to the recorder as well.
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), rec)
	handler := b.newRESTMux(8080, token)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/send", strings.NewReader("{"))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "unit-test-fingerprint")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected malformed body to return 400, got %d", resp.Code)
	}

	output := rec.String()
	if !strings.Contains(output, "→ /api/send from=") {
		t.Fatalf("expected caller fingerprint log, got output %q", output)
	}
	if !strings.Contains(output, `user_agent="unit-test-fingerprint"`) {
		t.Fatalf("expected user agent in caller fingerprint log, got output %q", output)
	}
}

func TestStoreChatPreservesEphemeralSettings(t *testing.T) {
	ms := newTestMessageStore(t)

	chatJID := "15551234567@s.whatsapp.net"
	if err := ms.UpdateChatEphemeralSettings(chatJID, 604800, 1710000000); err != nil {
		t.Fatalf("failed to seed ephemeral settings: %v", err)
	}

	if err := ms.StoreChat(chatJID, "Alice", time.Unix(1710000100, 0)); err != nil {
		t.Fatalf("failed to store chat: %v", err)
	}

	settings, err := ms.GetChatEphemeralSettings(chatJID)
	if err != nil {
		t.Fatalf("failed to load ephemeral settings: %v", err)
	}
	if settings.Expiration != 604800 {
		t.Fatalf("expected expiration 604800, got %d", settings.Expiration)
	}
	if settings.SettingTimestamp != 1710000000 {
		t.Fatalf("expected setting timestamp 1710000000, got %d", settings.SettingTimestamp)
	}
}

func TestResolveRecipientJIDResolvesPhoneToCachedLID(t *testing.T) {
	phoneJID := types.JID{User: "15551234567", Server: types.DefaultUserServer}
	lidJID := types.JID{User: "123456789012345", Server: types.HiddenUserServer}
	client := newTestClient(&mockLIDStore{
		lidByPN: map[types.JID]types.JID{phoneJID: lidJID},
	})

	got, err := resolveRecipientJID(client, phoneJID.User)
	if err != nil {
		t.Fatalf("resolveRecipientJID returned error: %v", err)
	}

	if got != lidJID {
		t.Fatalf("expected cached LID %s, got %s", lidJID, got)
	}
}

// TestUpdateChatEphemeralSettings_IgnoresZeroTimestamp pins down the sparse-chunk
// guard: a write with settingTimestamp == 0 carries no information about when
// the user toggled the chat's ephemeral state, so it must not clobber a
// previously-captured non-zero value. WhatsApp's history sync delivers
// Conversation records in many chunks; sparse later chunks omit the ephemeral
// fields and would otherwise reset the row to (0, 0).
func TestUpdateChatEphemeralSettings_IgnoresZeroTimestamp(t *testing.T) {
	ms := newTestMessageStore(t)

	chatJID := "15551234567@s.whatsapp.net"
	if err := ms.UpdateChatEphemeralSettings(chatJID, 604800, 1710000000); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := ms.UpdateChatEphemeralSettings(chatJID, 0, 0); err != nil {
		t.Fatalf("zero-ts write: %v", err)
	}

	settings, err := ms.GetChatEphemeralSettings(chatJID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if settings.Expiration != 604800 || settings.SettingTimestamp != 1710000000 {
		t.Fatalf("expected sparse zero-ts write to be ignored; got (%d, %d)",
			settings.Expiration, settings.SettingTimestamp)
	}
}

// TestUpdateChatEphemeralSettings_IgnoresOlderTimestamp pins down the
// monotonic-update rule: a write whose settingTimestamp is older than the
// stored one is stale (out-of-order delivery) and must not overwrite. This
// lets handleMessage safely write ephemeral-from-ContextInfo on every inbound
// message without worrying about replays / late history-sync chunks.
func TestUpdateChatEphemeralSettings_IgnoresOlderTimestamp(t *testing.T) {
	ms := newTestMessageStore(t)

	chatJID := "15551234567@s.whatsapp.net"
	if err := ms.UpdateChatEphemeralSettings(chatJID, 604800, 1710000000); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// An older event (ts=1700000000) should not overwrite, even though both
	// expiration and ts are non-zero.
	if err := ms.UpdateChatEphemeralSettings(chatJID, 86400, 1700000000); err != nil {
		t.Fatalf("older-ts write: %v", err)
	}

	settings, err := ms.GetChatEphemeralSettings(chatJID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if settings.Expiration != 604800 || settings.SettingTimestamp != 1710000000 {
		t.Fatalf("expected older-ts write to be ignored; got (%d, %d)",
			settings.Expiration, settings.SettingTimestamp)
	}
}

// TestMarkChatRead_AdvancesButNeverRegresses locks the monotonic merge: a
// read marker is set when absent, advances on a newer read, and is never
// moved backwards by an older read (out-of-order receipts / history-sync
// backfill must not un-read a chat).
func TestMarkChatRead_AdvancesButNeverRegresses(t *testing.T) {
	ms := newTestMessageStore(t)
	chatJID := "15551234567@s.whatsapp.net"
	early := time.Unix(1710000000, 0)
	late := time.Unix(1710009999, 0)

	// sets when absent (INSERT path, no prior chat row)
	if err := ms.MarkChatRead(chatJID, early); err != nil {
		t.Fatalf("initial mark: %v", err)
	}
	got1, ok := queryChatLastReadTime(ms, chatJID)
	if !ok || got1 == "" {
		t.Fatalf("expected last_read_time to be set, got %q ok=%v", got1, ok)
	}

	// advances on a newer read
	if err := ms.MarkChatRead(chatJID, late); err != nil {
		t.Fatalf("advance mark: %v", err)
	}
	got2, _ := queryChatLastReadTime(ms, chatJID)
	if got2 == got1 {
		t.Fatalf("expected last_read_time to advance from %q, still %q", got1, got2)
	}

	// does NOT regress on an older read
	if err := ms.MarkChatRead(chatJID, early); err != nil {
		t.Fatalf("regress mark: %v", err)
	}
	got3, _ := queryChatLastReadTime(ms, chatJID)
	if got3 != got2 {
		t.Fatalf("expected no regress from %q, got %q", got2, got3)
	}
}

// TestIsSelfReadReceipt covers the classification used by the Receipt handler:
// a read is "ours" when it's a DM read-self, or a group read whose participant
// is us (IsFromMe) — but never another user reading our outgoing message.
func TestIsSelfReadReceipt(t *testing.T) {
	cases := []struct {
		name   string
		typ    types.ReceiptType
		fromMe bool
		want   bool
	}{
		{"dm read-self", types.ReceiptTypeReadSelf, false, true},
		{"group read by us", types.ReceiptTypeRead, true, true},
		{"other user read our message", types.ReceiptTypeRead, false, false},
		{"delivered", types.ReceiptTypeDelivered, false, false},
		{"sender", types.ReceiptTypeSender, false, false},
	}
	for _, c := range cases {
		r := &events.Receipt{Type: c.typ}
		r.IsFromMe = c.fromMe
		if got := isSelfReadReceipt(r); got != c.want {
			t.Errorf("%s: isSelfReadReceipt=%v, want %v", c.name, got, c.want)
		}
	}
}

// TestExtractChatEphemeralFromMessage covers every concrete sub-message type
// that carries ContextInfo. Each regular message in an ephemeral chat stamps
// ContextInfo.Expiration / EphemeralSettingTimestamp; the bridge backfills
// from this so it doesn't depend on receiving a live EPHEMERAL_SETTING toggle
// or a fresh history sync.
func TestExtractChatEphemeralFromMessage(t *testing.T) {
	ctx := &waE2E.ContextInfo{
		Expiration:                proto.Uint32(604800),
		EphemeralSettingTimestamp: proto.Int64(1710000000),
	}

	cases := []struct {
		name string
		msg  *waE2E.Message
		want ChatEphemeralSettings
	}{
		{
			name: "ExtendedTextMessage",
			msg:  &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{ContextInfo: ctx}},
			want: ChatEphemeralSettings{Expiration: 604800, SettingTimestamp: 1710000000},
		},
		{
			name: "ImageMessage",
			msg:  &waE2E.Message{ImageMessage: &waE2E.ImageMessage{ContextInfo: ctx}},
			want: ChatEphemeralSettings{Expiration: 604800, SettingTimestamp: 1710000000},
		},
		{
			name: "VideoMessage",
			msg:  &waE2E.Message{VideoMessage: &waE2E.VideoMessage{ContextInfo: ctx}},
			want: ChatEphemeralSettings{Expiration: 604800, SettingTimestamp: 1710000000},
		},
		{
			name: "AudioMessage",
			msg:  &waE2E.Message{AudioMessage: &waE2E.AudioMessage{ContextInfo: ctx}},
			want: ChatEphemeralSettings{Expiration: 604800, SettingTimestamp: 1710000000},
		},
		{
			name: "DocumentMessage",
			msg:  &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{ContextInfo: ctx}},
			want: ChatEphemeralSettings{Expiration: 604800, SettingTimestamp: 1710000000},
		},
		{
			name: "StickerMessage",
			msg:  &waE2E.Message{StickerMessage: &waE2E.StickerMessage{ContextInfo: ctx}},
			want: ChatEphemeralSettings{Expiration: 604800, SettingTimestamp: 1710000000},
		},
		{
			name: "Conversation (no ContextInfo at all)",
			msg:  &waE2E.Message{Conversation: proto.String("plain text")},
			want: ChatEphemeralSettings{},
		},
		{
			name: "Nil",
			msg:  nil,
			want: ChatEphemeralSettings{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractChatEphemeralFromMessage(tc.msg)
			if got != tc.want {
				t.Errorf("extractChatEphemeralFromMessage() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestHandleMessage_BackfillsEphemeralFromContextInfo asserts the end-to-end
// backfill: an inbound regular message whose ContextInfo carries a
// non-zero EphemeralSettingTimestamp must update the chat's ephemeral
// settings row, so subsequent outgoing messages from the bridge respect the
// chat's disappearing-message timer.
func TestHandleMessage_BackfillsEphemeralFromContextInfo(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     phonePN,
				Sender:   phonePN,
				IsFromMe: false,
			},
			ID:        "ephemeral-backfill-001",
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String("hi from a disappearing chat"),
				ContextInfo: &waE2E.ContextInfo{
					Expiration:                proto.Uint32(604800),
					EphemeralSettingTimestamp: proto.Int64(1710000000),
				},
			},
		},
	}

	testBridge(t, client, ms, logger).handleMessage(msg)

	settings, err := ms.GetChatEphemeralSettings(phonePN.String())
	if err != nil {
		t.Fatalf("get ephemeral settings: %v", err)
	}
	if settings.Expiration != 604800 || settings.SettingTimestamp != 1710000000 {
		t.Fatalf("expected handleMessage to backfill (604800, 1710000000); got (%d, %d)",
			settings.Expiration, settings.SettingTimestamp)
	}
}

func TestApplyChatEphemeralSettingsConvertsConversation(t *testing.T) {
	msg := &waE2E.Message{
		Conversation: proto.String("hello"),
	}

	applyChatEphemeralSettings(msg, ChatEphemeralSettings{
		Expiration:       604800,
		SettingTimestamp: 1710000000,
	})

	if msg.Conversation != nil {
		t.Fatalf("expected conversation to be converted to extended text")
	}
	if msg.GetExtendedTextMessage() == nil {
		t.Fatalf("expected extended text message to be set")
	}
	if got := msg.GetExtendedTextMessage().GetText(); got != "hello" {
		t.Fatalf("expected text hello, got %q", got)
	}
	if got := msg.GetExtendedTextMessage().GetContextInfo().GetExpiration(); got != 604800 {
		t.Fatalf("expected expiration 604800, got %d", got)
	}
	if got := msg.GetExtendedTextMessage().GetContextInfo().GetEphemeralSettingTimestamp(); got != 1710000000 {
		t.Fatalf("expected setting timestamp 1710000000, got %d", got)
	}
	if got := msg.GetExtendedTextMessage().GetContextInfo().GetDisappearingMode().GetTrigger(); got != waE2E.DisappearingMode_CHAT_SETTING {
		t.Fatalf("expected disappearing mode trigger CHAT_SETTING, got %v", got)
	}
}

func testLogger() waLog.Logger {
	return waLog.Stdout("Test", "WARN", true)
}

// testBridge builds a Bridge with production defaults for the pieces tests do
// not care about; individual tests override fields (DownloadMedia, Policy,
// PollVoteDecrypt, ForwardSelf, the timings below) instead of touching package
// state.
//
// It shuts the bridge down when the test ends. A bridge that queued an
// auto-download keeps a pool goroutine running after the test that started it
// returned, and that goroutine logs — which reads the clock, which races with
// the test that swaps the process zone (media_tz_test.go); leaking it into
// whatever runs next is what issue #351 caught twice. The cleanup is registered
// here, before any the test adds, so it runs *last* (t.Cleanup is LIFO): a test
// that unblocks a fake download in its own cleanup still does so before
// Shutdown waits for the worker.
func testBridge(t *testing.T, client *whatsmeow.Client, ms *MessageStore, logger waLog.Logger) *Bridge {
	t.Helper()
	// Media writes also use storeDir(), independently of the in-memory DB.
	// Share an explicitly supplied temp store, or allocate one for this test.
	testStoreDir(t)
	storeRoot, rootErr := openStoreRoot()
	if rootErr == nil {
		t.Cleanup(func() { _ = storeRoot.Close() })
	}
	switches := testSwitches()
	b := &Bridge{
		StoreRoot:              storeRoot,
		Client:                 client,
		SendAppState:           client.SendAppState,
		FetchAppState:          client.FetchAppState,
		appStateGate:           make(chan struct{}, 1),
		Store:                  ms,
		Log:                    logger,
		ForwardSelf:            switches.ForwardSelf,
		ForwardStatus:          switches.ForwardStatus,
		ForwardChannels:        switches.ForwardChannels,
		ForwardBroadcasts:      switches.ForwardBroadcasts,
		WebhookResolveMentions: switches.ResolveMentions,
		MediaAutoDownload:      switches.MediaAutoDownload,
		MetricsEnabled:         switches.Metrics,
		Webhook:                newWebhookSender("", switches.WebhookEnabled),
		// The production timings; a test that times one of them shortens it on
		// its own Bridge (issues #351, #382).
		StreamReplacedDelay:     defaultStreamReplacedDelay,
		ReconnectInitialBackoff: defaultReconnectInitialBackoff,
		ReconnectMaxBackoff:     defaultReconnectMaxBackoff,
		SessionKeepaliveSettle:  defaultSessionKeepaliveSettle,
		SessionKeepalivePoll:    defaultSessionKeepalivePoll,
		SessionKeepaliveRetry:   defaultSessionKeepaliveRetry,
		SessionPresenceHold:     defaultSessionPresenceHold,
		HistoryVoteRetryDelays:  defaultHistoryVoteRetryDelays(),
		StoreRetryDelays:        defaultStoreRetryDelays(),
		origTimes:               newOriginalTimestamps(),
		mediaRetry:              newMediaRetryHub(),
		storeStats:              newStoreStats(storeRoot),
		metrics:                 newMetricsRegistry(),
	}
	t.Cleanup(func() { b.Shutdown(2 * time.Second) })
	b.ctx, b.cancel = context.WithCancel(context.Background())
	if ms != nil {
		ms.undecryptableTwin = b.pendingMetadataAlt
		ms.undecryptableLog = logger
		ms.undecryptableRetry = b.retryUndecryptableCleanup
	}
	b.Policy = b.runtimeChatPolicy(chatPolicy{})
	b.DownloadMedia = b.downloadMedia
	b.mediaRetryCooldown = newMediaRetryCooldown()
	b.autoDownloads = newMediaJobQueue(b.ctx, autoDownloadWorkers, autoDownloadQueue, b.runAutoDownload)
	b.LabelResyncTimeout = actionDeadline
	b.LabelResync = func(context.Context) error { return nil }
	b.RequestAppStateRecovery = b.requestAppStateRecovery
	b.ResetAppStateVersion = b.resetAppStateVersion
	if client == nil || client.Store == nil || client.Store.AppState == nil {
		b.ResetAppStateVersion = func(context.Context, appstate.WAPatchName) error { return nil }
	}
	b.ChatStateResyncTimeout = actionDeadline
	b.ChatStateResync = func(context.Context, appstate.WAPatchName, bool) error { return nil }
	b.Connect = func() error { return nil }
	b.Connected = func() bool { return b.Client != nil && b.Client.IsConnected() }
	b.Send = b.sendBackend()
	// Every number is on WhatsApp exactly as typed unless a test says otherwise.
	b.IsOnWhatsApp = func(_ context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error) {
		answers := make([]types.IsOnWhatsAppResponse, len(phones))
		for i, phone := range phones {
			jid := types.NewJID(strings.TrimPrefix(phone, "+"), types.DefaultUserServer)
			answers[i] = types.IsOnWhatsAppResponse{Query: phone, JID: jid, PhoneNumber: jid, IsIn: true}
		}
		return answers, nil
	}
	b.Exit = func(reason string, code int) { panic(fmt.Sprintf("unexpected Exit(%d): %s", code, reason)) }
	return b
}

// testSwitches reads the on/off switches the way main() does, for the tests
// that steer one with t.Setenv before building a bridge. TestMain clears them,
// so a test that sets none gets the defaults.
func testSwitches() bridgeSwitches {
	switches, err := parseBridgeSwitches(os.Getenv)
	if err != nil {
		panic(err)
	}
	return switches
}

// buildTextMessage constructs an events.Message with the given source fields.
func buildTextMessage(chat, sender, senderAlt, recipientAlt types.JID, isFromMe bool, text string) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:         chat,
				Sender:       sender,
				SenderAlt:    senderAlt,
				RecipientAlt: recipientAlt,
				IsFromMe:     isFromMe,
				IsGroup:      false,
			},
			ID:        "test-msg-001",
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{
			Conversation: proto.String(text),
		},
	}
}

// queryChat returns the chat JID and name, or empty strings if not found.
func queryChat(ms *MessageStore, jid string) (name string, found bool) {
	err := ms.db.QueryRow("SELECT name FROM chats WHERE jid = ?", jid).Scan(&name)
	return name, err == nil
}

// queryChatLastMessageTime returns the last_message_time for a chat JID.
func queryChatLastMessageTime(ms *MessageStore, jid string) (lastMessageTime string, found bool) {
	err := ms.db.QueryRow("SELECT last_message_time FROM chats WHERE jid = ?", jid).Scan(&lastMessageTime)
	return lastMessageTime, err == nil
}

// queryChatLastReadTime returns the last_read_time for a chat JID as stored
// text (NULL becomes the empty string), plus whether the row exists.
func queryChatLastReadTime(ms *MessageStore, jid string) (lastReadTime string, found bool) {
	var lr sql.NullString
	err := ms.db.QueryRow("SELECT last_read_time FROM chats WHERE jid = ?", jid).Scan(&lr)
	return lr.String, err == nil
}

// queryMessageCount returns the number of messages stored under a chat JID.
func queryMessageCount(ms *MessageStore, chatJID string) int {
	var count int
	_ = ms.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid = ?", chatJID).Scan(&count)
	return count
}

// --- Test fixtures ---

var (
	phoneLID = types.JID{User: "100000000000007", Server: types.HiddenUserServer}
	phonePN  = types.JID{User: "11234567890", Server: types.DefaultUserServer}
)

func TestGetChatName_LocalContactFallbackScopesToActiveAccount(t *testing.T) {
	activeSelf := types.JID{User: "15550000001", Server: types.DefaultUserServer}
	otherSelf := types.JID{User: "15550000002", Server: types.DefaultUserServer}

	client := newTestClientWithSelf(&mockLIDStore{}, activeSelf)
	ms := newTestMessageStore(t)
	logger := testLogger()

	waDB, err := sql.Open("sqlite", testMemoryDSN)
	if err != nil {
		t.Fatalf("open whatsmeow db: %v", err)
	}
	t.Cleanup(func() { _ = waDB.Close() })
	ms.waDB = waDB

	if _, err := waDB.Exec(`
		CREATE TABLE whatsmeow_contacts (
			our_jid TEXT,
			their_jid TEXT,
			first_name TEXT,
			full_name TEXT,
			push_name TEXT,
			business_name TEXT,
			PRIMARY KEY (our_jid, their_jid)
		);
		INSERT INTO whatsmeow_contacts (our_jid, their_jid, first_name, full_name, push_name, business_name)
			VALUES (?, ?, 'Wrong', 'Wrong Account', '', ''), (?, ?, 'Active First', '', 'Active Push', 'Active Business');
	`, otherSelf.String(), phonePN.String(), activeSelf.String(), phonePN.String()); err != nil {
		t.Fatalf("seed whatsmeow contacts: %v", err)
	}

	got := GetChatName(client, ms, phonePN, phonePN.String(), nil, "Sender Fallback", true, logger)
	if got != "Active Push" {
		t.Fatalf("GetChatName() = %q, want active account contact name", got)
	}
}

func TestGetChatName_LocalContactFallbackMissingTableFallsBack(t *testing.T) {
	client := newTestClientWithSelf(&mockLIDStore{}, selfPhone)
	ms := newTestMessageStore(t)
	logger := testLogger()

	waDB, err := sql.Open("sqlite", testMemoryDSN)
	if err != nil {
		t.Fatalf("open whatsmeow db: %v", err)
	}
	t.Cleanup(func() { _ = waDB.Close() })
	ms.waDB = waDB

	got := GetChatName(client, ms, phonePN, phonePN.String(), nil, "Sender Fallback", true, logger)
	if got != "Sender Fallback" {
		t.Fatalf("GetChatName() = %q, want sender fallback", got)
	}
}

// --- Integration tests: handleMessage stores under correct JID ---

func TestHandleMessage_IncomingLIDMessage_StoredUnderPhoneJID(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildTextMessage(
		phoneLID,       // chat: arrives as LID
		phoneLID,       // sender: LID
		phonePN,        // senderAlt: phone JID (provided by whatsmeow)
		types.EmptyJID, // recipientAlt: not set for incoming
		false,          // isFromMe: incoming
		"Hola, qué tal?",
	)

	testBridge(t, client, ms, logger).handleMessage(msg)

	// Message MUST be stored under the phone-based JID.
	if count := queryMessageCount(ms, phonePN.String()); count != 1 {
		t.Errorf("expected 1 message under phone JID %s, got %d", phonePN, count)
	}

	// No chat entry should exist for the LID JID.
	if _, found := queryChat(ms, phoneLID.String()); found {
		t.Error("LID chat entry should not exist in database")
	}

	// No message should be stored under the LID JID.
	if count := queryMessageCount(ms, phoneLID.String()); count != 0 {
		t.Errorf("expected 0 messages under LID JID %s, got %d", phoneLID, count)
	}
}

func TestHandleMessage_OutgoingLIDMessage_StoredUnderPhoneJID(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildTextMessage(
		phoneLID,       // chat: LID
		phoneLID,       // sender: self (LID)
		types.EmptyJID, // senderAlt: not set for outgoing
		phonePN,        // recipientAlt: phone JID
		true,           // isFromMe: outgoing
		"Todo bien!",
	)

	testBridge(t, client, ms, logger).handleMessage(msg)

	if count := queryMessageCount(ms, phonePN.String()); count != 1 {
		t.Errorf("expected 1 message under phone JID %s, got %d", phonePN, count)
	}

	if count := queryMessageCount(ms, phoneLID.String()); count != 0 {
		t.Errorf("expected 0 messages under LID JID %s, got %d", phoneLID, count)
	}
}

func TestHandleMessage_LIDWithStoreFallback_StoredUnderPhoneJID(t *testing.T) {
	lidStore := &mockLIDStore{
		pnByLID: map[types.JID]types.JID{phoneLID: phonePN},
	}
	client := newTestClient(lidStore)
	ms := newTestMessageStore(t)
	logger := testLogger()

	// No SenderAlt/RecipientAlt -- must resolve via LID store.
	msg := buildTextMessage(
		phoneLID,       // chat: LID
		phoneLID,       // sender: LID
		types.EmptyJID, // senderAlt: empty (simulates missing alt)
		types.EmptyJID, // recipientAlt: empty
		false,          // isFromMe: incoming
		"Message without alt JIDs",
	)

	testBridge(t, client, ms, logger).handleMessage(msg)

	if count := queryMessageCount(ms, phonePN.String()); count != 1 {
		t.Errorf("expected 1 message under phone JID %s, got %d", phonePN, count)
	}

	if count := queryMessageCount(ms, phoneLID.String()); count != 0 {
		t.Errorf("expected 0 messages under LID JID %s, got %d", phoneLID, count)
	}
}

func TestHandleMessage_PhoneJID_Unaffected(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildTextMessage(
		phonePN,        // chat: already phone-based
		phonePN,        // sender: phone-based
		types.EmptyJID, // senderAlt: empty
		types.EmptyJID, // recipientAlt: empty
		false,          // isFromMe: incoming
		"Normal message",
	)

	testBridge(t, client, ms, logger).handleMessage(msg)

	if count := queryMessageCount(ms, phonePN.String()); count != 1 {
		t.Errorf("expected 1 message under phone JID %s, got %d", phonePN, count)
	}
}

// --- Sender column resolution ---
//
// These tests guard against the regression where the bridge stored the
// LID user-part (or, for outgoing messages, the recipient's phone) in the
// sender column even after the chat-JID was resolved to a phone JID.

var (
	selfLID   = types.JID{User: "999888777666555", Server: types.HiddenUserServer}
	selfPhone = types.JID{User: "10000000000", Server: types.DefaultUserServer}
)

// TestHandleMessage_OutgoingFromSelf_SenderIsOwnPhone asserts that an
// outgoing message from a LID-typed self does not get the recipient's
// phone written into the sender column. Before the fix, resolveLIDChat
// reused recipientAlt for the sender, mis-attributing self messages.
func TestHandleMessage_OutgoingFromSelf_SenderIsOwnPhone(t *testing.T) {
	client := newTestClientWithSelf(&mockLIDStore{}, selfPhone)
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildTextMessage(
		phoneLID,       // chat: peer LID
		selfLID,        // sender: own LID
		types.EmptyJID, // senderAlt: empty for outgoing
		phonePN,        // recipientAlt: peer phone (NOT self phone)
		true,           // outgoing
		"hi",
	)

	testBridge(t, client, ms, logger).handleMessage(msg)

	got := querySender(ms, phonePN.String())
	if got != selfPhone.User {
		t.Errorf("outgoing sender = %q, want own phone user %q (recipient phone is %q, must not appear)",
			got, selfPhone.User, phonePN.User)
	}
}

// TestHandleMessage_IncomingLID_SenderResolvedFromAlt asserts that an
// incoming LID-only sender with a non-empty SenderAlt is rewritten to the
// peer's phone user-part, not stored as the raw LID number.
func TestHandleMessage_IncomingLID_SenderResolvedFromAlt(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildTextMessage(
		phoneLID,       // chat: LID
		phoneLID,       // sender: peer LID
		phonePN,        // senderAlt: peer phone
		types.EmptyJID, // recipientAlt: unused for incoming
		false,          // incoming
		"hola",
	)

	testBridge(t, client, ms, logger).handleMessage(msg)

	got := querySender(ms, phonePN.String())
	if got != phonePN.User {
		t.Errorf("incoming sender = %q, want peer phone user %q", got, phonePN.User)
	}
}

// TestHandleMessage_IncomingLID_SenderResolvedFromStore covers the
// history-sync-style case: SenderAlt is empty but the LID store has a
// PN mapping for the peer LID, so the sender column should still end up
// as the phone user-part.
func TestHandleMessage_IncomingLID_SenderResolvedFromStore(t *testing.T) {
	client := newTestClient(&mockLIDStore{
		pnByLID: map[types.JID]types.JID{phoneLID: phonePN},
	})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildTextMessage(
		phoneLID,       // chat: LID
		phoneLID,       // sender: peer LID
		types.EmptyJID, // senderAlt: empty (post-fix, fallback to LID store)
		types.EmptyJID, // recipientAlt: empty
		false,          // incoming
		"hello",
	)

	testBridge(t, client, ms, logger).handleMessage(msg)

	got := querySender(ms, phonePN.String())
	if got != phonePN.User {
		t.Errorf("incoming sender = %q, want peer phone user %q (LID store fallback)",
			got, phonePN.User)
	}
}

// TestHandleMessage_LIDWithoutMapping_SenderFallsBackToLID asserts the
// graceful-degradation path: with no SenderAlt and no LID store mapping,
// the bridge stores the raw LID user-part rather than failing or writing
// an unrelated value.
func TestHandleMessage_LIDWithoutMapping_SenderFallsBackToLID(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildTextMessage(
		phoneLID,       // chat: LID
		phoneLID,       // sender: peer LID
		types.EmptyJID, // senderAlt: empty
		types.EmptyJID, // recipientAlt: empty
		false,          // incoming
		"orphan",
	)

	testBridge(t, client, ms, logger).handleMessage(msg)

	// Chat JID has no mapping either, so the message ends up under the LID chat.
	got := querySender(ms, phoneLID.String())
	if got != phoneLID.User {
		t.Errorf("orphan-LID sender = %q, want raw LID user %q (graceful fallback)",
			got, phoneLID.User)
	}
}

// --- LID sender backfill migration ---

func TestMigrateLegacyLIDSendersToPhones_RewritesAndIsIdempotent(t *testing.T) {
	ms := newTestMessageStore(t)
	logger := testLogger()

	tmpDir := t.TempDir()
	whatsappDBPath := filepath.Join(tmpDir, "whatsapp.db")

	waDB, err := sql.Open("sqlite", whatsappDBPath)
	if err != nil {
		t.Fatalf("failed to create whatsapp db: %v", err)
	}
	defer func() { _ = waDB.Close() }()

	if _, err := waDB.Exec(`
		CREATE TABLE whatsmeow_lid_map (
			lid TEXT PRIMARY KEY,
			pn TEXT NOT NULL
		);
		INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('111', '222');
		INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('333', '444');
	`); err != nil {
		t.Fatalf("failed to prepare lid map db: %v", err)
	}

	chatPhone := "222@s.whatsapp.net"
	groupChat := "group@g.us"

	if _, err := ms.db.Exec(`
		INSERT INTO chats (jid, name, last_message_time) VALUES
			(?, 'Peer', '2026-03-01T10:00:00Z'),
			(?, 'Group', '2026-03-01T11:00:00Z');

		INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length) VALUES
			('m1', ?, '111', 'incoming dm pre-fix',  '2026-03-01T10:00:00Z', 0, '', '', '', NULL, NULL, NULL, 0),
			('m2', ?, '222', 'incoming dm post-fix', '2026-03-01T10:01:00Z', 0, '', '', '', NULL, NULL, NULL, 0),
			('g1', ?, '333', 'group msg pre-fix',    '2026-03-01T11:00:00Z', 0, '', '', '', NULL, NULL, NULL, 0),
			('g2', ?, '999', 'group msg unmapped',   '2026-03-01T11:01:00Z', 0, '', '', '', NULL, NULL, NULL, 0);
	`, chatPhone, groupChat, chatPhone, chatPhone, groupChat, groupChat); err != nil {
		t.Fatalf("failed to seed message store: %v", err)
	}

	if err := ms.MigrateLegacyLIDSendersToPhones(whatsappDBPath, logger); err != nil {
		t.Fatalf("migration failed: %v", err)
	}

	type row struct {
		id, sender string
	}
	var got []row
	rows, err := ms.db.Query("SELECT id, sender FROM messages ORDER BY id")
	if err != nil {
		t.Fatalf("failed to read messages: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.sender); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, r)
	}

	want := map[string]string{
		"m1": "222", // rewritten via lid map
		"m2": "222", // already phone, untouched
		"g1": "444", // rewritten via lid map
		"g2": "999", // unmapped LID stays as-is (graceful fallback)
	}
	for _, r := range got {
		if w, ok := want[r.id]; !ok || r.sender != w {
			t.Errorf("message %s: sender = %q, want %q", r.id, r.sender, w)
		}
	}

	if err := ms.MigrateLegacyLIDSendersToPhones(whatsappDBPath, logger); err != nil {
		t.Fatalf("second run should be no-op, got error: %v", err)
	}
}

func TestMigrateLegacyLIDSendersToPhones_MissingWhatsAppDBIsNoOp(t *testing.T) {
	ms := newTestMessageStore(t)
	logger := testLogger()

	missingPath := filepath.Join(t.TempDir(), "missing-whatsapp.db")
	if err := ms.MigrateLegacyLIDSendersToPhones(missingPath, logger); err != nil {
		t.Fatalf("expected missing whatsapp db to be a no-op, got error: %v", err)
	}
}

// TestHandleMessage_GroupParticipantLID_ResolvedViaStore covers the
// highest-volume path that triggers the LID-sender bug: a group message
// where the participant JID is LID-only and the per-message SenderAlt is
// empty. Resolution must come from the LID store.
func TestHandleMessage_GroupParticipantLID_ResolvedViaStore(t *testing.T) {
	groupJID := types.JID{User: "5511999990004-1400000000", Server: types.GroupServer}
	participantLID := types.JID{User: "100000000000008", Server: types.HiddenUserServer}
	participantPhone := types.JID{User: "31612345678", Server: types.DefaultUserServer}

	client := newTestClient(&mockLIDStore{
		pnByLID: map[types.JID]types.JID{participantLID: participantPhone},
	})
	ms := newTestMessageStore(t)
	logger := testLogger()

	// Pre-seed the group chat row so GetChatName short-circuits on the
	// existing-name path and doesn't try to issue a GetGroupInfo IQ
	// against the fake client.
	if err := ms.StoreChat(groupJID.String(), "Test Group", time.Now()); err != nil {
		t.Fatalf("seed group chat: %v", err)
	}

	msg := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     groupJID,
				Sender:   participantLID,
				IsFromMe: false,
				IsGroup:  true,
			},
			ID:        "test-group-001",
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{
			Conversation: proto.String("group hello"),
		},
	}

	testBridge(t, client, ms, logger).handleMessage(msg)

	got := querySender(ms, groupJID.String())
	if got != participantPhone.User {
		t.Errorf("group participant sender = %q, want phone user %q", got, participantPhone.User)
	}
}

// TestHandleHistorySync_LIDParticipant_ResolvedViaStore exercises the
// history-sync code path. Because history-sync rows do not carry SenderAlt,
// resolution must succeed via the LID store fallback that
// resolveUserJID consults. The stored sender column must be the phone
// user-part, not the raw LID number copied verbatim from Key.Participant.
func TestHandleHistorySync_LIDParticipant_ResolvedViaStore(t *testing.T) {
	chatJID := phonePN.String() // history-sync conversation already keyed by phone
	participantLID := types.JID{User: "445566778899", Server: types.HiddenUserServer}
	participantPhone := types.JID{User: "11234567890", Server: types.DefaultUserServer}

	client := newTestClientWithSelf(&mockLIDStore{
		pnByLID: map[types.JID]types.JID{participantLID: participantPhone},
	}, selfPhone)
	ms := newTestMessageStore(t)
	logger := testLogger()

	historySync := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_RECENT.Enum(),
			Conversations: []*waHistorySync.Conversation{
				{
					ID: proto.String(chatJID),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waCommon.MessageKey{
									ID:          proto.String("hist-msg-001"),
									FromMe:      proto.Bool(false),
									Participant: proto.String(participantLID.String()),
								},
								MessageTimestamp: proto.Uint64(uint64(time.Now().Unix())), //nolint:gosec // test fixture
								Message: &waE2E.Message{
									Conversation: proto.String("history payload"),
								},
							},
						},
					},
				},
			},
		},
	}

	testBridge(t, client, ms, logger).handleHistorySync(historySync)

	got := querySender(ms, chatJID)
	if got != participantPhone.User {
		t.Errorf("history-sync sender = %q, want resolved phone user %q (raw LID was %q)",
			got, participantPhone.User, participantLID.User)
	}
}

func TestHandleHistorySync_TopLevelParticipant_IsStoredAsSender(t *testing.T) {
	// Modern history syncs put the group sender in WebMessageInfo.participant
	// and leave Key.participant empty. Before the fix the fallback attributed
	// every such message to the group JID itself (see #12 / upstream #171).
	groupJID := types.JID{User: "120363000000000001", Server: types.GroupServer}
	participant := types.JID{User: "5511888888888", Server: types.DefaultUserServer}

	client := newTestClientWithSelf(&mockLIDStore{}, selfPhone)
	ms := newTestMessageStore(t)
	logger := testLogger()

	historySync := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_RECENT.Enum(),
			Conversations: []*waHistorySync.Conversation{
				{
					ID: proto.String(groupJID.String()),
					// A name keeps GetChatName off the network (no GetGroupInfo call).
					Name: proto.String("Test Group"),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waCommon.MessageKey{
									ID:        proto.String("hist-group-001"),
									FromMe:    proto.Bool(false),
									RemoteJID: proto.String(groupJID.String()),
								},
								Participant:      proto.String(participant.String()),
								MessageTimestamp: proto.Uint64(uint64(time.Now().Unix())), //nolint:gosec // test fixture
								Message: &waE2E.Message{
									Conversation: proto.String("who said this?"),
								},
							},
						},
					},
				},
			},
		},
	}

	testBridge(t, client, ms, logger).handleHistorySync(historySync)

	got := querySender(ms, groupJID.String())
	if got != participant.User {
		t.Errorf("history-sync group sender = %q, want participant %q (group JID user is %q)",
			got, participant.User, groupJID.User)
	}
}

func TestMigrateLegacyLIDChatsToPhoneJIDs_MigratesAndIsIdempotent(t *testing.T) {
	ms := newTestMessageStore(t)
	logger := testLogger()

	tmpDir := t.TempDir()
	whatsappDBPath := filepath.Join(tmpDir, "whatsapp.db")

	waDB, err := sql.Open("sqlite", whatsappDBPath)
	if err != nil {
		t.Fatalf("failed to create whatsapp db: %v", err)
	}
	defer func() { _ = waDB.Close() }()

	if _, err := waDB.Exec(`
		CREATE TABLE whatsmeow_lid_map (
			lid TEXT PRIMARY KEY,
			pn TEXT NOT NULL
		);
		INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('111', '222');
	`); err != nil {
		t.Fatalf("failed to prepare lid map db: %v", err)
	}

	lidJID := "111@lid"
	phoneJID := "222@s.whatsapp.net"

	// One statement per Exec: the pure-Go driver binds placeholders per
	// statement, not across a multi-statement script.
	_, err = ms.db.Exec(`
		INSERT INTO chats (jid, name, last_message_time, last_read_time) VALUES
			(?, 'Legacy LID Name', '2026-03-01T10:00:00Z', '2026-03-01T09:30:00Z'),
			(?, '', '2026-03-01T09:00:00Z', '2026-03-01T08:00:00Z')`, lidJID, phoneJID)
	if err != nil {
		t.Fatalf("failed to seed chats: %v", err)
	}
	_, err = ms.db.Exec(`
		INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length) VALUES
			('dup', ?, 'alice', 'lid duplicate', '2026-03-01T10:00:00Z', 0, '', '', '', NULL, NULL, NULL, 0),
			('only-lid', ?, 'alice', 'lid only', '2026-03-01T10:01:00Z', 0, '', '', '', NULL, NULL, NULL, 0),
			('dup', ?, 'alice', 'phone duplicate', '2026-03-01T10:00:00Z', 0, '', '', '', NULL, NULL, NULL, 0),
			('only-phone', ?, 'alice', 'phone only', '2026-03-01T10:02:00Z', 0, '', '', '', NULL, NULL, NULL, 0)`,
		lidJID, lidJID, phoneJID, phoneJID)
	if err != nil {
		t.Fatalf("failed to seed message store: %v", err)
	}

	if _, err := ms.db.Exec("UPDATE messages SET original_content='oldword' WHERE id='only-lid'"); err != nil {
		t.Fatal(err)
	}
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(whatsappDBPath, logger); err != nil {
		t.Fatalf("migration failed: %v", err)
	}
	var originalContent string
	if err := ms.db.QueryRow("SELECT original_content FROM messages WHERE id='only-lid'").Scan(&originalContent); err != nil || originalContent != "oldword" {
		t.Fatalf("migration lost original text: %q (%v)", originalContent, err)
	}

	if lidCount := queryMessageCount(ms, lidJID); lidCount != 0 {
		t.Fatalf("expected 0 messages under migrated LID chat, got %d", lidCount)
	}
	if phoneCount := queryMessageCount(ms, phoneJID); phoneCount != 3 {
		t.Fatalf("expected 3 messages under phone chat after dedupe, got %d", phoneCount)
	}

	if _, found := queryChat(ms, lidJID); found {
		t.Fatalf("expected migrated LID chat row to be removed")
	}

	phoneName, found := queryChat(ms, phoneJID)
	if !found {
		t.Fatalf("expected phone chat row to exist after migration")
	}
	if phoneName != "Legacy LID Name" {
		t.Fatalf("expected phone chat name to be hydrated from LID chat, got %q", phoneName)
	}

	phoneTime, timeFound := queryChatLastMessageTime(ms, phoneJID)
	if !timeFound {
		t.Fatalf("expected phone chat to have last_message_time after migration")
	}
	if phoneTime != "2026-03-01T10:00:00Z" {
		t.Fatalf("expected phone chat last_message_time to be the latest (from LID chat), got %q", phoneTime)
	}

	phoneRead, readFound := queryChatLastReadTime(ms, phoneJID)
	if !readFound || phoneRead == "" {
		t.Fatalf("expected phone chat last_read_time to be preserved, got %q found=%v", phoneRead, readFound)
	}
	if phoneRead != "2026-03-01T09:30:00Z" {
		t.Fatalf("expected last_read_time merged to later LID marker, got %q", phoneRead)
	}

	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(whatsappDBPath, logger); err != nil {
		t.Fatalf("second migration run should be a no-op, got error: %v", err)
	}
	if phoneCount := queryMessageCount(ms, phoneJID); phoneCount != 3 {
		t.Fatalf("expected idempotent result with 3 phone messages, got %d", phoneCount)
	}
}

func TestMigrateLegacyLIDChatsToPhoneJIDs_MissingWhatsAppDBIsNoOp(t *testing.T) {
	ms := newTestMessageStore(t)
	logger := testLogger()

	missingPath := filepath.Join(t.TempDir(), "missing-whatsapp.db")
	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(missingPath, logger); err != nil {
		t.Fatalf("expected missing whatsapp db to be treated as no-op, got error: %v", err)
	}
}

func TestExtractTextContent_SurfacesMediaCaptions(t *testing.T) {
	cases := []struct {
		name string
		msg  *waE2E.Message
		want string
	}{
		{
			name: "Conversation",
			msg:  &waE2E.Message{Conversation: proto.String("hola")},
			want: "hola",
		},
		{
			name: "ExtendedTextMessage",
			msg: &waE2E.Message{
				ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("quoted reply")},
			},
			want: "quoted reply",
		},
		{
			name: "ImageMessage with caption",
			msg: &waE2E.Message{
				ImageMessage: &waE2E.ImageMessage{Caption: proto.String("sunset on the beach")},
			},
			want: "sunset on the beach",
		},
		{
			name: "VideoMessage with caption",
			msg: &waE2E.Message{
				VideoMessage: &waE2E.VideoMessage{Caption: proto.String("the kids playing")},
			},
			want: "the kids playing",
		},
		{
			name: "DocumentMessage with caption",
			msg: &waE2E.Message{
				DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("invoice attached")},
			},
			want: "invoice attached",
		},
		{
			name: "TemplateMessage with hydrated content text",
			msg: &waE2E.Message{
				TemplateMessage: &waE2E.TemplateMessage{
					HydratedTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{
						HydratedContentText: proto.String("template body"),
					},
				},
			},
			want: "template body",
		},
		{
			name: "ButtonsMessage with content text",
			msg: &waE2E.Message{
				ButtonsMessage: &waE2E.ButtonsMessage{ContentText: proto.String("buttons body")},
			},
			want: "buttons body",
		},
		{
			name: "ButtonsMessage with header text",
			msg: &waE2E.Message{
				ButtonsMessage: &waE2E.ButtonsMessage{
					Header: &waE2E.ButtonsMessage_Text{Text: "buttons fallback"},
				},
			},
			want: "buttons fallback",
		},
		{
			name: "InteractiveMessage with body text",
			msg: &waE2E.Message{
				InteractiveMessage: &waE2E.InteractiveMessage{
					Body: &waE2E.InteractiveMessage_Body{Text: proto.String("interactive body")},
				},
			},
			want: "interactive body",
		},
		{
			name: "ListMessage with description",
			msg: &waE2E.Message{
				ListMessage: &waE2E.ListMessage{Description: proto.String("choose an option")},
			},
			want: "choose an option",
		},
		{
			name: "ButtonsResponseMessage with selected display text",
			msg: &waE2E.Message{
				ButtonsResponseMessage: &waE2E.ButtonsResponseMessage{
					Response: &waE2E.ButtonsResponseMessage_SelectedDisplayText{
						SelectedDisplayText: "selected display",
					},
				},
			},
			want: "selected display",
		},
		{
			name: "TemplateButtonReplyMessage with selected display text",
			msg: &waE2E.Message{
				TemplateButtonReplyMessage: &waE2E.TemplateButtonReplyMessage{
					SelectedDisplayText: proto.String("template selection"),
				},
			},
			want: "template selection",
		},
		{
			name: "ImageMessage without caption returns empty",
			msg:  &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}},
			want: "",
		},
		{
			name: "ContactMessage with phone number in vCard",
			msg: &waE2E.Message{
				ContactMessage: &waE2E.ContactMessage{
					DisplayName: proto.String("John Doe"),
					Vcard: proto.String("BEGIN:VCARD\nVERSION:3.0\nN:;John Doe;;;\nFN:John Doe\n" +
						"TEL;type=CELL;waid=6281234567890:+62 812-3456-7890\nEND:VCARD"),
				},
			},
			want: "📇 John Doe (+62 812-3456-7890)",
		},
		{
			name: "ContactMessage with iPhone-style grouped TEL property",
			msg: &waE2E.Message{
				ContactMessage: &waE2E.ContactMessage{
					DisplayName: proto.String("Bob Taxi"),
					Vcard: proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Bob Taxi\n" +
						"item1.TEL;waid=6281300000001:+62 813-0000-0001\nitem1.X-ABLabel:Mobil\nEND:VCARD"),
				},
			},
			want: "📇 Bob Taxi (+62 813-0000-0001)",
		},
		{
			name: "ContactMessage with multiple TEL lines keeps every number",
			msg: &waE2E.Message{
				ContactMessage: &waE2E.ContactMessage{
					DisplayName: proto.String("John Doe"),
					Vcard: proto.String("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:John Doe\r\n" +
						"TEL;type=CELL:+62 812-3456-7890\r\nTEL;type=WORK:+47 22 33 44 55\r\nEND:VCARD"),
				},
			},
			want: "📇 John Doe (+62 812-3456-7890, +47 22 33 44 55)",
		},
		{
			name: "ContactMessage without a TEL line falls back to name only",
			msg: &waE2E.Message{
				ContactMessage: &waE2E.ContactMessage{
					DisplayName: proto.String("Jane Doe"),
					Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Jane Doe\nEND:VCARD"),
				},
			},
			want: "📇 Jane Doe",
		},
		{
			name: "ContactMessage with neither name nor TEL returns empty (no placeholder row)",
			msg: &waE2E.Message{
				ContactMessage: &waE2E.ContactMessage{
					Vcard: proto.String("BEGIN:VCARD\nVERSION:3.0\nEND:VCARD"),
				},
			},
			want: "",
		},
		{
			name: "ContactsArrayMessage with multiple shared contacts",
			msg: &waE2E.Message{
				ContactsArrayMessage: &waE2E.ContactsArrayMessage{
					DisplayName: proto.String("2 contacts"),
					Contacts: []*waE2E.ContactMessage{
						{
							DisplayName: proto.String("John Doe"),
							Vcard:       proto.String("BEGIN:VCARD\nTEL;waid=1:+1 111\nEND:VCARD"),
						},
						{
							DisplayName: proto.String("Jane Doe"),
							Vcard:       proto.String("BEGIN:VCARD\nFN:Jane Doe\nEND:VCARD"),
						},
					},
				},
			},
			want: "📇 2 contacts shared: John Doe (+1 111); Jane Doe",
		},
		{
			name: "ContactsArrayMessage with no contacts returns empty (no placeholder row)",
			msg: &waE2E.Message{
				ContactsArrayMessage: &waE2E.ContactsArrayMessage{
					DisplayName: proto.String("0 contacts"),
				},
			},
			want: "",
		},
		{
			name: "LocationMessage with name and address",
			msg: &waE2E.Message{
				LocationMessage: &waE2E.LocationMessage{
					DegreesLatitude:  proto.Float64(-23.55052),
					DegreesLongitude: proto.Float64(-46.633308),
					Name:             proto.String("Praça da Sé"),
					Address:          proto.String("Praça da Sé, Example City"),
				},
			},
			want: "📍 Praça da Sé — Praça da Sé, Example City (-23.550520, -46.633308)",
		},
		{
			name: "LocationMessage with coordinates only",
			msg: &waE2E.Message{
				LocationMessage: &waE2E.LocationMessage{
					DegreesLatitude:  proto.Float64(48.8584),
					DegreesLongitude: proto.Float64(2.2945),
				},
			},
			want: "📍 (48.858400, 2.294500)",
		},
		{
			name: "LocationMessage at 0,0 is a real point, not an empty message",
			msg: &waE2E.Message{
				LocationMessage: &waE2E.LocationMessage{
					DegreesLatitude:  proto.Float64(0),
					DegreesLongitude: proto.Float64(0),
				},
			},
			want: "📍 (0.000000, 0.000000)",
		},
		{
			name: "LocationMessage with name only keeps the coordinates",
			msg: &waE2E.Message{
				LocationMessage: &waE2E.LocationMessage{
					DegreesLatitude:  proto.Float64(1.5),
					DegreesLongitude: proto.Float64(-2.25),
					Name:             proto.String("Casa"),
				},
			},
			want: "📍 Casa (1.500000, -2.250000)",
		},
		{
			name: "LocationMessage with url and comment",
			msg: &waE2E.Message{
				LocationMessage: &waE2E.LocationMessage{
					DegreesLatitude:  proto.Float64(-23.5614),
					DegreesLongitude: proto.Float64(-46.6559),
					Name:             proto.String("MASP"),
					Address:          proto.String("Av. Paulista, 1578"),
					URL:              proto.String("https://maps.example/masp"),
					Comment:          proto.String("entrada pela Paulista"),
				},
			},
			want: "📍 MASP — Av. Paulista, 1578 (-23.561400, -46.655900) — https://maps.example/masp — entrada pela Paulista",
		},
		{
			name: "LocationMessage with one coordinate missing drops the pair, keeps the label",
			msg: &waE2E.Message{
				LocationMessage: &waE2E.LocationMessage{
					DegreesLatitude: proto.Float64(12.345),
					Name:            proto.String("Bar do Zé"),
				},
			},
			want: "📍 Bar do Zé",
		},
		{
			name: "LocationMessage with out-of-range or NaN coordinates is not printed",
			msg: &waE2E.Message{
				LocationMessage: &waE2E.LocationMessage{
					DegreesLatitude:  proto.Float64(math.NaN()),
					DegreesLongitude: proto.Float64(200),
					Name:             proto.String("Lugar"),
				},
			},
			want: "📍 Lugar",
		},
		{
			name: "LocationMessage with a half-filled pair and nothing else returns empty",
			msg:  &waE2E.Message{LocationMessage: &waE2E.LocationMessage{DegreesLongitude: proto.Float64(1)}},
			want: "",
		},
		{
			name: "LocationMessage with nothing in it returns empty (no placeholder row)",
			msg:  &waE2E.Message{LocationMessage: &waE2E.LocationMessage{}},
			want: "",
		},
		{
			name: "LiveLocationMessage with caption",
			msg: &waE2E.Message{
				LiveLocationMessage: &waE2E.LiveLocationMessage{
					DegreesLatitude:  proto.Float64(-22.9068),
					DegreesLongitude: proto.Float64(-43.1729),
					Caption:          proto.String("chegando em 10 min"),
				},
			},
			want: "📍 Live location (-22.906800, -43.172900) — chegando em 10 min",
		},
		{
			name: "LiveLocationMessage without caption",
			msg: &waE2E.Message{
				LiveLocationMessage: &waE2E.LiveLocationMessage{
					DegreesLatitude:  proto.Float64(10),
					DegreesLongitude: proto.Float64(20),
				},
			},
			want: "📍 Live location (10.000000, 20.000000)",
		},
		{
			name: "LiveLocationMessage with nothing in it returns empty",
			msg:  &waE2E.Message{LiveLocationMessage: &waE2E.LiveLocationMessage{}},
			want: "",
		},
		{
			name: "Nil message returns empty",
			msg:  nil,
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractTextContent(tc.msg)
			if got != tc.want {
				t.Errorf("extractTextContent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractMediaInfo_Sticker(t *testing.T) {
	ts := time.Unix(1710000000, 0).UTC()
	msgID := "TEST_STICKER_ID"

	url := "https://mmg.whatsapp.net/v/t62.7161-24/sticker.enc"
	mediaKey := []byte{0x01, 0x02, 0x03}
	sha := []byte{0xaa, 0xbb}
	encSha := []byte{0xcc, 0xdd}
	var length uint64 = 660

	msg := &waE2E.Message{
		StickerMessage: &waE2E.StickerMessage{
			URL:           proto.String(url),
			MediaKey:      mediaKey,
			FileSHA256:    sha,
			FileEncSHA256: encSha,
			FileLength:    proto.Uint64(length),
		},
	}

	gotType, gotFile, gotURL, gotKey, gotSHA, gotEncSHA, gotLen := extractMediaInfo(msg, ts, msgID)

	if gotType != "sticker" {
		t.Errorf("mediaType = %q, want %q", gotType, "sticker")
	}
	wantFile := "sticker_" + ts.Format("20060102_150405") + "_" + msgID + ".webp"
	if gotFile != wantFile {
		t.Errorf("filename = %q, want %q", gotFile, wantFile)
	}
	if gotURL != url {
		t.Errorf("url = %q, want %q", gotURL, url)
	}
	if string(gotKey) != string(mediaKey) {
		t.Errorf("mediaKey = %x, want %x", gotKey, mediaKey)
	}
	if string(gotSHA) != string(sha) {
		t.Errorf("fileSHA256 = %x, want %x", gotSHA, sha)
	}
	if string(gotEncSHA) != string(encSha) {
		t.Errorf("fileEncSHA256 = %x, want %x", gotEncSHA, encSha)
	}
	if gotLen != length {
		t.Errorf("fileLength = %d, want %d", gotLen, length)
	}
}

func TestExtractMediaInfo_NoMediaReturnsEmpty(t *testing.T) {
	msg := &waE2E.Message{Conversation: proto.String("plain text, not media")}
	gotType, gotFile, gotURL, gotKey, _, _, gotLen := extractMediaInfo(msg, time.Unix(1710000000, 0), "X")
	if gotType != "" || gotFile != "" || gotURL != "" || gotKey != nil || gotLen != 0 {
		t.Errorf("non-media should return empty: type=%q file=%q url=%q keyLen=%d len=%d",
			gotType, gotFile, gotURL, len(gotKey), gotLen)
	}
}

func TestMigrateLegacyLIDChatsToPhoneJIDs_AggregatesByPhoneJIDDeterministically(t *testing.T) {
	ms := newTestMessageStore(t)
	logger := testLogger()

	tmpDir := t.TempDir()
	whatsappDBPath := filepath.Join(tmpDir, "whatsapp.db")

	waDB, err := sql.Open("sqlite", whatsappDBPath)
	if err != nil {
		t.Fatalf("failed to create whatsapp db: %v", err)
	}
	defer func() { _ = waDB.Close() }()

	if _, err := waDB.Exec(`
		CREATE TABLE whatsmeow_lid_map (
			lid TEXT PRIMARY KEY,
			pn TEXT NOT NULL
		);
		INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('111', '222');
		INSERT INTO whatsmeow_lid_map (lid, pn) VALUES ('333', '222');
	`); err != nil {
		t.Fatalf("failed to prepare lid map db: %v", err)
	}

	lidA := "111@lid"
	lidB := "333@lid"
	phoneJID := "222@s.whatsapp.net"

	_, err = ms.db.Exec(`
		INSERT INTO chats (jid, name, last_message_time) VALUES
			(?, 'Older Name', '2026-03-01T10:00:00Z'),
			(?, 'Newest Name', '2026-03-01T11:00:00Z');

		INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length) VALUES
			('a1', ?, 'alice', 'from lid A', '2026-03-01T10:00:00Z', 0, '', '', '', NULL, NULL, NULL, 0),
			('b1', ?, 'bob', 'from lid B', '2026-03-01T11:00:00Z', 0, '', '', '', NULL, NULL, NULL, 0);
	`, lidA, lidB, lidA, lidB)
	if err != nil {
		t.Fatalf("failed to seed message store: %v", err)
	}

	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(whatsappDBPath, logger); err != nil {
		t.Fatalf("migration failed: %v", err)
	}

	if count := queryMessageCount(ms, lidA); count != 0 {
		t.Fatalf("expected no messages under first LID after migration, got %d", count)
	}
	if count := queryMessageCount(ms, lidB); count != 0 {
		t.Fatalf("expected no messages under second LID after migration, got %d", count)
	}
	if count := queryMessageCount(ms, phoneJID); count != 2 {
		t.Fatalf("expected 2 messages under phone JID after migration, got %d", count)
	}

	name, found := queryChat(ms, phoneJID)
	if !found {
		t.Fatalf("expected merged phone chat row to exist")
	}
	if name != "Newest Name" {
		t.Fatalf("expected deterministic name selection from latest source chat, got %q", name)
	}

	var lastMessage string
	if err := ms.db.QueryRow("SELECT last_message_time FROM chats WHERE jid = ?", phoneJID).Scan(&lastMessage); err != nil {
		t.Fatalf("failed to read merged last_message_time: %v", err)
	}
	if lastMessage != "2026-03-01T11:00:00Z" {
		t.Fatalf("expected merged last_message_time to be max source value, got %s", lastMessage)
	}
}

// buildImageMessage constructs an events.Message that carries an ImageMessage
// with no download metadata (URL/media-key are empty), so handleMessage will
// classify it as an image but skip the synchronous download attempt.
func buildImageMessage(chat, sender types.JID, isFromMe bool, caption string) *events.Message {
	img := &waE2E.ImageMessage{}
	if caption != "" {
		img.Caption = proto.String(caption)
	}
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   sender,
				IsFromMe: isFromMe,
			},
			ID:        "test-img-001",
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{ImageMessage: img},
	}
}

// captureWebhook starts a local httptest server that records the first webhook
// payload it receives. It returns the server and a channel that yields the
// decoded payload.
func captureWebhook(t *testing.T) (*httptest.Server, <-chan WebhookPayload) {
	t.Helper()
	ch := make(chan WebhookPayload, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p WebhookPayload
		if err := json.Unmarshal(body, &p); err == nil {
			select {
			case ch <- p:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

// captureRawWebhook starts a local httptest server that records the first raw
// JSON webhook payload it receives.
func captureRawWebhook(t *testing.T) (*httptest.Server, <-chan map[string]any) {
	t.Helper()
	ch := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		if err := json.Unmarshal(body, &p); err == nil {
			select {
			case ch <- p:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

// TestHandleMessage_ImageOnly_WebhookForwarded verifies that an image message
// with no text caption is forwarded to the webhook endpoint (not silently
// dropped), and that the webhook payload contains the expected media fields.
func TestHandleMessage_ImageOnly_WebhookForwarded(t *testing.T) {
	srv, webhookCh := captureWebhook(t)
	t.Setenv("WEBHOOK_URL", srv.URL)

	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildImageMessage(phonePN, phonePN, false, "") // no caption

	testBridge(t, client, ms, logger).handleMessage(msg)

	// The image-only message must be stored.
	if count := queryMessageCount(ms, phonePN.String()); count != 1 {
		t.Errorf("expected 1 message stored, got %d", count)
	}

	// The webhook must have been called.
	select {
	case payload := <-webhookCh:
		if payload.MediaType != "image" {
			t.Errorf("expected mediaType=image, got %q", payload.MediaType)
		}
		if payload.MessageID != "test-img-001" {
			t.Errorf("expected messageId=test-img-001, got %q", payload.MessageID)
		}
		if payload.Content != "" {
			t.Errorf("expected empty content for image-only message, got %q", payload.Content)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for webhook call")
	}
}

// TestHandleMessage_ImageWithCaption_WebhookForwarded verifies that an image
// message WITH a text caption is forwarded and that the caption is included in
// the webhook content field (extractTextContent now surfaces image captions).
func TestHandleMessage_ImageWithCaption_WebhookForwarded(t *testing.T) {
	srv, webhookCh := captureWebhook(t)
	t.Setenv("WEBHOOK_URL", srv.URL)

	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := buildImageMessage(phonePN, phonePN, false, "look at this!")

	testBridge(t, client, ms, logger).handleMessage(msg)

	select {
	case payload := <-webhookCh:
		if payload.MediaType != "image" {
			t.Errorf("expected mediaType=image, got %q", payload.MediaType)
		}
		if payload.MessageID != "test-img-001" {
			t.Errorf("expected messageId=test-img-001, got %q", payload.MessageID)
		}
		if payload.Content != "look at this!" {
			t.Errorf("expected caption in content, got %q", payload.Content)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for webhook call")
	}
}

// TestHandleMessage_WebhookDisabledDownloadsImageAsynchronously ensures the
// webhook opt-out does not make incoming image processing wait on a download
// solely used for the vision webhook payload.
func TestHandleMessage_WebhookDisabledDownloadsImageAsynchronously(t *testing.T) {
	t.Setenv("WEBHOOK_ENABLED", "false")

	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()
	msg := buildImageMessage(phonePN, phonePN, false, "")
	msg.Message.ImageMessage.URL = proto.String("https://example.invalid/image")
	msg.Message.ImageMessage.MediaKey = []byte("test-media-key")
	msg.Message.ImageMessage.FileSHA256 = []byte("test-sha256")
	msg.Message.ImageMessage.FileEncSHA256 = []byte("test-enc-sha256")

	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	// testBridge registered its Shutdown first, so it runs after the cleanup
	// below releases the download it would otherwise wait out (t.Cleanup is LIFO).
	b := testBridge(t, client, ms, logger)
	b.DownloadMedia = func(_ context.Context, _ string, _ string) (bool, string, string, string, error) {
		close(downloadStarted)
		<-releaseDownload
		return false, "", "", "", nil
	}
	t.Cleanup(func() {
		select {
		case <-releaseDownload:
		default:
			close(releaseDownload)
		}
	})

	done := make(chan struct{})
	go func() {
		b.handleMessage(msg)
		close(done)
	}()

	select {
	case <-downloadStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for asynchronous media download")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("message handling waited for media download while webhook was disabled")
	}
}

func TestWebhookStartupMessage(t *testing.T) {
	const forwarding = "; status updates are not forwarded (WEBHOOK_FORWARD_STATUS); channels forwarded=false (WEBHOOK_FORWARD_CHANNELS); broadcast lists forwarded=false (WEBHOOK_FORWARD_BROADCASTS)"
	for _, legacy := range []struct {
		name, message string
		enabled, self bool
	}{
		{"disabled", "WEBHOOK_ENABLED=false: outbound webhooks disabled", false, false},
		{"forward self", "FORWARD_SELF enabled: forwarding self messages to webhook" + forwarding, true, true},
		{"exclude self", "FORWARD_SELF disabled: self messages will NOT be forwarded" + forwarding, true, false},
	} {
		for _, runtime := range []struct {
			name, message string
			enabled       bool
		}{
			{"disabled", "; runtime webhook disabled", false},
			{"enabled", "; runtime webhook enabled: no destination yet (set via PUT /operator/v1/webhook)", true},
		} {
			t.Run(legacy.name+"/runtime "+runtime.name, func(t *testing.T) {
				switches := bridgeSwitches{WebhookEnabled: legacy.enabled, ForwardSelf: legacy.self}
				if got, want := webhookStartupMessage(switches, runtime.enabled), "Legacy webhook: "+legacy.message+runtime.message; got != want {
					t.Errorf("startup message = %q, want %q", got, want)
				}
			})
		}
	}
}

// queryCallResult returns the (result, duration_sec, reason) for a call row,
// or empties if no row exists.
func queryCallResult(ms *MessageStore, callID, chatJID string) (result string, duration sql.NullInt64, reason sql.NullString, found bool) {
	err := ms.db.QueryRow(
		"SELECT result, duration_sec, reason FROM calls WHERE call_id = ? AND chat_jid = ?",
		callID, chatJID,
	).Scan(&result, &duration, &reason)
	return result, duration, reason, err == nil
}

// TestCallStateMachine_AllTransitions exercises every documented transition of
// the call lifecycle state machine and pins down the non-obvious invariants:
//
//   - Offer → Accept → Terminate          ⇒ "ended" (with computed duration)
//   - Offer → Terminate (no Accept)       ⇒ "missed"
//   - Offer → Reject → Terminate          ⇒ "rejected" is preserved
//     (Terminate's CASE branch must NOT downgrade rejected to ended/missed)
//   - Duplicate Offer events do not clobber a call already in a later state
//   - MarkCallAnswered/Rejected only fire when row is still in_progress
func TestCallStateMachine_AllTransitions(t *testing.T) {
	type step struct {
		name string
		do   func(ms *MessageStore) error
	}

	t0 := time.Date(2026, 4, 22, 10, 0, 0, 0, time.UTC)
	t30 := t0.Add(30 * time.Second)
	t90 := t0.Add(90 * time.Second)

	cases := []struct {
		name         string
		callID       string
		chatJID      string
		steps        []step
		wantResult   string
		wantDuration int64 // 0 = expect NULL
		wantReason   string
	}{
		{
			name:    "Offer→Accept→Terminate yields ended with duration",
			callID:  "call-answered",
			chatJID: "creator@s.whatsapp.net",
			steps: []step{
				{"offer", func(ms *MessageStore) error {
					return ms.StoreCallOffer("call-answered", "creator@s.whatsapp.net", "creator@s.whatsapp.net", t0, false, "voice", false)
				}},
				{"accept", func(ms *MessageStore) error {
					return ms.MarkCallAnswered("call-answered", "creator@s.whatsapp.net")
				}},
				{"terminate", func(ms *MessageStore) error {
					return ms.MarkCallTerminated("call-answered", "creator@s.whatsapp.net", "normal", t90)
				}},
			},
			wantResult:   "ended",
			wantDuration: 90,
			wantReason:   "normal",
		},
		{
			name:    "Offer→Terminate with no Accept yields missed",
			callID:  "call-missed",
			chatJID: "creator@s.whatsapp.net",
			steps: []step{
				{"offer", func(ms *MessageStore) error {
					return ms.StoreCallOffer("call-missed", "creator@s.whatsapp.net", "creator@s.whatsapp.net", t0, false, "voice", false)
				}},
				{"terminate", func(ms *MessageStore) error {
					return ms.MarkCallTerminated("call-missed", "creator@s.whatsapp.net", "timeout", t30)
				}},
			},
			wantResult:   "missed",
			wantDuration: 30,
			wantReason:   "timeout",
		},
		{
			name:    "Offer→Reject→Terminate preserves rejected",
			callID:  "call-rejected",
			chatJID: "creator@s.whatsapp.net",
			steps: []step{
				{"offer", func(ms *MessageStore) error {
					return ms.StoreCallOffer("call-rejected", "creator@s.whatsapp.net", "creator@s.whatsapp.net", t0, false, "voice", false)
				}},
				{"reject", func(ms *MessageStore) error {
					return ms.MarkCallRejected("call-rejected", "creator@s.whatsapp.net")
				}},
				{"terminate", func(ms *MessageStore) error {
					return ms.MarkCallTerminated("call-rejected", "creator@s.whatsapp.net", "rejected_by_user", t30)
				}},
			},
			wantResult:   "rejected",
			wantDuration: 30,
			wantReason:   "rejected_by_user",
		},
		{
			name:    "Duplicate Offer does not clobber later state",
			callID:  "call-dup-offer",
			chatJID: "creator@s.whatsapp.net",
			steps: []step{
				{"offer", func(ms *MessageStore) error {
					return ms.StoreCallOffer("call-dup-offer", "creator@s.whatsapp.net", "creator@s.whatsapp.net", t0, false, "voice", false)
				}},
				{"accept", func(ms *MessageStore) error {
					return ms.MarkCallAnswered("call-dup-offer", "creator@s.whatsapp.net")
				}},
				{"duplicate offer (should be ignored)", func(ms *MessageStore) error {
					return ms.StoreCallOffer("call-dup-offer", "creator@s.whatsapp.net", "creator@s.whatsapp.net", t0, false, "voice", false)
				}},
				{"terminate", func(ms *MessageStore) error {
					return ms.MarkCallTerminated("call-dup-offer", "creator@s.whatsapp.net", "normal", t90)
				}},
			},
			wantResult:   "ended",
			wantDuration: 90,
			wantReason:   "normal",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := newTestMessageStore(t)
			for _, s := range tc.steps {
				if err := s.do(ms); err != nil {
					t.Fatalf("step %q failed: %v", s.name, err)
				}
			}

			result, duration, reason, found := queryCallResult(ms, tc.callID, tc.chatJID)
			if !found {
				t.Fatalf("expected row for call_id=%s chat_jid=%s, got none", tc.callID, tc.chatJID)
			}
			if result != tc.wantResult {
				t.Errorf("result: got %q, want %q", result, tc.wantResult)
			}
			if !duration.Valid || duration.Int64 != tc.wantDuration {
				t.Errorf("duration_sec: got %v, want %d", duration, tc.wantDuration)
			}
			if !reason.Valid || reason.String != tc.wantReason {
				t.Errorf("reason: got %v, want %q", reason, tc.wantReason)
			}
		})
	}
}

// TestCallStateMachine_AcceptAndRejectAreNoOpAfterTerminate verifies that
// late-arriving Accept/Reject events (post-Terminate) do not corrupt a
// finalized row. The WHERE result='in_progress' guard is what enforces this.
func TestCallStateMachine_AcceptAndRejectAreNoOpAfterTerminate(t *testing.T) {
	ms := newTestMessageStore(t)
	t0 := time.Date(2026, 4, 22, 10, 0, 0, 0, time.UTC)

	if err := ms.StoreCallOffer("call-late", "creator@s.whatsapp.net", "creator@s.whatsapp.net", t0, false, "voice", false); err != nil {
		t.Fatalf("offer: %v", err)
	}
	if err := ms.MarkCallTerminated("call-late", "creator@s.whatsapp.net", "timeout", t0.Add(30*time.Second)); err != nil {
		t.Fatalf("terminate: %v", err)
	}

	// These should be no-ops because the row is already 'missed', not 'in_progress'.
	_ = ms.MarkCallAnswered("call-late", "creator@s.whatsapp.net")
	_ = ms.MarkCallRejected("call-late", "creator@s.whatsapp.net")

	result, _, _, _ := queryCallResult(ms, "call-late", "creator@s.whatsapp.net")
	if result != "missed" {
		t.Errorf("expected missed to be preserved, got %q", result)
	}
}

// TestCallChatJID_Precedence pins down the precedence rules in callChatJID:
//
//  1. GroupJID wins (group calls always key on the group)
//  2. CallCreator wins over From (the bug Ed fixed: Accept events arrive
//     with From=accepter's JID, which is "us" if user picked up on phone)
//  3. From is the last-resort fallback
//
// Without rule 2, Accept UPDATEs miss the row stored at Offer time and the
// state machine falls through to "missed" when the user answered elsewhere.
func TestCallChatJID_Precedence(t *testing.T) {
	groupJID := types.JID{User: "120363012345678901", Server: types.GroupServer}
	creatorJID := types.JID{User: "11234567890", Server: types.DefaultUserServer}
	fromJID := types.JID{User: "19998887777", Server: types.DefaultUserServer}

	cases := []struct {
		name string
		meta types.BasicCallMeta
		want string
	}{
		{
			name: "group JID wins when present",
			meta: types.BasicCallMeta{
				GroupJID:    groupJID,
				CallCreator: creatorJID,
				From:        fromJID,
			},
			want: groupJID.String(),
		},
		{
			name: "creator wins over From for 1:1 (Accept-from-other-device case)",
			meta: types.BasicCallMeta{
				CallCreator: creatorJID,
				From:        fromJID,
			},
			want: creatorJID.ToNonAD().String(),
		},
		{
			name: "From is fallback when creator is empty",
			meta: types.BasicCallMeta{
				From: fromJID,
			},
			want: fromJID.ToNonAD().String(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := callChatJID(tc.meta)
			if got != tc.want {
				t.Errorf("callChatJID() = %q, want %q", got, tc.want)
			}
		})
	}
}

// revokeEvent builds an inbound events.Message carrying a
// ProtocolMessage_REVOKE that targets the given message ID. Tests use
// this to drive handleMessage end-to-end rather than reaching into
// internal helpers.
func revokeEvent(targetID string, ts time.Time) *events.Message {
	revokeType := waE2E.ProtocolMessage_REVOKE
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     phonePN,
				Sender:   phonePN,
				IsFromMe: false,
			},
			ID:        "carrier-" + targetID,
			Timestamp: ts,
		},
		Message: &waE2E.Message{
			ProtocolMessage: &waE2E.ProtocolMessage{
				Type: &revokeType,
				Key: &waCommon.MessageKey{
					RemoteJID: proto.String(phonePN.String()),
					ID:        proto.String(targetID),
					FromMe:    proto.Bool(false),
				},
			},
		},
	}
}

// readDeletedAt returns the deleted_at value for a message row, with
// ok=false if the row doesn't exist or the column is NULL.
func readDeletedAt(t *testing.T, ms *MessageStore, chatJID, messageID string) (time.Time, bool) {
	t.Helper()
	var got sql.NullTime
	if err := ms.db.QueryRow(
		"SELECT deleted_at FROM messages WHERE id = ? AND chat_jid = ?",
		messageID, chatJID,
	).Scan(&got); err != nil {
		if err == sql.ErrNoRows {
			return time.Time{}, false
		}
		t.Fatalf("read deleted_at: %v", err)
	}
	return got.Time, got.Valid
}

func TestHandleMessage_RevokeMarksTargetDeleted(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	chatJID := phonePN.String()
	targetID := "3A1234567890ABCDEF"

	seedChats(t, ms, chatJID)
	if _, err := ms.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		targetID, chatJID, phonePN.User, "secret", time.Unix(1710000000, 0), false,
	); err != nil {
		t.Fatalf("seed: %v", err)
	}

	revokedAt := time.Unix(1710000010, 0)
	testBridge(t, client, ms, testLogger()).handleMessage(revokeEvent(targetID, revokedAt))

	got, valid := readDeletedAt(t, ms, chatJID, targetID)
	if !valid {
		t.Fatalf("expected REVOKE to mark target row as deleted")
	}
	if !got.Equal(revokedAt) {
		t.Fatalf("expected deleted_at=%v, got %v", revokedAt, got)
	}

	var content string
	if err := ms.db.QueryRow("SELECT content FROM messages WHERE id = ? AND chat_jid = ?",
		targetID, chatJID).Scan(&content); err != nil {
		t.Fatalf("read content: %v", err)
	}
	if content != "secret" {
		t.Fatalf("content must be preserved on revoke, got %q", content)
	}
}

func TestHandleMessage_RevokeIsNoopForUnknownTarget(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)

	// No seeded row — bridge was offline when the original arrived, or it
	// was deleted before this code path shipped. The handler must not
	// error and must not invent a row.
	testBridge(t, client, ms, testLogger()).handleMessage(revokeEvent("NEVER_SEEN", time.Unix(1710000010, 0)))

	var rowCount int
	if err := ms.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&rowCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if rowCount != 0 {
		t.Fatalf("expected no rows in messages, got %d", rowCount)
	}
}

func TestHandleMessage_DuplicateRevokeKeepsEarliestDeletedAt(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	chatJID := phonePN.String()
	targetID := "3A1234567890ABCDEF"

	seedChats(t, ms, chatJID)
	if _, err := ms.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		targetID, chatJID, phonePN.User, "x", time.Unix(1710000000, 0), false,
	); err != nil {
		t.Fatalf("seed: %v", err)
	}

	earlier := time.Unix(1710000010, 0)
	later := time.Unix(1710000020, 0)

	testBridge(t, client, ms, testLogger()).handleMessage(revokeEvent(targetID, earlier))
	testBridge(t, client, ms, testLogger()).handleMessage(revokeEvent(targetID, later))

	got, valid := readDeletedAt(t, ms, chatJID, targetID)
	if !valid || !got.Equal(earlier) {
		t.Fatalf("expected earlier deleted_at=%v to be preserved across a duplicate revoke, got %v", earlier, got)
	}
}

func TestHandleMessage_ReplayedOriginalPreservesDeletedAt(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	chatJID := phonePN.String()
	targetID := "3A1234567890ABCDEF"

	seedChats(t, ms, chatJID)
	if _, err := ms.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		targetID, chatJID, phonePN.User, "secret", time.Unix(1710000000, 0), false,
	); err != nil {
		t.Fatalf("seed: %v", err)
	}

	revokedAt := time.Unix(1710000010, 0)
	testBridge(t, client, ms, testLogger()).handleMessage(revokeEvent(targetID, revokedAt))

	replayedOriginal := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: phonePN, Sender: phonePN, IsFromMe: false},
			ID:            targetID,
			Timestamp:     time.Unix(1710000020, 0),
		},
		Message: &waE2E.Message{Conversation: proto.String("replayed original")},
	}
	testBridge(t, client, ms, testLogger()).handleMessage(replayedOriginal)

	got, valid := readDeletedAt(t, ms, chatJID, targetID)
	if !valid || !got.Equal(revokedAt) {
		t.Fatalf("expected replayed original to preserve deleted_at=%v, got %v (valid=%v)", revokedAt, got, valid)
	}
}

// --- Reaction tests ---

// queryMessageMediaTypeAndFilename returns the (media_type, filename) for a
// stored message, or empty strings if not found.
func queryMessageMediaTypeAndFilename(ms *MessageStore, chatJID, msgID string) (mediaType, filename string, found bool) {
	err := ms.db.QueryRow(
		"SELECT COALESCE(media_type,''), COALESCE(filename,'') FROM messages WHERE id = ? AND chat_jid = ?",
		msgID, chatJID,
	).Scan(&mediaType, &filename)
	return mediaType, filename, err == nil
}

// buildReactionMessage constructs an events.Message carrying a ReactionMessage
// targeting the given message ID with the given emoji.
func buildReactionMessage(chat, sender types.JID, isFromMe bool, reactedToID, emoji string) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chat,
				Sender:   sender,
				IsFromMe: isFromMe,
			},
			ID:        "react-" + reactedToID,
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{
			ReactionMessage: &waE2E.ReactionMessage{
				Key: &waCommon.MessageKey{
					RemoteJID: proto.String(chat.String()),
					ID:        proto.String(reactedToID),
					FromMe:    proto.Bool(false),
				},
				Text: proto.String(emoji),
			},
		},
	}
}

// TestHandleMessage_InboundReaction_Stored verifies that an inbound reaction is
// stored as media_type="reaction" with the emoji in content and the
// reacted-to message ID in the filename column.
func TestHandleMessage_InboundReaction_Stored(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()
	chatJID := phonePN.String()
	targetID := "3AABCDEF01234567"
	emoji := "👍"

	msg := buildReactionMessage(phonePN, phonePN, false, targetID, emoji)
	testBridge(t, client, ms, logger).handleMessage(msg)

	mediaType, filename, found := queryMessageMediaTypeAndFilename(ms, chatJID, msg.Info.ID)
	if !found {
		t.Fatalf("expected reaction to be stored, but message row not found")
	}
	if mediaType != "reaction" {
		t.Errorf("media_type = %q, want %q", mediaType, "reaction")
	}
	if filename != targetID {
		t.Errorf("filename (reacted-to ID) = %q, want %q", filename, targetID)
	}

	// Verify the emoji is stored in the content column.
	var content string
	if err := ms.db.QueryRow(
		"SELECT content FROM messages WHERE id = ? AND chat_jid = ?",
		msg.Info.ID, chatJID,
	).Scan(&content); err != nil {
		t.Fatalf("read content: %v", err)
	}
	if content != emoji {
		t.Errorf("content = %q, want emoji %q", content, emoji)
	}
}

// TestHandleMessage_EmptyEmojiReaction_Stored verifies that a reaction with an
// empty emoji (reaction removal) is stored rather than silently dropped.
// Consumers can detect removal by checking content == "".
func TestHandleMessage_EmptyEmojiReaction_Stored(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()
	chatJID := phonePN.String()
	targetID := "3AABCDEF01234568"

	msg := buildReactionMessage(phonePN, phonePN, false, targetID, "" /* empty = removal */)
	testBridge(t, client, ms, logger).handleMessage(msg)

	mediaType, filename, found := queryMessageMediaTypeAndFilename(ms, chatJID, msg.Info.ID)
	if !found {
		t.Fatalf("empty-emoji reaction (removal) must be stored, but message row not found")
	}
	if mediaType != "reaction" {
		t.Errorf("media_type = %q, want %q", mediaType, "reaction")
	}
	if filename != targetID {
		t.Errorf("filename = %q, want %q", filename, targetID)
	}
}

// TestHandleMessage_InboundReaction_WebhookForwarded verifies that inbound
// reactions are forwarded as typed webhook events after being stored.
func TestHandleMessage_InboundReaction_WebhookForwarded(t *testing.T) {
	srv, webhookCh := captureRawWebhook(t)
	t.Setenv("WEBHOOK_URL", srv.URL)

	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()
	chatJID := phonePN.String()
	targetID := "3AABCDEF01234569"
	emoji := "👍"

	msg := buildReactionMessage(phonePN, phonePN, false, targetID, emoji)
	testBridge(t, client, ms, logger).handleMessage(msg)

	mediaType, filename, found := queryMessageMediaTypeAndFilename(ms, chatJID, msg.Info.ID)
	if !found {
		t.Fatalf("expected reaction to be stored, but message row not found")
	}
	if mediaType != "reaction" {
		t.Errorf("media_type = %q, want %q", mediaType, "reaction")
	}
	if filename != targetID {
		t.Errorf("filename = %q, want %q", filename, targetID)
	}

	select {
	case payload := <-webhookCh:
		if payload["eventType"] != "reaction" {
			t.Errorf("eventType = %v, want reaction", payload["eventType"])
		}
		if payload["mediaType"] != "reaction" {
			t.Errorf("mediaType = %v, want reaction", payload["mediaType"])
		}
		if payload["messageId"] != msg.Info.ID {
			t.Errorf("messageId = %v, want %s", payload["messageId"], msg.Info.ID)
		}
		if payload["reactionToMessageId"] != targetID {
			t.Errorf("reactionToMessageId = %v, want %s", payload["reactionToMessageId"], targetID)
		}
		if payload["reactionEmoji"] != emoji {
			t.Errorf("reactionEmoji = %v, want %s", payload["reactionEmoji"], emoji)
		}
		if payload["reactionRemoved"] != false {
			t.Errorf("reactionRemoved = %v, want false", payload["reactionRemoved"])
		}
		if payload["content"] != emoji {
			t.Errorf("content = %v, want %s", payload["content"], emoji)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reaction webhook call")
	}
}

// TestHandleMessage_EmptyEmojiReaction_WebhookForwarded verifies that reaction
// removals are forwarded even though their content is the empty string.
func TestHandleMessage_EmptyEmojiReaction_WebhookForwarded(t *testing.T) {
	srv, webhookCh := captureRawWebhook(t)
	t.Setenv("WEBHOOK_URL", srv.URL)

	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()
	targetID := "3AABCDEF01234570"

	msg := buildReactionMessage(phonePN, phonePN, false, targetID, "")
	testBridge(t, client, ms, logger).handleMessage(msg)

	select {
	case payload := <-webhookCh:
		if payload["eventType"] != "reaction" {
			t.Errorf("eventType = %v, want reaction", payload["eventType"])
		}
		if payload["content"] != "" {
			t.Errorf("content = %v, want empty string", payload["content"])
		}
		if payload["reactionEmoji"] != "" {
			t.Errorf("reactionEmoji = %v, want empty string", payload["reactionEmoji"])
		}
		if payload["reactionRemoved"] != true {
			t.Errorf("reactionRemoved = %v, want true", payload["reactionRemoved"])
		}
		if payload["reactionToMessageId"] != targetID {
			t.Errorf("reactionToMessageId = %v, want %s", payload["reactionToMessageId"], targetID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reaction removal webhook call")
	}
}

// TestHandleMessage_SelfReactionWebhook_RespectsForwardSelf verifies that
// self-authored reactions use the same FORWARD_SELF behavior as normal messages.
func TestHandleMessage_SelfReactionWebhook_RespectsForwardSelf(t *testing.T) {
	srv, webhookCh := captureRawWebhook(t)
	t.Setenv("WEBHOOK_URL", srv.URL)

	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()
	b := testBridge(t, client, ms, logger)
	b.ForwardSelf = false

	msg := buildReactionMessage(phonePN, phonePN, true, "3AABCDEF01234571", "👍")
	b.handleMessage(msg)

	if count := queryMessageCount(ms, phonePN.String()); count != 1 {
		t.Errorf("expected self reaction to be stored, got %d stored messages", count)
	}

	select {
	case payload := <-webhookCh:
		t.Fatalf("unexpected webhook for self reaction when FORWARD_SELF=false: %#v", payload)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestHandleMessage_ReactionWithoutKey_NotStored verifies that a reaction
// with no key (no reacted-to message ID) is silently ignored and not stored.
func TestHandleMessage_ReactionWithoutKey_NotStored(t *testing.T) {
	srv, webhookCh := captureRawWebhook(t)
	t.Setenv("WEBHOOK_URL", srv.URL)

	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()

	msg := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     phonePN,
				Sender:   phonePN,
				IsFromMe: false,
			},
			ID:        "react-no-key",
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{
			ReactionMessage: &waE2E.ReactionMessage{
				Key:  nil, // no key — no reacted-to ID
				Text: proto.String("👍"),
			},
		},
	}
	testBridge(t, client, ms, logger).handleMessage(msg)

	if count := queryMessageCount(ms, phonePN.String()); count != 0 {
		t.Errorf("expected reaction without key to be discarded, got %d stored messages", count)
	}

	select {
	case payload := <-webhookCh:
		t.Fatalf("unexpected webhook for reaction without key: %#v", payload)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestReactHandler_MissingFields_Returns400 verifies that the /api/react
// handler returns 400 when recipient or message_id is absent.
func TestReactHandler_MissingFields_Returns400(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	handler := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger()).newRESTMux(8080, token)

	cases := []struct {
		name string
		body string
	}{
		{"empty body", "{}"},
		{"missing message_id", `{"recipient":"15551234567@s.whatsapp.net"}`},
		{"missing recipient", `{"message_id":"3AABCDEF01234567","emoji":"👍"}`},
		{"missing emoji", `{"recipient":"15551234567@s.whatsapp.net","message_id":"3AABCDEF01234567"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/react", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			if resp.Code != http.StatusBadRequest {
				t.Errorf("body=%q: expected 400, got %d", tc.body, resp.Code)
			}
		})
	}
}

func TestReactHandler_GroupReactionMissingSenderJID_Returns400(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	handler := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger()).newRESTMux(8080, token)

	body := `{"recipient":"120363012345678901@g.us","message_id":"3AABCDEF01234567","emoji":"👍","from_me":false}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/react", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing sender_jid on group reaction, got %d", resp.Code)
	}
}

func TestReactHandler_GroupReactionInvalidSenderJID_Returns400(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	handler := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger()).newRESTMux(8080, token)

	body := `{"recipient":"120363012345678901@g.us","message_id":"3AABCDEF01234567","emoji":"👍","from_me":false,"sender_jid":"@s.whatsapp.net"}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/react", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid sender_jid on group reaction, got %d", resp.Code)
	}
}

// TestReactHandler_NoAuth_Returns401 verifies that the /api/react handler
// rejects requests that do not carry a valid bearer token.
func TestReactHandler_NoAuth_Returns401(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	handler := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger()).newRESTMux(8080, token)

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/react",
		strings.NewReader(`{"recipient":"15551234567@s.whatsapp.net","message_id":"3AABCDEF01234567","emoji":"👍"}`))
	req.Header.Set("Content-Type", "application/json")
	// Deliberately omit Authorization header.
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 without auth, got %d", resp.Code)
	}
}

func TestMarkReadHandler_InvalidRequests_Are400(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	handler := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger()).newRESTMux(8080, token)

	cases := []struct {
		name string
		body string
	}{
		{"empty body", `{}`},
		// message_ids may be omitted (that marks the whole chat read, see
		// mark_read.go), but then sender_jid and a listed-form up_to are not.
		{"sender_jid without message_ids", `{"chat_jid":"15551234567@s.whatsapp.net","sender_jid":"15551234567@s.whatsapp.net"}`},
		{"up_to with message_ids", `{"chat_jid":"15551234567@s.whatsapp.net","message_ids":["3AABCDEF01234567"],"up_to":"2026-09-01T08:00:00Z"}`},
		{"invalid up_to", `{"chat_jid":"15551234567@s.whatsapp.net","up_to":"yesterday"}`},
		{"missing chat_jid", `{"message_ids":["3AABCDEF01234567"]}`},
		{"empty message_id", `{"message_ids":["3AABCDEF01234567",""],"chat_jid":"15551234567@s.whatsapp.net"}`},
		{"invalid chat_jid", `{"message_ids":["3AABCDEF01234567"],"chat_jid":"@s.whatsapp.net"}`},
		{"invalid sender_jid", `{"message_ids":["3AABCDEF01234567"],"chat_jid":"15551234567@s.whatsapp.net","sender_jid":"@s.whatsapp.net"}`},
		{"group missing sender_jid", `{"message_ids":["3AABCDEF01234567"],"chat_jid":"120363012345678901@g.us"}`},
		{"invalid timestamp", `{"message_ids":["3AABCDEF01234567"],"chat_jid":"15551234567@s.whatsapp.net","timestamp":"yesterday"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/mark-read", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)

			wantStatus := http.StatusBadRequest
			if resp.Code != wantStatus {
				t.Errorf("body=%q: expected %d, got %d", tc.body, wantStatus, resp.Code)
			}
		})
	}
}

func TestMarkReadHandler_Disconnected_Returns503(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	ms := newTestMessageStore(t)
	chatJID := "120363012345678901@g.us"
	sender := "15551234567"
	msgID := "3AABCDEF01234567"
	seedChats(t, ms, chatJID)
	if _, err := ms.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
		 VALUES (?, ?, ?, 'hi', ?, 0)`,
		msgID, chatJID, sender, time.Unix(1710000000, 0),
	); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	handler := testBridge(t, newTestClient(&mockLIDStore{}), ms, testLogger()).newRESTMux(8080, token)

	body := `{"message_ids":["3AABCDEF01234567"],"chat_jid":"120363012345678901@g.us","sender_jid":"15551234567","timestamp":"2026-08-11T18:30:00Z"}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/mark-read", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503 for disconnected client, got %d body=%s", resp.Code, resp.Body.String())
	}
}

func TestMarkReadHandler_NoAuth_Returns401(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	handler := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger()).newRESTMux(8080, token)

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/mark-read",
		strings.NewReader(`{"message_ids":["3AABCDEF01234567"],"chat_jid":"15551234567@s.whatsapp.net"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 without auth, got %d", resp.Code)
	}
}

// TestResolveRecipientJID_ForMarkReadTargets locks the PN -> LID rewrite used
// by /api/mark-read: MCP returns phone-form JIDs from messages.db, but
// MarkRead must address migrated DMs (and group participants) by LID.
func TestResolveRecipientJID_ForMarkReadTargets(t *testing.T) {
	phoneChat := types.NewJID("15551234567", types.DefaultUserServer)
	lidChat := types.NewJID("999888777666555", types.HiddenUserServer)
	phoneSender := types.NewJID("15557654321", types.DefaultUserServer)
	lidSender := types.NewJID("111222333444555", types.HiddenUserServer)
	group := types.NewJID("120363012345678901", types.GroupServer)

	client := newTestClient(&mockLIDStore{
		lidByPN: map[types.JID]types.JID{
			phoneChat:   lidChat,
			phoneSender: lidSender,
		},
	})

	gotChat, err := resolveRecipientJID(client, phoneChat.String())
	if err != nil {
		t.Fatalf("chat resolve: %v", err)
	}
	if gotChat != lidChat {
		t.Fatalf("expected chat LID %s, got %s", lidChat, gotChat)
	}

	gotSender, err := resolveRecipientJID(client, phoneSender.User)
	if err != nil {
		t.Fatalf("sender resolve: %v", err)
	}
	if gotSender != lidSender {
		t.Fatalf("expected sender LID %s, got %s", lidSender, gotSender)
	}

	gotGroup, err := resolveRecipientJID(client, group.String())
	if err != nil {
		t.Fatalf("group resolve: %v", err)
	}
	if gotGroup != group {
		t.Fatalf("expected group JID unchanged, got %s", gotGroup)
	}
}

func TestValidateInboundMarkRead(t *testing.T) {
	ms := newTestMessageStore(t)
	chat := "15551234567@s.whatsapp.net"
	group := "120363012345678901@g.us"
	seedChats(t, ms, chat, group)
	if _, err := ms.db.Exec(`
		INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES
			('in-dm', ?, '15551234567', 'hi', ?, 0),
			('out-dm', ?, '15559876543', 'yo', ?, 1),
			('in-group', ?, '15557654321', 'hi', ?, 0);
	`, chat, time.Unix(1710000000, 0), chat, time.Unix(1710000001, 0), group, time.Unix(1710000002, 0)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := ms.ValidateInboundMarkRead(chat, "", []string{"in-dm"}); err != nil {
		t.Fatalf("DM validate: %v", err)
	}
	if err := ms.ValidateInboundMarkRead(group, "15557654321@s.whatsapp.net", []string{"in-group"}); err != nil {
		t.Fatalf("group validate: %v", err)
	}
	if err := ms.ValidateInboundMarkRead(chat, "", []string{"missing"}); err == nil {
		t.Fatal("expected missing message error")
	}
	if err := ms.ValidateInboundMarkRead(chat, "", []string{"out-dm"}); err == nil {
		t.Fatal("expected outbound message error")
	}
	if err := ms.ValidateInboundMarkRead(group, "15551234567", []string{"in-group"}); err == nil {
		t.Fatal("expected sender mismatch error")
	}
}

func TestMaxMessageTimestamp(t *testing.T) {
	ms := newTestMessageStore(t)
	chat := "15551234567@s.whatsapp.net"
	early := time.Unix(1710000000, 0).UTC()
	late := time.Unix(1710009999, 0).UTC()
	seedChats(t, ms, chat)
	if _, err := ms.db.Exec(`
		INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES
			('a', ?, '15551234567', 'early', ?, 0),
			('b', ?, '15551234567', 'late', ?, 0);
	`, chat, early, chat, late); err != nil {
		t.Fatalf("seed: %v", err)
	}

	got, ok, err := ms.MaxMessageTimestamp(chat, []string{"a", "b"})
	if err != nil || !ok {
		t.Fatalf("MaxMessageTimestamp: ok=%v err=%v", ok, err)
	}
	if !got.Equal(late) {
		t.Fatalf("expected %v, got %v", late, got)
	}
	_, ok, err = ms.MaxMessageTimestamp(chat, []string{"missing"})
	if err != nil {
		t.Fatalf("missing ids: %v", err)
	}
	if ok {
		t.Fatal("expected ok=false for missing ids")
	}
}

func TestHandleMessage_RegularMessageDoesNotMarkDeleted(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	chatJID := phonePN.String()
	seededID := "PRE_EXISTING_MESSAGE"

	seedChats(t, ms, chatJID)
	if _, err := ms.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		seededID, chatJID, phonePN.User, "still here", time.Unix(1710000000, 0), false,
	); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// A regular text message arriving in the same chat must not touch
	// deleted_at on any existing row, and must not mark itself deleted.
	regular := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: phonePN, Sender: phonePN, IsFromMe: false},
			ID:            "REGULAR_MSG",
			Timestamp:     time.Unix(1710000010, 0),
		},
		Message: &waE2E.Message{Conversation: proto.String("just a normal hello")},
	}
	testBridge(t, client, ms, testLogger()).handleMessage(regular)

	if _, valid := readDeletedAt(t, ms, chatJID, seededID); valid {
		t.Fatalf("regular message must not flip deleted_at on the pre-existing row")
	}
	if _, valid := readDeletedAt(t, ms, chatJID, "REGULAR_MSG"); valid {
		t.Fatalf("regular message must not flip its own deleted_at")
	}
}

// --- Quoted-reply tests ---

// queryQuotedMessageID returns the quoted_message_id column for a stored
// message row, or (empty, false) if the row does not exist.
func queryQuotedMessageID(ms *MessageStore, chatJID, msgID string) (string, bool) {
	var val sql.NullString
	err := ms.db.QueryRow(
		"SELECT quoted_message_id FROM messages WHERE id = ? AND chat_jid = ?",
		msgID, chatJID,
	).Scan(&val)
	if err != nil {
		return "", false
	}
	return val.String, val.Valid
}

// TestHandleMessage_QuotedReply_IDPersisted verifies that an inbound
// ExtendedTextMessage reply that carries a ContextInfo.StanzaID has its
// quoted_message_id column populated correctly.
func TestHandleMessage_QuotedReply_IDPersisted(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()
	chatJID := phonePN.String()
	targetID := "3AORIGINAL1234567"
	replyID := "3AREPLY0000000001"

	msg := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     phonePN,
				Sender:   phonePN,
				IsFromMe: false,
			},
			ID:        replyID,
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String("Great point!"),
				ContextInfo: &waE2E.ContextInfo{
					StanzaID:      proto.String(targetID),
					Participant:   proto.String(phonePN.String()),
					QuotedMessage: &waE2E.Message{Conversation: proto.String("original text")},
				},
			},
		},
	}

	testBridge(t, client, ms, logger).handleMessage(msg)

	quotedID, valid := queryQuotedMessageID(ms, chatJID, replyID)
	if !valid {
		t.Fatalf("expected quoted_message_id to be set, got NULL")
	}
	if quotedID != targetID {
		t.Errorf("quoted_message_id = %q, want %q", quotedID, targetID)
	}
}

// TestHandleMessage_PlainMessage_QuotedIDIsNull verifies that a plain
// Conversation message (no ContextInfo) has a NULL quoted_message_id.
func TestHandleMessage_PlainMessage_QuotedIDIsNull(t *testing.T) {
	client := newTestClient(&mockLIDStore{})
	ms := newTestMessageStore(t)
	logger := testLogger()
	chatJID := phonePN.String()
	msgID := "3APLAIN0000000001"

	msg := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     phonePN,
				Sender:   phonePN,
				IsFromMe: false,
			},
			ID:        msgID,
			Timestamp: time.Now(),
		},
		Message: &waE2E.Message{
			Conversation: proto.String("just a plain message"),
		},
	}

	testBridge(t, client, ms, logger).handleMessage(msg)

	_, valid := queryQuotedMessageID(ms, chatJID, msgID)
	if valid {
		t.Fatalf("plain message must have NULL quoted_message_id")
	}
}

// TestSendHandler_MissingRecipient_Returns400 covers the /api/send validation
// path when recipient is empty — complements the quoted-reply handler path.
func TestSendHandler_QuotedReplyFields_PassedThrough(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	handler := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger()).newRESTMux(8080, token)

	// POST with quoted_message_id but no recipient — should 400 before
	// any send attempt, proving the new fields are parsed.
	body := `{"recipient":"","message":"hi","quoted_message_id":"3AORIGINAL","quoted_sender_jid":"1234@s.whatsapp.net","quoted_content":"original"}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/send", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	// Empty recipient → 400
	if resp.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for empty recipient with quoted fields, got %d", resp.Code)
	}
}

// TestExtractQuotedMessageInfo_ExtendedText verifies the helper that the
// bridge uses to parse quoted-reply ContextInfo from inbound messages.
func TestExtractQuotedMessageInfo_ExtendedText(t *testing.T) {
	stanzaID := "3ATARGET0000001"
	participant := "15551234567@s.whatsapp.net"
	quotedText := "the original message"

	msg := &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("my reply"),
			ContextInfo: &waE2E.ContextInfo{
				StanzaID:      proto.String(stanzaID),
				Participant:   proto.String(participant),
				QuotedMessage: &waE2E.Message{Conversation: proto.String(quotedText)},
			},
		},
	}

	gotID, gotSender, gotContent := extractQuotedMessageInfo(msg)
	if gotID != stanzaID {
		t.Errorf("stanzaID = %q, want %q", gotID, stanzaID)
	}
	if gotSender != participant {
		t.Errorf("participant = %q, want %q", gotSender, participant)
	}
	if gotContent != quotedText {
		t.Errorf("content = %q, want %q", gotContent, quotedText)
	}
}

func TestExtractMentionedJIDs_ExtendedText(t *testing.T) {
	msg := &waE2E.Message{
		ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			ContextInfo: &waE2E.ContextInfo{
				MentionedJID: []string{"491510000001@s.whatsapp.net"},
			},
		},
	}

	got := extractMentionedJIDs(msg)
	if len(got) != 1 || got[0] != "491510000001@s.whatsapp.net" {
		t.Errorf("mentioned JIDs = %#v", got)
	}
}

func TestGetMessageIsFromMe(t *testing.T) {
	store := newTestMessageStore(t)
	chatJID := "15551234567@s.whatsapp.net"
	seedChats(t, store, chatJID)
	if err := store.StoreMessage(storedMessage{
		ID:         "outbound",
		ChatJID:    chatJID,
		Sender:     "15550000000",
		Content:    "[🤖] response",
		Timestamp:  time.Now(),
		IsFromMe:   true,
		FileLength: 0,
	}); err != nil {
		t.Fatalf("store outbound message: %v", err)
	}

	isFromMe, err := store.GetMessageIsFromMe("outbound", chatJID)
	if err != nil || isFromMe == nil || !*isFromMe {
		t.Fatalf("GetMessageIsFromMe() = %v, %v; want true, nil", isFromMe, err)
	}

	missing, err := store.GetMessageIsFromMe("missing", chatJID)
	if err != nil || missing != nil {
		t.Fatalf("missing lookup = %v, %v; want nil, nil", missing, err)
	}
}

// TestExtractQuotedMessageInfo_NoContextInfo verifies graceful handling when
// the message has no ContextInfo (plain Conversation, ReactionMessage, etc.).
func TestExtractQuotedMessageInfo_NoContextInfo(t *testing.T) {
	cases := []struct {
		name string
		msg  *waE2E.Message
	}{
		{"plain conversation", &waE2E.Message{Conversation: proto.String("hello")}},
		{"nil message", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, sender, content := extractQuotedMessageInfo(tc.msg)
			if id != "" || sender != "" || content != "" {
				t.Errorf("expected all empty, got (%q, %q, %q)", id, sender, content)
			}
		})
	}
}

func TestNewMessageStoreCreatesMessagesChatJIDIndex(t *testing.T) {
	// NewMessageStore writes to a relative "store/" directory, so run in a
	// temporary working directory that is cleaned up automatically.
	t.Chdir(t.TempDir())

	ms, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore() failed: %v", err)
	}
	defer func() { _ = ms.Close() }()

	var count int
	if err := ms.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_messages_chat_timestamp', 'idx_messages_sender', 'idx_messages_timestamp', 'idx_chats_last_message', 'idx_messages_file_sha256');`,
	).Scan(&count); err != nil {
		t.Fatalf("failed to query index metadata: %v", err)
	}
	if count != 5 {
		t.Fatalf("expected the five message/chat indexes to exist, found %d", count)
	}
	var redundant int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_chat_jid'`).Scan(&redundant); err != nil || redundant != 0 {
		t.Fatalf("idx_messages_chat_jid should be dropped (err %v, count %d)", err, redundant)
	}

	// The bridge opens the store in WAL mode so MCP reads don't block on writes.
	var journalMode string
	if err := ms.db.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("failed to read journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", journalMode)
	}
}

func TestResolveDeviceName(t *testing.T) {
	cases := []struct {
		name string
		set  bool
		env  string
		want string
	}{
		{name: "unset keeps default", set: false, want: ""},
		{name: "empty keeps default", set: true, env: "", want: ""},
		{name: "whitespace only keeps default", set: true, env: "   ", want: ""},
		{name: "plain value", set: true, env: "Agent Works", want: "Agent Works"},
		{name: "surrounding whitespace trimmed", set: true, env: "  My Assistant  ", want: "My Assistant"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("WHATSAPP_DEVICE_NAME", tc.env)
			} else {
				// t.Setenv restores on cleanup; unset explicitly for this case.
				_ = os.Unsetenv("WHATSAPP_DEVICE_NAME")
			}
			cfg, err := loadBridgeConfig()
			if err != nil || cfg.DeviceName != tc.want {
				t.Fatalf("DeviceName = %q, error %v, want %q", cfg.DeviceName, err, tc.want)
			}
		})
	}
}

// TestResolveMentionJIDs verifies mapping of mention entries to the JID
// strings placed in ContextInfo.MentionedJID, including the dual phone+LID
// form for LID-addressed groups.
func TestResolveMentionJIDs(t *testing.T) {
	phonePN := types.JID{User: "12025551234", Server: types.DefaultUserServer}
	phoneLID := types.JID{User: "111222333444555", Server: types.HiddenUserServer}
	lidStore := &mockLIDStore{lidByPN: map[types.JID]types.JID{phonePN: phoneLID}}
	client := newTestClient(lidStore)

	cases := []struct {
		name     string
		mentions []string
		want     []string
	}{
		{
			"phone number with LID mapping yields both forms",
			[]string{"12025551234"},
			[]string{phonePN.String(), phoneLID.String()},
		},
		{
			"phone number without LID mapping yields phone JID only",
			[]string{"19998887777"},
			[]string{"19998887777@" + types.DefaultUserServer},
		},
		{
			"explicit LID JID passed through unchanged",
			[]string{phoneLID.String()},
			[]string{phoneLID.String()},
		},
		{
			"unparseable entry skipped",
			[]string{"1.2.3@s.whatsapp.net", "12025551234"},
			[]string{phonePN.String(), phoneLID.String()},
		},
		{
			"empty input yields nil",
			nil,
			nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveMentionJIDs(client, tc.mentions)
			if len(got) != len(tc.want) {
				t.Fatalf("resolveMentionJIDs(%v) = %v, want %v", tc.mentions, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("resolveMentionJIDs(%v)[%d] = %q, want %q", tc.mentions, i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestSendHandler_MentionsField_PassedThrough proves the mentions JSON field
// is parsed by /api/send — mirrors the quoted-reply field test above.
func TestSendHandler_MentionsField_PassedThrough(t *testing.T) {
	const token = "supersecrettoken1234567890abcdef"
	handler := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger()).newRESTMux(8080, token)

	// POST with mentions but no recipient — should 400 before any send
	// attempt, proving the new field parses without error.
	body := `{"recipient":"","message":"hi @12025551234","mentions":["12025551234"]}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/send", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for empty recipient with mentions field, got %d", resp.Code)
	}
}
