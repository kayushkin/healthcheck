package checker

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// A bridge restart loses the reports on its runner connections. Its registry
// of enabled instances survives. Both a missing and an unknown login disappear
// from the problems route until the next definite result.
type loginBridge struct {
	mu        sync.Mutex
	problems  string
	reports   map[string]string
	instances string
}

const (
	loginInstances = `[{"machine_id":"m_a","harness_type":"claude_code","enabled":true},{"machine_id":"m_b","harness_type":"codex","enabled":true}]`
	signedOut      = `{"machine_id":"m_a","machine_name":"laptop","harness":"claude_code","state":"logged_out","checked_at":"2026-01-01T10:00:00Z","problem":"laptop signed out"}`
	endingSoon     = `{"machine_id":"m_b","machine_name":"laptop","harness":"codex","state":"logged_in","checked_at":"2026-01-01T10:01:00Z","expires_at":"2026-01-02T10:01:00Z","problem":"login ends soon"}`
	healthyLogin   = `{"machine_id":"m_a","connected":true,"reported":true,"logins":[{"harness":"claude_code","state":"logged_in","checked_at":"2026-01-01T10:10:00Z"}]}`
)

func (b *loginBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.Header.Get("X-LLM-Bridge-Service-Token") != fakeBridgeServiceToken || r.Method != http.MethodGet {
		http.Error(w, "expected an authenticated GET", http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/machines/harness-login-problems":
		if b.problems != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		fmt.Fprintf(w, `{"summary":"login check","problems":[%s]}`, b.problems)
	case "/instances":
		fmt.Fprint(w, b.instances)
	default:
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/machines/"), "/harness-logins")
		if report, ok := b.reports[id]; ok {
			fmt.Fprint(w, report)
			return
		}
		http.Error(w, "no such machine", http.StatusNotFound)
	}
}

func (b *loginBridge) set(problems, first, second string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.problems = problems
	b.reports = map[string]string{"m_a": first, "m_b": second}
}

func (b *loginBridge) config(t *testing.T) *Config {
	t.Helper()
	server := httptest.NewServer(b)
	t.Cleanup(server.Close)
	const route = "/machines/harness-login-problems"
	return &Config{
		AlertThreshold: 3, LLMBridgeURL: server.URL, LLMBridgeServiceToken: fakeBridgeServiceToken,
		Services: []ServiceConfig{{Name: "logins", Type: "http", URL: server.URL + route, LLMBridgeRoute: route}},
	}
}

func checkLoginStatus(t *testing.T, c *Checker, want Status) {
	t.Helper()
	c.checkAll()
	got := c.GetStates()[0]
	if got.Status != want {
		t.Fatalf("got %s (%s), want %s", got.Status, got.LastError, want)
	}
}

func TestHarnessLoginAlertSurvivesBridgeRestartUntilFreshSignIn(t *testing.T) {
	bridge := &loginBridge{instances: loginInstances}
	c := New(bridge.config(t))
	var changes []Status
	c.OnChange(func(_ string, from, to Status) { changes = append(changes, to) })
	// The second enabled machine never reports. It cannot start an outage
	// or stop a real recovery.
	checkLoginStatus(t, c, StatusUp)
	bridge.set(signedOut, "", "")
	checkLoginStatus(t, c, StatusDegraded)
	checkLoginStatus(t, c, StatusDegraded)
	checkLoginStatus(t, c, StatusDown)

	for _, report := range []string{
		`{"machine_id":"m_a","connected":false,"reported":false,"logins":[]}`,
		`{"machine_id":"m_a","connected":true,"reported":false,"logins":[]}`,
		strings.Replace(healthyLogin, "claude_code", "codex", 1),
		strings.Replace(healthyLogin, "m_a", "m_b", 1),
		strings.Replace(healthyLogin, "10:10", "10:00", 1),
		strings.Replace(healthyLogin, "10:10", "09:59", 1),
		strings.Replace(healthyLogin, "logged_in", "logged_out", 1),
		strings.Replace(healthyLogin, "logged_in", "unknown", 1),
		`{"machine_id":"m_a","connected":true,"reported":true,"logins":[]}`,
		"malformed",
	} {
		bridge.set("", report, "")
		checkLoginStatus(t, c, StatusDown)
	}
	bridge.set(signedOut, "", "")
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", strings.Replace(healthyLogin, "10:10", "10:15", 1), "")
	checkLoginStatus(t, c, StatusUp)
	bridge.set("", "", "")
	checkLoginStatus(t, c, StatusUp)
	if !slices.Equal(changes, []Status{StatusDegraded, StatusDown, StatusUp}) {
		t.Fatalf("status changes %v, want one outage and one recovery", changes)
	}
}

func TestHarnessLoginTracksOverlappingProblemsAndExpiry(t *testing.T) {
	bridge := &loginBridge{instances: loginInstances}
	c := New(bridge.config(t))
	// The second problem is beyond the ordinary HTTP error preview.
	bridge.set(signedOut+strings.Repeat(" ", 512)+","+endingSoon, "", "")
	for range 3 {
		c.checkAll()
	}
	soon := `{"machine_id":"m_b","connected":true,"reported":true,"logins":[{"harness":"codex","state":"logged_in","checked_at":"2026-01-01T10:05:00Z","expires_at":"2026-01-02T10:01:00Z"}]}`
	bridge.set(signedOut, "", `{"machine_id":"m_b","connected":false,"reported":false,"logins":[]}`)
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", healthyLogin, `{"machine_id":"m_b","connected":false,"reported":false,"logins":[]}`)
	checkLoginStatus(t, c, StatusDown)
	// The bridge still flags the signed-in login until its expiry moves.
	bridge.set(strings.Replace(endingSoon, "10:01", "10:05", 1), "", soon)
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", "", strings.NewReplacer("10:05", "10:10", "01-02", "01-22").Replace(soon))
	checkLoginStatus(t, c, StatusUp)
}

func TestNoHarnessLoginAlertFromUnreportedMachineBeforeThreshold(t *testing.T) {
	bridge := &loginBridge{instances: loginInstances}
	c := New(bridge.config(t))
	bridge.set(signedOut, "", "")
	checkLoginStatus(t, c, StatusDegraded)
	bridge.set("", "", "")
	for range 4 {
		checkLoginStatus(t, c, StatusUp)
	}
}

func TestOpenLoginAlertSurvivesHealthcheckRestart(t *testing.T) {
	bridge := &loginBridge{instances: loginInstances}
	cfg := bridge.config(t)
	t.Setenv(llmBridgeServiceTokenEnvironmentVariable, fakeBridgeServiceToken)
	t.Setenv("HOME", t.TempDir())
	path := writeFixture(t, "config.yaml", fmt.Sprintf(`
llm_bridge_url: %s
services:
  - name: logins
    type: http
    llm_bridge_route: /machines/harness-login-problems
    harness_login_outages_file: "~/state/open.json"
`, cfg.LLMBridgeURL))
	var changes []Status
	start := func() *Checker {
		loaded, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		c := New(loaded)
		c.OnChange(func(_ string, _, to Status) { changes = append(changes, to) })
		return c
	}
	c := start()
	checkLoginStatus(t, c, StatusUp)
	bridge.set(signedOut, "", "")
	checkLoginStatus(t, c, StatusDegraded)
	checkLoginStatus(t, c, StatusDegraded)
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", strings.Replace(healthyLogin, "logged_in", "unknown", 1), "")
	checkLoginStatus(t, c, StatusDown)

	// Both processes restart before the next report. Even a signed-in
	// result older than the last unknown result cannot resolve this.
	bridge.set("", `{"machine_id":"m_a","connected":false,"reported":false,"logins":[]}`, "")
	c = start()
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", strings.Replace(healthyLogin, "10:10", "10:09", 1), "")
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", strings.Replace(healthyLogin, "10:10", "10:11", 1), "")
	checkLoginStatus(t, c, StatusUp)
	bridge.set("", "", "")
	checkLoginStatus(t, start(), StatusUp)
	if !slices.Equal(changes, []Status{StatusDegraded, StatusDown, StatusUp}) {
		t.Fatalf("status changes across restarts %v, want one outage and one recovery", changes)
	}
}

func TestLoginRecoveryNeedsAValidSummaryAndFreshMachineReportTogether(t *testing.T) {
	bridge := &loginBridge{instances: loginInstances}
	c := New(bridge.config(t))
	bridge.set(signedOut, "", "")
	for range 3 {
		c.checkAll()
	}
	bridge.set("broken", healthyLogin, "")
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", `{"machine_id":"m_a","connected":true,"reported":false,"logins":[]}`, "")
	checkLoginStatus(t, c, StatusDown)
	if message := c.DescribeCheck("logins"); !strings.Contains(message, "m_a") || !strings.Contains(message, "claude_code") {
		t.Fatalf("waiting status should name the affected machine and login, got %q", message)
	}
	bridge.set("", healthyLogin, "")
	checkLoginStatus(t, c, StatusUp)
}

func TestDisabledHarnessNoLongerBlocksLoginRecovery(t *testing.T) {
	bridge := &loginBridge{instances: loginInstances}
	c := New(bridge.config(t))
	bridge.set(signedOut, "", "")
	for range 3 {
		c.checkAll()
	}
	bridge.set("", `{"machine_id":"m_a","connected":false,"reported":false,"logins":[]}`, "")
	replaceInstances := func(body string) {
		bridge.mu.Lock()
		defer bridge.mu.Unlock()
		bridge.instances = body
	}
	replaceInstances("null")
	checkLoginStatus(t, c, StatusDown)
	replaceInstances(`[{"machine_id":"m_a","harness_type":"claude_code"}]`)
	checkLoginStatus(t, c, StatusDown)
	replaceInstances(`[{"machine_id":"m_a","harness_type":"claude_code","enabled":false},{"machine_id":"m_a","harness_type":"claude_code","enabled":true}]`)
	checkLoginStatus(t, c, StatusDown)
	replaceInstances(`[{"machine_id":"m_a","harness_type":"claude_code","enabled":false}]`)
	checkLoginStatus(t, c, StatusUp)
}

func TestNewLoginFailureAfterRecoveryOpensAnotherAlert(t *testing.T) {
	bridge := &loginBridge{instances: loginInstances}
	c := New(bridge.config(t))
	bridge.set(signedOut, "", "")
	for range 3 {
		c.checkAll()
	}
	bridge.set("", healthyLogin, "")
	checkLoginStatus(t, c, StatusUp)
	bridge.set(strings.Replace(signedOut, "10:00", "10:20", 1), healthyLogin, "")
	checkLoginStatus(t, c, StatusDegraded)
	checkLoginStatus(t, c, StatusDegraded)
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", healthyLogin, "")
	checkLoginStatus(t, c, StatusDown)
	bridge.set("", strings.Replace(healthyLogin, "10:10", "10:25", 1), "")
	checkLoginStatus(t, c, StatusUp)
}

func TestHarnessLoginOutageFileRejectsMissingEvidence(t *testing.T) {
	for _, record := range []string{"null", "broken", `[{"machine_id":"m_a","harness":"codex"}]`} {
		path := writeFixture(t, "open.json", record)
		_, err := LoadConfig(writeFixture(t, "config.yaml", fmt.Sprintf(`
llm_bridge_url: "http://localhost"
services:
  - name: logins
    type: http
    llm_bridge_route: /machines/harness-login-problems
    harness_login_outages_file: "%s"
`, path)))
		if err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("got %v, want an error naming %s", err, path)
		}
	}
}
