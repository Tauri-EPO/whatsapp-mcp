package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types/events"
)

func connectionTestReceiver(t *testing.T) (*Bridge, <-chan connectionPayload) {
	t.Helper()
	posts := make(chan connectionPayload, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Bridge-Token") != "test-token-0123456789abcdef" {
			t.Error("missing existing webhook credential")
		}
		var p connectionPayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		posts <- p
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger())
	b.Webhook = &webhookSender{client: server.Client(), url: server.URL, enabled: true, token: "test-token-0123456789abcdef", failures: &b.metrics.webhookFailures}
	b.ForwardConnection = true
	return b, posts
}

func TestConnectionWebhookDebouncesBriefDisconnectAndPublishesLongGap(t *testing.T) {
	b, posts := connectionTestReceiver(t)
	var connected atomic.Bool
	connected.Store(true)
	b.Connected = connected.Load
	ch := make(chan bool, 1)
	b.handleEvent(&events.Connected{}, ch)
	b.connectionEvents.Wait()
	if p := <-posts; p.State != "connected" || p.Type != "connection" {
		t.Fatalf("payload=%+v", p)
	}
	entered := make(chan struct{}, 2)
	fire := make(chan struct{})
	b.connectionEventWait = func(ctx context.Context, d time.Duration) bool {
		if d != 5*time.Second {
			t.Errorf("default debounce=%v", d)
		}
		entered <- struct{}{}
		select {
		case <-fire:
			return true
		case <-ctx.Done():
			return false
		}
	}
	connected.Store(false)
	b.handleEvent(&events.Disconnected{}, ch)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect did not enter the debounce")
	}
	connected.Store(true)
	b.handleEvent(&events.Connected{}, ch)
	b.connectionEvents.Wait()
	if len(posts) != 0 {
		t.Fatal("brief gap emitted a POST")
	}
	connected.Store(false)
	b.handleEvent(&events.Disconnected{}, ch)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("second disconnect did not enter the debounce")
	}
	close(fire)
	b.connectionEvents.Wait()
	if len(posts) != 1 {
		t.Fatalf("long gap POST count=%d", len(posts))
	}
	if p := <-posts; p.State != "disconnected" {
		t.Fatalf("payload=%+v", p)
	}
}

func TestConnectionLogoutStaysAliveAndCarriesClassifiedProblem(t *testing.T) {
	b, posts := connectionTestReceiver(t)
	b.Exit = func(string, int) { t.Error("phone unlink must stay alive") }
	b.handleEvent(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut}, make(chan bool, 1))
	p := <-posts
	if p.State != "logged_out" || p.Problem == nil || p.Problem.Kind != "unlinked" || p.Problem.Code != 401 {
		t.Fatalf("payload=%+v", p)
	}
}

func TestConnectionWebhooksAreOptInAndContainOnlySafePasskeyState(t *testing.T) {
	b, posts := connectionTestReceiver(t)
	b.ForwardConnection = false
	b.notifyConnection("connected", "authenticated", true, false)
	b.connectionEvents.Wait()
	if len(posts) != 0 {
		t.Fatal("disabled connection webhook sent")
	}
	b.ForwardConnection = true
	b.setPairingState("passkey_required")
	b.connectionEvents.Wait()
	p := <-posts
	if p.State != "pairing_required" || p.PairingState != "passkey_required" || p.Problem != nil {
		t.Fatalf("payload=%+v", p)
	}
	var body map[string]any
	data, _ := json.Marshal(p)
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatal(err)
	}
	for key := range body {
		switch key {
		case "type", "state", "reason", "at", "pairing_state":
		default:
			t.Fatalf("unexpected potentially sensitive field %s", key)
		}
	}
}

func TestForcedConnectionLossReachesWebhook(t *testing.T) {
	for _, event := range []any{&events.KeepAliveTimeout{LastSuccess: time.Now().Add(-4 * time.Minute)}, &events.StreamReplaced{}} {
		b, posts := connectionTestReceiver(t)
		b.Connected = func() bool { return true }
		b.connectionEventWait = func(context.Context, time.Duration) bool { return true }
		b.handleEvent(&events.Connected{}, make(chan bool, 1))
		b.connectionEvents.Wait()
		<-posts
		b.handleEvent(event, make(chan bool, 1))
		b.connectionEvents.Wait()
		if len(posts) != 1 {
			t.Fatal("forced connection loss did not post its transition")
		}
		if p := <-posts; p.State != "disconnected" {
			t.Fatalf("forced loss payload=%+v", p)
		}
		b.handleEvent(&events.Connected{}, make(chan bool, 1))
		b.connectionEvents.Wait()
		if len(posts) != 1 {
			t.Fatal("recovery after forced loss was suppressed")
		}
		if p := <-posts; p.State != "connected" {
			t.Fatalf("recovery payload=%+v", p)
		}
	}
}

func TestConnectionWebhookDeliveryKeepsTransitionOrder(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprint(terminal), func(t *testing.T) {
			firstStarted := make(chan struct{})
			release := make(chan struct{})
			laterStarted := make(chan struct{}, 1)
			posts := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var p connectionPayload
				if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
					t.Error(err)
					return
				}
				if p.State == "disconnected" {
					close(firstStarted)
					<-release
				} else {
					laterStarted <- struct{}{}
				}
				posts <- p.State
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), testLogger())
			b.Webhook = &webhookSender{client: server.Client(), url: server.URL, enabled: true, failures: &b.metrics.webhookFailures}
			b.ForwardConnection = true
			b.connectionEventWait = func(context.Context, time.Duration) bool { return true }
			b.notifyConnection("disconnected", "transport_lost", false, false)
			<-firstStarted
			done := make(chan struct{})
			go func() {
				state := "connected"
				if terminal {
					state = "logged_out"
				}
				b.notifyConnection(state, "test", true, terminal)
				close(done)
			}()
			select {
			case <-laterStarted:
				t.Error("newer transition overtook the pending disconnect")
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			<-done
			b.connectionEvents.Wait()
			if state := <-posts; state != "disconnected" {
				t.Fatalf("first delivered state=%s", state)
			}
			if state := <-posts; terminal && state != "logged_out" || !terminal && state != "connected" {
				t.Fatalf("last delivered state=%s", state)
			}
		})
	}
}

func TestSharedPairingControllerPublishesSuccessWebhook(t *testing.T) {
	b, posts := connectionTestReceiver(t)
	fake := newFakeOperatorClient()
	fake.items <- whatsmeow.QRChannelItem{Event: "code", Code: "FAKE-SUCCESS-QR", Timeout: time.Minute}
	fake.items <- whatsmeow.QRChannelItem{Event: "success"}
	p := newOperatorPairing(b.ctx, b, fake, nil, func() bool { return false }, b.Connected, io.Discard, make(chan bool, 1))
	b.operatorPairing = p
	p.start()
	select {
	case payload := <-posts:
		if payload.State != "paired" || payload.Reason != "pairing_succeeded" || payload.PairingState != "" {
			t.Fatalf("pairing webhook=%+v", payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("successful pairing did not publish paired")
	}
	// The observer validates the generation and de-duplicates repeated success.
	state := p.snapshot()
	p.observe(state.Generation-1, whatsmeow.QRChannelItem{Event: "success"})
	p.observe(state.Generation, whatsmeow.QRChannelItem{Event: "success"})
	b.connectionEvents.Wait()
	if len(posts) != 0 {
		t.Fatal("duplicate or stale success posted another paired event")
	}
	b.cancel()
	<-p.done
}

func TestStaleConnectedEventIgnoredWhenSocketClosed(t *testing.T) {
	t.Run("late connected after disconnect keeps problem, pairing and triggers reconnect", func(t *testing.T) {
		b, posts := connectionTestReceiver(t)
		rec := installRecordingLogger(t)
		b.Log = rec
		var connected atomic.Bool
		b.Connected = connected.Load
		reconnect := make(chan bool, 1)
		b.installClient(b.Client, false, reconnect)

		p := newOperatorPairing(b.ctx, b, newFakeOperatorClient(), nil, b.isPaired, b.Connected, io.Discard, reconnect)
		p.state.State = "awaiting_qr"
		p.state.QR = &operatorQR{Payload: "FAKE-QR", Sequence: 1, ExpiresAt: time.Now().Add(time.Minute)}
		b.operatorPairing = p

		var labelSyncCalls atomic.Int32
		b.LabelResync = func(context.Context) error {
			labelSyncCalls.Add(1)
			return nil
		}
		b.recordConnectionProblem(503, 0, 0)

		entered := make(chan struct{}, 1)
		fire := make(chan struct{})
		b.connectionEventWait = func(ctx context.Context, _ time.Duration) bool {
			entered <- struct{}{}
			select {
			case <-fire:
				return true
			case <-ctx.Done():
				return false
			}
		}

		b.handleClientEvent(b.currentClient(), &events.Disconnected{}, reconnect)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("disconnect did not enter debounce")
		}
		select {
		case <-reconnect:
		default:
			t.Fatal("disconnect did not signal reconnect")
		}

		b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
		select {
		case <-reconnect:
		default:
			t.Fatal("stale Connected did not signal reconnect")
		}
		if b.isPaired() {
			t.Fatal("stale Connected flipped runtimePaired")
		}
		if problem, _ := b.connectionSnapshot(); problem == nil || problem.Kind != "server_error" || problem.Code != 503 {
			t.Fatalf("stale Connected altered connectionProblem: %+v", problem)
		}
		if state := p.snapshot(); state.State != "awaiting_qr" || state.QR == nil || state.QR.Payload != "FAKE-QR" {
			t.Fatalf("stale Connected invalidated operatorPairing: %+v", state)
		}
		if labelSyncCalls.Load() != 0 {
			t.Fatalf("stale Connected started label sync %d times", labelSyncCalls.Load())
		}
		if !strings.Contains(rec.String(), "Ignoring stale Connected event") || strings.Contains(rec.String(), "Successfully connected") {
			t.Fatalf("unexpected log output: %s", rec.String())
		}

		close(fire)
		b.connectionEvents.Wait()
		if len(posts) != 1 {
			t.Fatalf("post count = %d, want 1", len(posts))
		}
		if payload := <-posts; payload.State != "disconnected" {
			t.Fatalf("webhook payload = %+v, want disconnected", payload)
		}

		b.handleEvent(&events.Connected{}, reconnect)
		select {
		case <-reconnect:
		default:
			t.Fatal("direct stale handleEvent did not signal reconnect")
		}
		reconnect <- true
		done := make(chan struct{})
		go func() { b.handleEvent(&events.Connected{}, reconnect); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stale Connected blocked on full reconnect channel")
		}
		<-reconnect

		p.connectionEvent(&events.Connected{})
		if state := p.snapshot(); state.State != "awaiting_qr" || state.QR == nil {
			t.Fatalf("direct stale connectionEvent invalidated operatorPairing: %+v", state)
		}
	})

	t.Run("stale connected wakes reconnectLoop", func(t *testing.T) {
		b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
		var connected atomic.Bool
		b.Connected = connected.Load
		b.ReconnectInitialBackoff = time.Millisecond
		b.ReconnectMaxBackoff = time.Millisecond
		dialed := make(chan struct{}, 1)
		b.Connect = func() error {
			connected.Store(true)
			select {
			case dialed <- struct{}{}:
			default:
			}
			return nil
		}
		reconnect := make(chan bool, 1)
		b.installClient(b.Client, true, reconnect)

		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			b.reconnectLoop(reconnect)
		}()
		defer func() {
			b.cancel()
			<-loopDone
		}()

		b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
		select {
		case <-dialed:
		case <-time.After(5 * time.Second):
			t.Fatal("reconnectLoop did not dial after stale Connected")
		}
	})

	t.Run("stale connected suppressed on operator logout or retired client", func(t *testing.T) {
		for _, mode := range []string{"logout", "retired"} {
			t.Run(mode, func(t *testing.T) {
				rec := installRecordingLogger(t)
				b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), rec)
				b.Connected = func() bool { return false }
				reconnect := make(chan bool, 1)
				b.installClient(b.Client, true, reconnect)
				if mode == "logout" {
					b.operatorLogout.Store(true)
				} else {
					b.operatorRetiredClient.Store(b.currentClient())
				}
				b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
				b.handleEvent(&events.Connected{}, reconnect)
				if len(reconnect) != 0 {
					t.Fatalf("%s signalled reconnect on stale Connected", mode)
				}
				if strings.Contains(rec.String(), "Ignoring stale Connected event") {
					t.Fatalf("%s logged stale Connected warning: %s", mode, rec.String())
				}
			})
		}
	})
}

func TestConnectedEventAppliesWhenSocketOpen(t *testing.T) {
	b, posts := connectionTestReceiver(t)
	rec := installRecordingLogger(t)
	b.Log = rec
	b.Connected = func() bool { return true }
	reconnect := make(chan bool, 1)
	b.installClient(b.Client, false, reconnect)

	p := newOperatorPairing(b.ctx, b, newFakeOperatorClient(), nil, b.isPaired, b.Connected, io.Discard, reconnect)
	p.state.State = "awaiting_qr"
	p.state.QR = &operatorQR{Payload: "FAKE-QR", Sequence: 1, ExpiresAt: time.Now().Add(time.Minute)}
	b.operatorPairing = p

	labelSynced := make(chan struct{}, 1)
	b.LabelResync = func(context.Context) error {
		labelSynced <- struct{}{}
		return nil
	}
	b.recordConnectionProblem(503, 0, 0)

	b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
	b.connectionEvents.Wait()
	b.labelSyncWait.Wait()

	if !b.isPaired() {
		t.Fatal("Connected did not mark runtimePaired")
	}
	if problem, _ := b.connectionSnapshot(); problem != nil {
		t.Fatalf("Connected did not clear connectionProblem: %+v", problem)
	}
	if state := p.snapshot(); state.State != "connected" || state.QR != nil {
		t.Fatalf("Connected did not update operatorPairing: %+v", state)
	}
	if len(posts) != 1 {
		t.Fatalf("post count = %d, want 1", len(posts))
	}
	if payload := <-posts; payload.State != "connected" || payload.Reason != "authenticated" {
		t.Fatalf("webhook payload = %+v", payload)
	}
	select {
	case <-labelSynced:
	default:
		t.Fatal("Connected did not run label sync")
	}
	if len(reconnect) != 0 {
		t.Fatal("Connected with open socket signalled reconnect")
	}
	if !strings.Contains(rec.String(), "Successfully connected") || strings.Contains(rec.String(), "Ignoring stale Connected event") {
		t.Fatalf("unexpected log output: %s", rec.String())
	}
}
