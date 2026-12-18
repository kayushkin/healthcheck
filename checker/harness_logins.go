package checker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const harnessLoginProblemsRoute = "/machines/harness-login-problems"

type loginKey struct {
	MachineID string `json:"machine_id"`
	Harness   string `json:"harness"`
}

type loginProblem struct {
	loginKey
	MachineName string    `json:"machine_name"`
	CheckedAt   time.Time `json:"checked_at"`
}

type loginProblems struct {
	Summary  string         `json:"summary"`
	Problems []loginProblem `json:"problems"`
}

type machineLoginReport struct {
	MachineID string `json:"machine_id"`
	Connected bool   `json:"connected"`
	Reported  bool   `json:"reported"`
	Logins    []struct {
		Harness   string    `json:"harness"`
		State     string    `json:"state"`
		CheckedAt time.Time `json:"checked_at"`
	} `json:"logins"`
}

type harnessLoginMonitor struct {
	mu      sync.Mutex
	pending map[loginKey]loginProblem
	saved   map[loginKey]loginProblem
}

func newHarnessLoginMonitor(open []loginProblem) *harnessLoginMonitor {
	monitor := &harnessLoginMonitor{pending: make(map[loginKey]loginProblem)}
	monitor.record(open)
	monitor.saved = maps.Clone(monitor.pending)
	return monitor
}

func (problem loginProblem) valid() bool {
	return problem.MachineID != "" && problem.Harness != "" && !problem.CheckedAt.IsZero()
}

func (monitor *harnessLoginMonitor) record(problems []loginProblem) {
	for _, problem := range problems {
		if previous := monitor.pending[problem.loginKey]; problem.CheckedAt.After(previous.CheckedAt) {
			monitor.pending[problem.loginKey] = problem
		}
	}
}

// The bridge forgets runner reports on restart. Its summary judges only
// reported logins, so a 200 alone cannot close an existing outage.
func (c *Checker) checkHarnessLogins(client *http.Client, svc ServiceConfig) error {
	monitor := c.harnessLogins[svc.Name]
	monitor.mu.Lock()
	defer monitor.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), client.Timeout)
	defer cancel()

	c.mu.RLock()
	state := *c.states[svc.Name]
	c.mu.RUnlock()

	// Read the summary last. A fresh signed-in report can still be a
	// problem under the bridge's expiry policy. Keep a copy until that
	// request succeeds so a failed read cannot discard an open alert.
	pending := maps.Clone(monitor.pending)
	var reportErr error
	if len(pending) > 0 {
		reportErr = c.confirmHarnessLogins(ctx, client, pending)
	}
	view, err := c.readLoginProblems(ctx, client, svc.URL)
	if err != nil {
		err = errors.Join(err, reportErr)
	} else {
		monitor.pending = pending
		switch {
		case len(view.Problems) > 0:
			monitor.record(view.Problems)
			err = errors.Join(fmt.Errorf("HTTP 503: %s", view.Summary), reportErr)
		case state.Status != StatusDown:
			// Silence alone must never turn a transient failure into an outage.
			clear(pending)
		case len(pending) > 0:
			err = c.waitForEnabledLogins(ctx, client, pending, reportErr)
		}
	}
	if state.Status != StatusDown && (err == nil || state.ConsecutiveFails+1 < c.config.AlertThreshold) {
		return err
	}
	return errors.Join(err, monitor.save(svc.HarnessLoginOutagesFile))
}

func (c *Checker) readLoginProblems(ctx context.Context, client *http.Client, address string) (loginProblems, error) {
	var view loginProblems
	response, err := c.requestBridgeRoute(ctx, client, address)
	if err != nil {
		return view, err
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status != http.StatusOK && status != http.StatusServiceUnavailable {
		return view, fmt.Errorf("GET %s: HTTP %d", address, status)
	}
	// Read the entire list, even when it exceeds the HTTP error preview.
	if err := json.NewDecoder(response.Body).Decode(&view); err != nil {
		return view, fmt.Errorf("HTTP %d: decode login problems: %w", status, err)
	}
	if view.Problems == nil || (status == http.StatusOK) != (len(view.Problems) == 0) {
		return view, fmt.Errorf("HTTP %d: missing or inconsistent login problems", status)
	}
	for _, problem := range view.Problems {
		if !problem.valid() {
			return view, fmt.Errorf("HTTP %d: login problem lacks machine_id, harness or checked_at", status)
		}
	}
	return view, nil
}

// Only the machine and harness that failed can supply the newer result.
// Check a machine once even if several of its harnesses failed.
func (c *Checker) confirmHarnessLogins(ctx context.Context, client *http.Client, pending map[loginKey]loginProblem) error {
	seen := make(map[string]bool)
	var failures []error
	for key := range pending {
		if seen[key.MachineID] {
			continue
		}
		seen[key.MachineID] = true
		var report machineLoginReport
		path := "/machines/" + url.PathEscape(key.MachineID) + "/harness-logins"
		if err := c.readBridgeJSON(ctx, client, path, &report); err != nil {
			failures = append(failures, err)
			continue
		}
		if report.MachineID != key.MachineID {
			failures = append(failures, fmt.Errorf("requested logins for %s, received %q", key.MachineID, report.MachineID))
			continue
		}
		if !report.Connected || !report.Reported {
			continue
		}
		for _, login := range report.Logins {
			id := loginKey{report.MachineID, login.Harness}
			problem, ok := pending[id]
			if !ok || !login.CheckedAt.After(problem.CheckedAt) {
				continue
			}
			if login.State == "logged_in" {
				delete(pending, id)
			} else {
				problem.CheckedAt = login.CheckedAt
				pending[id] = problem
			}
		}
	}
	return errors.Join(failures...)
}

// A disabled or removed instance is no longer part of the bridge check.
// Its machine might never return to report a login.
func (c *Checker) waitForEnabledLogins(ctx context.Context, client *http.Client, pending map[loginKey]loginProblem, reportErr error) error {
	var instances []struct {
		MachineID   string `json:"machine_id"`
		HarnessType string `json:"harness_type"`
		Enabled     *bool  `json:"enabled"`
	}
	if err := c.readBridgeJSON(ctx, client, "/instances", &instances); err != nil {
		return errors.Join(reportErr, err)
	}
	if instances == nil {
		return errors.New("bridge returned no instance list")
	}
	enabled := make(map[loginKey]bool)
	for _, instance := range instances {
		if instance.MachineID == "" || instance.HarnessType == "" || instance.Enabled == nil {
			return errors.New("bridge returned an incomplete instance")
		}
		if *instance.Enabled {
			enabled[loginKey{instance.MachineID, instance.HarnessType}] = true
		}
	}
	var waiting []error
	for key, problem := range pending {
		if !enabled[key] {
			delete(pending, key)
			continue
		}
		waiting = append(waiting, fmt.Errorf("waiting for a fresh %s sign-in check from %s (%s)", key.Harness, problem.MachineName, key.MachineID))
	}
	if len(waiting) == 0 {
		return nil
	}
	return errors.Join(append(waiting, reportErr)...)
}
