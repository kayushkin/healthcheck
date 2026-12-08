package checker

import (
	"strings"
	"testing"
	"time"
)

// recoveryLineResource drives a resource with recover_below through scripted
// readings and records every status change the alerter would hear about.
type recoveryLineResource struct {
	c           *Checker
	res         ResourceConfig
	transitions []string
}

func newRecoveryLineResource(t *testing.T) *recoveryLineResource {
	t.Helper()
	r := &recoveryLineResource{
		c:   New(&Config{AlertThreshold: 1}), // one breached reading is down
		res: ResourceConfig{Name: "disk-nearly-full", Type: "disk", Path: "/", Threshold: 95, RecoverBelow: 90},
	}
	r.c.resourceStates[r.res.Name] = &ResourceState{Name: r.res.Name, Type: r.res.Type, Status: StatusUnknown}
	r.c.OnChange(func(name string, oldStatus, newStatus Status) {
		r.transitions = append(r.transitions, string(oldStatus)+"->"+string(newStatus))
	})
	return r
}

func (r *recoveryLineResource) read(usagePct float64) ResourceState {
	r.c.measureResource = func(ResourceConfig) (float64, string, error) { return usagePct, "scripted", nil }
	r.c.now = func() time.Time { return time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) }
	r.c.checkResource(r.res)
	return *r.c.resourceStates[r.res.Name]
}

// TestRecoverBelowHoldsADownResourceUntilItIsUnderTheLine: from 2026-11-24 to
// 2026-12-07 the disk crossed 95% back and forth for days; with recovery at
// the threshold itself, each crossing would have been an outage and a post.
func TestRecoverBelowHoldsADownResourceUntilItIsUnderTheLine(t *testing.T) {
	r := newRecoveryLineResource(t)
	for _, usage := range []float64{96, 93, 97, 91} {
		if got := r.read(usage); got.Status != StatusDown {
			t.Fatalf("at %.0f%%: want %s, got %s", usage, StatusDown, got.Status)
		}
	}
	held := r.read(92)
	if held.ThresholdBreached || !strings.Contains(held.LastError, "not under 90.0%") {
		t.Errorf("held down at 92%%: breached=%v, last error %q", held.ThresholdBreached, held.LastError)
	}
	if got := r.read(89); got.Status != StatusUp || got.LastError != "" {
		t.Fatalf("at 89%%: want %s with no error, got %s (%q)", StatusUp, got.Status, got.LastError)
	}
	if want := "unknown->down down->up"; strings.Join(r.transitions, " ") != want {
		t.Errorf("want one outage, %q, got %q", want, r.transitions)
	}
}

// TestRecoverBelowLeavesAStartedCheckUnknownInsideTheLines: a restarted
// healthcheck cannot tell whether the disk had gone down, so it reports
// nothing until a reading settles it.
func TestRecoverBelowLeavesAStartedCheckUnknownInsideTheLines(t *testing.T) {
	r := newRecoveryLineResource(t)
	if got := r.read(92); got.Status != StatusUnknown {
		t.Fatalf("first reading at 92%%: want %s, got %s", StatusUnknown, got.Status)
	}
	if len(r.transitions) != 0 {
		t.Fatalf("want no status change, got %q", r.transitions)
	}
	if got := r.read(89); got.Status != StatusUp {
		t.Fatalf("at 89%%: want %s, got %s", StatusUp, got.Status)
	}
}

func TestRecoverBelowKeepsAnUpResourceUpInsideTheLines(t *testing.T) {
	r := newRecoveryLineResource(t)
	r.read(85)
	if got := r.read(93); got.Status != StatusUp || got.LastError != "" {
		t.Fatalf("at 93%% from up: want %s with no error, got %s (%q)", StatusUp, got.Status, got.LastError)
	}
	if want := "unknown->up"; strings.Join(r.transitions, " ") != want {
		t.Errorf("want %q, got %q", want, r.transitions)
	}
}

func TestRecoverBelowMustBeUnderTheThreshold(t *testing.T) {
	for _, recoverBelow := range []float64{95, 99, -1} {
		res := ResourceConfig{Name: "disk", Type: "disk", Path: "/", Threshold: 95, RecoverBelow: recoverBelow}
		if err := validateResourceConfig(time.Minute, &res); err == nil || !strings.Contains(err.Error(), "recover_below") {
			t.Errorf("recover_below %v with threshold 95: want an error naming recover_below, got %v", recoverBelow, err)
		}
	}
}
