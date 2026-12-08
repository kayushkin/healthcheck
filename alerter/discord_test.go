package alerter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kayushkin/healthcheck/checker"
	"github.com/kayushkin/healthcheck/internal/discordbot"
)

type fakeDiscord struct {
	server *httptest.Server
	mu     sync.Mutex
	posts  []string
	status int
}

func newFakeDiscord(t *testing.T) *fakeDiscord {
	t.Helper()
	hook := &fakeDiscord{status: http.StatusNoContent}
	hook.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("Discord got a body that is not JSON: %v", err)
		}
		hook.mu.Lock()
		hook.posts = append(hook.posts, body.Content)
		status := hook.status
		hook.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(hook.server.Close)
	return hook
}

func (hook *fakeDiscord) received() []string {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return append([]string(nil), hook.posts...)
}

func newTestNotifier(t *testing.T, hook *fakeDiscord, now *time.Time) *discordNotifier {
	t.Helper()
	return newTestNotifierWithPostedOutagesFile(t, hook, now, filepath.Join(t.TempDir(), "posted-outages.json"))
}

// newTestNotifierWithPostedOutagesFile is a notifier as a fresh healthcheck
// process makes it: two made on one file are the processes before and after
// a restart.
func newTestNotifierWithPostedOutagesFile(t *testing.T, hook *fakeDiscord, now *time.Time, postedOutagesFile string) *discordNotifier {
	t.Helper()
	bot, err := discordbot.New(hook.server.URL, "test-token", "123", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	notifier, err := newDiscordNotifier(bot, []string{"memory", "llm-bridge"}, "test-host",
		func(name string) string { return name + " reason" }, postedOutagesFile)
	if err != nil {
		t.Fatal(err)
	}
	notifier.now = func() time.Time { return *now }
	return notifier
}

func TestDiscordPostsDownAndRecovery(t *testing.T) {
	hook := newFakeDiscord(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	notifier := newTestNotifier(t, hook, &now)

	notifier.statusChanged("memory", checker.StatusDegraded, checker.StatusDown)
	now = now.Add(5 * time.Minute)
	notifier.statusChanged("memory", checker.StatusDown, checker.StatusUp)

	posts := hook.received()
	if len(posts) != 2 {
		t.Fatalf("want a down post and a recovery post, got %q", posts)
	}
	if !strings.Contains(posts[0], "memory is down: memory reason") || !strings.Contains(posts[0], "test-host") {
		t.Errorf("down post: %q", posts[0])
	}
	if !strings.Contains(posts[1], "memory has recovered") {
		t.Errorf("recovery post: %q", posts[1])
	}
}

func TestDiscordPostsAtMostOneDownPerCheckPer30Minutes(t *testing.T) {
	hook := newFakeDiscord(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	notifier := newTestNotifier(t, hook, &now)

	notifier.statusChanged("memory", checker.StatusDegraded, checker.StatusDown) // posts
	now = now.Add(2 * time.Minute)
	notifier.statusChanged("memory", checker.StatusDown, checker.StatusUp) // posts recovery
	now = now.Add(2 * time.Minute)
	notifier.statusChanged("memory", checker.StatusDegraded, checker.StatusDown) // within 30m: silent
	now = now.Add(2 * time.Minute)
	notifier.statusChanged("memory", checker.StatusDown, checker.StatusUp)           // its down was not posted: silent
	notifier.statusChanged("llm-bridge", checker.StatusDegraded, checker.StatusDown) // another check: posts
	now = now.Add(30 * time.Minute)
	notifier.statusChanged("memory", checker.StatusDegraded, checker.StatusDown) // 36m after the first: posts

	posts := hook.received()
	if len(posts) != 4 {
		t.Fatalf("want 4 posts, got %d: %q", len(posts), posts)
	}
	if !strings.Contains(posts[2], "llm-bridge is down") || !strings.Contains(posts[3], "memory is down") {
		t.Errorf("unexpected posts: %q", posts)
	}
}

func TestDiscordIgnoresUnlistedChecksAndOtherChanges(t *testing.T) {
	hook := newFakeDiscord(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	notifier := newTestNotifier(t, hook, &now)

	notifier.statusChanged("noteboard", checker.StatusDegraded, checker.StatusDown)
	notifier.statusChanged("memory", checker.StatusUp, checker.StatusDegraded)
	notifier.statusChanged("memory", checker.StatusDegraded, checker.StatusUp)
	if posts := hook.received(); len(posts) != 0 {
		t.Errorf("want nothing posted, got %q", posts)
	}
}

// TestDiscordDoesNotPostAnOutageAgainAfterARestart: a restarted healthcheck
// starts every check at unknown and sees a continuing outage begin again. On
// 2026-12-07 that posted a full disk twice more, once per restart.
func TestDiscordDoesNotPostAnOutageAgainAfterARestart(t *testing.T) {
	hook := newFakeDiscord(t)
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	postedOutagesFile := filepath.Join(t.TempDir(), "posted-outages.json")

	before := newTestNotifierWithPostedOutagesFile(t, hook, &now, postedOutagesFile)
	before.statusChanged("memory", checker.StatusDegraded, checker.StatusDown) // posts

	now = now.Add(12 * time.Hour)
	after := newTestNotifierWithPostedOutagesFile(t, hook, &now, postedOutagesFile)
	after.statusChanged("memory", checker.StatusUnknown, checker.StatusDegraded)
	after.statusChanged("memory", checker.StatusDegraded, checker.StatusDown) // the same outage: silent
	now = now.Add(time.Hour)
	after.statusChanged("memory", checker.StatusDown, checker.StatusUp) // posts the recovery

	posts := hook.received()
	if len(posts) != 2 {
		t.Fatalf("want one down post and one recovery post, got %d: %q", len(posts), posts)
	}
	if !strings.Contains(posts[0], "memory is down") || !strings.Contains(posts[1], "memory has recovered") {
		t.Errorf("unexpected posts: %q", posts)
	}
}

// TestDiscordPostsTheRecoveryOfAnOutageThatEndedDuringARestart: a resource's
// first status after a start is reported, so unknown to up ends a posted
// outage.
func TestDiscordPostsTheRecoveryOfAnOutageThatEndedDuringARestart(t *testing.T) {
	hook := newFakeDiscord(t)
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	postedOutagesFile := filepath.Join(t.TempDir(), "posted-outages.json")

	before := newTestNotifierWithPostedOutagesFile(t, hook, &now, postedOutagesFile)
	before.statusChanged("memory", checker.StatusDegraded, checker.StatusDown)
	after := newTestNotifierWithPostedOutagesFile(t, hook, &now, postedOutagesFile)
	after.statusChanged("memory", checker.StatusUnknown, checker.StatusUp)
	after.statusChanged("memory", checker.StatusUp, checker.StatusDegraded)
	after.statusChanged("memory", checker.StatusDegraded, checker.StatusUp)

	posts := hook.received()
	if len(posts) != 2 || !strings.Contains(posts[1], "memory has recovered") {
		t.Fatalf("want the down post, then one recovery post, got %q", posts)
	}
}

// TestDiscordForgetsAPostedOutageOnceTheCheckIsSeenUp: a service's first
// status after a start is not reported, so one that came back during a
// restart is next seen leaving up. Its old outage must not silence the new
// one.
func TestDiscordForgetsAPostedOutageOnceTheCheckIsSeenUp(t *testing.T) {
	hook := newFakeDiscord(t)
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	postedOutagesFile := filepath.Join(t.TempDir(), "posted-outages.json")

	before := newTestNotifierWithPostedOutagesFile(t, hook, &now, postedOutagesFile)
	before.statusChanged("llm-bridge", checker.StatusDegraded, checker.StatusDown) // posts
	now = now.Add(time.Hour)
	after := newTestNotifierWithPostedOutagesFile(t, hook, &now, postedOutagesFile)
	after.statusChanged("llm-bridge", checker.StatusUp, checker.StatusDegraded)
	after.statusChanged("llm-bridge", checker.StatusDegraded, checker.StatusDown) // a new outage: posts

	posts := hook.received()
	if len(posts) != 2 || !strings.Contains(posts[1], "llm-bridge is down") {
		t.Fatalf("want two down posts, got %q", posts)
	}
}

func TestDiscordRefusesAPostedOutagesFileItCannotRead(t *testing.T) {
	postedOutagesFile := filepath.Join(t.TempDir(), "posted-outages.json")
	if err := os.WriteFile(postedOutagesFile, []byte("not JSON"), 0644); err != nil {
		t.Fatal(err)
	}
	bot, err := discordbot.New("http://localhost", "test-token", "123", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	_, err = newDiscordNotifier(bot, []string{"memory"}, "test-host", nil, postedOutagesFile)
	if err == nil || !strings.Contains(err.Error(), postedOutagesFile) {
		t.Fatalf("want an error naming the file, got %v", err)
	}
}

func TestAlerterWithoutDiscordDoesNotPost(t *testing.T) {
	a, err := New("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if a.discord != nil {
		t.Fatal("an alerter with no Discord bot must have no Discord notifier")
	}
	a.OnStatusChange("memory", checker.StatusDegraded, checker.StatusDown)
}
