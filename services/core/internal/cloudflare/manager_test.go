package cloudflare

import (
	"cloudforge/core/internal/logging"
	"cloudforge/core/internal/model"
	"cloudforge/core/internal/persistence"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("CLOUDFORGE_TEST_CLOUDFLARED_HELPER") == "1" {
		fmt.Fprintln(os.Stdout, "helper stdout line: tunnel starting")
		fmt.Fprintln(os.Stderr, "helper stderr line: protocol=", strings.Join(os.Args[1:], " "))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestTunnelProtocolEnvAndCommands(t *testing.T) {
	t.Setenv("CLOUDFORGE_TUNNEL_PROTOCOL", "")
	if got := tunnelProtocol(); got != "http2" {
		t.Fatalf("expected default http2, got %q", got)
	}
	for _, tc := range []struct {
		env  string
		want string
	}{
		{env: "http2", want: "http2"},
		{env: " QUIC ", want: "quic"},
		{env: "Auto", want: "auto"},
		{env: "invalid", want: "http2"},
	} {
		t.Setenv("CLOUDFORGE_TUNNEL_PROTOCOL", tc.env)
		if got := tunnelProtocol(); got != tc.want {
			t.Fatalf("env %q: got %q, want %q", tc.env, got, tc.want)
		}
	}

	dir := t.TempDir()
	store, err := persistence.Open(filepath.Join(dir, "cloudforge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	m := New(store, dir, "http://127.0.0.1:28932", "proto-test")
	t.Cleanup(m.Stop)

	t.Setenv("CLOUDFORGE_TUNNEL_PROTOCOL", "")
	remoteCmd := m.remoteRunCommand("cloudflared", "secret-token")
	if !slices.Contains(remoteCmd.Args, "--protocol") {
		t.Fatalf("remote command missing --protocol: %v", remoteCmd.Args)
	}
	protoIdx := slices.Index(remoteCmd.Args, "--protocol")
	if protoIdx+1 >= len(remoteCmd.Args) || remoteCmd.Args[protoIdx+1] != "http2" {
		t.Fatalf("remote command expected --protocol http2, got %v", remoteCmd.Args)
	}
	if !slices.Contains(remoteCmd.Env, "TUNNEL_TOKEN=secret-token") {
		t.Fatalf("remote command missing TUNNEL_TOKEN env")
	}

	t.Setenv("CLOUDFORGE_TUNNEL_PROTOCOL", "quic")
	cfg := model.CloudConfig{
		Mode:     "local",
		Domain:   "example.com",
		TunnelID: "12345678-1234-4234-8234-123456789abc",
	}
	if err := os.MkdirAll(filepath.Dir(certPath(m.localHome())), 0700); err != nil {
		t.Fatal(err)
	}
	localCmd, err := m.localRun("cloudflared", cfg)
	if err != nil {
		t.Fatalf("localRun failed: %v", err)
	}
	localProtoIdx := slices.Index(localCmd.Args, "--protocol")
	if localProtoIdx < 0 || localProtoIdx+1 >= len(localCmd.Args) || localCmd.Args[localProtoIdx+1] != "quic" {
		t.Fatalf("local command expected --protocol quic, got %v", localCmd.Args)
	}
}

func TestOriginRequestTuningLocalAndRemote(t *testing.T) {
	const account = "0123456789abcdef0123456789abcdef"
	const zone = "abcdef0123456789abcdef0123456789"
	const id = "12345678-1234-4234-8234-123456789abc"

	dir := t.TempDir()
	store, err := persistence.Open(filepath.Join(dir, "cloudforge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	m := New(store, dir, "http://127.0.0.1:28932", "origin-test")
	t.Cleanup(m.Stop)
	if err := os.MkdirAll(filepath.Dir(certPath(m.localHome())), 0700); err != nil {
		t.Fatal(err)
	}

	cfg := model.CloudConfig{
		Mode:      "local",
		AccountID: account,
		ZoneID:    zone,
		Domain:    "example.com",
		AdminHost: "panel.example.com",
		TunnelID:  id,
	}
	if _, err := m.localRun("cloudflared", cfg); err != nil {
		t.Fatalf("localRun failed: %v", err)
	}
	configBytes, err := os.ReadFile(filepath.Join(m.localHome(), "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	configText := string(configBytes)
	for _, want := range []string{
		`service: "http://127.0.0.1:28932"`,
		"originRequest:",
		"http2Origin: true",
		"keepAliveConnections: 100",
		"keepAliveTimeout: 90s",
		"connectTimeout: 10s",
		"noHappyEyeballs: true",
	} {
		if !strings.Contains(configText, want) {
			t.Fatalf("local config.yml missing %q:\n%s", want, configText)
		}
	}

	var captured []ingressRule
	cf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Config struct {
				Ingress []ingressRule `json:"ingress"`
			} `json:"config"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		captured = body.Config.Ingress
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
	}))
	defer cf.Close()
	m.Client = &Client{BaseURL: cf.URL, HTTP: cf.Client(), Vault: memoryVault{"api-token": "test"}}

	remoteCfg := cfg
	remoteCfg.Mode = ""
	if err := m.ingress(context.Background(), remoteCfg, []model.Route{{Hostname: "app.example.com"}}); err != nil {
		t.Fatalf("ingress failed: %v", err)
	}
	if len(captured) != 3 {
		t.Fatalf("expected 3 rules, got %+v", captured)
	}
	wantOriginReq := map[string]any{
		"http2Origin":          true,
		"keepAliveConnections": float64(100),
		"keepAliveTimeout":     float64(90),
		"connectTimeout":       float64(10),
		"noHappyEyeballs":      true,
	}
	for i := 0; i < 2; i++ {
		if captured[i].Service != m.Origin {
			t.Fatalf("rule %d service mismatch: %+v", i, captured[i])
		}
		if !reflect.DeepEqual(captured[i].OriginRequest, wantOriginReq) {
			t.Fatalf("rule %d originRequest mismatch: got %#v, want %#v", i, captured[i].OriginRequest, wantOriginReq)
		}
	}
	if captured[2].Service != "http_status:404" || captured[2].OriginRequest != nil {
		t.Fatalf("catch-all 404 rule altered: %+v", captured[2])
	}
}

func TestCloudflaredLogWiringAndCapture(t *testing.T) {
	dir := t.TempDir()
	store, err := persistence.Open(filepath.Join(dir, "cloudforge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := model.CloudConfig{
		Mode:      "local",
		Domain:    "example.com",
		AdminHost: "panel.example.com",
		TunnelID:  "12345678-1234-4234-8234-123456789abc",
	}
	if err := store.SaveCloudConfig(cfg); err != nil {
		t.Fatal(err)
	}

	m := New(store, dir, "http://127.0.0.1:28932", "log-test")
	t.Cleanup(m.Stop)
	if err := os.MkdirAll(filepath.Dir(certPath(m.localHome())), 0700); err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "ARGO TUNNEL TOKEN", Bytes: []byte(`{"accountID":"0123456789abcdef0123456789abcdef","zoneID":"abcdef0123456789abcdef0123456789","apiToken":"fixture"}`)})
	if err := os.WriteFile(certPath(m.localHome()), cert, 0600); err != nil {
		t.Fatal(err)
	}

	remoteCmd := m.remoteRunCommand("cloudflared", "tok")
	if _, ok := remoteCmd.Stdout.(*logging.Rotating); !ok {
		t.Fatalf("expected remote stdout *logging.Rotating, got %T", remoteCmd.Stdout)
	}
	if remoteCmd.Stdout != remoteCmd.Stderr {
		t.Fatalf("expected remote stdout and stderr to share *logging.Rotating writer")
	}

	localCmd, err := m.localRun("cloudflared", cfg)
	if err != nil {
		t.Fatalf("localRun failed: %v", err)
	}
	if _, ok := localCmd.Stdout.(*logging.Rotating); !ok {
		t.Fatalf("expected local stdout *logging.Rotating, got %T", localCmd.Stdout)
	}
	if localCmd.Stdout != localCmd.Stderr {
		t.Fatalf("expected local stdout and stderr to share *logging.Rotating writer")
	}

	// Copy the test binary as a mock cloudflared executable and run Start() end-to-end.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binName := "cloudflared"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(dir, "bin", binName)
	if err := os.MkdirAll(filepath.Dir(binPath), 0700); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(binPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0700)
	if err != nil {
		src.Close()
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		src.Close()
		dst.Close()
		t.Fatal(err)
	}
	src.Close()
	dst.Close()

	t.Setenv("CLOUDFORGE_TEST_CLOUDFLARED_HELPER", "1")
	t.Setenv("CLOUDFORGE_TUNNEL_PROTOCOL", "")
	m.Start()

	logPath := filepath.Join(dir, "cloudflared.log")
	deadline := time.Now().Add(8 * time.Second)
	var logText string
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(logPath)
		if readErr == nil && strings.Contains(string(data), "helper stdout line") && strings.Contains(string(data), "helper stderr line") {
			logText = string(data)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.Stop()
	if logText == "" {
		raw, _ := os.ReadFile(logPath)
		t.Fatalf("expected cloudflared.log to capture stdout and stderr, got:\n%s", string(raw))
	}
	if !strings.Contains(logText, "--protocol http2") {
		t.Fatalf("expected helper invocation args in cloudflared.log to include --protocol http2, got:\n%s", logText)
	}
}

func TestStatusCachingAndInvalidation(t *testing.T) {
	const account = "0123456789abcdef0123456789abcdef"
	const zone = "abcdef0123456789abcdef0123456789"
	const id = "12345678-1234-4234-8234-123456789abc"
	ctx := context.Background()

	// 1. Remote mode API call caching + invalidation on PID change, Stop(), and TTL expiry.
	dir := t.TempDir()
	store, err := persistence.Open(filepath.Join(dir, "cloudforge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	remoteCfg := model.CloudConfig{
		AccountID: account,
		ZoneID:    zone,
		Domain:    "example.com",
		AdminHost: "panel.example.com",
		TunnelID:  id,
	}
	if err := store.SaveCloudConfig(remoteCfg); err != nil {
		t.Fatal(err)
	}

	var apiCalls atomic.Int32
	cf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/accounts/"+account+"/cfd_tunnel/"+id+"/connections" {
			apiCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": []map[string]any{{"id": "edge-1"}}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer cf.Close()

	m := New(store, dir, "http://127.0.0.1:28932", "cache-remote")
	t.Cleanup(m.Stop)
	m.Client = &Client{BaseURL: cf.URL, HTTP: cf.Client(), Vault: memoryVault{"api-token": "test"}}

	if st := m.Status(ctx); st["connected"] != true || st["status"] != "connected" {
		t.Fatalf("unexpected initial remote status: %+v", st)
	}
	if st := m.Status(ctx); st["connected"] != true || st["status"] != "connected" {
		t.Fatalf("unexpected cached remote status: %+v", st)
	}
	if got := apiCalls.Load(); got != 1 {
		t.Fatalf("expected 1 Cloudflare API call within TTL, got %d", got)
	}

	// PID change invalidates cache.
	m.mu.Lock()
	m.pid = 777
	m.mu.Unlock()
	_ = m.Status(ctx)
	if got := apiCalls.Load(); got != 2 {
		t.Fatalf("expected PID change to invalidate cache, got %d calls", got)
	}

	// Stop invalidates cache.
	m.Stop()
	_ = m.Status(ctx)
	if got := apiCalls.Load(); got != 3 {
		t.Fatalf("expected Stop() to invalidate cache, got %d calls", got)
	}

	// Expired TTL invalidates cache.
	m.mu.Lock()
	m.statusCache.checkedAt = time.Now().Add(-6 * time.Second)
	m.mu.Unlock()
	_ = m.Status(ctx)
	if got := apiCalls.Load(); got != 4 {
		t.Fatalf("expected expired TTL to refresh status, got %d calls", got)
	}

	// 2. Local mode caching + checkLocalTunnel bypass.
	localDir := t.TempDir()
	localStore, err := persistence.Open(filepath.Join(localDir, "cloudforge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = localStore.Close() })
	localCfg := remoteCfg
	localCfg.Mode = "local"
	if err := localStore.SaveCloudConfig(localCfg); err != nil {
		t.Fatal(err)
	}
	lm := New(localStore, localDir, "http://127.0.0.1:28932", "cache-local")
	t.Cleanup(lm.Stop)

	var cliCalls atomic.Int32
	lm.runLocalCLI = func(_ context.Context, args ...string) ([]byte, error) {
		cliCalls.Add(1)
		return []byte(`{"id":"` + id + `","conns":[{"id":"c1"}]}`), nil
	}
	lm.mu.Lock()
	lm.pid = 555
	lm.mu.Unlock()

	if st := lm.Status(ctx); st["connected"] != true || st["status"] != "connected" {
		t.Fatalf("unexpected local status: %+v", st)
	}
	if st := lm.Status(ctx); st["connected"] != true || st["status"] != "connected" {
		t.Fatalf("unexpected cached local status: %+v", st)
	}
	if got := cliCalls.Load(); got != 1 {
		t.Fatalf("expected 1 local CLI info call within TTL, got %d", got)
	}

	// checkLocalTunnel hook bypasses cache for test freshness.
	var hookCalls atomic.Int32
	lm.mu.Lock()
	lm.checkLocalTunnel = func(context.Context, model.CloudConfig) (bool, error) {
		n := hookCalls.Add(1)
		return n%2 == 1, nil
	}
	lm.mu.Unlock()
	if st := lm.Status(ctx); st["connected"] != true {
		t.Fatalf("expected first hook call true, got %+v", st)
	}
	if st := lm.Status(ctx); st["connected"] != false {
		t.Fatalf("expected second hook call false (bypass cache), got %+v", st)
	}
	if got := hookCalls.Load(); got != 2 {
		t.Fatalf("expected 2 hook calls, got %d", got)
	}
}

func TestSetProtocolValidationPersistenceAndRestart(t *testing.T) {
	const id = "12345678-1234-4234-8234-123456789abc"
	t.Setenv("CLOUDFORGE_TUNNEL_PROTOCOL", "")

	dir := t.TempDir()
	store, err := persistence.Open(filepath.Join(dir, "cloudforge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	m := New(store, dir, "http://127.0.0.1:28932", "set-protocol-test")
	t.Cleanup(m.Stop)

	// Default status before tunnel exists.
	st := m.Status(context.Background())
	if st["protocol"] != "http2" || st["protocolOverriddenByEnv"] != false {
		t.Fatalf("unexpected default status protocol fields: %+v", st)
	}

	// Rejects invalid protocol values.
	if _, err := m.SetProtocol("tcp"); err == nil {
		t.Fatal("expected error for invalid protocol")
	}

	// Accepts case-insensitive valid protocols and persists even before tunnel is provisioned.
	cfg, err := m.SetProtocol(" AUTO ")
	if err != nil || cfg.Protocol != "auto" {
		t.Fatalf("SetProtocol(AUTO) failed: %+v %v", cfg, err)
	}
	var persisted model.CloudConfig
	if err := store.Setting("cloudflare", &persisted); err != nil || persisted.Protocol != "auto" {
		t.Fatalf("expected persisted protocol=auto, got %+v err=%v", persisted, err)
	}

	// Configure a local tunnel with fake cert & helper executable to test restart behavior.
	if err := os.MkdirAll(filepath.Dir(certPath(m.localHome())), 0700); err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "ARGO TUNNEL TOKEN", Bytes: []byte(`{"accountID":"0123456789abcdef0123456789abcdef","zoneID":"abcdef0123456789abcdef0123456789","apiToken":"fixture"}`)})
	if err := os.WriteFile(certPath(m.localHome()), cert, 0600); err != nil {
		t.Fatal(err)
	}
	localCfg := model.CloudConfig{
		Mode:      "local",
		AccountID: "0123456789abcdef0123456789abcdef",
		ZoneID:    "abcdef0123456789abcdef0123456789",
		Domain:    "example.com",
		AdminHost: "panel.example.com",
		TunnelID:  id,
		Name:      "cloudforge-set-protocol",
		Protocol:  "auto",
	}
	if err := store.SaveCloudConfig(localCfg); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.cfg = localCfg
	m.mu.Unlock()

	// Verify localRun and remoteRunCommand honor saved cfg.Protocol.
	localCmd, err := m.localRun("cloudflared", m.Config())
	if err != nil {
		t.Fatalf("localRun failed: %v", err)
	}
	if idx := slices.Index(localCmd.Args, "--protocol"); idx < 0 || localCmd.Args[idx+1] != "auto" {
		t.Fatalf("expected localRun --protocol auto, got %v", localCmd.Args)
	}
	remoteCmd := m.remoteRunCommand("cloudflared", "tok")
	if idx := slices.Index(remoteCmd.Args, "--protocol"); idx < 0 || remoteCmd.Args[idx+1] != "auto" {
		t.Fatalf("expected remoteRunCommand --protocol auto, got %v", remoteCmd.Args)
	}

	// Env override takes precedence and sets protocolOverriddenByEnv=true.
	t.Setenv("CLOUDFORGE_TUNNEL_PROTOCOL", "quic")
	st = m.Status(context.Background())
	if st["protocol"] != "quic" || st["protocolOverriddenByEnv"] != true {
		t.Fatalf("expected env override quic, got %+v", st)
	}
	remoteEnvCmd := m.remoteRunCommand("cloudflared", "tok")
	if idx := slices.Index(remoteEnvCmd.Args, "--protocol"); idx < 0 || remoteEnvCmd.Args[idx+1] != "quic" {
		t.Fatalf("expected env override --protocol quic, got %v", remoteEnvCmd.Args)
	}
	t.Setenv("CLOUDFORGE_TUNNEL_PROTOCOL", "")

	// Simulate an active connector to verify SetProtocol restarts only when protocol changes.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binName := "cloudflared"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(dir, "bin", binName)
	if err := os.MkdirAll(filepath.Dir(binPath), 0700); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(binPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0700)
	if err != nil {
		src.Close()
		t.Fatal(err)
	}
	_, copyErr := io.Copy(dst, src)
	src.Close()
	dst.Close()
	if copyErr != nil {
		t.Fatal(copyErr)
	}

	t.Setenv("CLOUDFORGE_TEST_CLOUDFLARED_HELPER", "1")
	m.Start()

	logPath := filepath.Join(dir, "cloudflared.log")
	waitForLog := func(substr string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(logPath); err == nil && strings.Contains(string(data), substr) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		data, _ := os.ReadFile(logPath)
		t.Fatalf("timed out waiting for %q in cloudflared.log:\n%s", substr, string(data))
	}

	waitForLog("--protocol auto")

	// Setting the same protocol should NOT stop/restart the active connector.
	m.mu.Lock()
	cancelBefore := m.done
	m.mu.Unlock()
	if _, err := m.SetProtocol("auto"); err != nil {
		t.Fatalf("SetProtocol(auto) unchanged failed: %v", err)
	}
	m.mu.Lock()
	cancelAfter := m.done
	m.mu.Unlock()
	if cancelBefore != cancelAfter {
		t.Fatal("unchanged SetProtocol restarted the connector unnecessarily")
	}

	// Changing to quic should restart the connector with --protocol quic.
	if _, err := m.SetProtocol("quic"); err != nil {
		t.Fatalf("SetProtocol(quic) failed: %v", err)
	}
	waitForLog("--protocol quic")
	m.Stop()
}

func TestProvisionLocalPreservesProtocol(t *testing.T) {
	const account = "0123456789abcdef0123456789abcdef"
	const zone = "abcdef0123456789abcdef0123456789"
	const id = "12345678-1234-4234-8234-123456789abc"

	dir := t.TempDir()
	store, err := persistence.Open(filepath.Join(dir, "cloudforge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	m := New(store, dir, "http://127.0.0.1:28932", "preserve-proto")
	t.Cleanup(m.Stop)
	if _, err := m.SetProtocol("quic"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(certPath(m.localHome())), 0700); err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "ARGO TUNNEL TOKEN", Bytes: []byte(`{"accountID":"` + account + `","zoneID":"` + zone + `","apiToken":"fixture"}`)})
	if err := os.WriteFile(certPath(m.localHome()), cert, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.localHome(), "selected-zone.json"), []byte(`{"ID":"`+zone+`","Name":"example.com"}`), 0600); err != nil {
		t.Fatal(err)
	}
	m.runLocalCLI = func(_ context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "list --name cloudforge-preserve-proto --output json":
			return []byte("null\n"), nil
		case "create cloudforge-preserve-proto":
			if err := os.MkdirAll(filepath.Dir(m.credentials(id)), 0700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(m.credentials(id), []byte("fixture"), 0600); err != nil {
				return nil, err
			}
			return []byte("Created tunnel " + id), nil
		case "route dns " + id + " painel.example.com":
			return []byte("Added CNAME painel.example.com which will route to this tunnel"), nil
		default:
			return nil, fmt.Errorf("unexpected CLI args: %v", args)
		}
	}

	cfg, err := m.ProvisionLocal(context.Background(), "example.com", "painel")
	if err != nil {
		t.Fatalf("ProvisionLocal failed: %v", err)
	}
	if cfg.Protocol != "quic" {
		t.Fatalf("expected ProvisionLocal to preserve protocol=quic, got %q", cfg.Protocol)
	}
}
