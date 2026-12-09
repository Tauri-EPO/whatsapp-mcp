package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func divergedAppStateErr(collection appstate.WAPatchName, cause error) error {
	mainErr := fmt.Errorf("%w (%s): <error code=\"409\" text=\"conflict\"/>", whatsmeow.ErrAppStateUpdate, collection)
	decodeErr := fmt.Errorf("failed to decode app state %s patches: failed to verify patch v148: %w", collection, cause)
	return fmt.Errorf("%w (also, applying patches in the response failed: %w)", mainErr, decodeErr)
}

func TestSendAppStateWithResyncTable(t *testing.T) {
	tests := []struct {
		name           string
		collection     appstate.WAPatchName
		sendErrs       []error
		syncErr        error
		wantErr        bool
		wantErrIs      error
		wantAccepted   bool
		wantNotApplied bool
		wantSends      int
		wantResyncs    int
		wantRecoveries int
	}{
		{
			name:         "direct success needs no resync",
			collection:   appstate.WAPatchRegularHigh,
			sendErrs:     []error{nil},
			wantAccepted: true,
			wantSends:    1,
		},
		{
			name:         "409 LTHash mismatch repairs regular_high and retries once",
			collection:   appstate.WAPatchRegularHigh,
			sendErrs:     []error{divergedAppStateErr(appstate.WAPatchRegularHigh, appstate.ErrMismatchingLTHash), nil},
			wantAccepted: true,
			wantSends:    2,
			wantResyncs:  1,
		},
		{
			name:         "409 patch MAC mismatch repairs regular_low",
			collection:   appstate.WAPatchRegularLow,
			sendErrs:     []error{divergedAppStateErr(appstate.WAPatchRegularLow, appstate.ErrMismatchingPatchMAC), nil},
			wantAccepted: true,
			wantSends:    2,
			wantResyncs:  1,
		},
		{
			name:         "409 content MAC mismatch repairs regular",
			collection:   appstate.WAPatchRegular,
			sendErrs:     []error{divergedAppStateErr(appstate.WAPatchRegular, appstate.ErrMismatchingContentMAC), nil},
			wantAccepted: true,
			wantSends:    2,
			wantResyncs:  1,
		},
		{
			name:         "409 index MAC mismatch repairs critical_block",
			collection:   appstate.WAPatchCriticalBlock,
			sendErrs:     []error{divergedAppStateErr(appstate.WAPatchCriticalBlock, appstate.ErrMismatchingIndexMAC), nil},
			wantAccepted: true,
			wantSends:    2,
			wantResyncs:  1,
		},
		{
			name:       "retry failure returns error without second resync",
			collection: appstate.WAPatchRegularHigh,
			sendErrs: []error{
				divergedAppStateErr(appstate.WAPatchRegularHigh, appstate.ErrMismatchingLTHash),
				divergedAppStateErr(appstate.WAPatchRegularHigh, appstate.ErrMismatchingLTHash),
			},
			wantErr:        true,
			wantErrIs:      appstate.ErrMismatchingLTHash,
			wantNotApplied: true,
			wantSends:      2,
			wantResyncs:    1,
		},
		{
			name:       "retry post-acceptance fetch error preserves appStateAccepted",
			collection: appstate.WAPatchRegularHigh,
			sendErrs: []error{
				divergedAppStateErr(appstate.WAPatchRegularHigh, appstate.ErrMismatchingLTHash),
				fmt.Errorf("failed to fetch app state after sending update: %w", appstate.ErrMismatchingLTHash),
			},
			wantErr:      true,
			wantErrIs:    appstate.ErrMismatchingLTHash,
			wantAccepted: true,
			wantSends:    2,
			wantResyncs:  1,
		},
		{
			name:       "retry rate limit error stays unwrapped",
			collection: appstate.WAPatchCriticalBlock,
			sendErrs: []error{
				divergedAppStateErr(appstate.WAPatchCriticalBlock, appstate.ErrMismatchingLTHash),
				whatsmeow.ErrAppStateRateLimited,
			},
			wantErr:     true,
			wantErrIs:   whatsmeow.ErrAppStateRateLimited,
			wantSends:   2,
			wantResyncs: 1,
		},
		{
			name:           "non-verification resync failure skips phone recovery and retry",
			collection:     appstate.WAPatchRegularHigh,
			sendErrs:       []error{divergedAppStateErr(appstate.WAPatchRegularHigh, appstate.ErrMismatchingLTHash)},
			syncErr:        whatsmeow.ErrAppStateRateLimited,
			wantErr:        true,
			wantErrIs:      whatsmeow.ErrAppStateRateLimited,
			wantNotApplied: true,
			wantSends:      1,
			wantResyncs:    1,
		},
		{
			name:           "missing key during resync does not trigger phone recovery",
			collection:     appstate.WAPatchRegular,
			sendErrs:       []error{divergedAppStateErr(appstate.WAPatchRegular, appstate.ErrMismatchingLTHash)},
			syncErr:        fmt.Errorf("failed to decode app state regular patches: %w", appstate.ErrKeyNotFound),
			wantErr:        true,
			wantErrIs:      appstate.ErrKeyNotFound,
			wantNotApplied: true,
			wantSends:      1,
			wantResyncs:    1,
		},
		{
			name:           "unrelated server 400 error does not resync",
			collection:     appstate.WAPatchRegularHigh,
			sendErrs:       []error{fmt.Errorf("%w (regular_high): <error code=\"400\" text=\"bad-request\"/>", whatsmeow.ErrAppStateUpdate)},
			wantErr:        true,
			wantErrIs:      whatsmeow.ErrAppStateUpdate,
			wantNotApplied: true,
			wantSends:      1,
		},
		{
			name:           "409 conflict without verification failure does not resync",
			collection:     appstate.WAPatchRegularHigh,
			sendErrs:       []error{fmt.Errorf("%w (regular_high): <error code=\"409\" text=\"conflict\"/>", whatsmeow.ErrAppStateUpdate)},
			wantErr:        true,
			wantErrIs:      whatsmeow.ErrAppStateUpdate,
			wantNotApplied: true,
			wantSends:      1,
		},
		{
			name:           "409 missing key error does not resync",
			collection:     appstate.WAPatchRegularHigh,
			sendErrs:       []error{divergedAppStateErr(appstate.WAPatchRegularHigh, appstate.ErrKeyNotFound)},
			wantErr:        true,
			wantErrIs:      appstate.ErrKeyNotFound,
			wantNotApplied: true,
			wantSends:      1,
		},
		{
			name:       "rate limit error does not resync",
			collection: appstate.WAPatchRegularHigh,
			sendErrs:   []error{whatsmeow.ErrAppStateRateLimited},
			wantErr:    true,
			wantErrIs:  whatsmeow.ErrAppStateRateLimited,
			wantSends:  1,
		},
		{
			name:       "ErrNotConnected does not resync",
			collection: appstate.WAPatchRegularHigh,
			sendErrs:   []error{whatsmeow.ErrNotConnected},
			wantErr:    true,
			wantErrIs:  whatsmeow.ErrNotConnected,
			wantSends:  1,
		},
		{
			name:       "context.Canceled does not resync",
			collection: appstate.WAPatchRegularHigh,
			sendErrs:   []error{context.Canceled},
			wantErr:    true,
			wantErrIs:  context.Canceled,
			wantSends:  1,
		},
		{
			name:         "post-acceptance fetch error with LTHash mismatch never resyncs or retries",
			collection:   appstate.WAPatchRegularHigh,
			sendErrs:     []error{fmt.Errorf("failed to fetch app state after sending update: %w", appstate.ErrMismatchingLTHash)},
			wantErr:      true,
			wantErrIs:    appstate.ErrMismatchingLTHash,
			wantAccepted: true,
			wantSends:    1,
		},
		{
			name:         "post-acceptance prefix always wins even if wrapped error includes ErrAppStateUpdate",
			collection:   appstate.WAPatchRegularHigh,
			sendErrs:     []error{fmt.Errorf("failed to fetch app state after sending update: %w", divergedAppStateErr(appstate.WAPatchRegularHigh, appstate.ErrMismatchingLTHash))},
			wantErr:      true,
			wantErrIs:    appstate.ErrMismatchingLTHash,
			wantAccepted: true,
			wantSends:    1,
		},
		{
			name:           "empty patch type skips resync",
			collection:     "",
			sendErrs:       []error{divergedAppStateErr(appstate.WAPatchRegularHigh, appstate.ErrMismatchingLTHash)},
			wantErr:        true,
			wantErrIs:      appstate.ErrMismatchingLTHash,
			wantNotApplied: true,
			wantSends:      1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
			b.Connected = func() bool { return true }

			var sends int
			b.SendAppState = func(_ context.Context, patch appstate.PatchInfo) error {
				idx := sends
				sends++
				if patch.Type != tc.collection {
					t.Errorf("send %d: patch.Type = %q, want %q", sends, patch.Type, tc.collection)
				}
				if idx < len(tc.sendErrs) {
					return tc.sendErrs[idx]
				}
				return nil
			}

			var resyncs int
			b.FetchAppState = func(ctx context.Context, name appstate.WAPatchName, fullSync, onlyIfNotSynced bool) error {
				resyncs++
				if name != tc.collection || !fullSync || onlyIfNotSynced {
					t.Errorf("FetchAppState(%q, %v, %v), want (%q, true, false)", name, fullSync, onlyIfNotSynced, tc.collection)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Error("FetchAppState repair context must carry a deadline")
				}
				return tc.syncErr
			}

			var recoveries int
			b.RequestAppStateRecovery = func(_ context.Context, _ appstate.WAPatchName) error {
				recoveries++
				return nil
			}

			err := b.sendAppState(context.Background(), appstate.PatchInfo{Type: tc.collection})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("err = %v, want errors.Is(%v)", err, tc.wantErrIs)
			}
			if got := appStateAccepted(err); got != tc.wantAccepted {
				t.Fatalf("appStateAccepted(%v) = %v, want %v", err, got, tc.wantAccepted)
			}
			if got := appStateDefinitelyNotApplied(err); got != tc.wantNotApplied {
				t.Fatalf("appStateDefinitelyNotApplied(%v) = %v, want %v", err, got, tc.wantNotApplied)
			}
			if sends != tc.wantSends || resyncs != tc.wantResyncs || recoveries != tc.wantRecoveries {
				t.Fatalf("sends=%d resyncs=%d recoveries=%d, want %d/%d/%d",
					sends, resyncs, recoveries, tc.wantSends, tc.wantResyncs, tc.wantRecoveries)
			}
		})
	}
}

func TestAppStatePhoneRecoveryFallback(t *testing.T) {
	patch := appstate.PatchInfo{Type: appstate.WAPatchRegularHigh}
	diverged := divergedAppStateErr(patch.Type, appstate.ErrMismatchingLTHash)
	syncMismatch := fmt.Errorf("failed to decode app state regular_high patches: %w", appstate.ErrMismatchingPatchMAC)

	t.Run("ignores non-recovery and other-collection events until matching recovery arrives", func(t *testing.T) {
		b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 5 * time.Second

		var sends, resyncs, recoveries int
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			sends++
			if sends == 1 {
				return diverged
			}
			return nil
		}
		b.FetchAppState = func(_ context.Context, name appstate.WAPatchName, fullSync, onlyIfNotSynced bool) error {
			resyncs++
			if name != patch.Type || !fullSync || onlyIfNotSynced {
				t.Errorf("unexpected FetchAppState(%q, %v, %v)", name, fullSync, onlyIfNotSynced)
			}
			return syncMismatch
		}
		requested := make(chan struct{})
		b.RequestAppStateRecovery = func(_ context.Context, name appstate.WAPatchName) error {
			recoveries++
			if name != patch.Type {
				t.Errorf("recovery requested for %q, want %q", name, patch.Type)
			}
			close(requested)
			return nil
		}

		done := make(chan error, 1)
		go func() {
			done <- b.sendAppState(context.Background(), patch)
		}()
		<-requested

		// Wrong flags and wrong collection must not unblock the waiter.
		b.handleEvent(&events.AppStateSyncComplete{Name: patch.Type, Version: 147, Recovery: false}, nil)
		b.handleEvent(&events.AppStateSyncComplete{Name: appstate.WAPatchRegular, Version: 148, Recovery: true}, nil)
		select {
		case err := <-done:
			t.Fatalf("unblocked prematurely on unrelated sync event: %v", err)
		default:
		}

		b.handleEvent(&events.AppStateSyncComplete{Name: patch.Type, Version: 148, Recovery: true}, nil)
		if err := <-done; err != nil {
			t.Fatalf("sendAppState failed after phone recovery: %v", err)
		}
		if sends != 2 || resyncs != 1 || recoveries != 1 {
			t.Fatalf("sends=%d resyncs=%d recoveries=%d, want 2/1/1", sends, resyncs, recoveries)
		}
	})

	t.Run("immediate recovery event during send request does not race waiter", func(t *testing.T) {
		b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 5 * time.Second

		var sends int
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			sends++
			if sends == 1 {
				return diverged
			}
			return nil
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			return syncMismatch
		}
		b.RequestAppStateRecovery = func(_ context.Context, name appstate.WAPatchName) error {
			b.handleEvent(&events.AppStateSyncComplete{Name: name, Version: 149, Recovery: true}, nil)
			return nil
		}
		if err := b.sendAppState(context.Background(), patch); err != nil {
			t.Fatalf("expected immediate recovery to succeed, got %v", err)
		}
		if sends != 2 {
			t.Fatalf("sends=%d, want 2", sends)
		}
	})

	t.Run("recovery request send failure skips wait and retry", func(t *testing.T) {
		b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 5 * time.Second

		var sends int
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			sends++
			return diverged
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			return syncMismatch
		}
		peerErr := errors.New("peer send failed")
		b.RequestAppStateRecovery = func(context.Context, appstate.WAPatchName) error {
			return peerErr
		}
		err := b.sendAppState(context.Background(), patch)
		if !errors.Is(err, peerErr) || !appStateDefinitelyNotApplied(err) || sends != 1 {
			t.Fatalf("err=%v notApplied=%v sends=%d", err, appStateDefinitelyNotApplied(err), sends)
		}
	})

	t.Run("recovery timeout gives up without retrying", func(t *testing.T) {
		b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 25 * time.Millisecond

		var sends, recoveries int
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			sends++
			return diverged
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			return syncMismatch
		}
		b.RequestAppStateRecovery = func(context.Context, appstate.WAPatchName) error {
			recoveries++
			return nil
		}
		err := b.sendAppState(context.Background(), patch)
		if err == nil || !strings.Contains(err.Error(), "no recovery snapshot from phone") || !appStateDefinitelyNotApplied(err) || sends != 1 || recoveries != 1 {
			t.Fatalf("err=%v notApplied=%v sends=%d recoveries=%d", err, appStateDefinitelyNotApplied(err), sends, recoveries)
		}
	})

	t.Run("caller context cancellation interrupts recovery wait", func(t *testing.T) {
		b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 10 * time.Second

		var sends int
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			sends++
			return diverged
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			return syncMismatch
		}
		requested := make(chan struct{})
		b.RequestAppStateRecovery = func(context.Context, appstate.WAPatchName) error {
			close(requested)
			return nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- b.sendAppState(ctx, patch)
		}()
		<-requested
		cancel()

		err := <-done
		if !errors.Is(err, context.Canceled) || !appStateDefinitelyNotApplied(err) || sends != 1 {
			t.Fatalf("err=%v notApplied=%v sends=%d", err, appStateDefinitelyNotApplied(err), sends)
		}
	})

	t.Run("bridge shutdown cancels recovery wait", func(t *testing.T) {
		b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 10 * time.Second

		var sends int
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			sends++
			return diverged
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			return syncMismatch
		}
		requested := make(chan struct{})
		b.RequestAppStateRecovery = func(context.Context, appstate.WAPatchName) error {
			close(requested)
			return nil
		}

		done := make(chan error, 1)
		go func() {
			done <- b.sendAppState(context.Background(), patch)
		}()
		<-requested
		b.cancel()

		err := <-done
		if !errors.Is(err, context.Canceled) || !appStateDefinitelyNotApplied(err) || sends != 1 {
			t.Fatalf("err=%v notApplied=%v sends=%d", err, appStateDefinitelyNotApplied(err), sends)
		}
	})

	t.Run("disconnect during recovery skips retry", func(t *testing.T) {
		b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
		var connected atomic.Bool
		connected.Store(true)
		b.Connected = connected.Load
		b.AppStateRecoveryTimeout = 5 * time.Second

		var sends int
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			sends++
			return diverged
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			connected.Store(false)
			return nil
		}

		err := b.sendAppState(context.Background(), patch)
		if !errors.Is(err, whatsmeow.ErrNotConnected) || !appStateDefinitelyNotApplied(err) || sends != 1 {
			t.Fatalf("err=%v notApplied=%v sends=%d", err, appStateDefinitelyNotApplied(err), sends)
		}
	})
}

func TestAppStateRepairSerializesConcurrentCallers(t *testing.T) {
	b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
	b.Connected = func() bool { return true }

	var repaired atomic.Bool
	var sends, resyncs, inFlight atomic.Int32
	inResync := make(chan struct{})
	releaseResync := make(chan struct{})

	b.SendAppState = func(_ context.Context, patch appstate.PatchInfo) error {
		if n := inFlight.Add(1); n != 1 {
			t.Errorf("concurrent SendAppState calls: inFlight=%d", n)
		}
		defer inFlight.Add(-1)
		sends.Add(1)
		if !repaired.Load() {
			return divergedAppStateErr(patch.Type, appstate.ErrMismatchingLTHash)
		}
		return nil
	}
	b.FetchAppState = func(_ context.Context, name appstate.WAPatchName, fullSync, onlyIfNotSynced bool) error {
		if n := inFlight.Add(1); n != 1 {
			t.Errorf("concurrent FetchAppState call while another writer active: inFlight=%d", n)
		}
		defer inFlight.Add(-1)
		if resyncs.Add(1) == 1 {
			close(inResync)
			<-releaseResync
		}
		repaired.Store(true)
		return nil
	}

	const waiters = 3
	errs := make([]error, waiters+1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs[0] = b.sendAppState(context.Background(), appstate.PatchInfo{Type: appstate.WAPatchRegularHigh})
	}()

	<-inResync

	var launched sync.WaitGroup
	for i := 1; i <= waiters; i++ {
		launched.Add(1)
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			launched.Done()
			errs[idx] = b.sendAppState(context.Background(), appstate.PatchInfo{Type: appstate.WAPatchRegularHigh})
		}(i)
	}
	launched.Wait()

	// While repair holds appStateGate, no waiting caller can reach SendAppState.
	if got := sends.Load(); got != 1 {
		t.Fatalf("sends while repairing = %d, want 1", got)
	}

	close(releaseResync)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d failed: %v", i, err)
		}
	}
	if got := resyncs.Load(); got != 1 {
		t.Fatalf("resyncs = %d, want 1", got)
	}
	// Caller 0: 1 failed send + 1 retry after repair. Waiters 1..3: 1 direct send each.
	if got := sends.Load(); got != int32(waiters+2) {
		t.Fatalf("sends = %d, want %d", got, waiters+2)
	}
}

func TestRemovalAppStateRepairPreservesEchoSuppression(t *testing.T) {
	b := testBridge(t, newTestClient(nil), newTestMessageStore(t), &recordingLogger{})
	b.Connected = func() bool { return true }
	chat := types.NewJID("5511999999999", types.DefaultUserServer)
	patch := appstate.PatchInfo{
		Type:      appstate.WAPatchRegularHigh,
		Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexDeleteChat, chat.String(), "0"}}},
	}

	var sends, resyncs int
	b.SendAppState = func(context.Context, appstate.PatchInfo) error {
		sends++
		if sends == 1 {
			return divergedAppStateErr(patch.Type, appstate.ErrMismatchingLTHash)
		}
		return nil
	}
	b.FetchAppState = func(_ context.Context, name appstate.WAPatchName, fullSync, onlyIfNotSynced bool) error {
		resyncs++
		// Full sync may replay an older delete event while the send reservation is active.
		b.recordPhoneRemoval("delete_chat", chat, "", true)
		return nil
	}

	if err := b.sendRemovalAppState(context.Background(), patch); err != nil {
		t.Fatalf("sendRemovalAppState failed: %v", err)
	}
	if sends != 2 || resyncs != 1 {
		t.Fatalf("sends=%d resyncs=%d, want 2/1", sends, resyncs)
	}
	// The live echo for the retried own patch must still be suppressed.
	b.recordPhoneRemoval("delete_chat", chat, "", false)
	if got := b.metrics.phoneDeleteChat.Load(); got != 0 {
		t.Fatalf("own removal echo counted as phone deletion: %d", got)
	}
}

func TestAppStateRepairBudgetCapsUnboundedContext(t *testing.T) {
	b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
	b.Connected = func() bool { return true }
	b.AppStateRepairBudget = 2 * time.Second

	var sends int
	var fetchDeadline time.Time
	b.SendAppState = func(context.Context, appstate.PatchInfo) error {
		sends++
		if sends == 1 {
			return divergedAppStateErr(appstate.WAPatchRegular, appstate.ErrMismatchingLTHash)
		}
		return nil
	}
	b.FetchAppState = func(ctx context.Context, _ appstate.WAPatchName, _, _ bool) error {
		fetchDeadline, _ = ctx.Deadline()
		return nil
	}

	before := time.Now()
	if err := b.sendAppState(context.Background(), appstate.PatchInfo{Type: appstate.WAPatchRegular}); err != nil {
		t.Fatal(err)
	}
	if fetchDeadline.IsZero() || fetchDeadline.After(before.Add(b.AppStateRepairBudget+time.Second)) {
		t.Fatalf("repair deadline not bounded by budget: %v", fetchDeadline)
	}
}

func TestBuildAppStateRecoveryRequestShape(t *testing.T) {
	msg := whatsmeow.BuildAppStateRecoveryRequest(appstate.WAPatchRegularHigh)
	req := msg.GetProtocolMessage().GetPeerDataOperationRequestMessage()
	if msg.GetProtocolMessage().GetType() != waE2E.ProtocolMessage_PEER_DATA_OPERATION_REQUEST_MESSAGE {
		t.Fatalf("unexpected protocol message type: %v", msg.GetProtocolMessage().GetType())
	}
	if req.GetPeerDataOperationRequestType() != waE2E.PeerDataOperationRequestType_COMPANION_SYNCD_SNAPSHOT_FATAL_RECOVERY {
		t.Fatalf("unexpected peer operation type: %v", req.GetPeerDataOperationRequestType())
	}
	if got := req.GetSyncdCollectionFatalRecoveryRequest().GetCollectionName(); got != string(appstate.WAPatchRegularHigh) {
		t.Fatalf("collection name = %q, want %q", got, appstate.WAPatchRegularHigh)
	}
}

func TestAppStateRepairHooksWiredOnBridge(t *testing.T) {
	client := newTestClient(nil)
	b := newBridge(client, newTestMessageStore(t), testLogger(), "", nil, bridgeSwitches{})
	t.Cleanup(func() { b.Shutdown(2 * time.Second) })
	if b.FetchAppState == nil || b.RequestAppStateRecovery == nil {
		t.Fatalf("newBridge missing app-state repair hooks: fetch=%v recovery=%v", b.FetchAppState != nil, b.RequestAppStateRecovery != nil)
	}
	b.bindRuntimeClient()
	if b.FetchAppState == nil || b.RequestAppStateRecovery == nil {
		t.Fatalf("bindRuntimeClient missing app-state repair hooks: fetch=%v recovery=%v", b.FetchAppState != nil, b.RequestAppStateRecovery != nil)
	}
	nilBridge := testBridge(t, nil, newTestMessageStore(t), testLogger())
	if err := nilBridge.requestAppStateRecovery(context.Background(), appstate.WAPatchRegular); !errors.Is(err, whatsmeow.ErrClientIsNil) {
		t.Fatalf("requestAppStateRecovery(nil client) = %v, want ErrClientIsNil", err)
	}
}
