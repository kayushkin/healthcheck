package buildagent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// What a decision is about, and what it can say.
const (
	Deploy  = "deploy"
	Merge   = "merge"
	Preview = "preview"

	Go   = "go"
	Hold = "hold"
)

// Who answered, when it was not the agent.
const (
	ByAgent    = "the build agent"
	ByButton   = "a person's button"
	ByOverride = "DEPLOY_GATE_OVERRIDE"
	ByNobody   = "nobody"
)

// Decision is one question and its answer.
type Decision struct {
	ID       int       `json:"id"`
	Step     string    `json:"step"`
	Repo     string    `json:"repo"`
	About    string    `json:"about"` // the branch, the tree or the commit, in a few words
	Commit   string    `json:"commit"`
	LogOnly  bool      `json:"log_only"` // the answer stops nothing
	Question string    `json:"question"`
	RunID    string    `json:"run_id,omitempty"` // the deploy run that asked
	AskedAt  time.Time `json:"asked_at"`

	Answer     string    `json:"answer,omitempty"`
	AnsweredBy string    `json:"answered_by,omitempty"`
	Because    string    `json:"because,omitempty"`
	AnsweredAt time.Time `json:"answered_at,omitzero"`
	// WaitFor is what a held deploy waits for: the agent puts it live then. A
	// hold that waits for nothing goes out with the next deploy.
	WaitFor    string `json:"wait_for,omitempty"`
	LateAnswer string `json:"late_answer,omitempty"` // what the agent said after the deploy had gone ahead

	// What a person made of it.
	Verdict     string `json:"verdict,omitempty"` // right or wrong
	VerdictNote string `json:"verdict_note,omitempty"`
}

// decisions keeps each in a file of its own, named by its number.
type decisions struct{ folder string }

func (d decisions) path(id int) string {
	return filepath.Join(d.folder, fmt.Sprintf("%06d.json", id))
}

// locked runs change while no other process writes here.
func (d decisions) locked(change func() error) error {
	if err := os.MkdirAll(d.folder, 0o755); err != nil {
		return err
	}
	unlock, err := lock(filepath.Join(d.folder, ".lock"))
	if err != nil {
		return err
	}
	defer unlock()
	return change()
}

func lock(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}

func (d decisions) all() ([]Decision, error) {
	paths, err := filepath.Glob(filepath.Join(d.folder, "[0-9]*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var all []Decision
	for _, path := range paths {
		var decision Decision
		if err := readJSON(path, &decision); err != nil {
			return nil, err
		}
		all = append(all, decision)
	}
	return all, nil
}

func (d decisions) get(id int) (Decision, error) {
	var decision Decision
	err := readJSON(d.path(id), &decision)
	if errors.Is(err, os.ErrNotExist) {
		return decision, fmt.Errorf("there is no decision %d", id)
	}
	return decision, err
}

// add gives the decision the next number.
func (d decisions) add(decision *Decision) error {
	return d.locked(func() error {
		all, err := d.all()
		if err != nil {
			return err
		}
		decision.ID = 1
		if len(all) > 0 {
			decision.ID = all[len(all)-1].ID + 1
		}
		return writeJSON(d.path(decision.ID), decision)
	})
}

func (d decisions) change(id int, change func(*Decision) error) (Decision, error) {
	var decision Decision
	err := d.locked(func() error {
		var err error
		if decision, err = d.get(id); err != nil {
			return err
		}
		if err := change(&decision); err != nil {
			return err
		}
		return writeJSON(d.path(id), decision)
	})
	return decision, err
}

// openHolds are the deploys that wait for something, with nothing put live
// since, one per repo.
func openHolds(all []Decision) []Decision {
	last := map[string]Decision{}
	for _, decision := range all {
		if decision.Step == Deploy && decision.Answer != "" {
			last[decision.Repo] = decision
		}
	}
	var open []Decision
	for _, decision := range last {
		if decision.Answer == Hold && decision.WaitFor != "" {
			open = append(open, decision)
		}
	}
	sort.Slice(open, func(i, j int) bool { return open[i].ID < open[j].ID })
	return open
}

func readJSON(path string, into any) error {
	text, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(text, into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, value any) error {
	text, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(text, '\n'))
}

// writeFile replaces the file in one step, so nobody reads half of it.
func writeFile(path string, text []byte) error {
	if err := os.WriteFile(path+".new", text, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

func oneLine(text string) string { return strings.Join(strings.Fields(text), " ") }
