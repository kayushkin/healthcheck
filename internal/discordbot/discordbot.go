// Package discordbot posts plain messages to a Discord channel as a bot. A
// direct message is a channel too: give the id of the DM channel. It has no
// dependencies outside the standard library, so the outside probe can use it
// without pulling in the rest of healthcheck.
package discordbot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DefaultAPIBaseURL is Discord's REST API. Only tests point a Bot elsewhere.
const DefaultAPIBaseURL = "https://discord.com/api/v10"

// ContentLimit is Discord's limit on a message's content. Longer content is
// cut here, at the edge, so the post is accepted.
const ContentLimit = 2000

// Bot sends messages to one channel with a bot token.
type Bot struct {
	apiBaseURL string
	token      string
	channelID  string
	client     *http.Client
}

// IsChannelID says whether value looks like a Discord id: digits only.
func IsChannelID(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

// New returns a Bot that posts to channelID. apiBaseURL is DefaultAPIBaseURL
// outside tests.
func New(apiBaseURL, token, channelID string, client *http.Client) (*Bot, error) {
	if token == "" {
		return nil, errors.New("discord bot: empty token")
	}
	if !IsChannelID(channelID) {
		return nil, fmt.Errorf("discord bot: channel id %q is not all digits", channelID)
	}
	if _, err := url.Parse(apiBaseURL); err != nil {
		return nil, fmt.Errorf("discord bot: API base URL: %w", err)
	}
	return &Bot{
		apiBaseURL: strings.TrimSuffix(apiBaseURL, "/"),
		token:      token,
		channelID:  channelID,
		client:     client,
	}, nil
}

// ChannelID is the channel the bot posts to.
func (bot *Bot) ChannelID() string { return bot.channelID }

// Send posts one message. Any answer that is not 2xx is an error naming the
// status. Errors never contain the token, which travels only in a header.
func (bot *Bot) Send(ctx context.Context, content string) error {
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
	address := bot.apiBaseURL + "/channels/" + bot.channelID + "/messages"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("discord bot: build request: %w", err)
	}
	request.Header.Set("Authorization", "Bot "+bot.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := bot.client.Do(request)
	if err != nil {
		return fmt.Errorf("discord bot: post to channel %s: %w", bot.channelID, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		answer, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return fmt.Errorf("discord bot: post to channel %s answered HTTP %d: %s",
			bot.channelID, response.StatusCode, strings.TrimSpace(string(answer)))
	}
	return nil
}
