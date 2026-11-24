package checker

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// newDeepHealthChecker returns a checker whose full pass just finished with
// memory, the bridge unit and the bridge's machine stats all up.
func newDeepHealthChecker(t *testing.T) (*Checker, *time.Time) {
	t.Helper()
	cfg := &Config{
		CheckInterval:  time.Minute,
		AlertThreshold: 3,
		Services:       []ServiceConfig{{Name: "bridge-unit", Type: "systemd", Unit: "bridge"}},
		Resources:      []ResourceConfig{{Name: "memory", Type: resourceTypeMemory, Threshold: 90}},
		MachineHealth:  &MachineHealthConfig{},
		DeepHealth:     &DeepHealthConfig{BridgeServiceCheck: "bridge-unit"},
	}
	c := New(cfg)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	c.states["bridge-unit"].Status = StatusUp
	c.resourceStates["memory"].Status = StatusUp
	c.recordMachineSourceReading(&machineStatsSource{key: localMachineStatsSourceKey}, resourceReading{outcome: resourceReadingMeasured})
	c.lastFullPassFinishedAt = now
	return c, &now
}

func TestDeepHealthIsOKWhenEverythingAnswered(t *testing.T) {
	c, _ := newDeepHealthChecker(t)
	got := c.DeepHealth()
	if !got.OK || len(got.Failing) != 0 || got.CheckedAt == nil {
		t.Errorf("want ok with nothing failing and a checked_at, got %+v", got)
	}
}

func TestDeepHealthIsStaleAfterTwoIntervalsWithoutAFullPass(t *testing.T) {
	c, now := newDeepHealthChecker(t)
	*now = now.Add(119 * time.Second)
	if got := c.DeepHealth(); !got.OK {
		t.Errorf("a pass 1m59s ago is fresh, got %+v", got)
	}
	*now = now.Add(time.Second)
	got := c.DeepHealth()
	if got.OK || !reflect.DeepEqual(got.Failing, []string{DeepHealthFailingStale}) {
		t.Errorf("a pass two intervals ago is stale, got %+v", got)
	}
}

func TestDeepHealthIsStaleBeforeTheFirstPass(t *testing.T) {
	c, _ := newDeepHealthChecker(t)
	c.lastFullPassFinishedAt = time.Time{}
	got := c.DeepHealth()
	if got.OK || got.CheckedAt != nil || !reflect.DeepEqual(got.Failing, []string{DeepHealthFailingStale}) {
		t.Errorf("want stale with checked_at null, got %+v", got)
	}
}

func TestDeepHealthFailsOnMemoryDownButNotDegraded(t *testing.T) {
	c, _ := newDeepHealthChecker(t)
	c.resourceStates["memory"].Status = StatusDegraded
	if got := c.DeepHealth(); !got.OK {
		t.Errorf("memory degraded is not down, got %+v", got)
	}
	c.resourceStates["memory"].Status = StatusDown
	if got := c.DeepHealth(); got.OK || !reflect.DeepEqual(got.Failing, []string{DeepHealthFailingMemory}) {
		t.Errorf("want memory failing, got %+v", got)
	}
}

func TestDeepHealthFailsWhenTheBridgeMissedItsLastRead(t *testing.T) {
	c, _ := newDeepHealthChecker(t)
	c.recordMachineSourceReading(&machineStatsSource{key: localMachineStatsSourceKey}, resourceReading{
		outcome: resourceReadingFailed, err: errors.New("connection refused"), failureWaitsForAlertThreshold: true,
	})
	if got := c.DeepHealth(); got.OK || !reflect.DeepEqual(got.Failing, []string{DeepHealthFailingBridge}) {
		t.Errorf("one failed read of the bridge: want bridge failing, got %+v", got)
	}
}

func TestDeepHealthFailsWhenTheBridgeUnitIsDown(t *testing.T) {
	c, _ := newDeepHealthChecker(t)
	c.states["bridge-unit"].Status = StatusDown
	if got := c.DeepHealth(); got.OK || !reflect.DeepEqual(got.Failing, []string{DeepHealthFailingBridge}) {
		t.Errorf("want bridge failing, got %+v", got)
	}
}

func TestRunFullPassRecordsWhenItFinished(t *testing.T) {
	c := New(&Config{CheckInterval: time.Minute, AlertThreshold: 3})
	finished := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return finished }
	c.runFullPass()
	if !c.lastFullPassFinishedAt.Equal(finished) {
		t.Errorf("want %v, got %v", finished, c.lastFullPassFinishedAt)
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

const configWithDiscordAlerts = `
llm_bridge_url: "http://localhost:1"
resources:
  - {name: memory, type: memory, threshold: 90}
services:
  - {name: bridge-unit, type: systemd, unit: bridge}
machine_health: {}
discord_alerts:
  checks: [memory, bridge-unit, machine stats from this server]
`

func TestNoDiscordWebhookMeansNoPostingAndNoError(t *testing.T) {
	t.Setenv(discordWebhookURLEnvironmentVariable, "")
	cfg, err := LoadConfig(writeConfig(t, configWithDiscordAlerts))
	if err != nil {
		t.Fatalf("discord_alerts without a webhook must load: %v", err)
	}
	if cfg.DiscordWebhookURL != "" {
		t.Errorf("want no webhook URL, got one")
	}
}

func TestDiscordWebhookComesFromTheEnvironment(t *testing.T) {
	t.Setenv(discordWebhookURLEnvironmentVariable, "https://discord.example/api/webhooks/1/secret")
	cfg, err := LoadConfig(writeConfig(t, configWithDiscordAlerts))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DiscordWebhookURL != "https://discord.example/api/webhooks/1/secret" {
		t.Errorf("webhook URL not read from the environment")
	}
}

func TestDiscordAlertsMustNameRealChecks(t *testing.T) {
	t.Setenv(discordWebhookURLEnvironmentVariable, "")
	_, err := LoadConfig(writeConfig(t, strings.Replace(configWithDiscordAlerts, "bridge-unit, machine", "bridge-unti, machine", 1)))
	if err == nil || !strings.Contains(err.Error(), "bridge-unti") {
		t.Errorf("a misspelled check name must fail at load, got %v", err)
	}
}

func TestABadWebhookURLFailsWithoutPrintingIt(t *testing.T) {
	t.Setenv(discordWebhookURLEnvironmentVariable, "not a url secret-part")
	_, err := LoadConfig(writeConfig(t, configWithDiscordAlerts))
	if err == nil {
		t.Fatal("want an error for a webhook URL with no scheme")
	}
	if strings.Contains(err.Error(), "secret-part") {
		t.Errorf("the error repeats the secret: %v", err)
	}
}

func TestDeepHealthNeedsARealBridgeCheck(t *testing.T) {
	t.Setenv(discordWebhookURLEnvironmentVariable, "")
	_, err := LoadConfig(writeConfig(t, configWithDiscordAlerts+"deep_health: {bridge_service_check: nope}\n"))
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("want an error naming the missing check, got %v", err)
	}
}
