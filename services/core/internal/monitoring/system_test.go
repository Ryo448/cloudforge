package monitoring

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
)

func resetMonitoringStateForTest(t *testing.T) {
	t.Helper()
	origNow := nowFn
	origHostname := hostnameFn
	origCPUInfo := cpuInfoFn
	origCPUCounts := cpuCountsFn
	origLookPath := lookPathFn
	origLookupHost := lookupHostFn

	staticOnce = sync.Once{}
	staticHostname = ""
	staticCPUModel = ""
	staticCores = 0
	staticThreads = 0

	cacheMu.Lock()
	cachedRuntimes = nil
	runtimesAt = time.Time{}
	cachedInternet = false
	internetAt = time.Time{}
	cacheMu.Unlock()

	t.Cleanup(func() {
		nowFn = origNow
		hostnameFn = origHostname
		cpuInfoFn = origCPUInfo
		cpuCountsFn = origCPUCounts
		lookPathFn = origLookPath
		lookupHostFn = origLookupHost

		staticOnce = sync.Once{}
		cacheMu.Lock()
		cachedRuntimes = nil
		runtimesAt = time.Time{}
		cachedInternet = false
		internetAt = time.Time{}
		cacheMu.Unlock()
	})
}

func TestInspectCachesMetadataRuntimesAndDNS(t *testing.T) {
	resetMonitoringStateForTest(t)

	var hostCalls atomic.Int32
	var cpuInfoCalls atomic.Int32
	var cpuCountCalls atomic.Int32
	var lookPathCalls atomic.Int32
	var dnsCalls atomic.Int32

	var mu sync.Mutex
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	hostnameFn = func() (string, error) {
		hostCalls.Add(1)
		return "cf-host", nil
	}
	cpuInfoFn = func() ([]cpu.InfoStat, error) {
		cpuInfoCalls.Add(1)
		return []cpu.InfoStat{{ModelName: "Test CPU"}}, nil
	}
	cpuCountsFn = func(logical bool) (int, error) {
		cpuCountCalls.Add(1)
		if logical {
			return 16, nil
		}
		return 8, nil
	}
	lookPathFn = func(file string) (string, error) {
		lookPathCalls.Add(1)
		if file == "node" {
			return "/usr/bin/node", nil
		}
		return "", errors.New("not found")
	}
	lookupHostFn = func(ctx context.Context, host string) ([]string, error) {
		dnsCalls.Add(1)
		return []string{"1.1.1.1"}, nil
	}

	dir := t.TempDir()
	first := Inspect(dir)
	if first.Hostname != "cf-host" || first.CPUModel != "Test CPU" || first.Cores != 8 || first.Threads != 16 {
		t.Fatalf("unexpected static metadata: %+v", first)
	}
	if first.Runtimes["node"] != "/usr/bin/node" || !first.Internet {
		t.Fatalf("unexpected runtime/internet: %+v", first)
	}

	// Within both 30s and 60s TTLs: nothing should re-run.
	advance(20 * time.Second)
	second := Inspect(dir)
	if second.Hostname != "cf-host" || !second.Internet || second.Runtimes["node"] != "/usr/bin/node" {
		t.Fatalf("unexpected cached inspect: %+v", second)
	}
	if hostCalls.Load() != 1 || cpuInfoCalls.Load() != 1 || cpuCountCalls.Load() != 2 {
		t.Fatalf("static metadata not cached: host=%d cpuInfo=%d cpuCounts=%d", hostCalls.Load(), cpuInfoCalls.Load(), cpuCountCalls.Load())
	}
	if lookPathCalls.Load() != 5 || dnsCalls.Load() != 1 {
		t.Fatalf("runtime/dns cache miss within TTL: lookPath=%d dns=%d", lookPathCalls.Load(), dnsCalls.Load())
	}

	// Mutating returned map must not affect cached map.
	second.Runtimes["node"] = "mutated"

	// Advance +15s (total +35s): DNS cache (30s) expires, LookPath cache (60s) remains warm.
	advance(15 * time.Second)
	third := Inspect(dir)
	if third.Runtimes["node"] != "/usr/bin/node" {
		t.Fatalf("cached map mutated or lost: %+v", third.Runtimes)
	}
	if dnsCalls.Load() != 2 {
		t.Fatalf("expected DNS refresh after 30s, got %d calls", dnsCalls.Load())
	}
	if lookPathCalls.Load() != 5 {
		t.Fatalf("expected LookPath cache hit before 60s, got %d calls", lookPathCalls.Load())
	}

	// Advance +30s (total +65s): LookPath cache (60s) expires too; static metadata stays 1x.
	advance(30 * time.Second)
	_ = Inspect(dir)
	if lookPathCalls.Load() != 10 {
		t.Fatalf("expected LookPath refresh after 60s, got %d calls", lookPathCalls.Load())
	}
	if hostCalls.Load() != 1 || cpuInfoCalls.Load() != 1 || cpuCountCalls.Load() != 2 {
		t.Fatalf("static metadata re-queried: host=%d cpuInfo=%d cpuCounts=%d", hostCalls.Load(), cpuInfoCalls.Load(), cpuCountCalls.Load())
	}

	// Concurrent Inspect calls under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := Inspect(dir)
			_ = res.Runtimes["node"]
		}()
	}
	wg.Wait()
}
