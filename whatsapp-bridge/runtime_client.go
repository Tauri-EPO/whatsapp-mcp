package main

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

type runtimeClientFactory func(*store.Device, waLog.Logger) *whatsmeow.Client

// Wrap the root before the SDK caches child loggers, both on startup and on
// operator restarts. URL-error redaction must survive every client handoff.
func newRuntimeClient(device *store.Device, logger waLog.Logger) *whatsmeow.Client {
	return makeRuntimeClient(device, logger, nil)
}

func makeRuntimeClient(device *store.Device, logger waLog.Logger, factory runtimeClientFactory) *whatsmeow.Client {
	if factory == nil {
		factory = whatsmeow.NewClient
	}
	return factory(device, sdkSafeLogger{logger})
}

// The SDK logs raw QR payloads and protocol frames at DEBUG. When pairing
// stdout is disabled or the operator listener is enabled, suppress SDK debug
// at its root, before NewClient caches
// its send/receive subloggers. Bridge and database debug logs remain available.
type privatePairingLogger struct{ waLog.Logger }

func (l privatePairingLogger) Debugf(string, ...any) {}
func (l privatePairingLogger) Sub(module string) waLog.Logger {
	return privatePairingLogger{l.Logger.Sub(module)}
}

// Client remains the initial client (and the test seam). Production handoffs
// publish a new pointer atomically; no consumer writes or retains Client.
func (b *Bridge) currentClient() *whatsmeow.Client {
	if client := b.runtimeClient.Load(); client != nil {
		return client
	}
	return b.Client
}

func (b *Bridge) isPaired() bool {
	if b.operatorRetiredClient.Load() == b.currentClient() {
		return false
	}
	if b.runtimeClient.Load() != nil {
		return b.runtimePaired.Load()
	}
	client := b.Client
	return client != nil && client.Store != nil && client.Store.ID != nil
}

// clientCallbackGate lets synchronous SDK callbacks (such as FetchAppState
// event dispatch) run while the caller already holds clientGate.RLock(), even
// if an exclusive writer (installClient) is queued on clientGate.Lock(). The
// holder drains callbacks admitted this way before releasing RLock.
type clientCallbackGate struct {
	mu        sync.Mutex
	cond      *sync.Cond
	holders   int
	callbacks int
}

func (g *clientCallbackGate) enterHolder() {
	g.mu.Lock()
	if g.cond == nil {
		g.cond = sync.NewCond(&g.mu)
	}
	g.holders++
	g.mu.Unlock()
}

func (g *clientCallbackGate) leaveHolder() {
	g.mu.Lock()
	g.holders--
	for g.holders == 0 && g.callbacks > 0 {
		g.cond.Wait()
	}
	g.mu.Unlock()
}

func (g *clientCallbackGate) tryEnterCallback() bool {
	g.mu.Lock()
	if g.holders == 0 {
		g.mu.Unlock()
		return false
	}
	g.callbacks++
	g.mu.Unlock()
	return true
}

func (g *clientCallbackGate) leaveCallback() {
	g.mu.Lock()
	g.callbacks--
	if g.callbacks == 0 && g.cond != nil {
		g.cond.Broadcast()
	}
	g.mu.Unlock()
}

func (b *Bridge) withSyncClientCallback(fn func() error) error {
	b.clientCallbacks.enterHolder()
	defer b.clientCallbacks.leaveHolder()
	return fn()
}

func (b *Bridge) installClient(client *whatsmeow.Client, paired bool, reconnect chan bool) bool {
	b.clientHandoffPending.Add(1)
	b.appStateRecovery.abortAll()
	b.cancelChatStateSync()
	b.clientGate.Lock()
	b.clientHandoffPending.Add(-1)
	defer b.clientGate.Unlock()
	previous := b.currentClient()
	if previous != client {
		b.resetUndecryptableRequests()
	}
	changed := previous != nil && previous.Store != nil && previous.Store.ID != nil && client.Store != nil && client.Store.ID != nil && previous.Store.ID.ToNonAD() != client.Store.ID.ToNonAD()
	unknownReplacement := previous != client && (previous == nil || previous.Store == nil || previous.Store.ID == nil || client.Store == nil || client.Store.ID == nil)
	b.phoneRemovalAccountMu.RLock()
	blocked := b.phoneRemovalBlocked
	b.phoneRemovalAccountMu.RUnlock()
	if !paired || changed || unknownReplacement || blocked {
		if err := b.clearPhoneRemovals(b.ctx); err != nil {
			b.Log.Errorf("Phone removal account cleanup failed; client installation refused: %v", err)
			return false
		}
	}
	if !paired || changed || b.undecryptableBlocked.Load() {
		if err := b.clearUndecryptableAccount(b.ctx); err != nil {
			b.Store.undecryptableWarning("account cleanup", "", "", err)
		}
	}
	b.clearOwnRemovals()
	client.EnableAutoReconnect = false
	client.DisableLoginAutoReconnect = true
	client.EmitAppStateEventsOnFullSync = true
	if client.Log == nil {
		client.Log = b.Log
	}
	client.Log = connectionProblemLogger{Logger: client.Log, bridge: b, active: func() bool { return b.currentClient() == client && b.operatorRetiredClient.Load() != client }}
	client.PrePairCallback = func(types.JID, string, string) bool {
		if b.currentClient() != client {
			return false
		}
		return b.operatorPairing == nil || b.operatorPairing.beginCompletion(client)
	}
	b.connectionMu.Lock()
	b.forceReconnect.Store(false)
	b.streamReplacedUntil.Store(0)
	b.runtimePaired.Store(paired)
	b.runtimeDeviceID.Store(nil)
	if paired && client.Store.ID != nil {
		id := client.Store.ID.String()
		b.runtimeDeviceID.Store(&id)
	}
	b.runtimeClient.Store(client)
	b.connectionMu.Unlock()
	b.phoneRemovalAccountMu.Lock()
	b.phoneRemovalBlocked = false
	b.phoneRemovalAccountMu.Unlock()
	client.AddEventHandler(func(evt interface{}) {
		b.handleClientEvent(client, evt, reconnect)
	})
	return true
}

func (b *Bridge) handleClientEvent(client *whatsmeow.Client, evt interface{}, reconnect chan bool) {
	// Disconnect may wait for SDK callbacks. Retired callbacks cannot wait on
	// the exclusive logout gate held by that same Disconnect.
	active := func() bool {
		return !b.operatorLogout.Load() && b.operatorRetiredClient.Load() != client && b.currentClient() == client
	}
	drainCompletion := func() {
		// A retired client may still be finishing the SDK's asynchronous save.
		// Drain only its terminal completion; never publish its paired state.
		if b.operatorPairing != nil {
			switch evt.(type) {
			case *events.PairSuccess, *events.PairError:
				b.operatorPairing.finishRetiredCompletion(client)
			}
		}
	}
	release, ok := b.admitCallback(active, true)
	if !ok {
		drainCompletion()
		return
	}
	defer release()
	if b.currentClient() != client || b.operatorLogout.Load() || b.operatorRetiredClient.Load() == client {
		drainCompletion()
		return
	} // Ignore a retired client's late events.
	switch v := evt.(type) {
	case *events.PairSuccess:
		if !v.ID.IsEmpty() {
			id := v.ID.String()
			b.runtimeDeviceID.Store(&id)
		}
		b.runtimePaired.Store(true)
	case *events.Connected:
		if !b.socketConnected() {
			b.handleStaleConnected(reconnect)
			return
		}
		b.runtimePaired.Store(true)
		b.handleLiveConnected()
		if b.operatorPairing != nil {
			b.operatorPairing.markConnected()
		}
		return
	case *events.LoggedOut:
		b.runtimePaired.Store(false)
	}
	b.handleEvent(evt, reconnect)
	if b.operatorPairing != nil {
		b.operatorPairing.connectionEvent(evt)
	}
}

// SDK disconnect can wait for its callback queue while logout owns the writer
// gate. Retry reader admission while checking retirement, never block in RLock.
func (b *Bridge) admitClientCallback(active func() bool) bool {
	_, ok := b.admitCallback(active, false)
	return ok
}

func (b *Bridge) admitCallback(active func() bool, allowSync bool) (func(), bool) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for active() {
		if b.clientGate.TryRLock() {
			if active() {
				return b.clientGate.RUnlock, true
			}
			b.clientGate.RUnlock()
			return nil, false
		}
		if allowSync && b.clientCallbacks.tryEnterCallback() {
			if active() {
				return b.clientCallbacks.leaveCallback, true
			}
			b.clientCallbacks.leaveCallback()
			return nil, false
		}
		select {
		case <-b.ctx.Done():
			return nil, false
		case <-ticker.C:
		}
	}
	return nil, false
}

func (b *Bridge) bindRuntimeClient() {
	b.Connect = func() error {
		// reconnectLoop owns clientGate for the whole reconnect operation.
		// RWMutex read locks cannot nest when an exclusive writer is queued.
		if b.operatorLogout.Load() || b.operatorRetiredClient.Load() == b.currentClient() {
			return errors.New("device logged out")
		}
		if b.operatorPairing != nil && !b.isPaired() {
			return errors.New("unpaired client requires the pairing controller")
		}
		return b.currentClient().ConnectContext(b.ctx)
	}
	b.Disconnect = func() { b.currentClient().Disconnect() }
	b.Connected = func() bool {
		c := b.currentClient()
		return c != nil && b.operatorRetiredClient.Load() != c && c.IsConnected()
	}
	b.SendAppState = func(ctx context.Context, patch appstate.PatchInfo) error {
		return b.currentClient().SendAppState(ctx, patch)
	}
	b.FetchAppState = func(ctx context.Context, name appstate.WAPatchName, fullSync, onlyIfNotSynced bool) error {
		return b.currentClient().FetchAppState(ctx, name, fullSync, onlyIfNotSynced)
	}
	b.RequestAppStateRecovery = b.requestAppStateRecovery
	b.ResetAppStateVersion = b.resetAppStateVersion
	b.PollVoteDecrypt = func(ctx context.Context, evt *events.Message) ([][]byte, error) {
		return whatsmeowPollVoteDecrypter(b.currentClient())(ctx, evt)
	}
	b.SecretEditDecrypt = func(ctx context.Context, evt *events.Message) (*waE2E.Message, error) {
		return b.currentClient().DecryptSecretEncryptedMessage(ctx, evt)
	}
	b.IsOnWhatsApp = func(ctx context.Context, phones []string) ([]types.IsOnWhatsAppResponse, error) {
		return b.currentClient().IsOnWhatsApp(ctx, phones)
	}
	b.chatPresence = func(ctx context.Context, jid types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error {
		return b.currentClient().SendChatPresence(ctx, jid, state, media)
	}
	b.Store.groupInfo = func(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
		return b.currentClient().GetGroupInfo(ctx, jid)
	}
}

// Each mux captures one client. A handoff rebuilds the captured handlers, while
// requests already accepted finish with their own mux and disconnected client.
func (b *Bridge) runtimeRESTHandler(port int, token string) http.Handler {
	statusMux := http.NewServeMux()
	allowedHosts, _ := buildHostAllowList(port, b.RESTBind, b.RESTAllowedHosts)
	b.registerStatusEndpoints(statusMux, func(h http.HandlerFunc) http.HandlerFunc {
		return withAuth(token, allowedHosts, h)
	})
	var mu sync.Mutex
	var previous *whatsmeow.Client
	var handler http.Handler
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health", "/api/ready", "/api/version", "/metrics", "/api/webhook", "/api/webhook/test":
			statusMux.ServeHTTP(w, r)
			return
		}
		b.clientGate.RLock()
		defer b.clientGate.RUnlock()
		mu.Lock()
		client := b.currentClient()
		if handler == nil || client != previous {
			handler, previous = b.newRESTMux(port, token), client
		}
		current := handler
		mu.Unlock()
		current.ServeHTTP(w, r)
	})
}
