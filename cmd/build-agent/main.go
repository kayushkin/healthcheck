// Command build-agent asks an agent whether something is worth a release, and
// keeps what it answered.
//
//	build-agent ask -tree DIR -commit SHA -run ID   deploy-gate asks; exit 3 means hold
//	build-agent answer N go|hold -because "why"     the agent answers; a hold adds
//	                                                -wait-for "what" when it will deploy later
//	build-agent deploy REPO -because "why"          the agent puts live what it held
//	build-agent watch                               for a schedule: merges, previews, open holds
//	build-agent list [-last N] [-markdown]          what it decided
//	build-agent show N                              one decision, whole
//	build-agent mark N right|wrong [-note "why"]    what a person made of it
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kayushkin/healthcheck/internal/buildagent"
)

const usage = `usage: build-agent ask -tree DIR -commit SHA -run ID | answer N go|hold -because "why" [-wait-for "what"] | deploy REPO -because "why" | watch | list [-last N] [-markdown] | show N | mark N right|wrong [-note "why"]`

// permitVariable names the decision by which the agent deploys by itself.
const permitVariable = "BUILD_AGENT_DECISION"

var errHeld = errors.New("held")

func main() {
	err := run(os.Args[1:], os.Stdout)
	if errors.Is(err, errHeld) {
		os.Exit(3)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "build-agent:", err)
		os.Exit(1)
	}
}

func run(arguments []string, out io.Writer) error {
	if len(arguments) == 0 {
		return errors.New(usage)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	command, rest := arguments[0], arguments[1:]
	settingsFile := filepath.Join(home, ".config/build-agent/settings.json")
	settings, err := buildagent.LoadSettings(settingsFile, home)
	if command == "ask" && errors.Is(err, fs.ErrNotExist) {
		return nil // this host has no build agent
	}
	if err != nil {
		return err
	}
	agent, err := buildagent.New(settings)
	if err != nil {
		return err
	}

	flags := flag.NewFlagSet("build-agent "+command, flag.ContinueOnError)
	because := flags.String("because", "", "why, in one sentence")
	switch command {
	case "ask":
		request := buildagent.DeployRequest{Session: ownSession(), Deployer: os.Getenv("AI_AGENT"), Override: os.Getenv("DEPLOY_GATE_OVERRIDE")}
		flags.StringVar(&request.Tree, "tree", "", "the clone that deploys")
		flags.StringVar(&request.Commit, "commit", "", "the commit it would put live")
		flags.StringVar(&request.RunID, "run", "", "what names this deploy run")
		if _, err := positional(flags, rest, 0); err != nil {
			return err
		}
		if permit := os.Getenv(permitVariable); permit != "" {
			if request.Permit, err = strconv.Atoi(permit); err != nil {
				return fmt.Errorf("%s: %w", permitVariable, err)
			}
		}
		return ask(agent, settings, request, out)
	case "answer":
		waitFor := flags.String("wait-for", "", "what has to happen before the agent puts it live")
		names, err := positional(flags, rest, 2)
		if err != nil {
			return err
		}
		id, err := strconv.Atoi(names[0])
		if err != nil {
			return err
		}
		decision, err := agent.Answer(id, names[1], *because, *waitFor, ownSession())
		if err != nil {
			return err
		}
		if decision.AnsweredBy == buildagent.ByNobody {
			fmt.Fprintf(out, "decision %d: too late, the deploy went ahead. Your answer is in the log.\n", id)
			return nil
		}
		fmt.Fprintf(out, "decision %d: %s\n", id, decision.Answer)
		return nil
	case "deploy":
		names, err := positional(flags, rest, 1)
		if err != nil {
			return err
		}
		permit, repo, err := agent.Permit(names[0], *because, ownSession())
		if err != nil {
			return err
		}
		deploy := exec.Command(filepath.Join(home, "bin/deploy-gate"), "detach", filepath.Join(settings.Directory, "deploy-"+repo.Name+".log"),
			"--", "bash", "-c", "git pull --ff-only && exec ./deploy.sh")
		deploy.Dir = repo.Tree
		deploy.Env = append(os.Environ(), fmt.Sprintf("%s=%d", permitVariable, permit.ID))
		deploy.Stdout, deploy.Stderr = out, os.Stderr
		return deploy.Run()
	case "watch":
		if _, err := positional(flags, rest, 0); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		did, err := agent.Watch(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, did)
		return nil
	case "list":
		last := flags.Int("last", 20, "how many, the newest first")
		markdown := flags.Bool("markdown", false, "as a markdown table")
		if _, err := positional(flags, rest, 0); err != nil {
			return err
		}
		decisions, err := agent.Decisions()
		if err != nil {
			return err
		}
		zone, err := time.LoadLocation(settings.TimeZone)
		if err != nil {
			return err
		}
		list(out, decisions, *last, *markdown, zone)
		return nil
	case "show", "mark":
		count := map[string]int{"show": 1, "mark": 2}[command]
		note := flags.String("note", "", "what the person said")
		names, err := positional(flags, rest, count)
		if err != nil {
			return err
		}
		id, err := strconv.Atoi(names[0])
		if err != nil {
			return err
		}
		if command == "mark" {
			if _, err := agent.Mark(id, names[1], *note); err != nil {
				return err
			}
			fmt.Fprintf(out, "decision %d: %s\n", id, names[1])
			return nil
		}
		decisions, err := agent.Decisions()
		if err != nil {
			return err
		}
		for _, decision := range decisions {
			if decision.ID == id {
				encoder := json.NewEncoder(out)
				encoder.SetIndent("", "  ")
				encoder.SetEscapeHTML(false)
				return encoder.Encode(decision)
			}
		}
		return fmt.Errorf("there is no decision %d", id)
	}
	return errors.New(usage)
}

// positional parses flags that may stand before or after the words, and wants
// exactly this many words.
func positional(flags *flag.FlagSet, arguments []string, count int) ([]string, error) {
	var words []string
	for {
		if err := flags.Parse(arguments); err != nil {
			return nil, err
		}
		if flags.NArg() == 0 {
			break
		}
		words = append(words, flags.Arg(0))
		arguments = flags.Args()[1:]
	}
	if len(words) != count {
		return nil, errors.New(usage)
	}
	return words, nil
}

func ask(agent *buildagent.Agent, settings buildagent.Settings, request buildagent.DeployRequest, out io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(settings.AnswerWithin)+2*time.Minute)
	defer cancel()
	decision, err := agent.AskDeploy(ctx, request)
	if err != nil || decision == nil {
		return err
	}
	if decision.Answer == buildagent.Go {
		fmt.Fprintf(out, "build-agent: go (decision %d, by %s): %s\n", decision.ID, decision.AnsweredBy, decision.Because)
		return nil
	}
	repoID := 0
	for _, repo := range settings.Repos {
		if repo.Name == decision.Repo {
			repoID = repo.RepoStoreID
		}
	}
	later := "They go out with the next deploy that is worth one."
	if decision.WaitFor != "" {
		later = "The build agent puts them live itself, with everything that landed by then, once this has happened: " + decision.WaitFor
	}
	fmt.Fprintf(out, `build-agent: NOT NOW (decision %d): %s
build-agent: nothing is lost. The commits are on the main branch. %s
build-agent: so go on, and do not ask again for the same commits. If the person wants it live now, offer them: bridge-button "Put %s live now" --deploy %d
`, decision.ID, decision.Because, later, decision.Repo, repoID)
	return errHeld
}

var sessionInAddress = regexp.MustCompile(`/sessions/([^/]+)/actions$`)

// ownSession is the chat this runs in: the bridge names it in the environment
// of the chats on its own machine, and elsewhere only in the address of its
// buttons.
func ownSession() string {
	if id := os.Getenv("LLM_BRIDGE_SESSION_ID"); id != "" {
		return id
	}
	if found := sessionInAddress.FindStringSubmatch(os.Getenv("LLM_BRIDGE_SESSION_ACTIONS_URL")); found != nil {
		return found[1]
	}
	return ""
}

func list(out io.Writer, decisions []buildagent.Decision, last int, markdown bool, zone *time.Location) {
	if len(decisions) == 0 {
		fmt.Fprintln(out, "No decisions yet.")
		return
	}
	if markdown {
		fmt.Fprint(out, "| | When | What | Decision | Why |\n|---|---|---|---|---|\n")
	}
	for i := len(decisions) - 1; i >= 0 && i >= len(decisions)-last; i-- {
		decision := decisions[i]
		answer := decision.Answer
		if answer == "" {
			answer = "no answer yet"
		}
		if decision.WaitFor != "" {
			answer += ", waiting for: " + strings.ReplaceAll(decision.WaitFor, "|", "/")
		}
		if decision.LogOnly {
			answer += " (log only)"
		}
		if decision.AnsweredBy != "" && decision.AnsweredBy != buildagent.ByAgent {
			answer += ", by " + decision.AnsweredBy
		}
		if decision.Verdict != "" {
			answer += ", marked " + decision.Verdict
		}
		format := "%d  %s  %s %s  %s: %s\n"
		if markdown {
			format = "| %d | %s | %s %s | %s | %s |\n"
		}
		fmt.Fprintf(out, format, decision.ID, decision.AskedAt.In(zone).Format("Jan 2, 3:04 pm"), decision.Step, decision.About, answer, strings.ReplaceAll(decision.Because, "|", "/"))
	}
}
