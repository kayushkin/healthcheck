package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kayushkin/healthcheck/internal/bridgesession"
)

type ResourceState struct {
	Name      string  `json:"name"`
	Type      string  `json:"type"`
	Status    Status  `json:"status"`
	UsagePct  float64 `json:"usage_pct"`
	Threshold float64 `json:"threshold"`
	// ThresholdBreached records that the LAST check actually measured usage
	// at or above the threshold — as opposed to failing to measure at all.
	// The two are not the same thing and must not be conflated: a check that
	// errors leaves UsagePct holding a stale reading from the last successful
	// run, so a resource that is perfectly healthy can sit in StatusDown with
	// a reassuring number next to it.
	//
	// That is exactly what happened on 2026-07-13: memory pressure made the
	// disk check time out, disk-root went StatusDown, and healthcheck spawned
	// six remediation agents for a disk that was 25% full — each one logging
	// the flatly false "spawning bridge session for disk-root alert (25.0% >=
	// 90.0%)", and each one a fresh Claude Code process on a box that was
	// already dying of memory exhaustion. Remediation is gated on this field,
	// never on Status, so we only ever send an agent after a real measurement
	// that really exceeded the threshold.
	ThresholdBreached bool      `json:"threshold_breached,omitempty"`
	Detail            string    `json:"detail"`
	LastCheck         time.Time `json:"last_check"`
	ConsecutiveFails  int       `json:"consecutive_failures"`
	LastError         string    `json:"last_error,omitempty"`
	LastAlertAt       time.Time `json:"last_alert_at,omitempty"`
	LastCCAgentAt     time.Time `json:"last_cc_agent_at,omitempty"`
	CCAgentAttempts   int       `json:"cc_agent_attempts,omitempty"`
	CCAgentGaveUp     bool      `json:"cc_agent_gave_up,omitempty"`
	// UnderThresholdSince is when the resource last went from breached to
	// measured-under-threshold and has stayed there. The cc-agent counters
	// above are cleared only once this has lasted ccAgentResetAfterHealthyFor.
	//
	// They used to clear on ANY single sample under the threshold. Memory
	// hovering at 90-92% on 2026-09-04/05 flapped across the line every few
	// minutes, and each dip wiped both the attempt count and the cooldown, so
	// the "3 attempts, 30 minutes apart" cap never bound: 16 remediation
	// agents were spawned, some 10 minutes apart, onto a box with 0.5 GB free
	// — each one a Claude Code process, each one making the shortage worse.
	// Recovery has to be sustained before it earns the counters back.
	UnderThresholdSince time.Time `json:"under_threshold_since,omitempty"`

	// The fields below are set only on the machine resources
	// (machine_health.go), and say which machine, server, drive or battery a
	// row is about. The ids are the bridges'; the names are for display.
	MachineID        string `json:"machine_id,omitempty"`
	MachineName      string `json:"machine_name,omitempty"`
	PeerConnectionID string `json:"peer_connection_id,omitempty"`
	PeerServerID     string `json:"peer_server_id,omitempty"`
	PeerServerName   string `json:"peer_server_name,omitempty"`
	DriveMountPoint  string `json:"drive_mount_point,omitempty"`
	BatteryName      string `json:"battery_name,omitempty"`
}

const (
	ccAgentCooldown         = 30 * time.Minute
	persistentAlertInterval = 15 * time.Minute
	maxCCAgentAttempts      = 3
	// How long a resource must stay measured-under-threshold before the
	// cc-agent attempt count and cooldown are forgiven. See
	// ResourceState.UnderThresholdSince for the flap this closes.
	ccAgentResetAfterHealthyFor = 30 * time.Minute
)

func (c *Checker) GetResourceStates() []ResourceState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := make([]ResourceState, 0, len(c.resourceStates)+len(c.machineHealth.resourceStates))
	for _, s := range c.resourceStates {
		result = append(result, *s)
	}
	return append(result, c.machineResourceStates()...)
}

func (c *Checker) checkAllResources() {
	var wg sync.WaitGroup
	for _, res := range c.config.Resources {
		wg.Add(1)
		go func(res ResourceConfig) {
			defer wg.Done()
			c.checkResource(res)
		}(res)
	}
	wg.Wait()
}

func (c *Checker) checkResource(res ResourceConfig) {
	usagePct, detail, checkErr := c.measureResource(res)
	var reading resourceReading
	if notEnough, ok := isNotEnoughHistory(checkErr); ok {
		reading = resourceReading{outcome: resourceReadingUnavailable, detail: notEnough.detail}
	} else if checkErr != nil {
		reading = resourceReading{outcome: resourceReadingFailed, err: checkErr}
	} else {
		reading = resourceReading{
			outcome:           resourceReadingMeasured,
			usagePercent:      usagePct,
			detail:            detail,
			thresholdBreached: usagePct >= res.Threshold,
			breachDescription: fmt.Sprintf("usage %.1f%% exceeds threshold %.1f%%", usagePct, res.Threshold),
		}
	}
	c.recordResourceReading(c.resourceStates, res.Name, res, reading)
}

// resourceReadingOutcome is what one look at a resource found.
type resourceReadingOutcome int

const (
	// resourceReadingMeasured: a number was read, and thresholdBreached says
	// whether it crossed the line.
	resourceReadingMeasured resourceReadingOutcome = iota
	// resourceReadingFailed: the check could not measure. Status goes down.
	resourceReadingFailed
	// resourceReadingUnavailable: there is nothing current to judge, and that
	// is not a fault: a laptop that is asleep sends no samples. Status goes
	// unknown and nothing alerts.
	resourceReadingUnavailable
)

// resourceReading is one look at a resource, handed to recordResourceReading.
type resourceReading struct {
	outcome resourceReadingOutcome
	// usagePercent and detail are set for measured readings, and for
	// unavailable ones when there is an older reading to show.
	usagePercent float64
	detail       string
	// thresholdBreached and breachDescription are set for measured readings.
	thresholdBreached bool
	breachDescription string
	// err is set for failed readings.
	err error
	// failureWaitsForAlertThreshold makes a failed reading go degraded first
	// and down only after AlertThreshold failures in a row, as a breach does.
	// disk-root and memory go down on the first failure; the machine stats
	// sources wait, because a bridge deploy fails one fetch every time.
	failureWaitsForAlertThreshold bool
}

// recordResourceReading applies one reading to the state at states[key] and
// fires the alert callbacks. It is the one alert path for every resource:
// consecutive failures, the 15-minute repeat alert, under_threshold_since and
// the cc-agent limits all live here.
func (c *Checker) recordResourceReading(states map[string]*ResourceState, key string, res ResourceConfig, reading resourceReading) {
	now := c.now()

	c.mu.Lock()
	state := states[key]
	oldStatus := state.Status
	state.LastCheck = now

	switch reading.outcome {
	case resourceReadingFailed:
		// We failed to MEASURE. That is a broken check, not a breached
		// threshold — UsagePct still holds the last good reading and says
		// nothing about right now, so we must not let it look like a breach.
		state.ConsecutiveFails++
		state.LastError = reading.err.Error()
		if reading.failureWaitsForAlertThreshold && state.ConsecutiveFails < c.config.AlertThreshold {
			state.Status = StatusDegraded
		} else {
			state.Status = StatusDown
		}
		state.ThresholdBreached = false
		// Nothing was measured, so nothing was measured healthy: a recovery
		// window cannot be built out of readings we do not have.
		state.UnderThresholdSince = time.Time{}
	case resourceReadingUnavailable:
		state.UsagePct = reading.usagePercent
		state.Detail = reading.detail
		state.ConsecutiveFails = 0
		state.ThresholdBreached = false
		state.Status = StatusUnknown
		state.LastError = ""
		state.UnderThresholdSince = time.Time{}
	default:
		state.UsagePct = reading.usagePercent
		state.Detail = reading.detail
		if reading.thresholdBreached {
			state.ConsecutiveFails++
			state.ThresholdBreached = true
			state.UnderThresholdSince = time.Time{}
			state.LastError = reading.breachDescription
			if state.ConsecutiveFails >= c.config.AlertThreshold {
				state.Status = StatusDown
			} else {
				state.Status = StatusDegraded
			}
		} else if res.RecoverBelow > 0 && reading.usagePercent >= res.RecoverBelow {
			// Under the threshold but not under recover_below: the status
			// stays as it was. A disk wobbling around its threshold is then
			// one outage, not one per crossing, and a check just started
			// stays unknown, since it cannot tell whether the resource had
			// already gone down. Not healthy, so the recovery clock waits.
			state.ThresholdBreached = false
			state.UnderThresholdSince = time.Time{}
			if state.Status != StatusUp {
				state.LastError = fmt.Sprintf("usage %.1f%% is under the threshold %.1f%% but not under %.1f%%, where it counts as recovered",
					reading.usagePercent, res.Threshold, res.RecoverBelow)
			}
		} else {
			state.ConsecutiveFails = 0
			state.ThresholdBreached = false
			state.Status = StatusUp
			state.LastError = ""
			if state.UnderThresholdSince.IsZero() {
				state.UnderThresholdSince = now
			}
		}
	}

	newStatus := state.Status

	firePersistent := false
	spawnAgent := false
	fireGaveUp := false
	if newStatus == StatusDown {
		if !state.LastAlertAt.IsZero() && now.Sub(state.LastAlertAt) >= persistentAlertInterval {
			state.LastAlertAt = now
			firePersistent = true
		} else if state.LastAlertAt.IsZero() {
			state.LastAlertAt = now
		}
		// Gated on ThresholdBreached, NOT on Status: a check that merely failed
		// to run has nothing for an agent to remediate, and spawning one costs
		// a whole Claude Code process — the last thing a resource-starved box
		// needs. See ResourceState.ThresholdBreached.
		if res.CCAgent && state.ThresholdBreached && (state.LastCCAgentAt.IsZero() || now.Sub(state.LastCCAgentAt) >= ccAgentCooldown) {
			if state.CCAgentAttempts < maxCCAgentAttempts {
				state.LastCCAgentAt = now
				state.CCAgentAttempts++
				spawnAgent = true
			} else if !state.CCAgentGaveUp {
				state.CCAgentGaveUp = true
				fireGaveUp = true
			}
		}
	} else {
		state.LastAlertAt = time.Time{}
		// The cc-agent counters survive a dip. They are forgiven only after
		// the resource has been measured under its threshold continuously
		// for ccAgentResetAfterHealthyFor — a single good sample between two
		// bad ones is a flap, not a recovery, and treating it as one is how
		// the 3-attempt cap spawned 16 agents on 2026-09-05.
		healthyFor := time.Duration(0)
		if !state.UnderThresholdSince.IsZero() {
			healthyFor = now.Sub(state.UnderThresholdSince)
		}
		if healthyFor >= ccAgentResetAfterHealthyFor {
			state.LastCCAgentAt = time.Time{}
			state.CCAgentAttempts = 0
			state.CCAgentGaveUp = false
		}
	}
	stateCopy := *state
	c.mu.Unlock()

	if oldStatus != newStatus && newStatus != StatusUnknown && c.onChange != nil {
		c.onChange(stateCopy.Name, oldStatus, newStatus)
	}

	if firePersistent && c.onPersistentAlert != nil {
		c.onPersistentAlert(stateCopy.Name, stateCopy)
	}

	if fireGaveUp && c.onCCAgentExhausted != nil {
		c.onCCAgentExhausted(stateCopy.Name, stateCopy)
	}

	if spawnAgent {
		go c.spawnCCAgent(res, &stateCopy)
	}
}

func (c *Checker) GetResourceState(name string) (ResourceState, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	state, ok := c.resourceStates[name]
	if !ok {
		return ResourceState{}, false
	}
	return *state, true
}

func (c *Checker) RunResourceCheck(name string) (*ResourceState, bool) {
	var resCfg *ResourceConfig
	for i := range c.config.Resources {
		if c.config.Resources[i].Name == name {
			resCfg = &c.config.Resources[i]
			break
		}
	}
	if resCfg == nil {
		return nil, false
	}
	c.checkResource(*resCfg)
	c.mu.RLock()
	defer c.mu.RUnlock()
	state := c.resourceStates[name]
	if state == nil {
		return nil, false
	}
	stateCopy := *state
	return &stateCopy, true
}

func checkDisk(path string) (float64, string, error) {
	if path == "" {
		path = "/"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "df", "--output=pcent,avail,size", path)
	out, err := cmd.Output()
	if err != nil {
		return 0, "", fmt.Errorf("df failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0, "", fmt.Errorf("unexpected df output")
	}
	fields := strings.Fields(lines[1])
	if len(fields) < 3 {
		return 0, "", fmt.Errorf("unexpected df fields: %s", lines[1])
	}
	pctStr := strings.TrimSuffix(fields[0], "%")
	pct, err := strconv.ParseFloat(pctStr, 64)
	if err != nil {
		return 0, "", fmt.Errorf("parse disk pct: %v", err)
	}
	availKB, _ := strconv.ParseFloat(fields[1], 64)
	totalKB, _ := strconv.ParseFloat(fields[2], 64)
	detail := fmt.Sprintf("%.1fGB free / %.1fGB total", availKB/1048576, totalKB/1048576)
	return pct, detail, nil
}

func checkMemory() (float64, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "free", "-b")
	out, err := cmd.Output()
	if err != nil {
		return 0, "", fmt.Errorf("free failed: %v", err)
	}
	lines := strings.Split(string(out), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "Mem:") {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				return 0, "", fmt.Errorf("unexpected free output: %s", line)
			}
			total, _ := strconv.ParseFloat(fields[1], 64)
			used, _ := strconv.ParseFloat(fields[2], 64)
			if total == 0 {
				return 0, "", fmt.Errorf("total memory is 0")
			}
			available, _ := strconv.ParseFloat(fields[6], 64)
			pct := (1 - available/total) * 100
			detail := fmt.Sprintf("%.1fGB used / %.1fGB total (%.1fGB available)",
				used/1073741824, total/1073741824, available/1073741824)
			return pct, detail, nil
		}
	}
	return 0, "", fmt.Errorf("no Mem: line in free output")
}

func (c *Checker) spawnCCAgent(res ResourceConfig, state *ResourceState) {
	bridgeURL := c.config.LLMBridgeURL
	if bridgeURL == "" {
		log.Printf("CC-AGENT: skipping spawn for %s: llm_bridge_url not configured", res.Name)
		return
	}

	prompt := fmt.Sprintf(
		"ALERT: %s usage is critical at %.1f%% (threshold: %.1f%%). Details: %s. "+
			"Investigate what is consuming %s, identify the top offenders, and take safe corrective action "+
			"(e.g. clean up logs, temp files, caches, old builds). Do NOT delete anything that looks like user data or active state. "+
			"Report what you found and what you cleaned up.",
		res.Type, state.UsagePct, res.Threshold, state.Detail, res.Type,
	)
	displayName := fmt.Sprintf("ALERT: %s usage critical at %.1f%%", res.Type, state.UsagePct)

	log.Printf("CC-AGENT: spawning bridge session for %s alert (%.1f%% >= %.1f%%)", res.Name, state.UsagePct, res.Threshold)

	// type/purpose/origin classify the session and the bridge rejects a create
	// without the first two. This used to send "source", which the bridge
	// renamed to "purpose" in May 2026 and now drops on decode — so every
	// auto-cleanup agent landed unclassified and got backfilled into someone's
	// chat list as a human conversation.
	createBody, _ := json.Marshal(map[string]any{
		"harness":      "claude_code",
		"display_name": displayName,
		"type":         "autonomous",
		"purpose":      "healthcheck",
		"origin":       "healthcheck",
		"auto_start":   true,
	})
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(bridgeURL+"/sessions", "application/json", bytes.NewReader(createBody))
	if err != nil {
		log.Printf("CC-AGENT: create session failed for %s: %v", res.Name, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		log.Printf("CC-AGENT: create session returned %d for %s: %s", resp.StatusCode, res.Name, string(body))
		return
	}

	// session_id is what llm-bridge-server returns. It used to be decoded as
	// "bridge_id", a field that does not exist anywhere in that server — so
	// this always read back empty, logged "empty bridge_id", and returned
	// BELOW, before ever sending the prompt. Every memory alert from 2026-07-12
	// onward therefore spawned a Claude Code session, failed to learn its id,
	// and abandoned it with no instructions: ~300MB leaked per alert and zero
	// remediation performed, while the host OOM'd.
	var session struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&session); err != nil {
		log.Printf("CC-AGENT: decode session response for %s: %v", res.Name, err)
		return
	}
	if session.SessionID == "" {
		log.Printf("CC-AGENT: server returned no session_id for %s; nothing to send the prompt to", res.Name)
		return
	}

	sendBody, _ := json.Marshal(map[string]string{"message": prompt})
	sendResp, err := client.Post(bridgesession.SendMessageURL(bridgeURL, session.SessionID), "application/json", bytes.NewReader(sendBody))
	if err != nil {
		log.Printf("CC-AGENT: send message to %s failed: %v", session.SessionID, err)
		return
	}
	defer sendResp.Body.Close()
	if sendResp.StatusCode >= 300 {
		body, _ := io.ReadAll(sendResp.Body)
		log.Printf("CC-AGENT: send message returned %d for %s: %s", sendResp.StatusCode, res.Name, string(body))
		return
	}
	log.Printf("CC-AGENT: started session %s for %s", session.SessionID, res.Name)
}
