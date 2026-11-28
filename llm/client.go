package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// a response larger than this is a bug or an attack, not a model reply.
const maxResponse = 4 << 20

type Client struct {
	BaseURL string // "http://localhost:8082/v1" or "https://api.groq.com/openai/v1"
	Model   string
	APIKey  string // empty for the mock
	HTTP    *http.Client
}

func NewClient(baseURL, model, apiKey string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Model:   model,
		APIKey:  apiKey,
		// deliberately no Timeout: the deadline rides on the context. stage 5
		// runs a model that takes 20 seconds on purpose, and a timeout baked in
		// here would look like the model's fault.
		HTTP: &http.Client{},
	}
}

func (c *Client) Complete(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if req.Model == "" {
		req.Model = c.Model
	}

	body, err := json.Marshal(req)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("encoding chat request: %w", err)
	}

	url := c.BaseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("building request for %s: %w", url, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("calling %s: %w", url, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return ChatResponse{}, fmt.Errorf("reading response from %s: %w", url, err)
	}

	// 429 before the general error path: a rate limit is the one non-2xx that
	// does not mean the request was wrong, and the caller has to be able to
	// tell it apart without reading the message.
	if resp.StatusCode == http.StatusTooManyRequests {
		return ChatResponse{}, &RateLimitError{
			RetryAfter: retryAfter(resp.Header),
			Body:       string(bytes.TrimSpace(raw)),
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Groq returns 400 with a failed_generation field naming exactly what
		// the model got wrong and what arguments it attempted. Dropping the
		// body here costs you the only useful part of that error.
		return ChatResponse{}, fmt.Errorf("%s: %s: %s", url, resp.Status, bytes.TrimSpace(raw))
	}
	return ParseResponse(raw)
}

// ParseResponse decodes a chat-completions body that arrived from anywhere.
// It is separate from Complete on purpose: from stage 5 onward QStash makes the
// request and posts the raw body back in a callback, so those bytes never pass
// through this client and still have to be parsed the same way.
func ParseResponse(raw []byte) (ChatResponse, error) {
	var out ChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return ChatResponse{}, fmt.Errorf("decoding chat response: %w", err)
	}
	return out, nil
}
