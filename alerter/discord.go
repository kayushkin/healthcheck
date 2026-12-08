package alerter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kayushkin/healthcheck/checker"
	"github.com/kayushkin/healthcheck/internal/discordbot"
)

// discordDownRepostInterval is the least time between two "down" posts for
// one check. A check that flaps down and up inside it posts its first down
// and recovery only.
const discordDownRepostInterval = 30 * time.Minute

// discordNotifier posts to a Discord channel as a bot when a listed check goes down
// and when it recovers.
type discordNotifier struct {
	bot       *discordbot.Bot
	checks    map[string]bool
	hostLabel string
	describe  func(name string) string
	now       func() time.Time
	// postedOutagesFile keeps downPostedAt across restarts of healthcheck.
	postedOutagesFile string

	mu sync.Mutex
	// lastDownPostAt is when a down post for the check last went out.
	lastDownPostAt map[string]time.Time
	// downPostedAt holds each check whose current outage was posted, and
	// when. Its recovery is posted too, and the same outage is not posted
	// twice. It is saved to postedOutagesFile because a restarted
	// healthcheck starts every check at unknown and so sees each outage
	// begin again: on 2026-12-07 two restarts posted a full disk twice more.
	downPostedAt map[string]time.Time
}

// postedOutage is one entry of the posted outages file, keyed by check name.
type postedOutage struct {
	DownPostedAt time.Time `json:"down_posted_at"`
}

// newDiscordNotifier reads postedOutagesFile, which need not exist yet, and
// makes sure its directory does, so a bad path fails at start and not at the
// first outage.
func newDiscordNotifier(bot *discordbot.Bot, checks []string, hostLabel string, describe func(name string) string, postedOutagesFile string) (*discordNotifier, error) {
	listed := map[string]bool{}
	for _, name := range checks {
		listed[name] = true
	}
	if err := os.MkdirAll(filepath.Dir(postedOutagesFile), 0755); err != nil {
		return nil, fmt.Errorf("create the directory of %s: %w", postedOutagesFile, err)
	}
	downPostedAt, err := loadPostedOutages(postedOutagesFile, listed)
	if err != nil {
		return nil, err
	}
	return &discordNotifier{
		bot:               bot,
		checks:            listed,
		hostLabel:         hostLabel,
		describe:          describe,
		now:               time.Now,
		postedOutagesFile: postedOutagesFile,
		lastDownPostAt:    map[string]time.Time{},
		downPostedAt:      downPostedAt,
	}, nil
}

// loadPostedOutages reads the posted outages file. No file means nothing has
// been posted. Entries for checks no longer listed are dropped.
func loadPostedOutages(path string, listed map[string]bool) (map[string]time.Time, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]time.Time{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the posted Discord outages: %w", err)
	}
	var entries map[string]postedOutage
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("%s is not a posted Discord outages file (delete it to start with none): %w", path, err)
	}
	downPostedAt := map[string]time.Time{}
	for name, entry := range entries {
		if listed[name] {
			downPostedAt[name] = entry.DownPostedAt
		}
	}
	return downPostedAt, nil
}

// savePostedOutages writes downPostedAt through a temporary file and a
// rename, so a crash cannot leave half a file. The caller holds mu. A failed
// write is logged, not returned: it costs at most one repeated post after
// the next restart, and the post at hand should still go out.
func (d *discordNotifier) savePostedOutages() {
	entries := make(map[string]postedOutage, len(d.downPostedAt))
	for name, at := range d.downPostedAt {
		entries[name] = postedOutage{DownPostedAt: at}
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err == nil {
		temporary := d.postedOutagesFile + ".tmp"
		err = os.WriteFile(temporary, append(data, '\n'), 0644)
		if err == nil {
			err = os.Rename(temporary, d.postedOutagesFile)
		}
	}
	if err != nil {
		log.Printf("DISCORD: could not save the posted outages to %s, so a restart may post them again: %v", d.postedOutagesFile, err)
	}
}

// statusChanged posts when a listed check goes down or comes back up from a
// posted outage. It blocks for the post; the alerter calls it on its own
// goroutine.
func (d *discordNotifier) statusChanged(name string, oldStatus, newStatus checker.Status) {
	if !d.checks[name] {
		return
	}
	var content string
	d.mu.Lock()
	now := d.now()
	// A check seen up after its posted outage came back unseen, while
	// healthcheck was restarting: a restarted healthcheck does not report a
	// service's first status. Forget the outage, or it would silence the
	// next one.
	if _, posted := d.downPostedAt[name]; posted && oldStatus == checker.StatusUp {
		delete(d.downPostedAt, name)
		d.savePostedOutages()
		log.Printf("DISCORD: %s was up again with no recovery post; forgetting its posted outage", name)
	}
	postedAt, outagePosted := d.downPostedAt[name]
	switch {
	case newStatus == checker.StatusDown && outagePosted:
		d.mu.Unlock()
		log.Printf("DISCORD: %s is still in the outage posted %s ago; not posting it again", name, now.Sub(postedAt).Round(time.Second))
		return
	case newStatus == checker.StatusDown:
		last := d.lastDownPostAt[name]
		if !last.IsZero() && now.Sub(last) < discordDownRepostInterval {
			d.mu.Unlock()
			log.Printf("DISCORD: %s is down again; not posting, the last down post was %s ago", name, now.Sub(last).Round(time.Second))
			return
		}
		d.lastDownPostAt[name] = now
		d.downPostedAt[name] = now
		d.savePostedOutages()
		content = fmt.Sprintf("**%s**: %s is down", d.hostLabel, name)
		if d.describe != nil {
			if reason := d.describe(name); reason != "" {
				content += ": " + reason
			}
		}
	case newStatus == checker.StatusUp && outagePosted:
		delete(d.downPostedAt, name)
		d.savePostedOutages()
		content = fmt.Sprintf("**%s**: %s has recovered", d.hostLabel, name)
	default:
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	if err := d.bot.Send(context.Background(), content); err != nil {
		log.Printf("DISCORD: post about %s failed: %v", name, err)
	}
}
