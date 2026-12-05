package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestConfigOperatorRefusesWildcardREST(t *testing.T) {
	for _, bind := range []string{"0.0.0.0", "::"} {
		t.Run(bind, func(t *testing.T) {
			values := map[string]string{
				bridgeBindEnv: bind, operatorBindEnv: "192.0.2.20",
				operatorTokenEnv: "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
			}
			if _, err := parseBridgeConfig(func(key string) string { return values[key] }); err == nil || !strings.Contains(err.Error(), bridgeBindEnv) {
				t.Fatalf("operator with REST %s accepted: %v", bind, err)
			}
		})
	}
}

func TestConfigDefaultDoesNotResolveNetwork(t *testing.T) {
	cfg, err := parseBridgeConfigNetwork(func(string) string { return "" },
		func(context.Context, string) ([]net.IPAddr, error) { t.Fatal("default consulted DNS"); return nil, nil },
		func() ([]net.Addr, error) { t.Fatal("default consulted interfaces"); return nil, nil })
	if err != nil || cfg.Bind != defaultBridgeBind || cfg.SplitREST {
		t.Fatalf("default changed: %+v %v", cfg, err)
	}
}

func TestConfigSplitPinsQualifiedAddressBeforeEffects(t *testing.T) {
	const host = "bridge-agent.example_agent"
	values := map[string]string{
		bridgeBindEnv: host, bridgeAllowedHostsEnv: host + ":8080",
		operatorBindEnv:  "192.0.2.20",
		operatorTokenEnv: "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
		storeDirEnv:      filepath.Join(t.TempDir(), "not-created"),
	}
	lookups := 0
	cfg, err := parseBridgeConfigNetwork(func(key string) string { return values[key] },
		func(_ context.Context, name string) ([]net.IPAddr, error) {
			lookups++
			if name == "mcp-admin.example_agent" {
				return []net.IPAddr{{IP: net.ParseIP("192.0.2.11")}}, nil
			}
			if name != host {
				t.Fatalf("unscoped startup lookup: %s", name)
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.10")}}, nil
		}, func() ([]net.Addr, error) {
			return []net.Addr{&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)}}, nil
		})
	if err != nil || cfg.Bind != "192.0.2.10" || !cfg.SplitREST || lookups != 2 || cfg.AllowedHosts != host+":8080" ||
		cfg.MCPAdminHost != "mcp-admin.example_agent:8091" || cfg.MCPAdminAddress != "192.0.2.11:8091" {
		t.Fatalf("config did not pin the split address: %+v lookup=%d err=%v", cfg, lookups, err)
	}
	if _, err := os.Stat(values[storeDirEnv]); !os.IsNotExist(err) {
		t.Fatalf("config created store: %v", err)
	}
}

func invalidStartupValues() map[string]string {
	return map[string]string{
		forwardSelfEnv: "typo", mediaAutoDownloadEnv: "typo", webhookEnabledEnv: "typo",
		metricsEnv: "typo", webhookForwardStatusEnv: "typo", mediaAutoDownloadStatusEnv: "typo",
		webhookForwardChannelsEnv: "typo", webhookForwardBroadcastsEnv: "typo",
		readOnlyEnv: "typo", allowToolsEnv: "missing_allow", denyToolsEnv: "missing_deny",
		bridgePortEnv: "0", bridgeBindEnv: "http://localhost", mediaRetentionEnv: "-1",
		groupRosterSyncEnv: "-1", sessionKeepaliveEnv: "169", mediaMaxBytesEnv: "50MB",
		"WHATSAPP_MEDIA_ROOTS": "relative/outbox", "WHATSAPP_BRIDGE_TOKEN": "tiny-secret",
		statusRetentionEnv: "-1", purgeStatusOnStartEnv: "typo", mediaQuotaEnv: "-1", mediaEvictTypesEnv: "unknown", mediaEvictTargetEnv: "100",
		profileUnknownEnv: "-1",
	}
}

func TestConfigRejectsEveryInvalidValueBeforeEffects(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	store := filepath.Join(t.TempDir(), "not-created")
	t.Setenv(storeDirEnv, store)
	for name, value := range invalidStartupValues() {
		t.Run(name, func(t *testing.T) {
			_, err := parseBridgeConfig(func(key string) string {
				if key == name {
					return value
				}
				return ""
			})
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("error = %v, want %s", err, name)
			}
		})
	}
	for _, path := range []string{store, filepath.Join(homeDir, defaultOutboxSubpath)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("configuration created %s: %v", path, err)
		}
	}
}

func TestConfigReportsAllInvalidVariablesTogether(t *testing.T) {
	values := invalidStartupValues()
	_, err := parseBridgeConfig(func(name string) string { return values[name] })
	if err == nil {
		t.Fatal("invalid configuration accepted")
	}
	for name := range values {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not name %s: %v", name, err)
		}
	}
	if strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), values["WHATSAPP_BRIDGE_TOKEN"]) {
		t.Fatalf("diagnostic should be one line and omit the token value: %v", err)
	}
}

func TestConfigDefaultsAndParsedValues(t *testing.T) {
	cfg, err := parseBridgeConfig(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 8080 || cfg.Bind != defaultBridgeBind || cfg.MediaMaxBytes != defaultMediaMaxBytes ||
		cfg.RosterSync != groupRosterSyncInterval || cfg.SessionKeepalive != sessionKeepaliveInterval ||
		cfg.MediaRoots != "" || cfg.ReadOnly.enabled {
		t.Fatalf("defaults = %+v", cfg)
	}
	values := map[string]string{
		mediaMaxBytesEnv: "0", mediaRetentionEnv: "2", mediaAutoDownloadStatusEnv: "yes",
		groupRosterSyncEnv: "0", sessionKeepaliveEnv: "0", readOnlyEnv: "on",
		allowToolsEnv: "send_message", denyToolsEnv: "send_file", bridgePortEnv: "9000",
		bridgeBindEnv: "::1", bridgeAllowedHostsEnv: "example.test",
		"WHATSAPP_MEDIA_ROOTS": t.TempDir(), "WEBHOOK_URL": "http://localhost:8769/whatsapp/webhook",
	}
	cfg, err = parseBridgeConfig(func(name string) string { return values[name] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MediaMaxBytes != 0 || cfg.MediaRetention != 48*time.Hour || !cfg.StatusMedia ||
		cfg.RosterSync != 0 || cfg.SessionKeepalive != 0 || !cfg.ReadOnly.enabled ||
		!cfg.Tools.allowsTool("send_message") || cfg.Tools.allowsTool("send_file") ||
		cfg.Bind != "::1" || cfg.AllowedHosts != "example.test" || cfg.Port != 9000 || cfg.MediaRoots != values["WHATSAPP_MEDIA_ROOTS"] {
		t.Fatalf("parsed configuration = %+v", cfg)
	}
}

func TestConfigRejectsDurationOverflow(t *testing.T) {
	for _, name := range []string{mediaRetentionEnv, groupRosterSyncEnv} {
		_, err := parseBridgeConfig(func(key string) string {
			if key == name {
				return "9223372036854775807"
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("overflow accepted for %s: %v", name, err)
		}
	}
}

func TestRESTStartupReturnsListenerFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	_, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	b := testBridge(t, nil, newTestMessageStore(t), testLogger())
	b.RESTBind = "127.0.0.1"
	if err := b.startRESTServer(port, "token-0123456789abcdef"); err == nil {
		t.Fatal("occupied listener was reported as a successful start")
	}
}

// Exercise startup's real stores and defers, stopping before any WhatsApp dial.
func TestStartupListenerFailureReleasesStore(t *testing.T) {
	previousLog := bridgeLog
	t.Cleanup(func() { bridgeLog = previousLog })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	_, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(storeDirEnv, t.TempDir())
	t.Setenv("WHATSAPP_BRIDGE_TOKEN", "token-0123456789abcdef")
	values := map[string]string{bridgePortEnv: portText, "WHATSAPP_MEDIA_ROOTS": t.TempDir(), "WHATSAPP_BRIDGE_TOKEN": "token-0123456789abcdef"}
	cfg, err := parseBridgeConfig(func(name string) string { return values[name] })
	if err != nil {
		t.Fatal(err)
	}
	if exit := runBridge(cfg); exit != 1 {
		t.Fatalf("startup exit=%d, want 1", exit)
	}
	lock, err := acquireInstanceLock(instanceLockPath())
	if err != nil {
		t.Fatalf("startup kept the store lock: %v", err)
	}
	defer lock.Release()
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatalf("reopen store after refused startup: %v", err)
	}
	defer func() { _ = ms.Close() }()
	if err := ms.StoreChat("5511999999999@s.whatsapp.net", "Alice", time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestStartupPhoneRemovalClearFailureReleasesStore(t *testing.T) {
	t.Setenv(storeDirEnv, t.TempDir())
	t.Setenv("WHATSAPP_BRIDGE_TOKEN", "fake-startup-token-0123456789")
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	at := dbTime(time.Now())
	_, err = ms.db.Exec(`INSERT INTO pending_phone_removals(kind,chat_jid,message_id,is_from_me,bound,observed_at,full_sync,origin)
 VALUES ('clear_chat','222@s.whatsapp.net','',0,?,?,0,'phone');
 CREATE TRIGGER refuse_phone_clear BEFORE DELETE ON pending_phone_removals BEGIN SELECT RAISE(FAIL,'fake clear failure'); END`, at, at)
	if closeErr := ms.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	cfg, err := parseBridgeConfig(func(name string) string {
		if name == "WHATSAPP_MEDIA_ROOTS" {
			return storeDir()
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	exit, output := captureStartupOutput(t, func() int { return runBridge(cfg) })
	if exit != 1 || !strings.Contains(output, "Phone removal account cleanup failed; client installation refused") {
		t.Fatalf("startup did not return its clear failure: exit=%d output=%s", exit, output)
	}
	lock, err := acquireInstanceLock(instanceLockPath())
	if err != nil {
		t.Fatalf("startup kept the store lock: %v", err)
	}
	defer lock.Release()
	ms, err = NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Close() }()
	if _, err := ms.db.Exec("DROP TRIGGER refuse_phone_clear"); err != nil {
		t.Fatal("store was not reusable after startup cleanup", err)
	}
}

func captureStartupOutput(t *testing.T, start func() int) (int, string) {
	t.Helper()
	previousOutput, previousLog := os.Stdout, bridgeLog
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { os.Stdout, bridgeLog = previousOutput, previousLog; _ = reader.Close(); _ = writer.Close() }()
	os.Stdout = writer
	exit := start()
	_ = writer.Close()
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return exit, string(output)
}

func TestWebhookStartupLoggedBeforeStoreFailure(t *testing.T) {
	for _, runtimeEnabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(runtimeEnabled), func(t *testing.T) {
			blocked := filepath.Join(t.TempDir(), "blocked-store")
			if err := os.WriteFile(blocked, []byte("not a directory"), storeFileMode); err != nil {
				t.Fatal(err)
			}
			t.Setenv(storeDirEnv, blocked)
			cfg, err := parseBridgeConfig(func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			cfg.Switches.WebhookEnabled = false
			cfg.RuntimeWebhook.Enabled = runtimeEnabled
			exit, output := captureStartupOutput(t, func() int { return runBridge(cfg) })
			line, failure := strings.Index(output, "Legacy webhook:"), strings.Index(output, "Failed to create store directory")
			if exit != 1 || line < 0 || failure < line {
				t.Fatalf("webhook state was not logged before store refusal: exit=%d output=%s", exit, output)
			}
			state := "runtime webhook disabled"
			if runtimeEnabled {
				state = "runtime webhook enabled: no destination yet (set via PUT /operator/v1/webhook)"
			}
			if !strings.Contains(output, state) {
				t.Fatalf("early startup omitted runtime state: %s", output)
			}
		})
	}
}

// This invokes the same function main invokes, including logger installation.
// Creating store/ or taking its instance lock before validation fails this test.
func TestRunRejectsInvalidConfigBeforeEffects(t *testing.T) {
	for name, value := range invalidStartupValues() {
		for _, format := range []string{"text", "json"} {
			t.Run(name+"/"+format, func(t *testing.T) {
				dir := t.TempDir()
				t.Chdir(dir)
				t.Setenv("HOME", filepath.Join(dir, "home"))
				t.Setenv("USERPROFILE", filepath.Join(dir, "home"))
				t.Setenv(storeDirEnv, "store")
				for key := range invalidStartupValues() {
					t.Setenv(key, "")
				}
				t.Setenv(name, value)
				t.Setenv(logFormatEnv, format)
				t.Setenv(logLevelEnv, "ERROR")
				exit, output := captureStartupOutput(t, run)
				if exit != 1 || !strings.Contains(output, name) || strings.Count(output, "\n") != 1 || strings.Contains(output, "tiny-secret") {
					t.Fatalf("exit=%d diagnostic=%q", exit, output)
				}
				if format == "json" {
					var line map[string]string
					if err := json.Unmarshal([]byte(output), &line); err != nil {
						t.Fatal(err)
					}
					if line["level"] != "ERROR" || line["ts"] == "" || !strings.Contains(line["msg"], "Refusing to start") {
						t.Fatalf("invalid structured diagnostic: %v", line)
					}
				} else if !strings.Contains(output, "ERROR") {
					t.Fatalf("unlevelled diagnostic: %q", output)
				}
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatalf("refused startup created %d entries", len(entries))
				}
			})
		}
	}
}

func TestConfigBoundsInvalidValuesAndPutsToolListLast(t *testing.T) {
	for name := range invalidStartupValues() {
		if name == "WHATSAPP_BRIDGE_TOKEN" {
			continue
		}
		_, err := parseBridgeConfig(func(key string) string {
			if key == name {
				if name == bridgeBindEnv {
					return "http://" + strings.Repeat("x", 3000)
				}
				return strings.Repeat("x", 3000)
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), "...(truncated)") || strings.Contains(err.Error(), strings.Repeat("x", 81)) {
			t.Fatalf("%s: unbounded error: %v", name, err)
		}
	}
	values := invalidStartupValues()
	_, err := parseBridgeConfig(func(key string) string { return values[key] })
	if tail := strings.Split(err.Error(), "Valid names:"); len(tail) != 2 || strings.Contains(tail[1], "WHATSAPP_") {
		t.Fatalf("valid-tool appendix is not last: %v", err)
	}
	cfg, err := parseBridgeConfig(func(key string) string {
		if key == mediaAutoDownloadStatusEnv {
			return strings.Repeat(" ", 3000) + "true"
		}
		return ""
	})
	if err != nil || !cfg.StatusMedia {
		t.Fatalf("echo bound changed a valid input: %v", err)
	}
}

func TestStartupBindFailurePrintsFreshTokenOnce(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	_, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(storeDirEnv, t.TempDir())
	t.Setenv("WHATSAPP_BRIDGE_TOKEN", "")
	values := map[string]string{bridgePortEnv: portText, "WHATSAPP_MEDIA_ROOTS": t.TempDir(), logLevelEnv: "ERROR"}
	cfg, err := parseBridgeConfig(func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	firstExit, first := captureStartupOutput(t, func() int { return runBridge(cfg) })
	token, err := os.ReadFile(tokenFilePath())
	if err != nil {
		t.Fatal(err)
	}
	secondExit, second := captureStartupOutput(t, func() int { return runBridge(cfg) })
	if firstExit != 1 || secondExit != 1 || !strings.Contains(first, "WHATSAPP BRIDGE AUTH TOKEN") || !strings.Contains(first, strings.TrimSpace(string(token))) || strings.Contains(second, "WHATSAPP BRIDGE AUTH TOKEN") {
		t.Fatal("fresh-token banner missing or repeated after bind failure")
	}
}
