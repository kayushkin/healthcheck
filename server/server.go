package server

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/kayushkin/healthcheck/checker"
)

type Server struct {
	checker    *checker.Checker
	addr       string
	onEscalate func(name string, state checker.ResourceState)
}

type StatusResponse struct {
	Timestamp string                  `json:"timestamp"`
	Services  []checker.ServiceState  `json:"services"`
	Resources []checker.ResourceState `json:"resources"`
	Versions  []checker.VersionState  `json:"versions"`
}

func New(c *checker.Checker, addr string) *Server {
	return &Server{checker: c, addr: addr}
}

func (s *Server) OnEscalate(fn func(name string, state checker.ResourceState)) {
	s.onEscalate = fn
}

// Handler returns the routes, for Run and for tests.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/check/", s.handleCheck)
	mux.HandleFunc("/api/escalate/", s.handleEscalate)
	if s.checker.DeepHealthEnabled() {
		mux.HandleFunc("/api/deep-health", s.handleDeepHealth)
	}
	return mux
}

func (s *Server) Run() error {
	log.Printf("Status API listening on %s", s.addr)
	return http.ListenAndServe(s.addr, s.Handler())
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	resp := StatusResponse{
		Timestamp: time.Now().Format(time.RFC3339),
		Services:  s.checker.GetStates(),
		Resources: s.checker.GetResourceStates(),
		Versions:  s.checker.CheckVersions(),
	}

	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleDeepHealth answers 200 when the host is healthy and 503 when not,
// with the same body either way. This route is published to the internet,
// so the body holds only ok, checked_at and fixed failing codes.
func (s *Server) handleDeepHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	health := s.checker.DeepHealth()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !health.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	if err := json.NewEncoder(w).Encode(health); err != nil {
		log.Printf("deep-health: write answer: %v", err)
	}
}

func (s *Server) handleEscalate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(map[string]string{"error": "POST required"})
		return
	}
	if s.onEscalate == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"error": "escalation not configured (llm_bridge_url missing)"})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/escalate/")
	if name == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "resource name required: /api/escalate/{name}"})
		return
	}
	state, ok := s.checker.GetResourceState(name)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "unknown resource: " + name})
		return
	}
	go s.onEscalate(name, state)
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"status": "escalation queued", "resource": name})
}

func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(map[string]string{"error": "POST required"})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/check/")
	if name == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "resource name required: /api/check/{name}"})
		return
	}
	state, ok := s.checker.RunResourceCheck(name)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "unknown resource: " + name})
		return
	}
	if state.Status == checker.StatusDown {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(state)
}
