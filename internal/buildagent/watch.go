package buildagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// watched is how far Watch has looked.
type watched struct {
	LoggedUntil map[string]time.Time `json:"logged_until"` // by repo and step
	LoggedAt    time.Time            `json:"logged_at"`
	RemindedAt  time.Time            `json:"reminded_at"`
}

// remindEvery is the least time between two reminders of a held deploy.
const remindEvery = 30 * time.Minute

// Watch is for a schedule. It asks the agent what it would have decided about
// the merges and previews since the last time, which stops nothing, and
// reminds it of the deploys it holds. It says what it did.
func (a *Agent) Watch(ctx context.Context) (string, error) {
	file := filepath.Join(a.Settings.Directory, "watched.json")
	seen := watched{LoggedUntil: map[string]time.Time{}}
	if err := readJSON(file, &seen); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	now := a.Now()
	all, err := a.decisions.all()
	if err != nil {
		return "", err
	}

	var reminder, list strings.Builder
	holds, err := a.notLiveYet(ctx, openHolds(all))
	if err != nil {
		return "", err
	}
	if len(holds) > 0 && now.Sub(seen.RemindedAt) >= remindEvery {
		reminder.WriteString("You hold these deploys. For each: put it live now, or leave it and say nothing.\n")
		for _, hold := range holds {
			fmt.Fprintf(&reminder, "- decision %d, %s at %s, held since %s, waiting for: %s\n", hold.ID, hold.Repo, hold.About, hold.AnsweredAt.In(a.Settings.zone).Format("Mon 15:04"), hold.WaitFor)
		}
		seen.RemindedAt = now
	}

	var logged []Decision
	var unread []string // what could not be looked at, and is looked at next time
	if now.Sub(seen.LoggedAt) >= time.Duration(a.Settings.LogEvery) {
		for _, repo := range a.Settings.Repos {
			for step, read := range map[string]func(context.Context, Repo, time.Time, time.Time) ([]Decision, error){Merge: a.merges, Preview: a.previews} {
				place := repo.Name + " " + step
				since, looked := seen.LoggedUntil[place]
				if !looked {
					since = now.Add(-24 * time.Hour)
				}
				found, err := read(ctx, repo, since, now)
				if err != nil {
					unread = append(unread, fmt.Sprintf("; %ss of %s not read: %v", step, repo.Name, err))
					continue
				}
				logged = append(logged, found...)
				seen.LoggedUntil[place] = now
			}
		}
		sort.SliceStable(logged, func(i, j int) bool { return logged[i].AskedAt.Before(logged[j].AskedAt) })
	}
	if len(logged) > 0 {
		list.WriteString("For the log only: these happened already, and your answers stop nothing. Say for each what you would have decided at that moment, from what the person had said by then.\n")
		for i := range logged {
			if err := a.decisions.add(&logged[i]); err != nil {
				return "", err
			}
			fmt.Fprintf(&list, "\nDecision %d, %s: %s", logged[i].ID, logged[i].Step, logged[i].Question)
		}
		seen.LoggedAt = now
	}
	// Kept before the agent is told, so a message that fails is not asked for
	// twice. What stays unanswered shows in the list.
	if err := writeJSON(file, seen); err != nil {
		return "", err
	}
	if reminder.Len() > 0 {
		if err := a.tell(ctx, deciding, "build-agent: "+reminder.String()); err != nil {
			return "", err
		}
	}
	if list.Len() > 0 {
		if err := a.tell(ctx, logging, "build-agent: "+list.String()); err != nil {
			return "", err
		}
	}
	if reminder.Len() == 0 && list.Len() == 0 {
		return "nothing to ask" + strings.Join(unread, ""), nil
	}
	return fmt.Sprintf("told of %d held deploys, asked about %d merges and previews", len(holds), len(logged)) + strings.Join(unread, ""), nil
}

// notLiveYet leaves out the holds whose commits went live all the same, by a
// deploy that did not ask.
func (a *Agent) notLiveYet(ctx context.Context, holds []Decision) ([]Decision, error) {
	var waiting []Decision
	for _, hold := range holds {
		repo, err := a.Settings.repoNamed(hold.Repo)
		if err != nil {
			continue // the agent no longer decides about it
		}
		live, err := a.bridge.liveCommit(ctx, repo)
		if err != nil {
			return nil, err
		}
		if live != "" {
			missing, err := git(ctx, repo.Tree, "rev-list", "--max-count=1", live+".."+hold.Commit)
			if err != nil {
				return nil, err
			}
			if missing == "" {
				continue
			}
		}
		waiting = append(waiting, hold)
	}
	return waiting, nil
}

var landedLine = regexp.MustCompile(`^landed (\S+) on \S+ at ([0-9a-f]+)`)

// merges reads the landings since then out of the merge queue's log.
func (a *Agent) merges(ctx context.Context, repo Repo, since, until time.Time) ([]Decision, error) {
	if repo.MergeLog == "" {
		return nil, nil
	}
	if _, err := git(ctx, repo.Tree, "fetch", "--quiet", "origin", "+"+repo.MergeLog+":"+repo.MergeLog); err != nil {
		return nil, err
	}
	if _, err := git(ctx, repo.Tree, "fetch", "--quiet", "origin"); err != nil {
		return nil, err
	}
	out, err := git(ctx, repo.Tree, "log", "--reverse", "--max-count=300", "--format=%ct%x1f%s", repo.MergeLog)
	if err != nil {
		return nil, err
	}
	var found []Decision
	before := "" // where the landing before this one left the branch
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		when, subject, _ := strings.Cut(line, "\x1f")
		landed := landedLine.FindStringSubmatch(subject)
		if landed == nil {
			continue
		}
		at, from := unix(when), before
		before = landed[2]
		if !at.After(since) || at.After(until) {
			continue
		}
		commits, err := a.commits(ctx, repo, from, landed[2])
		if err != nil {
			return nil, err
		}
		found = append(found, Decision{
			Step: Merge, Repo: repo.Name, About: landed[1], Commit: landed[2], LogOnly: true, AskedAt: at,
			Question: fmt.Sprintf("%s merged the branch %s at %s:\n- %s\n", repo.Name, landed[1], at.In(a.Settings.zone).Format("Mon 15:04"), strings.Join(commits, "\n- ")),
		})
	}
	return found, nil
}

// previews reads what was built to be tried since then, one decision for each
// working copy: ten previews of one thing are one judgement.
func (a *Agent) previews(ctx context.Context, repo Repo, since, until time.Time) ([]Decision, error) {
	if repo.PreviewHistory == "" {
		return nil, nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, repo.PreviewHistory, nil)
	if err != nil {
		return nil, err
	}
	answer, err := a.bridge.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", repo.PreviewHistory, answer.StatusCode)
	}
	var history []struct {
		Tree    string   `json:"tree"`
		About   string   `json:"about"`
		Commit  string   `json:"commit"`
		Changed []string `json:"changed"`
		BuiltAt int64    `json:"built_at"`
	}
	if err := json.NewDecoder(answer.Body).Decode(&history); err != nil {
		return nil, fmt.Errorf("%s: %w", repo.PreviewHistory, err)
	}
	var found []Decision
	of := map[string]int{}
	for _, preview := range history {
		at := time.Unix(preview.BuiltAt, 0)
		if !at.After(since) || at.After(until) {
			continue
		}
		place, known := of[preview.Tree]
		if !known {
			place = len(found)
			of[preview.Tree] = place
			found = append(found, Decision{
				Step: Preview, Repo: repo.Name, About: preview.Tree, LogOnly: true, AskedAt: at,
				Question: fmt.Sprintf("%s built these previews of the working copy %s:\n", repo.Name, preview.Tree),
			})
		}
		found[place].Commit = preview.Commit
		found[place].Question += fmt.Sprintf("- %s: %s (%d files changed)\n", at.In(a.Settings.zone).Format("Mon 15:04"), oneLine(preview.About), len(preview.Changed))
	}
	return found, nil
}
