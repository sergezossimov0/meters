package gateway

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"
	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
)

// Probes read the host; replaced in tests.
type Probes struct {
	Memory func(ctx context.Context) (total, available uint64, err error)
	CPU    func(ctx context.Context) ([]float64, error) // load of each CPU since the previous call, %
	Disk   func(ctx context.Context) (free uint64, err error)
}

// HostProbes reads the real host with gopsutil; disk space is that of the
// file system holding the buffer file.
func HostProbes(bufferFile string) Probes {
	dir := filepath.Dir(bufferFile)
	return Probes{
		Memory: func(ctx context.Context) (uint64, uint64, error) {
			v, err := mem.VirtualMemoryWithContext(ctx)
			if err != nil {
				return 0, 0, err
			}
			// Available, not Free: on Linux Free leaves out the page cache
			// that is given back on demand, and looks close to zero.
			return v.Total, v.Available, nil
		},
		CPU: func(ctx context.Context) ([]float64, error) { return cpu.PercentWithContext(ctx, 0, true) },
		Disk: func(ctx context.Context) (uint64, error) {
			u, err := disk.UsageWithContext(ctx, dir)
			if err != nil {
				return 0, err
			}
			return u.Free, nil
		},
	}
}

// Collector gathers the host (gopsutil) and runtime metrics every -p in
// goroutines of its own (spec п. 7.2) and keeps the latest values for the
// heartbeat, which thus never waits for a slow probe.
type Collector struct {
	probes Probes
	log    *zap.Logger

	mu      sync.Mutex
	host    domain.HostStats
	runtime domain.RuntimeStats
}

// NewCollector returns a collector; before the first round the CPU list
// holds a zero per CPU, so even an early heartbeat is valid.
func NewCollector(probes Probes, log *zap.Logger) *Collector {
	return &Collector{probes: probes, log: log,
		host: domain.HostStats{CPUPct: make([]float64, max(runtime.NumCPU(), 1))}}
}

// CollectHost reads the host once. A probe that fails keeps its previous
// values and is logged; the others are still updated.
func (c *Collector) CollectHost(ctx context.Context) {
	total, avail, memErr := c.probes.Memory(ctx)
	pct, cpuErr := c.probes.CPU(ctx)
	free, diskErr := c.probes.Disk(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()
	if memErr == nil {
		c.host.MemTotalBytes, c.host.MemFreeBytes = total, min(avail, total)
	}
	if cpuErr == nil && len(pct) > 0 {
		// The server refuses values outside 0…100 and more than 256 CPUs:
		// a measuring artefact must not cost the whole heartbeat.
		pct = slices.Clone(pct[:min(len(pct), domain.MaxCPUs)])
		for i, p := range pct {
			if !(p >= 0) { // NaN too
				p = 0
			}
			pct[i] = min(p, 100)
		}
		c.host.CPUPct = pct
	}
	if diskErr == nil {
		c.host.DiskFreeBytes = free
	}
	for _, p := range []struct {
		name string
		err  error
	}{{"memory", memErr}, {"cpu", cpuErr}, {"disk", diskErr}} {
		if p.err != nil {
			c.log.Warn("host metric not collected", zap.String("metric", p.name), zap.Error(p.err))
		}
	}
}

// CollectRuntime reads the gateway's own process.
func (c *Collector) CollectRuntime() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	g := runtime.NumGoroutine()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runtime = domain.RuntimeStats{HeapAllocBytes: m.HeapAlloc, Goroutines: uint32(min(g, 1<<31-1))} //nolint:gosec // bounded just above
}

// Latest returns the last collected values; the CPU slice is a copy.
func (c *Collector) Latest() (domain.HostStats, domain.RuntimeStats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.host
	h.CPUPct = slices.Clone(h.CPUPct)
	return h, c.runtime
}

// Run collects once at once, then every interval until ctx is done: host and
// runtime in two goroutines, as two independent sources.
func (c *Collector) Run(ctx context.Context, interval time.Duration) {
	var wg sync.WaitGroup
	wg.Go(func() { every(ctx, interval, func() { c.CollectHost(ctx) }) })
	wg.Go(func() { every(ctx, interval, c.CollectRuntime) })
	wg.Wait()
}

// every calls f now and then every interval until ctx is done.
func every(ctx context.Context, interval time.Duration, f func()) {
	f()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f()
		}
	}
}
