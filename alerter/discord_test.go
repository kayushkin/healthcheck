package alerter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kayushkin/healthcheck/checker"
	"github.com/kayushkin/healthcheck/internal/discordwebhook"
)

type fakeWebhook struct {
	server *httptest.Server
	mu     sync.Mutex
	posts  []string
	status int
}

func newFakeWebhook(t *testing.T) *fakeWebhook {
	t.Helper()
	hook := &fakeWebhook{status: http.StatusNoContent}
	hook.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("webhook got a body that is not JSON: %v", err)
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

func (hook *fakeWebhook) received() []string {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return append([]string(nil), hook.posts...)
}

func newTestNotifier(hook *fakeWebhook, now *time.Time) *discordNotifier {
	notifier := newDiscordNotifier(hook.server.URL, []string{"memory", "llm-bridge"}, "test-host",
		func(name string) string { return name + " reason" })
	notifier.now = func() time.Time { return *now }
	return notifier
}

func TestDiscordPostsDownAndRecovery(t *testing.T) {
	hook := newFakeWebhook(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	notifier := newTestNotifier(hook, &now)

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
	hook := newFakeWebhook(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	notifier := newTestNotifier(hook, &now)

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
	hook := newFakeWebhook(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	notifier := newTestNotifier(hook, &now)

	notifier.statusChanged("noteboard", checker.StatusDegraded, checker.StatusDown)
	notifier.statusChanged("memory", checker.StatusUp, checker.StatusDegraded)
	notifier.statusChanged("memory", checker.StatusDegraded, checker.StatusUp)
	if posts := hook.received(); len(posts) != 0 {
		t.Errorf("want nothing posted, got %q", posts)
	}
}

func TestAlerterWithoutDiscordDoesNotPost(t *testing.T) {
	a, err := New("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if a.discord != nil {
		t.Fatal("an alerter with no webhook must have no Discord notifier")
	}
	a.OnStatusChange("memory", checker.StatusDegraded, checker.StatusDown)
}

func TestDiscordPostErrorsNeverShowTheWebhookURL(t *testing.T) {
	hook := newFakeWebhook(t)
	hook.status = http.StatusNotFound
	err := discordwebhook.Post(context.Background(), http.DefaultClient, hook.server.URL+"/secret-token", "hi")
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("want an HTTP 404 error, got %v", err)
	}

	unreachable := "http://127.0.0.1:1/secret-token"
	err = discordwebhook.Post(context.Background(), http.DefaultClient, unreachable, "hi")
	if err == nil {
		t.Fatal("want a connection error")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error repeats the webhook URL: %v", err)
	}
}

func TestDiscordPostIsCutToDiscordsLimit(t *testing.T) {
	hook := newFakeWebhook(t)
	if err := discordwebhook.Post(context.Background(), http.DefaultClient, hook.server.URL, strings.Repeat("x", 5000)); err != nil {
		t.Fatal(err)
	}
	if posts := hook.received(); len(posts) != 1 || len(posts[0]) != discordwebhook.ContentLimit {
		t.Errorf("want one post of %d characters", discordwebhook.ContentLimit)
	}
}
