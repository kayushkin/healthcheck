// Package discordwebhook posts plain messages to a Discord webhook. It has
// no dependencies outside the standard library, so the outside probe can
// use it without pulling in the rest of healthcheck.
package discordwebhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ContentLimit is Discord's limit on a message's content. Longer content is
// cut here, at the edge, so the post is accepted.
const ContentLimit = 2000

// Post posts one message to a Discord webhook. Errors never
// repeat the webhook URL, which is a secret.
func Post(ctx context.Context, client *http.Client, webhookURL, content string) error {
	if len(content) > ContentLimit {
		content = content[:ContentLimit-3] + "..."
	}
	body, err := json.Marshal(map[string]any{
		"content":          content,
		"allowed_mentions": map[string]any{"parse": []string{}},
	})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", redactURLError(err, webhookURL))
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("webhook request: %w", redactURLError(err, webhookURL))
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		answer, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return fmt.Errorf("webhook answered HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(answer)))
	}
	return nil
}

// redactURLError replaces the webhook URL in an error's text.
func redactURLError(err error, webhookURL string) error {
	text := err.Error()
	if !strings.Contains(text, webhookURL) {
		return err
	}
	return fmt.Errorf("%s", strings.ReplaceAll(text, webhookURL, "<webhook URL>"))
}
