package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const fakeWebhookSecret = "0123456789abcdef-Fake-Webhook-Secret"

// webhookSettle is the ceiling of a wait for something that must happen: the
// worker dequeues, a receipt arrives, a counter moves. Such a wait ends as
// soon as its condition holds, so the value only matters when a test is
// broken; one second was reached under the race detector on a loaded runner
// (#909). Durations in this file that mean something else keep their own
// values: absence windows and intentional pre-expired queue ages. In-flight
// expiry is armed or triggered by hand after the receiver/attempt signal.
const webhookSettle = 30 * time.Second

// withoutClientTimeouts puts the delivery client's own request limits out of
// reach. A test that must prove an in-flight delivery was cancelled can then
// wait on webhookSettle: nothing but the cancellation can end the request
// first. A generation builds its client when the receiver is configured, so
// this has to run before that and refuses to run after it.
func withoutClientTimeouts(t *testing.T, rw *runtimeWebhook) {
	t.Helper()
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.generation != nil {
		t.Fatal("withoutClientTimeouts after the receiver was configured: its client keeps the default timeouts")
	}
	rw.headerTimeout, rw.requestTimeout = time.Hour, time.Hour
	rw.dialTimeout, rw.handshakeTimeout, rw.testTimeout = time.Hour, time.Hour, time.Hour
}

func TestRuntimeWebhookClientTimeoutDefaults(t *testing.T) {
	rw := newRuntimeWebhook(context.Background(), runtimeWebhookOptions{})
	g := &runtimeWebhookGeneration{ctx: context.Background()}
	client := rw.client(g, &url.URL{Scheme: "https", Host: "receiver.example"})
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport=%T", client.Transport)
	}
	if transport.ResponseHeaderTimeout != 5*time.Second || client.Timeout != 10*time.Second || transport.TLSHandshakeTimeout != 3*time.Second || rw.dialTimeout != 3*time.Second || rw.testTimeout != 12*time.Second {
		t.Fatalf("header=%s request=%s TLS=%s dial=%s test=%s", transport.ResponseHeaderTimeout, client.Timeout, transport.TLSHandshakeTimeout, rw.dialTimeout, rw.testTimeout)
	}
}

func TestRuntimeWebhookDeliveryDeadlineDefault(t *testing.T) {
	rw := newRuntimeWebhook(context.Background(), runtimeWebhookOptions{})
	deadline := time.Now().Add(time.Hour)
	ctx, cancel := rw.deliveryContext(context.Background(), deadline)
	defer cancel()
	if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
		t.Fatal("delivery context did not keep its deadline", got, ok)
	}
	expired, stop := rw.deliveryContext(context.Background(), time.Unix(1, 0))
	defer stop()
	if expired.Err() != context.DeadlineExceeded {
		t.Fatal("past delivery deadline did not expire", expired.Err())
	}
}

// Expire on a test signal, after networking has reached the required point.
// No wall-clock Deadline is exposed during connection setup. Caller cancellation
// arms a real deadline after the receipt; queue-expiry tests trigger it by hand.
type webhookTestDeadline struct {
	context.Context
	done     chan struct{}
	once     sync.Once
	err      error
	deadline atomic.Pointer[time.Time] // Caller cancellation arms a real deadline after the receipt.
}

func (c *webhookTestDeadline) Deadline() (time.Time, bool) {
	if deadline := c.deadline.Load(); deadline != nil {
		return *deadline, true
	}
	return time.Time{}, false
}
func (c *webhookTestDeadline) Done() <-chan struct{} { return c.done }
func (c *webhookTestDeadline) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}
func (c *webhookTestDeadline) finish(err error) {
	c.once.Do(func() { c.err = err; close(c.done) })
}
func newWebhookTestDeadline(parent context.Context) (*webhookTestDeadline, context.CancelFunc) {
	c := &webhookTestDeadline{Context: parent, done: make(chan struct{})}
	stop := context.AfterFunc(parent, func() { c.finish(parent.Err()) })
	return c, func() { stop(); c.finish(context.Canceled) }
}

func controlledWebhookDeadlines(rw *runtimeWebhook) <-chan *webhookTestDeadline {
	created := make(chan *webhookTestDeadline, 2)
	rw.deliveryContext = func(parent context.Context, _ time.Time) (context.Context, context.CancelFunc) {
		ctx, cancel := newWebhookTestDeadline(parent)
		select {
		case created <- ctx:
		case <-parent.Done():
			cancel()
		}
		return ctx, cancel
	}
	return created
}

func TestRuntimeWebhookControlledDeadlineHookStopsOnParentCancel(t *testing.T) {
	rw := newRuntimeWebhook(t.Context(), runtimeWebhookOptions{})
	created := controlledWebhookDeadlines(rw)
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	for range 2 {
		_, stop := rw.deliveryContext(parent, time.Time{})
		defer stop()
	}
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		close(started)
		ctx, stop := rw.deliveryContext(parent, time.Time{})
		defer stop()
		done <- ctx.Err()
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatal("blocked context did not inherit parent cancellation", err)
		}
	case <-time.After(webhookSettle):
		// Free a slot even for the broken unconditional-send implementation,
		// then join it before failing rather than leaking the test goroutine.
		<-created
		select {
		case <-done:
		case <-time.After(webhookSettle):
			t.Error("deadline hook did not finish after a slot was freed")
		}
		t.Fatal("full deadline channel ignored parent cancellation")
	}
}

func receiveWebhookDeadline(t *testing.T, created <-chan *webhookTestDeadline) *webhookTestDeadline {
	t.Helper()
	select {
	case ctx := <-created:
		return ctx
	case <-time.After(webhookSettle):
		t.Fatal("worker did not create its delivery context")
		return nil
	}
}

func TestRuntimeWebhookConfigurationLog(t *testing.T) {
	b, server, destination, _, logger := runtimeWebhookFixture(t, nil)
	globalLogger := installRecordingLogger(t)
	receiverURL, err := url.Parse(destination)
	if err != nil {
		t.Fatal(err)
	}
	receiverURL.Path = "/private-receiver-path"
	destination = receiverURL.String()
	const authorization = "Bearer fake-receiver-authorization"
	if code, data := configureWebhookFields(t, server, destination, map[string]any{"authorization": authorization}); code != 200 {
		t.Fatalf("configure=%d %s", code, data)
	}
	if code, _ := configureWebhookFields(t, server, "http://example.com", nil); code != 400 {
		t.Fatalf("invalid configuration status=%d, want 400", code)
	}
	fingerprint := b.RuntimeWebhook.snapshot().Fingerprint
	if code, _ := webhookOperatorRequest(t, server, "DELETE", "/operator/v1/webhook", ""); code != 204 {
		t.Fatalf("delete status=%d, want 204", code)
	}
	if b.RuntimeWebhook.configured() {
		t.Fatal("successful DELETE retained the receiver")
	}
	logs := logger.String()
	for _, message := range []string{"Runtime webhook configured", "Runtime webhook disabled"} {
		line := "[INFO] " + message + "\n"
		if strings.Count(logs, line) != 1 {
			t.Fatalf("missing single instance INFO lifecycle log: %s", logs)
		}
		if strings.Contains(globalLogger.String(), message) {
			t.Fatal("lifecycle log used the package logger instead of the instance logger")
		}
	}
	for _, private := range []string{receiverURL.Hostname(), receiverURL.Path, fakeWebhookSecret, authorization, fakeOperatorToken, fingerprint} {
		if strings.Contains(logs, private) || strings.Contains(globalLogger.String(), private) {
			t.Fatal("PUT/DELETE logs contain private receiver data")
		}
	}
}

func configureWebhookFields(t *testing.T, server *httptest.Server, destination string, fields map[string]any) (int, []byte) {
	t.Helper()
	body := map[string]any{"url": destination, "events": []string{"message.received"}, "secret": fakeWebhookSecret, "header_prefix": "X-Example"}
	for name, value := range fields {
		body[name] = value
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return webhookOperatorRequest(t, server, "PUT", "/operator/v1/webhook", string(data))
}

func webhookBarrier(t *testing.T, b *Bridge, receipts <-chan signedWebhookReceipt) {
	t.Helper()
	b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "test", Text: "filter barrier"}, true)
	r := receiveWebhook(t, receipts)
	var event runtimeWebhookEvent
	if err := json.Unmarshal(r.body, &event); err != nil {
		t.Fatal(err)
	}
	if event.Type != "test" || event.Text != "filter barrier" {
		t.Fatalf("unexpected delivery before barrier: %s", r.body)
	}
}

func TestRuntimeWebhookConnectionSubscriptionsAndSignatures(t *testing.T) {
	for _, subscribed := range []bool{false, true} {
		t.Run(strconv.FormatBool(subscribed), func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
			selected := []string{"message.received"}
			if subscribed {
				selected = append(selected, "connection.changed")
			}
			if code, data := configureWebhookFields(t, server, destination, map[string]any{"events": selected}); code != 200 {
				t.Fatalf("configure=%d %s", code, data)
			}
			b.connectionEventWait = func(context.Context, time.Duration) bool { return true }
			var connected atomic.Bool
			b.Connected = connected.Load
			lastID := ""
			for _, transition := range []struct {
				state, reason string
				event         any
			}{
				{"connected", "authenticated", &events.Connected{}},
				{"disconnected", "transport_lost", &events.Disconnected{}},
				{"connected", "authenticated", &events.Connected{}},
				{"logged_out", "operator", nil},
				{"pairing_required", "unpaired", nil},
				{"paired", "pairing_succeeded", nil},
			} {
				if transition.event != nil {
					connected.Store(transition.state == "connected")
					b.handleEvent(transition.event, make(chan bool, 1))
				} else {
					b.notifyConnection(transition.state, transition.reason, true, false)
				}
				b.connectionEvents.Wait()
				if !subscribed {
					webhookBarrier(t, b, receipts)
					continue
				}
				r := receiveWebhook(t, receipts)
				if !verifyWebhookReceipt(r, time.Now()) || r.header.Get("X-Bridge-Token") != "" {
					t.Fatal("connection signature failed or bridge token escaped")
				}
				var payload connectionPayload
				if err := json.Unmarshal(r.body, &payload); err != nil {
					t.Fatal(err)
				}
				if payload.State != transition.state || payload.Reason != transition.reason || payload.Type != "connection" || payload.At.IsZero() || payload.At.Location() != time.UTC {
					t.Fatalf("connection payload=%s", r.body)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(r.body, &fields); err != nil {
					t.Fatal(err)
				}
				var id, event string
				if err := json.Unmarshal(fields["event_id"], &id); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(fields["event"], &event); err != nil {
					t.Fatal(err)
				}
				if id == "" || id == lastID || id != r.header.Get("X-Example-Id") || event != "connection.changed" {
					t.Fatalf("connection identity=%s", r.body)
				}
				lastID = id
				delete(fields, "event_id")
				delete(fields, "event")
				legacy, _ := json.Marshal(payload)
				var expected map[string]json.RawMessage
				if err := json.Unmarshal(legacy, &expected); err != nil {
					t.Fatal(err)
				}
				actual, _ := json.Marshal(fields)
				want, _ := json.Marshal(expected)
				if !bytes.Equal(actual, want) {
					t.Fatalf("runtime added fields to legacy connection payload: %s", r.body)
				}
			}
		})
	}
}

func TestRuntimeWebhookReceiverFiltersAndDeploymentFloor(t *testing.T) {
	for _, filter := range []struct {
		field, env string
		chat       types.JID
		fromMe     bool
	}{
		{"forward_self", forwardSelfEnv, phonePN, true},
		{"forward_channels", webhookForwardChannelsEnv, types.NewJID("example", types.NewsletterServer), false},
		{"forward_broadcasts", webhookForwardBroadcastsEnv, types.NewJID("example", types.BroadcastServer), false},
	} {
		for _, deploy := range []string{"", "true", "false"} {
			for _, override := range []string{"omitted", "true", "false"} {
				t.Run(filter.field+"/deploy="+deploy+"/receiver="+override, func(t *testing.T) {
					b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
					getenv := func(name string) string {
						if name == filter.env {
							return deploy
						}
						return ""
					}
					switches, err := parseBridgeSwitches(getenv)
					if err != nil {
						t.Fatal(err)
					}
					b.ForwardSelf, b.ForwardChannels, b.ForwardBroadcasts = switches.ForwardSelf, switches.ForwardChannels, switches.ForwardBroadcasts
					options, err := parseRuntimeWebhookOptions(getenv, switches)
					if err != nil {
						t.Fatal(err)
					}
					b.RuntimeWebhook.options.DeniedFilters = options.DeniedFilters
					fields := map[string]any{}
					if override != "omitted" {
						fields[filter.field] = override == "true"
					}
					code, data := configureWebhookFields(t, server, destination, fields)
					if deploy == "false" && override == "true" {
						if code != 400 || b.RuntimeWebhook.configured() {
							t.Fatalf("deployment floor widened: %d %s", code, data)
						}
						return
					}
					if code != 200 {
						t.Fatalf("configure=%d %s", code, data)
					}
					want := deploy == "true" || (deploy == "" && filter.fromMe)
					if override != "omitted" {
						want = override == "true"
					}
					for _, path := range []string{"/operator/v1/webhook", "/operator/v1/health"} {
						code, snapshot := webhookOperatorRequest(t, server, "GET", path, "")
						needle := `"` + filter.field + `":` + strconv.FormatBool(want)
						if code != 200 || !bytes.Contains(snapshot, []byte(needle)) || !bytes.Contains(snapshot, []byte(`"events":["message.received"]`)) || bytes.Contains(snapshot, []byte(fakeWebhookSecret)) {
							t.Fatalf("snapshot=%d %s", code, snapshot)
						}
					}
					b.handleMessage(buildTextMessage(filter.chat, phonePN, types.EmptyJID, types.EmptyJID, filter.fromMe, "receiver filtered message"))
					if want {
						_ = receiveWebhook(t, receipts)
					} else {
						webhookBarrier(t, b, receipts)
					}
					// Receiver opt-in cannot widen the legacy sender's deployment filter.
					if deploy != "true" && !filter.fromMe && b.webhookChatAllowed(b.Policy.once(), filter.chat, filter.fromMe) {
						t.Fatal("legacy feed filter widened")
					}
				})
			}
		}
	}
}

func TestRuntimeWebhookReceiverChoicesPreserveLegacyDelivery(t *testing.T) {
	for _, tc := range []struct {
		field         string
		chat          types.JID
		fromMe, optIn bool
	}{
		{"forward_self", phonePN, true, false},
		{"forward_channels", types.NewJID("example", types.NewsletterServer), false, false},
		{"forward_broadcasts", types.NewJID("example", types.BroadcastServer), false, false},
		{"forward_channels", types.NewJID("example", types.NewsletterServer), false, true},
		{"forward_broadcasts", types.NewJID("example", types.BroadcastServer), false, true},
	} {
		t.Run(tc.field+"/opt-in="+strconv.FormatBool(tc.optIn), func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
			legacy := make(chan WebhookPayload, 4)
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload WebhookPayload
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				legacy <- payload
				w.WriteHeader(204)
			}))
			defer receiver.Close()
			b.Webhook.enabled, b.Webhook.url, b.Webhook.client = true, receiver.URL, receiver.Client()
			b.ForwardSelf, b.ForwardChannels, b.ForwardBroadcasts = !tc.optIn, !tc.optIn, !tc.optIn
			if code, data := configureWebhookFields(t, server, destination, map[string]any{tc.field: tc.optIn}); code != 200 {
				t.Fatalf("configure=%d %s", code, data)
			}
			b.handleMessage(buildTextMessage(tc.chat, phonePN, types.EmptyJID, types.EmptyJID, tc.fromMe, "independent receiver filters"))
			if tc.optIn {
				_ = receiveWebhook(t, receipts)
				if len(legacy) != 0 {
					t.Fatal("runtime opt-in widened legacy delivery")
				}
			} else {
				webhookBarrier(t, b, receipts)
				if len(legacy) != 1 {
					t.Fatal("runtime opt-out narrowed legacy delivery")
				}
				<-legacy
			}
			b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "legacy control"))
			if len(legacy) != 1 {
				t.Fatal("legacy receiver control not delivered")
			}
			<-legacy
		})
	}
}

func TestRuntimeWebhookOptInStillHonorsChatAndStatusPolicy(t *testing.T) {
	for _, chat := range []types.JID{types.NewJID("example", types.NewsletterServer), types.NewJID("example", types.BroadcastServer), types.StatusBroadcastJID} {
		b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
		if code, data := configureWebhookFields(t, server, destination, map[string]any{"forward_channels": true, "forward_broadcasts": true}); code != 200 {
			t.Fatalf("configure=%d %s", code, data)
		}
		b.handleMessage(buildTextMessage(types.StatusBroadcastJID, phonePN, types.EmptyJID, types.EmptyJID, false, "deploy-only status"))
		webhookBarrier(t, b, receipts)
		b.Policy = b.runtimeChatPolicy(parseChatPolicy(mgGroup))
		b.handleMessage(buildTextMessage(chat, phonePN, types.EmptyJID, types.EmptyJID, false, "denied chat"))
		webhookBarrier(t, b, receipts)
	}
}

func TestRuntimeWebhookConnectionSharesQueueAndDebounce(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	if code, data := configureWebhookFields(t, server, destination, map[string]any{"events": []string{"message.received", "connection.changed"}}); code != 200 {
		t.Fatalf("configure=%d %s", code, data)
	}
	b.notifyConnection("connected", "authenticated", true, false)
	b.connectionEvents.Wait()
	_ = receiveWebhook(t, receipts)
	entered := make(chan struct{})
	b.connectionEventWait = func(ctx context.Context, _ time.Duration) bool { close(entered); <-ctx.Done(); return false }
	b.notifyConnection("disconnected", "transport_lost", false, false)
	select {
	case <-entered:
	case <-time.After(webhookSettle):
		t.Fatal("no debounce")
	}
	b.notifyConnection("connected", "authenticated", true, false)
	b.connectionEvents.Wait()
	webhookBarrier(t, b, receipts)
	rw := b.RuntimeWebhook
	rw.mu.Lock()
	g := rw.generation
	rw.mu.Unlock()
	g.delivery <- struct{}{}
	rw.enqueue(runtimeWebhookEvent{Event: "message.received"}, true)
	deadline := time.Now().Add(webhookSettle)
	for len(g.queue) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(g.queue) != 0 {
		t.Fatal("worker did not start blocked delivery")
	}
	for i := range 256 {
		if i%2 == 0 {
			b.queueRuntimeConnection(connectionPayload{Type: "connection", State: "paired"})
		} else {
			rw.enqueue(runtimeWebhookEvent{Event: "message.received"}, true)
		}
	}
	b.queueRuntimeConnection(connectionPayload{Type: "connection", State: "logged_out"})
	if s := rw.snapshot(); s.Queued != 256 || s.Dropped != 1 {
		t.Fatalf("mixed queue escaped shared bound: %+v", s)
	}
	_, _ = webhookOperatorRequest(t, server, "DELETE", "/operator/v1/webhook", "")
	<-g.delivery
}

func TestRuntimeWebhookNewFieldsStrictValidationAndConnectionOnly(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	for _, field := range []string{"forward_self", "forward_channels", "forward_broadcasts", "FORWARD_SELF", "FORWARD_CHANNELS", "FORWARD_BROADCASTS"} {
		for _, value := range []any{nil, "true", 1, []bool{true}, map[string]bool{"value": true}} {
			if code, data := configureWebhookFields(t, server, destination, map[string]any{field: value}); code != 400 {
				t.Fatalf("invalid %s accepted=%d %s", field, code, data)
			}
		}
	}
	for _, fields := range []map[string]any{
		{"forward_status": true}, {"unknown": false}, {"events": []string{}},
		{"events": []string{"unknown.event"}}, {"events": []string{"connection.changed", "connection.changed"}},
	} {
		if code, data := configureWebhookFields(t, server, destination, fields); code != 400 {
			t.Fatalf("invalid fields accepted=%d %s", code, data)
		}
	}
	if code, data := configureWebhookFields(t, server, destination, map[string]any{"events": []string{"connection.changed"}}); code != 200 {
		t.Fatalf("connection-only=%d %s", code, data)
	}
	b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "unsubscribed message"))
	b.notifyConnection("connected", "authenticated", true, false)
	b.connectionEvents.Wait()
	r := receiveWebhook(t, receipts)
	if !verifyWebhookReceipt(r, time.Now()) || !bytes.Contains(r.body, []byte(`"event":"connection.changed"`)) {
		t.Fatalf("unsubscribed message preceded connection: %s", r.body)
	}
}

type signedWebhookReceipt struct {
	header            http.Header
	body              []byte
	host, target, sni string
	remote            string
}

func runtimeWebhookFixture(t *testing.T, status *atomic.Int32, hooks ...func(http.ResponseWriter, *http.Request)) (*Bridge, *httptest.Server, string, <-chan signedWebhookReceipt, *recordingLogger) {
	t.Helper()
	receipts := make(chan signedWebhookReceipt, 128)
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		receipts <- signedWebhookReceipt{header: r.Header.Clone(), body: body, host: r.Host, target: r.RequestURI, sni: r.TLS.ServerName, remote: r.RemoteAddr}
		if len(hooks) != 0 {
			hooks[0](w, r)
			return
		}
		if status != nil {
			w.Header().Set("Location", "https://10.0.0.1/metadata")
			w.WriteHeader(int(status.Load()))
		} else {
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(receiver.Close)
	logger := installRecordingLogger(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), logger)
	b.Webhook.enabled = false
	b.MediaAutoDownload = false
	rw := newRuntimeWebhook(b.ctx, runtimeWebhookOptions{Enabled: true, AllowPorts: true, FailureLimit: 3})
	rw.backoff = time.Millisecond
	rw.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}
	roots := x509.NewCertPool()
	roots.AddCert(receiver.Certificate())
	rw.tlsConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	rw.dial = func(ctx context.Context, network, pinned string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(receiver.Listener.Addr().String())
		if pinned != net.JoinHostPort("8.8.8.8", port) {
			t.Errorf("connection was not pinned: %s", pinned)
		}
		return (&net.Dialer{}).DialContext(ctx, network, receiver.Listener.Addr().String())
	}
	b.RuntimeWebhook = rw
	b.operatorPairing = &operatorPairing{b: b, paired: func() bool { return false }, connected: func() bool { return false }, now: time.Now}
	server := httptest.NewServer(newOperatorHandler(operatorConfig{Bind: "127.0.0.1", Port: 8090, Token: fakeOperatorToken, AllowedHosts: "127.0.0.1"}, b.operatorRoutes(), logger))
	t.Cleanup(server.Close)
	u, _ := url.Parse(receiver.URL)
	u.Host = net.JoinHostPort("example.com", u.Port())
	return b, server, u.String(), receipts, logger
}

func webhookOperatorRequest(t *testing.T, server *httptest.Server, method, path, body string) (int, []byte) {
	t.Helper()
	code, data, err := requestWebhookOperator(server, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	return code, data
}

// The error-returning form is safe to call from a spawned goroutine.
func requestWebhookOperator(server *httptest.Server, method, path, body string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), webhookSettle)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+fakeOperatorToken)
	response, err := server.Client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	return response.StatusCode, data, err
}

func configureWebhookHTTP(t *testing.T, server *httptest.Server, destination string) {
	t.Helper()
	body, _ := json.Marshal(runtimeWebhookConfig{URL: destination, Events: []string{"message.received"}, Secret: fakeWebhookSecret, HeaderPrefix: "X-Example"}) //nolint:gosec // Synthetic operator PUT input intentionally supplies a fake secret; responses never serialize it.
	if code, data := webhookOperatorRequest(t, server, "PUT", "/operator/v1/webhook", string(body)); code != 200 {
		t.Fatalf("configure=%d %s", code, data)
	}
}

// Matches the documented receiver check: freshness, raw bytes, constant-time MAC.
func verifyWebhookReceipt(receipt signedWebhookReceipt, now time.Time) bool {
	ts := receipt.header.Get("X-Example-Timestamp")
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || now.Unix()-n > 300 || n-now.Unix() > 300 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(fakeWebhookSecret))
	_, _ = mac.Write([]byte(ts + "."))
	_, _ = mac.Write(receipt.body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(receipt.header.Get("X-Example-Signature")))
}

func receiveWebhook(t *testing.T, receipts <-chan signedWebhookReceipt) signedWebhookReceipt {
	t.Helper()
	select {
	case r := <-receipts:
		return r
	case <-time.After(webhookSettle):
		t.Fatal("no runtime delivery")
		return signedWebhookReceipt{}
	}
}

func TestRuntimeWebhookReceivedMessageSignatureAndReferences(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	configureWebhookHTTP(t, server, destination)
	msg := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "runtime text")
	b.handleMessage(msg)
	r := receiveWebhook(t, receipts)
	if r.header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", r.header.Get("Content-Type"))
	}
	if !verifyWebhookReceipt(r, time.Now()) || r.header.Get("X-Bridge-Token") != "" {
		t.Fatal("signature failed or bridge token escaped")
	}
	var event runtimeWebhookEvent
	if err := json.Unmarshal(r.body, &event); err != nil {
		t.Fatal(err)
	}
	if event.MessageID != msg.Info.ID || event.Chat != phonePN.String() || event.Text != "runtime text" || event.Type != "text" || !event.Timestamp.Equal(msg.Info.Timestamp) || event.ID != r.header.Get("X-Example-Id") {
		t.Fatalf("payload=%s", r.body)
	}
	if verifyWebhookReceipt(r, time.Now().Add(301*time.Second)) {
		t.Fatal("stale signature verified")
	}
	r.body = append(r.body, ' ')
	if verifyWebhookReceipt(r, time.Now()) {
		t.Fatal("modified body verified")
	}
	b.handleMessage(buildImageMessage(phonePN, phonePN, false, "image caption"))
	r = receiveWebhook(t, receipts)
	if err := json.Unmarshal(r.body, &event); err != nil {
		t.Fatal(err)
	}
	if event.Type != "image" || event.MediaReference == "" || bytes.Contains(r.body, []byte("mediaBase64")) {
		t.Fatalf("media payload=%s", r.body)
	}
}

func TestRuntimeWebhookReceiverDenyClasses(t *testing.T) {
	for _, tc := range []struct{ name, address string }{
		{"loopback v4", "127.0.0.1"}, {"loopback v6", "::1"}, {"private v4", "10.1.2.3"}, {"private v6", "fd00::1"},
		{"link-local v4", "169.254.1.2"}, {"link-local v6", "fe80::1"}, {"metadata v4", "169.254.169.254"}, {"metadata v6", "fd00:ec2::254"},
		{"metadata azure", "168.63.129.16"}, {"CGNAT", "100.64.1.2"}, {"multicast v4", "224.0.0.1"}, {"multicast v6", "ff02::1"},
		{"unspecified v4", "0.0.0.0"}, {"unspecified v6", "::"}, {"mapped private", "::ffff:10.1.2.3"}, {"translation", "64:ff9b::a01:203"}, {"6to4", "2002:0a01:0203::"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rw := newRuntimeWebhook(context.Background(), runtimeWebhookOptions{})
			rw.lookup = func(context.Context, string) ([]net.IPAddr, error) {
				return []net.IPAddr{{IP: net.ParseIP(tc.address)}}, nil
			}
			if _, _, err := rw.receiver(context.Background(), "https://example.com/path"); err == nil {
				t.Fatal("forbidden address accepted")
			}
		})
	}
	rw := newRuntimeWebhook(context.Background(), runtimeWebhookOptions{})
	rw.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
	}
	for _, raw := range []string{"http://example.com", "https://example.com:444", "https://user:secret@example.com", "https://example.com/#fragment"} {
		if _, _, err := rw.receiver(context.Background(), raw); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	rw.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("10.0.0.1")}}, nil
	}
	if _, _, err := rw.receiver(context.Background(), "https://example.com"); err == nil {
		t.Fatal("mixed DNS answer accepted")
	}
}

func TestRuntimeWebhookDNSRebindingAndRedirect(t *testing.T) {
	for _, mode := range []string{"rebind", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			var status atomic.Int32
			status.Store(302)
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
			var queries, dials atomic.Int32
			lookup := b.RuntimeWebhook.lookup
			dial := b.RuntimeWebhook.dial
			b.RuntimeWebhook.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
				if queries.Add(1) > 1 && mode == "rebind" {
					return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
				}
				return lookup(ctx, host)
			}
			b.RuntimeWebhook.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				dials.Add(1)
				return dial(ctx, network, address)
			}
			configureWebhookHTTP(t, server, destination)
			code, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
			if code != 200 || !bytes.Contains(body, []byte(`"delivered":false`)) {
				t.Fatalf("test=%d %s", code, body)
			}
			if mode == "rebind" && dials.Load() != 0 {
				t.Fatal("private rebound destination was dialed")
			}
			if mode == "redirect" {
				_ = receiveWebhook(t, receipts)
				if dials.Load() != 1 {
					t.Fatal("redirect followed")
				}
			}
		})
	}
}

func TestRuntimeWebhookRetriesDisableHealthAndReenable(t *testing.T) {
	var status atomic.Int32
	status.Store(503)
	b, server, destination, receipts, logger := runtimeWebhookFixture(t, &status)
	b.RuntimeWebhook.options.FailureLimit = 1
	b.RuntimeWebhook.failureWindow = 0
	configureWebhookHTTP(t, server, destination)
	b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "retry text"))
	first := receiveWebhook(t, receipts)
	for range 4 {
		next := receiveWebhook(t, receipts)
		if !bytes.Equal(next.body, first.body) || next.header.Get("X-Example-Id") != first.header.Get("X-Example-Id") {
			t.Fatal("retry changed event identity")
		}
	}
	deadline := time.Now().Add(webhookSettle)
	for b.RuntimeWebhook.snapshot().Enabled && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	code, health := webhookOperatorRequest(t, server, "GET", "/operator/v1/health", "")
	if code != 200 || !bytes.Contains(health, []byte(`"consecutive_failures":1`)) || !bytes.Contains(health, []byte(`"reason":"http_503"`)) || b.RuntimeWebhook.snapshot().Enabled {
		t.Fatalf("health=%s", health)
	}
	_, get := webhookOperatorRequest(t, server, "GET", "/operator/v1/webhook", "")
	metrics := httptest.NewRecorder()
	b.handleMetrics()(metrics, httptest.NewRequest("GET", "/metrics", nil))
	for _, data := range [][]byte{health, get, metrics.Body.Bytes(), []byte(logger.String())} {
		if bytes.Contains(data, []byte(fakeWebhookSecret)) {
			t.Fatal("secret leaked")
		}
	}
	status.Store(204)
	configureWebhookHTTP(t, server, destination)
	code, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	if code != 200 || !bytes.Contains(body, []byte(`"delivered":true`)) {
		t.Fatalf("reenable=%d %s", code, body)
	}
	_ = receiveWebhook(t, receipts)
	b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	_ = receiveWebhook(t, receipts)
	deadline = time.Now().Add(webhookSettle)
	for b.RuntimeWebhook.snapshot().LastSuccess == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if b.RuntimeWebhook.snapshot().LastSuccess == nil {
		t.Fatal("message success not recorded")
	}
	_, _ = webhookOperatorRequest(t, server, "DELETE", "/operator/v1/webhook", "")
	if s := b.RuntimeWebhook.snapshot(); s.Enabled || s.URL != "" || s.Queued != 0 {
		t.Fatalf("delete=%+v", s)
	}
}

func TestRuntimeWebhookRoutesOptInAuthAndValidation(t *testing.T) {
	b, server, destination, _, logger := runtimeWebhookFixture(t, nil)
	// A nil runtime dependency leaves all four methods absent, behind operator auth.
	b.RuntimeWebhook.remove()
	b.RuntimeWebhook = nil
	off := httptest.NewServer(newOperatorHandler(operatorConfig{Bind: "127.0.0.1", Port: 8090, Token: fakeOperatorToken, AllowedHosts: "127.0.0.1"}, b.operatorRoutes(), logger))
	defer off.Close()
	if code, _ := webhookOperatorRequest(t, off, "PUT", "/operator/v1/settings", "{}"); code != 405 {
		t.Fatalf("legacy method=%d", code)
	}
	if !strings.Contains(logger.String(), "Operator PUT /operator/v1/settings") {
		t.Fatal("PUT on a mutation route was not audited")
	}
	for _, tc := range []struct{ method, path string }{{"GET", "/operator/v1/webhook"}, {"PUT", "/operator/v1/webhook"}, {"DELETE", "/operator/v1/webhook"}, {"POST", "/operator/v1/webhook/test"}} {
		if code, _ := webhookOperatorRequest(t, off, tc.method, tc.path, "{}"); code != 404 {
			t.Fatalf("off %s=%d", tc.method, code)
		}
	}
	// Restore a runtime receiver before exercising the already registered routes.
	b.RuntimeWebhook = newRuntimeWebhook(b.ctx, runtimeWebhookOptions{Enabled: true, FailureLimit: 3})
	for _, tc := range []struct {
		method, host, origin, token string
		want                        int
	}{
		{"PUT", "", "", "", 401}, {"DELETE", "evil.example.test", "", fakeOperatorToken, 403},
		{"PUT", "", "https://evil.example.test", fakeOperatorToken, 403},
	} {
		req, _ := http.NewRequest(tc.method, server.URL+"/operator/v1/webhook", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		req.Header.Set("Origin", tc.origin)
		if tc.origin == "" {
			req.Header.Del("Origin")
		}
		if tc.host != "" {
			req.Host = tc.host
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("denied=%d", resp.StatusCode)
		}
	}
	for _, body := range []string{"{}", `{"unknown":true}`, strings.Repeat("x", 4097), `{} {}`, `{"url":"` + destination + `","events":["unknown.event"],"secret":"` + fakeWebhookSecret + `"}`} {
		if code, _ := webhookOperatorRequest(t, server, "PUT", "/operator/v1/webhook", body); code != 400 {
			t.Fatalf("invalid configuration=%d", code)
		}
	}
	if code, _ := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", ""); code != 409 {
		t.Fatalf("unconfigured test=%d", code)
	}
	if code, _ := webhookOperatorRequest(t, server, "PATCH", "/operator/v1/webhook", "{}"); code != 405 {
		t.Fatalf("method=%d", code)
	}
	if !strings.Contains(logger.String(), "Operator PUT /operator/v1/webhook") {
		t.Fatal("PUT not audited")
	}
	for _, prefix := range []string{"Authorization", "X-Bad\r\nHeader", "X-", strings.Repeat("X", 49)} {
		if validWebhookPrefix(prefix) {
			t.Fatal("unsafe header prefix accepted")
		}
	}
}

const fakeWebhookAuthorization = "Bearer fake-receiver-key-0123456789abcdef"

// assertSameWebhookHeaders compares two deliveries of one event: the same
// header names, and the same values where those are not per-attempt.
func assertSameWebhookHeaders(t *testing.T, want, got http.Header) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("header count differs: %d vs %d", len(want), len(got))
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Fatalf("header %s missing", name)
		}
	}
	for _, name := range []string{"Content-Type", "X-Example-Id"} {
		if want.Get(name) != got.Get(name) {
			t.Fatalf("header %s changed", name)
		}
	}
}

func TestRuntimeWebhookAuthorizationHeader(t *testing.T) {
	var status atomic.Int32
	status.Store(503)
	b, server, destination, receipts, logger := runtimeWebhookFixture(t, &status)
	b.RuntimeWebhook.options.FailureLimit = 100
	if code, data := configureWebhookFields(t, server, destination, map[string]any{"authorization": fakeWebhookAuthorization}); code != 200 || !bytes.Contains(data, []byte(`"authorization_set":true`)) {
		t.Fatalf("configure=%d %s", code, data)
	}
	// Every attempt of one event, the first and the four retries, carries the
	// configured value verbatim beside the unchanged HMAC signature.
	b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "authorized text"))
	for attempt := range 5 {
		r := receiveWebhook(t, receipts)
		if got := r.header.Values("Authorization"); len(got) != 1 || got[0] != fakeWebhookAuthorization || !verifyWebhookReceipt(r, time.Now()) {
			t.Fatalf("attempt %d: authorization or signature missing", attempt)
		}
	}
	status.Store(204)
	if code, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", ""); code != 200 || !bytes.Contains(body, []byte(`"delivered":true`)) {
		t.Fatalf("test=%d %s", code, body)
	}
	if r := receiveWebhook(t, receipts); r.header.Get("Authorization") != fakeWebhookAuthorization {
		t.Fatal("synthetic test delivery lacks authorization")
	}

	// The same delivery with and without the field: only Authorization differs.
	d, err := webhookDelivery(runtimeWebhookEvent{Event: "message.received", Type: "text", Text: "same event", Timestamp: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	send := func() signedWebhookReceipt {
		t.Helper()
		b.RuntimeWebhook.mu.Lock()
		g := b.RuntimeWebhook.generation
		b.RuntimeWebhook.mu.Unlock()
		if res := b.RuntimeWebhook.attempt(context.Background(), g, d); !res.ok {
			t.Fatalf("attempt=%s", res.reason)
		}
		return receiveWebhook(t, receipts)
	}
	with := send()
	configureWebhookHTTP(t, server, destination)
	_, get := webhookOperatorRequest(t, server, "GET", "/operator/v1/webhook", "")
	if !bytes.Contains(get, []byte(`"authorization_set":false`)) {
		t.Fatalf("PUT without the field kept the previous value: %s", get)
	}
	without := send()
	if _, present := without.header["Authorization"]; present {
		t.Fatal("authorization sent without configuration")
	}
	if !bytes.Equal(with.body, without.body) || !verifyWebhookReceipt(without, time.Now()) {
		t.Fatal("body or signature changed with authorization")
	}
	withKeys := maps.Clone(with.header)
	delete(withKeys, "Authorization")
	assertSameWebhookHeaders(t, withKeys, without.header)

	// An explicitly empty value and null clear a configured key just like
	// omitting the field, for direct and synthetic deliveries alike.
	for _, value := range []any{"", nil} {
		if code, data := configureWebhookFields(t, server, destination, map[string]any{"authorization": fakeWebhookAuthorization}); code != 200 {
			t.Fatalf("configure=%d %s", code, data)
		}
		if code, data := configureWebhookFields(t, server, destination, map[string]any{"authorization": value}); code != 200 || !bytes.Contains(data, []byte(`"authorization_set":false`)) {
			t.Fatalf("authorization %v=%d %s", value, code, data)
		}
		_, get = webhookOperatorRequest(t, server, "GET", "/operator/v1/webhook", "")
		if !bytes.Contains(get, []byte(`"authorization_set":false`)) {
			t.Fatalf("authorization %v kept the previous value: %s", value, get)
		}
		cleared := send()
		if _, present := cleared.header["Authorization"]; present {
			t.Fatalf("authorization sent for %v", value)
		}
		if !bytes.Equal(cleared.body, without.body) || !verifyWebhookReceipt(cleared, time.Now()) {
			t.Fatalf("authorization %v changed the body or signature", value)
		}
		assertSameWebhookHeaders(t, without.header, cleared.header)
		if code, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", ""); code != 200 || !bytes.Contains(body, []byte(`"delivered":true`)) {
			t.Fatalf("test=%d %s", code, body)
		}
		if _, present := receiveWebhook(t, receipts).header["Authorization"]; present {
			t.Fatalf("synthetic test delivery sent authorization for %v", value)
		}
	}

	// Refused values return 400, keep the previous receiver and never echo it.
	if code, data := configureWebhookFields(t, server, destination, map[string]any{"authorization": strings.Repeat("k", 2100)}); code != 200 {
		t.Fatalf("2100 bytes refused=%d %s", code, data)
	}
	for _, value := range []any{"   ", fakeWebhookAuthorization + "\r\nX-Injected: 1", fakeWebhookAuthorization + "\n", fakeWebhookAuthorization + "\x00", "Bearer\tfake", fakeWebhookAuthorization + "\x7f", "Bearer chav\u00e9-fake", strings.Repeat("k", 2101), 5, true} {
		code, data := configureWebhookFields(t, server, destination, map[string]any{"authorization": value})
		if code != 400 {
			t.Fatalf("authorization %q accepted=%d", value, code)
		}
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" && bytes.Contains(data, []byte(strings.TrimSpace(s))) {
			t.Fatal("refusal echoed the value")
		}
	}
	if s := b.RuntimeWebhook.snapshot(); !s.Enabled || !s.AuthSet {
		t.Fatalf("refused PUT replaced the receiver: %+v", s)
	}

	_, get = webhookOperatorRequest(t, server, "GET", "/operator/v1/webhook", "")
	_, health := webhookOperatorRequest(t, server, "GET", "/operator/v1/health", "")
	metrics := httptest.NewRecorder()
	b.handleMetrics()(metrics, httptest.NewRequest("GET", "/metrics", nil))
	for _, data := range [][]byte{get, health, metrics.Body.Bytes(), []byte(logger.String())} {
		if bytes.Contains(data, []byte("fake-receiver-key")) || bytes.Contains(data, []byte(strings.Repeat("k", 64))) {
			t.Fatal("authorization leaked")
		}
	}
	_, _ = webhookOperatorRequest(t, server, "DELETE", "/operator/v1/webhook", "")
	if b.RuntimeWebhook.snapshot().AuthSet {
		t.Fatal("delete kept authorization")
	}
}

func TestRuntimeWebhookQueueBoundAndDeleteCancels(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	configureWebhookHTTP(t, server, destination)
	rw := b.RuntimeWebhook
	rw.mu.Lock()
	g := rw.generation
	rw.mu.Unlock()
	g.delivery <- struct{}{}
	event := runtimeWebhookEvent{Event: "message.received", Type: "text", Timestamp: time.Now()}
	rw.enqueue(event, true)
	deadline := time.Now().Add(webhookSettle)
	for len(g.queue) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(g.queue) != 0 {
		t.Fatal("worker did not dequeue first delivery")
	}
	for range 258 {
		rw.enqueue(event, true)
	}
	if s := rw.snapshot(); s.Queued != 256 || s.Dropped != 2 {
		t.Fatalf("queue bound=%+v", s)
	}
	if code, _ := webhookOperatorRequest(t, server, "DELETE", "/operator/v1/webhook", ""); code != 204 {
		t.Fatalf("delete=%d", code)
	}
	<-g.delivery
	if s := rw.snapshot(); s.Enabled || s.Queued != 0 {
		t.Fatalf("deleted state=%+v", s)
	}
	// An absence window: nothing may arrive. It is not a webhookSettle wait.
	select {
	case <-receipts:
		t.Fatal("deleted generation delivered")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestRuntimeWebhookSharedForwardFilters(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		chat                     types.JID
		policy                   string
		feed, self, fromMe, want bool
	}{
		{"conversation", phonePN, "", false, false, false, true},
		{"denied conversation", phonePN, mgGroup, false, false, false, false},
		{"self off", phonePN, "", false, false, true, false},
		{"self on", phonePN, "", false, true, true, true},
		{"status off", types.StatusBroadcastJID, "", false, false, false, false},
		{"status on", types.StatusBroadcastJID, "", true, false, false, true},
		{"status denied", types.StatusBroadcastJID, mgGroup, true, false, false, false},
		{"channel off", types.NewJID("example", types.NewsletterServer), "", false, false, false, false},
		{"channel on", types.NewJID("example", types.NewsletterServer), "", true, false, false, true},
		{"channel denied", types.NewJID("example", types.NewsletterServer), mgGroup, true, false, false, false},
		{"broadcast off", types.NewJID("example", types.BroadcastServer), "", false, false, false, false},
		{"broadcast on", types.NewJID("example", types.BroadcastServer), "", true, false, false, true},
		{"broadcast denied", types.NewJID("example", types.BroadcastServer), mgGroup, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
			b.Policy = b.runtimeChatPolicy(parseChatPolicy(tc.policy))
			b.ForwardSelf = tc.self
			b.ForwardStatus, b.ForwardChannels, b.ForwardBroadcasts = tc.feed, tc.feed, tc.feed
			configureWebhookHTTP(t, server, destination)
			b.handleMessage(buildTextMessage(tc.chat, phonePN, types.EmptyJID, types.EmptyJID, tc.fromMe, "filtered message"))
			if tc.want {
				_ = receiveWebhook(t, receipts)
			} else {
				// A control event queued after handleMessage is a FIFO barrier:
				// any incorrectly admitted message must reach this receiver first.
				b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "test", Text: "filter barrier", Timestamp: time.Now()}, true)
				receipt := receiveWebhook(t, receipts)
				var event runtimeWebhookEvent
				if err := json.Unmarshal(receipt.body, &event); err != nil {
					t.Fatal(err)
				}
				if event.Type != "test" || event.Text != "filter barrier" {
					t.Fatalf("filtered message reached receiver: %s", receipt.body)
				}
			}
		})
	}
}
func TestRuntimeWebhookStartupOptions(t *testing.T) {
	o, err := parseRuntimeWebhookOptions(func(string) string { return "" }, bridgeSwitches{})
	if err != nil || o.Enabled || o.AllowPorts || o.FailureLimit != 50 {
		t.Fatalf("defaults=%+v %v", o, err)
	}
	for key, value := range map[string]string{"WHATSAPP_WEBHOOK_RUNTIME": "maybe", "WHATSAPP_WEBHOOK_RUNTIME_ALLOW_PORTS": "maybe", "WHATSAPP_WEBHOOK_RUNTIME_FAILURE_LIMIT": "0"} {
		if _, err := parseRuntimeWebhookOptions(func(k string) string {
			if k == key {
				return value
			}
			return ""
		}, bridgeSwitches{}); err == nil {
			t.Fatalf("invalid %s accepted", key)
		}
	}
}

func TestRuntimeWebhookAttemptAndAgeCaps(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(strconv.FormatBool(expired), func(t *testing.T) {
			var status atomic.Int32
			status.Store(503)
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
			b.RuntimeWebhook.options.FailureLimit = 100
			if expired {
				b.RuntimeWebhook.maxAge = time.Nanosecond
			}
			configureWebhookHTTP(t, server, destination)
			b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "bounded retry"))
			if !expired {
				for range 5 {
					_ = receiveWebhook(t, receipts)
				}
			}
			deadline := time.Now().Add(webhookSettle)
			for b.RuntimeWebhook.snapshot().Dropped == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			s := b.RuntimeWebhook.snapshot()
			wantFailures := 1
			if expired {
				wantFailures = 0
			}
			if s.Dropped != 1 || s.Failures != wantFailures || !s.Enabled {
				t.Fatalf("cap state=%+v", s)
			}
			select {
			case <-receipts:
				t.Fatal("attempt or age cap exceeded")
			default:
			}
		})
	}
}

func TestRuntimeWebhookNonFileMessagesHaveNoMediaReference(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	configureWebhookHTTP(t, server, destination)
	for _, category := range []string{"poll", "location", "live_location", "reaction", ""} {
		b.queueRuntimeMessage(b.RuntimeWebhook.subscriber("message.received"), runtimeWebhookEvent{MessageID: "FAKE-ID", Chat: phonePN.String(), Type: category, Stored: true, Timestamp: time.Now()})
		r := receiveWebhook(t, receipts)
		if bytes.Contains(r.body, []byte("media_reference")) {
			t.Fatalf("non-file reference=%s", r.body)
		}
	}
	b.queueRuntimeMessage(b.RuntimeWebhook.subscriber("message.received"), runtimeWebhookEvent{MessageID: "FAKE/ID", Chat: phonePN.String(), Type: "image", Stored: true, Timestamp: time.Now()})
	r := receiveWebhook(t, receipts)
	var event runtimeWebhookEvent
	if err := json.Unmarshal(r.body, &event); err != nil {
		t.Fatal(err)
	}
	if event.MediaReference != "whatsapp://media/"+phonePN.String()+"/FAKE%2FID" {
		t.Fatalf("unescaped resource identity=%s", event.MediaReference)
	}
}

func TestRuntimeWebhookFailureLimitConcurrentTestAndQueue(t *testing.T) {
	var status atomic.Int32
	status.Store(503)
	b, server, destination, _, _ := runtimeWebhookFixture(t, &status)
	b.RuntimeWebhook.options.FailureLimit = 1
	b.RuntimeWebhook.failureWindow = 0
	// Compete with the queue consumer repeatedly; disabling must never hold state
	// locked on a blocking receive while health/configuration are waiting.
	for range 10 {
		configureWebhookHTTP(t, server, destination)
		before := b.RuntimeWebhook.snapshot().Dropped
		b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text", Timestamp: time.Now()}, true)
		type result struct {
			code int
			body []byte
			err  error
		}
		done := make(chan result, 1)
		go func() {
			code, body, err := requestWebhookOperator(server, "POST", "/operator/v1/webhook/test", "")
			done <- result{code, body, err}
		}()
		select {
		case got := <-done:
			if got.err != nil || (got.code != 200 && got.code != 409) {
				t.Fatalf("synthetic request failed: status=%d body=%s err=%v", got.code, got.body, got.err)
			}
		case <-time.After(webhookSettle):
			t.Fatal("failure-limit deadlock")
		}
		until := time.Now().Add(webhookSettle)
		state := b.RuntimeWebhook.snapshot()
		for state.Dropped <= before && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
			state = b.RuntimeWebhook.snapshot()
		}
		if state.Dropped <= before || state.Enabled {
			t.Fatalf("this iteration did not finish and disable: before=%d state=%+v", before, state)
		}
	}
}

func TestRuntimeWebhookOperatorRequestReturnsError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	done := make(chan error, 1)
	go func() {
		_, _, err := requestWebhookOperator(server, "POST", "/operator/v1/webhook/test", "")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("closed operator server did not return its error")
		}
	case <-time.After(webhookSettle):
		t.Fatal("request error did not reach the test goroutine")
	}
}

func TestRuntimeWebhookFallsBackAcrossPinnedPublicAddresses(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	var queries, dials atomic.Int32
	b.RuntimeWebhook.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		queries.Add(1)
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}, {IP: net.ParseIP("8.8.8.8")}}, nil
	}
	dial := b.RuntimeWebhook.dial
	b.RuntimeWebhook.dial = func(ctx context.Context, network, pinned string) (net.Conn, error) {
		dials.Add(1)
		host, _, err := net.SplitHostPort(pinned)
		if err != nil {
			return nil, err
		}
		if host == "1.1.1.1" {
			return nil, errors.New("synthetic unreachable public receiver")
		}
		return dial(ctx, network, pinned)
	}
	configureWebhookHTTP(t, server, destination)
	code, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	if code != 200 || !bytes.Contains(body, []byte(`"delivered":true`)) {
		t.Fatalf("fallback=%d %s", code, body)
	}
	if queries.Load() != 2 || dials.Load() != 2 || !verifyWebhookReceipt(receiveWebhook(t, receipts), time.Now()) {
		t.Fatal("fallback re-resolved DNS, skipped a pinned address, or failed signing")
	}
}

func TestRuntimeWebhookPinnedTransportPreservesHostSNIAndEscapedTarget(t *testing.T) {
	_, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	origin, err := url.Parse(destination)
	if err != nil {
		t.Fatal(err)
	}
	destination += "/receiver/%2F?q=one%2Ftwo&empty="
	configureWebhookHTTP(t, server, destination)
	code, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	if code != 200 || !bytes.Contains(body, []byte(`"delivered":true`)) {
		t.Fatalf("transport=%d %s", code, body)
	}
	r := receiveWebhook(t, receipts)
	if r.host != origin.Host || r.sni != origin.Hostname() || r.target != "/receiver/%2F?q=one%2Ftwo&empty=" || !verifyWebhookReceipt(r, time.Now()) {
		t.Fatalf("receiver identity/target changed: host=%s sni=%s target=%s", r.host, r.sni, r.target)
	}
}

// Coordinator review regressions: the receiver is real TLS, without a paired phone.
func TestRuntimeWebhookOmitsNewNamesWhenTheyExceedTheLimit(t *testing.T) {
	small, err := webhookDelivery(runtimeWebhookEvent{
		Event: "message.received", Type: "text", Text: "hi", SenderName: "Alice",
		Timestamp: time.Unix(0, 0).UTC(),
	})
	if err != nil || !bytes.Contains(small.body, []byte(`"sender_name":"Alice"`)) {
		t.Fatalf("small event dropped the name: %v %s", err, small.body)
	}
	var fitted runtimeWebhookEvent
	for n := 60000; n < 70000; n += 20 {
		event := runtimeWebhookEvent{
			Event: "message.received", Type: "text", Text: strings.Repeat("a", n),
			Timestamp: time.Unix(0, 0).UTC(),
		}
		if _, err := webhookDelivery(event); err != nil {
			break
		}
		fitted = event
	}
	if fitted.Text == "" {
		t.Fatal("no payload fit under the limit")
	}
	fitted.SenderName = strings.Repeat("b", 100)
	if _, err := webhookDelivery(fitted); err == nil {
		t.Fatal("a sender_name that does not fit was delivered")
	}
	huge := fitted
	huge.Text = strings.Repeat("a", 70<<10)
	if _, err := webhookDelivery(huge); err == nil {
		t.Fatal("oversized event delivered")
	}
}

func TestRuntimeWebhookKeepsMentionsMeWhenNamesExceedTheLimit(t *testing.T) {
	var fitted runtimeWebhookEvent
	for n := 60000; n < 70000; n += 20 {
		event := runtimeWebhookEvent{
			Event: "message.received", Type: "text", Text: strings.Repeat("a", n),
			MentionsMe: true, MentionsOwner: true, SenderName: "Alice", SenderNameUnknown: true,
			Timestamp: time.Unix(0, 0).UTC(),
		}
		if _, err := webhookDelivery(event); err != nil {
			break
		}
		fitted = event
	}
	if fitted.Text == "" {
		t.Fatal("no payload fit under the limit")
	}
	name := strings.Repeat("b", 100)
	fitted.MentionedNames = []*string{&name}
	delivered, err := webhookDelivery(fitted)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"mentions_me":true`, `"mentions_owner":true`, `"sender_name":"Alice"`, `"sender_name_unknown":true`} {
		if !bytes.Contains(delivered.body, []byte(want)) {
			t.Fatalf("cut dropped %s", want)
		}
	}
	if bytes.Contains(delivered.body, []byte("mentioned_names")) {
		t.Fatal("mentioned_names kept after the cut")
	}
}

func TestRuntimeWebhookReviewCallerCancellation(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(strconv.FormatBool(deadline), func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
			withoutClientTimeouts(t, b.RuntimeWebhook)
			configureWebhookHTTP(t, server, destination)
			rw := b.RuntimeWebhook
			g := rw.generation
			d, err := webhookDelivery(runtimeWebhookEvent{Event: "message.received", Type: "text"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			var expiry *webhookTestDeadline
			if deadline {
				cancel()
				expiry, cancel = newWebhookTestDeadline(context.Background())
				ctx = expiry
			}
			defer cancel()
			done := make(chan string, 1)
			go func() { res := rw.attempt(ctx, g, d); done <- res.reason }()
			_ = receiveWebhook(t, receipts)
			wantErr := context.Canceled
			if deadline {
				// A real deadline is created only once the receiver has the request.
				real, cancelReal := context.WithDeadline(t.Context(), time.Now().Add(200*time.Millisecond))
				defer cancelReal()
				at, _ := real.Deadline()
				expiry.deadline.Store(&at)
				stop := context.AfterFunc(real, func() { expiry.finish(real.Err()) })
				defer stop()
				if got, ok := ctx.Deadline(); !ok || !got.Equal(at) {
					t.Fatal("attempt did not carry the armed deadline", got, ok)
				}
				wantErr = context.DeadlineExceeded
			} else {
				cancel()
			}
			select {
			case reason := <-done:
				if reason != "cancelled" || ctx.Err() != wantErr {
					t.Fatal("attempt ended for the wrong cause", reason, ctx.Err())
				}
			case <-time.After(webhookSettle):
				t.Fatal("attempt did not cancel")
			}
			if s := rw.snapshot(); s.Failures != 0 || !s.Enabled || s.Reason != "" {
				t.Fatalf("local cancellation counted as receiver failure: %+v", s)
			}
		})
	}
}

func TestRuntimeWebhookReviewFailureCountsEventsAndPermanent4xx(t *testing.T) {
	for _, code := range []int32{400, 401, 404, 408, 429, 503} {
		t.Run(strconv.Itoa(int(code)), func(t *testing.T) {
			var status atomic.Int32
			status.Store(code)
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
			configureWebhookHTTP(t, server, destination)
			b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "event failure"))
			want := 1
			if code == 408 || code == 429 || code == 503 {
				want = 5
			}
			for range want {
				_ = receiveWebhook(t, receipts)
			}
			waitWebhookDrop(t, b.RuntimeWebhook)
			if s := b.RuntimeWebhook.snapshot(); s.Failures != 1 || !s.Enabled {
				t.Fatalf("attempts counted instead of one event: %+v", s)
			}
			select {
			case r := <-receipts:
				t.Fatalf("permanent 4xx retried: %s", r.body)
			default:
			}
		})
	}
}

func waitWebhookDrop(t *testing.T, rw *runtimeWebhook) {
	t.Helper()
	deadline := time.Now().Add(webhookSettle)
	for rw.snapshot().Dropped == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if rw.snapshot().Dropped == 0 {
		t.Fatal("event did not settle")
	}
}

func TestRuntimeWebhookReviewRestartTolerance(t *testing.T) {
	var status atomic.Int32
	status.Store(503)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
	o, err := parseRuntimeWebhookOptions(func(string) string { return "" }, bridgeSwitches{})
	if err != nil {
		t.Fatal(err)
	}
	b.RuntimeWebhook.options.FailureLimit = o.FailureLimit
	configureWebhookHTTP(t, server, destination)
	for range 2 {
		b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
		for range 5 {
			_ = receiveWebhook(t, receipts)
		}
	}
	status.Store(204)
	b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	_ = receiveWebhook(t, receipts)
	deadline := time.Now().Add(webhookSettle)
	for b.RuntimeWebhook.snapshot().LastSuccess == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if s := b.RuntimeWebhook.snapshot(); !s.Enabled || s.Failures != 0 || s.LastSuccess == nil {
		t.Fatalf("short restart disabled receiver: %+v", s)
	}
	if o.FailureLimit <= 10 {
		t.Fatalf("default still only %d events", o.FailureLimit)
	}
}

func TestRuntimeWebhookReviewDisableAndDropsObservable(t *testing.T) {
	var status atomic.Int32
	status.Store(503)
	b, server, destination, _, logger := runtimeWebhookFixture(t, &status)
	b.RuntimeWebhook.options.FailureLimit = 1
	b.RuntimeWebhook.failureWindow = 0
	configureWebhookHTTP(t, server, destination+"/?token=fake-query-secret")
	b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	waitWebhookDrop(t, b.RuntimeWebhook)
	b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	if s := b.RuntimeWebhook.snapshot(); s.Enabled || s.Dropped != 2 {
		t.Fatalf("disabled drop not counted: %+v", s)
	}
	status.Store(204)
	configureWebhookHTTP(t, server, destination)
	_, _ = webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	metrics := httptest.NewServer(b.handleMetrics())
	defer metrics.Close()
	resp, err := metrics.Client().Get(metrics.URL)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"whatsapp_bridge_runtime_webhook_deliveries_total 1", "whatsapp_bridge_runtime_webhook_failures_total 1", "whatsapp_bridge_runtime_webhook_dropped_total 2"} {
		if !bytes.Contains(data, []byte(want)) {
			t.Errorf("missing metric %s", want)
		}
	}
	for _, want := range []string{"[ERROR] Runtime webhook automatically disabled", "[ERROR] Runtime webhook discarded"} {
		if !strings.Contains(logger.String(), want) {
			t.Errorf("missing log %s", want)
		}
	}
	for _, secret := range []string{destination, "fake-query-secret", fakeWebhookSecret} {
		if bytes.Contains(data, []byte(secret)) || strings.Contains(logger.String(), secret) {
			t.Fatal("receiver or secret in metrics/logs")
		}
	}
}

func TestRuntimeWebhookReviewSenderNamespace(t *testing.T) {
	for _, sender := range []types.JID{phonePN, phoneLID} {
		t.Run(sender.Server, func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
			configureWebhookHTTP(t, server, destination)
			b.handleMessage(buildTextMessage(phonePN, sender, types.EmptyJID, types.EmptyJID, false, "sender namespace"))
			var event runtimeWebhookEvent
			if err := json.Unmarshal(receiveWebhook(t, receipts).body, &event); err != nil {
				t.Fatal(err)
			}
			if event.Sender != sender.String() {
				t.Fatalf("sender lost namespace: %s", event.Sender)
			}
		})
	}
}

func TestRuntimeWebhookReviewReactionTargetAndRemoval(t *testing.T) {
	for _, emoji := range []string{"+1", ""} {
		t.Run(strconv.FormatBool(emoji == ""), func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
			configureWebhookHTTP(t, server, destination)
			msg := buildTextMessage(phonePN, phoneLID, types.EmptyJID, types.EmptyJID, false, "")
			msg.Message = &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String("FAKE-TARGET")}, Text: proto.String(emoji)}}
			b.handleMessage(msg)
			var event map[string]any
			if err := json.Unmarshal(receiveWebhook(t, receipts).body, &event); err != nil {
				t.Fatal(err)
			}
			if event["reaction_to_message_id"] != "FAKE-TARGET" || event["reaction_removed"] != (emoji == "") || event["sender"] != phoneLID.String() {
				t.Fatalf("incomplete reaction: %+v", event)
			}
		})
	}
}

func TestRuntimeWebhookReviewSyntheticEventIsIndependent(t *testing.T) {
	var status atomic.Int32
	status.Store(400)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
	b.RuntimeWebhook.options.FailureLimit = 1
	b.RuntimeWebhook.failureWindow = 0
	configureWebhookHTTP(t, server, destination)
	code, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	if code != 200 || !bytes.Contains(body, []byte(`"delivered":false`)) {
		t.Fatalf("test result=%d %s", code, body)
	}
	var event runtimeWebhookEvent
	if err := json.Unmarshal(receiveWebhook(t, receipts).body, &event); err != nil {
		t.Fatal(err)
	}
	if event.Event != "webhook.test" {
		t.Fatalf("test impersonates message: %s", event.Event)
	}
	if s := b.RuntimeWebhook.snapshot(); !s.Enabled || s.Failures != 0 || s.LastSuccess != nil {
		t.Fatalf("test changed receiver health: %+v", s)
	}
	// A successful test must not reset an existing production failure episode.
	b.RuntimeWebhook.mu.Lock()
	b.RuntimeWebhook.state.Failures = 1
	b.RuntimeWebhook.state.Reason = "http_503"
	b.RuntimeWebhook.mu.Unlock()
	status.Store(204)
	_, _ = webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	if s := b.RuntimeWebhook.snapshot(); s.Failures != 1 || s.Reason != "http_503" || s.LastSuccess != nil {
		t.Fatalf("test reset receiver health: %+v", s)
	}
}

func TestRuntimeWebhookReviewSnapshotRedactsQuery(t *testing.T) {
	_, server, destination, receipts, logger := runtimeWebhookFixture(t, nil)
	configureWebhookHTTP(t, server, destination+"/receiver/%2F?token=fake-query-secret")
	for _, path := range []string{"/operator/v1/webhook", "/operator/v1/health"} {
		code, data := webhookOperatorRequest(t, server, "GET", path, "")
		if code != 200 || bytes.Contains(data, []byte("fake-query-secret")) || bytes.Contains(data, []byte("token=")) {
			t.Fatalf("query leaked in %s: %s", path, data)
		}
		if !bytes.Contains(data, []byte(destination+"/receiver/%2F")) {
			t.Fatalf("safe URL lost path: %s", data)
		}
	}
	_, _ = webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	if receiveWebhook(t, receipts).target != "/receiver/%2F?token=fake-query-secret" {
		t.Fatal("query removed from actual delivery")
	}
	if strings.Contains(logger.String(), "fake-query-secret") {
		t.Fatal("query leaked in log")
	}
}

func TestRuntimeWebhookReviewTransportReuseAndDeadAddress(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	withoutClientTimeouts(t, b.RuntimeWebhook)
	type dialCall struct {
		address string
		budget  time.Duration
		bounded bool
		err     error
	}
	dials := make(chan dialCall, 8)
	b.RuntimeWebhook.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("2606:4700:4700::1111")}, {IP: net.ParseIP("8.8.8.8")}}, nil
	}
	dial := b.RuntimeWebhook.dial
	b.RuntimeWebhook.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		deadline, ok := ctx.Deadline()
		call := dialCall{address: address, budget: time.Until(deadline), bounded: ok}
		if strings.HasPrefix(address, "[") {
			select {
			case <-ctx.Done():
				call.err = ctx.Err()
			case <-t.Context().Done(): // Cleanup must release a dial even if the budget regresses.
				call.err = t.Context().Err()
			}
			dials <- call
			return nil, call.err
		}
		dials <- call
		return dial(ctx, network, address)
	}
	configureWebhookHTTP(t, server, destination)
	for range 2 {
		_, _ = webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	}
	first, second := receiveWebhook(t, receipts), receiveWebhook(t, receipts)
	if len(dials) != 2 || first.remote != second.remote {
		t.Fatalf("transport not reused: %d dials, %s -> %s", len(dials), first.remote, second.remote)
	}
	dead, live := <-dials, <-dials
	if !strings.HasPrefix(dead.address, "[") || !dead.bounded || dead.budget > 300*time.Millisecond || dead.err != context.DeadlineExceeded || strings.HasPrefix(live.address, "[") || !live.bounded || live.budget <= 300*time.Millisecond {
		t.Fatalf("wrong fallback order or per-address deadline: dead=%+v live=%+v", dead, live)
	}
}

func TestRuntimeWebhookReviewQueueDeadlineDuringRequest(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	withoutClientTimeouts(t, b.RuntimeWebhook)
	created := controlledWebhookDeadlines(b.RuntimeWebhook)
	// The injected context expires by hand after the request, not by maxAge.
	b.RuntimeWebhook.options.FailureLimit = 1
	b.RuntimeWebhook.failureWindow = 0
	configureWebhookHTTP(t, server, destination)
	b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "queue deadline"))
	_ = receiveWebhook(t, receipts)
	expiry := receiveWebhookDeadline(t, created)
	expiry.finish(context.DeadlineExceeded)
	waitWebhookDrop(t, b.RuntimeWebhook)
	if expiry.Err() != context.DeadlineExceeded {
		t.Fatal("queue did not expire by deadline", expiry.Err())
	}
	if s := b.RuntimeWebhook.snapshot(); s.Failures != 0 || !s.Enabled || s.Reason != "" {
		t.Fatalf("queue deadline counted against receiver: %+v", s)
	}
}

func TestRuntimeWebhookReviewSharedPolicyEvaluatedOnce(t *testing.T) {
	for _, mode := range []string{"unconfigured", "both", "disabled"} {
		for _, reaction := range []bool{false, true} {
			t.Run(mode+"/"+strconv.FormatBool(reaction), func(t *testing.T) {
				b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
				lids := &markerBudgetLIDs{mockLIDStore: mockLIDStore{pnByLID: map[types.JID]types.JID{phoneLID: phonePN}}}
				b.Client = newTestClient(lids)
				b.Policy = b.runtimeChatPolicy(parseChatPolicy(phoneLID.String()))
				if mode != "unconfigured" {
					configureWebhookHTTP(t, server, destination)
				}
				if mode == "disabled" {
					b.RuntimeWebhook.mu.Lock()
					b.RuntimeWebhook.state.Enabled = false
					b.RuntimeWebhook.mu.Unlock()
				}
				if mode == "both" {
					legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
					defer legacy.Close()
					b.Webhook.enabled, b.Webhook.url = true, legacy.URL
				}
				msg := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "shared policy")
				if reaction {
					msg.Message = &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String("FAKE-TARGET")}, Text: proto.String("+1")}}
				}
				b.handleMessage(msg)
				want := int32(0)
				if mode != "unconfigured" {
					want = 1
				}
				if mode == "both" {
					_ = receiveWebhook(t, receipts)
				}
				if got := lids.lookups.Load(); got != want {
					t.Fatalf("policy lookups=%d want=%d", got, want)
				}
			})
		}
	}
}

func TestRuntimeWebhookReviewKeepAliveDiscardsBoundedBody(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ignored receiver response"))
	})
	configureWebhookHTTP(t, server, destination)
	for range 2 {
		_, _ = webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	}
	first, second := receiveWebhook(t, receipts), receiveWebhook(t, receipts)
	if first.remote != second.remote {
		t.Fatal("nonempty response prevented connection reuse")
	}
	// A pooled socket must not bypass the next complete DNS-answer check.
	b.RuntimeWebhook.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
	}
	code, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
	if code != 200 || !bytes.Contains(body, []byte(`"reason":"receiver_refused"`)) {
		t.Fatalf("pooled socket bypassed DNS: %s", body)
	}
	select {
	case <-receipts:
		t.Fatal("forbidden DNS reached pooled receiver")
	default:
	}
}

func TestRuntimeWebhookReviewReenableKeepsAdmissionAuthorization(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	configureWebhookHTTP(t, server, destination)
	rw := b.RuntimeWebhook
	rw.mu.Lock()
	rw.state.Enabled = false
	started, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		// The message was denied before the operator re-enabled delivery.
		rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text", Text: "denied before reenable"}, false)
	}()
	<-started
	rw.state.Enabled = true
	rw.mu.Unlock()
	select {
	case <-done:
	case <-time.After(webhookSettle):
		t.Fatal("admission blocked")
	}
	rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text", Text: "authorized FIFO barrier"}, true)
	var event runtimeWebhookEvent
	if err := json.Unmarshal(receiveWebhook(t, receipts).body, &event); err != nil {
		t.Fatal(err)
	}
	if event.Text != "authorized FIFO barrier" {
		t.Fatal("reenable bypassed message authorization")
	}
}

func TestRuntimeWebhookReviewDisableCountsQueuedDrops(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	b, server, destination, _, _ := runtimeWebhookFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(400)
	})
	b.RuntimeWebhook.options.FailureLimit = 1
	b.RuntimeWebhook.failureWindow = 0
	configureWebhookHTTP(t, server, destination)
	b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	<-started
	for range 10 {
		b.RuntimeWebhook.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	}
	close(release)
	waitWebhookDrop(t, b.RuntimeWebhook)
	if s := b.RuntimeWebhook.snapshot(); s.Enabled || s.Failures != 1 || s.Dropped != 11 || s.Queued != 0 {
		t.Fatalf("queued discards not observed: %+v", s)
	}
}

func TestRuntimeWebhookRound2ConnectBudget(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(strconv.FormatBool(fallback), func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
			rw := b.RuntimeWebhook
			withoutClientTimeouts(t, rw)
			type dialCall struct {
				address string
				budget  time.Duration
				bounded bool
				err     error
			}
			dials := make(chan dialCall, 8)
			if fallback {
				rw.lookup = func(context.Context, string) ([]net.IPAddr, error) {
					return []net.IPAddr{{IP: net.ParseIP("2606:4700:4700::1111")}, {IP: net.ParseIP("8.8.8.8")}}, nil
				}
			}
			dial := rw.dial
			rw.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				deadline, ok := ctx.Deadline()
				call := dialCall{address: address, budget: time.Until(deadline), bounded: ok}
				if strings.HasPrefix(address, "[") {
					select {
					case <-ctx.Done():
						call.err = ctx.Err()
					case <-t.Context().Done():
						call.err = t.Context().Err()
					}
					dials <- call
					return nil, call.err
				}
				dials <- call
				return dial(ctx, network, address)
			}
			configureWebhookHTTP(t, server, destination)
			_, body := webhookOperatorRequest(t, server, "POST", "/operator/v1/webhook/test", "")
			if !bytes.Contains(body, []byte(`"delivered":true`)) {
				t.Fatalf("sole/last address refused: %s", body)
			}
			if !verifyWebhookReceipt(receiveWebhook(t, receipts), time.Now()) {
				t.Fatal("signature failed")
			}
			want := 1
			if fallback {
				want++
			}
			if len(dials) != want {
				t.Fatal("unexpected dial sequence length", len(dials), want)
			}
			if fallback {
				dead := <-dials
				if !strings.HasPrefix(dead.address, "[") || !dead.bounded || dead.budget > 300*time.Millisecond || dead.err != context.DeadlineExceeded {
					t.Fatalf("first address did not get its fallback budget: %+v", dead)
				}
			}
			last := <-dials
			if strings.HasPrefix(last.address, "[") || !last.bounded || last.budget <= 300*time.Millisecond {
				t.Fatalf("sole/last address was capped at the fallback slice: %+v", last)
			}
		})
	}
}

func TestRuntimeWebhookRound2FailureBeforeBackoffExpiry(t *testing.T) {
	var status atomic.Int32
	status.Store(503)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
	rw := b.RuntimeWebhook
	withoutClientTimeouts(t, rw)
	created := controlledWebhookDeadlines(rw)
	rw.backoff = time.Hour // Expiry is triggered by hand after the failed attempt.
	rw.options.FailureLimit = 2
	rw.failureWindow = 0
	configureWebhookHTTP(t, server, destination)
	for n := uint64(1); n <= 2; n++ {
		rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
		_ = receiveWebhook(t, receipts)
		expiry := receiveWebhookDeadline(t, created)
		// Acquiring the attempt gate proves that the 503 has been classified.
		// Expire during the deliberately unreachable backoff, not during setup.
		select {
		case rw.generation.delivery <- struct{}{}:
		case <-time.After(webhookSettle):
			t.Fatal("first failed attempt did not finish")
		}
		expiry.finish(context.DeadlineExceeded)
		<-rw.generation.delivery
		deadline := time.Now().Add(webhookSettle)
		for rw.dropped.Load() < n && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if s := rw.snapshot(); s.Failures != int(n) || s.Reason != "http_503" || s.Enabled != (n < 2) {
			t.Fatalf("real failure lost during age expiry: %+v", s)
		}
	}
	if rw.failures.Load() != 2 {
		t.Fatal("failed-event counter lost expired failures")
	}
}

func TestRuntimeWebhookRound2AcknowledgedSuccess(t *testing.T) {
	for _, change := range []bool{false, true} {
		t.Run(strconv.FormatBool(change), func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
			configureWebhookHTTP(t, server, destination)
			rw := b.RuntimeWebhook
			g := rw.generation
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			transport := g.client.Transport
			g.client.Transport = mcpTestTransport(func(r *http.Request) (*http.Response, error) {
				response, err := transport.RoundTrip(r)
				if err == nil {
					// The real TLS receiver has already acknowledged the request.
					if change {
						configureWebhookHTTP(t, server, destination)
					} else {
						cancel()
					}
				}
				return response, err
			})
			response := httptest.NewRecorder()
			b.handleRuntimeWebhookTest(response, httptest.NewRequest("POST", "/operator/v1/webhook/test", nil).WithContext(ctx))
			if !bytes.Contains(response.Body.Bytes(), []byte(`"delivered":true`)) || rw.deliveries.Load() != 1 || rw.dropped.Load() != 0 {
				t.Fatalf("acknowledgement lost: %s", response.Body.String())
			}
			_ = receiveWebhook(t, receipts)
			if rw.snapshot().LastSuccess != nil {
				t.Fatal("synthetic success changed production state")
			}
		})
	}
}

func TestRuntimeWebhookRound2PolicyAndDropLogRate(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(disabled), func(t *testing.T) {
			b, server, destination, _, logger := runtimeWebhookFixture(t, nil)
			if disabled {
				b.ForwardSelf = false
			}
			configureWebhookHTTP(t, server, destination)
			rw := b.RuntimeWebhook
			g := rw.generation
			g.delivery <- struct{}{}
			defer func() { <-g.delivery }()
			if disabled {
				rw.mu.Lock()
				rw.state.Enabled = false
				rw.mu.Unlock()
			} else {
				rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
				deadline := time.Now().Add(webhookSettle)
				for len(g.queue) != 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if len(g.queue) != 0 {
					t.Fatal("worker did not dequeue first delivery")
				}
				for range 256 {
					rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
				}
			}
			for range 100 {
				rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, false)
			}
			if rw.dropped.Load() != 0 || strings.Contains(logger.String(), "Runtime webhook discarded") {
				t.Fatal("policy-withheld events counted or logged as loss")
			}
			remaining := 100
			if disabled {
				b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, true, "self withheld"))
				if rw.dropped.Load() != 0 {
					t.Fatal("disabled ingress bypassed self policy")
				}
				b.handleMessage(buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "allowed disabled ingress"))
				if rw.dropped.Load() != 1 {
					t.Fatal("policy-eligible disabled ingress was not counted")
				}
				remaining = 99
			}
			for range remaining {
				rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
			}
			if rw.dropped.Load() != 100 || strings.Count(logger.String(), "Runtime webhook discarded") != 1 {
				t.Fatalf("loss logging is unbounded: drops=%d logs=%s", rw.dropped.Load(), logger.String())
			}
			// Advance the interval without sleeping: the next line must include
			// the 99 suppressed losses and this new one.
			rw.mu.Lock()
			rw.lastDropLog = time.Now().Add(-time.Minute)
			rw.mu.Unlock()
			rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
			if rw.dropped.Load() != 101 || strings.Count(logger.String(), "Runtime webhook discarded") != 2 || !strings.Contains(logger.String(), "discarded 100 event(s)") {
				t.Fatal("interval log lost the suppressed count")
			}
			rw.remove()
			if !disabled {
				deadline := time.Now().Add(webhookSettle)
				for rw.dropped.Load() < 358 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if rw.dropped.Load() != 358 {
					t.Fatal("retired queue did not settle")
				}
			}
		})
	}
}

func TestRuntimeWebhookRound2ConfigurationCountsAbandoned(t *testing.T) {
	for _, method := range []string{"PUT", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			b, server, destination, receipts, logger := runtimeWebhookFixture(t, nil, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
			withoutClientTimeouts(t, b.RuntimeWebhook)
			configureWebhookHTTP(t, server, destination)
			rw := b.RuntimeWebhook
			rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
			_ = receiveWebhook(t, receipts)
			for range 10 {
				rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
			}
			if method == "PUT" {
				configureWebhookHTTP(t, server, destination)
			} else {
				if code, _ := webhookOperatorRequest(t, server, method, "/operator/v1/webhook", ""); code != 204 {
					t.Fatalf("delete=%d", code)
				}
			}
			// The eleventh loss is the in-flight delivery. With the client's
			// own timeouts out of reach, only the reconfiguration ends it.
			deadline := time.Now().Add(webhookSettle)
			for rw.dropped.Load() < 11 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if rw.dropped.Load() != 11 || rw.failures.Load() != 0 || !strings.Contains(logger.String(), "configuration_changed") {
				t.Fatalf("abandoned events lost: drops=%d failures=%d logs=%s", rw.dropped.Load(), rw.failures.Load(), logger.String())
			}
		})
	}
}

func TestRuntimeWebhookRound2ReactionForwardLog(t *testing.T) {
	for _, reaction := range []bool{false, true} {
		t.Run(strconv.FormatBool(reaction), func(t *testing.T) {
			b, server, destination, receipts, logger := runtimeWebhookFixture(t, nil)
			configureWebhookHTTP(t, server, destination)
			msg := buildTextMessage(phonePN, phonePN, types.EmptyJID, types.EmptyJID, false, "forwarded text")
			if reaction {
				msg = buildReactionMessage(phonePN, phonePN, false, "FAKE-TARGET", "+1")
			}
			b.handleMessage(msg)
			_ = receiveWebhook(t, receipts)
			if strings.Contains(logger.String(), "not forwarded") {
				t.Fatalf("forwarded event logged as withheld: %s", logger.String())
			}
		})
	}
}

func TestRuntimeWebhookRound2RetiredWorkerOwnsLogger(t *testing.T) {
	b, server, destination, _, logger := runtimeWebhookFixture(t, nil)
	configureWebhookHTTP(t, server, destination)
	rw := b.RuntimeWebhook
	started, release := make(chan struct{}), make(chan struct{})
	rw.lookup = func(context.Context, string) ([]net.IPAddr, error) {
		close(started)
		<-release
		return nil, errors.New("synthetic cancelled lookup")
	}
	rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	<-started
	rw.remove()
	// The retired worker resumes after cleanup changes the sanctioned global.
	nextLogger := installRecordingLogger(t)
	close(release)
	deadline := time.Now().Add(webhookSettle)
	for !strings.Contains(logger.String(), "configuration_changed") && !strings.Contains(nextLogger.String(), "configuration_changed") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if rw.dropped.Load() != 1 || !strings.Contains(logger.String(), "configuration_changed") || strings.Contains(nextLogger.String(), "Runtime webhook discarded") {
		t.Fatal("retired worker used another instance's logger")
	}
}

// Tests queue directly into the current generation, bypassing admission.
func (w *runtimeWebhook) enqueue(event runtimeWebhookEvent, allowed bool) {
	if w != nil && allowed {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.enqueueLocked(w.generation, event)
	}
}

func configureConnectionWebhook(t *testing.T, server *httptest.Server, destination string, fields map[string]any) {
	t.Helper()
	body := map[string]any{"events": []string{"message.received", "connection.changed"}}
	maps.Copy(body, fields)
	if code, data := configureWebhookFields(t, server, destination, body); code != 200 {
		t.Fatalf("configure=%d %s", code, data)
	}
}

func receiveConnectionState(t *testing.T, receipts <-chan signedWebhookReceipt, state string) {
	t.Helper()
	if r := receiveWebhook(t, receipts); !verifyWebhookReceipt(r, time.Now()) || !bytes.Contains(r.body, []byte(`"event":"connection.changed"`)) || !bytes.Contains(r.body, []byte(`"state":"`+state+`"`)) {
		t.Fatalf("want signed %s: %s", state, r.body)
	}
}

func TestRuntimeWebhookConnectionCurrentStateOnSubscribe(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	// An unpaired bridge announces pairing_required before any runtime configuration exists.
	b.notifyConnection("pairing_required", "unpaired", true, false)
	configureWebhookHTTP(t, server, destination)
	webhookBarrier(t, b, receipts)
	configureConnectionWebhook(t, server, destination, nil)
	receiveConnectionState(t, receipts, "pairing_required")
	// Without the legacy sender, an immediate event creates no legacy delivery order.
	b.notifyConnection("connected", "authenticated", true, false)
	receiveConnectionState(t, receipts, "connected")
	if b.connectionEvents.Wait(); b.connectionDeliveryDone != nil {
		t.Fatal("legacy delivery ordering created without the legacy sender")
	}
	// Same receiver and selection (a secret rotation): no replayed state.
	configureConnectionWebhook(t, server, destination, map[string]any{"secret": fakeWebhookSecret + "-rotated"})
	webhookBarrier(t, b, receipts)
}

func TestRuntimeWebhookUnsubscribedDisconnectKeepsDebounce(t *testing.T) {
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	b.notifyConnection("connected", "authenticated", true, false)
	entered := make(chan struct{})
	b.connectionEventWait = func(ctx context.Context, _ time.Duration) bool { close(entered); <-ctx.Done(); return false }
	b.notifyConnection("disconnected", "transport_lost", false, false)
	<-entered
	configureConnectionWebhook(t, server, destination, nil)
	receiveConnectionState(t, receipts, "connected")
	b.notifyConnection("connected", "authenticated", true, false)
	b.connectionEvents.Wait()
	webhookBarrier(t, b, receipts)
}

func TestRuntimeWebhookConnectionDeploymentFloor(t *testing.T) {
	for _, deploy := range []string{"", "true", "false", "off"} {
		for _, event := range []string{"connection.changed", "storage.warning"} {
			b, server, destination, _, _ := runtimeWebhookFixture(t, nil)
			getenv := func(name string) string { return map[string]string{webhookForwardConnectionEnv: deploy}[name] }
			switches, err := parseBridgeSwitches(getenv)
			if err != nil {
				t.Fatal(err)
			}
			options, err := parseRuntimeWebhookOptions(getenv, switches)
			if err != nil {
				t.Fatal(err)
			}
			b.RuntimeWebhook.options.DeniedConnection = options.DeniedConnection
			code, data := configureWebhookFields(t, server, destination, map[string]any{"events": []string{event}})
			if denied := event == "connection.changed" && (deploy == "false" || deploy == "off"); denied != (code == 400) || denied && !bytes.Contains(data, []byte(webhookForwardConnectionEnv)) {
				t.Fatalf("deploy=%q: %d %s", deploy, code, data)
			}
		}
	}
}

func TestRuntimeWebhookWithheldLogNamesOrigin(t *testing.T) {
	channel := types.NewJID("fakechannelwithheld", types.NewsletterServer)
	for fields, want := range map[*bool]string{proto.Bool(false): "receiver filter forward_channels=false", nil: "deployment WEBHOOK_FORWARD_CHANNELS=false"} {
		b, server, destination, receipts, logger := runtimeWebhookFixture(t, nil)
		b.Webhook.enabled, b.ForwardChannels = true, false
		body := map[string]any{"events": []string{"message.received"}}
		if fields != nil {
			body["forward_channels"] = *fields
		}
		configureConnectionWebhook(t, server, destination, body)
		b.handleMessage(buildTextMessage(channel, phonePN, types.EmptyJID, types.EmptyJID, false, "withheld channel post"))
		webhookBarrier(t, b, receipts)
		logs := logger.String()
		if !strings.Contains(logs, "legacy webhook: deployment WEBHOOK_FORWARD_CHANNELS=false; runtime webhook: "+want) || strings.Contains(logs, channel.User) || strings.Contains(logs, "test-msg-001") {
			t.Fatalf("withheld log (%s): %s", want, logs)
		}
	}
}

func TestRuntimeWebhookAdmissionBoundToGeneration(t *testing.T) {
	b, server, destination, receipts, logger := runtimeWebhookFixture(t, nil)
	channel := types.NewJID("fakechannelwithheld", types.NewsletterServer)
	configureConnectionWebhook(t, server, destination, map[string]any{"forward_channels": true})
	legacy, admitted := b.messageWebhookAllowed(b.Policy.once(), channel, false)
	configureConnectionWebhook(t, server, destination, map[string]any{"forward_channels": false})
	dropped := b.RuntimeWebhook.dropped.Load()
	b.queueRuntimeMessage(admitted, runtimeWebhookEvent{MessageID: "FAKE-ID", Chat: channel.String(), Text: "admitted by the replaced receiver"})
	webhookBarrier(t, b, receipts)
	if legacy || admitted == nil || b.RuntimeWebhook.dropped.Load() != dropped+1 || !strings.Contains(logger.String(), "configuration_changed") {
		t.Fatalf("stale admission: legacy=%t admitted=%v logs=%s", legacy, admitted != nil, logger.String())
	}
}

func TestRuntimeWebhookStorageWarningsSubscriptionsAndSignatures(t *testing.T) {
	for _, subscribed := range []bool{false, true} {
		t.Run(strconv.FormatBool(subscribed), func(t *testing.T) {
			storeInScratch(t)
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
			if err := b.StoreRoot.WriteFile("warning-fixture", []byte("fake archive bytes"), 0600); err != nil {
				t.Fatal(err)
			}
			b.Webhook.enabled = false
			selected := []string{"message.received", "connection.changed"}
			if subscribed {
				selected = append(selected, "storage.warning")
			}
			if code, data := configureWebhookFields(t, server, destination, map[string]any{"events": selected}); code != 200 {
				t.Fatalf("configure=%d %s", code, data)
			}
			b.HistoryLimits.WarnBytes = 1
			for _, warning := range []struct {
				kind, state string
				emit        func()
			}{
				{"store", "above_threshold", func() { b.archiveStats(time.Now()) }},
				{"media_quota", "warning", func() { b.observeMediaQuota(100, 80) }},
				{"media_quota", "full", func() { b.observeMediaQuota(100, 100) }},
			} {
				warning.emit()
				if !subscribed {
					webhookBarrier(t, b, receipts)
					continue
				}
				r := receiveWebhook(t, receipts)
				if !verifyWebhookReceipt(r, time.Now()) || r.header.Get("X-Bridge-Token") != "" {
					t.Fatal("storage signature failed or bridge token escaped")
				}
				var fields map[string]any
				if err := json.Unmarshal(r.body, &fields); err != nil {
					t.Fatal(err)
				}
				if len(fields) != 5 || fields["event"] != "storage.warning" || fields["type"] != warning.kind || fields["state"] != warning.state || fields["event_id"] != r.header.Get("X-Example-Id") {
					t.Fatalf("unsafe storage payload=%s", r.body)
				}
				var at time.Time
				if err := json.Unmarshal([]byte(strconv.Quote(fields["at"].(string))), &at); err != nil || at.IsZero() || at.Location() != time.UTC {
					t.Fatalf("storage timestamp=%v %v", at, err)
				}
				// Staying at the same threshold never emits another warning.
				warning.emit()
				webhookBarrier(t, b, receipts)
			}
		})
	}
}

type warningTestStorage struct {
	localMediaStorage
	usage func(context.Context) (mediaCacheUsage, error)
}

func (s warningTestStorage) Backend() string                                    { return "s3" }
func (s warningTestStorage) Usage(ctx context.Context) (mediaCacheUsage, error) { return s.usage(ctx) }

func TestRuntimeStorageReplayAndIndependentSubscription(t *testing.T) {
	storeInScratch(t)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	b.RuntimeWebhook.options.DeniedConnection = true
	if err := b.StoreRoot.WriteFile("warning-fixture", []byte("fake archive bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	b.HistoryLimits.WarnBytes = 1
	b.archiveStats(time.Now())
	b.observeMediaQuota(100, 80) // Crossings before the receiver exists.
	if code, data := configureWebhookFields(t, server, destination, map[string]any{"events": []string{"message.received", "storage.warning"}}); code != 200 {
		t.Fatalf("storage floor: %d %s", code, data)
	}
	seen := map[string]bool{}
	for range 2 {
		r := receiveWebhook(t, receipts)
		var payload storageWarningPayload
		if err := json.Unmarshal(r.body, &payload); err != nil {
			t.Fatal(err)
		}
		if !verifyWebhookReceipt(r, time.Now()) {
			t.Fatal("unsigned current warning")
		}
		seen[payload.Type] = true
	}
	if !seen["store"] || !seen["media_quota"] {
		t.Fatalf("current warnings not replayed: %v", seen)
	}
	b.observeMediaQuota(100, 0)
	b.HistoryLimits.WarnBytes = 0
	b.archiveStats(time.Now())
	configureConnectionWebhook(t, server, destination, map[string]any{"events": []string{"message.received", "storage.warning"}})
	webhookBarrier(t, b, receipts) // A cleared warning must not be replayed.
}

func TestRuntimeStorageUsageFailureKeepsLastWarning(t *testing.T) {
	storeInScratch(t)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	b.MediaQuotaBytes = 100
	var unavailable atomic.Bool
	b.MediaStorage = warningTestStorage{usage: func(context.Context) (mediaCacheUsage, error) {
		if unavailable.Load() {
			return mediaCacheUsage{}, errors.New("fake usage failure")
		}
		return mediaCacheUsage{Bytes: 80}, nil
	}}
	configureConnectionWebhook(t, server, destination, map[string]any{"events": []string{"message.received", "storage.warning"}})
	b.healthStatus()
	if r := receiveWebhook(t, receipts); !verifyWebhookReceipt(r, time.Now()) {
		t.Fatal("unsigned warning")
	}
	unavailable.Store(true)
	if b.healthStatus()["media_quota_warning"] != true {
		t.Fatal("usage failure cleared warning")
	}
	b.renderMetrics()
	if b.mediaQuotaWarningState.Load() != 1 {
		t.Fatal("metrics cleared warning on usage failure")
	}
	unavailable.Store(false)
	b.healthStatus()
	b.renderMetrics()
	webhookBarrier(t, b, receipts) // Recovery at the same usage emits no duplicate.
}

func TestRuntimeStorageFailureLimitAndMetricsCoverLifecycle(t *testing.T) {
	var status atomic.Int32
	status.Store(400)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
	b.RuntimeWebhook.options.FailureLimit = 1
	b.RuntimeWebhook.failureWindow = 0
	configureConnectionWebhook(t, server, destination, map[string]any{"events": []string{"storage.warning"}})
	b.observeMediaQuota(100, 80)
	receiveWebhook(t, receipts)
	waitWebhookDrop(t, b.RuntimeWebhook)
	if s := b.RuntimeWebhook.snapshot(); s.Enabled || s.Failures != 1 {
		t.Fatalf("storage not counted: %+v", s)
	}
	metrics := b.renderMetrics()
	if !strings.Contains(metrics, "Runtime subscribed events") || !strings.Contains(metrics, "whatsapp_bridge_runtime_webhook_failures_total 1") {
		t.Fatal("metrics misdescribe or omit lifecycle failures")
	}
}

func TestRuntimeStorageBackgroundTickWithoutPolling(t *testing.T) {
	storeInScratch(t)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil)
	b.HistoryLimits.WarnBytes = 1000
	b.MediaQuotaBytes = 100
	var used atomic.Int64
	measured := make(chan struct{}, 2)
	b.MediaStorage = warningTestStorage{usage: func(context.Context) (mediaCacheUsage, error) {
		value := used.Load()
		measured <- struct{}{}
		return mediaCacheUsage{Bytes: value}, nil
	}}
	ticks := make(chan time.Time)
	b.storageWarningTicks = ticks
	configureConnectionWebhook(t, server, destination, map[string]any{"events": []string{"storage.warning"}})
	b.startStorageWarnings()
	select {
	case <-measured:
	case <-time.After(webhookSettle):
		t.Fatal("startup warning sample absent")
	}
	if err := b.StoreRoot.WriteFile("warning-fixture", bytes.Repeat([]byte("x"), 2000), 0600); err != nil {
		t.Fatal(err)
	}
	used.Store(80)
	b.storeStats.mu.Lock()
	firstTick := b.storeStats.measuredAt.Add(storeUsageTTL)
	b.storeStats.mu.Unlock()
	select {
	case ticks <- firstTick:
	case <-time.After(webhookSettle):
		t.Fatal("background tick not consumed")
	}
	seen := map[string]bool{}
	for range 2 {
		r := receiveWebhook(t, receipts)
		var payload storageWarningPayload
		if err := json.Unmarshal(r.body, &payload); err != nil {
			t.Fatal(err)
		}
		if !verifyWebhookReceipt(r, time.Now()) {
			t.Fatal("unsigned background warning")
		}
		seen[payload.Type] = true
	}
	if !seen["store"] || !seen["media_quota"] {
		t.Fatalf("background warnings=%v", seen)
	}
}

func TestRuntimeStorageSamplerStopsBeforeStoreClose(t *testing.T) {
	storeInScratch(t)
	b, _, _, _, _ := runtimeWebhookFixture(t, nil)
	b.MediaQuotaBytes = 100
	entered := make(chan struct{})
	b.MediaStorage = warningTestStorage{usage: func(ctx context.Context) (mediaCacheUsage, error) {
		close(entered)
		<-ctx.Done()
		return mediaCacheUsage{}, ctx.Err()
	}}
	b.startStorageWarnings()
	select {
	case <-entered:
	case <-time.After(webhookSettle):
		t.Fatal("sampler did not start")
	}
	b.Shutdown(time.Second)
	done := make(chan struct{})
	go func() { b.storageWarningLoop.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(webhookSettle):
		t.Fatal("sampler survived shutdown")
	}
	b.startStorageWarnings() // Shutdown seals admission: this must be a no-op.
}
