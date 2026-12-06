package persistence

import (
	"cloudforge/core/internal/model"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenConfiguresSQLitePragmasAndPool(t *testing.T) {
	s := openTestStore(t)
	if got := s.DB.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("expected MaxOpenConnections=1, got %d", got)
	}

	checks := []struct {
		pragma string
		want   string
	}{
		{"PRAGMA journal_mode", "wal"},
		{"PRAGMA synchronous", "1"}, // NORMAL
		{"PRAGMA foreign_keys", "1"},
		{"PRAGMA busy_timeout", "5000"},
		{"PRAGMA temp_store", "2"}, // MEMORY
		{"PRAGMA cache_size", "-16000"},
		{"PRAGMA wal_autocheckpoint", "1000"},
	}
	for _, tc := range checks {
		var got string
		if err := s.DB.QueryRow(tc.pragma).Scan(&got); err != nil {
			t.Fatalf("%s failed: %v", tc.pragma, err)
		}
		if strings.ToLower(got) != tc.want {
			t.Fatalf("%s = %q, want %q", tc.pragma, got, tc.want)
		}
	}
}

func TestRouteCachePopulationCloningAndInvalidation(t *testing.T) {
	s := openTestStore(t)

	// Empty cache populates lazily on first Routes() call.
	routes, err := s.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 0 {
		t.Fatalf("expected 0 routes, got %d", len(routes))
	}

	p := model.Project{
		ID:           "proj-1",
		Name:         "App One",
		Path:         t.TempDir(),
		Runtime:      "node",
		DesiredState: "stopped",
		Port:         3000,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := s.SaveProject(p); err != nil {
		t.Fatal(err)
	}

	// SaveRoute invalidates cache.
	r1 := model.Route{ID: "r-1", ProjectID: p.ID, Hostname: "one.example.test", Port: 3000}
	if err := s.SaveRoute(r1); err != nil {
		t.Fatal(err)
	}

	got, err := s.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Port != 3000 || got[0].Hostname != "one.example.test" {
		t.Fatalf("unexpected routes after SaveRoute: %+v", got)
	}

	// Mutating the returned slice must not corrupt the cached slice.
	got[0].Hostname = "mutated.example.test"
	got2, err := s.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if got2[0].Hostname != "one.example.test" {
		t.Fatalf("cache was mutated via returned slice: %+v", got2)
	}

	// Bypass Store via raw SQL to confirm Routes() is actually serving from memory.
	if _, err := s.DB.Exec("UPDATE project_routes SET local_port=9999 WHERE project_id=?", p.ID); err != nil {
		t.Fatal(err)
	}
	cached, err := s.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if cached[0].Port != 3000 {
		t.Fatalf("expected cached port 3000, got %d", cached[0].Port)
	}

	// SaveProjectPort updates route port and invalidates cache.
	p.Port = 4100
	p.UpdatedAt = time.Now().UTC()
	if err := s.SaveProjectPort(p); err != nil {
		t.Fatal(err)
	}
	afterPort, err := s.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if len(afterPort) != 1 || afterPort[0].Port != 4100 {
		t.Fatalf("expected port 4100 after SaveProjectPort, got %+v", afterPort)
	}

	// Failed SaveProjectPort (Port == 0 while route exists) still invalidates safely.
	pZero := p
	pZero.Port = 0
	if err := s.SaveProjectPort(pZero); err == nil {
		t.Fatal("expected SaveProjectPort with Port=0 to fail when route exists")
	}
	s.routesMu.RLock()
	stillCached := s.routesCached
	s.routesMu.RUnlock()
	if stillCached {
		t.Fatal("expected cache to be invalidated on failed SaveProjectPort")
	}

	// Re-populate cache, then test DeleteRoute invalidation.
	if _, err := s.Routes(); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRoute(p.ID); err != nil {
		t.Fatal(err)
	}
	afterDelRoute, err := s.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if len(afterDelRoute) != 0 {
		t.Fatalf("expected 0 routes after DeleteRoute, got %+v", afterDelRoute)
	}

	// Re-add route, populate cache, then test DeleteProject invalidation.
	if err := s.SaveRoute(r1); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Routes(); err != nil || len(got) != 1 {
		t.Fatalf("expected 1 route before DeleteProject, got %+v, err=%v", got, err)
	}
	if err := s.DeleteProject(p.ID); err != nil {
		t.Fatal(err)
	}
	afterDelProj, err := s.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if len(afterDelProj) != 0 {
		t.Fatalf("expected 0 routes after DeleteProject, got %+v", afterDelProj)
	}
}

func TestRouteCacheConcurrentReadsAndWrites(t *testing.T) {
	s := openTestStore(t)
	p := model.Project{
		ID:           "proj-conc",
		Name:         "Concurrent",
		Path:         t.TempDir(),
		Runtime:      "node",
		DesiredState: "stopped",
		Port:         3000,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := s.SaveProject(p); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if _, err := s.Routes(); err != nil {
					t.Errorf("Routes failed: %v", err)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			r := model.Route{ID: "r-conc", ProjectID: p.ID, Hostname: "conc.example.test", Port: 3000 + j}
			if err := s.SaveRoute(r); err != nil {
				t.Errorf("SaveRoute failed: %v", err)
				return
			}
		}
	}()
	wg.Wait()

	final, err := s.Routes()
	if err != nil {
		t.Fatal(err)
	}
	if len(final) != 1 || final[0].Port != 3019 {
		t.Fatalf("expected final cached route port 3019, got %+v", final)
	}
}
