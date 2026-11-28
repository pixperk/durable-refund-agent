package llm

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrRateLimited is what a caller branches on. Match it with errors.Is and read
// the wait with errors.As.
var ErrRateLimited = errors.New("rate limited")

// RateLimitError says the account is over its budget for the window.
//
// It is deliberately not an ordinary failure, and callers are meant to treat it
// as one of the few errors that means "come back later" rather than "this went
// wrong". The request was well formed, the model is healthy, and the identical
// request succeeds once the window rolls, which is why the only thing this
// carries is how long that takes.
type RateLimitError struct {
	// RetryAfter is what the provider asked for, or zero when it said nothing.
	RetryAfter time.Duration

	// Body is the response, kept for the log. The wait is never read out of it:
	// providers phrase these in prose, and prose changes without warning.
	Body string
}

// Error names the status as well as the wait. Every other error from this
// client carries the status it came from, and a log that drops it for this one
// case makes the rate limit the hardest failure to recognise in a log file.
func (e *RateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("429 rate limited, retry after %s: %s", e.RetryAfter, e.Body)
	}
	return "429 rate limited: " + e.Body
}

// Is makes errors.Is(err, ErrRateLimited) work through any amount of wrapping,
// which is what lets the http handler branch without knowing this type exists.
func (e *RateLimitError) Is(target error) bool { return target == ErrRateLimited }

// retryAfter reads the wait out of the response headers.
//
// Retry-After is the standard one and arrives either as whole seconds or as an
// HTTP date. Groq also sends x-ratelimit-reset-tokens, which is a Go duration
// string ("547ms", "37m26.4s") that time.ParseDuration reads unchanged, and
// which is the more precise of the two when both are present.
func retryAfter(h http.Header) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if seconds, err := strconv.Atoi(v); err == nil && seconds >= 0 {
			return time.Duration(seconds) * time.Second
		}
		if at, err := http.ParseTime(v); err == nil {
			if wait := time.Until(at); wait > 0 {
				return wait
			}
		}
	}

	// tokens first: a token budget is what an agent loop exhausts, and the
	// request budget usually has far longer left on it.
	for _, name := range []string{"X-RateLimit-Reset-Tokens", "X-RateLimit-Reset-Requests"} {
		v := strings.TrimSpace(h.Get(name))
		if v == "" {
			continue
		}
		if wait, err := time.ParseDuration(v); err == nil && wait > 0 {
			return wait
		}
	}
	return 0
}
