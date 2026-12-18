package checker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// bridgeHTTPStatusError is a non-2xx answer from llm-bridge-server.
type bridgeHTTPStatusError struct {
	URL        string
	StatusCode int
	Body       string
}

func (e *bridgeHTTPStatusError) Error() string {
	return fmt.Sprintf("GET %s answered %d: %s", e.URL, e.StatusCode, e.Body)
}

func (c *Checker) requestBridgeRoute(ctx context.Context, client *http.Client, address string) (*http.Response, error) {
	if c.config.LLMBridgeServiceToken == "" {
		return nil, fmt.Errorf("GET %s: %s is not set, and llm-bridge-server answers its operator routes only to the service token",
			address, llmBridgeServiceTokenEnvironmentVariable)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("X-LLM-Bridge-Service-Token", c.config.LLMBridgeServiceToken)
	request.Header.Set("Accept", "application/json")
	return client.Do(request)
}

// readBridgeJSON reads one operator route of llm-bridge-server into out.
func (c *Checker) readBridgeJSON(ctx context.Context, client *http.Client, path string, out any) error {
	address := strings.TrimSuffix(c.config.LLMBridgeURL, "/") + path
	response, err := c.requestBridgeRoute(ctx, client, address)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		body, err := io.ReadAll(io.LimitReader(response.Body, 512))
		if err != nil {
			return fmt.Errorf("GET %s: read HTTP %d body: %w", address, response.StatusCode, err)
		}
		return &bridgeHTTPStatusError{URL: address, StatusCode: response.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return fmt.Errorf("GET %s: decode answer: %w", address, err)
	}
	return nil
}
