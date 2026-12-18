package checker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type Status string

const (
	StatusUp       Status = "up"
	StatusDown     Status = "down"
	StatusDegraded Status = "degraded"
	StatusUnknown  Status = "unknown"
	// StatusMisconfigured means the check itself is wrong — it is watching
	// something that does not exist — so it reports nothing about the service.
	// Distinct from StatusDown ("the service is not running"), because the two
	// demand opposite responses: down wants the service restarted,
	// misconfigured wants the *config* fixed and must never drive a restart.
	StatusMisconfigured Status = "misconfigured"
)

// maxConsecutiveAutoRestarts bounds auto_restart. A unit that has been restarted
// this many times without once reporting healthy in between is not going to be
// fixed by restarting it again: something outside the unit is wrong — the check
// names the wrong unit, or another process holds the port it needs. Restarting
// forever hides that. It spends a systemctl call every check interval, and it
// buries the one line that says what is actually broken under thousands of
// identical retries.
//
// This is the same failure the StatusMisconfigured path already guards, one step
// further along: there the unit does not exist, here it exists and can never
// start. healthcheck drove 811,295 restarts of a kayushkin.service whose port was
// permanently held by its own mirror unit; the mirror later inherited the loop and
// reached 167,074. Both were unbounded for the same reason — nothing counted.
const maxConsecutiveAutoRestarts = 5

// minHealthyChecksToRearmAutoRestart is how many consecutive healthy checks a
// service must pass before its auto_restart budget refills.
//
// One is not enough, and the kayushkin loop is why. A unit with the default
// Type=simple counts as "active" from the instant systemd forks it, so a unit
// that starts, fails to bind a port and exits still spends a fraction of every
// restart cycle reporting active. A single probe landing in that window looks
// exactly like recovery. Refilling on it handed a permanently-broken unit a fresh
// budget roughly once an hour — measured: one such probe at 20:53 bought five more
// futile restarts between 20:56 and 21:00.
//
// Requiring the service to still be healthy at the next check costs one interval
// of delay after a genuine recovery, and cuts the odds of a flapping unit
// refilling its budget to the square of a single window.
const minHealthyChecksToRearmAutoRestart = 2

// UnitNotFoundError reports that a systemd check names a unit that does not
// exist under the manager it probed — i.e. `system_unit` disagrees with where
// the unit actually lives, or the unit is gone. This is a config bug, not a
// service outage, and callers must treat it as one.
type UnitNotFoundError struct {
	Unit       string
	SystemUnit bool
}

func (e *UnitNotFoundError) Error() string {
	manager := "the user manager (systemctl --user)"
	fix := "set system_unit: true if it is a system unit"
	if e.SystemUnit {
		manager = "the system manager (systemctl)"
		fix = "remove system_unit: true if it is a user unit"
	}
	return fmt.Sprintf("unit %s does not exist under %s — this check is watching nothing; %s",
		e.Unit, manager, fix)
}

type ServiceState struct {
	Name             string    `json:"name"`
	Type             string    `json:"type"`
	Status           Status    `json:"status"`
	ResponseMs       int64     `json:"response_ms"`
	LastCheck        time.Time `json:"last_check"`
	ConsecutiveFails int       `json:"consecutive_failures"`
	UptimePct24h     float64   `json:"uptime_pct_24h"`
	Version          string    `json:"version,omitempty"`
	VersionDrift     int       `json:"version_drift,omitempty"`
	LastError        string    `json:"last_error,omitempty"`
	EnabledState     string    `json:"enabled_state,omitempty"` // systemctl is-enabled output (only set for type=systemd)
	// Unit, SystemUnit and URL repeat the config that identifies the thing
	// checked: the systemd unit (and whether it is a system rather than a user
	// unit) for type=systemd, the probed URL for type=http. They are here so a
	// consumer can find the service's process without reading config.yaml —
	// llm-bridge-server's service inventory maps the unit to its cgroup, and
	// the URL's port to the listening pid, to list the databases it holds open.
	Unit       string `json:"unit,omitempty"`
	SystemUnit bool   `json:"system_unit,omitempty"`
	URL        string `json:"url,omitempty"`
	// RestartAttempts counts auto_restart attempts since the service last
	// recovered. RestartSuppressed means that count hit
	// maxConsecutiveAutoRestarts and healthcheck has stopped trying, so a
	// permanently-red service is visibly distinct from one still being retried.
	// ConsecutiveOKs counts healthy checks in a row; the budget refills only once
	// it reaches minHealthyChecksToRearmAutoRestart, so a unit that merely blips
	// "active" mid-restart-loop cannot refill it.
	RestartAttempts   int  `json:"restart_attempts,omitempty"`
	RestartSuppressed bool `json:"restart_suppressed,omitempty"`
	ConsecutiveOKs    int  `json:"consecutive_oks,omitempty"`
}

// authorizeAutoRestart spends one attempt from the service's auto_restart budget
// and reports what the caller should do. allowed means fire a restart;
// suppressedNow means the budget just ran out and the caller should log that once
// — on every later call both are false, which is what keeps a permanently-broken
// unit from writing a line per check interval forever.
//
// The counter lives on the state, not in the restart goroutine, so that a restart
// which returns success but leaves the unit dead still costs an attempt: the
// budget asks "has this service come back?", not "did systemctl exit 0?".
func (s *ServiceState) authorizeAutoRestart(max int) (allowed, suppressedNow bool) {
	switch {
	case s.RestartSuppressed:
		return false, false
	case s.RestartAttempts >= max:
		s.RestartSuppressed = true
		return false, true
	default:
		s.RestartAttempts++
		return true, false
	}
}

type uptimeRecord struct {
	timestamp time.Time
	up        bool
}

type Checker struct {
	config             *Config
	mu                 sync.RWMutex
	states             map[string]*ServiceState
	resourceStates     map[string]*ResourceState
	history            map[string][]uptimeRecord
	onChange           func(name string, oldStatus, newStatus Status)
	onRestart          func(name string, success bool, err error)
	onPersistentAlert  func(name string, state ResourceState)
	onCCAgentExhausted func(name string, state ResourceState)

	// enableUnit performs the `systemctl enable`. It exists so a test can assert
	// which checks reach it without a real unit being enabled as a side effect;
	// nil means the real one.
	enableUnit func(svc ServiceConfig) (string, error)

	// isEnabled reads the unit's enablement state. Substitutable for the same
	// reason: the only input that reaches the auto-enable decision is a unit
	// systemd reports "disabled", and a test cannot produce one without either
	// disabling a real unit or being unable to fail. nil means the real probe.
	isEnabled func(svc ServiceConfig) string

	// measureResource and now are seams: production reads df/free and the
	// wall clock; a test drives a resource across the threshold and through
	// time without a real disk or a 30-minute sleep. Same pattern as
	// enableUnit / isEnabled above.
	measureResource func(res ResourceConfig) (usagePct float64, detail string, err error)
	now             func() time.Time

	machineHealth *machineHealthState
	harnessLogins map[string]*harnessLoginMonitor

	// cpuBusyWindows holds the samples of each sustained_cpu_busy resource,
	// by resource name. Guarded by mu.
	cpuBusyWindows map[string]*cpuBusyWindow

	// lastFullPassFinishedAt is when Run last finished checking every
	// service, resource and machine. Guarded by mu.
	lastFullPassFinishedAt time.Time
}

func New(cfg *Config) *Checker {
	c := &Checker{
		config:         cfg,
		states:         make(map[string]*ServiceState),
		resourceStates: make(map[string]*ResourceState),
		history:        make(map[string][]uptimeRecord),
		now:            time.Now,
		machineHealth:  newMachineHealthState(cfg.MachineHealth),
		harnessLogins:  make(map[string]*harnessLoginMonitor),
		cpuBusyWindows: make(map[string]*cpuBusyWindow),
	}
	c.measureResource = c.measureHostResource
	for _, svc := range cfg.Services {
		c.states[svc.Name] = &ServiceState{
			Name:       svc.Name,
			Type:       svc.Type,
			Status:     StatusUnknown,
			Unit:       svc.Unit,
			SystemUnit: svc.SystemUnit,
			URL:        svc.URL,
		}
		if svc.LLMBridgeRoute == harnessLoginProblemsRoute {
			c.harnessLogins[svc.Name] = newHarnessLoginMonitor(svc.openLoginProblems)
			if len(svc.openLoginProblems) > 0 {
				// A saved outage already crossed the alert threshold.
				state := c.states[svc.Name]
				state.Status = StatusDown
				state.ConsecutiveFails = cfg.AlertThreshold
				state.LastError = "waiting for confirmation of previous login problems"
			}
		}
	}
	for _, res := range cfg.Resources {
		c.resourceStates[res.Name] = &ResourceState{
			Name:      res.Name,
			Type:      res.Type,
			Threshold: res.Threshold,
			Status:    StatusUnknown,
		}
	}
	return c
}

func (c *Checker) OnChange(fn func(name string, oldStatus, newStatus Status)) {
	c.onChange = fn
}

func (c *Checker) OnRestart(fn func(name string, success bool, err error)) {
	c.onRestart = fn
}

func (c *Checker) OnPersistentAlert(fn func(name string, state ResourceState)) {
	c.onPersistentAlert = fn
}

func (c *Checker) OnCCAgentExhausted(fn func(name string, state ResourceState)) {
	c.onCCAgentExhausted = fn
}

func (c *Checker) GetStates() []ServiceState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := make([]ServiceState, 0, len(c.states))
	for _, s := range c.states {
		result = append(result, *s)
	}
	return result
}

func (c *Checker) Run(ctx context.Context) {
	c.runFullPass()

	ticker := time.NewTicker(c.config.CheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.runFullPass()
		}
	}
}

// runFullPass checks every service, resource and machine once, and records
// when it finished. The deep health route reads that time: a pass that
// stops finishing means the host is too starved to run its own checks.
func (c *Checker) runFullPass() {
	c.checkAll()
	c.checkAllResources()
	c.checkMachineHealth()
	finishedAt := c.now()
	c.mu.Lock()
	c.lastFullPassFinishedAt = finishedAt
	c.mu.Unlock()
}

func (c *Checker) checkAll() {
	var wg sync.WaitGroup
	for _, svc := range c.config.Services {
		wg.Add(1)
		go func(svc ServiceConfig) {
			defer wg.Done()
			c.checkService(svc)
		}(svc)
	}
	wg.Wait()
}

func (c *Checker) checkService(svc ServiceConfig) {
	start := time.Now()
	var checkErr error
	var enabledState string

	switch svc.Type {
	case "http":
		checkErr = c.checkHTTP(svc)
	case "systemd":
		checkErr = c.checkSystemd(svc)
		probe := c.isEnabled
		if probe == nil {
			probe = systemdIsEnabled
		}
		enabledState = probe(svc)
	case "command":
		checkErr = c.checkCommand(svc)
	default:
		checkErr = fmt.Errorf("unknown check type: %s", svc.Type)
	}

	elapsed := time.Since(start)

	c.mu.Lock()
	state := c.states[svc.Name]
	oldStatus := state.Status

	state.LastCheck = time.Now()
	state.ResponseMs = elapsed.Milliseconds()
	state.EnabledState = enabledState

	// A check that names a unit which does not exist is broken config, and it is
	// broken deterministically — there is nothing to ramp up to, so it does not
	// wait for AlertThreshold the way a flaky service does. Report it on the
	// first observation.
	var unitNotFound *UnitNotFoundError
	misconfigured := errors.As(checkErr, &unitNotFound)

	if checkErr != nil {
		state.ConsecutiveFails++
		state.ConsecutiveOKs = 0
		state.LastError = checkErr.Error()
		switch {
		case misconfigured:
			state.Status = StatusMisconfigured
		case state.ConsecutiveFails >= c.config.AlertThreshold:
			state.Status = StatusDown
		default:
			state.Status = StatusDegraded
		}
	} else {
		state.ConsecutiveFails = 0
		state.Status = StatusUp
		state.LastError = ""
		state.ConsecutiveOKs++
		// Refill the auto_restart budget only once the service has held up across
		// consecutive checks. The budget bounds one continuous outage rather than
		// the service's lifetime — but a unit stuck in a restart loop reports
		// "active" for the instant between fork and failure, and treating one such
		// probe as recovery let a permanently-broken unit refill its budget about
		// once an hour.
		if state.ConsecutiveOKs >= minHealthyChecksToRearmAutoRestart {
			state.RestartAttempts = 0
			state.RestartSuppressed = false
		}
	}
	consecutiveFails := state.ConsecutiveFails

	// Decide about auto_restart here, while the lock is still held, so two
	// concurrent checks of the same service cannot both spend the same attempt
	// and slip past the bound.
	restartAllowed, restartSuppressedNow := false, false
	if svc.AutoRestart && svc.Type == "systemd" && !misconfigured &&
		checkErr != nil && consecutiveFails >= c.config.AlertThreshold {
		restartAllowed, restartSuppressedNow = state.authorizeAutoRestart(maxConsecutiveAutoRestarts)
	}

	// Record uptime history
	c.history[svc.Name] = append(c.history[svc.Name], uptimeRecord{
		timestamp: time.Now(),
		up:        checkErr == nil,
	})
	state.UptimePct24h = c.calcUptime24h(svc.Name)

	newStatus := state.Status
	c.mu.Unlock()

	if oldStatus != newStatus && oldStatus != StatusUnknown && c.onChange != nil {
		c.onChange(svc.Name, oldStatus, newStatus)
	}

	// Auto-recover on threshold breach. systemd services use systemctl
	// restart; anything else (e.g. command checks) runs RecoveryCommand if
	// configured.
	//
	// A misconfigured check is never recovered from. Restarting a unit that does
	// not exist cannot succeed, so auto_restart would retry it every interval
	// forever — and when the phantom unit DOES exist but can never start (a
	// shadow user unit whose port is already held by the real system unit), that
	// loop is unbounded and real: it once drove 811,295 restarts. The check is
	// wrong, so the only valid recovery is a human fixing the config.
	if misconfigured {
		log.Printf("MISCONFIGURED CHECK %s: %v (auto-restart suppressed; fix config.yaml)",
			svc.Name, checkErr)
	} else if checkErr != nil && consecutiveFails >= c.config.AlertThreshold {
		if svc.AutoRestart && svc.Type == "systemd" {
			if restartSuppressedNow {
				log.Printf("RESTART SUPPRESSED %s (unit=%s system=%v): %d consecutive "+
					"auto-restarts did not bring it up, so healthcheck has stopped "+
					"restarting it and will resume only once it reports healthy. "+
					"Something outside the unit is wrong — check that the unit name and "+
					"system_unit are right and that nothing else holds its port. "+
					"Last error: %v",
					svc.Name, svc.Unit, svc.SystemUnit, maxConsecutiveAutoRestarts, checkErr)
			}
			if restartAllowed {
				go c.restartService(svc)
			}
		} else if len(svc.RecoveryCommand) > 0 {
			go c.runRecovery(svc)
		}
	}

	if shouldEnsureEnabled(svc, enabledState, misconfigured) {
		go c.ensureEnabled(svc)
	}
}

// shouldEnsureEnabled decides whether to write systemd state for this check.
//
// Registry is the source of truth: a service listed here is one we want running
// at boot, so if systemd reports it disabled we enable it and it auto-starts on
// the next reboot. (This does not start the service — that is AutoRestart, on a
// separate signal.)
//
// A misconfigured check is excluded for the same reason it cannot drive a
// restart: the check is wrong, so nothing it says about its unit is worth acting
// on. That exclusion is not theoretical, and the case that reaches it is not the
// one it sounds like. Measured on this host:
//
//	unit does not exist       show -> "not-found"  is-enabled -> "not-found"
//	unit: "noteboard.service" show -> "not-found"  is-enabled -> "enabled"
//	unit: "noteboard"         show -> "loaded"     is-enabled -> "enabled"
//
// checkSystemd probes svc.Unit+".service" and systemdIsEnabled probes svc.Unit
// bare, so the two disagree whenever the configured name already carries the
// suffix: "noteboard.service" makes checkSystemd ask about
// "noteboard.service.service" and get not-found, while is-enabled resolves the
// real unit. A plain phantom is therefore never enabled — is-enabled answers
// "not-found", not "disabled" — but a check written with the suffix against a
// disabled unit IS misconfigured and WOULD be enabled, and that unit is real.
// So the write this guard prevents lands on a live unit, off a check that is
// watching nothing and is reporting "misconfigured" while it happens.
func shouldEnsureEnabled(svc ServiceConfig, enabledState string, misconfigured bool) bool {
	return svc.Type == "systemd" && !misconfigured && enabledState == "disabled"
}

func (c *Checker) checkHTTP(svc ServiceConfig) error {
	timeout := svc.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	if svc.LLMBridgeRoute == harnessLoginProblemsRoute {
		return c.checkHarnessLogins(client, svc)
	}
	if svc.LLMBridgeRoute != "" {
		return c.checkLLMBridgeRoute(client, svc)
	}
	resp, err := client.Get(svc.URL)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 500 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// checkLLMBridgeRoute calls a route on the bridge with its service token. It
// passes only on a 2xx: a 401 or 403 there is a check that cannot see what it
// watches, which must not read as healthy.
func (c *Checker) checkLLMBridgeRoute(client *http.Client, svc ServiceConfig) error {
	resp, err := c.requestBridgeRoute(context.Background(), client, svc.URL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil {
		return fmt.Errorf("HTTP %d, and its body could not be read: %v", resp.StatusCode, err)
	}
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

// checkSystemd asks for LoadState alongside ActiveState rather than using
// `systemctl is-active`. is-active prints "inactive" both for a unit that is
// stopped and for one that does not exist at all, so it cannot tell a service
// outage from a check pointed at the wrong systemd manager. LoadState can:
// "not-found" means the unit is not there. Conflating them is what let a check
// stay red for a service that was up, while its auto_restart hammered a unit
// that could never start.
func (c *Checker) checkSystemd(svc ServiceConfig) error {
	args := systemctlArgs(svc, "show", svc.Unit+".service")
	args = append(args, "--property=LoadState", "--property=ActiveState", "--value")
	cmd := exec.Command("systemctl", args...)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("unit %s: systemctl show failed: %v: %s",
			svc.Unit, err, strings.TrimSpace(string(out)))
	}

	lines := strings.Fields(strings.TrimSpace(string(out)))
	if len(lines) != 2 {
		return fmt.Errorf("unit %s: unparseable systemctl show output: %q", svc.Unit, string(out))
	}
	loadState, activeState := lines[0], lines[1]

	if loadState == "not-found" {
		return &UnitNotFoundError{Unit: svc.Unit, SystemUnit: svc.SystemUnit}
	}
	if activeState != "active" {
		return fmt.Errorf("unit %s is %s", svc.Unit, activeState)
	}
	return nil
}

// systemdIsEnabled returns the raw `systemctl is-enabled` output (e.g.
// "enabled", "disabled", "static", "masked"). A unit that does not exist is
// "not-found" — systemd prints that on stdout and exits 4, so it arrives here
// like any other state rather than as the empty string. Empty string means the
// probe itself could not answer: no output at all, e.g. an unreachable manager.
func systemdIsEnabled(svc ServiceConfig) string {
	args := systemctlArgs(svc, "is-enabled", svc.Unit)
	cmd := exec.Command("systemctl", args...)
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

// ensureEnabled runs `systemctl enable` for a registered systemd service that
// is currently disabled. Logs loudly on failure so a permission/path issue
// surfaces in journalctl instead of silently leaving the service unbootable.
func (c *Checker) ensureEnabled(svc ServiceConfig) {
	enable := c.enableUnit
	if enable == nil {
		enable = runSystemctlEnable
	}
	out, err := enable(svc)
	if err != nil {
		log.Printf("auto-enable failed for %s (unit=%s system=%v): %v: %s",
			svc.Name, svc.Unit, svc.SystemUnit, err, strings.TrimSpace(out))
		return
	}
	log.Printf("auto-enabled %s (unit=%s system=%v)", svc.Name, svc.Unit, svc.SystemUnit)
}

// runSystemctlEnable is the real enable action ensureEnabled uses in production.
func runSystemctlEnable(svc ServiceConfig) (string, error) {
	args := systemctlArgs(svc, "enable", svc.Unit)
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	return string(out), err
}

func systemctlArgs(svc ServiceConfig, verb, unit string) []string {
	if svc.SystemUnit {
		return []string{verb, unit}
	}
	return []string{"--user", verb, unit}
}

func (c *Checker) checkCommand(svc ServiceConfig) error {
	if len(svc.Command) == 0 {
		return fmt.Errorf("no command specified")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, svc.Command[0], svc.Command[1:]...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("command failed: %v: %s", err, string(out))
	}
	if svc.ExpectOutput != "" && !strings.Contains(strings.ToLower(string(out)), strings.ToLower(svc.ExpectOutput)) {
		return fmt.Errorf("expected output containing %q, got: %s", svc.ExpectOutput, string(out))
	}
	return nil
}

func (c *Checker) restartService(svc ServiceConfig) {
	args := systemctlArgs(svc, "restart", svc.Unit)
	cmd := exec.Command("systemctl", args...)
	err := cmd.Run()
	success := err == nil
	if c.onRestart != nil {
		c.onRestart(svc.Name, success, err)
	}
}

func (c *Checker) runRecovery(svc ServiceConfig) {
	timeout := svc.RecoveryTimeout
	if timeout == 0 {
		timeout = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, svc.RecoveryCommand[0], svc.RecoveryCommand[1:]...)
	out, err := cmd.CombinedOutput()
	success := err == nil
	if c.onRestart != nil {
		var reportErr error
		if err != nil {
			reportErr = fmt.Errorf("recovery_command: %v: %s", err, strings.TrimSpace(string(out)))
		}
		c.onRestart(svc.Name, success, reportErr)
	}
}

func (c *Checker) calcUptime24h(name string) float64 {
	records := c.history[name]
	cutoff := time.Now().Add(-24 * time.Hour)
	total := 0
	up := 0
	for _, r := range records {
		if r.timestamp.After(cutoff) {
			total++
			if r.up {
				up++
			}
		}
	}
	if total == 0 {
		return 100.0
	}
	return float64(up) / float64(total) * 100.0
}
