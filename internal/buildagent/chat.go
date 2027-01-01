package buildagent

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"
)

//go:embed instructions.md
var instructions string

// errNotFound is the bridge's 404.
var errNotFound = errors.New("not found")

// bridge calls llm-bridge-server as the settings' principal.
type bridge struct {
	url, token, principalID string
	client                  *http.Client
}

func newBridge(settings Settings) (*bridge, error) {
	text, err := os.ReadFile(settings.ServiceTokenFile)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(text), "\n") {
		if token, found := strings.CutPrefix(line, "LLMBRIDGE_SERVICE_TOKEN="); found && token != "" {
			return &bridge{strings.TrimSuffix(settings.BridgeURL, "/"), token, settings.PrincipalID, &http.Client{Timeout: 30 * time.Second}}, nil
		}
	}
	return nil, fmt.Errorf("%s holds no LLMBRIDGE_SERVICE_TOKEN", settings.ServiceTokenFile)
}

func (b *bridge) call(ctx context.Context, method, path string, body, into any) error {
	var sent io.Reader
	if body != nil {
		text, err := json.Marshal(body)
		if err != nil {
			return err
		}
		sent = bytes.NewReader(text)
	}
	request, err := http.NewRequestWithContext(ctx, method, b.url+path, sent)
	if err != nil {
		return err
	}
	request.Header.Set("X-LLM-Bridge-Service-Token", b.token)
	request.Header.Set("X-Principal-Id", b.principalID)
	request.Header.Set("Content-Type", "application/json")
	answer, err := b.client.Do(request)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	text, err := io.ReadAll(answer.Body)
	if err != nil {
		return err
	}
	if answer.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%s %s: %w", method, path, errNotFound)
	}
	if answer.StatusCode >= 300 {
		return fmt.Errorf("%s %s answered %d: %s", method, path, answer.StatusCode, text)
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(text, into)
}

// liveCommit is what the deploy ledger has as the repo's last deployment.
func (b *bridge) liveCommit(ctx context.Context, repo Repo) (string, error) {
	var deployments []struct {
		CommitSHA string `json:"commit_sha"`
	}
	if err := b.call(ctx, http.MethodGet, fmt.Sprintf("/repos/deployments?repo_id=%d&limit=1", repo.RepoStoreID), nil, &deployments); err != nil {
		return "", err
	}
	if len(deployments) == 0 {
		return "", nil
	}
	return deployments[0].CommitSHA, nil
}

// The agent works in two chats, so that a deploy never waits behind a long
// list: one answers the deploys, the other judges past merges and previews.
type task struct{ file, nameEnds string }

var (
	deciding = task{"chat.json", ""}
	logging  = task{"log-chat.json", " (log)"}
)

// chat says which chat does a task. Each week has a new one: what it read last
// week then costs nothing more. What must outlast a week is in the decisions
// and in lessons.md.
type chat struct {
	SessionID string `json:"session_id"`
	Week      string `json:"week"`
}

func (a *Agent) chatOf(its task) (chat, error) {
	var current chat
	err := readJSON(filepath.Join(a.Settings.Directory, its.file), &current)
	if errors.Is(err, os.ErrNotExist) {
		return chat{}, nil // not needed yet
	}
	return current, err
}

// tell sends a message to the chat with this task, and makes that chat when
// this week has none yet.
func (a *Agent) tell(ctx context.Context, its task, message string) error {
	sessionID, err := a.ensureChat(ctx, its)
	if err != nil {
		return err
	}
	return a.bridge.call(ctx, http.MethodPost, sessionPath(sessionID, "/send"), map[string]string{"message": message}, nil)
}

func sessionPath(sessionID, rest string) string {
	return "/sessions/" + url.PathEscape(sessionID) + rest
}

func (a *Agent) ensureChat(ctx context.Context, its task) (string, error) {
	if err := a.prepareDirectory(); err != nil {
		return "", err
	}
	unlock, err := lock(filepath.Join(a.Settings.Directory, ".chat.lock"))
	if err != nil {
		return "", err
	}
	defer unlock()

	year, number := a.Now().In(a.Settings.zone).ISOWeek()
	week := fmt.Sprintf("%d-W%02d", year, number)
	spent, usable, last := 0.0, "", ""
	for _, each := range []task{deciding, logging} {
		current, err := a.chatOf(each)
		if err != nil {
			return "", err
		}
		if current.SessionID == "" {
			continue
		}
		if current.Week != week {
			if each == its {
				last = current.SessionID
			}
			continue
		}
		var session struct {
			SpendUSD float64 `json:"spend_usd"`
		}
		err = a.bridge.call(ctx, http.MethodGet, sessionPath(current.SessionID, ""), nil, &session)
		if errors.Is(err, errNotFound) {
			continue // deleted by hand: the week goes on in a new one
		}
		if err != nil {
			return "", err
		}
		spent += session.SpendUSD
		if each == its {
			usable = current.SessionID
		}
	}
	if spent >= a.Settings.WeeklyLimitUSD {
		return "", fmt.Errorf("the build agent has spent this week's $%.0f", a.Settings.WeeklyLimitUSD)
	}
	if usable != "" {
		return usable, nil
	}
	if last != "" {
		err := a.bridge.call(ctx, http.MethodPut, sessionPath(last, "/folder"), map[string]string{"folder": "Archive"}, nil)
		if err != nil && !errors.Is(err, errNotFound) {
			return "", fmt.Errorf("archive last week's chat: %w", err)
		}
	}

	name := a.Settings.ChatName + its.nameEnds
	var made struct {
		SessionID string `json:"session_id"`
	}
	if err := a.bridge.call(ctx, http.MethodPost, "/sessions", map[string]any{
		"harness": "claude_code", "instance_id": a.Settings.InstanceID, "principal_id": a.Settings.PrincipalID,
		"display_name": name, "working_dir": a.Settings.Directory,
		"type": "interactive", "purpose": "chat", "origin": "build-agent",
		"harness_config": map[string]string{"model": a.Settings.Model, "effort": a.Settings.Effort},
	}, &made); err != nil {
		return "", fmt.Errorf("make the build agent's chat: %w", err)
	}
	if made.SessionID == "" {
		return "", errors.New("make the build agent's chat: the bridge gave no session_id")
	}
	if err := writeJSON(filepath.Join(a.Settings.Directory, its.file), chat{made.SessionID, week}); err != nil {
		return "", err
	}
	// Set apart from the name above, which the bridge may replace by its own.
	if err := a.bridge.call(ctx, http.MethodPost, sessionPath(made.SessionID, "/rename"), map[string]string{"display_name": name}, nil); err != nil {
		return "", err
	}
	if err := a.bridge.call(ctx, http.MethodPost, sessionPath(made.SessionID, "/config"), map[string]float64{"max_budget": a.Settings.WeeklyLimitUSD}, nil); err != nil {
		return "", err
	}
	return made.SessionID, nil
}

// contextWindow is when the chat is summarized: each answer rereads all of it.
const contextWindow = "150000"

// prepareDirectory writes what the chat reads when it starts.
func (a *Agent) prepareDirectory() error {
	if err := os.MkdirAll(filepath.Join(a.Settings.Directory, ".claude"), 0o755); err != nil {
		return err
	}
	var rendered bytes.Buffer
	if err := template.Must(template.New("instructions").Parse(instructions)).Execute(&rendered, a.Settings); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(a.Settings.Directory, "CLAUDE.md"), rendered.Bytes()); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(a.Settings.Directory, ".claude", "settings.json"),
		map[string]any{"env": map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": contextWindow}}); err != nil {
		return err
	}
	lessons := filepath.Join(a.Settings.Directory, "lessons.md")
	if _, err := os.Stat(lessons); errors.Is(err, os.ErrNotExist) {
		return writeFile(lessons, []byte("None yet.\n"))
	}
	return nil
}
