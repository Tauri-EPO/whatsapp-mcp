package main

// Counters and a Prometheus text endpoint (GET /metrics), dependency-free.
// Unauthenticated like /api/version: it exposes counts and connection state,
// never message content. WHATSAPP_METRICS=false disables the route.

import (
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const metricsEnv = "WHATSAPP_METRICS"

type metricsRegistry struct {
	undecryptable         [4]atomic.Int64
	undecryptableRequests [7]atomic.Int64

	messagesStored     atomic.Int64
	phoneDeleteForMe   atomic.Int64
	phoneDeleteChat    atomic.Int64
	phoneClearChat     atomic.Int64
	sessionKeepalives  atomic.Int64
	historyMessages    atomic.Int64
	historyDropped     atomic.Int64
	groupHistoryShares atomic.Int64
	storeFailures      atomic.Int64
	messagesSent       atomic.Int64
	sendFailures       atomic.Int64
	mediaDownloads     atomic.Int64
	mediaDownloadFails atomic.Int64
	mediaAutoSizeSkips atomic.Int64
	mediaRefusals      atomic.Int64
	mediaQuotaRefusals atomic.Int64
	mediaEvicted       map[string]uint64
	webhookFailures    atomic.Int64
	reconnects         atomic.Int64
	// chatPolicyReadFailures counts background policy reads that failed closed.
	chatPolicyReadFailures atomic.Int64

	mu       sync.Mutex
	requests map[string]int64 // by status class: "2xx", "4xx", ...
	tempBans map[int]int64
}

func newMetricsRegistry() *metricsRegistry {
	return &metricsRegistry{requests: map[string]int64{}}
}

func (m *metricsRegistry) recordRequest(status int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.requests[fmt.Sprintf("%dxx", status/100)]++
	m.mu.Unlock()
}

// render writes the Prometheus text exposition for the bridge.
func (b *Bridge) renderMetrics() string {
	m := b.metrics
	connected := b.Connected()
	paired := b.isPaired()
	storeBytes, mediaBytes, mediaFiles := int64(0), int64(0), 0
	statusBytes, statusFiles := int64(0), 0
	if b.storeStats != nil {
		storeBytes, mediaBytes, mediaFiles, statusBytes, statusFiles = b.storeStats.snapshotScoped(time.Now())
	}
	usageKnown := true
	if b.mediaStorage().Backend() == "s3" {
		if usage, err := b.mediaStorage().Usage(b.ctx); err == nil {
			mediaBytes, mediaFiles, statusBytes, statusFiles = usage.Bytes, usage.Files, usage.StatusBytes, usage.StatusFiles
		} else {
			usageKnown = false
		}
	}
	bool01 := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	var out []string
	// Fixed labels are present even before the first failure.
	out = append(out, "# HELP whatsapp_bridge_undecryptable_total Deliveries this device could not decrypt.", "# TYPE whatsapp_bridge_undecryptable_total counter")
	for i, reason := range []string{"unavailable", "unavailable_view_once", "decrypt_failed", "decrypt_failed_hidden"} {
		out = append(out, fmt.Sprintf("whatsapp_bridge_undecryptable_total{reason=%q} %d", reason, m.undecryptable[i].Load()))
	}
	out = append(out, "# HELP whatsapp_bridge_undecryptable_rerequests_total Bounded phone recovery attempts.", "# TYPE whatsapp_bridge_undecryptable_rerequests_total counter")
	for i, result := range []string{"sent", "failed", "rate_limited", "dropped", "expired", "policy", "blocked"} {
		out = append(out, fmt.Sprintf("whatsapp_bridge_undecryptable_rerequests_total{result=%q} %d", result, m.undecryptableRequests[i].Load()))
	}
	add := func(name, help, kind string, value string) {
		out = append(out, "# HELP "+name+" "+help, "# TYPE "+name+" "+kind, name+" "+value)
	}
	pools := []struct {
		name string
		db   *sql.DB
	}{{"session", b.sessionDB}}
	if b.Store != nil {
		pools = append(pools, struct {
			name string
			db   *sql.DB
		}{"messages", b.Store.db}, struct {
			name string
			db   *sql.DB
		}{"contacts", b.Store.waDB})
	}
	out = append(out,
		"# HELP whatsapp_bridge_db_in_use Connections currently in use by a bounded database pool.",
		"# TYPE whatsapp_bridge_db_in_use gauge",
		"# HELP whatsapp_bridge_db_wait_total Requests that waited for a database connection.",
		"# TYPE whatsapp_bridge_db_wait_total counter",
		"# HELP whatsapp_bridge_db_wait_seconds_total Seconds spent waiting for database connections.",
		"# TYPE whatsapp_bridge_db_wait_seconds_total counter")
	for _, pool := range pools {
		if pool.db == nil {
			continue
		}
		stats := pool.db.Stats()
		out = append(out, fmt.Sprintf("whatsapp_bridge_db_in_use{pool=%q} %d", pool.name, stats.InUse),
			fmt.Sprintf("whatsapp_bridge_db_wait_total{pool=%q} %d", pool.name, stats.WaitCount),
			fmt.Sprintf("whatsapp_bridge_db_wait_seconds_total{pool=%q} %.9f", pool.name, stats.WaitDuration.Seconds()))
	}
	add("whatsapp_bridge_up", "1 while the process serves requests.", "gauge", "1")
	if rw := b.RuntimeWebhook; rw != nil {
		add("whatsapp_bridge_runtime_webhook_deliveries_total", "Successful runtime webhook POSTs, including synthetic tests.", "counter", fmt.Sprint(rw.deliveries.Load()))
		add("whatsapp_bridge_runtime_webhook_failures_total", "Runtime subscribed events whose delivery retries failed.", "counter", fmt.Sprint(rw.failures.Load()))
		add("whatsapp_bridge_runtime_webhook_dropped_total", "Runtime subscribed events discarded.", "counter", fmt.Sprint(rw.dropped.Load()))
	}
	if b.RuntimeDefaults != nil {
		if snapshot, err := b.settingsSnapshot(b.ctx); err == nil {
			add("whatsapp_runtime_settings_version", "Last committed runtime settings version.", "gauge", fmt.Sprint(snapshot.Version))
		}
		add("whatsapp_bridge_chat_policy_read_failures_total", "Runtime chat policy reads that failed; every chat is denied on one.", "counter", fmt.Sprint(m.chatPolicyReadFailures.Load()))
	}
	add("whatsapp_bridge_connected", "1 while connected to WhatsApp.", "gauge", fmt.Sprint(bool01(connected)))
	add("whatsapp_bridge_paired", "1 while a WhatsApp session is paired.", "gauge", fmt.Sprint(bool01(paired)))
	add("whatsapp_bridge_uptime_seconds", "Seconds since the bridge started.", "gauge", fmt.Sprintf("%.0f", time.Since(b.startedAt).Seconds()))
	add("whatsapp_bridge_store_bytes", "Bytes under the store directory (databases + media).", "gauge", fmt.Sprint(storeBytes))
	add("whatsapp_bridge_media_bytes", "Bytes of cached media.", "gauge", fmt.Sprint(mediaBytes))
	add("whatsapp_bridge_media_files", "Cached media files.", "gauge", fmt.Sprint(mediaFiles))
	out = append(out, "# HELP whatsapp_bridge_media_cached_bytes Cached bytes by scope.", "# TYPE whatsapp_bridge_media_cached_bytes gauge", fmt.Sprintf("whatsapp_bridge_media_cached_bytes{scope=\"status\"} %d", statusBytes), fmt.Sprintf("whatsapp_bridge_media_cached_bytes{scope=\"chats\"} %d", mediaBytes-statusBytes), "# HELP whatsapp_bridge_media_cached_files Cached files by scope.", "# TYPE whatsapp_bridge_media_cached_files gauge", fmt.Sprintf("whatsapp_bridge_media_cached_files{scope=\"status\"} %d", statusFiles), fmt.Sprintf("whatsapp_bridge_media_cached_files{scope=\"chats\"} %d", mediaFiles-statusFiles))
	out = append(out, b.mediaQuotaMetrics()...)
	out = append(out, fmt.Sprintf("whatsapp_bridge_media_cached_bytes{backend=%q} %d", b.mediaStorage().Backend(), mediaBytes), fmt.Sprintf("whatsapp_bridge_media_cached_files{backend=%q} %d", b.mediaStorage().Backend(), mediaFiles))
	if quota, _, _, err := b.mediaQuotaSettings(b.ctx); err == nil {
		add("whatsapp_bridge_media_quota_bytes", "Instance media cache ceiling.", "gauge", fmt.Sprint(quota))
		b.observeMediaQuotaIfKnown(quota, mediaBytes, usageKnown)
	}
	out = append(out, "# HELP whatsapp_bridge_messages_removed_total Messages removed from the local archive.", "# TYPE whatsapp_bridge_messages_removed_total counter")
	for i, path := range removalPaths() {
		var n int64
		if b.Store != nil {
			n = b.Store.removals.counts[i].Load()
		}
		out = append(out, fmt.Sprintf(`whatsapp_bridge_messages_removed_total{path=%q} %d`, path, n))
	}
	out = append(out, "# HELP whatsapp_bridge_phone_removals_total Observed phone removals, excluding full sync replays.", "# TYPE whatsapp_bridge_phone_removals_total counter",
		fmt.Sprintf(`whatsapp_bridge_phone_removals_total{kind="delete_for_me"} %d`, m.phoneDeleteForMe.Load()),
		fmt.Sprintf(`whatsapp_bridge_phone_removals_total{kind="delete_chat"} %d`, m.phoneDeleteChat.Load()),
		fmt.Sprintf(`whatsapp_bridge_phone_removals_total{kind="clear_chat"} %d`, m.phoneClearChat.Load()))
	add("whatsapp_bridge_messages_stored_total", "Inbound/outbound messages written from live events.", "counter", fmt.Sprint(m.messagesStored.Load()))
	add("whatsapp_bridge_session_keepalives_total", "Times the device was marked available and unavailable again so WhatsApp counts it as in use.", "counter", fmt.Sprint(m.sessionKeepalives.Load()))
	add("whatsapp_bridge_history_messages_total", "Messages written from history sync.", "counter", fmt.Sprint(m.historyMessages.Load()))
	add("whatsapp_bridge_history_sync_progress", "Latest phone history sync progress (0-100).", "gauge", fmt.Sprint(b.historyProgress.snapshot().Progress))
	out = append(out, "# HELP whatsapp_bridge_history_dropped_total History messages refused before ingest.", "# TYPE whatsapp_bridge_history_dropped_total counter", fmt.Sprintf("whatsapp_bridge_history_dropped_total{reason=\"age\"} %d", m.historyDropped.Load()))
	if b.storeStats != nil {
		messages, session, rows, _ := b.archiveStats(time.Now())
		out = append(out, "# HELP whatsapp_bridge_db_bytes Database main file plus WAL bytes.", "# TYPE whatsapp_bridge_db_bytes gauge", fmt.Sprintf("whatsapp_bridge_db_bytes{db=\"messages\"} %d", messages), fmt.Sprintf("whatsapp_bridge_db_bytes{db=\"whatsapp\"} %d", session))
		add("whatsapp_bridge_messages_rows", "Message row count refreshed with store usage.", "gauge", fmt.Sprint(rows))
	}
	add("whatsapp_bridge_message_store_failures_total", "Message, history, chat, call and label rows or archive updates that could not be written.", "counter", fmt.Sprint(m.storeFailures.Load()))
	add("whatsapp_bridge_group_history_shares_total", "Group history bundle and notice messages seen (a member was added with history sharing); logged, not decoded.", "counter", fmt.Sprint(m.groupHistoryShares.Load()))
	add("whatsapp_bridge_messages_sent_total", "Successful /api/send calls.", "counter", fmt.Sprint(m.messagesSent.Load()))
	add("whatsapp_bridge_send_failures_total", "Failed /api/send calls.", "counter", fmt.Sprint(m.sendFailures.Load()))
	add("whatsapp_bridge_media_downloads_total", "Media files downloaded.", "counter", fmt.Sprint(m.mediaDownloads.Load()))
	add("whatsapp_bridge_media_download_failures_total", "Media downloads that failed.", "counter", fmt.Sprint(m.mediaDownloadFails.Load()))
	add("whatsapp_bridge_media_autodownload_size_skips_total", "Automatic media caching skipped because declared or actual bytes exceed the cap.", "counter", fmt.Sprint(m.mediaAutoSizeSkips.Load()))
	add("whatsapp_bridge_media_refusals_total", "Media downloads refused for an unsafe row identity.", "counter", fmt.Sprint(m.mediaRefusals.Load()))
	autoQueued, autoRunning, autoDropped := 0, int64(0), int64(0)
	if b.autoDownloads != nil {
		autoQueued, autoRunning, autoDropped = b.autoDownloads.queued(), b.autoDownloads.running(), b.autoDownloads.dropped()
	}
	add("whatsapp_bridge_media_autodownload_queued", "Inbound media waiting for an auto-download worker.", "gauge", fmt.Sprint(autoQueued))
	add("whatsapp_bridge_media_autodownload_running", "Inbound media being cached right now.", "gauge", fmt.Sprint(autoRunning))
	add("whatsapp_bridge_media_autodownload_drops_total", "Inbound media not cached on arrival because the auto-download queue was full.", "counter", fmt.Sprint(autoDropped))
	add("whatsapp_bridge_webhook_failures_total", "Outbound webhook POSTs that failed.", "counter", fmt.Sprint(m.webhookFailures.Load()))
	add("whatsapp_bridge_reconnects_total", "Reconnection attempts.", "counter", fmt.Sprint(m.reconnects.Load()))
	problem, _ := b.connectionSnapshot()
	out = append(out, "# HELP whatsapp_bridge_connection_problem Current connection problem.", "# TYPE whatsapp_bridge_connection_problem gauge")
	for _, kind := range []string{"unlinked", "locked", "banned", "temporarily_banned", "client_outdated", "server_error", "other"} {
		current := problem != nil && problem.Kind == kind || kind == "unlinked" && problem.isUnlinked()
		out = append(out, fmt.Sprintf("whatsapp_bridge_connection_problem{kind=%q} %d", kind, bool01(current)))
	}
	m.mu.Lock()
	out = append(out, "# HELP whatsapp_bridge_temp_bans_total Temporary bans by WhatsApp reason (0 is unknown).", "# TYPE whatsapp_bridge_temp_bans_total counter")
	for _, reason := range []int{0, 101, 102, 103, 104, 106} {
		out = append(out, fmt.Sprintf("whatsapp_bridge_temp_bans_total{reason=%q} %d", fmt.Sprint(reason), m.tempBans[reason]))
	}
	classes := make([]string, 0, len(m.requests))
	for k := range m.requests {
		classes = append(classes, k)
	}
	sort.Strings(classes)
	out = append(out, "# HELP whatsapp_bridge_http_requests_total REST requests by status class.", "# TYPE whatsapp_bridge_http_requests_total counter")
	for _, k := range classes {
		out = append(out, fmt.Sprintf("whatsapp_bridge_http_requests_total{class=%q} %d", k, m.requests[k]))
	}
	m.mu.Unlock()
	result := ""
	for _, l := range out {
		result += l + "\n"
	}
	return result + b.sendMetrics()
}

func (b *Bridge) handleMetrics() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(b.renderMetrics()))
	}
}
