package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waSyncdSnapshotRecovery"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func divergedAppStateErr(collection appstate.WAPatchName, cause error) error {
	mainErr := fmt.Errorf("%w (%s): <error code=\"409\" text=\"conflict\"/>", whatsmeow.ErrAppStateUpdate, collection)
	decodeErr := fmt.Errorf("failed to decode app state %s patches: failed to verify patch v148: %w", collection, cause)
	return fmt.Errorf("%w (also, applying patches in the response failed: %w)", mainErr, decodeErr)
}

func seedArchiveChatRow(t *testing.T, store *MessageStore, chat string) {
	t.Helper()
	seedChats(t, store, chat)
	if err := store.StoreMessage(storedMessage{
		ID:        "M1",
		ChatJID:   chat,
		Sender:    chat,
		Content:   "hello",
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func newRealSessionClient(t *testing.T) (*whatsmeow.Client, *sqlstore.Container) {
	t.Helper()
	testStoreDir(t)
	db, err := openSessionDB()
	if err != nil {
		t.Fatal(err)
	}
	container := sqlstore.NewWithDB(db, "sqlite", testLogger())
	t.Cleanup(func() { _ = container.Close() })
	if err := container.Upgrade(context.Background()); err != nil {
		t.Fatal(err)
	}
	device := container.NewDevice()
	jid := types.NewJID("5511999999999", types.DefaultUserServer)
	device.ID = &jid
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte{1},
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := device.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	return newRuntimeClient(device, testLogger()), container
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

		var sends, resyncs, resets, recoveries int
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
		b.ResetAppStateVersion = func(_ context.Context, name appstate.WAPatchName) error {
			resets++
			if name != patch.Type {
				t.Errorf("reset requested for %q, want %q", name, patch.Type)
			}
			return nil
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
		if sends != 2 || resyncs != 1 || resets != 1 || recoveries != 1 {
			t.Fatalf("sends=%d resyncs=%d resets=%d recoveries=%d, want 2/1/1/1", sends, resyncs, resets, recoveries)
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

	t.Run("version reset failure skips recovery request and retry", func(t *testing.T) {
		b := testBridge(t, nil, newTestMessageStore(t), &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 5 * time.Second

		var sends, recoveries int
		b.SendAppState = func(context.Context, appstate.PatchInfo) error {
			sends++
			return diverged
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			return syncMismatch
		}
		resetErr := errors.New("sqlite busy")
		b.ResetAppStateVersion = func(context.Context, appstate.WAPatchName) error {
			return resetErr
		}
		b.RequestAppStateRecovery = func(context.Context, appstate.WAPatchName) error {
			recoveries++
			return nil
		}
		err := b.sendAppState(context.Background(), patch)
		if !errors.Is(err, resetErr) || !appStateDefinitelyNotApplied(err) || sends != 1 || recoveries != 0 {
			t.Fatalf("err=%v notApplied=%v sends=%d recoveries=%d", err, appStateDefinitelyNotApplied(err), sends, recoveries)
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

	t.Run("disconnect during full resync skips retry", func(t *testing.T) {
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

func TestAppStateRetryHeadroomPreventsAmbiguous502(t *testing.T) {
	if defaultAppStateRepairBudget >= archiveDeadline || defaultAppStateRepairBudget >= profileCallTimeout {
		t.Fatalf("defaultAppStateRepairBudget=%s must fit inside 20s handler deadlines", defaultAppStateRepairBudget)
	}
	if defaultAppStateRecoveryTimeout > defaultAppStateRepairBudget-defaultAppStateRetryHeadroom {
		t.Fatalf("defaultAppStateRecoveryTimeout=%s exceeds repair budget minus headroom (%s)",
			defaultAppStateRecoveryTimeout, defaultAppStateRepairBudget-defaultAppStateRetryHeadroom)
	}

	t.Run("caller deadline within retry headroom skips resync and returns HTTP 503", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedArchiveChatRow(t, store, archiveTestChat)
		b := testBridge(t, nil, store, &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRetryHeadroom = 500 * time.Millisecond

		var sends, resyncs int
		b.SendAppState = func(_ context.Context, patch appstate.PatchInfo) error {
			sends++
			return divergedAppStateErr(patch.Type, appstate.ErrMismatchingLTHash)
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			resyncs++
			return nil
		}

		deps := archiveDeps{
			store: store, policy: chatPolicy{}, connected: b.Connected,
			resolve: func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) },
			send:    b.sendAppState,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"chat_jid":"`+archiveTestChat+`","archived":true}`)).WithContext(ctx)
		handleArchiveChat(deps)(rec, req)

		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "not applied; safe to retry") || strings.Contains(rec.Body.String(), "unknown") {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if sends != 1 || resyncs != 0 {
			t.Fatalf("sends=%d resyncs=%d, want 1/0", sends, resyncs)
		}
	})

	t.Run("repair exhausting headroom skips retry and returns HTTP 503 instead of 502", func(t *testing.T) {
		store := newTestMessageStore(t)
		seedArchiveChatRow(t, store, archiveTestChat)
		b := testBridge(t, nil, store, &recordingLogger{})
		b.Connected = func() bool { return true }
		b.AppStateRepairBudget = 500 * time.Millisecond
		b.AppStateRetryHeadroom = 350 * time.Millisecond

		var sends, resyncs int
		b.SendAppState = func(_ context.Context, patch appstate.PatchInfo) error {
			sends++
			return divergedAppStateErr(patch.Type, appstate.ErrMismatchingLTHash)
		}
		b.FetchAppState = func(repairCtx context.Context, _ appstate.WAPatchName, _, _ bool) error {
			resyncs++
			// Simulate a resync that returns right as repairCtx hits the reserved retry headroom.
			<-repairCtx.Done()
			return nil
		}

		deps := archiveDeps{
			store: store, policy: chatPolicy{}, connected: b.Connected,
			resolve: func(_ context.Context, raw string) (types.JID, error) { return types.ParseJID(raw) },
			send:    b.sendAppState,
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"chat_jid":"`+archiveTestChat+`","archived":true}`))
		handleArchiveChat(deps)(rec, req)

		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "not applied; safe to retry") || strings.Contains(rec.Body.String(), "unknown") {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if sends != 1 || resyncs != 1 {
			t.Fatalf("sends=%d resyncs=%d, want 1/1", sends, resyncs)
		}
	})
}

func TestAppStateDisconnectedBeforeFullResyncPreservesSQLiteVersion(t *testing.T) {
	client, _ := newRealSessionClient(t)
	b := testBridge(t, client, newTestMessageStore(t), &recordingLogger{})
	b.bindRuntimeClient()

	var connected atomic.Bool
	connected.Store(true)
	b.Connected = connected.Load

	ctx := context.Background()
	var seedHash [128]byte
	seedHash[0] = 0xAB
	if err := client.Store.AppState.PutAppStateVersion(ctx, string(appstate.WAPatchRegularHigh), 148, seedHash); err != nil {
		t.Fatal(err)
	}

	b.SendAppState = func(_ context.Context, patch appstate.PatchInfo) error {
		connected.Store(false)
		return divergedAppStateErr(patch.Type, appstate.ErrMismatchingLTHash)
	}

	err := b.sendAppState(ctx, appstate.PatchInfo{Type: appstate.WAPatchRegularHigh})
	if !errors.Is(err, whatsmeow.ErrAppStateUpdate) || !errors.Is(err, whatsmeow.ErrNotConnected) || !appStateDefinitelyNotApplied(err) {
		t.Fatalf("err=%v notApplied=%v", err, appStateDefinitelyNotApplied(err))
	}

	version, hash, err := client.Store.AppState.GetAppStateVersion(ctx, string(appstate.WAPatchRegularHigh))
	if err != nil {
		t.Fatal(err)
	}
	if version != 148 || hash != seedHash {
		t.Fatalf("disconnected full resync wiped SQLite app-state version: version=%d hash[0]=%#x", version, hash[0])
	}
}

func TestAppStatePhoneRecoveryClearsPartialVersionInRealSQLite(t *testing.T) {
	client, _ := newRealSessionClient(t)
	b := testBridge(t, client, newTestMessageStore(t), &recordingLogger{})
	b.bindRuntimeClient()
	b.Connected = func() bool { return true }
	b.installClient(client, true, make(chan bool, 1))
	b.AppStateRecoveryTimeout = 5 * time.Second

	ctx := context.Background()
	var staleHash [128]byte
	staleHash[0] = 0x11
	if err := client.Store.AppState.PutAppStateVersion(ctx, string(appstate.WAPatchRegularHigh), 148, staleHash); err != nil {
		t.Fatal(err)
	}

	var recoveredHash [128]byte
	recoveredHash[0] = 0x22
	rawSnapshot, err := proto.Marshal(&waSyncdSnapshotRecovery.SyncdSnapshotRecovery{
		Version:          &waSyncdSnapshotRecovery.SyncdVersion{Version: proto.Uint64(148)},
		CollectionName:   proto.String(string(appstate.WAPatchRegularHigh)),
		CollectionLthash: recoveredHash[:],
	})
	if err != nil {
		t.Fatal(err)
	}

	var sends, resyncs, recoveries int
	b.SendAppState = func(_ context.Context, patch appstate.PatchInfo) error {
		sends++
		if sends == 1 {
			return divergedAppStateErr(patch.Type, appstate.ErrMismatchingLTHash)
		}
		return nil
	}
	b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
		resyncs++
		// Leave partial version 148 in SQLite, matching a snapshot+failed-patch full resync.
		return fmt.Errorf("failed to decode app state regular_high patches: %w", appstate.ErrMismatchingPatchMAC)
	}
	b.RequestAppStateRecovery = func(reqCtx context.Context, name appstate.WAPatchName) error {
		recoveries++
		version, _, err := client.Store.AppState.GetAppStateVersion(reqCtx, string(name))
		if err != nil {
			t.Fatalf("GetAppStateVersion before recovery: %v", err)
		}
		if version != 0 {
			t.Fatalf("partial version was not cleared before RequestAppStateRecovery: version=%d", version)
		}
		//nolint:staticcheck // Exercise the pinned SDK's real HandleAppStateRecovery against SQLite without a paired phone.
		ok := client.DangerousInternals().HandleAppStateRecovery(reqCtx, "REC-148", []*waE2E.PeerDataOperationRequestResponseMessage_PeerDataOperationResult{{
			SyncdSnapshotFatalRecoveryResponse: &waE2E.PeerDataOperationRequestResponseMessage_PeerDataOperationResult_SyncDSnapshotFatalRecoveryResponse{
				CollectionSnapshot: rawSnapshot,
				IsCompressed:       proto.Bool(false),
			},
		}})
		if !ok {
			t.Fatal("real HandleAppStateRecovery reported handler failure")
		}
		return nil
	}

	if err := b.sendAppState(ctx, appstate.PatchInfo{Type: appstate.WAPatchRegularHigh}); err != nil {
		t.Fatalf("sendAppState failed after real HandleAppStateRecovery: %v", err)
	}
	if sends != 2 || resyncs != 1 || recoveries != 1 {
		t.Fatalf("sends=%d resyncs=%d recoveries=%d, want 2/1/1", sends, resyncs, recoveries)
	}
	version, hash, err := client.Store.AppState.GetAppStateVersion(ctx, string(appstate.WAPatchRegularHigh))
	if err != nil {
		t.Fatal(err)
	}
	if version != 148 || hash != recoveredHash {
		t.Fatalf("recovered SQLite state mismatch: version=%d hash[0]=%#x", version, hash[0])
	}
}

func TestAppStateRecoveryAbortsOnLifecycleAndSessionEvents(t *testing.T) {
	patch := appstate.PatchInfo{Type: appstate.WAPatchRegularHigh}
	diverged := divergedAppStateErr(patch.Type, appstate.ErrMismatchingLTHash)
	syncMismatch := fmt.Errorf("failed to decode app state regular_high patches: %w", appstate.ErrMismatchingPatchMAC)

	for _, tc := range []struct {
		name  string
		event any
	}{
		{"LoggedOut 401", &events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}},
		{"Disconnected", &events.Disconnected{}},
		{"StreamReplaced", &events.StreamReplaced{}},
		{"StreamError", &events.StreamError{Code: "515"}},
		{"TemporaryBan", &events.TemporaryBan{Code: events.TempBanSentToTooManyPeople}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := testBridge(t, newTestClient(nil), newTestMessageStore(t), &recordingLogger{})
			b.Connected = func() bool { return true }
			b.AppStateRecoveryTimeout = 10 * time.Second
			b.StreamReplacedDelay = 10 * time.Second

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

			b.handleEvent(tc.event, make(chan bool, 1))

			select {
			case err := <-done:
				if !errors.Is(err, whatsmeow.ErrNotConnected) || !appStateDefinitelyNotApplied(err) || sends != 1 {
					t.Fatalf("err=%v notApplied=%v sends=%d", err, appStateDefinitelyNotApplied(err), sends)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("recovery wait did not abort on %s", tc.name)
			}
		})
	}

	t.Run("POST /operator/v1/logout aborts phone recovery instead of returning 503 client_busy", func(t *testing.T) {
		b := newSettingsBridge(t)
		seedArchiveChatRow(t, b.Store, archiveTestChat)
		chatJID, _ := types.ParseJID(archiveTestChat)
		client := newTestClient(&mockLIDStore{
			lidByPN: map[types.JID]types.JID{chatJID: types.NewJID("100000000000001", types.HiddenUserServer)},
		})
		b.Client = client
		b.bindRuntimeClient()
		b.installClient(client, true, make(chan bool, 1))
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 10 * time.Second
		b.logoutDrainTimeout = 500 * time.Millisecond
		b.logoutClient = func(context.Context) error { return nil }
		b.wipeSession = func(context.Context) error { return nil }

		b.SendAppState = func(_ context.Context, p appstate.PatchInfo) error {
			return divergedAppStateErr(p.Type, appstate.ErrMismatchingLTHash)
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			return syncMismatch
		}
		b.ResetAppStateVersion = func(context.Context, appstate.WAPatchName) error { return nil }
		requested := make(chan struct{})
		b.RequestAppStateRecovery = func(context.Context, appstate.WAPatchName) error {
			close(requested)
			return nil
		}

		const token = "fake-data-plane-token-0123456789abcdef" //nolint:gosec // Public fake HTTP token for test fixture.
		restServer := httptest.NewServer(b.runtimeRESTHandler(8080, token))
		t.Cleanup(restServer.Close)

		archiveDone := make(chan int, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodPost, restServer.URL+"/api/chat/archive", strings.NewReader(`{"chat_jid":"`+archiveTestChat+`","archived":true}`))
			req.Host = "127.0.0.1:8080"
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := restServer.Client().Do(req)
			if err != nil {
				archiveDone <- -1
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			archiveDone <- resp.StatusCode
		}()

		select {
		case <-requested:
		case <-time.After(2 * time.Second):
			t.Fatal("archive request did not reach phone recovery wait")
		}

		p := newOperatorPairing(b.ctx, b, newFakeOperatorClient(), nil, func() bool { return true }, b.Connected, io.Discard, make(chan bool, 1))
		opHandler := newOperatorHandler(operatorConfig{Bind: "127.0.0.1", Port: 8090, Token: fakeOperatorToken, AllowedHosts: "127.0.0.1"}, p.routes(), b.Log)
		opRec := httptest.NewRecorder()
		opReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/operator/v1/logout", strings.NewReader(`{"after":"idle"}`))
		opReq.Host = "127.0.0.1:8090"
		opReq.Header.Set("Authorization", "Bearer "+fakeOperatorToken)
		opHandler.ServeHTTP(opRec, opReq)

		if opRec.Code != http.StatusOK || !strings.Contains(opRec.Body.String(), `"local_session_wiped":true`) {
			t.Fatalf("operator logout failed while recovery was waiting: status=%d body=%s", opRec.Code, opRec.Body.String())
		}
		select {
		case code := <-archiveDone:
			if code != http.StatusServiceUnavailable {
				t.Fatalf("aborted archive status=%d, want 503", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("archive request did not exit after operator logout")
		}
	})

	t.Run("installClient aborts phone recovery instead of stalling handoff", func(t *testing.T) {
		chatJID, _ := types.ParseJID(archiveTestChat)
		first := newTestClient(&mockLIDStore{
			lidByPN: map[types.JID]types.JID{chatJID: types.NewJID("100000000000001", types.HiddenUserServer)},
		})
		second := newTestClient(&mockLIDStore{})
		b := testBridge(t, first, newTestMessageStore(t), &recordingLogger{})
		seedArchiveChatRow(t, b.Store, archiveTestChat)
		b.bindRuntimeClient()
		reconnect := make(chan bool, 1)
		b.installClient(first, true, reconnect)
		b.Connected = func() bool { return true }
		b.AppStateRecoveryTimeout = 10 * time.Second

		b.SendAppState = func(_ context.Context, p appstate.PatchInfo) error {
			return divergedAppStateErr(p.Type, appstate.ErrMismatchingLTHash)
		}
		b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
			return syncMismatch
		}
		b.ResetAppStateVersion = func(context.Context, appstate.WAPatchName) error { return nil }
		requested := make(chan struct{})
		b.RequestAppStateRecovery = func(context.Context, appstate.WAPatchName) error {
			close(requested)
			return nil
		}

		const token = "fake-data-plane-token-0123456789abcdef" //nolint:gosec // Public fake HTTP token for test fixture.
		restServer := httptest.NewServer(b.runtimeRESTHandler(8080, token))
		t.Cleanup(restServer.Close)

		archiveDone := make(chan int, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodPost, restServer.URL+"/api/chat/archive", strings.NewReader(`{"chat_jid":"`+archiveTestChat+`","archived":true}`))
			req.Host = "127.0.0.1:8080"
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := restServer.Client().Do(req)
			if err != nil {
				archiveDone <- -1
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			archiveDone <- resp.StatusCode
		}()

		select {
		case <-requested:
		case <-time.After(2 * time.Second):
			t.Fatal("archive request did not reach phone recovery wait")
		}

		handoffDone := make(chan struct{})
		go func() {
			b.installClient(second, true, reconnect)
			close(handoffDone)
		}()

		select {
		case <-handoffDone:
		case <-time.After(2 * time.Second):
			t.Fatal("installClient stalled behind waiting phone recovery")
		}
		select {
		case code := <-archiveDone:
			if code != http.StatusServiceUnavailable {
				t.Fatalf("aborted archive status=%d, want 503", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("archive request did not finish after installClient")
		}
		if b.currentClient() != second {
			t.Fatal("installClient did not publish replacement client")
		}
	})
}

func TestFetchAppStateSyncDispatchDoesNotDeadlockBehindQueuedInstallClient(t *testing.T) {
	chatJID, _ := types.ParseJID(archiveTestChat)
	first := newTestClient(&mockLIDStore{
		lidByPN: map[types.JID]types.JID{chatJID: types.NewJID("100000000000001", types.HiddenUserServer)},
	})
	second := newTestClient(&mockLIDStore{})
	b := testBridge(t, first, newTestMessageStore(t), &recordingLogger{})
	seedArchiveChatRow(t, b.Store, archiveTestChat)
	b.bindRuntimeClient()
	reconnect := make(chan bool, 1)
	b.installClient(first, true, reconnect)
	b.Connected = func() bool { return true }

	enteredFetch := make(chan struct{})
	releaseFetch := make(chan struct{})
	var sends atomic.Int32

	b.SendAppState = func(_ context.Context, p appstate.PatchInfo) error {
		sends.Add(1)
		return divergedAppStateErr(p.Type, appstate.ErrMismatchingLTHash)
	}
	b.FetchAppState = func(context.Context, appstate.WAPatchName, bool, bool) error {
		close(enteredFetch)
		<-releaseFetch
		// Mirrors whatsmeow.Client.FetchAppState calling cli.dispatchEvent synchronously
		// on the caller's goroutine while runtimeRESTHandler holds clientGate.RLock().
		b.handleClientEvent(first, &events.LabelEdit{
			LabelID:   "77",
			Timestamp: time.Now(),
			Action:    &waSyncAction.LabelEditAction{Name: proto.String("Urgent"), Color: proto.Int32(1)},
		}, reconnect)
		b.handleClientEvent(first, &events.AppStateSyncComplete{Name: appstate.WAPatchRegularLow, Version: 148}, reconnect)
		return nil
	}

	const token = "fake-data-plane-token-0123456789abcdef" //nolint:gosec // Public fake HTTP token for test fixture.
	server := httptest.NewServer(b.runtimeRESTHandler(8080, token))
	t.Cleanup(server.Close)

	archiveDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, server.URL+"/api/chat/archive", strings.NewReader(`{"chat_jid":"`+archiveTestChat+`","archived":true}`))
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := server.Client().Do(req)
		if err != nil {
			archiveDone <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		archiveDone <- resp.StatusCode
	}()

	select {
	case <-enteredFetch:
	case <-time.After(2 * time.Second):
		t.Fatal("archive request did not enter FetchAppState")
	}

	handoffDone := make(chan struct{})
	go func() {
		b.installClient(second, true, reconnect)
		close(handoffDone)
	}()

	// Prove installClient's clientGate.Lock() writer is genuinely queued on sync.RWMutex.
	deadline := time.Now().Add(2 * time.Second)
	for b.clientGate.TryRLock() {
		b.clientGate.RUnlock()
		if time.Now().After(deadline) {
			close(releaseFetch)
			t.Fatal("installClient writer did not queue on clientGate")
		}
		runtime.Gosched()
	}

	close(releaseFetch)

	select {
	case <-handoffDone:
	case <-time.After(2 * time.Second):
		t.Fatal("synchronous FetchAppState event dispatch deadlocked behind queued installClient writer")
	}
	select {
	case code := <-archiveDone:
		if code != http.StatusServiceUnavailable {
			t.Fatalf("archive status=%d, want 503 after pending handoff skipped retry", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("archive request did not complete after FetchAppState returned")
	}

	labels, err := b.Store.listLabels(nil, true)
	if err != nil || len(labels) != 1 || labels[0].ID != "77" || labels[0].Name != "Urgent" {
		t.Fatalf("synchronous FetchAppState callback was not applied: labels=%+v err=%v", labels, err)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("sends=%d, want 1 (retry skipped while handoff pending)", got)
	}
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
	b.AppStateRetryHeadroom = 500 * time.Millisecond

	var sends int
	var fetchDeadline, retryDeadline time.Time
	b.SendAppState = func(ctx context.Context, _ appstate.PatchInfo) error {
		sends++
		if sends == 1 {
			return divergedAppStateErr(appstate.WAPatchRegular, appstate.ErrMismatchingLTHash)
		}
		retryDeadline, _ = ctx.Deadline()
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
	if fetchDeadline.IsZero() || retryDeadline.IsZero() || !fetchDeadline.Before(retryDeadline) {
		t.Fatalf("expected repair deadline before retry deadline: fetch=%v retry=%v", fetchDeadline, retryDeadline)
	}
	if retryDeadline.After(before.Add(b.AppStateRepairBudget + time.Second)) {
		t.Fatalf("retry deadline not bounded by budget: %v", retryDeadline)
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
	if b.FetchAppState == nil || b.RequestAppStateRecovery == nil || b.ResetAppStateVersion == nil {
		t.Fatalf("newBridge missing app-state repair hooks: fetch=%v recovery=%v reset=%v",
			b.FetchAppState != nil, b.RequestAppStateRecovery != nil, b.ResetAppStateVersion != nil)
	}
	b.bindRuntimeClient()
	if b.FetchAppState == nil || b.RequestAppStateRecovery == nil || b.ResetAppStateVersion == nil {
		t.Fatalf("bindRuntimeClient missing app-state repair hooks: fetch=%v recovery=%v reset=%v",
			b.FetchAppState != nil, b.RequestAppStateRecovery != nil, b.ResetAppStateVersion != nil)
	}
	nilBridge := testBridge(t, nil, newTestMessageStore(t), testLogger())
	if err := nilBridge.requestAppStateRecovery(context.Background(), appstate.WAPatchRegular); !errors.Is(err, whatsmeow.ErrClientIsNil) {
		t.Fatalf("requestAppStateRecovery(nil client) = %v, want ErrClientIsNil", err)
	}
	if err := nilBridge.resetAppStateVersion(context.Background(), appstate.WAPatchRegular); !errors.Is(err, whatsmeow.ErrClientIsNil) {
		t.Fatalf("resetAppStateVersion(nil client) = %v, want ErrClientIsNil", err)
	}
}
