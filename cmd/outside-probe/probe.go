package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kayushkin/healthcheck/internal/discordbot"
)

// The environment variables the probe reads. Every one but the bot token
// can also be given as a flag, which wins.
const (
	environmentURL                 = "OUTSIDE_PROBE_URL"
	environmentInterval            = "OUTSIDE_PROBE_INTERVAL"
	environmentTimeout             = "OUTSIDE_PROBE_TIMEOUT"
	environmentFailuresBeforeAlert = "OUTSIDE_PROBE_FAILURES_BEFORE_ALERT"
	environmentRepeatEvery         = "OUTSIDE_PROBE_REPEAT_EVERY"
	// The bot token is a secret, so it is never a flag: flags show up in
	// the process list.
	environmentDiscordBotToken  = "OUTSIDE_PROBE_DISCORD_BOT_TOKEN"
	environmentDiscordChannelID = "OUTSIDE_PROBE_DISCORD_CHANNEL_ID"
)

type settings struct {
	url              string
	discordBotToken  string
	discordChannelID string
	// discordAPIBaseURL is discordbot.DefaultAPIBaseURL; tests change it.
	discordAPIBaseURL   string
	interval            time.Duration
	timeout             time.Duration
	failuresBeforeAlert int
	repeatEvery         time.Duration
}

// loadSettings reads the flags in args, falling back to the environment and
// then to the defaults: every 60s, a 10s timeout, alert after 3 failures in
// a row, repeat every 15m.
func loadSettings(args []string, getenv func(string) string) (settings, error) {
	durationDefault := func(name string, fallback time.Duration) (time.Duration, error) {
		value := getenv(name)
		if value == "" {
			return fallback, nil
		}
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", name, err)
		}
		return parsed, nil
	}
	interval, err := durationDefault(environmentInterval, 60*time.Second)
	if err != nil {
		return settings{}, err
	}
	timeout, err := durationDefault(environmentTimeout, 10*time.Second)
	if err != nil {
		return settings{}, err
	}
	repeatEvery, err := durationDefault(environmentRepeatEvery, 15*time.Minute)
	if err != nil {
		return settings{}, err
	}
	failuresBeforeAlert := 3
	if value := getenv(environmentFailuresBeforeAlert); value != "" {
		failuresBeforeAlert, err = strconv.Atoi(value)
		if err != nil {
			return settings{}, fmt.Errorf("%s: %w", environmentFailuresBeforeAlert, err)
		}
	}

	flags := flag.NewFlagSet("outside-probe", flag.ContinueOnError)
	var loaded settings
	flags.StringVar(&loaded.url, "url", getenv(environmentURL), "the URL to GET; healthy is HTTP 200 with a JSON body whose ok is true (env "+environmentURL+")")
	flags.DurationVar(&loaded.interval, "interval", interval, "time between checks (env "+environmentInterval+")")
	flags.DurationVar(&loaded.timeout, "timeout", timeout, "how long one check may take (env "+environmentTimeout+")")
	flags.StringVar(&loaded.discordChannelID, "discord-channel-id", getenv(environmentDiscordChannelID), "the Discord channel, or direct message channel, to post to (env "+environmentDiscordChannelID+")")
	flags.IntVar(&loaded.failuresBeforeAlert, "failures-before-alert", failuresBeforeAlert, "failures in a row before the first alert (env "+environmentFailuresBeforeAlert+")")
	flags.DurationVar(&loaded.repeatEvery, "repeat-every", repeatEvery, "time between repeat alerts while it stays down (env "+environmentRepeatEvery+")")
	if err := flags.Parse(args); err != nil {
		return settings{}, err
	}
	if flags.NArg() > 0 {
		return settings{}, fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	loaded.discordBotToken = getenv(environmentDiscordBotToken)
	loaded.discordAPIBaseURL = discordbot.DefaultAPIBaseURL

	switch {
	case loaded.url == "":
		return settings{}, fmt.Errorf("no URL to probe: set -url or %s", environmentURL)
	case loaded.discordBotToken == "":
		return settings{}, fmt.Errorf("%s is not set, so the probe could not alert", environmentDiscordBotToken)
	case loaded.discordChannelID == "":
		return settings{}, fmt.Errorf("no Discord channel: set -discord-channel-id or %s", environmentDiscordChannelID)
	case !discordbot.IsChannelID(loaded.discordChannelID):
		return settings{}, fmt.Errorf("Discord channel id %q is not all digits", loaded.discordChannelID)
	case loaded.interval <= 0 || loaded.timeout <= 0 || loaded.repeatEvery <= 0:
		return settings{}, errors.New("interval, timeout and repeat-every must be above zero")
	case loaded.timeout >= loaded.interval:
		return settings{}, fmt.Errorf("timeout %s must be shorter than interval %s", loaded.timeout, loaded.interval)
	case loaded.failuresBeforeAlert < 1:
		return settings{}, errors.New("failures-before-alert must be at least 1")
	}
	return loaded, nil
}

// checkResult is what one GET found.
type checkResult struct {
	ok bool
	// reason says what was wrong, when ok is false.
	reason string
	// failing are the codes the body listed, when there was a body.
	failing []string
}

type deepHealthBody struct {
	OK      *bool    `json:"ok"`
	Failing []string `json:"failing"`
}

// prober holds the failure count and alert state between checks.
type prober struct {
	settings     settings
	targetClient *http.Client
	bot          *discordbot.Bot
	now          func() time.Time
	logf         func(format string, args ...any)

	consecutiveFailures int
	firstFailureAt      time.Time
	// alerting is true from the first delivered down alert until the
	// recovery message is delivered.
	alerting    bool
	lastAlertAt time.Time
}

func newProber(loaded settings, logf func(format string, args ...any)) (*prober, error) {
	bot, err := discordbot.New(loaded.discordAPIBaseURL, loaded.discordBotToken, loaded.discordChannelID, &http.Client{Timeout: 10 * time.Second})
	if err != nil {
		return nil, err
	}
	return &prober{
		settings:     loaded,
		targetClient: &http.Client{Timeout: loaded.timeout},
		bot:          bot,
		now:          time.Now,
		logf:         logf,
	}, nil
}

// check GETs the URL once.
func (p *prober) check(ctx context.Context) checkResult {
	ctx, cancel := context.WithTimeout(ctx, p.settings.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, p.settings.url, nil)
	if err != nil {
		return checkResult{reason: err.Error()}
	}
	response, err := p.targetClient.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			return checkResult{reason: fmt.Sprintf("no answer within %s", p.settings.timeout)}
		}
		return checkResult{reason: err.Error()}
	}
	defer response.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	var body deepHealthBody
	decodeErr := json.Unmarshal(raw, &body)
	result := checkResult{failing: body.Failing}
	switch {
	case response.StatusCode != http.StatusOK:
		result.reason = fmt.Sprintf("HTTP %d", response.StatusCode)
	case readErr != nil:
		result.reason = "reading the answer: " + readErr.Error()
	case decodeErr != nil:
		result.reason = "the answer is not JSON: " + decodeErr.Error()
	case body.OK == nil:
		result.reason = "the answer has no ok field"
	case !*body.OK:
		result.reason = "ok is false"
	default:
		result.ok = true
	}
	return result
}

func isTimeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

// step runs one check and posts to Discord when it is time to. A post that
// fails leaves the state as it was, so the next step tries again.
func (p *prober) step(ctx context.Context) error {
	result := p.check(ctx)
	now := p.now()

	if result.ok {
		wasFailing := p.consecutiveFailures
		p.consecutiveFailures = 0
		if !p.alerting {
			if wasFailing > 0 {
				p.logf("%s answers again after %d failed checks", p.settings.url, wasFailing)
			}
			return nil
		}
		message := fmt.Sprintf("**outside probe**: %s answers again. It was not answering from %s to %s.",
			p.settings.url, formatTime(p.firstFailureAt), formatTime(now))
		if err := p.bot.Send(ctx, message); err != nil {
			return fmt.Errorf("post recovery: %w", err)
		}
		p.logf("posted recovery of %s", p.settings.url)
		p.alerting = false
		return nil
	}

	if p.consecutiveFailures == 0 && !p.alerting {
		p.firstFailureAt = now
	}
	p.consecutiveFailures++
	p.logf("%s failed (%d in a row): %s", p.settings.url, p.consecutiveFailures, describe(result))
	if p.consecutiveFailures < p.settings.failuresBeforeAlert {
		return nil
	}
	if p.alerting && now.Sub(p.lastAlertAt) < p.settings.repeatEvery {
		return nil
	}
	lead := "is not answering"
	if p.alerting {
		lead = "is still not answering"
	}
	message := fmt.Sprintf("**outside probe**: %s %s, since %s (%d failed checks in a row): %s",
		p.settings.url, lead, formatTime(p.firstFailureAt), p.consecutiveFailures, describe(result))
	if err := p.bot.Send(ctx, message); err != nil {
		return fmt.Errorf("post alert: %w", err)
	}
	p.logf("posted alert for %s", p.settings.url)
	p.alerting = true
	p.lastAlertAt = now
	return nil
}

func describe(result checkResult) string {
	if len(result.failing) == 0 {
		return result.reason
	}
	return result.reason + "; failing: " + strings.Join(result.failing, ", ")
}

func formatTime(at time.Time) string {
	return at.Format("2006-01-02 15:04 MST")
}

// run checks once now and then every interval until ctx ends.
func (p *prober) run(ctx context.Context) {
	ticker := time.NewTicker(p.settings.interval)
	defer ticker.Stop()
	for {
		if err := p.step(ctx); err != nil {
			p.logf("ERROR: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
