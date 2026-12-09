package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types/events"
)

type (
	appStateFetchFunc           func(context.Context, appstate.WAPatchName, bool, bool) error
	appStateRecoveryRequestFunc func(context.Context, appstate.WAPatchName) error
	appStateVersionResetFunc    func(context.Context, appstate.WAPatchName) error
)

// Repair and phone recovery fit inside the 20-second app-state handler deadline
// while reserving headroom for the single retry send.
const (
	defaultAppStateRepairBudget    = 15 * time.Second
	defaultAppStateRecoveryTimeout = 10 * time.Second
	defaultAppStateRetryHeadroom   = 4 * time.Second
)

// appStateRecoveryHub wakes a serialized app-state repair when whatsmeow
// finishes applying the phone's fatal-recovery snapshot for that collection, or
// aborts waiting repairs immediately when the session disconnects or retires.
type appStateRecoveryHub struct {
	mu      sync.Mutex
	waiters map[appstate.WAPatchName]chan error
}

func (h *appStateRecoveryHub) register(name appstate.WAPatchName) (<-chan error, func()) {
	ch := make(chan error, 1)
	h.mu.Lock()
	if h.waiters == nil {
		h.waiters = make(map[appstate.WAPatchName]chan error)
	}
	h.waiters[name] = ch
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if cur, ok := h.waiters[name]; ok && cur == ch {
			delete(h.waiters, name)
		}
		h.mu.Unlock()
	}
}

func (h *appStateRecoveryHub) notify(evt *events.AppStateSyncComplete) {
	if evt == nil || !evt.Recovery {
		return
	}
	h.mu.Lock()
	ch, ok := h.waiters[evt.Name]
	if ok {
		delete(h.waiters, evt.Name)
	}
	h.mu.Unlock()
	if !ok {
		return
	}
	select {
	case ch <- nil:
	default:
	}
}

func (h *appStateRecoveryHub) abortAll() {
	h.mu.Lock()
	waiters := h.waiters
	h.waiters = nil
	h.mu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- whatsmeow.ErrNotConnected:
		default:
		}
	}
}

func appStateVerificationError(err error) bool {
	return errors.Is(err, appstate.ErrMismatchingLTHash) ||
		errors.Is(err, appstate.ErrMismatchingPatchMAC) ||
		errors.Is(err, appstate.ErrMismatchingContentMAC) ||
		errors.Is(err, appstate.ErrMismatchingIndexMAC)
}

// appStateDiverged identifies a server-rejected send whose conflict patches
// failed verification against local state. Post-acceptance confirmation fetch
// failures are excluded even if they wrap a verification error.
func appStateDiverged(err error) bool {
	if err == nil || appStateAccepted(err) {
		return false
	}
	return errors.Is(err, whatsmeow.ErrAppStateUpdate) && appStateVerificationError(err)
}

func (b *Bridge) appStateRepairBudget() time.Duration {
	if b.AppStateRepairBudget > 0 {
		return b.AppStateRepairBudget
	}
	return defaultAppStateRepairBudget
}

func (b *Bridge) appStateRecoveryTimeout() time.Duration {
	if b.AppStateRecoveryTimeout > 0 {
		return b.AppStateRecoveryTimeout
	}
	return defaultAppStateRecoveryTimeout
}

func (b *Bridge) appStateRetryHeadroom() time.Duration {
	if b.AppStateRetryHeadroom > 0 {
		return b.AppStateRetryHeadroom
	}
	budget := b.appStateRepairBudget()
	if defaultAppStateRetryHeadroom >= budget {
		return budget / 4
	}
	return defaultAppStateRetryHeadroom
}

func (b *Bridge) appStateClientConnected() bool {
	if b.operatorLogout.Load() || b.clientHandoffPending.Load() > 0 {
		return false
	}
	if client := b.currentClient(); client != nil && b.operatorRetiredClient.Load() == client {
		return false
	}
	return b.Connected != nil && b.Connected()
}

func (b *Bridge) requestAppStateRecovery(ctx context.Context, name appstate.WAPatchName) error {
	client := b.currentClient()
	if client == nil {
		return whatsmeow.ErrClientIsNil
	}
	_, err := client.SendPeerMessage(ctx, whatsmeow.BuildAppStateRecoveryRequest(name))
	return err
}

func (b *Bridge) resetAppStateVersion(ctx context.Context, name appstate.WAPatchName) error {
	client := b.currentClient()
	if client == nil || client.Store == nil || client.Store.AppState == nil {
		return whatsmeow.ErrClientIsNil
	}
	return client.Store.AppState.DeleteAppStateVersion(ctx, string(name))
}

// Called with appStateGate held. When SendAppState fails because local state
// diverged from the server, rebuilds patch.Type once (full resync, falling back
// to a phone recovery snapshot if the server chain fails verification) and
// retries the send once while enough deadline headroom remains.
func (b *Bridge) sendAppStateWithResync(ctx context.Context, patch appstate.PatchInfo) error {
	err := b.withSyncClientCallback(func() error { return b.SendAppState(ctx, patch) })
	if patch.Type == "" || !appStateDiverged(err) {
		return err
	}
	overallCtx, cancel := context.WithTimeout(ctx, b.appStateRepairBudget())
	defer cancel()
	if b.ctx != nil {
		if b.ctx.Err() != nil {
			cancel()
		} else {
			stop := context.AfterFunc(b.ctx, cancel)
			defer stop()
		}
	}
	if ctxErr := overallCtx.Err(); ctxErr != nil {
		return fmt.Errorf("%w (repair of %s skipped: %w)", err, patch.Type, ctxErr)
	}
	headroom := b.appStateRetryHeadroom()
	repairCtx := overallCtx
	var repairCancel context.CancelFunc
	if deadline, ok := overallCtx.Deadline(); ok {
		if time.Until(deadline) <= headroom {
			return fmt.Errorf("%w (repair of %s skipped; insufficient time left for retry: %w)", err, patch.Type, context.DeadlineExceeded)
		}
		repairCtx, repairCancel = context.WithDeadline(overallCtx, deadline.Add(-headroom))
		defer repairCancel()
	}
	if b.Log != nil {
		b.Log.Warnf("App state %s diverged from server (%v); running full resync", patch.Type, err)
	}
	if repairErr := b.repairAppStateCollection(repairCtx, patch.Type, err); repairErr != nil {
		return repairErr
	}
	if !b.appStateClientConnected() {
		return fmt.Errorf("%w (repaired %s, but client disconnected before retry: %w)", err, patch.Type, whatsmeow.ErrNotConnected)
	}
	if ctxErr := overallCtx.Err(); ctxErr != nil {
		return fmt.Errorf("%w (repaired %s, but request ended before retry: %w)", err, patch.Type, ctxErr)
	}
	if deadline, ok := overallCtx.Deadline(); ok && time.Until(deadline) < headroom {
		return fmt.Errorf("%w (repaired %s, but insufficient time left for retry: %w)", err, patch.Type, context.DeadlineExceeded)
	}
	// Return retryErr unwrapped so appStateAccepted and appStateDefinitelyNotApplied
	// keep their exact prefix and sentinel checks intact.
	retryErr := b.withSyncClientCallback(func() error { return b.SendAppState(overallCtx, patch) })
	if retryErr != nil {
		if b.Log != nil {
			if appStateAccepted(retryErr) {
				b.Log.Warnf("App state %s repaired; retry accepted but confirmation fetch failed: %v", patch.Type, retryErr)
			} else {
				b.Log.Warnf("App state %s retry after repair failed: %v", patch.Type, retryErr)
			}
		}
		return retryErr
	}
	if b.Log != nil {
		b.Log.Infof("App state %s repaired; send succeeded on retry", patch.Type)
	}
	return nil
}

func (b *Bridge) repairAppStateCollection(ctx context.Context, name appstate.WAPatchName, sendErr error) error {
	// FetchAppState(fullSync=true) deletes whatsmeow_app_state_version before
	// checking socket state; refuse while disconnected or retired so local state
	// is not wiped when no resync can run.
	if !b.appStateClientConnected() {
		return fmt.Errorf("%w (full resync of %s skipped: %w)", sendErr, name, whatsmeow.ErrNotConnected)
	}
	if b.FetchAppState == nil {
		return fmt.Errorf("%w (full resync of %s unavailable: %w)", sendErr, name, whatsmeow.ErrClientIsNil)
	}
	syncErr := b.withSyncClientCallback(func() error { return b.FetchAppState(ctx, name, true, false) })
	if syncErr == nil {
		return nil
	}
	if !appStateVerificationError(syncErr) {
		return fmt.Errorf("%w (full resync of %s failed: %w)", sendErr, name, syncErr)
	}
	if b.Log != nil {
		b.Log.Warnf("Full resync of %s failed verification (%v); requesting recovery snapshot from phone", name, syncErr)
	}
	if recErr := b.recoverAppStateFromPhone(ctx, name); recErr != nil {
		return fmt.Errorf("%w (full resync of %s failed: %w; phone recovery failed: %w)", sendErr, name, syncErr, recErr)
	}
	return nil
}

func (b *Bridge) recoverAppStateFromPhone(ctx context.Context, name appstate.WAPatchName) error {
	if !b.appStateClientConnected() {
		return whatsmeow.ErrNotConnected
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var bridgeDone <-chan struct{}
	if b.ctx != nil {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		bridgeDone = b.ctx.Done()
	}
	// A failed full resync can leave a partial version in whatsmeow_app_state_version,
	// causing handleAppStateRecovery to ignore a recovery snapshot at the same or
	// lower version. Clear it before asking the phone for its snapshot.
	reset := b.ResetAppStateVersion
	if reset == nil {
		reset = b.resetAppStateVersion
	}
	if err := reset(ctx, name); err != nil {
		return fmt.Errorf("reset app state version: %w", err)
	}
	request := b.RequestAppStateRecovery
	if request == nil {
		request = b.requestAppStateRecovery
	}
	// Register before sending so a fast phone response or concurrent abort cannot race the waiter.
	ready, cancel := b.appStateRecovery.register(name)
	defer cancel()
	if !b.appStateClientConnected() {
		return whatsmeow.ErrNotConnected
	}
	if err := request(ctx, name); err != nil {
		return fmt.Errorf("send recovery request: %w", err)
	}
	select {
	case err := <-ready:
		return err
	default:
	}
	if !b.appStateClientConnected() {
		return whatsmeow.ErrNotConnected
	}
	timeout := b.appStateRecoveryTimeout()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-ready:
		return err
	case <-timer.C:
		return fmt.Errorf("no recovery snapshot from phone within %s", timeout)
	case <-ctx.Done():
		return ctx.Err()
	case <-bridgeDone:
		return b.ctx.Err()
	}
}
