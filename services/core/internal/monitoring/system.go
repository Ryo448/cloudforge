package monitoring

import (
	"context"
	"maps"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
)

const (
	runtimesCacheTTL = 60 * time.Second
	internetCacheTTL = 30 * time.Second
)

var (
	staticOnce     sync.Once
	staticHostname string
	staticCPUModel string
	staticCores    int
	staticThreads  int

	cacheMu        sync.Mutex
	cachedRuntimes map[string]string
	runtimesAt     time.Time
	cachedInternet bool
	internetAt     time.Time

	nowFn        = time.Now
	hostnameFn   = os.Hostname
	cpuInfoFn    = cpu.Info
	cpuCountsFn  = cpu.Counts
	lookPathFn   = exec.LookPath
	lookupHostFn = func(ctx context.Context, host string) ([]string, error) {
		return net.DefaultResolver.LookupHost(ctx, host)
	}
)

type System struct {
	Hostname string                 `json:"hostname"`
	OS       string                 `json:"os"`
	Arch     string                 `json:"arch"`
	CPUModel string                 `json:"cpuModel"`
	Cores    int                    `json:"cores"`
	Threads  int                    `json:"threads"`
	CPU      *float64               `json:"cpu"`
	Memory   *mem.VirtualMemoryStat `json:"memory"`
	Disk     *disk.UsageStat        `json:"disk"`
	Uptime   uint64                 `json:"uptime"`
	Runtimes map[string]string      `json:"runtimes"`
	Internet bool                   `json:"internet"`
	Errors   []string               `json:"errors"`
}

func loadStaticMetadata() {
	staticOnce.Do(func() {
		staticHostname, _ = hostnameFn()
		if info, e := cpuInfoFn(); e == nil && len(info) > 0 {
			staticCPUModel = info[0].ModelName
		}
		staticCores, _ = cpuCountsFn(false)
		staticThreads, _ = cpuCountsFn(true)
	})
}

func cachedLookPathRuntimes() map[string]string {
	now := nowFn()
	cacheMu.Lock()
	if !runtimesAt.IsZero() && now.Sub(runtimesAt) < runtimesCacheTTL {
		out := maps.Clone(cachedRuntimes)
		cacheMu.Unlock()
		return out
	}
	cacheMu.Unlock()

	runtimes := map[string]string{}
	for _, tool := range []string{"python", "python3", "node", "npm", "cloudflared"} {
		if executable, e := lookPathFn(tool); e == nil {
			runtimes[tool] = executable
		}
	}

	cacheMu.Lock()
	cachedRuntimes = runtimes
	runtimesAt = nowFn()
	out := maps.Clone(cachedRuntimes)
	cacheMu.Unlock()
	return out
}

func cachedInternetStatus() bool {
	now := nowFn()
	cacheMu.Lock()
	if !internetAt.IsZero() && now.Sub(internetAt) < internetCacheTTL {
		ok := cachedInternet
		cacheMu.Unlock()
		return ok
	}
	cacheMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, e := lookupHostFn(ctx, "api.cloudflare.com")
	ok := e == nil

	cacheMu.Lock()
	cachedInternet = ok
	internetAt = nowFn()
	cacheMu.Unlock()
	return ok
}

func Inspect(path string) System {
	loadStaticMetadata()
	s := System{
		Hostname: staticHostname,
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		CPUModel: staticCPUModel,
		Cores:    staticCores,
		Threads:  staticThreads,
		Runtimes: cachedLookPathRuntimes(),
		Internet: cachedInternetStatus(),
		Errors:   []string{},
	}
	if p, e := cpu.Percent(0, false); e == nil && len(p) > 0 {
		s.CPU = &p[0]
	}
	var e error
	s.Memory, e = mem.VirtualMemory()
	if e != nil {
		s.Errors = append(s.Errors, e.Error())
	}
	s.Disk, e = disk.Usage(path)
	if e != nil {
		s.Errors = append(s.Errors, e.Error())
	}
	s.Uptime, _ = host.Uptime()
	return s
}
