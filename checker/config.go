package checker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kayushkin/healthcheck/internal/discordbot"
	"gopkg.in/yaml.v3"
)

type Config struct {
	CheckInterval  time.Duration    `yaml:"check_interval"`
	AlertThreshold int              `yaml:"alert_threshold"`
	ListenAddr     string           `yaml:"listen_addr"`
	LogFile        string           `yaml:"log_file"`
	BusURL         string           `yaml:"bus_url"`
	NatsURL        string           `yaml:"nats_url"`
	LLMBridgeURL   string           `yaml:"llm_bridge_url"`
	Services       []ServiceConfig  `yaml:"services"`
	Resources      []ResourceConfig `yaml:"resources"`
	VersionChecks  []VersionConfig  `yaml:"version_checks"`
	// MachineHealth turns on the checks of every machine connected to the
	// bridge at LLMBridgeURL, and of the machines on its connected servers.
	// Absent means off.
	MachineHealth *MachineHealthConfig `yaml:"machine_health"`

	// LLMBridgeServiceToken is what healthcheck sends llm-bridge-server as
	// X-LLM-Bridge-Service-Token. It comes from the environment variable
	// named by llmBridgeServiceTokenEnvironmentVariable, never from the YAML,
	// because config.yaml is tracked in git.
	LLMBridgeServiceToken string `yaml:"-"`

	// DeepHealth turns on GET /api/deep-health. Absent means the route is
	// not served.
	DeepHealth *DeepHealthConfig `yaml:"deep_health"`

	// DiscordAlerts names the checks whose going down and recovering are
	// posted to Discord. Posting happens only when DiscordBotToken and
	// DiscordChannelID are set.
	DiscordAlerts *DiscordAlertsConfig `yaml:"discord_alerts"`

	// DiscordBotToken and DiscordChannelID come from the environment
	// variables named below, never from the YAML: the token is a secret and
	// config.yaml is tracked in git. Both empty means Discord delivery is
	// off; exactly one set fails at load.
	DiscordBotToken  string `yaml:"-"`
	DiscordChannelID string `yaml:"-"`

	// SwitchedOffChecks names the services and resources this file declares
	// whose enabled_by_environment_variable is not "true". LoadConfig takes
	// them out of Services and Resources, so nothing checks or alerts on them,
	// and keeps their names here so discord_alerts may name them ahead of the
	// day they are switched on.
	SwitchedOffChecks []SwitchedOffCheck `yaml:"-"`
}

// SwitchedOffCheck is one check left out because its switch is off.
type SwitchedOffCheck struct {
	Name                string
	EnvironmentVariable string
}

const (
	discordBotTokenEnvironmentVariable  = "HEALTHCHECK_DISCORD_BOT_TOKEN"
	discordChannelIDEnvironmentVariable = "HEALTHCHECK_DISCORD_CHANNEL_ID"
)

// DiscordDeliveryOn says whether the bot token and channel are both set.
func (cfg *Config) DiscordDeliveryOn() bool {
	return cfg.DiscordBotToken != "" && cfg.DiscordChannelID != ""
}

// DeepHealthConfig says which checks GET /api/deep-health reads.
type DeepHealthConfig struct {
	// BridgeServiceCheck is the name of the service check that watches the
	// bridge's unit. The bridge also counts as failing when the "machine
	// stats from this server" resource's last read failed, so deep_health
	// needs machine_health.
	BridgeServiceCheck string `yaml:"bridge_service_check"`
}

// DiscordAlertsConfig lists the checks that post to Discord.
type DiscordAlertsConfig struct {
	// Checks are service or resource names from this file, or the
	// "machine stats from this server" resource.
	Checks []string `yaml:"checks"`
	// PostedOutagesFile keeps which outages were posted, so a restart of
	// healthcheck does not post them again. Required; a leading ~/ is the
	// home directory, so config.yaml need not name it.
	PostedOutagesFile string `yaml:"posted_outages_file"`
}

// llmBridgeServiceTokenEnvironmentVariable is the variable llm-bridge-server
// itself reads its service token from, and the one every other service here
// that calls it uses.
const llmBridgeServiceTokenEnvironmentVariable = "LLMBRIDGE_SERVICE_TOKEN"

// MachineHealthConfig sets the lines the machine checks alert at.
type MachineHealthConfig struct {
	// DriveUsageThresholdPercent: a drive at or above this share used alerts.
	DriveUsageThresholdPercent float64 `yaml:"drive_usage_threshold_percent"`
	// BatteryLowChargeThresholdPercent: a battery at or below this charge
	// alerts, but only while it is discharging.
	BatteryLowChargeThresholdPercent float64 `yaml:"battery_low_charge_threshold_percent"`
	// StaleAfter is how old a machine's newest sample may be before the
	// machine counts as no longer reporting.
	StaleAfter time.Duration `yaml:"stale_after"`
	// RequestTimeout bounds each call to llm-bridge-server.
	RequestTimeout time.Duration `yaml:"request_timeout"`
	// AlwaysOnMachines are the machines whose silence alerts. Any other
	// machine that stops reporting shows as unknown on the status page and
	// alerts nothing, because a laptop that is shut is not a fault.
	AlwaysOnMachines []AlwaysOnMachine `yaml:"always_on_machines"`
}

// AlwaysOnMachine names one machine by the ids the bridges give it.
type AlwaysOnMachine struct {
	// PeerServerID is the connected server's own id, as GET /peer-connections
	// reports it in other_server_id. Empty means a machine of this host's
	// bridge.
	PeerServerID string `yaml:"peer_server_id,omitempty"`
	// MachineID is the bridge's machine id, as GET /machines/stats reports it.
	MachineID string `yaml:"machine_id"`
}

func (machineHealth *MachineHealthConfig) isAlwaysOn(peerServerID, machineID string) bool {
	for _, machine := range machineHealth.AlwaysOnMachines {
		if machine.PeerServerID == peerServerID && machine.MachineID == machineID {
			return true
		}
	}
	return false
}

func (machineHealth *MachineHealthConfig) applyDefaultsAndValidate() error {
	if machineHealth.DriveUsageThresholdPercent == 0 {
		machineHealth.DriveUsageThresholdPercent = 90
	}
	if machineHealth.BatteryLowChargeThresholdPercent == 0 {
		machineHealth.BatteryLowChargeThresholdPercent = 15
	}
	if machineHealth.StaleAfter == 0 {
		machineHealth.StaleAfter = 10 * time.Minute
	}
	if machineHealth.RequestTimeout == 0 {
		machineHealth.RequestTimeout = 15 * time.Second
	}
	if machineHealth.DriveUsageThresholdPercent < 0 || machineHealth.DriveUsageThresholdPercent > 100 {
		return fmt.Errorf("machine_health.drive_usage_threshold_percent %v is not between 0 and 100", machineHealth.DriveUsageThresholdPercent)
	}
	if machineHealth.BatteryLowChargeThresholdPercent < 0 || machineHealth.BatteryLowChargeThresholdPercent > 100 {
		return fmt.Errorf("machine_health.battery_low_charge_threshold_percent %v is not between 0 and 100", machineHealth.BatteryLowChargeThresholdPercent)
	}
	if machineHealth.StaleAfter < 0 || machineHealth.RequestTimeout < 0 {
		return fmt.Errorf("machine_health.stale_after and request_timeout must not be negative")
	}
	for _, machine := range machineHealth.AlwaysOnMachines {
		if machine.MachineID == "" {
			return fmt.Errorf("machine_health.always_on_machines has an entry with no machine_id")
		}
	}
	return nil
}

type ServiceConfig struct {
	Name            string        `yaml:"name"`
	Type            string        `yaml:"type"` // http, systemd, command
	URL             string        `yaml:"url,omitempty"`
	Timeout         time.Duration `yaml:"timeout,omitempty"`
	Unit            string        `yaml:"unit,omitempty"`
	SystemUnit      bool          `yaml:"system_unit,omitempty"` // systemctl runs without --user when true
	Command         []string      `yaml:"command,omitempty"`
	ExpectOutput    string        `yaml:"expect_output,omitempty"`
	AutoRestart     bool          `yaml:"auto_restart,omitempty"`
	RecoveryCommand []string      `yaml:"recovery_command,omitempty"` // run on AlertThreshold consecutive failures
	RecoveryTimeout time.Duration `yaml:"recovery_timeout,omitempty"` // defaults to 90s
	// EnabledByEnvironmentVariable, when set, names a variable that must be
	// "true" for this check to run; unset or "false" leaves it out. A check
	// written ahead of the day it applies (the consolidation's Postgres
	// checks) is switched on by a host-local environment file, not by editing
	// this tracked file.
	EnabledByEnvironmentVariable string `yaml:"enabled_by_environment_variable,omitempty"`
	// LLMBridgeRoute, set on an http check instead of url, is a path on
	// llm_bridge_url. LoadConfig makes URL from the two, and the check sends
	// the bridge's service token and passes only on a 2xx, because every
	// route there needs a credential and a 4xx means the check is wrong.
	LLMBridgeRoute string `yaml:"llm_bridge_route,omitempty"`
	// HarnessLoginOutagesFile lets an open alert outlive a restart of
	// healthcheck itself, even when the bridge is still waiting for reports.
	HarnessLoginOutagesFile string `yaml:"harness_login_outages_file,omitempty"`
	openLoginProblems       []loginProblem
}

type ResourceConfig struct {
	Name      string  `yaml:"name"`
	Type      string  `yaml:"type"` // disk, memory, swap, sustained_cpu_busy
	Path      string  `yaml:"path,omitempty"`
	Threshold float64 `yaml:"threshold"` // percent usage to alert at
	CCAgent   bool    `yaml:"cc_agent"`  // spawn CC agent on alert; disk and memory only
	// Window is how long sustained_cpu_busy measures the busy share over.
	Window time.Duration `yaml:"window,omitempty"`
	// RecoverBelow, when set, is the usage a resource must fall under to
	// count as recovered. A reading between it and Threshold leaves the
	// status as it was, so a resource that wobbles around its threshold is
	// one outage, not one per crossing.
	RecoverBelow float64 `yaml:"recover_below,omitempty"`
	// EnabledByEnvironmentVariable works as ServiceConfig's does.
	EnabledByEnvironmentVariable string `yaml:"enabled_by_environment_variable,omitempty"`
}

type VersionConfig struct {
	Name      string `yaml:"name"`
	LocalRepo string `yaml:"local_repo"`
	RemoteRef string `yaml:"remote_ref"`
	MaxDrift  int    `yaml:"max_drift"`
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg.CheckInterval == 0 {
		cfg.CheckInterval = 60 * time.Second
	}
	if cfg.AlertThreshold == 0 {
		cfg.AlertThreshold = 3
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:8099"
	}
	if cfg.MachineHealth != nil {
		if cfg.LLMBridgeURL == "" {
			return nil, fmt.Errorf("machine_health needs llm_bridge_url, the bridge whose machines it checks")
		}
		if err := cfg.MachineHealth.applyDefaultsAndValidate(); err != nil {
			return nil, err
		}
	}
	for i := range cfg.Services {
		if err := cfg.resolveLLMBridgeRoute(&cfg.Services[i]); err != nil {
			return nil, err
		}
	}
	for i := range cfg.Resources {
		if err := validateResourceConfig(cfg.CheckInterval, &cfg.Resources[i]); err != nil {
			return nil, err
		}
	}
	if err := cfg.leaveOutSwitchedOffChecks(os.Getenv); err != nil {
		return nil, err
	}
	for i := range cfg.Services {
		if err := cfg.Services[i].loadLoginOutages(); err != nil {
			return nil, fmt.Errorf("check %s: %w", cfg.Services[i].Name, err)
		}
	}
	if err := cfg.validateDeepHealth(); err != nil {
		return nil, err
	}
	cfg.DiscordBotToken = os.Getenv(discordBotTokenEnvironmentVariable)
	cfg.DiscordChannelID = os.Getenv(discordChannelIDEnvironmentVariable)
	if err := cfg.validateDiscordAlerts(); err != nil {
		return nil, err
	}
	cfg.LLMBridgeServiceToken = os.Getenv(llmBridgeServiceTokenEnvironmentVariable)
	return &cfg, nil
}

// resolveLLMBridgeRoute makes the URL of an http check that names a route on
// the bridge, so the status row carries the address it called like any other
// http check's.
func (cfg *Config) resolveLLMBridgeRoute(svc *ServiceConfig) error {
	if svc.LLMBridgeRoute == "" {
		return nil
	}
	if svc.Type != "http" {
		return fmt.Errorf("check %s: llm_bridge_route is for an http check, not %q", svc.Name, svc.Type)
	}
	if svc.URL != "" {
		return fmt.Errorf("check %s: set url or llm_bridge_route, not both", svc.Name)
	}
	if cfg.LLMBridgeURL == "" {
		return fmt.Errorf("check %s: llm_bridge_route needs llm_bridge_url", svc.Name)
	}
	if !strings.HasPrefix(svc.LLMBridgeRoute, "/") {
		return fmt.Errorf("check %s: llm_bridge_route %q must start with /", svc.Name, svc.LLMBridgeRoute)
	}
	svc.URL = strings.TrimSuffix(cfg.LLMBridgeURL, "/") + svc.LLMBridgeRoute
	return nil
}

// checkSwitchedOn reads the variable a check's switch names: "true" is on,
// unset, empty or "false" is off, and anything else is an error, so a typo
// cannot leave a check silently off.
func checkSwitchedOn(checkName, variable string, getenv func(string) string) (bool, error) {
	if variable == "" {
		return true, nil
	}
	switch value := getenv(variable); value {
	case "true":
		return true, nil
	case "", "false":
		return false, nil
	default:
		return false, fmt.Errorf("check %s: %s is %q; it takes true or false", checkName, variable, value)
	}
}

// leaveOutSwitchedOffChecks takes every check whose switch is off out of
// Services and Resources and names it in SwitchedOffChecks.
func (cfg *Config) leaveOutSwitchedOffChecks(getenv func(string) string) error {
	services := cfg.Services[:0:0]
	for _, svc := range cfg.Services {
		on, err := checkSwitchedOn(svc.Name, svc.EnabledByEnvironmentVariable, getenv)
		if err != nil {
			return err
		}
		if on {
			services = append(services, svc)
		} else {
			cfg.SwitchedOffChecks = append(cfg.SwitchedOffChecks, SwitchedOffCheck{Name: svc.Name, EnvironmentVariable: svc.EnabledByEnvironmentVariable})
		}
	}
	resources := cfg.Resources[:0:0]
	for _, res := range cfg.Resources {
		on, err := checkSwitchedOn(res.Name, res.EnabledByEnvironmentVariable, getenv)
		if err != nil {
			return err
		}
		if on {
			resources = append(resources, res)
		} else {
			cfg.SwitchedOffChecks = append(cfg.SwitchedOffChecks, SwitchedOffCheck{Name: res.Name, EnvironmentVariable: res.EnabledByEnvironmentVariable})
		}
	}
	cfg.Services, cfg.Resources = services, resources
	return nil
}

func (cfg *Config) isSwitchedOff(name string) bool {
	for _, check := range cfg.SwitchedOffChecks {
		if check.Name == name {
			return true
		}
	}
	return false
}

func (cfg *Config) hasService(name string) bool {
	for _, svc := range cfg.Services {
		if svc.Name == name {
			return true
		}
	}
	return false
}

func (cfg *Config) hasResource(name string) bool {
	for _, res := range cfg.Resources {
		if res.Name == name {
			return true
		}
	}
	return false
}

func (cfg *Config) validateDeepHealth() error {
	if cfg.DeepHealth == nil {
		return nil
	}
	if cfg.DeepHealth.BridgeServiceCheck == "" {
		return fmt.Errorf("deep_health.bridge_service_check is empty")
	}
	if !cfg.hasService(cfg.DeepHealth.BridgeServiceCheck) {
		return fmt.Errorf("deep_health.bridge_service_check names %q, which is not a service in this file", cfg.DeepHealth.BridgeServiceCheck)
	}
	if cfg.MachineHealth == nil {
		return fmt.Errorf("deep_health needs machine_health: the bridge counts as answering only when %q read it", LocalMachineStatsSourceName)
	}
	hasMemory := false
	for _, res := range cfg.Resources {
		if res.Type == resourceTypeMemory {
			hasMemory = true
		}
	}
	if !hasMemory {
		return fmt.Errorf("deep_health needs a resource of type memory")
	}
	return nil
}

func (cfg *Config) validateDiscordAlerts() error {
	switch {
	case cfg.DiscordBotToken != "" && cfg.DiscordChannelID == "":
		return fmt.Errorf("%s is set but %s is not; set both for Discord alerts, or neither",
			discordBotTokenEnvironmentVariable, discordChannelIDEnvironmentVariable)
	case cfg.DiscordBotToken == "" && cfg.DiscordChannelID != "":
		return fmt.Errorf("%s is set but %s is not; set both for Discord alerts, or neither",
			discordChannelIDEnvironmentVariable, discordBotTokenEnvironmentVariable)
	}
	if cfg.DiscordDeliveryOn() {
		if !discordbot.IsChannelID(cfg.DiscordChannelID) {
			return fmt.Errorf("%s %q is not a Discord channel id: it must be all digits",
				discordChannelIDEnvironmentVariable, cfg.DiscordChannelID)
		}
		if cfg.DiscordAlerts == nil {
			return fmt.Errorf("%s and %s are set but config has no discord_alerts, so nothing would post",
				discordBotTokenEnvironmentVariable, discordChannelIDEnvironmentVariable)
		}
	}
	if cfg.DiscordAlerts == nil {
		return nil
	}
	if len(cfg.DiscordAlerts.Checks) == 0 {
		return fmt.Errorf("discord_alerts.checks is empty")
	}
	if cfg.DiscordAlerts.PostedOutagesFile == "" {
		return fmt.Errorf("discord_alerts.posted_outages_file is not set: it keeps which outages were posted, so a restart does not post them again")
	}
	postedOutagesFile, err := expandLeadingHomeDirectory(cfg.DiscordAlerts.PostedOutagesFile)
	if err != nil {
		return fmt.Errorf("discord_alerts.posted_outages_file: %w", err)
	}
	cfg.DiscordAlerts.PostedOutagesFile = postedOutagesFile
	for _, name := range cfg.DiscordAlerts.Checks {
		if name == LocalMachineStatsSourceName {
			if cfg.MachineHealth == nil {
				return fmt.Errorf("discord_alerts.checks names %q, which needs machine_health", name)
			}
			continue
		}
		if !cfg.hasService(name) && !cfg.hasResource(name) && !cfg.isSwitchedOff(name) {
			return fmt.Errorf("discord_alerts.checks names %q, which is not a service or resource in this file", name)
		}
	}
	return nil
}

// expandLeadingHomeDirectory replaces a leading ~/ with the home directory.
func expandLeadingHomeDirectory(path string) (string, error) {
	rest, found := strings.CutPrefix(path, "~/")
	if !found {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand ~/ in %s: %w", path, err)
	}
	return filepath.Join(home, rest), nil
}
