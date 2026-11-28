package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestRetryAfterReadsTheHeadersNotTheMessage is the point of the whole file.
// Providers phrase the wait in prose and the prose changes; the status code
// and the headers do not.
func TestRetryAfterReadsTheHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		why     string
		headers map[string]string
		want    time.Duration
	}{
		{
			why:     "Retry-After in whole seconds, the standard spelling",
			headers: map[string]string{"Retry-After": "12"},
			want:    12 * time.Second,
		},
		{
			why:     "x-ratelimit-reset-tokens, which groq sends as a go duration",
			headers: map[string]string{"X-RateLimit-Reset-Tokens": "547ms"},
			want:    547 * time.Millisecond,
		},
		{
			why:     "a compound duration, which is what a request budget looks like",
			headers: map[string]string{"X-RateLimit-Reset-Tokens": "37m26.4s"},
			want:    37*time.Minute + 26400*time.Millisecond,
		},
		{
			why: "tokens win over requests: a token budget is what an agent loop exhausts",
			headers: map[string]string{
				"X-RateLimit-Reset-Tokens":   "5s",
				"X-RateLimit-Reset-Requests": "37m",
			},
			want: 5 * time.Second,
		},
		{
			why:     "requests, when tokens says nothing",
			headers: map[string]string{"X-RateLimit-Reset-Requests": "90s"},
			want:    90 * time.Second,
		},
		{
			why:     "nothing at all is zero, not a guess",
			headers: map[string]string{},
			want:    0,
		},
		{
			why:     "a value that parses as neither is ignored rather than crashing",
			headers: map[string]string{"Retry-After": "soon", "X-RateLimit-Reset-Tokens": "later"},
			want:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.why, func(t *testing.T) {
			t.Parallel()

			h := http.Header{}
			for k, v := range tt.headers {
				h.Set(k, v)
			}
			if got := retryAfter(h); got != tt.want {
				t.Errorf("retryAfter = %s, want %s", got, tt.want)
			}
		})
	}
}

// TestA429IsATypedError is what lets the http handler branch on a rate limit
// without importing anything about Groq or matching an error string.
func TestA429IsATypedError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"Rate limit reached","code":"rate_limit_exceeded"}}`)
	}))
	t.Cleanup(srv.Close)

	_, err := NewClient(srv.URL, "mock", "").Complete(context.Background(), ChatRequest{})
	if err == nil {
		t.Fatal("a 429 came back as a successful completion")
	}
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("errors.Is(err, ErrRateLimited) was false for %v", err)
	}

	var limited *RateLimitError
	if !errors.As(err, &limited) {
		t.Fatalf("errors.As could not reach the RateLimitError in %v", err)
	}
	if limited.RetryAfter != 12*time.Second {
		t.Errorf("RetryAfter = %s, want 12s", limited.RetryAfter)
	}
	// the body is kept for the log: the message names the model and the
	// limit, which is the part a person needs when deciding to upgrade.
	if limited.Body == "" {
		t.Error("the response body was dropped, so the log cannot say which limit was hit")
	}
}

// TestOtherErrorsAreNotRateLimits pins the boundary. A 500 is a failure and
// must keep being reported as one, or every outage looks like a wait.
func TestOtherErrorsAreNotRateLimits(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusInternalServerError, http.StatusBadRequest, http.StatusUnauthorized} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"nope"}`)
		}))

		_, err := NewClient(srv.URL, "mock", "").Complete(context.Background(), ChatRequest{})
		srv.Close()

		if err == nil {
			t.Fatalf("%d came back as a successful completion", status)
		}
		if errors.Is(err, ErrRateLimited) {
			t.Errorf("%d was reported as a rate limit", status)
		}
	}
}
