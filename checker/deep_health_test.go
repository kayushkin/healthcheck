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
  posted_outages_file: posted-outages.json
`

// setDiscordEnvironment sets both Discord variables for one test.
func setDiscordEnvironment(t *testing.T, token, channelID string) {
	t.Helper()
	t.Setenv(discordBotTokenEnvironmentVariable, token)
	t.Setenv(discordChannelIDEnvironmentVariable, channelID)
}

func TestNoDiscordBotSettingsMeansNoPostingAndNoError(t *testing.T) {
	setDiscordEnvironment(t, "", "")
	cfg, err := LoadConfig(writeConfig(t, configWithDiscordAlerts))
	if err != nil {
		t.Fatalf("discord_alerts without bot settings must load: %v", err)
	}
	if cfg.DiscordDeliveryOn() {
		t.Error("want Discord delivery off")
	}
}

func TestDiscordBotSettingsComeFromTheEnvironment(t *testing.T) {
	setDiscordEnvironment(t, "test-token", "123456789012345678")
	cfg, err := LoadConfig(writeConfig(t, configWithDiscordAlerts))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DiscordDeliveryOn() || cfg.DiscordBotToken != "test-token" || cfg.DiscordChannelID != "123456789012345678" {
		t.Errorf("bot settings not read from the environment")
	}
}

func TestDiscordTokenWithoutChannelFailsNamingTheChannel(t *testing.T) {
	setDiscordEnvironment(t, "test-token", "")
	_, err := LoadConfig(writeConfig(t, configWithDiscordAlerts))
	if err == nil || !strings.Contains(err.Error(), discordChannelIDEnvironmentVariable+" is not") {
		t.Errorf("want an error naming the missing %s, got %v", discordChannelIDEnvironmentVariable, err)
	}
	if err != nil && strings.Contains(err.Error(), "test-token") {
		t.Errorf("the error repeats the token: %v", err)
	}
}

func TestDiscordChannelWithoutTokenFailsNamingTheToken(t *testing.T) {
	setDiscordEnvironment(t, "", "123")
	_, err := LoadConfig(writeConfig(t, configWithDiscordAlerts))
	if err == nil || !strings.Contains(err.Error(), discordBotTokenEnvironmentVariable+" is not") {
		t.Errorf("want an error naming the missing %s, got %v", discordBotTokenEnvironmentVariable, err)
	}
}

func TestDiscordChannelIDMustBeDigits(t *testing.T) {
	setDiscordEnvironment(t, "test-token", "alerts-channel")
	_, err := LoadConfig(writeConfig(t, configWithDiscordAlerts))
	if err == nil || !strings.Contains(err.Error(), "all digits") {
		t.Errorf("a channel id that is not digits must fail at load, got %v", err)
	}
}

func TestDiscordAlertsMustNameRealChecks(t *testing.T) {
	setDiscordEnvironment(t, "", "")
	_, err := LoadConfig(writeConfig(t, strings.Replace(configWithDiscordAlerts, "bridge-unit, machine", "bridge-unti, machine", 1)))
	if err == nil || !strings.Contains(err.Error(), "bridge-unti") {
		t.Errorf("a misspelled check name must fail at load, got %v", err)
	}
}

func TestDiscordAlertsNeedAPostedOutagesFile(t *testing.T) {
	setDiscordEnvironment(t, "", "")
	_, err := LoadConfig(writeConfig(t, strings.Replace(configWithDiscordAlerts, "  posted_outages_file: posted-outages.json\n", "", 1)))
	if err == nil || !strings.Contains(err.Error(), "posted_outages_file") {
		t.Errorf("discord_alerts without posted_outages_file must fail at load, got %v", err)
	}
}

func TestPostedOutagesFileExpandsALeadingHomeDirectory(t *testing.T) {
	setDiscordEnvironment(t, "", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := LoadConfig(writeConfig(t, strings.Replace(configWithDiscordAlerts,
		"posted_outages_file: posted-outages.json", "posted_outages_file: ~/state/posted-outages.json", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "state", "posted-outages.json"); cfg.DiscordAlerts.PostedOutagesFile != want {
		t.Errorf("want %s, got %s", want, cfg.DiscordAlerts.PostedOutagesFile)
	}
}

func TestDeepHealthNeedsARealBridgeCheck(t *testing.T) {
	setDiscordEnvironment(t, "", "")
	_, err := LoadConfig(writeConfig(t, configWithDiscordAlerts+"deep_health: {bridge_service_check: nope}\n"))
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("want an error naming the missing check, got %v", err)
	}
}
