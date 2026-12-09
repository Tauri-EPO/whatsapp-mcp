package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

type runtimeWebhookOptions struct {
	Enabled, AllowPorts bool
	FailureLimit        int
	DeniedFilters       runtimeWebhookFilters
	DeniedConnection    bool // explicit WEBHOOK_FORWARD_CONNECTION_EVENTS=false
}

func parseRuntimeWebhookOptions(getenv func(string) string, switches bridgeSwitches) (runtimeWebhookOptions, error) {
	o := runtimeWebhookOptions{FailureLimit: 50}
	var err error
	o.Enabled, err = parseBoolEnv("WHATSAPP_WEBHOOK_RUNTIME", getenv("WHATSAPP_WEBHOOK_RUNTIME"), false)
	if err != nil {
		return o, err
	}
	o.AllowPorts, err = parseBoolEnv("WHATSAPP_WEBHOOK_RUNTIME_ALLOW_PORTS", getenv("WHATSAPP_WEBHOOK_RUNTIME_ALLOW_PORTS"), false)
	if err != nil {
		return o, err
	}
	if v := getenv("WHATSAPP_WEBHOOK_RUNTIME_FAILURE_LIMIT"); v != "" {
		o.FailureLimit, err = strconv.Atoi(v)
		if err != nil || o.FailureLimit < 1 || o.FailureLimit > 100 {
			return o, errors.New("WHATSAPP_WEBHOOK_RUNTIME_FAILURE_LIMIT must be 1-100")
		}
	}
	o.DeniedFilters = runtimeWebhookFilters{
		ForwardSelf:       switches.Explicit.ForwardSelf && !switches.ForwardSelf,
		ForwardChannels:   switches.Explicit.ForwardChannels && !switches.ForwardChannels,
		ForwardBroadcasts: switches.Explicit.ForwardBroadcasts && !switches.ForwardBroadcasts,
	}
	o.DeniedConnection = switches.Explicit.ForwardConnection && !switches.ForwardConnection
	return o, nil
}

type runtimeWebhookFilters struct {
	ForwardSelf       bool `json:"forward_self"`
	ForwardChannels   bool `json:"forward_channels"`
	ForwardBroadcasts bool `json:"forward_broadcasts"`
	ForwardStatus     bool `json:"forward_status"`
}

type runtimeWebhookConfig struct {
	URL               string   `json:"url"`
	Events            []string `json:"events"`
	Secret            string   `json:"secret"`
	HeaderPrefix      string   `json:"header_prefix"`
	Authorization     string   `json:"authorization,omitempty"`
	ForwardSelf       *bool    `json:"forward_self,omitempty"`
	ForwardChannels   *bool    `json:"forward_channels,omitempty"`
	ForwardBroadcasts *bool    `json:"forward_broadcasts,omitempty"`
	// Receiver-only chat list for message.received; nil (absent or null) = every
	// chat the effective chat policy allows. Never echoed: views show its size.
	AllowedChats *[]string `json:"allowed_chats,omitempty"`
}

// maxWebhookAllowedChats bounds the list: a direct message from a phone checks
// every exact LID entry for a twin (allowsIdentity), so the per-message cost on
// the receive path grows with it, and the whole PUT stays within its body limit.
const maxWebhookAllowedChats = 100

// webhookChatFilter is the sanitized receiver list: its mode ("all" or "list")
// and its number of entries, never the entries themselves.
type webhookChatFilter struct {
	Mode    string `json:"mode"`
	Entries int    `json:"entries"`
}

var allChatsFilter = webhookChatFilter{Mode: "all"}

// receiverChatPolicy validates allowed_chats with the chats.allowed parser. A
// present list is always restrictive, so [] admits nothing (fail closed).
func receiverChatPolicy(list *[]string) (*chatPolicy, webhookChatFilter, error) {
	if list == nil {
		return nil, allChatsFilter, nil
	}
	if len(*list) > maxWebhookAllowedChats {
		return nil, webhookChatFilter{}, errors.New("allowed_chats accepts at most " + strconv.Itoa(maxWebhookAllowedChats) + " entries")
	}
	policy, err := parseChatEntries(*list)
	if err != nil {
		return nil, webhookChatFilter{}, errors.New("allowed_chats: " + err.Error())
	}
	policy.restricted, policy.source = true, "receiver allowed_chats"
	return &policy, webhookChatFilter{Mode: "list", Entries: len(policy.entries())}, nil
}

type runtimeWebhookState struct {
	runtimeWebhookFilters
	URL               string            `json:"url"`
	Enabled           bool              `json:"enabled"`
	Events            []string          `json:"events"`
	HeaderPrefix      string            `json:"header_prefix"`
	Fingerprint       string            `json:"secret_fingerprint"`
	AuthSet           bool              `json:"authorization_set"`
	AllowedChats      webhookChatFilter `json:"allowed_chats"`
	Failures          int               `json:"consecutive_failures"`
	LastSuccess       *time.Time        `json:"last_success"`
	FailingSince      *time.Time        `json:"failing_since"`
	LastFailureAt     *time.Time        `json:"last_failure_at"`
	LastFailureStatus *int              `json:"last_failure_status"`
	Reason            string            `json:"reason"`
	Queued            int               `json:"queued"`
	Dropped           uint64            `json:"dropped"`
}

type runtimeWebhookEvent struct {
	connection          *connectionPayload
	storage             *storageWarningPayload
	ID                  string           `json:"event_id"`
	Event               string           `json:"event"`
	MessageID           string           `json:"message_id,omitempty"`
	Chat                string           `json:"chat,omitempty"`
	Sender              string           `json:"sender,omitempty"`
	Type                string           `json:"type"`
	Text                string           `json:"text"`
	Timestamp           time.Time        `json:"timestamp"`
	FromMe              bool             `json:"from_me"`
	Stored              bool             `json:"stored"`
	MediaReference      string           `json:"media_reference,omitempty"`
	ReactionToMessageID string           `json:"reaction_to_message_id,omitempty"`
	ReactionRemoved     *bool            `json:"reaction_removed,omitempty"`
	MentionsMe          bool             `json:"mentions_me,omitempty"`
	Mentions            []runtimeMention `json:"mentions,omitempty"`
	SenderName          string           `json:"sender_name,omitempty"`
	SenderNameUnknown   bool             `json:"sender_name_unknown,omitempty"`
	MentionedNames      []*string        `json:"mentioned_names,omitempty"`
	MentionsOwner       bool             `json:"mentions_owner,omitempty"`
}

func (event runtimeWebhookEvent) withMentionView(view webhookMentionView) runtimeWebhookEvent {
	event.MentionsMe = view.Me
	event.Mentions = view.runtime()
	event.SenderName = view.SenderName
	event.SenderNameUnknown = view.SenderUnknown
	event.MentionedNames = view.Names
	event.MentionsOwner = view.Owner
	return event
}

// runtimeMention is one resolved @-mention on the snake_case receiver payload.
type runtimeMention struct {
	JID   string `json:"jid,omitempty"`
	Phone string `json:"phone,omitempty"`
	LID   string `json:"lid,omitempty"`
	Name  string `json:"name,omitempty"`
	IsMe  bool   `json:"is_me,omitempty"`
}

type runtimeWebhookDelivery struct {
	body []byte
	id   string
	at   time.Time
	test bool
}
type runtimeWebhookGeneration struct {
	config  runtimeWebhookConfig
	filters runtimeWebhookFilters
	chats   *chatPolicy // receiver allowed_chats; nil admits every chat
	ctx     context.Context
	cancel  context.CancelFunc
	queue   chan runtimeWebhookDelivery
	// Serializes synthetic tests with background delivery, including failure state.
	delivery chan struct{}
	client   *http.Client
}

// Configuration and the bounded queue are process-local; replacing/removing the
// receiver cancels the old generation, so queued events never change destinations.
type runtimeWebhook struct {
	mu                            sync.Mutex
	ctx                           context.Context
	options                       runtimeWebhookOptions
	state                         runtimeWebhookState
	authFailures                  int
	failingSinceMono              time.Time
	generation                    *runtimeWebhookGeneration
	lookup                        func(context.Context, string) ([]net.IPAddr, error)
	dial                          func(context.Context, string, string) (net.Conn, error)
	now                           func() time.Time
	failureWindow                 time.Duration
	authFailureLimit              int
	maxRetryAfter                 time.Duration
	wait                          func(context.Context, time.Duration) bool
	backoff                       time.Duration
	maxAge                        time.Duration
	headerTimeout, requestTimeout time.Duration
	dialTimeout, handshakeTimeout time.Duration
	testTimeout                   time.Duration
	deliveryContext               func(context.Context, time.Time) (context.Context, context.CancelFunc)
	tlsConfig                     *tls.Config
	log                           waLog.Logger
	lastDropLog                   time.Time
	pendingDropLog                uint64
	deliveries, failures, dropped atomic.Uint64
	// The latest recorded connection transition, delivered once to a
	// configuration that newly selects connection.changed (a receiver configured
	// after startup still learns that the bridge waits for pairing).
	lastConnection             *connectionPayload
	storeWarning, quotaWarning *storageWarningPayload
}

func newRuntimeWebhook(ctx context.Context, options runtimeWebhookOptions) *runtimeWebhook {
	d := &net.Dialer{Timeout: 3 * time.Second}
	return &runtimeWebhook{ctx: ctx, options: options, lookup: net.DefaultResolver.LookupIPAddr, dial: d.DialContext,
		now: time.Now, failureWindow: 24 * time.Hour, authFailureLimit: 5, maxRetryAfter: 60 * time.Second, wait: waitRuntimeWebhook,
		backoff: time.Second, maxAge: 5 * time.Minute, headerTimeout: 5 * time.Second, requestTimeout: 10 * time.Second,
		dialTimeout: 3 * time.Second, handshakeTimeout: 3 * time.Second, testTimeout: 12 * time.Second,
		deliveryContext: context.WithDeadline, log: bridgeLog}
}

func waitRuntimeWebhook(ctx context.Context, delay time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *runtimeWebhook) currentTime() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

func (w *runtimeWebhook) waitFor(ctx context.Context, delay time.Duration) bool {
	if w.wait != nil {
		return w.wait(ctx, delay)
	}
	return waitRuntimeWebhook(ctx, delay)
}

func copyTimePtr(src *time.Time) *time.Time {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func copyIntPtr(src *int) *int {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func (w *runtimeWebhook) snapshot() runtimeWebhookState {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.state
	s.Events = append([]string{}, s.Events...)
	s.LastSuccess = copyTimePtr(s.LastSuccess)
	s.FailingSince = copyTimePtr(s.FailingSince)
	s.LastFailureAt = copyTimePtr(s.LastFailureAt)
	s.LastFailureStatus = copyIntPtr(s.LastFailureStatus)
	if s.AllowedChats.Mode == "" {
		s.AllowedChats = allChatsFilter // no receiver: nothing narrows
	}
	if w.generation != nil {
		s.Queued = len(w.generation.queue)
	}
	return s
}

func (w *runtimeWebhook) configured() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.generation != nil
}

func (cfg *runtimeWebhookConfig) UnmarshalJSON(data []byte) error {
	type config runtimeWebhookConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode((*config)(cfg)); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for field, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			for _, filter := range []string{"forward_self", "forward_channels", "forward_broadcasts"} {
				if strings.EqualFold(field, filter) {
					return errors.New("receiver filters must be JSON booleans")
				}
			}
		}
	}
	return nil
}

// subscriber returns the configured generation selecting event, or nil. Its
// config and filters never change, so one lock read decides admission and a
// receiver replaced afterwards is detected at enqueue instead of being
// filtered with the previous generation's values.
func (w *runtimeWebhook) subscriber(event string) *runtimeWebhookGeneration {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.generation == nil || !slices.Contains(w.generation.config.Events, event) {
		return nil
	}
	return w.generation
}

// Recording and queueing share mu with configure, so a receiver configured
// concurrently gets the current state exactly once and in order.
func (b *Bridge) queueRuntimeConnection(payload connectionPayload) {
	w := b.RuntimeWebhook
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastConnection = &payload
	w.enqueueLocked(w.generation, runtimeWebhookEvent{Event: "connection.changed", connection: &payload})
}

// Storage warnings carry only fixed lifecycle fields, never account or storage identity.
type storageWarningPayload struct {
	Type  string    `json:"type"`
	State string    `json:"state"`
	At    time.Time `json:"at"`
}

func (b *Bridge) queueRuntimeStorageWarning(kind, state string) {
	w := b.RuntimeWebhook
	if w == nil {
		return
	}
	payload := storageWarningPayload{Type: kind, State: state, At: time.Now().UTC()}
	w.mu.Lock()
	defer w.mu.Unlock()
	var current *storageWarningPayload
	if state != "" {
		current = &payload
	}
	switch kind {
	case "store":
		w.storeWarning = current
	case "media_quota":
		w.quotaWarning = current
	}
	if current != nil {
		w.enqueueLocked(w.generation, runtimeWebhookEvent{Event: "storage.warning", storage: current})
	}
}

// Caller holds mu. Logs and process-lifetime counters never carry receiver data.
func (w *runtimeWebhook) dropLocked(reason string, count uint64) {
	if count == 0 {
		return
	}
	w.state.Dropped += count
	w.dropped.Add(count)
	if reason == "disabled" || reason == "queue_full" {
		w.pendingDropLog += count
		if time.Since(w.lastDropLog) < time.Minute {
			return
		}
		count, w.pendingDropLog = w.pendingDropLog, 0
		w.lastDropLog = time.Now()
		reason = "disabled or queue_full"
	}
	w.log.Errorf("Runtime webhook discarded %d event(s): %s", count, reason)
}

// Caller holds mu; admission is stopped before draining a retired queue.
func (w *runtimeWebhook) drainLocked(g *runtimeWebhookGeneration, reason string) {
	var count uint64
	for {
		select {
		case <-g.queue:
			count++
		default:
			w.dropLocked(reason, count)
			return
		}
	}
}

// Restrict IPv6 to native global unicast: mapped IPv4 is checked as IPv4;
// translation/tunnel prefixes cannot hide a forbidden embedded IPv4 address.
func publicWebhookIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return false
	}
	for _, cidr := range []string{"0.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "168.63.129.16/32"} {
		if netip.MustParsePrefix(cidr).Contains(a) {
			return false
		}
	}
	if a.Is6() {
		return netip.MustParsePrefix("2000::/3").Contains(a) && !netip.MustParsePrefix("2001::/23").Contains(a) && !netip.MustParsePrefix("2001:db8::/32").Contains(a) && !netip.MustParsePrefix("2002::/16").Contains(a)
	}
	return true
}

func (w *runtimeWebhook) receiver(ctx context.Context, raw string) (*url.URL, []string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(raw) > 2048 {
		return nil, nil, errors.New("receiver requires an HTTPS URL without credentials or fragment")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || (!w.options.AllowPorts && n != 443) {
		return nil, nil, errors.New("receiver port is not allowed")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addresses, err := w.lookup(ctx, u.Hostname())
	if err != nil || len(addresses) == 0 {
		return nil, nil, errors.New("receiver DNS lookup failed")
	}
	pinned := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if address.Zone != "" || !publicWebhookIP(address.IP) {
			return nil, nil, errors.New("receiver address is forbidden")
		}
		pinned = append(pinned, net.JoinHostPort(address.IP.String(), port))
	}
	return u, pinned, nil
}

func validWebhookPrefix(prefix string) bool {
	if len(prefix) < 3 || len(prefix) > 48 || !strings.HasPrefix(prefix, "X-") {
		return false
	}
	for _, c := range prefix {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// validWebhookAuthorization accepts a complete Authorization header value:
// nonblank, at most 2100 bytes and printable ASCII only, so CR/LF and every
// other control byte (header injection) are refused before any request.
func validWebhookAuthorization(value string) bool {
	if len(value) > 2100 || strings.TrimSpace(value) == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func (w *runtimeWebhook) configure(ctx context.Context, cfg runtimeWebhookConfig, filters runtimeWebhookFilters) error {
	if len(cfg.Secret) < 32 || len(cfg.Secret) > 256 {
		return errors.New("secret must contain 32-256 bytes")
	}
	if cfg.Authorization != "" && !validWebhookAuthorization(cfg.Authorization) {
		return errors.New("authorization must be empty to send none, or a non-blank header value of at most 2100 printable ASCII bytes, without CR, LF or other control characters")
	}
	if len(cfg.Events) < 1 || len(cfg.Events) > 3 {
		return errors.New("events must select message.received, connection.changed and/or storage.warning")
	}
	seen := make(map[string]bool)
	for _, event := range cfg.Events {
		if (event != "message.received" && event != "connection.changed" && event != "storage.warning") || seen[event] {
			return errors.New("events must select message.received, connection.changed and/or storage.warning without duplicates")
		}
		seen[event] = true
	}
	if seen["connection.changed"] && w.options.DeniedConnection {
		return errors.New("connection.changed cannot widen an explicit deployment WEBHOOK_FORWARD_CONNECTION_EVENTS=false")
	}
	for _, filter := range []struct {
		value     *bool
		effective *bool
		denied    bool
	}{
		{cfg.ForwardSelf, &filters.ForwardSelf, w.options.DeniedFilters.ForwardSelf},
		{cfg.ForwardChannels, &filters.ForwardChannels, w.options.DeniedFilters.ForwardChannels},
		{cfg.ForwardBroadcasts, &filters.ForwardBroadcasts, w.options.DeniedFilters.ForwardBroadcasts},
	} {
		if filter.value != nil {
			if *filter.value && filter.denied {
				return errors.New("receiver filters cannot widen an explicit deployment false")
			}
			*filter.effective = *filter.value
		}
	}
	if cfg.HeaderPrefix == "" {
		cfg.HeaderPrefix = "X-Webhook"
	}
	if !validWebhookPrefix(cfg.HeaderPrefix) {
		return errors.New("header_prefix must be an X- prefixed HTTP token of 3-48 characters")
	}
	chats, chatFilter, err := receiverChatPolicy(cfg.AllowedChats)
	if err != nil {
		return err
	}
	u, _, err := w.receiver(ctx, cfg.URL)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	prev := w.generation
	// A new receiver, a new selection or a re-enabled one learns the current state.
	replay := prev == nil || !w.state.Enabled || prev.config.URL != cfg.URL || !slices.Contains(prev.config.Events, "connection.changed")
	if prev != nil {
		prev.cancel()
		w.drainLocked(prev, "configuration_changed")
	}
	child, cancel := context.WithCancel(w.ctx)
	g := &runtimeWebhookGeneration{config: cfg, filters: filters, chats: chats, ctx: child, cancel: cancel, queue: make(chan runtimeWebhookDelivery, 256), delivery: make(chan struct{}, 1)}
	g.client = w.client(g, u)
	sum := sha256.Sum256([]byte(cfg.Secret))
	u.RawQuery, u.ForceQuery = "", false
	w.state = runtimeWebhookState{runtimeWebhookFilters: filters, URL: u.String(), Enabled: true, Events: append([]string{}, cfg.Events...), HeaderPrefix: cfg.HeaderPrefix, Fingerprint: hex.EncodeToString(sum[:8]), AuthSet: cfg.Authorization != "", AllowedChats: chatFilter}
	w.authFailures = 0
	w.failingSinceMono = time.Time{}
	w.generation = g
	if replay && w.lastConnection != nil {
		w.enqueueLocked(g, runtimeWebhookEvent{Event: "connection.changed", connection: w.lastConnection})
	}
	for _, warning := range []*storageWarningPayload{w.storeWarning, w.quotaWarning} {
		if warning != nil {
			w.enqueueLocked(g, runtimeWebhookEvent{Event: "storage.warning", storage: warning})
		}
	}
	go w.run(g)
	return nil
}

func (w *runtimeWebhook) remove() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.generation != nil {
		w.generation.cancel()
		w.drainLocked(w.generation, "configuration_changed")
	}
	w.generation = nil
	w.state = runtimeWebhookState{}
	w.authFailures = 0
	w.failingSinceMono = time.Time{}
}

func webhookDelivery(event runtimeWebhookEvent) (runtimeWebhookDelivery, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return runtimeWebhookDelivery{}, err
	}
	event.ID = hex.EncodeToString(id)
	var payload any = event
	if event.connection != nil {
		payload = struct {
			ID    string `json:"event_id"`
			Event string `json:"event"`
			*connectionPayload
		}{event.ID, event.Event, event.connection}
	}
	if event.storage != nil {
		payload = struct {
			ID    string `json:"event_id"`
			Event string `json:"event"`
			*storageWarningPayload
		}{event.ID, event.Event, event.storage}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return runtimeWebhookDelivery{}, err
	}
	// A long mention-name list on a message that already fit is omitted
	// rather than dropping the event. mentions_me, mentions_owner,
	// sender_name and sender_name_unknown stay. A payload that is still
	// over the limit is refused.
	if len(body) > 64<<10 && event.connection == nil && event.storage == nil && event.MentionedNames != nil {
		event.MentionedNames = nil
		body, err = json.Marshal(event)
		if err != nil {
			return runtimeWebhookDelivery{}, err
		}
	}
	if len(body) > 64<<10 {
		return runtimeWebhookDelivery{}, errors.New("event exceeds the 64 KiB payload limit")
	}
	return runtimeWebhookDelivery{body: body, id: event.ID, at: time.Now(), test: event.Event == "webhook.test"}, nil
}

// Caller holds mu. g is the generation that admitted the event; an event
// admitted for a replaced or removed receiver is abandoned like its queue.
func (w *runtimeWebhook) enqueueLocked(g *runtimeWebhookGeneration, event runtimeWebhookEvent) {
	if g == nil || !slices.Contains(g.config.Events, event.Event) {
		return
	}
	if g != w.generation {
		w.dropLocked("configuration_changed", 1)
		return
	}
	if !w.state.Enabled {
		w.dropLocked("disabled", 1)
		return
	}
	d, err := webhookDelivery(event)
	if err != nil {
		w.dropLocked("payload_limit", 1)
		return
	}
	select {
	case g.queue <- d:
	default:
		w.dropLocked("queue_full", 1)
	}
}

type runtimeWebhookAddresses struct{}

// Request, dial and TLS limits are fields, like backoff and maxAge, so a test
// of cancellation can put them out of reach and prove the cause; production
// keeps the constructor's values.
func (w *runtimeWebhook) client(g *runtimeWebhookGeneration, u *url.URL) *http.Client {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if w.tlsConfig != nil {
		tlsConfig = w.tlsConfig.Clone()
	}
	tlsConfig.ServerName = u.Hostname()
	transport := &http.Transport{Proxy: nil, TLSClientConfig: tlsConfig, TLSHandshakeTimeout: w.handshakeTimeout, ResponseHeaderTimeout: w.headerTimeout,
		MaxIdleConns: 1, MaxIdleConnsPerHost: 1, IdleConnTimeout: 90 * time.Second,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			// Transport preserves request context values even when it detaches
			// cancellation for pooled dialing. This immutable list belongs to
			// the attempt whose complete DNS answer was validated below.
			pinned, _ := ctx.Value(runtimeWebhookAddresses{}).([]string)
			ctx, cancel := context.WithTimeout(ctx, w.dialTimeout)
			defer cancel()
			lastErr := errors.New("no validated receiver addresses")
			for i, address := range pinned {
				host, _, err := net.SplitHostPort(address)
				if err != nil || !publicWebhookIP(net.ParseIP(host)) {
					return nil, errors.New("receiver address is forbidden")
				}
				// Leave time for fallback, but give the sole/last address the
				// entire remainder rather than imposing a 300 ms ceiling.
				deadline, _ := ctx.Deadline()
				budget := time.Until(deadline)
				if i < len(pinned)-1 {
					budget = min(300*time.Millisecond, budget/time.Duration(len(pinned)-i))
				}
				attemptCtx, stop := context.WithTimeout(ctx, budget)
				conn, err := w.dial(attemptCtx, network, address)
				stop()
				if err == nil {
					return conn, nil
				}
				lastErr = err
				if ctx.Err() != nil {
					break
				}
			}
			return nil, lastErr
		}}
	context.AfterFunc(g.ctx, transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: w.requestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type webhookDeliveryResult struct {
	ok            bool
	reason        string
	status        int
	retryAfter    time.Duration
	hasRetryAfter bool
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

var retryAfterDateFormats = [...]string{
	http.TimeFormat,
	"Monday, 02-Jan-06 15:04:05 GMT",
	time.ANSIC,
}

func parseHTTPDate(s string) (time.Time, bool) {
	for _, layout := range retryAfterDateFormats {
		if when, err := time.Parse(layout, s); err == nil {
			return when, true
		}
	}
	return time.Time{}, false
}

// parseRetryAfter parses an RFC 9110 Retry-After value (delay-seconds or HTTP-date).
// Overflowing ASCII digit strings cap to maxDelay; past HTTP-dates clamp to 0 so
// callers floor the wait at exponential backoff.
func parseRetryAfter(raw string, now time.Time, maxDelay time.Duration) (time.Duration, bool) {
	s := strings.Trim(raw, " \t")
	if s == "" {
		return 0, false
	}
	if isASCIIDigits(s) {
		secs, err := strconv.ParseInt(s, 10, 64)
		if err != nil || secs > math.MaxInt64/int64(time.Second) {
			return maxDelay, true
		}
		return time.Duration(secs) * time.Second, true
	}
	when, ok := parseHTTPDate(s)
	if !ok {
		return 0, false
	}
	delay := when.Sub(now)
	if delay < 0 {
		return 0, true
	}
	return delay, true
}

func (w *runtimeWebhook) deliver(ctx context.Context, g *runtimeWebhookGeneration, d runtimeWebhookDelivery) webhookDeliveryResult {
	u, pinned, err := w.receiver(ctx, g.config.URL)
	if err != nil {
		return webhookDeliveryResult{reason: "receiver_refused"}
	}
	ctx = context.WithValue(ctx, runtimeWebhookAddresses{}, pinned)
	// The URL authority is an internal transport key, never a user-selected
	// network destination. Only the checked IP list above can choose a socket;
	// preserve the receiver's verified TLS name, Host and request target separately.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://runtime-webhook.invalid/", bytes.NewReader(d.body))
	if err != nil {
		return webhookDeliveryResult{reason: "request_failed"}
	}
	req.Host = u.Host
	req.URL.Path, req.URL.RawPath = u.Path, u.RawPath
	req.URL.RawQuery, req.URL.ForceQuery = u.RawQuery, u.ForceQuery
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(g.config.Secret))
	_, _ = mac.Write([]byte(ts + "."))
	_, _ = mac.Write(d.body)
	req.Header.Set("Content-Type", jsonContentType)
	req.Header.Set(g.config.HeaderPrefix+"-Id", d.id)
	req.Header.Set(g.config.HeaderPrefix+"-Timestamp", ts)
	req.Header.Set(g.config.HeaderPrefix+"-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	// Optional complete receiver value (e.g. "Bearer <key>"), process-local like
	// the secret; the snapshot exposes only AuthSet, never the value.
	if g.config.Authorization != "" {
		req.Header.Set("Authorization", g.config.Authorization)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return webhookDeliveryResult{reason: "delivery_failed"}
	}
	// Bound discarded response bytes; reaching EOF permits connection reuse.
	// The client's total timeout also bounds a receiver that stalls its body.
	_, _ = io.CopyN(io.Discard, resp.Body, 64<<10)
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res := webhookDeliveryResult{
			reason: "http_" + strconv.Itoa(resp.StatusCode),
			status: resp.StatusCode,
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			if values := resp.Header.Values("Retry-After"); len(values) == 1 {
				res.retryAfter, res.hasRetryAfter = parseRetryAfter(values[0], w.currentTime(), w.maxRetryAfter)
			}
		}
		return res
	}
	return webhookDeliveryResult{ok: true, status: resp.StatusCode}
}

func (w *runtimeWebhook) attempt(ctx context.Context, g *runtimeWebhookGeneration, d runtimeWebhookDelivery) webhookDeliveryResult {
	select {
	case g.delivery <- struct{}{}:
	case <-ctx.Done():
		return webhookDeliveryResult{reason: "cancelled"}
	case <-g.ctx.Done():
		return webhookDeliveryResult{reason: "disabled"}
	}
	defer func() { <-g.delivery }()
	w.mu.Lock()
	active := w.generation == g && w.state.Enabled
	w.mu.Unlock()
	if !active || g.ctx.Err() != nil {
		return webhookDeliveryResult{reason: "disabled"}
	}
	res := w.deliver(ctx, g, d)
	w.mu.Lock()
	defer w.mu.Unlock()
	if res.ok {
		w.deliveries.Add(1)
		// A received 2xx remains success after cancellation/reconfiguration,
		// but an old generation must not change the new receiver's state.
		if w.generation == g && !d.test {
			now := w.currentTime().UTC()
			w.state.LastSuccess = &now
			w.state.Failures = 0
			w.state.FailingSince = nil
			w.failingSinceMono = time.Time{}
			w.state.Reason = ""
			w.authFailures = 0
		}
		return webhookDeliveryResult{ok: true, status: res.status}
	}
	if w.generation != g || g.ctx.Err() != nil {
		return webhookDeliveryResult{reason: "configuration_changed"}
	}
	if ctx.Err() != nil {
		return webhookDeliveryResult{reason: "cancelled"}
	}
	return res
}

func (w *runtimeWebhook) run(g *runtimeWebhookGeneration) {
	for {
		select {
		case <-g.ctx.Done():
			return
		case d := <-g.queue:
			ctx, cancel := w.deliveryContext(g.ctx, d.at.Add(w.maxAge))
			delivered := false
			reason := "expired"
			destinationFailure := ""
			destinationStatus := 0
			hadNonAuthFailure := false
			for attempt := range 5 {
				if ctx.Err() != nil {
					break
				}
				res := w.attempt(ctx, g, d)
				reason = res.reason
				if res.ok {
					delivered = true
					break
				}
				if reason == "cancelled" || reason == "disabled" || reason == "configuration_changed" {
					break
				}
				destinationFailure = reason
				destinationStatus = res.status
				if res.status != http.StatusUnauthorized && res.status != http.StatusForbidden {
					hadNonAuthFailure = true
				}
				if attempt == 4 || (res.status >= 300 && res.status < 500 && res.status != http.StatusRequestTimeout && res.status != http.StatusTooManyRequests) {
					break
				}
				delay := min(w.backoff<<attempt, 30*time.Second)
				if res.status == http.StatusTooManyRequests && res.hasRetryAfter {
					delay = max(delay, min(res.retryAfter, w.maxRetryAfter))
				}
				if !w.waitFor(ctx, delay) {
					break
				}
			}
			locallyCancelled := ctx.Err() != nil
			cancel()
			if !delivered {
				w.mu.Lock()
				active := w.generation == g && g.ctx.Err() == nil
				if !active {
					reason = "configuration_changed"
				} else if destinationFailure != "" {
					reason = destinationFailure
				} else if locallyCancelled {
					reason = "expired"
				}
				w.dropLocked(reason, 1)
				if active && destinationFailure != "" {
					w.failures.Add(1)
					rawNow := w.currentTime()
					nowUTC := rawNow.UTC()
					w.state.Failures++
					w.state.Reason = reason
					if w.state.FailingSince == nil {
						since := nowUTC
						w.state.FailingSince = &since
						w.failingSinceMono = rawNow
					}
					failedAt := nowUTC
					w.state.LastFailureAt = &failedAt
					if destinationStatus != 0 {
						status := destinationStatus
						w.state.LastFailureStatus = &status
					} else {
						w.state.LastFailureStatus = nil
					}
					if destinationStatus == http.StatusUnauthorized || destinationStatus == http.StatusForbidden {
						if hadNonAuthFailure {
							w.authFailures = 1
						} else {
							w.authFailures++
						}
					} else {
						w.authFailures = 0
					}
					if w.authFailureLimit > 0 && w.authFailures >= w.authFailureLimit {
						w.state.Enabled = false
						w.state.Reason = "auth_rejected"
						g.cancel()
						w.log.Errorf("Runtime webhook automatically disabled after %d consecutive auth failures", w.authFailures)
						w.drainLocked(g, "disabled")
					} else if w.state.Failures >= w.options.FailureLimit && rawNow.Sub(w.failingSinceMono) >= w.failureWindow {
						w.state.Enabled = false
						g.cancel()
						w.log.Errorf("Runtime webhook automatically disabled after %d failed events", w.state.Failures)
						w.drainLocked(g, "disabled")
					}
				}
				w.mu.Unlock()
			}
		}
	}
}

func (b *Bridge) handleRuntimeWebhook(w http.ResponseWriter, r *http.Request) {
	if b.RuntimeWebhook == nil {
		writeError(w, 404, "Runtime webhook is disabled")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, b.RuntimeWebhook.snapshot())
	case http.MethodPut:
		// Room for the longest URL and authorization plus a full allowed_chats.
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var cfg runtimeWebhookConfig
		if err := decoder.Decode(&cfg); err != nil {
			writeError(w, 400, "Invalid webhook configuration")
			return
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			writeError(w, 400, "Expected one JSON object")
			return
		}
		if err := b.RuntimeWebhook.configure(r.Context(), cfg, b.webhookFilters()); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		b.Log.Infof("Runtime webhook configured")
		writeJSON(w, 200, b.RuntimeWebhook.snapshot())
	case http.MethodDelete:
		b.RuntimeWebhook.remove()
		b.Log.Infof("Runtime webhook disabled")
		w.WriteHeader(204)
	default:
		w.Header().Set("Allow", "GET, PUT, DELETE")
		writeError(w, 405, "Method not allowed")
	}
}

func (b *Bridge) handleRuntimeWebhookTest(w http.ResponseWriter, r *http.Request) {
	rw := b.RuntimeWebhook
	if rw == nil {
		writeError(w, 404, "Runtime webhook is disabled")
		return
	}
	rw.mu.Lock()
	g := rw.generation
	enabled := rw.state.Enabled
	rw.mu.Unlock()
	if g == nil || !enabled {
		writeError(w, 409, "Configure an enabled webhook first")
		return
	}
	d, err := webhookDelivery(runtimeWebhookEvent{Event: "webhook.test", Type: "test", Text: "Synthetic webhook test", Timestamp: time.Now().UTC()})
	if err != nil {
		writeError(w, 500, "Could not create test event")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), rw.testTimeout)
	defer cancel()
	stop := context.AfterFunc(g.ctx, cancel)
	defer stop()
	res := rw.attempt(ctx, g, d)
	writeJSON(w, 200, map[string]any{"delivered": res.ok, "reason": safeWebhookReason(res.reason), "event_id": d.id})
}

func (b *Bridge) queueRuntimeMessage(g *runtimeWebhookGeneration, event runtimeWebhookEvent) {
	if g == nil {
		return
	}
	event.Event = "message.received"
	if event.Type == "" {
		event.Type = "text"
	} else if event.Stored && (event.Type == "image" || event.Type == "video" || event.Type == "audio" || event.Type == "document" || event.Type == "sticker") {
		event.MediaReference = mediaBlobURI(event.Chat, event.MessageID)
	}
	event.Timestamp = event.Timestamp.UTC()
	w := b.RuntimeWebhook
	w.mu.Lock()
	defer w.mu.Unlock()
	w.enqueueLocked(g, event)
}
