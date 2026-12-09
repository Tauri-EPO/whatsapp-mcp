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
	"go.mau.fi/whatsmeow/types"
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
	t.Run("paired late connected after disconnect keeps problem, pairing and triggers reconnect", func(t *testing.T) {
		b, posts := connectionTestReceiver(t)
		rec := installRecordingLogger(t)
		b.Log = rec
		var connected atomic.Bool
		b.Connected = connected.Load
		reconnect := make(chan bool, 1)
		b.installClient(b.Client, true, reconnect)

		p := newOperatorPairing(b.ctx, b, newFakeOperatorClient(), nil, b.isPaired, b.Connected, io.Discard, reconnect)
		p.state.State = "paired"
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
		if problem, _ := b.connectionSnapshot(); problem == nil || problem.Kind != "server_error" || problem.Code != 503 {
			t.Fatalf("stale Connected altered connectionProblem: %+v", problem)
		}
		p.mu.Lock()
		storedState := p.state.State
		p.mu.Unlock()
		if storedState != "paired" || p.snapshot().State != "paired" {
			t.Fatalf("stale Connected invalidated operatorPairing: stored=%q snapshot=%+v", storedState, p.snapshot())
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
		p.mu.Lock()
		storedState = p.state.State
		p.mu.Unlock()
		if storedState != "paired" {
			t.Fatalf("direct stale connectionEvent invalidated operatorPairing: %q", storedState)
		}
	})

	t.Run("unpaired stale connected keeps QR and does not signal reconnect", func(t *testing.T) {
		b, posts := connectionTestReceiver(t)
		rec := installRecordingLogger(t)
		b.Log = rec
		b.Connected = func() bool { return false }
		reconnect := make(chan bool, 1)
		b.installClient(b.Client, false, reconnect)

		p := newOperatorPairing(b.ctx, b, newFakeOperatorClient(), nil, b.isPaired, b.Connected, io.Discard, reconnect)
		p.state.State = "awaiting_qr"
		p.state.QR = &operatorQR{Payload: "FAKE-QR", Sequence: 1, ExpiresAt: time.Now().Add(time.Minute)}
		b.operatorPairing = p
		b.recordConnectionProblem(503, 0, 0)

		b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
		b.connectionEvents.Wait()
		if b.isPaired() {
			t.Fatal("stale Connected flipped runtimePaired")
		}
		if len(reconnect) != 0 {
			t.Fatal("unpaired stale Connected signalled reconnect")
		}
		if problem, _ := b.connectionSnapshot(); problem == nil || problem.Kind != "server_error" || problem.Code != 503 {
			t.Fatalf("stale Connected altered connectionProblem: %+v", problem)
		}
		if state := p.snapshot(); state.State != "awaiting_qr" || state.QR == nil || state.QR.Payload != "FAKE-QR" {
			t.Fatalf("stale Connected invalidated operatorPairing: %+v", state)
		}
		if len(posts) != 0 {
			t.Fatalf("unexpected webhook posts: %d", len(posts))
		}
		if !strings.Contains(rec.String(), "Ignoring stale Connected event") || strings.Contains(rec.String(), "signalling reconnect") {
			t.Fatalf("unexpected log output: %s", rec.String())
		}

		p.connectionEvent(&events.Connected{})
		if state := p.snapshot(); state.State != "awaiting_qr" || state.QR == nil {
			t.Fatalf("direct stale connectionEvent invalidated operatorPairing: %+v", state)
		}
	})

	t.Run("stale connected after StreamReplaced respects StreamReplacedDelay", func(t *testing.T) {
		rec := installRecordingLogger(t)
		b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), rec)
		var connected atomic.Bool
		b.Connected = connected.Load
		b.StreamReplacedDelay = 30 * time.Second
		var nowNanos atomic.Int64
		base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		nowNanos.Store(base.UnixNano())
		b.problemNow = func() time.Time { return time.Unix(0, nowNanos.Load()).UTC() }
		reconnect := make(chan bool, 1)
		b.installClient(b.Client, true, reconnect)

		b.handleClientEvent(b.currentClient(), &events.StreamReplaced{}, reconnect)
		nowNanos.Store(base.Add(5 * time.Second).UnixNano())
		b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
		if len(reconnect) != 0 {
			t.Fatal("stale Connected bypassed StreamReplacedDelay")
		}
		if strings.Contains(rec.String(), "signalling reconnect") {
			t.Fatalf("unexpected reconnect log during cooldown: %s", rec.String())
		}

		nowNanos.Store(base.Add(31 * time.Second).UnixNano())
		b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
		select {
		case <-reconnect:
		default:
			t.Fatal("stale Connected did not signal reconnect after StreamReplacedDelay elapsed")
		}

		b.handleClientEvent(b.currentClient(), &events.StreamReplaced{}, reconnect)
		connected.Store(true)
		b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
		connected.Store(false)
		nowNanos.Store(base.Add(36 * time.Second).UnixNano())
		b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
		select {
		case <-reconnect:
		default:
			t.Fatal("live Connected did not clear StreamReplaced cooldown")
		}
	})

	t.Run("stale connected after non-401 LoggedOut does not signal reconnect", func(t *testing.T) {
		for _, tc := range []struct {
			code   events.ConnectFailureReason
			kind   string
			direct bool
		}{
			{403, "locked", false},
			{406, "banned", false},
			{403, "locked", true},
			{406, "banned", true},
		} {
			name := fmt.Sprintf("%d_direct=%t", tc.code, tc.direct)
			t.Run(name, func(t *testing.T) {
				b, posts := connectionTestReceiver(t)
				b.Client = newTestClientWithSelf(&mockLIDStore{}, types.NewJID("5511999999999", types.DefaultUserServer))
				b.Connected = func() bool { return false }
				b.Exit = func(string, int) { t.Error("blocked logout must stay alive") }
				reconnect := make(chan bool, 1)
				if !tc.direct {
					b.installClient(b.Client, true, reconnect)
					b.handleClientEvent(b.currentClient(), &events.LoggedOut{OnConnect: true, Reason: tc.code}, reconnect)
					b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
				} else {
					b.handleEvent(&events.LoggedOut{OnConnect: true, Reason: tc.code}, reconnect)
					b.handleEvent(&events.Connected{}, reconnect)
				}
				b.connectionEvents.Wait()
				if len(reconnect) != 0 {
					t.Fatalf("stale Connected signalled reconnect after LoggedOut(%d)", tc.code)
				}
				if problem, _ := b.connectionSnapshot(); problem == nil || problem.Kind != tc.kind {
					t.Fatalf("connectionProblem = %+v, want %s", problem, tc.kind)
				}
				if len(posts) != 1 {
					t.Fatalf("post count = %d, want 1", len(posts))
				}
				if payload := <-posts; payload.State != "logged_out" {
					t.Fatalf("webhook payload = %+v, want logged_out", payload)
				}
			})
		}
	})

	t.Run("nil logger and nil client do not panic on stale connected", func(t *testing.T) {
		for _, paired := range []bool{false, true} {
			b := testBridge(t, newTestClient(&mockLIDStore{}), newTestMessageStore(t), installRecordingLogger(t))
			b.Connected = func() bool { return false }
			reconnect := make(chan bool, 1)
			b.installClient(b.Client, paired, reconnect)
			b.Log = nil

			b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
			if paired {
				select {
				case <-reconnect:
				default:
					t.Fatal("paired stale Connected with nil Log did not signal reconnect")
				}
			} else if len(reconnect) != 0 {
				t.Fatal("unpaired stale Connected with nil Log signalled reconnect")
			}

			b.handleEvent(&events.Connected{}, reconnect)
			if paired {
				select {
				case <-reconnect:
				default:
					t.Fatal("direct paired stale handleEvent with nil Log did not signal reconnect")
				}
			}
		}

		bare := &Bridge{Connected: func() bool { return false }}
		reconnect := make(chan bool, 1)
		bare.handleEvent(&events.Connected{}, reconnect)
		if len(reconnect) != 0 {
			t.Fatal("nil-client Bridge signalled reconnect on stale Connected")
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

func TestConnectedEventMakesSingleLivenessDecision(t *testing.T) {
	for _, tc := range []struct {
		name      string
		paired    bool
		firstCall bool
	}{
		{name: "true then false stays live across all consumers", paired: false, firstCall: true},
		{name: "false then true stays stale when unpaired", paired: false, firstCall: false},
		{name: "false then true stays stale and reconnects when paired", paired: true, firstCall: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, posts := connectionTestReceiver(t)
			b.LabelResync = nil
			b.ChatStateResync = nil
			var checks atomic.Int32
			b.Connected = func() bool {
				if checks.Add(1) == 1 {
					return tc.firstCall
				}
				return !tc.firstCall
			}
			reconnect := make(chan bool, 1)
			b.installClient(b.Client, tc.paired, reconnect)

			p := newOperatorPairing(b.ctx, b, newFakeOperatorClient(), nil, b.isPaired, b.Connected, io.Discard, reconnect)
			initialState := "awaiting_qr"
			if tc.paired {
				initialState = "paired"
			} else {
				p.state.QR = &operatorQR{Payload: "FAKE-QR", Sequence: 1, ExpiresAt: time.Now().Add(time.Minute)}
			}
			p.state.State = initialState
			b.operatorPairing = p
			b.recordConnectionProblem(503, 0, 0)

			b.handleClientEvent(b.currentClient(), &events.Connected{}, reconnect)
			b.connectionEvents.Wait()

			if got := checks.Load(); got != 1 {
				t.Fatalf("Connected() checks = %d, want 1", got)
			}
			p.mu.Lock()
			storedState, storedQR := p.state.State, p.state.QR
			p.mu.Unlock()
			problem, _ := b.connectionSnapshot()
			if tc.firstCall {
				if !b.isPaired() || problem != nil || storedState != "connected" || storedQR != nil || len(posts) != 1 || (<-posts).State != "connected" || len(reconnect) != 0 {
					t.Fatalf("live decision split state: paired=%t problem=%+v state=%q qr=%v posts=%d reconnect=%d", b.isPaired(), problem, storedState, storedQR, len(posts), len(reconnect))
				}
			} else {
				wantReconnect := 0
				if tc.paired {
					wantReconnect = 1
				}
				if b.isPaired() != tc.paired || problem == nil || problem.Code != 503 || storedState != initialState || (!tc.paired && storedQR == nil) || len(posts) != 0 || len(reconnect) != wantReconnect {
					t.Fatalf("stale decision split state: paired=%t problem=%+v state=%q qr=%v posts=%d reconnect=%d", b.isPaired(), problem, storedState, storedQR, len(posts), len(reconnect))
				}
			}
		})
	}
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
