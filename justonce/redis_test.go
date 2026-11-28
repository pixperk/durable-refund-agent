//go:build redis

// These tests need a real server, because the thing being tested is a real
// client's behaviour: redis.Nil, TTLs, and TLS. A fake would prove the Go code
// and say nothing about the half that actually goes wrong.
//
//	go test -tags=redis ./justonce/... -race -count=1
package justonce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// redisURL skips rather than fails when there is nothing to connect to. A test
// that fails because a database is absent trains people to ignore red.
func redisURL(t *testing.T) string {
	t.Helper()

	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL is not set: run `set -a; source .env; set +a` first")
	}
	return url
}

// fixture gives each test its own run id and deletes what it wrote. Tests share
// one database, and a leftover key is a seven day bill and a confusing SCAN.
type fixture struct {
	store *RedisStore
	rdb   *redis.Client
	runID string
}

func newFixture(t *testing.T, ttl time.Duration) *fixture {
	t.Helper()

	rdb, err := OpenRedis(context.Background(), redisURL(t))
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(func() { rdb.Close() })

	// the run id is unique per test, so tests may run in parallel against one
	// database without seeing each other's steps.
	f := &fixture{
		store: NewRedisStore(rdb, ttl),
		rdb:   rdb,
		runID: fmt.Sprintf("test-%s-%d", strings.ReplaceAll(t.Name(), "/", "_"), time.Now().UnixNano()),
	}

	t.Cleanup(func() {
		ctx := context.Background()
		iter := f.rdb.Scan(ctx, 0, "run:"+f.runID+":step:*", 100).Iterator()
		var keys []string
		for iter.Next(ctx) {
			keys = append(keys, iter.Val())
		}
		if len(keys) > 0 {
			f.rdb.Del(ctx, keys...)
		}
	})
	return f
}

// TestAMissIsNotAnError is the single most important test in this file.
//
// go-redis reports a missing key as redis.Nil. Returned as an error, every
// first attempt of every run looks like a broken store, and the agent refuses
// every ticket it has not seen before.
func TestAMissIsNotAnError(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	raw, ok, err := f.store.Get(context.Background(), f.runID, "never-written")
	if err != nil {
		t.Fatalf("a miss came back as an error: %v", err)
	}
	if ok {
		t.Error("a key that was never written reported a hit")
	}
	if raw != nil {
		t.Errorf("a miss returned %s, want nil", raw)
	}
}

func TestRedisSetThenGetRoundTripsTheBytes(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx := context.Background()
	want := json.RawMessage(`{"id":"rf_1","amount_paise":150000,"nested":{"a":[1,2,3]}}`)

	if err := f.store.Set(ctx, f.runID, "s", want); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, ok, err := f.store.Get(ctx, f.runID, "s")
	if err != nil || !ok {
		t.Fatalf("Get after Set: ok=%v, err=%v", ok, err)
	}
	if string(got) != string(want) {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestTheKeyLayoutIsWhatTheDocsSay reads the key directly rather than through
// the store, so a change to stepKey cannot pass by being wrong consistently.
func TestTheKeyLayoutIsWhatTheDocsSay(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx := context.Background()

	if err := f.store.Set(ctx, f.runID, "llm-1", json.RawMessage(`"x"`)); err != nil {
		t.Fatalf("Set: %v", err)
	}

	want := "run:" + f.runID + ":step:llm-1"
	n, err := f.rdb.Exists(ctx, want).Result()
	if err != nil {
		t.Fatalf("EXISTS: %v", err)
	}
	if n != 1 {
		t.Errorf("no key at %q: the layout changed", want)
	}
}

// TestEveryStepGetsATTL guards the half of Set that is invisible when it goes
// wrong: a SET with no expiry succeeds, replays correctly, and bills forever.
func TestEveryStepGetsATTL(t *testing.T) {
	t.Parallel()

	const ttl = 90 * time.Second
	f := newFixture(t, ttl)
	ctx := context.Background()

	if err := f.store.Set(ctx, f.runID, "s", json.RawMessage(`"x"`)); err != nil {
		t.Fatalf("Set: %v", err)
	}

	got, err := f.rdb.TTL(ctx, "run:"+f.runID+":step:s").Result()
	if err != nil {
		t.Fatalf("TTL: %v", err)
	}
	switch {
	case got == -1:
		t.Fatal("the key has no expiry at all: it will outlive the run forever")
	case got == -2:
		t.Fatal("the key does not exist")
	case got > ttl:
		t.Errorf("ttl %v is longer than the configured %v", got, ttl)
	case got < ttl-30*time.Second:
		t.Errorf("ttl %v is much shorter than the configured %v", got, ttl)
	}
}

func TestAZeroTTLFallsBackToTheDefault(t *testing.T) {
	t.Parallel()

	for _, given := range []time.Duration{0, -time.Hour} {
		s := NewRedisStore(nil, given)
		if s.ttl != DefaultTTL {
			t.Errorf("NewRedisStore(_, %v) kept ttl %v, want DefaultTTL %v", given, s.ttl, DefaultTTL)
		}
	}
}

// TestRunsDoNotShareSteps is why the key carries the run id. Every run uses the
// same step names, so a store keyed on the name alone would hand one ticket's
// refund id to another ticket.
func TestRedisRunsDoNotShareSteps(t *testing.T) {
	t.Parallel()

	a := newFixture(t, time.Minute)
	b := newFixture(t, time.Minute)
	ctx := context.Background()

	if err := a.store.Set(ctx, a.runID, "llm-1", json.RawMessage(`"from a"`)); err != nil {
		t.Fatalf("Set a: %v", err)
	}
	if err := b.store.Set(ctx, b.runID, "llm-1", json.RawMessage(`"from b"`)); err != nil {
		t.Fatalf("Set b: %v", err)
	}

	got, ok, err := a.store.Get(ctx, a.runID, "llm-1")
	if err != nil || !ok {
		t.Fatalf("Get a: ok=%v, err=%v", ok, err)
	}
	if string(got) != `"from a"` {
		t.Errorf("run a read %s, want \"from a\"", got)
	}
}

// TestSetOverwrites pins current behaviour rather than desired behaviour.
//
// Set is a plain SET, so a second write to a finished step replaces it. Nothing
// in the engine does that today, because Step reads before it writes. Two
// attempts running at once could, and that is the run lock's problem at stage 3
// rather than the store's. Revisit this test when the lock lands.
func TestSetOverwrites(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx := context.Background()

	for _, v := range []string{`"first"`, `"second"`} {
		if err := f.store.Set(ctx, f.runID, "s", json.RawMessage(v)); err != nil {
			t.Fatalf("Set %s: %v", v, err)
		}
	}

	got, _, err := f.store.Get(ctx, f.runID, "s")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(got) != `"second"` {
		t.Errorf("got %s, want the later write: Set is not NX today", got)
	}
}

// TestStepReplaysFromRedis is the engine against the real store, which is the
// only combination the rest of the suite never exercises.
func TestStepReplaysFromRedis(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx := context.Background()

	ran := 0
	want, err := Step(ctx, New(f.runID, f.store), "llm-1", func() (string, error) {
		ran++
		return "chatcmpl-1", nil
	})
	if err != nil {
		t.Fatalf("first attempt: %v", err)
	}

	// a new handle over the same store: what a retry in another process is.
	second := New(f.runID, f.store)
	got, err := Step(ctx, second, "llm-1", func() (string, error) {
		ran++
		return "called again", nil
	})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}

	if ran != 1 {
		t.Errorf("fn ran %d times across both attempts, want 1", ran)
	}
	if got != want {
		t.Errorf("replayed %q, want the stored %q", got, want)
	}
	if replayed, ranCount := second.Stats(); replayed != 1 || ranCount != 0 {
		t.Errorf("Stats() = (%d, %d), want (1 replayed, 0 ran)", replayed, ranCount)
	}
}

func TestAFailedStepLeavesNothingInRedis(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx := context.Background()

	if _, err := Step(ctx, New(f.runID, f.store), "s", func() (string, error) {
		return "", errors.New("provider timed out")
	}); err == nil {
		t.Fatal("the failing step reported success")
	}

	if _, ok, err := f.store.Get(ctx, f.runID, "s"); err != nil || ok {
		t.Errorf("the failure was recorded (ok=%v, err=%v): a retry would replay it", ok, err)
	}
}

// TestACancelledContextStillSavesToRedis is WithoutCancel against a real
// network call rather than against a fake that ignores ctx.
func TestACancelledContextStillSavesToRedis(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())

	got, err := Step(ctx, New(f.runID, f.store), "refund", func() (string, error) {
		// the money moves, then the client hangs up.
		cancel()
		return "rf_1", nil
	})
	if err != nil {
		t.Fatalf("Step failed after the work succeeded: %v", err)
	}
	if got != "rf_1" {
		t.Errorf("got %q, want rf_1", got)
	}

	raw, ok, err := f.store.Get(context.Background(), f.runID, "refund")
	if err != nil || !ok {
		t.Fatalf("nothing stored after a cancelled run (ok=%v, err=%v)", ok, err)
	}
	if string(raw) != `"rf_1"` {
		t.Errorf("stored %s, want \"rf_1\"", raw)
	}
}

func TestOpenRedisRefusesABadURL(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ name, url string }{
		{"not a url", "::::"},
		{"wrong scheme", "http://example.com:6379"},
		{"empty", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := OpenRedis(context.Background(), tt.url); err == nil {
				t.Errorf("OpenRedis(%q) succeeded", tt.url)
			}
		})
	}
}

// TestAConnectionErrorNeverLeaksTheToken is a security property, and the kind
// that fails silently: the url carries the password, and an error containing it
// ends up in logs, in issue reports and in screenshots.
func TestAConnectionErrorNeverLeaksTheToken(t *testing.T) {
	t.Parallel()

	const token = "SUPERSECRETTOKENVALUE"
	// a host that will not answer, so Ping fails and we see the error path.
	url := "rediss://default:" + token + "@127.0.0.1:1/"

	_, err := OpenRedis(context.Background(), url)
	if err == nil {
		t.Fatal("connecting to a dead host succeeded")
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("the error contains the token: %v", err)
	}
}

// TestTLSIsOnForARedissURL guards the one-character mistake that costs an hour,
// because the failure it produces says nothing about TLS.
func TestTLSIsOnForARedissURL(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		url     string
		wantTLS bool
	}{
		{"redis://default:tok@example.upstash.io:6379", false},
		{"rediss://default:tok@example.upstash.io:6379", true},
	} {
		opt, err := redis.ParseURL(tt.url)
		if err != nil {
			t.Fatalf("ParseURL(%q): %v", tt.url, err)
		}
		if got := opt.TLSConfig != nil; got != tt.wantTLS {
			t.Errorf("%q -> TLS %v, want %v: upstash requires TLS, so redis:// cannot work",
				tt.url, got, tt.wantTLS)
		}
	}
}

// TestConcurrentStepsAgainstRedis exists for -race and for the connection pool:
// one store is shared by every request in the process.
func TestConcurrentStepsAgainstRedis(t *testing.T) {
	t.Parallel()

	const n = 10
	f := newFixture(t, time.Minute)
	ctx := context.Background()
	c := New(f.runID, f.store)

	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = Step(ctx, c, fmt.Sprintf("s-%d", i), func() (int, error) { return i, nil })
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("step %d: %v", i, err)
		}
	}
	if replayed, ran := c.Stats(); replayed != 0 || ran != n {
		t.Errorf("Stats() = (%d, %d), want (0, %d)", replayed, ran, n)
	}
}

func TestRedisTryLockRefusesASecondHolder(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx := context.Background()
	t.Cleanup(func() { f.rdb.Del(context.Background(), lockKey(f.runID)) })

	ok, err := f.store.TryLock(ctx, f.runID, "token-a", time.Minute)
	if err != nil || !ok {
		t.Fatalf("first TryLock: ok=%v, err=%v", ok, err)
	}

	// a refusal is an answer, not a failure: err must stay nil.
	ok, err = f.store.TryLock(ctx, f.runID, "token-b", time.Minute)
	if err != nil {
		t.Fatalf("a held lock reported an error: %v", err)
	}
	if ok {
		t.Error("two invocations hold the same run at once")
	}
}

// TestRedisUnlockWithTheWrongTokenKeepsTheLock is why the release is a script.
// A holder whose lease expired must not be able to delete the lock of whoever
// took it next, which is worse than never having locked at all.
func TestRedisUnlockWithTheWrongTokenKeepsTheLock(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx := context.Background()
	t.Cleanup(func() { f.rdb.Del(context.Background(), lockKey(f.runID)) })

	if ok, _ := f.store.TryLock(ctx, f.runID, "token-a", time.Minute); !ok {
		t.Fatal("could not take a free lock")
	}
	if err := f.store.Unlock(ctx, f.runID, "token-b"); err != nil {
		t.Fatalf("Unlock with a stranger's token errored: %v", err)
	}
	if ok, _ := f.store.TryLock(ctx, f.runID, "token-c", time.Minute); ok {
		t.Error("a stranger's Unlock released the lock")
	}
}

func TestRedisUnlockReleasesForTheHolder(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	ctx := context.Background()
	t.Cleanup(func() { f.rdb.Del(context.Background(), lockKey(f.runID)) })

	if ok, _ := f.store.TryLock(ctx, f.runID, "token-a", time.Minute); !ok {
		t.Fatal("could not take a free lock")
	}
	if err := f.store.Unlock(ctx, f.runID, "token-a"); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if ok, _ := f.store.TryLock(ctx, f.runID, "token-b", time.Minute); !ok {
		t.Error("the lock was not released")
	}
}

// TestTheLockCarriesATTL guards the half of SET NX PX that is silent when it
// goes wrong. A lock with no expiry survives the process that took it, and the
// run is then blocked until somebody deletes the key by hand.
func TestTheLockCarriesATTL(t *testing.T) {
	t.Parallel()

	const ttl = 90 * time.Second
	f := newFixture(t, time.Minute)
	ctx := context.Background()
	t.Cleanup(func() { f.rdb.Del(context.Background(), lockKey(f.runID)) })

	if ok, _ := f.store.TryLock(ctx, f.runID, "token-a", ttl); !ok {
		t.Fatal("could not take a free lock")
	}

	got, err := f.rdb.TTL(ctx, lockKey(f.runID)).Result()
	if err != nil {
		t.Fatalf("TTL: %v", err)
	}
	switch {
	case got == -1:
		t.Fatal("the lock has no expiry: a crashed holder blocks the run forever")
	case got == -2:
		t.Fatal("the lock key does not exist")
	case got > ttl || got < ttl-30*time.Second:
		t.Errorf("ttl %v, want near %v", got, ttl)
	}
}

// TestTheLockKeyIsNotAStepKey keeps the two keyspaces apart, so a SCAN over
// steps cannot find a live lock and a cleanup cannot delete one.
func TestTheLockKeyIsNotAStepKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t, time.Minute)
	if got, want := lockKey(f.runID), "run:"+f.runID+":lock"; got != want {
		t.Errorf("lockKey = %q, want %q", got, want)
	}
	if strings.Contains(lockKey(f.runID), ":step:") {
		t.Error("the lock key lives inside the step keyspace")
	}
}

// TestOnlyOneCallerTakesTheRedisLock is the property the whole mechanism rests
// on, against a real server rather than a map.
func TestOnlyOneCallerTakesTheRedisLock(t *testing.T) {
	t.Parallel()

	const n = 10
	f := newFixture(t, time.Minute)
	ctx := context.Background()
	t.Cleanup(func() { f.rdb.Del(context.Background(), lockKey(f.runID)) })

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		held int
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := f.store.TryLock(ctx, f.runID, fmt.Sprintf("token-%d", i), time.Minute)
			if err != nil {
				t.Errorf("TryLock: %v", err)
				return
			}
			if ok {
				mu.Lock()
				held++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if held != 1 {
		t.Errorf("%d of %d callers took the lock, want exactly 1", held, n)
	}
}

// TestRedisSetOnceWritesOnlyTheFirstValue is the Lua script, against a real
// server. The in-memory store proves the semantics; only this proves the
// script, and the script is what runs in production.
func TestRedisSetOnceWritesOnlyTheFirstValue(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, time.Hour)

	created, err := f.store.SetOnce(ctx, f.runID, EventName("approval"),
		json.RawMessage(`{"decision":"approved"}`))
	if err != nil {
		t.Fatalf("first SetOnce: %v", err)
	}
	if !created {
		t.Fatal("the first writer was told it lost")
	}

	created, err = f.store.SetOnce(ctx, f.runID, EventName("approval"),
		json.RawMessage(`{"decision":"rejected"}`))
	if err != nil {
		t.Fatalf("second SetOnce: %v", err)
	}
	if created {
		t.Fatal("the second writer was told it won: a timer could overwrite a human's approval")
	}

	raw, ok, err := f.store.Get(ctx, f.runID, EventName("approval"))
	if err != nil || !ok {
		t.Fatalf("reading the event back: ok=%v err=%v", ok, err)
	}
	if string(raw) != `{"decision":"approved"}` {
		t.Errorf("stored %s, want the first decision to stand", raw)
	}
}

// TestRedisSetOnceGivesTheEventATTL guards against an event outliving the run
// it belongs to. Every other key this store writes expires, and a decision
// that never does is a key nobody will ever look at again and a bill that
// never stops.
func TestRedisSetOnceGivesTheEventATTL(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, time.Hour)

	if _, err := f.store.SetOnce(ctx, f.runID, EventName("approval"),
		json.RawMessage(`{}`)); err != nil {
		t.Fatalf("SetOnce: %v", err)
	}

	ttl, err := f.rdb.PTTL(ctx, stepKey(f.runID, EventName("approval"))).Result()
	if err != nil {
		t.Fatalf("PTTL: %v", err)
	}
	if ttl <= 0 {
		t.Fatalf("ttl = %v, want the store's ttl: an event with no expiry never leaves", ttl)
	}
	if ttl > time.Hour {
		t.Errorf("ttl = %v, longer than the store's hour", ttl)
	}
}

// TestRedisSetOnceUnderConcurrency is the race the script exists for, run
// against a real server where it is a real race.
func TestRedisSetOnceUnderConcurrency(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFixture(t, time.Hour)

	const writers = 20
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins int
	)

	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()

			created, err := f.store.SetOnce(ctx, f.runID, EventName("approval"),
				json.RawMessage(fmt.Sprintf(`{"writer":%d}`, i)))
			if err != nil {
				t.Errorf("SetOnce: %v", err)
				return
			}
			if created {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if wins != 1 {
		t.Errorf("%d writers were told they won, want exactly 1", wins)
	}
}
