package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/kayushkin/healthcheck/checker"
)

// The route is public, so its body must carry exactly these keys.
func TestDeepHealthAnswers503WithOnlyTheThreeFields(t *testing.T) {
	cfg := &checker.Config{
		CheckInterval:  time.Minute,
		AlertThreshold: 3,
		Services:       []checker.ServiceConfig{{Name: "bridge-unit", Type: "systemd", Unit: "bridge"}},
		Resources:      []checker.ResourceConfig{{Name: "memory", Type: "memory", Threshold: 90}},
		MachineHealth:  &checker.MachineHealthConfig{},
		DeepHealth:     &checker.DeepHealthConfig{BridgeServiceCheck: "bridge-unit"},
	}
	handler := New(checker.New(cfg), "127.0.0.1:0").Handler()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/deep-health", nil))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Errorf("no pass has run yet: want 503, got %d", recorder.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for key := range body {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) != 3 || keys[0] != "checked_at" || keys[1] != "failing" || keys[2] != "ok" {
		t.Errorf("want exactly checked_at, failing, ok; got %v", keys)
	}
	if body["ok"] != false || body["checked_at"] != nil {
		t.Errorf("want ok false and checked_at null, got %v", body)
	}

	post := httptest.NewRecorder()
	handler.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/api/deep-health", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: want 405, got %d", post.Code)
	}
}

func TestDeepHealthIsNotServedUnlessConfigured(t *testing.T) {
	handler := New(checker.New(&checker.Config{CheckInterval: time.Minute}), "127.0.0.1:0").Handler()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/deep-health", nil))
	if recorder.Code != http.StatusNotFound {
		t.Errorf("want 404 without deep_health, got %d", recorder.Code)
	}
}
