package routing

import (
	"bufio"
	"cloudforge/core/internal/cloudflare"
	"cloudforge/core/internal/model"
	"cloudforge/core/internal/persistence"
	"cloudforge/core/internal/supervisor"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOfflineRouteIsPreserved(t *testing.T) {
	dir := t.TempDir()
	s, e := persistence.Open(filepath.Join(dir, "test.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	p := model.Project{ID: "project", Name: "Offline", Path: dir, Runtime: "python", DesiredState: "stopped"}
	if e = s.SaveProject(p); e != nil {
		t.Fatal(e)
	}
	route := model.Route{ID: "route", ProjectID: p.ID, Hostname: "app.example.com", Port: 3000}
	if e = s.SaveRoute(route); e != nil {
		t.Fatal(e)
	}
	sup := supervisor.New(s, dir)
	sup.Add(p)
	defer sup.Shutdown()
	cf := cloudflare.New(s, dir, "http://127.0.0.1:28932", "test")
	router := &Router{Store: s, Cloud: cf, Supervisor: sup, Dashboard: http.NotFoundHandler()}
	req := httptest.NewRequest("GET", "https://app.example.com/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != 503 {
		t.Fatalf("offline application should return 503, got %d", w.Code)
	}
	saved, _ := s.Routes()
	if len(saved) != 1 {
		t.Fatal("offline route was removed")
	}
	req = httptest.NewRequest("GET", "https://unconfigured.example.com/", nil)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != 404 {
		t.Fatal("unknown host was routed")
	}
}

func TestUnpublishedPanelBlockedWhileProjectRoutesKeepWorking(t *testing.T) {
	dir := t.TempDir()
	s, err := persistence.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SaveCloudConfig(model.CloudConfig{
		Mode:             "local",
		AccountID:        "0123456789abcdef0123456789abcdef",
		ZoneID:           "abcdef0123456789abcdef0123456789",
		Domain:           "example.com",
		AdminHost:        "",
		TunnelID:         "12345678-1234-4234-8234-123456789abc",
		Name:             "cloudforge-x",
		PanelDisabled:    true,
		RetiredAdminHost: "painel-x.example.com",
	}); err != nil {
		t.Fatal(err)
	}
	p := model.Project{ID: "proj-x", Name: "WebApp", Path: dir, Runtime: "node", DesiredState: "stopped"}
	if err := s.SaveProject(p); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRoute(model.Route{ID: "r-x", ProjectID: p.ID, Hostname: "app-x.example.com", Port: 3001}); err != nil {
		t.Fatal(err)
	}
	sup := supervisor.New(s, dir)
	sup.Add(p)
	defer sup.Shutdown()
	cf := cloudflare.New(s, dir, "http://127.0.0.1:28932", "node-x")
	dashboardHit := false
	router := &Router{
		Store:      s,
		Cloud:      cf,
		Supervisor: sup,
		Dashboard: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dashboardHit = true
			w.WriteHeader(http.StatusOK)
		}),
		Development: true,
	}

	for _, host := range []string{"painel-x.example.com", "127.0.0.1", "localhost"} {
		req := httptest.NewRequest("GET", "https://"+host+"/api/health", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound || dashboardHit {
			t.Fatalf("unpublished panel allowed host %s: status=%d dashboardHit=%v", host, w.Code, dashboardHit)
		}
	}

	// Project route on the same node must still be matched by the router (503 since project is stopped).
	req := httptest.NewRequest("GET", "https://app-x.example.com/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("project route broken after panel unpublish: got %d", w.Code)
	}
}

func TestRouterProxyReuseAndTunedTransport(t *testing.T) {
	r := &Router{}

	p1 := r.proxyForPort(4321)
	p2 := r.proxyForPort(4321)
	p3 := r.proxyForPort(4322)

	if p1 != p2 {
		t.Fatal("expected proxyForPort to reuse cached ReverseProxy for the same port")
	}
	if p1 == p3 {
		t.Fatal("expected distinct ReverseProxy instances for different ports")
	}
	if p1.FlushInterval != -1 {
		t.Fatalf("expected FlushInterval=-1, got %v", p1.FlushInterval)
	}

	tr, ok := p1.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", p1.Transport)
	}
	if p3.Transport != tr {
		t.Fatal("expected cached proxies to share a single *http.Transport")
	}
	if tr.Proxy != nil {
		t.Fatal("expected Transport.Proxy to be nil")
	}
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 60s", tr.ResponseHeaderTimeout)
	}
	if tr.MaxIdleConns != 256 || tr.MaxIdleConnsPerHost != 64 {
		t.Fatalf("idle conn limits = (%d, %d), want (256, 64)", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
	if tr.WriteBufferSize != 32*1024 || tr.ReadBufferSize != 32*1024 {
		t.Fatalf("buffer sizes = (%d, %d), want (32768, 32768)", tr.WriteBufferSize, tr.ReadBufferSize)
	}
}

func TestRouterProxyStreamsImmediatelyAndHandlesErrorsPerRequest(t *testing.T) {
	firstChunkSeen := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("expected upstream ResponseWriter to implement http.Flusher")
			return
		}
		_, _ = w.Write([]byte("data: first\n\n"))
		flusher.Flush()

		select {
		case <-firstChunkSeen:
		case <-time.After(3 * time.Second):
			t.Error("timed out waiting for client to receive streamed first chunk")
			return
		}
		_, _ = w.Write([]byte("data: second\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	r := &Router{}
	proxySrv := httptest.NewServer(r.proxyForPort(port))
	defer proxySrv.Close()

	resp, err := http.Get(proxySrv.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	line1, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading first streamed line: %v", err)
	}
	if line1 != "data: first\n" {
		t.Fatalf("unexpected first line: %q", line1)
	}
	close(firstChunkSeen)

	// Read blank SSE separator and second chunk.
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	line2, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading second streamed line: %v", err)
	}
	if line2 != "data: second\n" {
		t.Fatalf("unexpected second line: %q", line2)
	}

	// Verify cached ErrorHandler uses the passed-in req (concurrency-safe across requests).
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := deadLn.Addr().(*net.TCPAddr).Port
	deadLn.Close()

	deadProxy := r.proxyForPort(deadPort)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			host := "host-" + strconv.Itoa(idx) + ".example.test"
			path := "/path-" + strconv.Itoa(idx)
			req := httptest.NewRequest(http.MethodGet, "https://"+host+path, nil)
			rec := httptest.NewRecorder()
			deadProxy.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("expected 503 for closed port, got %d", rec.Code)
				return
			}
			body := rec.Body.String()
			if !strings.Contains(body, host) || !strings.Contains(body, path) {
				t.Errorf("error page did not reflect request (%s%s)", host, path)
			}
		}(i)
	}
	wg.Wait()
}
