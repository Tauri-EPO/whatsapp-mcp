package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// TestMain keeps host-level opt-out configuration from silently changing tests
// that exercise webhook delivery. Individual tests set WEBHOOK_ENABLED when
// they need to cover an enabled or disabled value.
func TestMain(m *testing.M) {
	// testBridge reads the switches the way main() does (testSwitches), so
	// none of them may leak in from the shell or a compose env file.
	for _, name := range []string{storeDirEnv, webhookEnabledEnv, forwardSelfEnv, mediaAutoDownloadEnv, metricsEnv, webhookForwardStatusEnv, webhookForwardChannelsEnv, webhookForwardBroadcastsEnv, webhookResolveMentionsEnv} {
		_ = os.Unsetenv(name)
	}
	os.Exit(runWithStoreGuard(m.Run))
}

func unsetWebhookEnabled(t *testing.T) {
	t.Helper()
	value, wasSet := os.LookupEnv("WEBHOOK_ENABLED")
	if err := os.Unsetenv("WEBHOOK_ENABLED"); err != nil {
		t.Fatalf("unset WEBHOOK_ENABLED: %v", err)
	}
	t.Cleanup(func() {
		if wasSet {
			_ = os.Setenv("WEBHOOK_ENABLED", value)
		} else {
			_ = os.Unsetenv("WEBHOOK_ENABLED")
		}
	})
}

// Test-scoped webhook configuration: the sender under test is built from these
// by newTestWebhook() instead of mutating package state.
var (
	testWebhookToken      string
	testDefaultWebhookURL string
)

// setWebhookAuthToken sets the outbound webhook token used by newTestWebhook()
// for the duration of a test.
func setWebhookAuthToken(t *testing.T, token string) {
	t.Helper()
	prev := testWebhookToken
	testWebhookToken = token
	t.Cleanup(func() { testWebhookToken = prev })
}

// setDefaultWebhookURL points the fallback webhook URL (used when WEBHOOK_URL
// is unset) at a test server for the duration of a test.
func setDefaultWebhookURL(t *testing.T, url string) {
	t.Helper()
	prev := testDefaultWebhookURL
	testDefaultWebhookURL = url
	t.Cleanup(func() { testDefaultWebhookURL = prev })
}

// newTestWebhook builds a sender with the production HTTP client and the
// test-scoped token/default URL.
func newTestWebhook() *webhookSender {
	w := newWebhookSender(testWebhookToken, testSwitches().WebhookEnabled)
	if testDefaultWebhookURL != "" {
		w.defaultURL = testDefaultWebhookURL
	}
	return w
}

// TestSendWebhookDisabledByEnv verifies that WEBHOOK_ENABLED=false suppresses
// outbound webhooks. An empty WEBHOOK_URL cannot express this, because empty
// intentionally falls back to defaultWebhookURL (see
// TestSendWebhookOmitsBridgeTokenOnImplicitDefaultURL), leaving deployments
// with no webhook consumer no way to opt out.
func TestSendWebhookDisabledByEnv(t *testing.T) {
	var received bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_ENABLED", "false")
	t.Setenv("WEBHOOK_URL", srv.URL)

	newTestWebhook().SendWebhook("123@s.whatsapp.net", "hi", "123@s.whatsapp.net", false, "", "", "", nil, nil)

	if received {
		t.Fatal("webhook was delivered despite WEBHOOK_ENABLED=false")
	}
}

// TestSendWebhookEnabledByDefault guards the default: omitting WEBHOOK_ENABLED
// must leave delivery behavior exactly as it was before the flag existed.
func TestSendWebhookEnabledByDefault(t *testing.T) {
	unsetWebhookEnabled(t)
	var received bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_URL", srv.URL)

	newTestWebhook().SendWebhook("123@s.whatsapp.net", "hi", "123@s.whatsapp.net", false, "", "", "", nil, nil)

	if !received {
		t.Fatal("webhook was not delivered with WEBHOOK_ENABLED unset")
	}
}

// TestSendWebhookWithMessageIDSerializesID verifies text-only inbound messages
// preserve their WhatsApp message ID so downstream webhook idempotency can
// discard duplicate WhatsApp event deliveries.
func TestSendWebhookWithMessageIDSerializesID(t *testing.T) {
	var payload WebhookPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode webhook payload: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_URL", srv.URL)
	newTestWebhook().SendWebhookWithMessageID("123@s.whatsapp.net", "hi", "123@s.whatsapp.net", false, "", "", "", nil, nil, "3EB0F00D", true, webhookMentionView{})

	if payload.MessageID != "3EB0F00D" {
		t.Fatalf("messageId = %q, want %q", payload.MessageID, "3EB0F00D")
	}
}

// A disabled sender delivers nothing, media or not. The bytes are read by the
// caller (Bridge.webhookMedia), which handleMessage only reaches when a webhook
// will go out.
func TestSendWebhookWithMediaDisabledSendsNothing(t *testing.T) {
	var received bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_ENABLED", "false")
	t.Setenv("WEBHOOK_URL", srv.URL)
	newTestWebhook().SendWebhookWithMedia(
		"123@s.whatsapp.net", "", "123@s.whatsapp.net", false,
		"", "", "", nil, nil,
		"message-id", "image", "image/jpeg", "missing.jpg", []byte("image bytes"), true,
		webhookMentionView{},
	)

	if received {
		t.Fatal("webhook was delivered despite WEBHOOK_ENABLED=false")
	}
}

// TestSendWebhookAttachesBridgeTokenHeader verifies that outbound webhook POSTs
// carry the shared bridge token as an "X-Bridge-Token" header so the hub's
// fail-closed inbound-auth middleware (autohub PR #898) accepts them. The token
// travels on a dedicated header, not Authorization, so it never collides with a
// receiver's own Authorization-based auth (see
// TestSendWebhookPreservesURLBasicAuth).
func TestSendWebhookAttachesBridgeTokenHeader(t *testing.T) {
	const token = "test-bridge-token-1234567890abcdef"

	var gotToken, gotContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Bridge-Token")
		gotContentType = r.Header.Get("Content-Type")
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_URL", srv.URL)
	setWebhookAuthToken(t, token)

	newTestWebhook().SendWebhook("123@s.whatsapp.net", "hello", "123@s.whatsapp.net", false, "", "", "", nil, nil)

	if gotToken != token {
		t.Fatalf("X-Bridge-Token header = %q, want %q", gotToken, token)
	}
	if gotContentType != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type header = %q, want application/json; charset=utf-8", gotContentType)
	}
}

// TestSendWebhookOmitsBridgeTokenHeaderWhenNoToken verifies that when no bridge
// token is configured the webhook still fires WITHOUT an X-Bridge-Token header,
// so deployments that predate the token rollout keep working.
func TestSendWebhookOmitsBridgeTokenHeaderWhenNoToken(t *testing.T) {
	var gotToken string
	var received bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = true
		gotToken = r.Header.Get("X-Bridge-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_URL", srv.URL)
	setWebhookAuthToken(t, "")

	newTestWebhook().SendWebhook("123@s.whatsapp.net", "hi", "123@s.whatsapp.net", false, "", "", "", nil, nil)

	if !received {
		t.Fatal("webhook was not delivered")
	}
	if gotToken != "" {
		t.Fatalf("expected no X-Bridge-Token header, got %q", gotToken)
	}
}

// TestSendWebhookPreservesURLBasicAuth is a regression test for a Codex review
// finding on PR #153: net/http automatically derives an "Authorization: Basic"
// header from credentials embedded in the webhook URL (http://user:pass@host/...)
// whenever the outgoing request's Authorization header is otherwise unset. An
// earlier version of this fix sent the bridge token via Authorization, which
// silently clobbered that behavior for any receiver relying on URL userinfo.
// Sending the token as X-Bridge-Token instead must leave Authorization
// untouched so Go's built-in URL-credential handling keeps working.
func TestSendWebhookPreservesURLBasicAuth(t *testing.T) {
	const user, pass = "hookuser", "hookpass"
	const token = "test-bridge-token-1234567890abcdef"

	var gotAuth, gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotToken = r.Header.Get("X-Bridge-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("failed to parse test server URL: %v", err)
	}
	u.User = url.UserPassword(user, pass)

	t.Setenv("WEBHOOK_URL", u.String())
	setWebhookAuthToken(t, token)

	newTestWebhook().SendWebhook("123@s.whatsapp.net", "hello", "123@s.whatsapp.net", false, "", "", "", nil, nil)

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	if gotAuth != wantAuth {
		t.Fatalf("Authorization header = %q, want %q (URL basic auth must survive)", gotAuth, wantAuth)
	}
	if gotToken != token {
		t.Fatalf("X-Bridge-Token header = %q, want %q", gotToken, token)
	}
}

// TestSendWebhookOmitsBridgeTokenOnImplicitDefaultURL is a regression test for
// a Codex review finding on PR #153: when WEBHOOK_URL is left unset,
// sendWebhookPayload falls back to a hardcoded local default. That default is
// not something the operator configured or vetted, so the REST bridge token
// (which also authorizes /api/* calls like sending messages) must never be
// attached to it — otherwise any other local process that happens to bind
// that port could capture the token simply by being reachable. The token
// must only ever go to a WEBHOOK_URL the operator explicitly set.
func TestSendWebhookOmitsBridgeTokenOnImplicitDefaultURL(t *testing.T) {
	const token = "test-bridge-token-1234567890abcdef"

	var gotToken string
	var received bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = true
		gotToken = r.Header.Get("X-Bridge-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_URL", "") // explicitly unset — exercise the fallback path
	setDefaultWebhookURL(t, srv.URL)
	setWebhookAuthToken(t, token)

	newTestWebhook().SendWebhook("123@s.whatsapp.net", "hi", "123@s.whatsapp.net", false, "", "", "", nil, nil)

	if !received {
		t.Fatal("webhook was not delivered to the default URL")
	}
	if gotToken != "" {
		t.Fatalf("expected no X-Bridge-Token header on the implicit default URL, got %q", gotToken)
	}
}

// TestSendWebhookDoesNotFollowRedirects is a regression test for a Codex
// review finding on PR #153: Go's default http.Client follows redirects and
// forwards custom headers to the redirect target regardless of host, unlike
// Authorization/Cookie which it strips cross-origin. A misconfigured or
// malicious WEBHOOK_URL that responds with a 3xx could otherwise cause the
// bridge to leak X-Bridge-Token to an arbitrary third-party host. The webhook
// client must not follow redirects at all, so a second host is never
// contacted.
func TestSendWebhookDoesNotFollowRedirects(t *testing.T) {
	const token = "test-bridge-token-1234567890abcdef"

	var targetHit bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	var redirectHit bool
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHit = true
		http.Redirect(w, r, target.URL+"/whatsapp/webhook", http.StatusFound)
	}))
	defer redirector.Close()

	t.Setenv("WEBHOOK_URL", redirector.URL)
	setWebhookAuthToken(t, token)

	newTestWebhook().SendWebhook("123@s.whatsapp.net", "hi", "123@s.whatsapp.net", false, "", "", "", nil, nil)
	if !redirectHit {
		t.Fatal("expected the configured webhook URL to be hit")
	}
	if targetHit {
		t.Fatal("bridge must not follow redirects to a different host (would leak X-Bridge-Token)")
	}
}

func TestSendWebhookSerializesNativeMentionAndQuotedOrigin(t *testing.T) {
	var payload WebhookPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode webhook payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_URL", srv.URL)
	quotedIsFromMe := true
	quotedOrigin := &quotedIsFromMe
	newTestWebhook().SendWebhook(
		"123@s.whatsapp.net", "hello", "123@s.whatsapp.net", false,
		"quoted-id", "456@s.whatsapp.net", "[🤖] prior response",
		quotedOrigin, []string{"491510000001@s.whatsapp.net"},
	)

	if payload.QuotedIsFromMe == nil || !*payload.QuotedIsFromMe {
		t.Fatalf("quotedIsFromMe = %v, want true", payload.QuotedIsFromMe)
	}
	if len(payload.MentionedJIDs) != 1 || payload.MentionedJIDs[0] != "491510000001@s.whatsapp.net" {
		t.Fatalf("mentionedJids = %#v", payload.MentionedJIDs)
	}
	if payload.MentionsMe || len(payload.Mentions) != 0 {
		t.Fatalf("resolved mentions = %#v mentionsMe=%v", payload.Mentions, payload.MentionsMe)
	}
}

func TestResolveWebhookMentions(t *testing.T) {
	const ownerLID = "100000000000001"
	const ownerPhone = "5511999999999"
	alt := func(jid types.JID) types.JID {
		if jid.User == ownerLID {
			return types.NewJID(ownerPhone, types.DefaultUserServer)
		}
		return types.EmptyJID
	}
	nameOf := func(jid types.JID) string {
		switch jid.User {
		case ownerPhone:
			return "Eve\u202e"
		case "5511888888888":
			return "5511888888888"
		default:
			return ""
		}
	}
	me, items := resolveWebhookMentions([]string{
		ownerLID + "@lid",
		ownerLID + "@lid",
		"5511888888888@s.whatsapp.net",
		"not a jid",
		"120363000000000001@g.us",
	}, ownerPhone, ownerLID, alt, nameOf)
	if !me {
		t.Fatal("mentionsMe = false")
	}
	if len(items) != 2 {
		t.Fatalf("len(mentions) = %d, want 2", len(items))
	}
	if items[0].JID != ownerPhone+"@s.whatsapp.net" || items[0].Phone != ownerPhone || items[0].LID != ownerLID || items[0].Name != "Eve" || !items[0].IsMe {
		t.Fatalf("owner mention = %#v", items[0])
	}
	if items[1].IsMe || items[1].Name != "" || items[1].Phone != "5511888888888" || items[1].JID != "5511888888888@s.whatsapp.net" {
		t.Fatalf("other mention = %#v", items[1])
	}

	me, items = resolveWebhookMentions([]string{ownerLID + "@lid"}, "", ownerLID, nil, nil)
	if !me || len(items) != 1 || items[0].JID != ownerLID+"@lid" || items[0].Phone != "" || !items[0].IsMe {
		t.Fatalf("unmapped owner = me:%v %#v", me, items)
	}
	me, items = resolveWebhookMentions([]string{ownerLID + "@lid"}, "", "", nil, nil)
	if me || len(items) != 1 || items[0].IsMe {
		t.Fatalf("unknown owner = me:%v %#v", me, items)
	}
}

func TestSendWebhookSerializesResolvedMention(t *testing.T) {
	var payload WebhookPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode webhook payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("WEBHOOK_URL", srv.URL)
	view := webhookMentionView{Me: true, Items: []webhookMention{{
		JID:   "5511999999999@s.whatsapp.net",
		Phone: "5511999999999",
		LID:   "100000000000001",
		Name:  "Eve",
		IsMe:  true,
	}}}
	newTestWebhook().SendWebhookWithMessageID(
		"5511888888888@s.whatsapp.net", "@100000000000001", "120363000000000001@g.us", false,
		"", "", "", nil, []string{"100000000000001@lid"}, "FAKE-MESSAGE-ID", true, view,
	)
	if !payload.MentionsMe {
		t.Fatal("mentionsMe = false")
	}
	if len(payload.MentionedJIDs) != 1 || payload.MentionedJIDs[0] != "100000000000001@lid" {
		t.Fatalf("mentionedJids = %#v", payload.MentionedJIDs)
	}
	if payload.Content != "@100000000000001" {
		t.Fatalf("content = %q", payload.Content)
	}
	if len(payload.Mentions) != 1 || payload.Mentions[0].Phone != "5511999999999" || payload.Mentions[0].Name != "Eve" || !payload.Mentions[0].IsMe {
		t.Fatalf("mentions = %#v", payload.Mentions)
	}
}

// countingLIDStore records LID-map reads so a default webhook can prove it
// did not resolve a mention.
type countingLIDStore struct {
	*mockLIDStore
	calls int
}

func (c *countingLIDStore) GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error) {
	c.calls++
	return c.mockLIDStore.GetPNForLID(ctx, lid)
}

func (c *countingLIDStore) GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error) {
	c.calls++
	return c.mockLIDStore.GetLIDForPN(ctx, pn)
}

// countingContactStore records contact-store reads and returns a saved name.
type countingContactStore struct {
	store.ContactStore
	calls int
}

func (c *countingContactStore) GetContact(context.Context, types.JID) (types.ContactInfo, error) {
	c.calls++
	return types.ContactInfo{Found: true, FullName: "Bob"}, nil
}

func TestWebhookMentionIdentityStaysOffUnlessAsked(t *testing.T) {
	const (
		ownerPhone = "5511999999999"
		ownerLID   = "100000000000001"
		otherPhone = "5511777777777"
		otherLID   = "100000000000006"
	)
	otherPN := types.NewJID(otherPhone, types.DefaultUserServer)
	otherHidden := types.NewJID(otherLID, types.HiddenUserServer)
	lids := &countingLIDStore{mockLIDStore: &mockLIDStore{
		pnByLID: map[types.JID]types.JID{otherHidden: otherPN},
		lidByPN: map[types.JID]types.JID{otherPN: otherHidden},
	}}
	contacts := &countingContactStore{}
	client := newTestClient(lids)
	phone := types.NewJID(ownerPhone, types.DefaultUserServer)
	lid := types.NewJID(ownerLID, types.HiddenUserServer)
	client.Store.ID = &phone
	client.Store.LID = lid
	client.Store.Contacts = contacts
	b := &Bridge{Client: client}
	raw := []string{ownerLID + "@lid", otherLID + "@lid"}

	view := b.webhookMentionView(raw)
	if !view.Me || len(view.Items) != 0 || contacts.calls == 0 {
		t.Fatalf("default view %#v lidCalls=%d contactCalls=%d", view, lids.calls, contacts.calls)
	}
	if len(view.Names) != 2 || view.Names[0] == nil || *view.Names[0] != "Bob" || view.Names[1] == nil || *view.Names[1] != "Bob" {
		t.Fatalf("mentioned names = %#v", view.Names)
	}
	legacy := postedWebhookBody(t, view, ownerLID)
	runtimeBody := runtimeMentionBody(t, view, ownerLID)
	for _, body := range [][]byte{legacy, runtimeBody} {
		if bytes.Contains(body, []byte(ownerPhone)) || bytes.Contains(body, []byte(otherPhone)) || bytes.Contains(body, []byte(`"phone"`)) || bytes.Contains(body, []byte(`"mentions":`)) {
			t.Fatalf("resolved mention object in default payload: %s", body)
		}
		if !bytes.Contains(body, []byte(`"mentioned_names"`)) || !bytes.Contains(body, []byte("Bob")) {
			t.Fatalf("mention names missing: %s", body)
		}
	}
	if !bytes.Contains(legacy, []byte(`"mentionsMe":true`)) || !bytes.Contains(runtimeBody, []byte(`"mentions_me":true`)) {
		t.Fatalf("legacy %s runtime %s", legacy, runtimeBody)
	}

	b.WebhookResolveMentions = true
	resolved := b.webhookMentionView(raw)
	if !resolved.Me || lids.calls == 0 || contacts.calls == 0 {
		t.Fatalf("opt-in view %#v lidCalls=%d contactCalls=%d", resolved, lids.calls, contacts.calls)
	}
	found := false
	for _, item := range resolved.Items {
		if item.Phone == otherPhone && item.Name == "Bob" {
			found = true
		}
	}
	if !found {
		t.Fatalf("opt-in mentions = %#v", resolved.Items)
	}
	optLegacy := postedWebhookBody(t, resolved, ownerLID)
	optRuntime := runtimeMentionBody(t, resolved, ownerLID)
	for _, body := range [][]byte{optLegacy, optRuntime} {
		if !bytes.Contains(body, []byte(otherPhone)) || !bytes.Contains(body, []byte("Bob")) || !bytes.Contains(body, []byte(`"mentions":`)) {
			t.Fatalf("opt-in payload missing the resolved identity: %s", body)
		}
	}
}

func postedWebhookBody(t *testing.T, view webhookMentionView, ownerLID string) []byte {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		var err error
		body, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read webhook body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WEBHOOK_URL", srv.URL)
	newTestWebhook().SendWebhookWithMessageID(
		"5511888888888@s.whatsapp.net", "@"+ownerLID, "120363000000000001@g.us", false,
		"", "", "", nil, []string{ownerLID + "@lid"}, "FAKE-MESSAGE-ID", true, view,
	)
	if len(body) == 0 {
		t.Fatal("webhook posted no body")
	}
	return body
}

func runtimeMentionBody(t *testing.T, view webhookMentionView, ownerLID string) []byte {
	t.Helper()
	delivery, err := webhookDelivery(runtimeWebhookEvent{
		Event: "message.received",
		Type:  "text",
		Text:  "@" + ownerLID,
		Chat:  "120363000000000001@g.us",
	}.withMentionView(view))
	if err != nil {
		t.Fatalf("runtime payload: %v", err)
	}
	return delivery.body
}
