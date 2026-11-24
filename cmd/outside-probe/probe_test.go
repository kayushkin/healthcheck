package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testBotToken  = "test-token"
	testChannelID = "123456789012345678"
)

// target is a fake deep health route whose answer a test sets.
type target struct {
	mu     sync.Mutex
	status int
	body   string
	delay  time.Duration
}

func (tg *target) set(status int, body string) {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	tg.status, tg.body, tg.delay = status, body, 0
}

func (tg *target) hang(delay time.Duration) {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	tg.delay = delay
}

type fakeDiscord struct {
	mu    sync.Mutex
	posts []string
	fail  bool
}

func (hook *fakeDiscord) received() []string {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return append([]string(nil), hook.posts...)
}

type fixture struct {
	t      *testing.T
	target *target
	hook   *fakeDiscord
	probe  *prober
	now    time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	tg := &target{status: http.StatusOK, body: `{"ok":true,"checked_at":null,"failing":[]}`}
	targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tg.mu.Lock()
		status, body, delay := tg.status, tg.body, tg.delay
		tg.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(targetServer.Close)

	hook := &fakeDiscord{}
	hookServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/channels/"+testChannelID+"/messages" || r.Header.Get("Authorization") != "Bot "+testBotToken {
			t.Errorf("Discord got %s with Authorization %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		var body struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("Discord body: %v", err)
		}
		hook.mu.Lock()
		defer hook.mu.Unlock()
		if hook.fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		hook.posts = append(hook.posts, body.Content)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hookServer.Close)

	f := &fixture{t: t, target: tg, hook: hook, now: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}
	probe, err := newProber(settings{
		url:                 targetServer.URL + "/api/deep-health",
		discordBotToken:     testBotToken,
		discordChannelID:    testChannelID,
		discordAPIBaseURL:   hookServer.URL,
		interval:            time.Minute,
		timeout:             200 * time.Millisecond,
		failuresBeforeAlert: 3,
		repeatEvery:         15 * time.Minute,
	}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f.probe = probe
	f.probe.now = func() time.Time { return f.now }
	return f
}

// steps runs n checks a minute apart.
func (f *fixture) steps(n int) {
	f.t.Helper()
	for i := 0; i < n; i++ {
		f.now = f.now.Add(time.Minute)
		if err := f.probe.step(context.Background()); err != nil {
			f.t.Fatalf("step: %v", err)
		}
	}
}

func TestAlertsOnlyAfterThreeFailuresInARow(t *testing.T) {
	f := newFixture(t)
	f.target.set(http.StatusServiceUnavailable, `{"ok":false,"checked_at":null,"failing":["memory","bridge"]}`)
	f.steps(2)
	if posts := f.hook.received(); len(posts) != 0 {
		t.Fatalf("two failures must not alert, got %q", posts)
	}
	f.steps(1)
	posts := f.hook.received()
	if len(posts) != 1 {
		t.Fatalf("the third failure must alert once, got %q", posts)
	}
	if !strings.Contains(posts[0], "is not answering") || !strings.Contains(posts[0], "HTTP 503") ||
		!strings.Contains(posts[0], "failing: memory, bridge") {
		t.Errorf("alert should say it is not answering, the status and the codes: %q", posts[0])
	}
}

func TestASuccessResetsTheFailureCount(t *testing.T) {
	f := newFixture(t)
	f.target.set(http.StatusBadGateway, "")
	f.steps(2)
	f.target.set(http.StatusOK, `{"ok":true,"failing":[]}`)
	f.steps(1)
	f.target.set(http.StatusBadGateway, "")
	f.steps(2)
	if posts := f.hook.received(); len(posts) != 0 {
		t.Errorf("2 + 2 failures split by a success must not alert, got %q", posts)
	}
}

func TestOKFalseWith200IsAFailure(t *testing.T) {
	f := newFixture(t)
	f.target.set(http.StatusOK, `{"ok":false,"failing":["stale"]}`)
	f.steps(3)
	posts := f.hook.received()
	if len(posts) != 1 || !strings.Contains(posts[0], "ok is false; failing: stale") {
		t.Errorf("want one alert naming ok false and stale, got %q", posts)
	}
}

func TestATimeoutIsAFailure(t *testing.T) {
	f := newFixture(t)
	f.target.hang(2 * time.Second)
	f.steps(3)
	posts := f.hook.received()
	if len(posts) != 1 || !strings.Contains(posts[0], "no answer within") {
		t.Errorf("want one timeout alert, got %q", posts)
	}
}

func TestAConnectionErrorIsAFailure(t *testing.T) {
	f := newFixture(t)
	f.probe.settings.url = "http://127.0.0.1:1/api/deep-health"
	f.steps(3)
	if posts := f.hook.received(); len(posts) != 1 {
		t.Errorf("want one alert for a refused connection, got %q", posts)
	}
}

func TestRepeatsEvery15MinutesWhileDown(t *testing.T) {
	f := newFixture(t)
	f.target.set(http.StatusBadGateway, "")
	f.steps(3) // first alert at minute 3
	f.steps(14)
	if posts := f.hook.received(); len(posts) != 1 {
		t.Fatalf("no repeat before 15 minutes, got %d posts", len(posts))
	}
	f.steps(1) // minute 18
	posts := f.hook.received()
	if len(posts) != 2 || !strings.Contains(posts[1], "still not answering") {
		t.Fatalf("want a repeat 15 minutes after the first alert, got %q", posts)
	}
	f.steps(15) // minute 33
	if posts := f.hook.received(); len(posts) != 3 {
		t.Errorf("want a third alert at minute 33, got %d", len(posts))
	}
}

func TestPostsOnceOnRecovery(t *testing.T) {
	f := newFixture(t)
	f.target.set(http.StatusBadGateway, "")
	f.steps(4)
	f.target.set(http.StatusOK, `{"ok":true,"failing":[]}`)
	f.steps(3)
	posts := f.hook.received()
	if len(posts) != 2 || !strings.Contains(posts[1], "answers again") {
		t.Fatalf("want an alert then one recovery, got %q", posts)
	}
	if !strings.Contains(posts[1], "2026-11-24 12:01 UTC") {
		t.Errorf("recovery should say when the failures began: %q", posts[1])
	}
}

func TestNoRecoveryMessageWithoutAnAlert(t *testing.T) {
	f := newFixture(t)
	f.target.set(http.StatusBadGateway, "")
	f.steps(2)
	f.target.set(http.StatusOK, `{"ok":true,"failing":[]}`)
	f.steps(1)
	if posts := f.hook.received(); len(posts) != 0 {
		t.Errorf("a blip that never alerted must not post a recovery, got %q", posts)
	}
}

func TestAFailedPostIsTriedAgainNextCheck(t *testing.T) {
	f := newFixture(t)
	f.target.set(http.StatusBadGateway, "")
	f.steps(2)
	f.hook.fail = true
	f.now = f.now.Add(time.Minute)
	if err := f.probe.step(context.Background()); err == nil {
		t.Fatal("a failed post must be reported")
	}
	f.hook.fail = false
	f.steps(1)
	if posts := f.hook.received(); len(posts) != 1 {
		t.Errorf("the alert should go out on the next check, got %q", posts)
	}
}

func TestSettingsComeFromEnvironmentAndFlags(t *testing.T) {
	environment := map[string]string{
		environmentURL:              "https://example.test/api/deep-health",
		environmentDiscordBotToken:  testBotToken,
		environmentDiscordChannelID: testChannelID,
		environmentInterval:         "30s",
	}
	getenv := func(name string) string { return environment[name] }
	loaded, err := loadSettings([]string{"-timeout", "5s"}, getenv)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.url != environment[environmentURL] || loaded.interval != 30*time.Second || loaded.timeout != 5*time.Second ||
		loaded.failuresBeforeAlert != 3 || loaded.repeatEvery != 15*time.Minute ||
		loaded.discordBotToken != testBotToken || loaded.discordChannelID != testChannelID ||
		loaded.discordAPIBaseURL != "https://discord.com/api/v10" {
		t.Errorf("unexpected settings: %+v", loaded)
	}
	if _, err := loadSettings([]string{"-timeout", "1m"}, getenv); err == nil {
		t.Error("a timeout as long as the interval must be refused")
	}
}

// probeEnvironment is a complete, valid environment, less the names in
// leaveOut.
func probeEnvironment(leaveOut ...string) func(string) string {
	environment := map[string]string{
		environmentURL:              "https://example.test/api/deep-health",
		environmentDiscordBotToken:  testBotToken,
		environmentDiscordChannelID: testChannelID,
	}
	for _, name := range leaveOut {
		delete(environment, name)
	}
	return func(name string) string { return environment[name] }
}

func TestRefusesToStartWithoutABotToken(t *testing.T) {
	_, err := loadSettings(nil, probeEnvironment(environmentDiscordBotToken))
	if err == nil || !strings.Contains(err.Error(), environmentDiscordBotToken) {
		t.Errorf("want an error naming %s, got %v", environmentDiscordBotToken, err)
	}
}

func TestRefusesToStartWithoutAChannelID(t *testing.T) {
	_, err := loadSettings(nil, probeEnvironment(environmentDiscordChannelID))
	if err == nil || !strings.Contains(err.Error(), environmentDiscordChannelID) {
		t.Errorf("want an error naming %s, got %v", environmentDiscordChannelID, err)
	}
}

func TestRefusesAChannelIDThatIsNotDigits(t *testing.T) {
	_, err := loadSettings([]string{"-discord-channel-id", "alerts"}, probeEnvironment())
	if err == nil || !strings.Contains(err.Error(), "all digits") {
		t.Errorf("want a refusal for a channel id that is not digits, got %v", err)
	}
}

func TestTheBotTokenIsNotAFlag(t *testing.T) {
	_, err := loadSettings([]string{"-discord-bot-token", "x"}, probeEnvironment())
	if err == nil {
		t.Error("the bot token must not be accepted as a flag")
	}
}

func TestAlertsPostAsTheBotToTheChannel(t *testing.T) {
	// newFixture's fake Discord fails the test on any other path or header.
	f := newFixture(t)
	f.target.set(http.StatusBadGateway, "")
	f.steps(3)
	if posts := f.hook.received(); len(posts) != 1 {
		t.Errorf("want one alert, got %q", posts)
	}
}
