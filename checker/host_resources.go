package checker

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The resource types config.yaml may name.
const (
	resourceTypeDisk   = "disk"
	resourceTypeMemory = "memory"
	// resourceTypeSwap is the share of swap in use. A host with no swap
	// reads 0% and is up.
	resourceTypeSwap = "swap"
	// resourceTypeSustainedCPUBusy is the whole-host CPU busy share over a
	// trailing window (window in config.yaml). It is judged only once the
	// samples cover the whole window, so a short burst cannot trip it.
	resourceTypeSustainedCPUBusy = "sustained_cpu_busy"
)

// resourceTypesThatMaySpawnCCAgent are the resource types for which
// cc_agent: true is allowed. Swap and sustained CPU are absent on purpose: a
// new Claude Code process is the last thing a host short of swap or CPU needs.
var resourceTypesThatMaySpawnCCAgent = map[string]bool{
	resourceTypeDisk:   true,
	resourceTypeMemory: true,
}

var knownConfigResourceTypes = map[string]bool{
	resourceTypeDisk:             true,
	resourceTypeMemory:           true,
	resourceTypeSwap:             true,
	resourceTypeSustainedCPUBusy: true,
}

const (
	defaultSustainedCPUBusyThresholdPercent = 80
	defaultSustainedCPUBusyWindow           = 2 * time.Hour
)

// The files the swap and CPU checks read. Variables so a test can point them
// at fixtures.
var (
	procMeminfoPath = "/proc/meminfo"
	procStatPath    = "/proc/stat"
)

// errNotEnoughHistory means a sustained check has not yet watched for its
// whole window. That is not a fault: the resource shows as unknown.
type errNotEnoughHistory struct {
	detail string
}

func (e *errNotEnoughHistory) Error() string { return e.detail }

func isNotEnoughHistory(err error) (*errNotEnoughHistory, bool) {
	var notEnough *errNotEnoughHistory
	ok := errors.As(err, &notEnough)
	return notEnough, ok
}

// validateResourceConfig checks one entry of resources: in config.yaml and
// fills in the sustained CPU defaults.
func validateResourceConfig(checkInterval time.Duration, res *ResourceConfig) error {
	if res.Name == "" {
		return fmt.Errorf("a resource has no name")
	}
	if !knownConfigResourceTypes[res.Type] {
		return fmt.Errorf("resource %s: unknown type %q", res.Name, res.Type)
	}
	if res.CCAgent && !resourceTypesThatMaySpawnCCAgent[res.Type] {
		return fmt.Errorf("resource %s: type %s may not set cc_agent: a remediation agent is one more process on a host already short of %s",
			res.Name, res.Type, res.Type)
	}
	if res.Type == resourceTypeSustainedCPUBusy {
		if res.Threshold == 0 {
			res.Threshold = defaultSustainedCPUBusyThresholdPercent
		}
		if res.Window == 0 {
			res.Window = defaultSustainedCPUBusyWindow
		}
		if res.Window < 2*checkInterval {
			return fmt.Errorf("resource %s: window %s is shorter than two check intervals (%s)", res.Name, res.Window, 2*checkInterval)
		}
	} else if res.Window != 0 {
		return fmt.Errorf("resource %s: window applies only to type %s", res.Name, resourceTypeSustainedCPUBusy)
	}
	if res.Threshold <= 0 || res.Threshold > 100 {
		return fmt.Errorf("resource %s: threshold %v is not above 0 and at most 100", res.Name, res.Threshold)
	}
	if res.RecoverBelow != 0 && (res.RecoverBelow < 0 || res.RecoverBelow >= res.Threshold) {
		return fmt.Errorf("resource %s: recover_below %v is not above 0 and under the threshold %v", res.Name, res.RecoverBelow, res.Threshold)
	}
	return nil
}

// readMeminfoKilobytes reads the named fields of /proc/meminfo, in kB.
func readMeminfoKilobytes(path string, fields ...string) (map[string]float64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	wanted := map[string]bool{}
	for _, field := range fields {
		wanted[field] = true
	}
	found := map[string]float64{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, rest, ok := strings.Cut(scanner.Text(), ":")
		if !ok || !wanted[key] {
			continue
		}
		value := strings.Fields(rest)
		if len(value) == 0 {
			return nil, fmt.Errorf("%s: %s has no value", path, key)
		}
		number, err := strconv.ParseFloat(value[0], 64)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", path, key, err)
		}
		found[key] = number
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	for _, field := range fields {
		if _, ok := found[field]; !ok {
			return nil, fmt.Errorf("%s has no %s line", path, field)
		}
	}
	return found, nil
}

// checkSwap returns the share of swap in use. No swap at all is 0%.
func checkSwap() (float64, string, error) {
	values, err := readMeminfoKilobytes(procMeminfoPath, "SwapTotal", "SwapFree")
	if err != nil {
		return 0, "", err
	}
	total, free := values["SwapTotal"], values["SwapFree"]
	if total == 0 {
		return 0, "no swap on this host", nil
	}
	used := total - free
	detail := fmt.Sprintf("%.1fGB used / %.1fGB total", used/1048576, total/1048576)
	return used / total * 100, detail, nil
}

// cpuCounters are the cumulative jiffies on the "cpu" line of /proc/stat.
type cpuCounters struct {
	total uint64
	idle  uint64 // idle plus iowait
}

// readCPUCounters reads the whole-host line of /proc/stat. Guest time is
// already counted in user and nice, so only the first eight columns are
// summed.
func readCPUCounters(path string) (cpuCounters, error) {
	file, err := os.Open(path)
	if err != nil {
		return cpuCounters{}, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return cpuCounters{}, fmt.Errorf("read %s: %w", path, err)
		}
		return cpuCounters{}, fmt.Errorf("%s is empty", path)
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) < 9 || fields[0] != "cpu" {
		return cpuCounters{}, fmt.Errorf("%s: unexpected first line %q", path, scanner.Text())
	}
	var columns [8]uint64
	for i := range columns {
		value, err := strconv.ParseUint(fields[i+1], 10, 64)
		if err != nil {
			return cpuCounters{}, fmt.Errorf("%s: column %d: %w", path, i+1, err)
		}
		columns[i] = value
	}
	var counters cpuCounters
	for _, value := range columns {
		counters.total += value
	}
	counters.idle = columns[3] + columns[4]
	return counters, nil
}

type cpuSample struct {
	at       time.Time
	counters cpuCounters
}

// cpuBusyWindow keeps enough CPU samples to measure the busy share over the
// trailing window.
type cpuBusyWindow struct {
	mu      sync.Mutex
	window  time.Duration
	samples []cpuSample
}

// observe adds a sample and returns the busy share between the newest sample
// at least window old and this one. Until the samples reach back a whole
// window it returns errNotEnoughHistory.
func (w *cpuBusyWindow) observe(at time.Time, counters cpuCounters) (float64, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := len(w.samples); n > 0 {
		last := w.samples[n-1]
		if counters.total < last.counters.total || counters.idle < last.counters.idle || !at.After(last.at) {
			// The counters went backwards or the clock did: start over.
			w.samples = nil
		}
	}
	w.samples = append(w.samples, cpuSample{at: at, counters: counters})

	// The start of the window is the newest sample that is at least window
	// old. Drop everything older than it.
	start := -1
	for i, sample := range w.samples {
		if at.Sub(sample.at) >= w.window {
			start = i
		}
	}
	if start < 0 {
		watched := at.Sub(w.samples[0].at).Round(time.Minute)
		return 0, "", &errNotEnoughHistory{detail: fmt.Sprintf("watched %s of %s so far", watched, w.window)}
	}
	w.samples = w.samples[start:]
	first := w.samples[0]
	totalDelta := counters.total - first.counters.total
	if totalDelta == 0 {
		return 0, "", fmt.Errorf("no CPU time passed in %s", at.Sub(first.at))
	}
	busyDelta := totalDelta - (counters.idle - first.counters.idle)
	busy := float64(busyDelta) / float64(totalDelta) * 100
	detail := fmt.Sprintf("%.1f%% busy over the last %s", busy, at.Sub(first.at).Round(time.Minute))
	return busy, detail, nil
}

// measureHostResource is the production measurement behind
// Checker.measureResource.
func (c *Checker) measureHostResource(res ResourceConfig) (float64, string, error) {
	switch res.Type {
	case resourceTypeDisk:
		return checkDisk(res.Path)
	case resourceTypeMemory:
		return checkMemory()
	case resourceTypeSwap:
		return checkSwap()
	case resourceTypeSustainedCPUBusy:
		counters, err := readCPUCounters(procStatPath)
		if err != nil {
			return 0, "", err
		}
		return c.cpuBusyWindowFor(res).observe(c.now(), counters)
	default:
		return 0, "", fmt.Errorf("unknown resource type: %s", res.Type)
	}
}

func (c *Checker) cpuBusyWindowFor(res ResourceConfig) *cpuBusyWindow {
	c.mu.Lock()
	defer c.mu.Unlock()
	window := c.cpuBusyWindows[res.Name]
	if window == nil {
		window = &cpuBusyWindow{window: res.Window}
		c.cpuBusyWindows[res.Name] = window
	}
	return window
}
