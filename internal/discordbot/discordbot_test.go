package discordbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testToken = "test-token-secret"

func TestSendPostsAsTheBotToTheChannel(t *testing.T) {
	var gotPath, gotAuthorization string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuthorization = r.Method+" "+r.URL.Path, r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	bot, err := New(server.URL, testToken, "123456789012345678", http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if err := bot.Send(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "POST /channels/123456789012345678/messages" {
		t.Errorf("want POST /channels/{channel id}/messages, got %q", gotPath)
	}
	if gotAuthorization != "Bot "+testToken {
		t.Errorf("want Authorization \"Bot <token>\", got %q", gotAuthorization)
	}
	mentions, _ := gotBody["allowed_mentions"].(map[string]any)
	if gotBody["content"] != "hello" || mentions == nil || len(mentions["parse"].([]any)) != 0 {
		t.Errorf("unexpected body: %v", gotBody)
	}
}

func TestSendErrorsNameTheStatusAndNeverTheToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"Missing Access"}`))
	}))
	defer server.Close()
	bot, _ := New(server.URL, testToken, "1", http.DefaultClient)
	err := bot.Send(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want an error naming HTTP 403, got %v", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Errorf("error contains the token: %v", err)
	}

	unreachable, _ := New("http://127.0.0.1:1", testToken, "1", http.DefaultClient)
	err = unreachable.Send(context.Background(), "hi")
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Errorf("want a connection error without the token, got %v", err)
	}
}

func TestSendCutsContentToDiscordsLimit(t *testing.T) {
	var content string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Content string `json:"content"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		content = body.Content
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	bot, _ := New(server.URL, testToken, "1", http.DefaultClient)
	if err := bot.Send(context.Background(), strings.Repeat("x", 5000)); err != nil {
		t.Fatal(err)
	}
	if len(content) != ContentLimit {
		t.Errorf("want %d characters, got %d", ContentLimit, len(content))
	}
}

func TestNewRefusesABadChannelIDOrNoToken(t *testing.T) {
	for _, channelID := range []string{"", "12ab", "#alerts", " 123"} {
		if _, err := New(DefaultAPIBaseURL, testToken, channelID, http.DefaultClient); err == nil {
			t.Errorf("channel id %q must be refused", channelID)
		}
	}
	if _, err := New(DefaultAPIBaseURL, "", "123", http.DefaultClient); err == nil {
		t.Error("an empty token must be refused")
	}
}
