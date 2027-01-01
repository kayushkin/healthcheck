package buildagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeBridge is llm-bridge-server as far as the agent calls it. onSend plays
// the agent: it runs when a message reaches the chat.
type fakeBridge struct {
	live     string
	spend    float64
	sessions int
	archived []string
	messages []string
	onSend   func(message string)
	broken   bool
}

func (f *fakeBridge) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Header.Get("X-LLM-Bridge-Service-Token") != "secret" || request.Header.Get("X-Principal-Id") != "principal_000001" {
		http.Error(writer, "who are you", http.StatusUnauthorized)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(request.Body).Decode(&body)
	id := strings.Split(strings.TrimPrefix(request.URL.Path, "/sessions/"), "/")[0]
	switch {
	case request.URL.Path == "/repos/deployments":
		fmt.Fprintf(writer, `[{"commit_sha":%q}]`, f.live)
	case f.broken:
		http.Error(writer, "restarting", http.StatusBadGateway)
	case request.URL.Path == "/sessions":
		f.sessions++
		fmt.Fprintf(writer, `{"session_id":"br_%d"}`, f.sessions)
	case request.Method == http.MethodGet && id != "br_0":
		fmt.Fprintf(writer, `{"session_id":%q,"spend_usd":%f}`, id, f.spend)
	case strings.HasSuffix(request.URL.Path, "/folder"):
		f.archived = append(f.archived, id)
		fmt.Fprint(writer, `{}`)
	case strings.HasSuffix(request.URL.Path, "/send"):
		message := body["message"].(string)
		f.messages = append(f.messages, message)
		if f.onSend != nil {
			f.onSend(message)
		}
		fmt.Fprint(writer, `{}`)
	case strings.HasSuffix(request.URL.Path, "/rename"), strings.HasSuffix(request.URL.Path, "/config"):
		fmt.Fprint(writer, `{}`)
	default:
		http.NotFound(writer, request)
	}
}

type scene struct {
	t      *testing.T
	agent  *Agent
	bridge *fakeBridge
	tree   string
	now    time.Time
}

func newScene(t *testing.T) *scene {
	t.Helper()
	home := t.TempDir()
	s := &scene{t: t, bridge: &fakeBridge{}, tree: filepath.Join(home, "game"), now: time.Date(2027, 1, 1, 20, 0, 0, 0, time.UTC)}
	server := httptest.NewServer(s.bridge)
	t.Cleanup(server.Close)

	shared := filepath.Join(home, "shared.git")
	s.run(home, "init", "-q", "--bare", "-b", "main", shared)
	s.run(home, "clone", "-q", shared, s.tree)
	s.bridge.live = s.commit("First")

	settings := fmt.Sprintf(`{"bridge_url":%q,"service_token_file":"~/token.env","principal_id":"principal_000001","instance_id":"local",
		"model":"a-model","effort":"medium","chat_name":"Build agent","weekly_limit_usd":50,"time_zone":"America/Los_Angeles",
		"directory":"~/agent","answer_within":"40ms","log_every":"2h",
		"repos":[{"name":"game","repo_store_id":7,"tree":"~/game","guidance":["~/looks.md"],"merge_log":"refs/merge-queue/log"}]}`, server.URL)
	write(t, filepath.Join(home, "settings.json"), settings)
	write(t, filepath.Join(home, "token.env"), "OTHER=1\nLLMBRIDGE_SERVICE_TOKEN=secret\n")
	loaded, err := LoadSettings(filepath.Join(home, "settings.json"), home)
	if err != nil {
		t.Fatal(err)
	}
	if s.agent, err = New(loaded); err != nil {
		t.Fatal(err)
	}
	s.agent.LookEvery = time.Millisecond
	started := time.Now()
	s.agent.Now = func() time.Time { return s.now.Add(time.Since(started)) }
	return s
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *scene) run(folder string, arguments ...string) string {
	s.t.Helper()
	command := exec.Command("git", arguments...)
	command.Dir = folder
	at := fmt.Sprintf("%d +0000", s.now.Unix())
	command.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com", "GIT_AUTHOR_DATE="+at, "GIT_COMMITTER_DATE="+at, "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := command.CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %v: %v: %s", arguments, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (s *scene) commit(message string) string {
	s.run(s.tree, "commit", "-q", "--allow-empty", "-m", message)
	s.run(s.tree, "push", "-q", "origin", "main")
	return s.run(s.tree, "rev-parse", "HEAD")
}

// answers plays an agent that always says this.
func (s *scene) answers(answer, because string) {
	waitFor := ""
	if answer == Hold {
		waitFor = "their word"
	}
	s.bridge.onSend = func(string) {
		all, _ := s.agent.Decisions()
		own, _ := s.agent.chatOf(deciding)
		if _, err := s.agent.Answer(all[len(all)-1].ID, answer, because, waitFor, own.SessionID); err != nil {
			s.t.Errorf("answer: %v", err)
		}
	}
}

func (s *scene) ask(request DeployRequest) *Decision {
	s.t.Helper()
	if request.Tree == "" {
		request.Tree = s.tree
	}
	if request.Commit == "" {
		request.Commit = s.run(s.tree, "rev-parse", "HEAD")
	}
	decision, err := s.agent.AskDeploy(context.Background(), request)
	if err != nil {
		s.t.Fatal(err)
	}
	return decision
}

func TestTheAgentDecidesADeploy(t *testing.T) {
	s := newScene(t)
	s.commit("Three new towers\n\nNo-preview: nothing links to them")
	s.answers(Hold, "they are still choosing between the towers")
	decision := s.ask(DeployRequest{RunID: "one", Session: "br_asker"})
	if decision.Answer != Hold || decision.AnsweredBy != ByAgent || decision.Because != "they are still choosing between the towers" {
		t.Fatalf("decision = %+v", decision)
	}
	for _, wanted := range []string{"decision 1", "br_asker", "These 1 commits", "Three new towers", "No-preview: nothing links to them"} {
		if !strings.Contains(s.bridge.messages[0], wanted) {
			t.Errorf("the question lacks %q:\n%s", wanted, s.bridge.messages[0])
		}
	}
	s.answers(Go, "they picked the second")
	if again := s.ask(DeployRequest{RunID: "two"}); again.Answer != Go {
		t.Fatalf("decision = %+v", again)
	}
	if !strings.Contains(s.bridge.messages[1], "You held this repo's last deploy, decision 1") {
		t.Errorf("the second question does not name the hold:\n%s", s.bridge.messages[1])
	}
	if s.bridge.sessions != 1 {
		t.Errorf("%d chats were made, want one", s.bridge.sessions)
	}
}

func TestOneDeployRunIsAskedAboutOnce(t *testing.T) {
	s := newScene(t)
	s.answers(Go, "a repair")
	first, second := s.ask(DeployRequest{RunID: "one"}), s.ask(DeployRequest{RunID: "one"})
	if first.ID != second.ID || len(s.bridge.messages) != 1 {
		t.Fatalf("decisions %d and %d, %d messages", first.ID, second.ID, len(s.bridge.messages))
	}
}

func TestWhatGoesAheadWithoutTheAgent(t *testing.T) {
	for name, test := range map[string]struct {
		request DeployRequest
		by      string
	}{
		"a pressed button": {DeployRequest{Deployer: "chat button session_action_000001 confirmed by someone"}, ByButton},
		"an emergency":     {DeployRequest{Override: "the site is down"}, ByOverride},
	} {
		s := newScene(t)
		if decision := s.ask(test.request); decision.Answer != Go || decision.AnsweredBy != test.by || len(s.bridge.messages) != 0 {
			t.Errorf("%s: decision %+v after %d messages", name, decision, len(s.bridge.messages))
		}
	}
	s := newScene(t)
	if decision := s.ask(DeployRequest{Tree: "/some/other/repo", Commit: "abc"}); decision != nil {
		t.Errorf("another repo: decision %+v", decision)
	}
}

func TestAnAgentThatDoesNotAnswerStopsNothing(t *testing.T) {
	for name, break_ := range map[string]func(*scene){
		"silent":    func(*scene) {},
		"no bridge": func(s *scene) { s.bridge.broken = true },
		"no money":  func(s *scene) { s.answers(Go, "a repair"); s.ask(DeployRequest{RunID: "zero"}); s.bridge.spend = 50 },
	} {
		s := newScene(t)
		break_(s)
		decision := s.ask(DeployRequest{RunID: "one"})
		if decision.Answer != Go || decision.AnsweredBy != ByNobody || decision.Because == "" {
			t.Errorf("%s: decision %+v", name, decision)
		}
	}

	s := newScene(t)
	late := s.ask(DeployRequest{RunID: "one"})
	own, _ := s.agent.chatOf(deciding)
	kept, err := s.agent.Answer(late.ID, Hold, "still choosing", "", own.SessionID)
	if err != nil || kept.Answer != Go || kept.LateAnswer != "hold: still choosing" {
		t.Errorf("a late answer: %+v, %v", kept, err)
	}
}

func TestOnlyTheAgentAnswers(t *testing.T) {
	s := newScene(t)
	s.bridge.onSend = func(string) {
		for _, session := range []string{"", "br_asker"} {
			if _, err := s.agent.Answer(1, Go, "I want to", "", session); err == nil {
				t.Errorf("the chat %q answered its own question", session)
			}
			if _, _, err := s.agent.Permit("game", "I want to", session); err == nil {
				t.Errorf("the chat %q permitted itself a deploy", session)
			}
		}
	}
	s.ask(DeployRequest{Session: "br_asker"})
}

func TestTheAgentDeploysWhatItHeld(t *testing.T) {
	s := newScene(t)
	s.answers(Hold, "the rest lands within the hour")
	s.ask(DeployRequest{RunID: "one"})
	all, _ := s.agent.Decisions()
	if len(openHolds(all)) != 1 {
		t.Fatal("the hold is not open")
	}
	own, _ := s.agent.chatOf(deciding)
	permit, repo, err := s.agent.Permit("game", "the rest landed", own.SessionID)
	if err != nil || repo.Tree != s.tree {
		t.Fatal(repo, err)
	}
	asked := len(s.bridge.messages)
	if decision := s.ask(DeployRequest{RunID: "two", Permit: permit.ID}); decision.Answer != Go || len(s.bridge.messages) != asked {
		t.Fatalf("decision = %+v", decision)
	}
	if _, err := s.agent.AskDeploy(context.Background(), DeployRequest{Tree: s.tree, Commit: "abc", RunID: "three", Permit: permit.ID}); err == nil {
		t.Error("one permit let two deploys through")
	}
	all, _ = s.agent.Decisions()
	if len(openHolds(all)) != 0 {
		t.Error("the hold is still open")
	}
}

func TestEachWeekHasItsOwnChat(t *testing.T) {
	s := newScene(t)
	s.answers(Go, "a repair")
	s.ask(DeployRequest{RunID: "one"})
	s.bridge.spend = 50
	s.now = s.now.AddDate(0, 0, 7)
	if decision := s.ask(DeployRequest{RunID: "two"}); decision.AnsweredBy != ByAgent {
		t.Fatalf("decision = %+v", decision)
	}
	if s.bridge.sessions != 2 || len(s.bridge.archived) != 1 || s.bridge.archived[0] != "br_1" {
		t.Errorf("%d chats, archived %v", s.bridge.sessions, s.bridge.archived)
	}
	written, err := os.ReadFile(filepath.Join(s.agent.Settings.Directory, "CLAUDE.md"))
	if err != nil || !strings.Contains(string(written), "looks.md") || strings.Contains(string(written), "{{") {
		t.Errorf("instructions: %v\n%s", err, written)
	}
}

func TestWatchLogsMergesAndRemindsOfHolds(t *testing.T) {
	s := newScene(t)
	landing := func(branch, sha string) {
		tree := s.run(s.tree, "hash-object", "-t", "tree", "-w", "/dev/null")
		arguments := []string{"commit-tree", tree, "-m", "landed " + branch + " on main at " + sha[:9]}
		if before, err := exec.Command("git", "-C", s.tree, "rev-parse", "-q", "--verify", "refs/merge-queue/log").Output(); err == nil {
			arguments = append(arguments, "-p", strings.TrimSpace(string(before)))
		}
		s.run(s.tree, "push", "-q", "origin", s.run(s.tree, arguments...)+":refs/merge-queue/log")
		s.run(s.tree, "fetch", "-q", "origin", "+refs/merge-queue/log:refs/merge-queue/log")
	}
	s.now = s.now.Add(-48 * time.Hour)
	landing("old", s.commit("Long ago"))
	s.now = s.now.Add(47 * time.Hour)
	landing("towers", s.commit("Three new towers"))
	s.now = s.now.Add(time.Hour)

	did, err := s.agent.Watch(context.Background())
	if err != nil || did != "told of 0 held deploys, asked about 1 merges and previews" {
		t.Fatal(did, err)
	}
	all, _ := s.agent.Decisions()
	if len(all) != 1 || all[0].Step != Merge || all[0].About != "towers" || !all[0].LogOnly || !strings.Contains(s.bridge.messages[0], "Three new towers") || strings.Contains(s.bridge.messages[0], "Long ago") {
		t.Fatalf("logged %+v from\n%s", all, s.bridge.messages[0])
	}
	if did, err = s.agent.Watch(context.Background()); err != nil || did != "nothing to ask" {
		t.Fatal(did, err)
	}

	s.answers(Hold, "still choosing")
	s.ask(DeployRequest{RunID: "one"})
	decides, _ := s.agent.chatOf(deciding)
	logs, _ := s.agent.chatOf(logging)
	if logs.SessionID == "" || decides.SessionID == logs.SessionID {
		t.Errorf("a deploy waits behind the log: %q and %q", decides.SessionID, logs.SessionID)
	}
	if _, err := s.agent.Answer(1, Go, "a repair", "", logs.SessionID); err != nil {
		t.Error(err)
	}
	s.bridge.onSend = nil
	s.agent.Settings.Repos[0].PreviewHistory = "http://127.0.0.1:1/history.json"
	s.now = s.now.Add(3 * time.Hour)
	did, err = s.agent.Watch(context.Background())
	if err != nil || !strings.HasPrefix(did, "told of 1 held deploys, asked about 0 merges and previews; previews of game not read: ") {
		t.Fatal(did, err)
	}
	if last := s.bridge.messages[len(s.bridge.messages)-1]; !strings.Contains(last, "decision 2, game at ") {
		t.Errorf("the reminder does not name the hold:\n%s", last)
	}

	s.bridge.live = s.run(s.tree, "rev-parse", "HEAD")
	s.agent.Settings.Repos[0].PreviewHistory = ""
	s.now = s.now.Add(3 * time.Hour)
	if did, err = s.agent.Watch(context.Background()); err != nil || did != "nothing to ask" {
		t.Errorf("reminded of a hold that is live already: %s, %v", did, err)
	}
}

func TestPreviewsOfOneWorkingCopyAreOneDecision(t *testing.T) {
	s := newScene(t)
	history := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		at := s.now.Unix()
		fmt.Fprintf(writer, `[{"tree":"old","about":"x","built_at":%d},{"tree":"towers","about":"first\ntry","changed":["a","b"],"commit":"c1","built_at":%d},{"tree":"towers","about":"second try","commit":"c2","built_at":%d}]`, at-90000, at-60, at-30)
	}))
	defer history.Close()
	s.agent.Settings.Repos[0].MergeLog, s.agent.Settings.Repos[0].PreviewHistory = "", history.URL
	if did, err := s.agent.Watch(context.Background()); err != nil || did != "told of 0 held deploys, asked about 1 merges and previews" {
		t.Fatal(did, err)
	}
	all, _ := s.agent.Decisions()
	if all[0].Commit != "c2" || !strings.Contains(all[0].Question, "first try (2 files changed)") || !strings.Contains(all[0].Question, "second try") {
		t.Errorf("decision = %+v", all[0])
	}
	if _, err := s.agent.Mark(all[0].ID, "wrong", "I asked for it"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.agent.Mark(all[0].ID, "maybe", ""); err == nil {
		t.Error("a decision was marked maybe")
	}
}

func TestAHoldThatWaitsForNothingIsNotRemindedOf(t *testing.T) {
	s := newScene(t)
	s.commit("Words only")
	s.bridge.onSend = func(string) {
		own, _ := s.agent.chatOf(deciding)
		if _, err := s.agent.Answer(1, Go, "a repair", "the rest", own.SessionID); err == nil {
			t.Error("a go that waits for something was taken")
		}
		if _, err := s.agent.Answer(1, Hold, "nobody would notice it", "", own.SessionID); err != nil {
			t.Error(err)
		}
	}
	if decision := s.ask(DeployRequest{RunID: "one"}); decision.Answer != Hold {
		t.Fatalf("decision = %+v", decision)
	}
	s.agent.Settings.Repos[0].MergeLog = ""
	s.now = s.now.Add(3 * time.Hour)
	if did, err := s.agent.Watch(context.Background()); err != nil || did != "nothing to ask" {
		t.Error(did, err)
	}
}
