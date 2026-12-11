package checker

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const fakeBridgeServiceToken = "a-made-up-service-token-for-the-test"

func TestAnLLMBridgeRouteBecomesTheChecksURL(t *testing.T) {
	cfg, err := LoadConfig(writeFixture(t, "config.yaml", `
llm_bridge_url: "http://localhost:9999/"
services:
  - name: inputs
    type: http
    llm_bridge_route: /orchestrator/input-health
`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Services[0].URL, "http://localhost:9999/orchestrator/input-health"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
}

func TestAnLLMBridgeRouteThatCannotBeResolvedFailsTheLoad(t *testing.T) {
	for _, tc := range []struct{ name, config, wantError string }{
		{"no bridge url", `
services:
  - name: inputs
    type: http
    llm_bridge_route: /orchestrator/input-health
`, "needs llm_bridge_url"},
		{"url beside it", `
llm_bridge_url: "http://localhost:9999"
services:
  - name: inputs
    type: http
    url: http://localhost:9999/x
    llm_bridge_route: /orchestrator/input-health
`, "not both"},
		{"not http", `
llm_bridge_url: "http://localhost:9999"
services:
  - name: inputs
    type: command
    command: ["true"]
    llm_bridge_route: /orchestrator/input-health
`, "is for an http check"},
		{"relative", `
llm_bridge_url: "http://localhost:9999"
services:
  - name: inputs
    type: http
    llm_bridge_route: orchestrator/input-health
`, "must start with /"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadConfig(writeFixture(t, "config.yaml", tc.config))
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantError)
			}
		})
	}
}

// An LLM bridge route check sends the service token and passes only on a 2xx:
// a 401 or 403 means the check cannot see what it watches, which the plain
// http check (down only on a 5xx) would have read as healthy.
func TestAnLLMBridgeRouteCheckSendsTheTokenAndPassesOnlyOnA2xx(t *testing.T) {
	status := http.StatusOK
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-LLM-Bridge-Service-Token") != fakeBridgeServiceToken {
			http.Error(w, `{"error":{"code":"unauthorized"}}`, http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
	}))
	defer bridge.Close()
	svc := ServiceConfig{Name: "inputs", Type: "http", URL: bridge.URL + "/orchestrator/input-health", LLMBridgeRoute: "/orchestrator/input-health"}

	withToken := New(&Config{LLMBridgeServiceToken: fakeBridgeServiceToken})
	if err := withToken.checkHTTP(svc); err != nil {
		t.Fatalf("a 200 failed the check: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := withToken.checkHTTP(svc); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("a 503 = %v, want a failure naming it", err)
	}

	wrongToken := New(&Config{LLMBridgeServiceToken: "not-the-token"})
	if err := wrongToken.checkHTTP(svc); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a 401 = %v, want a failure naming it", err)
	}

	noToken := New(&Config{})
	if err := noToken.checkHTTP(svc); err == nil || !strings.Contains(err.Error(), llmBridgeServiceTokenEnvironmentVariable) {
		t.Fatalf("no token = %v, want a failure naming %s", err, llmBridgeServiceTokenEnvironmentVariable)
	}
}
