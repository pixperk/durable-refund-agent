# durable-refund-agent

An AI agent that handles refund tickets, and a small durable execution engine
(`justonce`) that stops it refunding the same customer twice.

Go · Upstash Redis · QStash, with an Upstash Workflow comparison at the end.

> **Status: under construction.** The engine is built in stages, each tagged
> `stage-0` through `stage-7`, so you can check out any point in the story.
> Stage 1 runs end to end: steps are memoized in memory, so a retry under the
> same `run_id` resumes instead of refunding twice. Restart the process, or run
> a second copy of it, and the memory is gone.

## What is here now

| Path | What it is |
|---|---|
| `provider/` | A fake payment provider: an append-only ledger, plus the idempotency rules a real one enforces |
| `llm/` | The chat-completions wire format. Knows nothing about tools, the database or the agent loop |
| `tools/` | The five functions the agent can run: `get_order`, `list_charges`, `get_refund_policy`, `issue_refund`, `send_email` |
| `justonce/` | The engine. `Step` memoizes a step against a `Store`; `MemoryStore` is the stage 1 implementation |
| `agent/` | The loop. The only package importing both `llm` and `tools` |
| `cmd/provider/` | Serves the fake provider, with flags for each way it can misbehave |
| `cmd/mockllm/` | A deterministic stand-in for a chat-completions API, so demos repeat exactly |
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
| 10 | `tool-5-0` | `send_email` |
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

## Running the tests

```sh
go test ./... -race
```

```
ok  	github.com/pixperk/durable-refund-agent/agent
ok  	github.com/pixperk/durable-refund-agent/justonce
ok  	github.com/pixperk/durable-refund-agent/llm
ok  	github.com/pixperk/durable-refund-agent/provider
ok  	github.com/pixperk/durable-refund-agent/tools
```

Everything runs with no network and no Upstash account, which is most of why
`MemoryStore` exists. It outlives its own stage: from here on every engine and
agent test uses it, so the suite keeps running on a plane and does not break
when a token expires.

The race detector is not optional here. The provider's correctness rests on one
critical section covering an idempotency-key lookup *and* the append that
follows it, and a test suite that does not run with `-race` is not exercising
the concurrency it appears to.

Three tests are pinned to current behaviour rather than to desired behaviour,
and are meant to change when the behaviour does:

| Test | Why it exists |
|---|---|
| `tools.TestEveryRefundCallSendsADifferentKey` | The stage 0 bug. The key is generated inside the call, so two calls meaning one refund look like two refunds. Stage 3 derives it from the step instead, and this test has to be inverted then. |
| `provider.TestNoProtectionsReproduceTheDoubleRefund` | Prints the ledger under `-v`, so the failure in the post can be reproduced from the test suite alone. |
| `justonce.TestKeysCollideAcrossTheSeparator` | `key` joins `run_id` and the step name with a colon and escapes neither, so the engine cannot uniquely address a pair. What closes the hole is the handler validating `run_id` against `[A-Za-z0-9_-]{1,64}`, which is worth knowing before trusting the engine on its own. |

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
| `REDIS_URL` | Upstash Redis connection string |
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
