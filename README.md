# durable-refund-agent

An AI agent that handles refund tickets, and a small durable execution engine
(`justonce`) that stops it refunding the same customer twice.

Go · Upstash Redis · QStash, with an Upstash Workflow comparison at the end.

> **Status: under construction.** The engine is built in stages, each tagged
> `stage-0` through `stage-7`, so you can check out any point in the story.
> Stage 3 runs end to end. Steps are memoized in Upstash Redis, so a retry under
> the same `run_id` resumes after a restart and on an instance that has never
> seen the run. A refund and an email each carry an idempotency key derived
> from the step, so a side effect that happened but was never recorded is not
> repeated. And a run lock means two attempts of one run cannot execute at once.

## What is here now

| Path | What it is |
|---|---|
| `provider/` | A fake payment provider: an append-only ledger, plus the idempotency rules a real one enforces |
| `llm/` | The chat-completions wire format. Knows nothing about tools, the database or the agent loop |
| `tools/` | The five functions the agent can run: `get_order`, `list_charges`, `get_refund_policy`, `issue_refund`, `send_email` |
| `justonce/` | The engine. `Step` memoizes a step against a `Store`, which also carries the run lock. `MemoryStore` is stage 1, `RedisStore` is stage 2 |
| `agent/` | The loop. The only package importing both `llm` and `tools` |
| `cmd/provider/` | Serves the fake provider, with flags for each way it can misbehave |
| `cmd/mockllm/` | A deterministic stand-in for a chat-completions API, so demos repeat exactly |
| `mailer/` | A fake transactional email service, modelled on Resend: idempotency keys, 24h retention, 409 on a key reused with a different payload |
| `cmd/mailer/` | Serves the fake mailer, with flags for each way it can misbehave |
| `cmd/seed/` | Creates `orders.db` and the two charges that make up the order #4512 case |
| `cmd/agent/` | `POST /tickets`, running the whole loop inline under a deadline |

Still to come: `ui/` and `workflow-ts/`.

## A run is eleven steps

Every demo here is a claim about which of these repeated.

| # | Step | What it does |
|---|---|---|
| 1 | `llm-1` | Model asks for the order |
| 2 | `tool-1-0` | `get_order` reads 4512 from SQLite |
| 3 | `llm-2` | Model asks for the charges |
| 4 | `tool-2-0` | `list_charges` returns `ch_1` and `ch_2` |
| 5 | `llm-3` | Model asks for the policy |
| 6 | `tool-3-0` | `get_refund_policy` returns a constant |
| 7 | `llm-4` | Model asks to refund `ch_2` |
| 8 | `tool-4-0` | **`issue_refund` moves the money** |
| 9 | `llm-5` | Model asks to send the email |
| 10 | `tool-5-0` | `send_email` posts to the mailer with `email:{run}:{step}` |
| 11 | `llm-6` | Model writes the final answer |

With `--delay 2s` the four model calls put step 8 at about eight seconds, step 9
starts there, and a ten second deadline cuts it. So a first attempt finishes
eight steps, having already moved the money, and never sends the email.

## Running the stage 1 demo

Four processes. The provider holds its ledger in memory, so restarting it means
seeding again. Build the agent rather than `go run`-ing it, for the reason in
the next section.

```sh
go build -o ./bin/agent ./cmd/agent

go run ./cmd/provider --addr :8081 --allow-over-refunds
go run ./cmd/mailer   --addr :8083
go run ./cmd/mockllm  --addr :8082 --delay 2s
go run ./cmd/seed     --db orders.db --provider http://localhost:8081
./bin/agent           --addr :8080 --db orders.db --provider http://localhost:8081 \
                      --llm http://localhost:8082/v1 --timeout 10s
```

`run_id` is required and the server will not invent one, because an id minted
here would be new on every attempt and a retry would be a fresh run.

```sh
curl -s -X POST localhost:8080/tickets -H 'Content-Type: application/json' \
  --data '{"run_id":"r1","message":"i was charged twice for order 4512"}'
```

Send it twice, as a client whose first attempt timed out would. The first
returns `504` after ten seconds. The second returns `200` after four:

```
level=ERROR msg="ticket ran out of time" req=3CPSR3QD run=r1 replayed=0 ran=8 took=10.001161292s
level=INFO  msg="ticket done"            req=BUVVTPUA run=r1 replayed=8 ran=3 took=4.003954084s
```

```sh
curl -s localhost:8081/ledger | jq -c '.[] | {id, kind, charge_id, amount_paise}'
```

```
{"id":"ch_1","kind":"charge","charge_id":null,"amount_paise":150000}
{"id":"ch_2","kind":"charge","charge_id":null,"amount_paise":150000}
{"id":"rf_1","kind":"refund","charge_id":"ch_2","amount_paise":150000}
```

One refund, and it is the *first* attempt's. The second attempt never called the
provider; it replayed step 8's stored result. Steps 9 to 11 are the three that
ran, which is the whole of that four seconds.

The stage 0 double refund is at the `stage-0` tag, where none of this exists.

### Where stage 1 stops working

The store is a `map` in one process. Both of these produce `rf_1` *and* `rf_2`
on the same charge:

```sh
# the retry lands on a second instance, which never had the map
./bin/agent --addr :8090 --db orders.db --provider http://localhost:8081 \
            --llm http://localhost:8082/v1 --timeout 10s

curl -s -X POST localhost:8080/tickets -H 'Content-Type: application/json' \
  --data '{"run_id":"r3","message":"i was charged twice for order 4512"}'
curl -s -X POST localhost:8090/tickets -H 'Content-Type: application/json' \
  --data '{"run_id":"r3","message":"i was charged twice for order 4512"}'
```

Nothing crashed, nothing restarted, and the client did everything right. The
second instance reports `replayed=0 ran=8` and does the refund again. It also
returns `504`, because it is redoing all eight steps inside the same ten
seconds, so a retry to the wrong instance loses money *and* fails.

Killing the agent between attempts does the same thing for the more obvious
reason. **Kill the built binary, not a `go run`:** `kill` on `go run` kills the
wrapper and leaves the compiled child holding the port, so the retry hits the
original process, replays from its live map, and the demo appears to prove
durability it does not have.

The map does not fail to be durable. It fails to be *reachable*, and death and
distance are the same kind of unreachable. That is the argument for a shared
store rather than for a disk.

### Why those two flags matter

`--delay 2s` is load-bearing. Turn *N*'s reply arrives at *N* × delay, the
refund is turn 4 and the final answer is turn 6, so the deadline has to land
between them. At `--delay 3s` a ten second deadline kills the run before any
refund happens, which proves nothing.

`--allow-over-refunds` is also load-bearing, and worth being plain about. The
idempotency key is random on every call at this stage, so the provider's key
lookup never matches. What stops the second refund by default is the
*refundable* guard: `ch_2` has ₹1,500 charged and ₹1,500 already refunded, so a
second full refund is refused as a 422.

That guard is a conservation rule, not duplicate detection. It catches this
duplicate only because the duplicate happens to be for the full charge. Two
duplicated *partial* refunds that together stay under the charge pass straight
through with the ledger still positive and nothing notices. Turning it off is
not rigging the demo; it is removing incidental protection so the actual
problem is visible.

## Stage 2: the same demo against Upstash Redis

Get a database at [console.upstash.com/redis](https://console.upstash.com/redis),
open **Connect → TCP**, and copy the connection string into `.env`:

```
REDIS_URL=rediss://default:YOUR_TOKEN@YOUR_ENDPOINT:YOUR_PORT
```

Two things that cost an hour each if you get them wrong. The scheme must be
`rediss://`, because go-redis decides on TLS from the scheme alone and Upstash
has TLS on permanently, so a `redis://` URL fails with an error that never
mentions TLS. And **the token is the password**; there is no separate one, so it
goes in the password position. Do not tick "Read-Only Token", or `Get` will work
and `Set` will fail, which looks like the engine never memoizing anything.

Nothing in Go reads a `.env` file by itself. Load it into the shell:

```sh
set -a; source .env; set +a
./bin/agent --timeout 10s
```

```
msg="step store ready" backend=redis addr=....upstash.io:6379 step_ttl=168h0m0s
```

Now run either break from the section above, killing the process or posting the
retry to a second instance, and the run resumes instead of refunding twice:

```
msg="ticket ran out of time" req=4IJDGUEX run=act2 replayed=0 ran=8 took=10.001410667s
msg="ticket done"            req=6RS34VDK run=act2 replayed=8 ran=3 took=4.339015291s
```

```
{"id":"rf_1","kind":"refund","charge_id":"ch_2","amount_paise":150000}
```

One refund. The second attempt also *succeeds*, where stage 1's returned another
`504`, and `tool-5-0` now holds `{"sent":true,...}`. Across every stage 1 run the
customer was emailed zero times, because every attempt died in `llm-5`.

### What it costs

Measured against a real database: a **278ms** connection handshake once at boot,
then about **32ms** per warm command. A replay of eight steps plus three new ones
adds **374ms**, taking that second attempt from stage 1's `4.0039s` to `4.3782s`.

That overhead matters for one reason. The first attempt now spends about 500ms in
Redis, so the refund lands at roughly 8.5s against a ten second deadline instead
of 8.0s. **Pick a region near you.** At 200ms per command the refund lands past
the deadline and never happens, and the demo proves nothing. The `--delay 2s` and
`--timeout 10s` pair was tuned against a zero-latency store.

### Why the TTL is seven days

`--step-ttl` defaults to 168h. It is chosen, not derived.

The floor is how long a run may legitimately be suspended, and human approval
gets a 24 hour window later in the series. It needs more headroom than that
looks like, because **the TTL is per key and never refreshed**: a run does not
expire as a unit, it erodes from the front, with `llm-1` dying 168 hours after
`llm-1` was written whatever the run is doing at the time.

The ceiling is not cost, it is contents. A step result is a verbatim copy of
whatever the agent touched, including `{"sent":true,"to":"customer@example.com"}`,
so the TTL is a **data retention window**. Seven days clears the floor and
survives a weekend, so a run that broke on Friday is still inspectable on Monday.

## Stage 3: the gap the store cannot close

Two failures survive a perfect store, and they need different fixes.

### A side effect that happened and was never recorded

The provider commits the refund, then stalls past the agent's deadline. `Step`
returns before `Set`, so the step is never written, and the retry runs it again.

```sh
go run ./cmd/provider --allow-over-refunds --slow-refunds 8s
go run ./cmd/mailer
go run ./cmd/mockllm
go run ./cmd/seed
./bin/agent --timeout 5s
```

```sh
for i in 1 2 3; do
  curl -s -w ' <- %{http_code}\n' -X POST localhost:8080/tickets \
    -H 'content-type: application/json' \
    -d '{"run_id":"r4","message":"i was charged twice for order 4512"}'
done
```

Before the fix, three attempts and three refunds:

```
replayed=0 ran=7   504
replayed=7 ran=0   504
replayed=7 ran=0   504
```

**`replayed=7 ran=0` while the ledger grows.** The engine reports that it did no
work at all on an attempt that issued a refund, and it is not lying: the only
evidence anything happened was in a response it never received.

The cause was in `tools.IssueRefund`, which built its idempotency key with
`rand.Text()` *inside* the call. A fresh key per call means two calls meaning
one refund look like two refunds. The key now comes from the step:

```
Idempotency-Key: refund:{runID}:{stepName}
```

Identical on every attempt, because the run id and the step name both are.
`tools.WithStepKey` puts it on the context in the agent's closure, which is the
only place holding both halves. `IssueRefund` **fails** when it is absent rather
than falling back to a random key, because a fallback would restore the bug the
first time a caller forgot.

Afterwards, the same three commands:

```
replayed=0  ran=7   504   took=5.00127225s
replayed=7  ran=4   200   took=384.062292ms
replayed=11 ran=0   200   took=279.983209ms
```

One refund. The second attempt is also **thirteen times faster**, because the
provider's 8 second stall is gated on actually creating something and a
deduplicated reply skips it. The fix removes the cause of the timeout, not just
the duplicate.

### Two attempts of one run at the same time

```sh
go run ./cmd/provider --allow-over-refunds
./bin/agent --timeout 60s
```

```sh
for i in 1 2; do
  curl -s -X POST localhost:8080/tickets -H 'content-type: application/json' \
    -d '{"run_id":"r6","message":"i was charged twice for order 4512"}' &
done
wait
```

The `&` matters. Run these sequentially and the first finishes in 600ms, the
second replays everything, and nothing goes wrong.

**One refund, two emails.** The idempotency key holds under concurrency, because
both requests compute the same key and the provider's lookup and append are one
critical section. `send_email` has no key and nothing else protects it.

That is the argument for a run lock rather than a key per step: the key protects
exactly one step, and you owe one for every step that touches the outside world,
forever. The next tool someone adds is a coin flip.

`--racy-idempotency` makes it worse on purpose. It splits the provider's key
lookup from the append, so two concurrent requests both miss and both create:

```sh
go run ./cmd/provider --allow-over-refunds --racy-idempotency
```

Two refunds. No real payment provider behaves this way — Stripe returns 409
Conflict while a key is still in flight — but from the outside you cannot tell
which kind you are calling, because both answer 201 the first time.

### The lock

`SET NX PX` to take it, a Lua compare-and-delete to release it:

```lua
if redis.call("get", KEYS[1]) == ARGV[1] then
    return redis.call("del", KEYS[1])
end
return 0
```

The acquire needs no script because Redis ships that conditional as the `NX`
flag. There is no "delete if equal" flag, so the release is a script. A `GET`
then `DEL` would let a holder whose lease expired delete the lock of whoever
took it next.

The token is random, and it is the **only** identifier in this engine that must
never repeat. Everything else has to be deterministic.

With the lock, against the racy provider, the loser gets a 409:

```
level=INFO msg="ticket received" req=ISY7R7FW run=r8
level=INFO msg="ticket received" req=DLBBJNHK run=r8
level=WARN msg="run is already in flight, refusing" req=DLBBJNHK run=r8
level=INFO msg="email sent" to_domain=example.com
level=INFO msg="ticket done" req=ISY7R7FW run=r8 replayed=0 ran=11
```

One run, one refund, one email.

**The lock is not the safety mechanism.** Its TTL can expire while work is still
in flight, and then it has told you a lie. What makes the money safe is the
idempotency key, which holds whether the lock worked or not. The lock stops
waste and covers the steps that do not have a key yet.

### The email needed both

The lock fixes concurrency: two attempts cannot overlap, so the customer gets
one email. It does nothing about a **sequential** retry where an attempt sent
the mail and died before `tool-5-0` was recorded, because those two attempts
never overlapped.

So `send_email` carries a key too, `email:{runID}:{stepName}`, and `cmd/mailer`
deduplicates on it the way `cmd/provider` does. The mailer is modelled on
Resend, which documents an `Idempotency-Key` header and keeps keys for 24 hours.

```sh
go run ./cmd/mailer --slow-sends 8s --ignore-idempotency   # a mailer with no deduplication
./bin/agent --timeout 5s
```

Two attempts, two emails. Drop `--ignore-idempotency` and the second attempt
sends the key the mailer already has:

```
replayed=0 ran=9   504
replayed=9 ran=2   200   took=296.716417ms
  msg="email already sent, replayed" step=...:tool-5-0
```

One email, and the retry finishes rather than timing out again.

**The TTLs do not line up, and that is a real gap.** Resend keeps keys for 24
hours and `justonce` keeps step results for seven days. A retry that lands in
between finds the step gone from Redis *and* the key gone from the mailer, and
sends a second email. `mailer.TestAnExpiredKeySendsAgain` pins it with a
controlled clock. Nothing on our side can prevent it.

## Running the tests

```sh
go test ./... -race
```

```
ok  	github.com/pixperk/durable-refund-agent/agent
ok  	github.com/pixperk/durable-refund-agent/justonce
ok  	github.com/pixperk/durable-refund-agent/llm
ok  	github.com/pixperk/durable-refund-agent/mailer
ok  	github.com/pixperk/durable-refund-agent/provider
ok  	github.com/pixperk/durable-refund-agent/tools
```

That run tests `RedisStore` not at all, and says so: a build without the `redis`
tag prints a skip naming what was left out, so a green fast suite cannot quietly
hide the gap. To test against a real database:

```sh
set -a; source .env; set +a
go test -tags=redis ./justonce/... -race -count=1
```

Each test gets its own run id and cleans up after itself, so they run in
parallel against one database and leave nothing behind. The run lock has its
own set: a second holder refused, a wrong-token release keeping the lock, the
right token releasing it, the TTL actually being set, the lock key staying out
of the step keyspace, and ten goroutines racing for one run with exactly one
winner.

The one that matters most is `TestAMissIsNotAnError`: go-redis reports a missing key as `redis.Nil`,
and returning that as an error makes every first attempt look like a broken
store, so the agent would refuse every ticket it had not seen before.

Everything else runs with no network and no Upstash account, which is most of why
`MemoryStore` exists. It outlives its own stage: from here on every engine and
agent test uses it, so the suite keeps running on a plane and does not break
when a token expires.

The race detector is not optional here. The provider's correctness rests on one
critical section covering an idempotency-key lookup *and* the append that
follows it, and a test suite that does not run with `-race` is not exercising
the concurrency it appears to.

Three tests are pinned to current behaviour rather than to desired behaviour,
and are meant to change when the behaviour does. A fourth, `tools.TestEveryRefundCallSendsADifferentKey`, pinned the stage 0 random key
until stage 3 and has now inverted into
`tools.TestEveryRefundCallForOneStepSendsTheSameKey`:

| Test | Why it exists |
|---|---|
| `provider.TestNoProtectionsReproduceTheDoubleRefund` | Prints the ledger under `-v`, so the failure in the post can be reproduced from the test suite alone. |
| `justonce.TestKeysCollideAcrossTheSeparator` | `key` joins `run_id` and the step name with a colon and escapes neither, so the engine cannot uniquely address a pair. What closes the hole is the handler validating `run_id` against `[A-Za-z0-9_-]{1,64}`, which is worth knowing before trusting the engine on its own. |
| `justonce.TestSetOverwrites` | `Set` is a plain `SET`, so a second write to a finished step replaces it. `Step` reads before it writes, and since stage 3 the run lock stops two attempts overlapping, so nothing reaches it. It stays pinned because the safety is the lock's, not the store's, and a lock whose TTL expires hands the problem straight back. |

## The shape it will take

```
cmd/
  agent/      the agent service: HTTP endpoints and the agent function
  provider/   thin main for the fake provider
  mockllm/    deterministic mock LLM, for repeatable demos
  seed/       creates orders.db and the two charges
justonce/     the engine: Step, Call, WaitForEvent, locks, suspend and resume
llm/          the chat-completions wire format
provider/     fake provider: ledger and idempotency
tools/        get_order, list_charges, get_refund_policy, issue_refund, send_email
agent/        the refund agent itself
ui/           server-rendered run timeline and ledger
scripts/      one crash, duplicate, or kill-and-resume demo per stage
workflow-ts/  the same agent on Upstash Workflow, for comparison
```

### Configuration

Flags cover everything needed for a local demo. These are for the stages that
reach Upstash, and for pointing the agent at a real model.

| Variable | Purpose |
|---|---|
| `GROQ_API_KEY` | Read by `cmd/agent`. Never a flag, because a flag lands in shell history and in `ps` output |
| `REDIS_URL` | Upstash Redis connection string, from Connect → TCP. Must be `rediss://`, and the console's Token is the password. Unset means the in-memory store |
| `QSTASH_TOKEN` | Publishing token |
| `QSTASH_CURRENT_SIGNING_KEY`, `QSTASH_NEXT_SIGNING_KEY` | Verifying `Upstash-Signature` on every endpoint QStash calls |
| `PUBLIC_URL` | Where QStash reaches this service |

To use a real model instead of the mock, point `cmd/agent` at Groq and set the
key:

```sh
export GROQ_API_KEY=...
go run ./cmd/agent --llm https://api.groq.com/openai/v1 --model openai/gpt-oss-20b
```

QStash cannot reach `localhost`, so the later stages need either the QStash
development server or a tunnel.

## Licence

TBD.
