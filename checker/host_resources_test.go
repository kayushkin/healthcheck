package checker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFixture(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func usePath(t *testing.T, target *string, path string) {
	t.Helper()
	old := *target
	*target = path
	t.Cleanup(func() { *target = old })
}

func TestSwapIsTheShareInUse(t *testing.T) {
	usePath(t, &procMeminfoPath, writeFixture(t, "meminfo",
		"MemTotal:       16000000 kB\nSwapCached:        1000 kB\nSwapTotal:       4000000 kB\nSwapFree:        1000000 kB\n"))
	pct, detail, err := checkSwap()
	if err != nil {
		t.Fatal(err)
	}
	if pct != 75 {
		t.Errorf("3 of 4 GB swap used: want 75%%, got %v (%s)", pct, detail)
	}
}

func TestNoSwapIsUpNotAFault(t *testing.T) {
	usePath(t, &procMeminfoPath, writeFixture(t, "meminfo", "SwapTotal:             0 kB\nSwapFree:              0 kB\n"))
	c := New(&Config{AlertThreshold: 1})
	res := ResourceConfig{Name: "swap", Type: resourceTypeSwap, Threshold: 90}
	c.resourceStates[res.Name] = &ResourceState{Name: res.Name, Type: res.Type, Status: StatusUnknown}
	c.checkResource(res)
	got := resourceState(t, c, res.Name)
	if got.Status != StatusUp || got.UsagePct != 0 {
		t.Errorf("a host with no swap must be up at 0%%, got %s at %v (%s)", got.Status, got.UsagePct, got.LastError)
	}
}

func TestSwapWithoutItsLinesFailsLoudly(t *testing.T) {
	usePath(t, &procMeminfoPath, writeFixture(t, "meminfo", "MemTotal: 1 kB\n"))
	if _, _, err := checkSwap(); err == nil || !strings.Contains(err.Error(), "SwapTotal") {
		t.Errorf("want an error naming SwapTotal, got %v", err)
	}
}

func TestReadCPUCountersSumsTheFirstEightColumns(t *testing.T) {
	// user nice system idle iowait irq softirq steal guest guest_nice
	path := writeFixture(t, "stat", "cpu  10 20 30 400 50 6 7 8 900 900\ncpu0 1 1 1 1 1 1 1 1 1 1\n")
	counters, err := readCPUCounters(path)
	if err != nil {
		t.Fatal(err)
	}
	if counters.total != 531 || counters.idle != 450 {
		t.Errorf("want total 531 idle 450 (guest is already in user), got %+v", counters)
	}
}

// cpuScript writes /proc/stat fixtures one minute apart at a chosen busy
// share, and runs the real sustained CPU check after each.
type cpuScript struct {
	t        *testing.T
	c        *Checker
	res      ResourceConfig
	path     string
	start    time.Time
	minute   int
	counters cpuCounters
}

func newCPUScript(t *testing.T) *cpuScript {
	t.Helper()
	c := New(&Config{AlertThreshold: 3, CheckInterval: time.Minute})
	res := ResourceConfig{Name: "cpu-sustained", Type: resourceTypeSustainedCPUBusy}
	if err := validateResourceConfig(time.Minute, &res); err != nil {
		t.Fatal(err)
	}
	c.resourceStates[res.Name] = &ResourceState{Name: res.Name, Type: res.Type, Threshold: res.Threshold, Status: StatusUnknown}
	script := &cpuScript{t: t, c: c, res: res, path: filepath.Join(t.TempDir(), "stat"), start: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)}
	usePath(t, &procStatPath, script.path)
	return script
}

// run advances the given minutes at busyPercent and checks once per minute.
func (s *cpuScript) run(minutes int, busyPercent uint64) ResourceState {
	s.t.Helper()
	for i := 0; i < minutes; i++ {
		// 6 cores at 100 jiffies a second is 36000 jiffies a minute.
		const perMinute = 36000
		busy := perMinute * busyPercent / 100
		s.counters.total += perMinute
		s.counters.idle += perMinute - busy
		user := s.counters.total - s.counters.idle
		line := fmt.Sprintf("cpu  %d 0 0 %d 0 0 0 0 0 0\n", user, s.counters.idle)
		if err := os.WriteFile(s.path, []byte(line), 0o644); err != nil {
			s.t.Fatal(err)
		}
		s.minute++
		at := s.start.Add(time.Duration(s.minute) * time.Minute)
		s.c.now = func() time.Time { return at }
		s.c.checkResource(s.res)
	}
	return resourceState(s.t, s.c, s.res.Name)
}

func TestSustainedCPUDefaultsAre80PercentOverTwoHours(t *testing.T) {
	res := ResourceConfig{Name: "cpu", Type: resourceTypeSustainedCPUBusy}
	if err := validateResourceConfig(time.Minute, &res); err != nil {
		t.Fatal(err)
	}
	if res.Threshold != 80 || res.Window != 2*time.Hour {
		t.Errorf("want 80%% over 2h, got %v%% over %s", res.Threshold, res.Window)
	}
}

func TestSustainedCPUIsUnknownUntilItHasWatchedTheWholeWindow(t *testing.T) {
	s := newCPUScript(t)
	got := s.run(119, 100)
	if got.Status != StatusUnknown {
		t.Errorf("after 119 minutes of a 2h window: want %s, got %s (%s)", StatusUnknown, got.Status, got.Detail)
	}
	if got.ConsecutiveFails != 0 {
		t.Errorf("too little history is not a failure, got %d failures", got.ConsecutiveFails)
	}
}

func TestSustainedCPUIgnoresAShortBurst(t *testing.T) {
	s := newCPUScript(t)
	s.run(150, 10)
	got := s.run(45, 100) // 45 minutes flat out inside a quiet 2h window
	if got.Status != StatusUp {
		t.Errorf("a 45-minute burst tripped the 2h check: %s at %.1f%%", got.Status, got.UsagePct)
	}
	if got.UsagePct >= 80 {
		t.Errorf("busy share over the window should be well under 80%%, got %.1f%%", got.UsagePct)
	}
}

func TestSustainedCPUGoesDownWhenBusyForTheWholeWindow(t *testing.T) {
	s := newCPUScript(t)
	s.run(60, 10)
	got := s.run(122, 95)
	if !got.ThresholdBreached || got.Status != StatusDegraded && got.Status != StatusDown {
		t.Fatalf("after 2h at 95%%: want breached, got %s breached=%v at %.1f%%", got.Status, got.ThresholdBreached, got.UsagePct)
	}
	got = s.run(2, 95)
	if got.Status != StatusDown {
		t.Errorf("after alert_threshold breaches: want %s, got %s", StatusDown, got.Status)
	}
	if got.UsagePct < 94 || got.UsagePct > 96 {
		t.Errorf("want about 95%% busy over the window, got %.1f%%", got.UsagePct)
	}
	if got.CCAgentAttempts != 0 {
		t.Errorf("sustained CPU spawned %d remediation agents", got.CCAgentAttempts)
	}
}

func TestSwapAndCPUMayNotSpawnCCAgent(t *testing.T) {
	for _, resourceType := range []string{resourceTypeSwap, resourceTypeSustainedCPUBusy} {
		res := ResourceConfig{Name: "x", Type: resourceType, Threshold: 90, CCAgent: true}
		err := validateResourceConfig(time.Minute, &res)
		if err == nil || !strings.Contains(err.Error(), "cc_agent") {
			t.Errorf("%s with cc_agent: want a config error naming cc_agent, got %v", resourceType, err)
		}
	}
	for _, resourceType := range []string{resourceTypeDisk, resourceTypeMemory} {
		res := ResourceConfig{Name: "x", Type: resourceType, Threshold: 90, CCAgent: true}
		if err := validateResourceConfig(time.Minute, &res); err != nil {
			t.Errorf("%s with cc_agent must stay allowed: %v", resourceType, err)
		}
	}
}

func TestUnknownResourceTypeIsAConfigError(t *testing.T) {
	res := ResourceConfig{Name: "x", Type: "cpu", Threshold: 90}
	if err := validateResourceConfig(time.Minute, &res); err == nil {
		t.Error("an unknown resource type must fail at load, not at the first check")
	}
}

func TestCPUWindowStartsOverWhenCountersGoBackwards(t *testing.T) {
	window := &cpuBusyWindow{window: 2 * time.Minute}
	start := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	window.observe(start, cpuCounters{total: 1000, idle: 500})
	window.observe(start.Add(time.Minute), cpuCounters{total: 2000, idle: 1000})
	_, _, err := window.observe(start.Add(2*time.Minute), cpuCounters{total: 100, idle: 50})
	var notEnough *errNotEnoughHistory
	if !errors.As(err, &notEnough) {
		t.Errorf("after the counters reset the window must start over, got %v", err)
	}
}
