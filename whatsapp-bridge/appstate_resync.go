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
)

// Repair stays under the REST server's 60-second WriteTimeout.
const (
	defaultAppStateRepairBudget    = 50 * time.Second
	defaultAppStateRecoveryTimeout = 30 * time.Second
)

// appStateRecoveryHub wakes a serialized app-state repair when whatsmeow
// finishes applying the phone's fatal-recovery snapshot for that collection.
type appStateRecoveryHub struct {
	mu      sync.Mutex
	waiters map[appstate.WAPatchName]chan struct{}
}

func (h *appStateRecoveryHub) register(name appstate.WAPatchName) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.waiters == nil {
		h.waiters = make(map[appstate.WAPatchName]chan struct{})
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
	h.mu.Unlock()
	if !ok {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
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

func (b *Bridge) requestAppStateRecovery(ctx context.Context, name appstate.WAPatchName) error {
	client := b.currentClient()
	if client == nil {
		return whatsmeow.ErrClientIsNil
	}
	_, err := client.SendPeerMessage(ctx, whatsmeow.BuildAppStateRecoveryRequest(name))
	return err
}

// Called with appStateGate held. When SendAppState fails because local state
// diverged from the server, rebuilds patch.Type once (full resync, falling back
// to a phone recovery snapshot if the server chain fails verification) and
// retries the send once.
func (b *Bridge) sendAppStateWithResync(ctx context.Context, patch appstate.PatchInfo) error {
	err := b.SendAppState(ctx, patch)
	if patch.Type == "" || !appStateDiverged(err) {
		return err
	}
	repairCtx, cancel := context.WithTimeout(ctx, b.appStateRepairBudget())
	defer cancel()
	if b.ctx != nil {
		if b.ctx.Err() != nil {
			cancel()
		} else {
			stop := context.AfterFunc(b.ctx, cancel)
			defer stop()
		}
	}
	if ctxErr := repairCtx.Err(); ctxErr != nil {
		return fmt.Errorf("%w (repair of %s skipped: %w)", err, patch.Type, ctxErr)
	}
	if b.Log != nil {
		b.Log.Warnf("App state %s diverged from server (%v); running full resync", patch.Type, err)
	}
	if repairErr := b.repairAppStateCollection(repairCtx, patch.Type, err); repairErr != nil {
		return repairErr
	}
	if !b.Connected() {
		return fmt.Errorf("%w (repaired %s, but client disconnected before retry: %w)", err, patch.Type, whatsmeow.ErrNotConnected)
	}
	if ctxErr := repairCtx.Err(); ctxErr != nil {
		return fmt.Errorf("%w (repaired %s, but request ended before retry: %w)", err, patch.Type, ctxErr)
	}
	// Return retryErr unwrapped so appStateAccepted and appStateDefinitelyNotApplied
	// keep their exact prefix and sentinel checks intact.
	retryErr := b.SendAppState(repairCtx, patch)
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
	if b.FetchAppState == nil {
		return fmt.Errorf("%w (full resync of %s unavailable: %w)", sendErr, name, whatsmeow.ErrClientIsNil)
	}
	syncErr := b.FetchAppState(ctx, name, true, false)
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
	if !b.Connected() {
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
	request := b.RequestAppStateRecovery
	if request == nil {
		request = b.requestAppStateRecovery
	}
	// Register before sending so a fast phone response cannot race the waiter.
	ready, cancel := b.appStateRecovery.register(name)
	defer cancel()
	if err := request(ctx, name); err != nil {
		return fmt.Errorf("send recovery request: %w", err)
	}
	select {
	case <-ready:
		return nil
	default:
	}
	timeout := b.appStateRecoveryTimeout()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ready:
		return nil
	case <-timer.C:
		return fmt.Errorf("no recovery snapshot from phone within %s", timeout)
	case <-ctx.Done():
		return ctx.Err()
	case <-bridgeDone:
		return b.ctx.Err()
	}
}
