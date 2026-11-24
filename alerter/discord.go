package alerter

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/kayushkin/healthcheck/checker"
	"github.com/kayushkin/healthcheck/internal/discordwebhook"
)

// discordDownRepostInterval is the least time between two "down" posts for
// one check. A check that flaps down and up inside it posts its first down
// and recovery only.
const discordDownRepostInterval = 30 * time.Minute

// discordNotifier posts to a Discord webhook when a listed check goes down
// and when it recovers.
type discordNotifier struct {
	webhookURL string
	checks     map[string]bool
	hostLabel  string
	describe   func(name string) string
	client     *http.Client
	now        func() time.Time

	mu sync.Mutex
	// lastDownPostAt is when a down post for the check last went out.
	lastDownPostAt map[string]time.Time
	// downPosted says the check's current outage was posted, so its
	// recovery should be too.
	downPosted map[string]bool
}

func newDiscordNotifier(webhookURL string, checks []string, hostLabel string, describe func(name string) string) *discordNotifier {
	listed := map[string]bool{}
	for _, name := range checks {
		listed[name] = true
	}
	return &discordNotifier{
		webhookURL:     webhookURL,
		checks:         listed,
		hostLabel:      hostLabel,
		describe:       describe,
		client:         &http.Client{Timeout: 10 * time.Second},
		now:            time.Now,
		lastDownPostAt: map[string]time.Time{},
		downPosted:     map[string]bool{},
	}
}

// statusChanged posts when a listed check goes down or comes back up from
// down. It blocks for the post; the alerter calls it on its own goroutine.
func (d *discordNotifier) statusChanged(name string, oldStatus, newStatus checker.Status) {
	if !d.checks[name] {
		return
	}
	var content string
	d.mu.Lock()
	now := d.now()
	switch {
	case newStatus == checker.StatusDown:
		last := d.lastDownPostAt[name]
		if !last.IsZero() && now.Sub(last) < discordDownRepostInterval {
			d.downPosted[name] = false
			d.mu.Unlock()
			log.Printf("DISCORD: %s is down again; not posting, the last down post was %s ago", name, now.Sub(last).Round(time.Second))
			return
		}
		d.lastDownPostAt[name] = now
		d.downPosted[name] = true
		content = fmt.Sprintf("**%s**: %s is down", d.hostLabel, name)
		if d.describe != nil {
			if reason := d.describe(name); reason != "" {
				content += ": " + reason
			}
		}
	case oldStatus == checker.StatusDown && newStatus == checker.StatusUp:
		if !d.downPosted[name] {
			d.mu.Unlock()
			return
		}
		d.downPosted[name] = false
		content = fmt.Sprintf("**%s**: %s has recovered", d.hostLabel, name)
	default:
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	if err := discordwebhook.Post(context.Background(), d.client, d.webhookURL, content); err != nil {
		log.Printf("DISCORD: post about %s failed: %v", name, err)
	}
}
