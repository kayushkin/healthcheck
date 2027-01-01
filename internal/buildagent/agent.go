package buildagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Agent asks the questions and keeps the answers.
type Agent struct {
	Settings Settings
	Now      func() time.Time
	// LookEvery is how often a waiting deploy looks for its answer.
	LookEvery time.Duration

	bridge    *bridge
	decisions decisions
}

// New works by these settings.
func New(settings Settings) (*Agent, error) {
	bridge, err := newBridge(settings)
	if err != nil {
		return nil, err
	}
	return &Agent{
		Settings: settings, Now: time.Now, LookEvery: time.Second,
		bridge: bridge, decisions: decisions{filepath.Join(settings.Directory, "decisions")},
	}, nil
}

// DeployRequest is a deploy that is about to build.
type DeployRequest struct {
	Tree     string
	Commit   string
	RunID    string // the same for every question of one deploy run
	Session  string // the chat it was started from, when that is known
	Deployer string // AI_AGENT: a pressed button says who pressed it
	Override string // DEPLOY_GATE_OVERRIDE
	Permit   int    // the decision by which the agent deploys by itself
}

// AskDeploy says whether the deploy goes ahead. The decision is nil for a repo
// the agent does not decide about.
func (a *Agent) AskDeploy(ctx context.Context, request DeployRequest) (*Decision, error) {
	repo, decides := a.Settings.repoAt(request.Tree)
	if !decides {
		return nil, nil
	}
	all, err := a.decisions.all()
	if err != nil {
		return nil, err
	}
	// A deploy that commits its own build output checks twice.
	for _, earlier := range all {
		if earlier.Step == Deploy && earlier.Answer == Go && request.RunID != "" && earlier.RunID == request.RunID {
			return &earlier, nil
		}
	}
	if request.Permit != 0 {
		permitted, err := a.decisions.change(request.Permit, func(permit *Decision) error {
			if permit.Step != Deploy || permit.Repo != repo.Name || permit.Answer != Go || permit.AnsweredBy != ByAgent || permit.RunID != "" {
				return fmt.Errorf("decision %d does not permit this deploy", permit.ID)
			}
			permit.RunID, permit.Commit = request.RunID, request.Commit
			return nil
		})
		if err != nil {
			return nil, err
		}
		return &permitted, nil
	}

	live, err := a.bridge.liveCommit(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("read what is live: %w", err)
	}
	waiting, err := a.commits(ctx, repo, live, request.Commit)
	if err != nil {
		return nil, err
	}
	decision := Decision{Step: Deploy, Repo: repo.Name, About: short(request.Commit), Commit: request.Commit, RunID: request.RunID, AskedAt: a.Now()}
	decision.Question = deployQuestion(repo, live, waiting, request, openHolds(all), a.Settings)
	switch {
	case strings.HasPrefix(request.Deployer, "chat button ") && strings.Contains(request.Deployer, " confirmed by "):
		decision.Answer, decision.AnsweredBy, decision.Because = Go, ByButton, "a person pressed the button"
	case strings.TrimSpace(request.Override) != "":
		decision.Answer, decision.AnsweredBy, decision.Because = Go, ByOverride, oneLine(request.Override)
	}
	if decision.Answer != "" {
		decision.AnsweredAt = decision.AskedAt
		return &decision, a.decisions.add(&decision)
	}
	if err := a.decisions.add(&decision); err != nil {
		return nil, err
	}

	if err := a.tell(ctx, deciding, fmt.Sprintf("build-agent: decision %d, a deploy is waiting for you.\n\n%s", decision.ID, decision.Question)); err != nil {
		return a.nobodyAnswered(decision.ID, "it could not be asked: "+err.Error())
	}
	for deadline := a.Now().Add(time.Duration(a.Settings.AnswerWithin)); a.Now().Before(deadline) && ctx.Err() == nil; time.Sleep(a.LookEvery) {
		answered, err := a.decisions.get(decision.ID)
		if err != nil {
			return nil, err
		}
		if answered.Answer != "" {
			return &answered, nil
		}
	}
	return a.nobodyAnswered(decision.ID, "it did not answer within "+time.Duration(a.Settings.AnswerWithin).String())
}

// nobodyAnswered lets the deploy go ahead, unless the answer came just now.
func (a *Agent) nobodyAnswered(id int, because string) (*Decision, error) {
	decision, err := a.decisions.change(id, func(decision *Decision) error {
		if decision.Answer == "" {
			decision.Answer, decision.AnsweredBy, decision.Because, decision.AnsweredAt = Go, ByNobody, oneLine(because), a.Now()
		}
		return nil
	})
	return &decision, err
}

func deployQuestion(repo Repo, live string, waiting []string, request DeployRequest, holds []Decision, settings Settings) string {
	var text strings.Builder
	fmt.Fprintf(&text, "May %s go live at %s? It waits %s for your answer, and then goes ahead without you.\n", repo.Name, short(request.Commit), time.Duration(settings.AnswerWithin))
	if request.Session != "" {
		fmt.Fprintf(&text, "Started from the chat %s.\n", request.Session)
	} else {
		text.WriteString("The chat it was started from is not known: look for it by a branch or commit below.\n")
	}
	for _, hold := range holds {
		if hold.Repo == repo.Name {
			fmt.Fprintf(&text, "You held this repo's last deploy, decision %d on %s: %s It waits for: %s\n", hold.ID, hold.AnsweredAt.In(settings.zone).Format("Mon 15:04"), hold.Because, hold.WaitFor)
		}
	}
	switch {
	case live == "":
		text.WriteString("The ledger has no earlier deploy of it. The newest commits:\n")
	case len(waiting) == 0:
		fmt.Fprintf(&text, "%s is live already: nothing new would go out.\n", short(live))
	default:
		fmt.Fprintf(&text, "Live now is %s. These %d commits would go out, the newest first:\n", short(live), len(waiting))
	}
	for _, commit := range waiting {
		text.WriteString("- " + commit + "\n")
	}
	return text.String()
}

// mostCommits is how many a question lists one by one.
const mostCommits = 60

// commits describes each one between two, the newest first: when it was made,
// its subject, and its No-preview line, which says that nothing in it shows.
func (a *Agent) commits(ctx context.Context, repo Repo, from, to string) ([]string, error) {
	which := []string{from + ".." + to}
	if from == "" {
		which = []string{"--max-count=10", to}
	}
	out, err := git(ctx, repo.Tree, append([]string{"log", "--format=%h%x1f%ct%x1f%s%x1f%(trailers:key=No-preview,valueonly,separator=%x2C)"}, which...)...)
	if err != nil {
		return nil, err
	}
	var described []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		fields := strings.Split(line, "\x1f")
		if len(fields) != 4 {
			continue
		}
		when := unix(fields[1]).In(a.Settings.zone).Format("Mon 15:04")
		commit := fmt.Sprintf("%s, %s: %s", fields[0], when, fields[2])
		if noPreview := oneLine(fields[3]); noPreview != "" {
			commit += " (No-preview: " + noPreview + ")"
		}
		described = append(described, commit)
	}
	if more := len(described) - mostCommits; more > 0 {
		described = append(described[:mostCommits], fmt.Sprintf("and %d older ones", more))
	}
	return described, nil
}

func git(ctx context.Context, tree string, arguments ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"-C", tree}, arguments...)...)
	var problems bytes.Buffer
	command.Stderr = &problems
	out, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", arguments[0], err, oneLine(problems.String()))
	}
	return string(out), nil
}

func short(commit string) string { return commit[:min(len(commit), 9)] }

func unix(written string) time.Time {
	var seconds int64
	fmt.Sscan(written, &seconds)
	return time.Unix(seconds, 0)
}

// Answer keeps what the agent decided, and for a hold what it waits for. Only its own chat may answer: a chat
// that wants to deploy must not permit itself.
func (a *Agent) Answer(id int, answer, because, waitFor, session string) (Decision, error) {
	if answer != Go && answer != Hold {
		return Decision{}, fmt.Errorf("the answer is %q or %q", Go, Hold)
	}
	if because = oneLine(because); because == "" {
		return Decision{}, errors.New("say why, with -because")
	}
	if waitFor = oneLine(waitFor); waitFor != "" && answer != Hold {
		return Decision{}, errors.New("only a hold waits for something")
	}
	if err := a.onlyTheAgent(session); err != nil {
		return Decision{}, err
	}
	return a.decisions.change(id, func(decision *Decision) error {
		switch decision.AnsweredBy {
		case "", ByAgent:
			if decision.AnsweredBy == ByAgent && !decision.LogOnly {
				return fmt.Errorf("decision %d is answered already: %s", id, decision.Answer)
			}
			decision.Answer, decision.AnsweredBy, decision.Because, decision.WaitFor, decision.AnsweredAt = answer, ByAgent, because, waitFor, a.Now()
		case ByNobody:
			decision.LateAnswer = answer + ": " + because
		default:
			return fmt.Errorf("decision %d was answered by %s", id, decision.AnsweredBy)
		}
		return nil
	})
}

func (a *Agent) onlyTheAgent(session string) error {
	for _, its := range []task{deciding, logging} {
		own, err := a.chatOf(its)
		if err != nil {
			return err
		}
		if session != "" && session == own.SessionID {
			return nil
		}
	}
	return errors.New("only the build agent's own chats may do this; when the person wants something live now, offer them bridge-button --deploy")
}

// Permit records that the agent deploys a repo by itself, and gives the
// decision its deploy run has to name.
func (a *Agent) Permit(repoName, because, session string) (Decision, Repo, error) {
	repo, err := a.Settings.repoNamed(repoName)
	if err != nil {
		return Decision{}, Repo{}, err
	}
	if because = oneLine(because); because == "" {
		return Decision{}, Repo{}, errors.New("say why, with -because")
	}
	if err := a.onlyTheAgent(session); err != nil {
		return Decision{}, Repo{}, err
	}
	now := a.Now()
	permit := Decision{Step: Deploy, Repo: repo.Name, About: "the newest commit", AskedAt: now, Answer: Go, AnsweredBy: ByAgent, Because: because, AnsweredAt: now}
	return permit, repo, a.decisions.add(&permit)
}

// Mark keeps what a person made of a decision.
func (a *Agent) Mark(id int, verdict, note string) (Decision, error) {
	if verdict != "right" && verdict != "wrong" {
		return Decision{}, errors.New(`a decision was "right" or "wrong"`)
	}
	return a.decisions.change(id, func(decision *Decision) error {
		decision.Verdict, decision.VerdictNote = verdict, oneLine(note)
		return nil
	})
}

// Decisions gives all of them, the oldest first.
func (a *Agent) Decisions() ([]Decision, error) { return a.decisions.all() }
