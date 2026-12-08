package alerter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kayushkin/bus"
	"github.com/kayushkin/healthcheck/checker"
	"github.com/kayushkin/healthcheck/internal/bridgesession"
	"github.com/kayushkin/healthcheck/internal/discordbot"
)

type Alerter struct {
	logFile      string
	nats         *bus.Client
	llmBridgeURL string
	mu           sync.Mutex
	logger       *log.Logger
	// discord is nil unless a Discord bot token and channel are configured.
	discord *discordNotifier
}

// EnableDiscord makes status changes of the listed checks also post to the
// Discord channel through bot: one post when a check goes down, at most
// every 30 minutes per check, and one when it recovers. hostLabel names this
// host in each post; describe says why a check is down. postedOutagesFile
// keeps which outages were posted, so a restart does not post them again.
func (a *Alerter) EnableDiscord(bot *discordbot.Bot, checks []string, hostLabel string, describe func(name string) string, postedOutagesFile string) error {
	notifier, err := newDiscordNotifier(bot, checks, hostLabel, describe, postedOutagesFile)
	if err != nil {
		return err
	}
	a.discord = notifier
	return nil
}

type HealthEvent struct {
	Type      string `json:"type"`
	Service   string `json:"service"`
	OldStatus string `json:"old_status"`
	NewStatus string `json:"new_status"`
	Timestamp string `json:"timestamp"`
	Message   string `json:"message"`
}

func New(logFile, natsURL, llmBridgeURL string) (*Alerter, error) {
	a := &Alerter{
		logFile:      logFile,
		llmBridgeURL: llmBridgeURL,
	}
	if logFile != "" {
		// The log used to live in /tmp, which this host clears at boot: the
		// 2026-09-07 reboot destroyed four days of memory alerts, the only
		// record of what healthcheck had been saying while the box filled.
		// It now lives under ~/.local/state, so the directory has to exist.
		if err := os.MkdirAll(filepath.Dir(logFile), 0755); err != nil {
			return nil, fmt.Errorf("create log directory for %s: %w", logFile, err)
		}
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return nil, fmt.Errorf("open log file: %w", err)
		}
		a.logger = log.New(f, "", log.LstdFlags)
	}

	if natsURL != "" {
		client, err := bus.Connect(bus.Options{
			URL:  natsURL,
			Name: "healthcheck",
		})
		if err != nil {
			log.Printf("WARN: failed to connect to NATS (%s), alerts will be log-only: %v", natsURL, err)
		} else {
			a.nats = client
		}
	}

	return a, nil
}

func (a *Alerter) OnStatusChange(name string, oldStatus, newStatus checker.Status) {
	msg := fmt.Sprintf("[%s] %s: %s → %s", time.Now().Format(time.RFC3339), name, oldStatus, newStatus)

	a.mu.Lock()
	if a.logger != nil {
		a.logger.Println(msg)
	}
	a.mu.Unlock()

	log.Println("ALERT:", msg)

	if a.discord != nil {
		go a.discord.statusChanged(name, oldStatus, newStatus)
	}

	if a.nats != nil {
		go func() {
			err := a.nats.Publish("health.status_change", HealthEvent{
				Type:      "healthcheck.status_change",
				Service:   name,
				OldStatus: string(oldStatus),
				NewStatus: string(newStatus),
				Timestamp: time.Now().Format(time.RFC3339),
				Message:   msg,
			})
			if err != nil {
				log.Printf("Failed to publish to NATS: %v", err)
			}
		}()
	}
}

func (a *Alerter) OnPersistentAlert(name string, state checker.ResourceState) {
	msg := fmt.Sprintf("[%s] STILL DOWN: %s at %.1f%% (threshold %.1f%%) %s",
		time.Now().Format(time.RFC3339), name, state.UsagePct, state.Threshold, state.Detail)
	// The percentage alone does not say what is wrong with a battery or a
	// silent machine; the check's own sentence does.
	if state.LastError != "" {
		msg += ": " + state.LastError
	}

	a.mu.Lock()
	if a.logger != nil {
		a.logger.Println(msg)
	}
	a.mu.Unlock()

	log.Println("STILL-DOWN:", msg)

	if a.nats != nil {
		go func() {
			err := a.nats.Publish("health.persistent_alert", HealthEvent{
				Type:      "healthcheck.persistent_alert",
				Service:   name,
				OldStatus: "down",
				NewStatus: "down",
				Timestamp: time.Now().Format(time.RFC3339),
				Message:   msg,
			})
			if err != nil {
				log.Printf("Failed to publish persistent alert to NATS: %v", err)
			}
		}()
	}
}

func (a *Alerter) OnCCAgentExhausted(name string, state checker.ResourceState) {
	msg := fmt.Sprintf("[%s] CC-AGENT EXHAUSTED: %s after %d attempts (still %.1f%% / threshold %.1f%%). Manual intervention required.",
		time.Now().Format(time.RFC3339), name, state.CCAgentAttempts, state.UsagePct, state.Threshold)

	a.mu.Lock()
	if a.logger != nil {
		a.logger.Println(msg)
	}
	a.mu.Unlock()

	log.Println("CC-AGENT-EXHAUSTED:", msg)

	if a.nats != nil {
		go func() {
			err := a.nats.Publish("health.cc_agent_exhausted", HealthEvent{
				Type:      "healthcheck.cc_agent_exhausted",
				Service:   name,
				OldStatus: "down",
				NewStatus: "down",
				Timestamp: time.Now().Format(time.RFC3339),
				Message:   msg,
			})
			if err != nil {
				log.Printf("Failed to publish exhaustion alert to NATS: %v", err)
			}
		}()
	}

	if a.llmBridgeURL != "" {
		go a.createEscalationSession(name, state)
	}
}

func (a *Alerter) createEscalationSession(name string, state checker.ResourceState) {
	prompt := fmt.Sprintf(
		"AUTOMATED ESCALATION from healthcheck.\n\n"+
			"Resource: %s (%s)\n"+
			"Status: DOWN — usage %.1f%% vs threshold %.1f%%\n"+
			"Detail: %s\n"+
			"Consecutive failures: %d\n"+
			"Auto-cleanup CC agent was spawned %d times (max reached) and did not bring usage below threshold. Giving up on automated remediation.\n\n"+
			"Please investigate what is consuming %s, identify the top offenders, and take corrective action. "+
			"The prior auto-agent has already attempted the obvious cleanups (journal vacuum, cache, go clean, docker prune) — "+
			"focus on anything unusual or that requires a human decision.",
		name, state.Type, state.UsagePct, state.Threshold, state.Detail,
		state.ConsecutiveFails, state.CCAgentAttempts, state.Type,
	)

	displayName := fmt.Sprintf("[ALERT] %s auto-cleanup exhausted", name)

	// See the note in checker/resource.go: "source" is a field the bridge no
	// longer reads, and type/purpose/origin are what classify the session.
	createBody, _ := json.Marshal(map[string]any{
		"harness":      "claude_code",
		"display_name": displayName,
		"type":         "autonomous",
		"purpose":      "healthcheck",
		"origin":       "healthcheck",
		"auto_start":   true,
	})
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(a.llmBridgeURL+"/sessions", "application/json", bytes.NewReader(createBody))
	if err != nil {
		log.Printf("HEALTHCHECK-ESCALATION: create session failed: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		log.Printf("HEALTHCHECK-ESCALATION: create session returned %d: %s", resp.StatusCode, string(body))
		return
	}

	// session_id is what llm-bridge-server returns; "bridge_id" is a field that
	// exists nowhere in that server. Decoding it always yielded "", so this
	// escalation bailed out below before ever sending its prompt — creating an
	// abandoned Claude Code session, holding ~300MB, told nothing. Same defect
	// as the resource path in checker/resource.go.
	var session struct {
		SessionID   string `json:"session_id"`
		DisplayName string `json:"display_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&session); err != nil {
		log.Printf("HEALTHCHECK-ESCALATION: decode session response: %v", err)
		return
	}
	if session.SessionID == "" {
		log.Printf("HEALTHCHECK-ESCALATION: server returned no session_id; nothing to send the prompt to")
		return
	}

	sendBody, _ := json.Marshal(map[string]string{"message": prompt})
	sendResp, err := client.Post(bridgesession.SendMessageURL(a.llmBridgeURL, session.SessionID), "application/json", bytes.NewReader(sendBody))
	if err != nil {
		log.Printf("HEALTHCHECK-ESCALATION: send message to %s failed: %v", session.SessionID, err)
		return
	}
	defer sendResp.Body.Close()
	if sendResp.StatusCode >= 300 {
		body, _ := io.ReadAll(sendResp.Body)
		log.Printf("HEALTHCHECK-ESCALATION: send message returned %d: %s", sendResp.StatusCode, string(body))
		return
	}

	log.Printf("HEALTHCHECK-ESCALATION: created session %s (%q) for %s", session.SessionID, session.DisplayName, name)
}

func (a *Alerter) OnRestart(name string, success bool, err error) {
	status := "success"
	errMsg := ""
	if !success {
		status = "failed"
		if err != nil {
			errMsg = err.Error()
		}
	}
	msg := fmt.Sprintf("[%s] RESTART %s: %s %s", time.Now().Format(time.RFC3339), name, status, errMsg)

	a.mu.Lock()
	if a.logger != nil {
		a.logger.Println(msg)
	}
	a.mu.Unlock()

	log.Println("RESTART:", msg)

	if a.nats != nil {
		go func() {
			if err := a.nats.Publish("health.restart", HealthEvent{
				Type:      "healthcheck.restart",
				Service:   name,
				NewStatus: status,
				Timestamp: time.Now().Format(time.RFC3339),
				Message:   msg,
			}); err != nil {
				log.Printf("Failed to publish to NATS: %v", err)
			}
		}()
	}
}

func (a *Alerter) Close() {
	if a.nats != nil {
		a.nats.Close()
	}
}
