//go:build !redis

package justonce

import "testing"

// TestRedisTestsWereNotRun makes the absence visible.
//
// The Redis tests sit behind a build tag so the fast suite needs no network and
// no Upstash account. The risk of that is a green run that proved less than it
// appears to, so this prints a skip line naming what was left out rather than
// letting the suite stay quietly silent about it.
func TestRedisTestsWereNotRun(t *testing.T) {
	t.Skip("RedisStore is untested in this run: go test -tags=redis ./justonce/... -race")
}
