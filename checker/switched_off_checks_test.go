package checker

import (
	"strings"
	"testing"
)

const switchedConfig = `
resources:
  - name: memory
    type: memory
    threshold: 90
  - name: disk-postgres
    type: disk
    path: /var/lib/postgresql
    threshold: 85
    enabled_by_environment_variable: HEALTHCHECK_TEST_POSTGRES_CHECKS
services:
  - name: always
    type: command
    command: ["true"]
  - name: postgres
    type: command
    command: ["pg_isready"]
    enabled_by_environment_variable: HEALTHCHECK_TEST_POSTGRES_CHECKS
discord_alerts:
  checks: [memory, postgres, disk-postgres]
  posted_outages_file: posted-outages.json
`

func names(cfg *Config) string {
	var all []string
	for _, svc := range cfg.Services {
		all = append(all, svc.Name)
	}
	for _, res := range cfg.Resources {
		all = append(all, res.Name)
	}
	return strings.Join(all, " ")
}

// TestASwitchedOffCheckIsLeftOutAndStillNameable: with its variable unset or
// false, a check is not run and alerts nothing, and discord_alerts may still
// name it; with true, it runs.
func TestASwitchedOffCheckIsLeftOutAndStillNameable(t *testing.T) {
	path := writeFixture(t, "config.yaml", switchedConfig)
	for _, value := range []string{"", "false"} {
		t.Setenv("HEALTHCHECK_TEST_POSTGRES_CHECKS", value)
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if got := names(cfg); got != "always memory" {
			t.Errorf("%q: checks %q, want only always and memory", value, got)
		}
		if len(cfg.SwitchedOffChecks) != 2 || cfg.SwitchedOffChecks[0].EnvironmentVariable != "HEALTHCHECK_TEST_POSTGRES_CHECKS" {
			t.Errorf("%q: switched off %+v", value, cfg.SwitchedOffChecks)
		}
	}
	t.Setenv("HEALTHCHECK_TEST_POSTGRES_CHECKS", "true")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(cfg); got != "always postgres memory disk-postgres" {
		t.Errorf("switched on: checks %q", got)
	}
	if len(cfg.SwitchedOffChecks) != 0 {
		t.Errorf("switched on: still switched off %+v", cfg.SwitchedOffChecks)
	}
}

// TestASwitchThatIsNeitherTrueNorFalseFailsTheLoad: a typo must not leave a
// check silently off.
func TestASwitchThatIsNeitherTrueNorFalseFailsTheLoad(t *testing.T) {
	t.Setenv("HEALTHCHECK_TEST_POSTGRES_CHECKS", "yes")
	_, err := LoadConfig(writeFixture(t, "config.yaml", switchedConfig))
	if err == nil || !strings.Contains(err.Error(), "HEALTHCHECK_TEST_POSTGRES_CHECKS") {
		t.Fatalf("err = %v, want one naming the variable", err)
	}
}

// TestDiscordAlertsStillRefuseANameNoCheckHas: switched off is not the same
// as missing.
func TestDiscordAlertsStillRefuseANameNoCheckHas(t *testing.T) {
	config := strings.Replace(switchedConfig, "[memory, postgres, disk-postgres]", "[memory, postgress]", 1)
	if _, err := LoadConfig(writeFixture(t, "config.yaml", config)); err == nil {
		t.Fatal("discord_alerts naming no check loaded")
	}
}
