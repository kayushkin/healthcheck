// Package buildagent lets an agent decide what is put live, and log what it
// would have decided about merges and previews.
//
// The agent is a chat on llm-bridge-server, and a second one for the log. Programs do the work and ask it
// only for a judgement: is this worth a release now? Every question and answer
// is kept as a decision, so that a person can read them and say which were
// wrong. An agent that does not answer stops nothing.
package buildagent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Settings are one host's, in a file outside this repo.
// README.md has an example.
type Settings struct {
	BridgeURL        string  `json:"bridge_url"`
	ServiceTokenFile string  `json:"service_token_file"` // holds a line LLMBRIDGE_SERVICE_TOKEN=
	PrincipalID      string  `json:"principal_id"`       // whose chat it is
	InstanceID       string  `json:"instance_id"`        // the harness instance the chat runs on
	Model            string  `json:"model"`
	Effort           string  `json:"effort"`
	ChatName         string  `json:"chat_name"`
	WeeklyLimitUSD   float64 `json:"weekly_limit_usd"`
	TimeZone         string  `json:"time_zone"` // the person's: when a week begins, and the times in the log
	Directory        string  `json:"directory"` // the chat's own folder, with the decisions in it
	// AnswerWithin is how long a deploy waits for the agent before it goes ahead.
	AnswerWithin Duration `json:"answer_within"`
	// LogEvery is the least time between two lots of merges and previews to log.
	LogEvery Duration `json:"log_every"`
	Repos    []Repo   `json:"repos"`

	zone *time.Location
}

// Repo is one the agent decides about.
type Repo struct {
	Name        string   `json:"name"`
	RepoStoreID int      `json:"repo_store_id"`
	Tree        string   `json:"tree"`     // the clone its deploys run in
	Guidance    []string `json:"guidance"` // files that say what is worth a release
	// MergeLog is the ref its merge queue logs to, and PreviewHistory the
	// address of its list of previews. Without them nothing is logged.
	MergeLog       string `json:"merge_log,omitempty"`
	PreviewHistory string `json:"preview_history,omitempty"`
}

// Duration is written as "5m" in the settings.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(text []byte) error {
	var written string
	if err := json.Unmarshal(text, &written); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(written)
	*d = Duration(parsed)
	return err
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// LoadSettings reads the settings file. A leading ~/ in a path is home.
func LoadSettings(path, home string) (Settings, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return Settings{}, err
	}
	var settings Settings
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return Settings{}, fmt.Errorf("%s: %w", path, err)
	}
	atHome := func(path string) string {
		if rest, found := strings.CutPrefix(path, "~/"); found {
			return filepath.Join(home, rest)
		}
		return path
	}
	settings.ServiceTokenFile = atHome(settings.ServiceTokenFile)
	settings.Directory = atHome(settings.Directory)
	for name, value := range map[string]string{
		"bridge_url": settings.BridgeURL, "service_token_file": settings.ServiceTokenFile, "principal_id": settings.PrincipalID,
		"instance_id": settings.InstanceID, "model": settings.Model, "effort": settings.Effort, "chat_name": settings.ChatName,
		"time_zone": settings.TimeZone, "directory": settings.Directory,
	} {
		if value == "" {
			return Settings{}, fmt.Errorf("%s: %s is not set", path, name)
		}
	}
	if settings.WeeklyLimitUSD <= 0 || settings.AnswerWithin <= 0 || settings.LogEvery <= 0 {
		return Settings{}, fmt.Errorf("%s: weekly_limit_usd, answer_within and log_every must be more than nothing", path)
	}
	if settings.zone, err = time.LoadLocation(settings.TimeZone); err != nil {
		return Settings{}, fmt.Errorf("%s: %w", path, err)
	}
	for i := range settings.Repos {
		repo := &settings.Repos[i]
		repo.Tree = atHome(repo.Tree)
		for j := range repo.Guidance {
			repo.Guidance[j] = atHome(repo.Guidance[j])
		}
		if repo.Name == "" || repo.Tree == "" || repo.RepoStoreID == 0 {
			return Settings{}, fmt.Errorf("%s: a repo needs name, tree and repo_store_id", path)
		}
	}
	return settings, nil
}

func (s Settings) repoAt(tree string) (Repo, bool) {
	for _, repo := range s.Repos {
		if filepath.Clean(repo.Tree) == filepath.Clean(tree) {
			return repo, true
		}
	}
	return Repo{}, false
}

func (s Settings) repoNamed(name string) (Repo, error) {
	for _, repo := range s.Repos {
		if repo.Name == name {
			return repo, nil
		}
	}
	return Repo{}, fmt.Errorf("the build agent does not decide about %q", name)
}
