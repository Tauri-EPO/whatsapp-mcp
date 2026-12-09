package main

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type callLogTestRow struct {
	chatJID, fromJID, callType, result, source string
	isFromMe, isGroup                          bool
	duration                                   sql.NullInt64
	reason                                     sql.NullString
	timestampText, endedAtText                 sql.NullString
}

func readCallLogTestRow(t *testing.T, ms *MessageStore, callID string) (callLogTestRow, bool) {
	t.Helper()
	var row callLogTestRow
	err := ms.db.QueryRow(
		`SELECT chat_jid, COALESCE(from_jid, ''), call_type, is_from_me, is_group,
		        result, duration_sec, reason, source,
		        CAST(timestamp AS TEXT), CAST(ended_at AS TEXT)
		 FROM calls WHERE call_id = ?`,
		callID,
	).Scan(
		&row.chatJID, &row.fromJID, &row.callType, &row.isFromMe, &row.isGroup,
		&row.result, &row.duration, &row.reason, &row.source,
		&row.timestampText, &row.endedAtText,
	)
	if err == sql.ErrNoRows {
		return row, false
	}
	if err != nil {
		t.Fatalf("read call %s: %v", callID, err)
	}
	return row, true
}

func countAllCalls(t *testing.T, ms *MessageStore) int {
	t.Helper()
	var n int
	if err := ms.db.QueryRow(`SELECT COUNT(*) FROM calls`).Scan(&n); err != nil {
		t.Fatalf("count calls: %v", err)
	}
	return n
}

func callLogAppStateEvent(rec *waSyncAction.CallLogRecord) *events.AppState {
	return &events.AppState{
		Index: []string{"call_log", rec.GetCallID()},
		SyncActionValue: &waSyncAction.SyncActionValue{
			CallLogAction: &waSyncAction.CallLogAction{
				CallLogRecord: rec,
			},
		},
	}
}

func TestCallLogAppStateInsertsOutgoingCallAndResolvesLIDPeer(t *testing.T) {
	selfPhone := types.NewJID("5511999999999", types.DefaultUserServer)
	selfLID := types.NewJID("100000000000001", types.HiddenUserServer)
	peerPhone := types.NewJID("5511888888888", types.DefaultUserServer)
	peerLID := types.NewJID("100000000000002", types.HiddenUserServer)

	lids := &mockLIDStore{
		lidByPN: map[types.JID]types.JID{selfPhone: selfLID, peerPhone: peerLID},
		pnByLID: map[types.JID]types.JID{selfLID: selfPhone, peerLID: peerPhone},
	}
	client := newTestClientWithSelf(lids, selfPhone)
	client.Store.LID = selfLID
	ms := newTestMessageStore(t)
	b := testBridge(t, client, ms, installRecordingLogger(t))

	start := time.Date(2026, 11, 20, 8, 15, 30, 0, time.UTC)
	rec := &waSyncAction.CallLogRecord{
		CallID:         proto.String("OUT-1"),
		CallCreatorJID: proto.String("5511999999999:5@s.whatsapp.net"),
		IsIncoming:     proto.Bool(false),
		IsVideo:        proto.Bool(true),
		CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
		StartTime:      proto.Int64(start.UnixMilli()),
		Duration:       proto.Int64(185_000),
		Participants: []*waSyncAction.CallLogRecord_ParticipantInfo{
			{UserJID: proto.String(selfLID.String())},
			{UserJID: proto.String("100000000000002:4@lid")},
			{UserJID: proto.String(peerPhone.String())}, // duplicate peer identity in other namespace
		},
	}

	b.handleEvent(callLogAppStateEvent(rec), nil)

	if got := countAllCalls(t, ms); got != 1 {
		t.Fatalf("calls count = %d, want 1", got)
	}
	row, found := readCallLogTestRow(t, ms, "OUT-1")
	if !found {
		t.Fatal("outgoing call row missing")
	}
	if row.chatJID != peerPhone.String() || row.fromJID != selfPhone.String() {
		t.Errorf("chat/from = %q / %q, want %q / %q", row.chatJID, row.fromJID, peerPhone, selfPhone)
	}
	if !row.isFromMe || row.isGroup || row.callType != "video" || row.result != "ended" || row.source != callSourceCallLog {
		t.Errorf("unexpected row metadata: %+v", row)
	}
	if !row.duration.Valid || row.duration.Int64 != 185 {
		t.Errorf("duration_sec = %v, want 185", row.duration)
	}
	wantStart := dbTime(start)
	wantEnd := dbTime(start.Add(185 * time.Second))
	if row.timestampText.String != wantStart || row.endedAtText.String != wantEnd {
		t.Errorf("timestamps = %q / %q, want %q / %q", row.timestampText.String, row.endedAtText.String, wantStart, wantEnd)
	}
}

func TestCallLogOverridesLiveRingTimeAcrossLIDAndPhone(t *testing.T) {
	peerPhone := types.NewJID("5511888888888", types.DefaultUserServer)
	peerLID := types.NewJID("100000000000002", types.HiddenUserServer)
	start := time.Date(2026, 11, 30, 15, 59, 43, 0, time.UTC)

	t.Run("live LID upgraded to call_log phone JID", func(t *testing.T) {
		ms := newTestMessageStore(t)
		b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))

		b.handleEvent(&events.CallOffer{
			BasicCallMeta: types.BasicCallMeta{CallID: "C-LID-UP", From: peerLID, CallCreator: peerLID, Timestamp: start},
		}, nil)
		b.handleEvent(&events.CallTerminate{
			BasicCallMeta: types.BasicCallMeta{CallID: "C-LID-UP", From: peerLID, CallCreator: peerLID, Timestamp: start.Add(5 * time.Second)},
			Reason:        "accepted_elsewhere",
		}, nil)

		b.handleEvent(callLogAppStateEvent(&waSyncAction.CallLogRecord{
			CallID:         proto.String("C-LID-UP"),
			CallCreatorJID: proto.String("5511888888888:3@s.whatsapp.net"),
			IsIncoming:     proto.Bool(true),
			CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
			StartTime:      proto.Int64(start.Unix()),
			Duration:       proto.Int64(754),
		}), nil)

		if got := countAllCalls(t, ms); got != 1 {
			t.Fatalf("calls count = %d, want 1", got)
		}
		row, found := readCallLogTestRow(t, ms, "C-LID-UP")
		if !found {
			t.Fatal("row missing")
		}
		if row.chatJID != peerPhone.String() {
			t.Errorf("chat_jid = %q, want canonical phone %q", row.chatJID, peerPhone)
		}
		if row.source != callSourceCallLog || row.result != "ended" || !row.duration.Valid || row.duration.Int64 != 754 {
			t.Errorf("got source=%q result=%q duration=%v, want call_log/ended/754", row.source, row.result, row.duration)
		}
		if row.reason.String != "accepted_elsewhere" {
			t.Errorf("reason = %q, want live terminate reason preserved", row.reason.String)
		}
		if row.endedAtText.String != dbTime(start.Add(754*time.Second)) {
			t.Errorf("ended_at = %q, want %q", row.endedAtText.String, dbTime(start.Add(754*time.Second)))
		}
	})

	t.Run("live phone JID not downgraded by unmapped LID call_log", func(t *testing.T) {
		ms := newTestMessageStore(t)
		b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))

		b.handleEvent(&events.CallOffer{
			BasicCallMeta: types.BasicCallMeta{CallID: "C-KEEP-PN", From: peerPhone, CallCreator: peerPhone, Timestamp: start},
		}, nil)
		b.handleEvent(&events.CallTerminate{
			BasicCallMeta: types.BasicCallMeta{CallID: "C-KEEP-PN", From: peerPhone, CallCreator: peerPhone, Timestamp: start.Add(6 * time.Second)},
			Reason:        "accepted_elsewhere",
		}, nil)

		b.handleEvent(callLogAppStateEvent(&waSyncAction.CallLogRecord{
			CallID:         proto.String("C-KEEP-PN"),
			CallCreatorJID: proto.String(peerLID.String()),
			IsIncoming:     proto.Bool(true),
			CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
			StartTime:      proto.Int64(start.Unix()),
			Duration:       proto.Int64(420),
		}), nil)

		if got := countAllCalls(t, ms); got != 1 {
			t.Fatalf("calls count = %d, want 1", got)
		}
		row, found := readCallLogTestRow(t, ms, "C-KEEP-PN")
		if !found {
			t.Fatal("row missing")
		}
		if row.chatJID != peerPhone.String() {
			t.Errorf("chat_jid = %q, want phone JID %q retained", row.chatJID, peerPhone)
		}
		if row.source != callSourceCallLog || row.result != "ended" || row.duration.Int64 != 420 {
			t.Errorf("got source=%q result=%q duration=%v", row.source, row.result, row.duration)
		}
	})
}

func TestLiveTerminateAfterCallLogPreservesTalkTime(t *testing.T) {
	peerPhone := types.NewJID("5511888888888", types.DefaultUserServer)
	peerLID := types.NewJID("100000000000002", types.HiddenUserServer)
	start := time.Date(2026, 11, 30, 15, 59, 43, 0, time.UTC)

	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))

	b.handleEvent(&events.CallOffer{
		BasicCallMeta: types.BasicCallMeta{CallID: "C-TERM-LATE", From: peerLID, CallCreator: peerLID, Timestamp: start},
	}, nil)
	b.handleEvent(callLogAppStateEvent(&waSyncAction.CallLogRecord{
		CallID:         proto.String("C-TERM-LATE"),
		CallCreatorJID: proto.String(peerPhone.String()),
		IsIncoming:     proto.Bool(true),
		CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
		StartTime:      proto.Int64(start.Unix()),
		Duration:       proto.Int64(754),
	}), nil)

	// Late live accept/reject/terminate on both phone and LID must not clobber call_log.
	for _, creator := range []types.JID{peerPhone, peerLID} {
		b.handleEvent(&events.CallAccept{
			BasicCallMeta: types.BasicCallMeta{CallID: "C-TERM-LATE", From: creator, CallCreator: creator},
		}, nil)
		b.handleEvent(&events.CallReject{
			BasicCallMeta: types.BasicCallMeta{CallID: "C-TERM-LATE", From: creator, CallCreator: creator},
		}, nil)
		b.handleEvent(&events.CallTerminate{
			BasicCallMeta: types.BasicCallMeta{CallID: "C-TERM-LATE", From: creator, CallCreator: creator, Timestamp: start.Add(5 * time.Second)},
			Reason:        "accepted_elsewhere",
		}, nil)
	}

	if got := countAllCalls(t, ms); got != 1 {
		t.Fatalf("calls count = %d, want 1", got)
	}
	row, found := readCallLogTestRow(t, ms, "C-TERM-LATE")
	if !found {
		t.Fatal("row missing")
	}
	if row.source != callSourceCallLog || row.result != "ended" || row.duration.Int64 != 754 {
		t.Errorf("late live events clobbered call_log row: %+v", row)
	}
	if row.endedAtText.String != dbTime(start.Add(754*time.Second)) {
		t.Errorf("ended_at = %q, want %q", row.endedAtText.String, dbTime(start.Add(754*time.Second)))
	}
}

func TestCallLogBeforeLiveOfferKeepsOneRow(t *testing.T) {
	peerPhone := types.NewJID("5511888888888", types.DefaultUserServer)
	peerLID := types.NewJID("100000000000002", types.HiddenUserServer)
	start := time.Date(2026, 11, 30, 15, 59, 43, 0, time.UTC)

	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))

	b.handleEvent(callLogAppStateEvent(&waSyncAction.CallLogRecord{
		CallID:         proto.String("C-LOG-FIRST"),
		CallCreatorJID: proto.String(peerPhone.String()),
		IsIncoming:     proto.Bool(true),
		CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
		StartTime:      proto.Int64(start.Unix()),
		Duration:       proto.Int64(612),
	}), nil)

	// Replayed live offer under unmapped LID followed by live terminate must keep one row.
	b.handleEvent(&events.CallOffer{
		BasicCallMeta: types.BasicCallMeta{CallID: "C-LOG-FIRST", From: peerLID, CallCreator: peerLID, Timestamp: start},
	}, nil)
	b.handleEvent(&events.CallTerminate{
		BasicCallMeta: types.BasicCallMeta{CallID: "C-LOG-FIRST", From: peerLID, CallCreator: peerLID, Timestamp: start.Add(25 * time.Second)},
		Reason:        "timeout",
	}, nil)

	if got := countAllCalls(t, ms); got != 1 {
		t.Fatalf("calls count = %d, want 1", got)
	}
	row, found := readCallLogTestRow(t, ms, "C-LOG-FIRST")
	if !found {
		t.Fatal("row missing")
	}
	if row.chatJID != peerPhone.String() || row.source != callSourceCallLog || row.result != "ended" || row.duration.Int64 != 612 {
		t.Errorf("unexpected row after late live offer: %+v", row)
	}
}

func TestCallLogTimesResultMappingAndUnattributableSkipping(t *testing.T) {
	start := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)

	if gotStart, gotDur := callLogTimes(start.Unix(), 60); !gotStart.Equal(start) || gotDur != 60 {
		t.Errorf("seconds: got %v / %d, want %v / 60", gotStart, gotDur, start)
	}
	if gotStart, gotDur := callLogTimes(start.UnixMilli(), 60_000); !gotStart.Equal(start) || gotDur != 60 {
		t.Errorf("milliseconds: got %v / %d, want %v / 60", gotStart, gotDur, start)
	}
	if gotStart, gotDur := callLogTimes(start.UnixMilli(), -5000); !gotStart.Equal(start) || gotDur != 0 {
		t.Errorf("negative duration: got %v / %d, want %v / 0", gotStart, gotDur, start)
	}
	if gotStart, gotDur := callLogTimes(0, 15); !gotStart.IsZero() || gotDur != 15 {
		t.Errorf("zero start: got %v / %d, want zero / 15", gotStart, gotDur)
	}
	if gotStart, gotDur := callLogTimes(1e18, 45_000); !gotStart.IsZero() || gotDur != 45 {
		t.Errorf("out-of-range start: got %v / %d, want zero / 45", gotStart, gotDur)
	}

	resultCases := []struct {
		res      *waSyncAction.CallLogRecord_CallResult
		incoming bool
		want     string
	}{
		{waSyncAction.CallLogRecord_CONNECTED.Enum(), false, "ended"},
		{waSyncAction.CallLogRecord_ACCEPTEDELSEWHERE.Enum(), true, "ended"},
		{waSyncAction.CallLogRecord_ONGOING.Enum(), true, "answered"},
		{waSyncAction.CallLogRecord_REJECTED.Enum(), true, "rejected"},
		{waSyncAction.CallLogRecord_MISSED.Enum(), true, "missed"},
		{waSyncAction.CallLogRecord_MISSED.Enum(), false, "unanswered"},
		{waSyncAction.CallLogRecord_CANCELLED.Enum(), true, "missed"},
		{waSyncAction.CallLogRecord_CANCELLED.Enum(), false, "unanswered"},
		{waSyncAction.CallLogRecord_UPCOMING.Enum(), false, "scheduled"},
		{waSyncAction.CallLogRecord_INVALID.Enum(), false, "failed"},
		{waSyncAction.CallLogRecord_UNAVAILABLE.Enum(), false, "failed"},
		{waSyncAction.CallLogRecord_FAILED.Enum(), true, "failed"},
		{waSyncAction.CallLogRecord_ABANDONED.Enum(), false, "failed"},
		{nil, true, "unknown"},
	}
	for _, tc := range resultCases {
		if got := callLogResult(tc.res, tc.incoming); got != tc.want {
			t.Errorf("callLogResult(%v, incoming=%t) = %q, want %q", tc.res, tc.incoming, got, tc.want)
		}
	}

	selfPhone := types.NewJID("5511999999999", types.DefaultUserServer)
	rec := installRecordingLogger(t)
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClientWithSelf(&mockLIDStore{}, selfPhone), ms, rec)

	unattributable := []*waSyncAction.CallLogRecord{
		{IsIncoming: proto.Bool(true), CallCreatorJID: proto.String("5511888888888@s.whatsapp.net")},
		{CallID: proto.String("NO-PEER-1"), IsIncoming: proto.Bool(false), CallCreatorJID: proto.String(selfPhone.String())},
		{CallID: proto.String("ONLY-SELF"), IsIncoming: proto.Bool(false), Participants: []*waSyncAction.CallLogRecord_ParticipantInfo{{UserJID: proto.String(selfPhone.String())}}},
		{CallID: proto.String("BAD-JID"), IsIncoming: proto.Bool(true), CallCreatorJID: proto.String("not-a-jid")},
		{CallID: proto.String("NO-PEER-5"), IsIncoming: proto.Bool(false)},
		{CallID: proto.String("NO-PEER-6"), IsIncoming: proto.Bool(false)},
	}
	for _, item := range unattributable {
		b.handleEvent(callLogAppStateEvent(item), nil)
	}
	// Non-call-log or empty AppState events must be ignored safely.
	b.handleEvent(&events.AppState{}, nil)
	b.handleEvent(&events.AppState{SyncActionValue: &waSyncAction.SyncActionValue{}}, nil)

	if got := countAllCalls(t, ms); got != 0 {
		t.Fatalf("unattributable records stored %d rows, want 0", got)
	}
	if strings.Count(rec.String(), "Skipping unattributable call-log record") != callLogSkipLogLimit {
		t.Errorf("skip logs = %d, want capped at %d:\n%s", strings.Count(rec.String(), "Skipping unattributable call-log record"), callLogSkipLogLimit, rec.String())
	}
	if strings.Contains(rec.String(), "5511888888888") || strings.Contains(rec.String(), "5511999999999") {
		t.Errorf("skip log leaked private JID:\n%s", rec.String())
	}
}

func TestHistorySyncCallLogRecordsAndMaxAgeFiltering(t *testing.T) {
	selfPhone := types.NewJID("5511999999999", types.DefaultUserServer)
	peer1 := types.NewJID("5511888888888", types.DefaultUserServer)
	peer2 := types.NewJID("5511777777777", types.DefaultUserServer)
	group := types.NewJID("120363000000000001", types.GroupServer)

	ms := newTestMessageStore(t)
	logRec := installRecordingLogger(t)
	b := testBridge(t, newTestClientWithSelf(&mockLIDStore{}, selfPhone), ms, logRec)
	b.HistoryLimits.MaxAge = 7 * 24 * time.Hour

	now := time.Now().UTC().Truncate(time.Second)
	recentSec := now.Add(-2 * time.Hour)
	recentMs := now.Add(-1 * time.Hour)
	expiredSec := now.Add(-30 * 24 * time.Hour)
	expiredMs := now.Add(-15 * 24 * time.Hour)

	syncEvent := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
			CallLogRecords: []*waSyncAction.CallLogRecord{
				{
					CallID:         proto.String("HIST-RECENT-OUT"),
					CallCreatorJID: proto.String(selfPhone.String()),
					IsIncoming:     proto.Bool(false),
					CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
					StartTime:      proto.Int64(recentSec.Unix()),
					Duration:       proto.Int64(95),
					Participants: []*waSyncAction.CallLogRecord_ParticipantInfo{
						{UserJID: proto.String(peer1.String())},
					},
				},
				{
					CallID:         proto.String("HIST-RECENT-GROUP"),
					CallCreatorJID: proto.String(peer1.String()),
					GroupJID:       proto.String(group.String()),
					IsIncoming:     proto.Bool(true),
					IsVideo:        proto.Bool(true),
					CallResult:     waSyncAction.CallLogRecord_ACCEPTEDELSEWHERE.Enum(),
					StartTime:      proto.Int64(recentMs.UnixMilli()),
					Duration:       proto.Int64(300_000),
					Participants: []*waSyncAction.CallLogRecord_ParticipantInfo{
						{UserJID: proto.String(peer1.String())},
						{UserJID: proto.String(peer2.String())},
					},
				},
				{
					CallID:         proto.String("HIST-OLD-SEC"),
					CallCreatorJID: proto.String(peer1.String()),
					IsIncoming:     proto.Bool(true),
					CallResult:     waSyncAction.CallLogRecord_MISSED.Enum(),
					StartTime:      proto.Int64(expiredSec.Unix()),
				},
				{
					CallID:         proto.String("HIST-OLD-MS"),
					CallCreatorJID: proto.String(peer2.String()),
					IsIncoming:     proto.Bool(true),
					CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
					StartTime:      proto.Int64(expiredMs.UnixMilli()),
					Duration:       proto.Int64(45_000),
				},
			},
		},
	}

	b.handleHistorySync(syncEvent)

	if len(syncEvent.Data.CallLogRecords) != 4 {
		t.Fatalf("boundedHistory mutated SDK CallLogRecords slice: len=%d", len(syncEvent.Data.CallLogRecords))
	}
	if got := countAllCalls(t, ms); got != 2 {
		t.Fatalf("stored calls = %d, want 2 (two expired records filtered)", got)
	}
	if b.metrics.historyDropped.Load() != 2 {
		t.Errorf("historyDropped = %d, want 2", b.metrics.historyDropped.Load())
	}

	outRow, ok := readCallLogTestRow(t, ms, "HIST-RECENT-OUT")
	if !ok || outRow.chatJID != peer1.String() || !outRow.isFromMe || outRow.isGroup || outRow.source != callSourceCallLog || outRow.duration.Int64 != 95 {
		t.Errorf("HIST-RECENT-OUT row = %+v found=%t", outRow, ok)
	}
	groupRow, ok := readCallLogTestRow(t, ms, "HIST-RECENT-GROUP")
	if !ok || groupRow.chatJID != group.String() || groupRow.isFromMe || !groupRow.isGroup || groupRow.callType != "video" || groupRow.duration.Int64 != 300 {
		t.Errorf("HIST-RECENT-GROUP row = %+v found=%t", groupRow, ok)
	}
	if _, found := readCallLogTestRow(t, ms, "HIST-OLD-SEC"); found {
		t.Error("expired seconds call-log record was not filtered")
	}
	if _, found := readCallLogTestRow(t, ms, "HIST-OLD-MS"); found {
		t.Error("expired milliseconds call-log record was not filtered")
	}

	// Peer-shared group history (preserveExisting=true) must never ingest CallLogRecords.
	peerShare := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(),
			CallLogRecords: []*waSyncAction.CallLogRecord{{
				CallID:         proto.String("PEER-INJECTED"),
				CallCreatorJID: proto.String(peer1.String()),
				IsIncoming:     proto.Bool(true),
				CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
				StartTime:      proto.Int64(now.Unix()),
				Duration:       proto.Int64(120),
			}},
		},
	}
	b.handleHistorySyncWithShares(peerShare, false, true)
	if _, found := readCallLogTestRow(t, ms, "PEER-INJECTED"); found {
		t.Error("peer-shared history ingested a call_log record")
	}
}

func TestCallLogOngoingDoesNotDowngradeFinalizedCallLog(t *testing.T) {
	peerPhone := types.NewJID("5511888888888", types.DefaultUserServer)
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	ms := newTestMessageStore(t)
	b := testBridge(t, newTestClient(&mockLIDStore{}), ms, installRecordingLogger(t))

	b.handleEvent(callLogAppStateEvent(&waSyncAction.CallLogRecord{
		CallID:         proto.String("C-FINAL"),
		CallCreatorJID: proto.String(peerPhone.String()),
		IsIncoming:     proto.Bool(true),
		CallResult:     waSyncAction.CallLogRecord_ONGOING.Enum(),
		StartTime:      proto.Int64(start.Unix()),
		Duration:       proto.Int64(0),
	}), nil)
	if row, _ := readCallLogTestRow(t, ms, "C-FINAL"); row.result != "answered" {
		t.Fatalf("after ONGOING: result=%q, want answered", row.result)
	}

	b.handleEvent(callLogAppStateEvent(&waSyncAction.CallLogRecord{
		CallID:         proto.String("C-FINAL"),
		CallCreatorJID: proto.String(peerPhone.String()),
		IsIncoming:     proto.Bool(true),
		CallResult:     waSyncAction.CallLogRecord_CONNECTED.Enum(),
		StartTime:      proto.Int64(start.Unix()),
		Duration:       proto.Int64(240),
	}), nil)
	if row, _ := readCallLogTestRow(t, ms, "C-FINAL"); row.result != "ended" || row.duration.Int64 != 240 {
		t.Fatalf("after CONNECTED: %+v", row)
	}

	// Out-of-order ONGOING replay must not regress a finalized call_log row.
	b.handleEvent(callLogAppStateEvent(&waSyncAction.CallLogRecord{
		CallID:         proto.String("C-FINAL"),
		CallCreatorJID: proto.String(peerPhone.String()),
		IsIncoming:     proto.Bool(true),
		CallResult:     waSyncAction.CallLogRecord_ONGOING.Enum(),
		StartTime:      proto.Int64(start.Unix()),
		Duration:       proto.Int64(0),
	}), nil)
	if row, _ := readCallLogTestRow(t, ms, "C-FINAL"); row.result != "ended" || row.duration.Int64 != 240 || row.source != callSourceCallLog {
		t.Fatalf("out-of-order ONGOING downgraded finalized row: %+v", row)
	}
}

func TestEnsureMessageStoreSchemaAddsCallsSourceIdempotently(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Close() }()

	start := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	if _, err := ms.db.Exec(`DROP TABLE calls;
		CREATE TABLE calls (
			call_id TEXT,
			chat_jid TEXT,
			from_jid TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			call_type TEXT,
			is_group BOOLEAN,
			result TEXT,
			duration_sec INTEGER,
			ended_at TIMESTAMP,
			reason TEXT,
			PRIMARY KEY (call_id, chat_jid)
		);
		INSERT INTO calls (call_id, chat_jid, from_jid, timestamp, is_from_me, call_type, is_group, result, duration_sec, ended_at, reason)
		VALUES ('LEGACY-1', '5511888888888@s.whatsapp.net', '5511888888888@s.whatsapp.net', ?, 0, 'voice', 0, 'ended', 12, ?, 'normal');`,
		dbTime(start), dbTime(start.Add(12*time.Second)),
	); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := ensureMessageStoreSchema(ms.db); err != nil {
			t.Fatalf("ensureMessageStoreSchema: %v", err)
		}
	}

	row, found := readCallLogTestRow(t, ms, "LEGACY-1")
	if !found {
		t.Fatal("legacy call row missing after migration")
	}
	if row.source != callSourceLive || row.duration.Int64 != 12 || row.result != "ended" {
		t.Errorf("migrated legacy row = %+v, want source=live duration=12 result=ended", row)
	}

	// Upgraded schema accepts call_log records and protects them from live terminate.
	if err := ms.StoreCallLogRow(callLogRow{
		callID:      "LEGACY-1",
		chatJID:     "5511888888888@s.whatsapp.net",
		fromJID:     "5511888888888@s.whatsapp.net",
		timestamp:   start,
		callType:    "voice",
		result:      "ended",
		durationSec: 360,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.MarkCallTerminated("LEGACY-1", "5511888888888@s.whatsapp.net", "timeout", start.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	row, _ = readCallLogTestRow(t, ms, "LEGACY-1")
	if row.source != callSourceCallLog || row.duration.Int64 != 360 || row.reason.String != "normal" {
		t.Errorf("post-migration call_log row = %+v", row)
	}
}

func TestLIDMigrationPreservesCallLogSourceAndPrecedence(t *testing.T) {
	ms := newTestMessageStore(t)
	path := lidCollisionMapping(t)
	now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)

	if _, err := ms.db.Exec(`INSERT INTO chats(jid) VALUES ('222@s.whatsapp.net')`); err != nil {
		t.Fatal(err)
	}
	// Case 1: LID row is call_log, phone row is live ended -> call_log wins.
	if _, err := ms.db.Exec(
		`INSERT INTO calls(call_id,chat_jid,from_jid,timestamp,is_from_me,call_type,is_group,result,duration_sec,ended_at,reason,source)
		 VALUES ('CL-WINS','111@lid','111@lid',?,0,'voice',0,'ended',754,?,NULL,'call_log'),
		        ('CL-WINS','222@s.whatsapp.net','111@lid',?,0,'voice',0,'ended',5,?,'accepted_elsewhere','live')`,
		dbTime(now), dbTime(now.Add(754*time.Second)), dbTime(now), dbTime(now.Add(5*time.Second)),
	); err != nil {
		t.Fatal(err)
	}
	// Case 2: Phone row is call_log, LID row is live ended -> phone call_log stays untouched.
	if _, err := ms.db.Exec(
		`INSERT INTO calls(call_id,chat_jid,from_jid,timestamp,is_from_me,call_type,is_group,result,duration_sec,ended_at,reason,source)
		 VALUES ('PN-KEEPS','111@lid','111@lid',?,0,'voice',0,'ended',7,?,'ring','live'),
		        ('PN-KEEPS','222@s.whatsapp.net','222@s.whatsapp.net',?,1,'voice',0,'ended',500,?,NULL,'call_log')`,
		dbTime(now), dbTime(now.Add(7*time.Second)), dbTime(now), dbTime(now.Add(500*time.Second)),
	); err != nil {
		t.Fatal(err)
	}
	// Case 3: Solo LID call_log row migrates and keeps source='call_log'.
	if _, err := ms.db.Exec(
		`INSERT INTO calls(call_id,chat_jid,from_jid,timestamp,is_from_me,call_type,is_group,result,duration_sec,ended_at,source)
		 VALUES ('SOLO-CL','111@lid','111@lid',?,1,'video',0,'ended',320,?,'call_log')`,
		dbTime(now), dbTime(now.Add(320*time.Second)),
	); err != nil {
		t.Fatal(err)
	}

	if err := ms.MigrateLegacyLIDChatsToPhoneJIDs(path, testLogger()); err != nil {
		t.Fatal(err)
	}

	if got := countAllCalls(t, ms); got != 3 {
		t.Fatalf("calls count after migration = %d, want 3", got)
	}
	row1, _ := readCallLogTestRow(t, ms, "CL-WINS")
	if row1.chatJID != "222@s.whatsapp.net" || row1.source != callSourceCallLog || row1.duration.Int64 != 754 || row1.reason.String != "accepted_elsewhere" {
		t.Errorf("CL-WINS = %+v", row1)
	}
	row2, _ := readCallLogTestRow(t, ms, "PN-KEEPS")
	if row2.chatJID != "222@s.whatsapp.net" || row2.source != callSourceCallLog || row2.duration.Int64 != 500 || !row2.isFromMe {
		t.Errorf("PN-KEEPS = %+v", row2)
	}
	row3, _ := readCallLogTestRow(t, ms, "SOLO-CL")
	if row3.chatJID != "222@s.whatsapp.net" || row3.source != callSourceCallLog || row3.duration.Int64 != 320 {
		t.Errorf("SOLO-CL = %+v", row3)
	}
}
