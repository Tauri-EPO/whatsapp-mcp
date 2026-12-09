package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeWebhookClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeWebhookClock(start time.Time) *fakeWebhookClock {
	return &fakeWebhookClock{now: start.UTC()}
}

func (c *fakeWebhookClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeWebhookClock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at.UTC()
}

func waitWebhookCondition(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(webhookSettle)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func failOneWebhookEvent(t *testing.T, rw *runtimeWebhook, receipts <-chan signedWebhookReceipt, expectedAttempts int, wantTotalFailures uint64) {
	t.Helper()
	rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	for range expectedAttempts {
		_ = receiveWebhook(t, receipts)
	}
	waitWebhookCondition(t, "failed event to settle", func() bool {
		return rw.failures.Load() >= wantTotalFailures && rw.snapshot().Queued == 0
	})
}

func TestRuntimeWebhookPolicyDefaults(t *testing.T) {
	rw := newRuntimeWebhook(t.Context(), runtimeWebhookOptions{})
	if rw.now == nil {
		t.Fatal("default now is nil")
	}
	if rw.failureWindow != 24*time.Hour {
		t.Fatalf("failureWindow=%s want 24h", rw.failureWindow)
	}
	if rw.authFailureLimit != 5 {
		t.Fatalf("authFailureLimit=%d want 5", rw.authFailureLimit)
	}
	if rw.maxRetryAfter != 60*time.Second {
		t.Fatalf("maxRetryAfter=%s want 60s", rw.maxRetryAfter)
	}
	if rw.wait == nil {
		t.Fatal("default wait is nil")
	}
	if !rw.wait(t.Context(), time.Nanosecond) {
		t.Fatal("default wait returned false after duration elapsed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if rw.wait(ctx, time.Hour) {
		t.Fatal("default wait returned true on already-cancelled context")
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	done := make(chan bool, 1)
	go func() { done <- rw.wait(ctx2, time.Hour) }()
	cancel2()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("default wait returned true after cancellation")
		}
	case <-time.After(webhookSettle):
		t.Fatal("default wait did not return on context cancel")
	}
}

func TestRuntimeWebhookFailureWindowRequiresBothCountAndDuration(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	t.Run("50 failures under 24h stay enabled until window elapses", func(t *testing.T) {
		var status atomic.Int32
		status.Store(http.StatusInternalServerError)
		b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
		rw := b.RuntimeWebhook
		clock := newFakeWebhookClock(t0)
		rw.options.FailureLimit = 50
		rw.now = clock.Now
		rw.wait = func(context.Context, time.Duration) bool { return true }
		configureWebhookHTTP(t, server, destination)

		for i := range 50 {
			switch i {
			case 0:
				clock.Set(t0)
			case 49:
				clock.Set(t0.Add(24*time.Hour - time.Second))
			default:
				clock.Set(t0.Add(time.Duration(i) * time.Minute))
			}
			failOneWebhookEvent(t, rw, receipts, 5, uint64(i+1))
		}
		s := rw.snapshot()
		wantLast := t0.Add(24*time.Hour - time.Second)
		if !s.Enabled || s.Failures != 50 || s.Reason != "http_500" {
			t.Fatalf("50 failures under 24h disabled or wrong count: %+v", s)
		}
		if s.FailingSince == nil || !s.FailingSince.Equal(t0) || s.FailingSince.Location() != time.UTC {
			t.Fatalf("FailingSince=%v want %v UTC", s.FailingSince, t0)
		}
		if s.LastFailureAt == nil || !s.LastFailureAt.Equal(wantLast) || s.LastFailureAt.Location() != time.UTC {
			t.Fatalf("LastFailureAt=%v want %v UTC", s.LastFailureAt, wantLast)
		}
		if s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusInternalServerError {
			t.Fatalf("LastFailureStatus=%v want 500", s.LastFailureStatus)
		}

		// Snapshot pointers must not alias internal mutable state.
		*s.FailingSince = time.Unix(0, 0).UTC()
		*s.LastFailureAt = time.Unix(0, 0).UTC()
		*s.LastFailureStatus = 418
		fresh := rw.snapshot()
		if !fresh.FailingSince.Equal(t0) || !fresh.LastFailureAt.Equal(wantLast) || *fresh.LastFailureStatus != http.StatusInternalServerError {
			t.Fatalf("snapshot shared mutable pointers: %+v", fresh)
		}

		// Crossing 24h on the next failure disables the webhook.
		tDisable := t0.Add(24 * time.Hour)
		clock.Set(tDisable)
		failOneWebhookEvent(t, rw, receipts, 5, 51)
		s = rw.snapshot()
		if s.Enabled || s.Failures != 51 || s.Reason != "http_500" {
			t.Fatalf("crossing 24h at >=50 failures did not disable: %+v", s)
		}
		if s.FailingSince == nil || !s.FailingSince.Equal(t0) || s.LastFailureAt == nil || !s.LastFailureAt.Equal(tDisable) || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusInternalServerError {
			t.Fatalf("period fields wrong after disable: %+v", s)
		}
	})

	t.Run("49 failures over 24h stay enabled and 50th disables and drains queue", func(t *testing.T) {
		var blockFirst atomic.Bool
		started, release := make(chan struct{}), make(chan struct{})
		b, server, destination, receipts, logger := runtimeWebhookFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
			if blockFirst.CompareAndSwap(true, false) {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			w.WriteHeader(http.StatusBadRequest)
		})
		rw := b.RuntimeWebhook
		clock := newFakeWebhookClock(t0)
		rw.options.FailureLimit = 50
		rw.now = clock.Now
		rw.wait = func(context.Context, time.Duration) bool { return true }
		configureWebhookHTTP(t, server, destination)

		for i := range 49 {
			if i == 0 {
				clock.Set(t0)
			} else {
				clock.Set(t0.Add(25*time.Hour + time.Duration(i)*time.Second))
			}
			failOneWebhookEvent(t, rw, receipts, 1, uint64(i+1))
		}
		s := rw.snapshot()
		if !s.Enabled || s.Failures != 49 || s.FailingSince == nil || !s.FailingSince.Equal(t0) {
			t.Fatalf("49 failures over 24h disabled early: %+v", s)
		}

		// Hold the 50th failure in flight, queue 3 more events, then release and verify drain.
		t50 := t0.Add(26 * time.Hour)
		clock.Set(t50)
		blockFirst.Store(true)
		rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
		select {
		case <-started:
		case <-time.After(webhookSettle):
			t.Fatal("50th request did not reach receiver")
		}
		for range 3 {
			rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
		}
		close(release)
		_ = receiveWebhook(t, receipts)
		waitWebhookCondition(t, "disable and drain", func() bool {
			snap := rw.snapshot()
			return !snap.Enabled && snap.Queued == 0 && snap.Dropped == 53
		})
		s = rw.snapshot()
		if s.Enabled || s.Failures != 50 || s.Reason != "http_400" || s.Queued != 0 || s.Dropped != 53 {
			t.Fatalf("50th failure over 24h state wrong: %+v", s)
		}
		if s.FailingSince == nil || !s.FailingSince.Equal(t0) || s.LastFailureAt == nil || !s.LastFailureAt.Equal(t50) || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusBadRequest {
			t.Fatalf("period fields wrong on 50th failure: %+v", s)
		}
		logs := logger.String()
		if !strings.Contains(logs, "[ERROR] Runtime webhook automatically disabled") {
			t.Fatalf("missing disable error log: %s", logs)
		}
		for _, private := range []string{destination, fakeWebhookSecret} {
			if strings.Contains(logs, private) {
				t.Fatal("disable log leaked receiver URL or secret")
			}
		}
	})
}

func TestRuntimeWebhookSuccessResetsPeriodAndPreservesFailureHistory(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
	rw := b.RuntimeWebhook
	clock := newFakeWebhookClock(t0)
	rw.options.FailureLimit = 50
	rw.now = clock.Now
	rw.wait = func(context.Context, time.Duration) bool { return true }
	configureWebhookHTTP(t, server, destination)

	// 4 consecutive 401s (just below auth cutoff).
	tFail := t0.Add(3 * time.Minute)
	for i := range 4 {
		clock.Set(t0.Add(time.Duration(i) * time.Minute))
		failOneWebhookEvent(t, rw, receipts, 1, uint64(i+1))
	}
	s := rw.snapshot()
	if !s.Enabled || s.Failures != 4 || s.FailingSince == nil || !s.FailingSince.Equal(t0) || s.LastFailureAt == nil || !s.LastFailureAt.Equal(tFail) || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusUnauthorized {
		t.Fatalf("pre-success state wrong: %+v", s)
	}

	// 2xx resets Failures, FailingSince, Reason, authFailures, and preserves LastFailureAt / LastFailureStatus.
	tOk := t0.Add(23 * time.Hour)
	clock.Set(tOk)
	status.Store(http.StatusNoContent)
	rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	_ = receiveWebhook(t, receipts)
	waitWebhookCondition(t, "2xx success recorded", func() bool {
		snap := rw.snapshot()
		return snap.LastSuccess != nil && snap.LastSuccess.Equal(tOk)
	})
	s = rw.snapshot()
	if !s.Enabled || s.Failures != 0 || s.FailingSince != nil || s.Reason != "" {
		t.Fatalf("2xx did not reset failure period: %+v", s)
	}
	if s.LastFailureAt == nil || !s.LastFailureAt.Equal(tFail) || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusUnauthorized {
		t.Fatalf("2xx did not preserve failure history: %+v", s)
	}

	// Verify snapshot pointer isolation for LastSuccess too.
	*s.LastSuccess = time.Unix(0, 0).UTC()
	if !rw.snapshot().LastSuccess.Equal(tOk) {
		t.Fatal("snapshot shared LastSuccess pointer")
	}

	// Subsequent 4x 401 does NOT trigger auth_rejected because 2xx reset authFailures.
	tNewWindow := t0.Add(24 * time.Hour)
	status.Store(http.StatusUnauthorized)
	for i := range 4 {
		clock.Set(tNewWindow.Add(time.Duration(i) * time.Second))
		failOneWebhookEvent(t, rw, receipts, 1, uint64(5+i))
	}
	if s = rw.snapshot(); !s.Enabled || s.Failures != 4 || s.FailingSince == nil || !s.FailingSince.Equal(tNewWindow) {
		t.Fatalf("fresh window/auth streak not started after 2xx: %+v", s)
	}

	// 46 more 500s (total 50 failures) within 23h59m59s of tNewWindow still stay enabled.
	status.Store(http.StatusBadRequest)
	for i := range 46 {
		clock.Set(tNewWindow.Add(24*time.Hour - time.Second))
		failOneWebhookEvent(t, rw, receipts, 1, uint64(9+i))
	}
	if s = rw.snapshot(); !s.Enabled || s.Failures != 50 || !s.FailingSince.Equal(tNewWindow) {
		t.Fatalf("fresh 24h window was not respected: %+v", s)
	}

	// PUT reconfiguration resets all period and history fields.
	configureWebhookHTTP(t, server, destination)
	s = rw.snapshot()
	if !s.Enabled || s.Failures != 0 || s.FailingSince != nil || s.LastFailureAt != nil || s.LastFailureStatus != nil || s.LastSuccess != nil || s.Reason != "" {
		t.Fatalf("configure did not reset state: %+v", s)
	}

	// DELETE also resets everything.
	clock.Set(tNewWindow.Add(48 * time.Hour))
	failOneWebhookEvent(t, rw, receipts, 1, 55)
	if code, _ := webhookOperatorRequest(t, server, http.MethodDelete, "/operator/v1/webhook", ""); code != 204 {
		t.Fatalf("delete=%d", code)
	}
	s = rw.snapshot()
	if s.Enabled || s.Failures != 0 || s.FailingSince != nil || s.LastFailureAt != nil || s.LastFailureStatus != nil || s.LastSuccess != nil || s.Reason != "" {
		t.Fatalf("remove did not reset state: %+v", s)
	}
}

func TestRuntimeWebhookAuthRejectedEarlyCutoff(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)

	t.Run("5 consecutive 401/403 disables immediately with auth_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			codes      []int32
			wantStatus int
		}{
			{"five 401", []int32{401, 401, 401, 401, 401}, 401},
			{"mixed 401 and 403", []int32{401, 403, 401, 403, 403}, 403},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var status atomic.Int32
				var blockFifth atomic.Bool
				started, release := make(chan struct{}), make(chan struct{})
				b, server, destination, receipts, logger := runtimeWebhookFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
					if blockFifth.CompareAndSwap(true, false) {
						close(started)
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					w.WriteHeader(int(status.Load()))
				})
				rw := b.RuntimeWebhook
				clock := newFakeWebhookClock(t0)
				rw.options.FailureLimit = 50
				rw.now = clock.Now
				configureWebhookHTTP(t, server, destination)

				for i := range 4 {
					status.Store(tc.codes[i])
					clock.Set(t0.Add(time.Duration(i) * time.Second))
					failOneWebhookEvent(t, rw, receipts, 1, uint64(i+1))
					if s := rw.snapshot(); !s.Enabled || s.Failures != i+1 || s.Reason != "http_"+httpStatusText(tc.codes[i]) {
						t.Fatalf("disabled early on failure %d: %+v", i+1, s)
					}
				}
				status.Store(tc.codes[4])
				tLast := t0.Add(4 * time.Second)
				clock.Set(tLast)
				blockFifth.Store(true)
				rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text", MessageID: "FAKE-MSG-ID-AUTH"}, true)
				select {
				case <-started:
				case <-time.After(webhookSettle):
					t.Fatal("5th auth request did not reach receiver")
				}
				// Queue two events to verify drainLocked runs on auth_rejected disable.
				rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
				rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
				close(release)
				_ = receiveWebhook(t, receipts)
				waitWebhookCondition(t, "auth_rejected disable", func() bool {
					snap := rw.snapshot()
					return !snap.Enabled && snap.Queued == 0 && snap.Dropped == 7
				})
				s := rw.snapshot()
				if s.Enabled || s.Reason != "auth_rejected" || s.Failures != 5 || s.Queued != 0 || s.Dropped != 7 {
					t.Fatalf("auth_rejected state wrong: %+v", s)
				}
				if s.FailingSince == nil || !s.FailingSince.Equal(t0) || s.LastFailureAt == nil || !s.LastFailureAt.Equal(tLast) {
					t.Fatalf("period timestamps wrong: %+v", s)
				}
				if s.LastFailureStatus == nil || *s.LastFailureStatus != tc.wantStatus {
					t.Fatalf("LastFailureStatus=%v want %d", s.LastFailureStatus, tc.wantStatus)
				}
				logs := logger.String()
				if !strings.Contains(logs, "[ERROR] Runtime webhook automatically disabled") {
					t.Fatalf("missing ERROR log: %s", logs)
				}
				for _, private := range []string{destination, fakeWebhookSecret, "FAKE-MSG-ID-AUTH"} {
					if strings.Contains(logs, private) {
						t.Fatalf("auth disable log leaked %q", private)
					}
				}
			})
		}
	})

	t.Run("non-consecutive auth failures do not trigger auth_rejected", func(t *testing.T) {
		var status atomic.Int32
		b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
		rw := b.RuntimeWebhook
		clock := newFakeWebhookClock(t0)
		rw.options.FailureLimit = 50
		rw.now = clock.Now
		rw.wait = func(context.Context, time.Duration) bool { return true }
		configureWebhookHTTP(t, server, destination)

		// 4x 401 + 1x 500 + 4x 401 -> stays enabled (streak reset by 500).
		var total uint64
		for _, step := range []struct {
			code     int32
			attempts int
		}{
			{401, 1}, {401, 1}, {401, 1}, {401, 1},
			{500, 5},
			{401, 1}, {401, 1}, {401, 1}, {401, 1},
			{400, 1},
			{403, 1}, {403, 1}, {403, 1}, {403, 1},
		} {
			status.Store(step.code)
			total++
			clock.Set(t0.Add(time.Duration(total) * time.Second))
			failOneWebhookEvent(t, rw, receipts, step.attempts, total)
			if s := rw.snapshot(); !s.Enabled || s.Reason == "auth_rejected" {
				t.Fatalf("mixed streak triggered auth_rejected at step %d: %+v", total, s)
			}
		}
	})

	t.Run("49x 500 plus 1x 401 over 24h disables with http_401 not auth_rejected", func(t *testing.T) {
		var status atomic.Int32
		status.Store(http.StatusInternalServerError)
		b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
		rw := b.RuntimeWebhook
		clock := newFakeWebhookClock(t0)
		rw.options.FailureLimit = 50
		rw.now = clock.Now
		rw.wait = func(context.Context, time.Duration) bool { return true }
		configureWebhookHTTP(t, server, destination)

		for i := range 49 {
			clock.Set(t0.Add(time.Duration(i) * time.Minute))
			failOneWebhookEvent(t, rw, receipts, 5, uint64(i+1))
		}
		status.Store(http.StatusUnauthorized)
		clock.Set(t0.Add(24 * time.Hour))
		failOneWebhookEvent(t, rw, receipts, 1, 50)
		s := rw.snapshot()
		if s.Enabled || s.Failures != 50 || s.Reason != "http_401" || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusUnauthorized {
			t.Fatalf("49x500 + 1x401 wrong disable reason: %+v", s)
		}
	})

	t.Run("intervening non-auth retry breaks prior auth streak", func(t *testing.T) {
		var mu sync.Mutex
		var script []int
		b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			code := http.StatusInternalServerError
			if len(script) > 0 {
				code = script[0]
				script = script[1:]
			}
			mu.Unlock()
			w.WriteHeader(code)
		})
		rw := b.RuntimeWebhook
		clock := newFakeWebhookClock(t0)
		rw.options.FailureLimit = 50
		rw.now = clock.Now
		rw.wait = func(context.Context, time.Duration) bool { return true }
		configureWebhookHTTP(t, server, destination)

		enqueueScript := func(codes []int, step uint64) {
			t.Helper()
			mu.Lock()
			script = append([]int{}, codes...)
			mu.Unlock()
			clock.Set(clock.Now().Add(time.Second))
			failOneWebhookEvent(t, rw, receipts, len(codes), step)
		}

		// (a) 4x 401 events + 1 event getting [500, 401] stays enabled with failures=5 and authFailures=1.
		var total uint64
		for range 4 {
			total++
			enqueueScript([]int{http.StatusUnauthorized}, total)
		}
		total++
		enqueueScript([]int{http.StatusInternalServerError, http.StatusUnauthorized}, total)
		s := rw.snapshot()
		rw.mu.Lock()
		authStreak := rw.authFailures
		rw.mu.Unlock()
		if !s.Enabled || s.Failures != 5 || s.Reason != "http_401" || authStreak != 1 {
			t.Fatalf("4x401 + [500,401] did not break streak: state=%+v authFailures=%d", s, authStreak)
		}

		// (b) Alternating [500, 401] across 5 events stays enabled with authFailures=1 each time.
		configureWebhookHTTP(t, server, destination)
		for range 5 {
			total++
			enqueueScript([]int{http.StatusInternalServerError, http.StatusUnauthorized}, total)
			s = rw.snapshot()
			rw.mu.Lock()
			authStreak = rw.authFailures
			rw.mu.Unlock()
			if !s.Enabled || s.Reason == "auth_rejected" || authStreak != 1 {
				t.Fatalf("alternating [500,401] triggered auth_rejected: state=%+v authFailures=%d", s, authStreak)
			}
		}

		// (c) [500, 401] followed by 4x 401 disables with auth_rejected (5 consecutive 401 responses).
		configureWebhookHTTP(t, server, destination)
		total++
		enqueueScript([]int{http.StatusInternalServerError, http.StatusUnauthorized}, total)
		for i := range 3 {
			total++
			enqueueScript([]int{http.StatusUnauthorized}, total)
			if s = rw.snapshot(); !s.Enabled {
				t.Fatalf("disabled early on follow-up 401 #%d: %+v", i+1, s)
			}
		}
		total++
		enqueueScript([]int{http.StatusUnauthorized}, total)
		s = rw.snapshot()
		if s.Enabled || s.Reason != "auth_rejected" || s.Failures != 5 || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusUnauthorized {
			t.Fatalf("[500,401] + 4x401 did not disable with auth_rejected: %+v", s)
		}
	})
}

func TestRuntimeWebhookFailureWindowUsesMonotonicClock(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusBadRequest)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
	rw := b.RuntimeWebhook
	rw.options.FailureLimit = 2
	rw.failureWindow = 24 * time.Hour
	configureWebhookHTTP(t, server, destination)

	// Failure 1 under production time.Now(): failingSinceMono retains Go's monotonic reading (m=).
	failOneWebhookEvent(t, rw, receipts, 1, 1)
	rw.mu.Lock()
	mono := rw.failingSinceMono
	rw.mu.Unlock()
	if mono.IsZero() || !strings.Contains(mono.String(), "m=") {
		t.Fatalf("failingSinceMono lost monotonic reading: %q", mono.String())
	}
	s := rw.snapshot()
	if s.FailingSince == nil || s.FailingSince.Location() != time.UTC || strings.Contains(s.FailingSince.String(), "m=") {
		t.Fatalf("FailingSince must be UTC wall time without monotonic reading: %v", s.FailingSince)
	}

	// Simulate a forward wall-clock jump by backdating serialized FailingSince 48h while
	// failingSinceMono keeps its real monotonic origin: failure 2 must NOT disable.
	rw.mu.Lock()
	past := rw.state.FailingSince.Add(-48 * time.Hour)
	rw.state.FailingSince = &past
	rw.mu.Unlock()
	failOneWebhookEvent(t, rw, receipts, 1, 2)
	if s = rw.snapshot(); !s.Enabled || s.Failures != 2 {
		t.Fatalf("forward wall-clock jump bypassed monotonic failure window: %+v", s)
	}

	// 2xx subscribed delivery resets failingSinceMono.
	status.Store(http.StatusNoContent)
	rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	_ = receiveWebhook(t, receipts)
	waitWebhookCondition(t, "2xx resets failingSinceMono", func() bool {
		return rw.snapshot().LastSuccess != nil
	})
	rw.mu.Lock()
	mono = rw.failingSinceMono
	rw.mu.Unlock()
	if !mono.IsZero() {
		t.Fatalf("2xx did not reset failingSinceMono: %v", mono)
	}

	// PUT configure and DELETE remove both reset failingSinceMono.
	status.Store(http.StatusBadRequest)
	failOneWebhookEvent(t, rw, receipts, 1, 3)
	configureWebhookHTTP(t, server, destination)
	rw.mu.Lock()
	mono = rw.failingSinceMono
	rw.mu.Unlock()
	if !mono.IsZero() {
		t.Fatalf("configure did not reset failingSinceMono: %v", mono)
	}

	failOneWebhookEvent(t, rw, receipts, 1, 4)
	if code, _ := webhookOperatorRequest(t, server, http.MethodDelete, "/operator/v1/webhook", ""); code != http.StatusNoContent {
		t.Fatalf("delete=%d", code)
	}
	rw.mu.Lock()
	mono = rw.failingSinceMono
	rw.mu.Unlock()
	if !mono.IsZero() {
		t.Fatalf("remove did not reset failingSinceMono: %v", mono)
	}
}

func httpStatusText(code int32) string {
	switch code {
	case 401:
		return "401"
	case 403:
		return "403"
	default:
		return ""
	}
}

func TestRuntimeWebhookNonHTTPFailureClearsLastFailureStatus(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, &status)
	rw := b.RuntimeWebhook
	clock := newFakeWebhookClock(t0)
	rw.options.FailureLimit = 50
	rw.now = clock.Now
	rw.wait = func(context.Context, time.Duration) bool { return true }

	var failDial atomic.Bool
	var forbidDNS atomic.Bool
	origDial := rw.dial
	origLookup := rw.lookup
	rw.dial = func(ctx context.Context, network, pinned string) (net.Conn, error) {
		if failDial.Load() {
			return nil, errors.New("synthetic dial failure")
		}
		return origDial(ctx, network, pinned)
	}
	rw.lookup = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if forbidDNS.Load() {
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.1")}}, nil
		}
		return origLookup(ctx, host)
	}
	configureWebhookHTTP(t, server, destination)

	// 4x 401 sets LastFailureStatus=401 and builds authFailures=4.
	for i := range 4 {
		clock.Set(t0.Add(time.Duration(i) * time.Second))
		failOneWebhookEvent(t, rw, receipts, 1, uint64(i+1))
	}
	if s := rw.snapshot(); s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusUnauthorized {
		t.Fatalf("expected 401 status before dial error: %+v", s)
	}

	// Non-HTTP delivery_failed clears LastFailureStatus to nil and resets authFailures.
	failDial.Store(true)
	rw.mu.Lock()
	g := rw.generation
	rw.mu.Unlock()
	g.client.CloseIdleConnections()
	tDial := t0.Add(10 * time.Second)
	clock.Set(tDial)
	rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	waitWebhookCondition(t, "dial failure", func() bool { return rw.failures.Load() >= 5 })
	s := rw.snapshot()
	if !s.Enabled || s.Reason != "delivery_failed" || s.LastFailureStatus != nil || s.LastFailureAt == nil || !s.LastFailureAt.Equal(tDial) || s.FailingSince == nil || !s.FailingSince.Equal(t0) {
		t.Fatalf("delivery_failed did not clear LastFailureStatus: %+v", s)
	}
	code, raw := webhookOperatorRequest(t, server, http.MethodGet, "/operator/v1/webhook", "")
	var snapJSON map[string]any
	if code != http.StatusOK || json.Unmarshal(raw, &snapJSON) != nil {
		t.Fatalf("operator webhook GET=%d %s", code, raw)
	}
	if val, present := snapJSON["last_failure_status"]; !present || val != nil {
		t.Fatalf("last_failure_status was not JSON null after delivery_failed: present=%t val=%#v", present, val)
	}

	// 4 more 401s confirm delivery_failed reset authFailures (otherwise 1st would disable).
	failDial.Store(false)
	for i := range 4 {
		clock.Set(t0.Add(time.Duration(20+i) * time.Second))
		failOneWebhookEvent(t, rw, receipts, 1, uint64(6+i))
	}
	if s = rw.snapshot(); !s.Enabled || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusUnauthorized {
		t.Fatalf("delivery_failed did not reset authFailures: %+v", s)
	}

	// receiver_refused also clears LastFailureStatus to nil and resets authFailures.
	forbidDNS.Store(true)
	tRefused := t0.Add(30 * time.Second)
	clock.Set(tRefused)
	rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	waitWebhookCondition(t, "receiver_refused", func() bool { return rw.failures.Load() >= 10 })
	s = rw.snapshot()
	if !s.Enabled || s.Reason != "receiver_refused" || s.LastFailureStatus != nil || s.LastFailureAt == nil || !s.LastFailureAt.Equal(tRefused) || !s.FailingSince.Equal(t0) {
		t.Fatalf("receiver_refused did not clear LastFailureStatus: %+v", s)
	}
	forbidDNS.Store(false)
	clock.Set(t0.Add(40 * time.Second))
	failOneWebhookEvent(t, rw, receipts, 1, 11)
	if s = rw.snapshot(); !s.Enabled {
		t.Fatalf("receiver_refused did not reset authFailures: %+v", s)
	}
}

func TestRuntimeWebhookLocalCancellationAndSyntheticTestDoNotMutatePeriod(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC)
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	var hangNext atomic.Bool
	b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if hangNext.CompareAndSwap(true, false) {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(int(status.Load()))
	})
	rw := b.RuntimeWebhook
	withoutClientTimeouts(t, rw)
	clock := newFakeWebhookClock(t0)
	rw.options.FailureLimit = 50
	rw.now = clock.Now
	created := controlledWebhookDeadlines(rw)
	configureWebhookHTTP(t, server, destination)

	// Build 3 consecutive 401 failures.
	tFail := t0.Add(2 * time.Minute)
	var totalFailures uint64
	for i := range 3 {
		totalFailures++
		clock.Set(t0.Add(time.Duration(i) * time.Minute))
		rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
		_ = receiveWebhookDeadline(t, created)
		_ = receiveWebhook(t, receipts)
		waitWebhookCondition(t, "initial 401", func() bool { return rw.failures.Load() >= totalFailures })
	}

	assertUnchanged := func(label string) {
		t.Helper()
		s := rw.snapshot()
		if !s.Enabled || s.Failures != 3 || s.Reason != "http_401" || s.LastSuccess != nil {
			t.Fatalf("%s mutated state: %+v", label, s)
		}
		if s.FailingSince == nil || !s.FailingSince.Equal(t0) || s.LastFailureAt == nil || !s.LastFailureAt.Equal(tFail) || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusUnauthorized {
			t.Fatalf("%s mutated period fields: %+v", label, s)
		}
	}
	assertUnchanged("baseline")

	// Pure local expiry during in-flight request without destination failure.
	clock.Set(t0.Add(10 * time.Minute))
	hangNext.Store(true)
	beforeDrops := rw.dropped.Load()
	rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
	expiry := receiveWebhookDeadline(t, created)
	_ = receiveWebhook(t, receipts)
	expiry.finish(context.DeadlineExceeded)
	waitWebhookCondition(t, "local expiry drop", func() bool { return rw.dropped.Load() > beforeDrops })
	assertUnchanged("pure local expiry")

	// Synthetic tests returning 401, 403, and 204 (both operator and bridge REST) must never mutate state or authFailures.
	rest := b.runtimeRESTHandler(8080, readOnlyTestToken)
	for _, code := range []int32{http.StatusUnauthorized, http.StatusForbidden, http.StatusNoContent} {
		status.Store(code)
		for range 5 {
			respCode, _ := webhookOperatorRequest(t, server, http.MethodPost, "/operator/v1/webhook/test", "")
			if respCode != http.StatusOK {
				t.Fatalf("operator webhook test returned %d", respCode)
			}
			_ = receiveWebhook(t, receipts)
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/webhook/test", nil)
			req.Header.Set("Authorization", "Bearer "+readOnlyTestToken)
			rec := httptest.NewRecorder()
			rest.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("REST webhook test returned %d", rec.Code)
			}
			_ = receiveWebhook(t, receipts)
		}
		assertUnchanged("synthetic test " + http.StatusText(int(code)))
	}

	// Prove authFailures stayed 3: exactly 2 more real 401s trigger auth_rejected.
	status.Store(http.StatusUnauthorized)
	for i := range 2 {
		totalFailures++
		clock.Set(t0.Add(time.Duration(20+i) * time.Minute))
		rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
		_ = receiveWebhookDeadline(t, created)
		_ = receiveWebhook(t, receipts)
		waitWebhookCondition(t, "remaining 401", func() bool { return rw.failures.Load() >= totalFailures })
	}
	if s := rw.snapshot(); s.Enabled || s.Reason != "auth_rejected" || s.Failures != 5 {
		t.Fatalf("authFailures was perturbed by local expiry or synthetic tests: %+v", s)
	}
}

func TestRuntimeWebhookRetryAfterParsingAndBackoff(t *testing.T) {
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	maxDelay := 60 * time.Second

	for _, tc := range []struct {
		name      string
		raw       string
		wantDelay time.Duration
		wantOK    bool
	}{
		{"empty", "", 0, false},
		{"whitespace only", "   \t ", 0, false},
		{"zero seconds", "0", 0, true},
		{"trimmed integer", "  15  ", 15 * time.Second, true},
		{"OWS tab trimmed", "\t15\t", 15 * time.Second, true},
		{"vertical tab and form feed", "\v30\f", 0, false},
		{"nbsp whitespace", "\u00a030", 0, false},
		{"large integer", "120", 120 * time.Second, true},
		{"leading zeros", "007", 7 * time.Second, true},
		{"duration overflow integer", "9223372037", maxDelay, true},
		{"int64 overflow integer", "999999999999999999999999999999", maxDelay, true},
		{"negative", "-5", 0, false},
		{"plus sign", "+5", 0, false},
		{"float", "1.5", 0, false},
		{"trailing unit", "5s", 0, false},
		{"trailing junk", "5 seconds", 0, false},
		{"comma combined", "10, 45", 0, false},
		{"non-ascii digits", "٥", 0, false},
		{"garbage", "soon", 0, false},
		{"future IMF-fixdate", now.Add(25 * time.Second).Format(http.TimeFormat), 25 * time.Second, true},
		{"future RFC850 GMT", now.Add(18 * time.Second).Format("Monday, 02-Jan-06 15:04:05 GMT"), 18 * time.Second, true},
		{"non-GMT RFC850 numeric offset", "Wednesday, 09-Dec-26 15:00:30 -03", 0, false},
		{"non-GMT RFC850 EST", "Wednesday, 09-Dec-26 18:00:30 EST", 0, false},
		{"non-GMT RFC850 UTC", "Wednesday, 09-Dec-26 18:00:30 UTC", 0, false},
		{"future ANSIC", now.Add(12 * time.Second).Format(time.ANSIC), 12 * time.Second, true},
		{"exact now date", now.Format(http.TimeFormat), 0, true},
		{"past date", now.Add(-30 * time.Second).Format(http.TimeFormat), 0, true},
		{"far future date", now.Add(10 * time.Minute).Format(http.TimeFormat), 10 * time.Minute, true},
	} {
		t.Run("parse/"+tc.name, func(t *testing.T) {
			got, ok := parseRetryAfter(tc.raw, now, maxDelay)
			if ok != tc.wantOK || got != tc.wantDelay {
				t.Fatalf("parseRetryAfter(%q) = (%s, %t), want (%s, %t)", tc.raw, got, ok, tc.wantDelay, tc.wantOK)
			}
		})
	}

	for _, tc := range []struct {
		name       string
		statusCode int
		headers    []string
		wantDelays []time.Duration
	}{
		{
			name:       "429 integer overrides smaller backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{"15"},
			wantDelays: []time.Duration{15 * time.Second, 15 * time.Second, 15 * time.Second, 15 * time.Second},
		},
		{
			name:       "429 small integer floored at exponential backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{"3"},
			wantDelays: []time.Duration{3 * time.Second, 3 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "429 HTTP-date",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{now.Add(25 * time.Second).Format(http.TimeFormat)},
			wantDelays: []time.Duration{25 * time.Second, 25 * time.Second, 25 * time.Second, 25 * time.Second},
		},
		{
			name:       "429 huge integer capped at maxRetryAfter",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{"999999999999999999999999999999"},
			wantDelays: []time.Duration{60 * time.Second, 60 * time.Second, 60 * time.Second, 60 * time.Second},
		},
		{
			name:       "429 zero stays floored at exponential backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{"0"},
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "429 past date stays floored at exponential backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{now.Add(-10 * time.Second).Format(http.TimeFormat)},
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "429 invalid header falls back to exponential backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{"-10"},
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "429 duplicate valid headers fall back to exponential backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{"10", "45"},
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "429 duplicate valid and garbage headers fall back to exponential backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{"10", "garbage"},
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "429 duplicate empty and valid headers fall back to exponential backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    []string{"", "45"},
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "429 missing header uses exponential backoff",
			statusCode: http.StatusTooManyRequests,
			headers:    nil,
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "503 ignores Retry-After",
			statusCode: http.StatusServiceUnavailable,
			headers:    []string{"45"},
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
		{
			name:       "408 ignores Retry-After",
			statusCode: http.StatusRequestTimeout,
			headers:    []string{"45"},
			wantDelays: []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
		},
	} {
		t.Run("backoff/"+tc.name, func(t *testing.T) {
			b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
				for _, value := range tc.headers {
					w.Header().Add("Retry-After", value)
				}
				w.WriteHeader(tc.statusCode)
			})
			rw := b.RuntimeWebhook
			clock := newFakeWebhookClock(now)
			rw.now = clock.Now
			rw.backoff = time.Second
			rw.maxRetryAfter = 60 * time.Second
			rw.options.FailureLimit = 50
			var mu sync.Mutex
			var delays []time.Duration
			rw.wait = func(_ context.Context, d time.Duration) bool {
				mu.Lock()
				delays = append(delays, d)
				mu.Unlock()
				return true
			}
			configureWebhookHTTP(t, server, destination)
			failOneWebhookEvent(t, rw, receipts, 5, 1)
			mu.Lock()
			got := append([]time.Duration{}, delays...)
			mu.Unlock()
			if len(got) != len(tc.wantDelays) {
				t.Fatalf("recorded delays=%v want %v", got, tc.wantDelays)
			}
			for i := range got {
				if got[i] != tc.wantDelays[i] {
					t.Fatalf("delay[%d]=%s want %s (all=%v)", i, got[i], tc.wantDelays[i], got)
				}
			}
		})
	}

	t.Run("cancellation during 429 Retry-After wait stops retries", func(t *testing.T) {
		b, server, destination, receipts, _ := runtimeWebhookFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		rw := b.RuntimeWebhook
		withoutClientTimeouts(t, rw)
		created := controlledWebhookDeadlines(rw)
		clock := newFakeWebhookClock(now)
		rw.now = clock.Now
		rw.backoff = time.Second
		rw.options.FailureLimit = 50
		entered := make(chan time.Duration, 1)
		rw.wait = func(ctx context.Context, d time.Duration) bool {
			entered <- d
			<-ctx.Done()
			return false
		}
		configureWebhookHTTP(t, server, destination)
		rw.enqueue(runtimeWebhookEvent{Event: "message.received", Type: "text"}, true)
		expiry := receiveWebhookDeadline(t, created)
		_ = receiveWebhook(t, receipts)
		select {
		case d := <-entered:
			if d != 45*time.Second {
				t.Fatalf("wait delay=%s want 45s", d)
			}
		case <-time.After(webhookSettle):
			t.Fatal("worker did not enter 429 wait")
		}
		expiry.finish(context.DeadlineExceeded)
		waitWebhookCondition(t, "429 cancelled failure", func() bool { return rw.failures.Load() >= 1 })
		s := rw.snapshot()
		if s.Failures != 1 || s.Reason != "http_429" || s.LastFailureStatus == nil || *s.LastFailureStatus != http.StatusTooManyRequests {
			t.Fatalf("cancelled 429 state wrong: %+v", s)
		}
		select {
		case r := <-receipts:
			t.Fatalf("unexpected retry after wait cancellation: %s", r.body)
		default:
		}
	})
}

func TestHealthWebhookStatusPeriodAndAuthRejectedJSON(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 17, 0, 0, 0, time.UTC)
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	b, operator, destination, receipts, _ := runtimeWebhookFixture(t, &status)
	rw := b.RuntimeWebhook
	clock := newFakeWebhookClock(t0)
	rw.now = clock.Now
	rw.options.FailureLimit = 50
	configureWebhookHTTP(t, operator, destination+"/hooks/private-token-abcd")

	rest := b.runtimeRESTHandler(8080, readOnlyTestToken)
	getJSON := func(operatorEndpoint bool, path string) map[string]any {
		t.Helper()
		var data []byte
		if operatorEndpoint {
			code, raw := webhookOperatorRequest(t, operator, http.MethodGet, path, "")
			if code != http.StatusOK {
				t.Fatalf("GET %s = %d", path, code)
			}
			data = raw
		} else {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil)
			req.Header.Set("Authorization", "Bearer "+readOnlyTestToken)
			rec := httptest.NewRecorder()
			rest.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", path, rec.Code)
			}
			data = rec.Body.Bytes()
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("unmarshal %s: %v", path, err)
		}
		return out
	}

	assertKeysNull := func(label string, obj map[string]any) {
		t.Helper()
		for _, key := range []string{"failing_since", "last_failure_at", "last_failure_status"} {
			val, present := obj[key]
			if !present || val != nil {
				t.Fatalf("%s missing or non-null %s: present=%t val=%#v", label, key, present, val)
			}
		}
	}

	// Freshly configured: all 3 period keys MUST be present as JSON null.
	assertKeysNull("/operator/v1/webhook", getJSON(true, "/operator/v1/webhook"))
	assertKeysNull("/operator/v1/health.webhook", getJSON(true, "/operator/v1/health")["webhook"].(map[string]any))
	assertKeysNull("/api/webhook", getJSON(false, "/api/webhook"))

	// Compact /api/health has strictly 4 fields.
	compact := getJSON(false, "/api/health")["webhook"].(map[string]any)
	if len(compact) != 4 {
		t.Fatalf("/api/health webhook must stay strictly 4 fields: %#v", compact)
	}

	// Trigger auth_rejected with 5 consecutive 401s.
	for i := range 5 {
		clock.Set(t0.Add(time.Duration(i) * time.Minute))
		failOneWebhookEvent(t, rw, receipts, 1, uint64(i+1))
	}
	wantSince := t0.Format(time.RFC3339)
	wantLast := t0.Add(4 * time.Minute).Format(time.RFC3339)

	for label, obj := range map[string]map[string]any{
		"/operator/v1/webhook":        getJSON(true, "/operator/v1/webhook"),
		"/operator/v1/health.webhook": getJSON(true, "/operator/v1/health")["webhook"].(map[string]any),
		"/api/webhook":                getJSON(false, "/api/webhook"),
	} {
		if obj["enabled"] != false || obj["reason"] != "auth_rejected" || obj["consecutive_failures"] != float64(5) {
			t.Fatalf("%s wrong disable state: %#v", label, obj)
		}
		if obj["failing_since"] != wantSince || obj["last_failure_at"] != wantLast || obj["last_failure_status"] != float64(401) {
			t.Fatalf("%s wrong period fields: %#v", label, obj)
		}
	}

	compact = getJSON(false, "/api/health")["webhook"].(map[string]any)
	if len(compact) != 4 || compact["configured"] != true || compact["enabled"] != false || compact["consecutive_failures"] != float64(5) || compact["reason"] != "auth_rejected" {
		t.Fatalf("/api/health compact auth_rejected wrong: %#v", compact)
	}
	if safeWebhookReason("auth_rejected") != "auth_rejected" {
		t.Fatal("safeWebhookReason rejected auth_rejected")
	}
}
