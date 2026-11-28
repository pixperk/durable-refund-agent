package justonce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultTTL is how long a step result is worth keeping.
//
// It is really a bound on how long a run may stay suspended. A run that waits
// longer than this comes back to find its early steps expired, replays
// nothing, and repeats every side effect including the refund. So the number
// has to exceed the longest a run can legitimately take, and stage 6 gives
// human approval a 24 hour window, which makes 24 hours here exactly the wrong
// answer.
const DefaultTTL = 7 * 24 * time.Hour

// RedisStore satisfies Store against a real server, so step results outlive
// the process that wrote them and are reachable from any process holding the
// url. That second property is the one MemoryStore could not have at any price.
//
// Unlike MemoryStore it forgets: see DefaultTTL.
type RedisStore struct {
	rdb *redis.Client
	ttl time.Duration
}

func NewRedisStore(rdb *redis.Client, ttl time.Duration) *RedisStore {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &RedisStore{rdb: rdb, ttl: ttl}
}

func (s *RedisStore) Get(ctx context.Context, runID, step string) (json.RawMessage, bool, error) {
	raw, err := s.rdb.Get(ctx, stepKey(runID, step)).Bytes()
	if errors.Is(err, redis.Nil) {
		// a missing key is a miss, not a failure. return redis.Nil as an error
		// and every first attempt looks like a broken store, so the agent
		// refuses every ticket it has not seen before.
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("redis get %s: %w", stepKey(runID, step), err)
	}
	return json.RawMessage(raw), true, nil
}

func (s *RedisStore) Set(ctx context.Context, runID, step string, result json.RawMessage) error {
	// SET with an expiry, not SET then EXPIRE: a process that dies between the
	// two leaves a step that never expires and that you pay for forever.
	//
	// plain SET, not SET NX. nothing runs concurrently yet, and two attempts
	// racing is the run lock's problem at stage 3, not the store's.
	if err := s.rdb.Set(ctx, stepKey(runID, step), []byte(result), s.ttl).Err(); err != nil {
		return fmt.Errorf("redis set %s: %w", stepKey(runID, step), err)
	}
	return nil
}

func stepKey(runID, step string) string { return "run:" + runID + ":step:" + step }

func OpenRedis(ctx context.Context, url string) (*redis.Client, error) {
	// ParseURL reads the scheme, and rediss:// turns TLS on. upstash has TLS
	// on always and cannot disable it, so a redis:// url simply fails.
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parsing the redis url: %w", err)
	}
	rdb := redis.NewClient(opt)

	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := rdb.Ping(pctx).Err(); err != nil {
		rdb.Close()
		// opt.Addr is host:port with no credentials in it. the url itself must
		// never reach a log or an error, because the token is in it.
		return nil, fmt.Errorf("pinging redis at %s: %w", opt.Addr, err)
	}
	return rdb, nil
}

func lockKey(runID string) string { return "run:" + runID + ":lock" }

func (s *RedisStore) TryLock(ctx context.Context, runID, token string, ttl time.Duration) (bool, error) {
	// SET NX PX is the whole acquire: one command, already atomic. redis gives
	// us this conditional as a flag, which is why no script is needed here.
	ok, err := s.rdb.SetNX(ctx, lockKey(runID), token, ttl).Result()
	if err != nil {
		return false, fmt.Errorf("redis lock %s: %w", lockKey(runID), err)
	}
	return ok, nil
}

var releaseLock = redis.NewScript(`
	if redis.call("get", KEYS[1]) == ARGV[1] then
		return redis.call("del", KEYS[1])
	end
	return 0
`)

func (s *RedisStore) Unlock(ctx context.Context, runID, token string) error {
	if err := releaseLock.Run(ctx, s.rdb, []string{lockKey(runID)}, token).Err(); err != nil {
		return fmt.Errorf("redis unlock %s: %w", lockKey(runID), err)
	}
	return nil
}
