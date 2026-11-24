package checker

import "time"

// The codes GET /api/deep-health lists in failing. The route is public, so
// the body carries these fixed codes and nothing that names a service, a
// path or a reading.
const (
	DeepHealthFailingStale  = "stale"
	DeepHealthFailingMemory = "memory"
	DeepHealthFailingBridge = "bridge"
)

// DeepHealth is the body of GET /api/deep-health.
type DeepHealth struct {
	OK bool `json:"ok"`
	// CheckedAt is when the last full check pass finished; null before the
	// first one.
	CheckedAt *time.Time `json:"checked_at"`
	Failing   []string   `json:"failing"`
}

// DeepHealth judges whether this host is well enough to be trusted with
// work. It fails when:
//   - stale: no full check pass has finished in the last two check intervals;
//   - memory: a resource of type memory is down;
//   - bridge: the bridge's service check is down, or the bridge did not
//     answer healthcheck's last read of its machine stats.
//
// It reads only what the regular checks already measured.
func (c *Checker) DeepHealth() DeepHealth {
	now := c.now()
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := DeepHealth{Failing: []string{}}
	if !c.lastFullPassFinishedAt.IsZero() {
		finishedAt := c.lastFullPassFinishedAt
		result.CheckedAt = &finishedAt
	}
	if c.lastFullPassFinishedAt.IsZero() || now.Sub(c.lastFullPassFinishedAt) >= 2*c.config.CheckInterval {
		result.Failing = append(result.Failing, DeepHealthFailingStale)
	}

	for _, state := range c.resourceStates {
		if state.Type == resourceTypeMemory && state.Status == StatusDown {
			result.Failing = append(result.Failing, DeepHealthFailingMemory)
			break
		}
	}

	bridgeFailing := false
	if c.config.DeepHealth != nil {
		service := c.states[c.config.DeepHealth.BridgeServiceCheck]
		if service == nil || service.Status == StatusDown || service.Status == StatusMisconfigured {
			bridgeFailing = true
		}
	}
	// A failed read leaves the source degraded, then down after
	// alert_threshold; either way the last request got no answer. No state
	// at all means no read has happened yet.
	source := c.machineHealth.resourceStates[machineSourceResourceKey(&machineStatsSource{key: localMachineStatsSourceKey})]
	if source == nil || source.Status == StatusDegraded || source.Status == StatusDown {
		bridgeFailing = true
	}
	if bridgeFailing {
		result.Failing = append(result.Failing, DeepHealthFailingBridge)
	}

	result.OK = len(result.Failing) == 0
	return result
}

// DescribeCheck returns what the named service or resource last reported:
// its error, or its detail when it has none. Empty when nothing has that
// name. Alerts use it to say why a check went down.
func (c *Checker) DescribeCheck(name string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if service := c.states[name]; service != nil {
		return service.LastError
	}
	describeResource := func(state *ResourceState) string {
		if state.LastError != "" {
			return state.LastError
		}
		return state.Detail
	}
	if state := c.resourceStates[name]; state != nil {
		return describeResource(state)
	}
	for _, state := range c.machineHealth.resourceStates {
		if state.Name == name {
			return describeResource(state)
		}
	}
	return ""
}

// DeepHealthEnabled says whether config.yaml turns on GET /api/deep-health.
func (c *Checker) DeepHealthEnabled() bool {
	return c.config.DeepHealth != nil
}
