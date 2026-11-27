# durable-refund-agent

An AI agent that handles refund tickets, and a small durable execution engine
(`justonce`) that stops it refunding the same customer twice.

Go · Upstash Redis · QStash, with an Upstash Workflow comparison at the end.

> **Status: under construction.** The engine is built in stages, each tagged
> `stage-0` through `stage-7`, so you can check out any point in the story.
> Stage 0 runs end to end: a working agent with no durability at all, which
> double-refunds the moment its deadline fires.

## What is here now

| Path | What it is |
|---|---|
| `provider/` | A fake payment provider: an append-only ledger, plus the idempotency rules a real one enforces |
| `llm/` | The chat-completions wire format. Knows nothing about tools, the database or the agent loop |
| `tools/` | The five functions the agent can run: `get_order`, `list_charges`, `get_refund_policy`, `issue_refund`, `send_email` |
| `agent/` | The loop. The only package importing both `llm` and `tools` |
| `cmd/provider/` | Serves the fake provider, with flags for each way it can misbehave |
| `cmd/mockllm/` | A deterministic stand-in for a chat-completions API, so demos repeat exactly |
| `cmd/seed/` | Creates `orders.db` and the two charges that make up the order #4512 case |
| `cmd/agent/` | `POST /tickets`, running the whole loop inline under a deadline |

Still to come: `justonce/` (the engine), `ui/`, and `workflow-ts/`.

## Running the stage 0 demo

Four processes, in this order. The provider holds its ledger in memory, so
restarting it means seeding again.

```sh
go run ./cmd/provider --addr :8081 --allow-over-refunds
go run ./cmd/mockllm  --addr :8082 --delay 2s
go run ./cmd/seed     --db orders.db --provider http://localhost:8081
go run ./cmd/agent    --addr :8080 --db orders.db --provider http://localhost:8081 \
                      --llm http://localhost:8082/v1 --timeout 10s
```

Then send a ticket twice, as a client whose first attempt timed out would:

```sh
curl -X POST localhost:8080/tickets -H 'Content-Type: application/json' \
  --data '{"message":"i was charged twice for order #4512"}'
```

Both attempts return `504` after ten seconds, with different `req` ids. The
ledger shows what happened anyway:

```sh
curl -s localhost:8081/ledger
```

```
ch_1 charge            150000
ch_2 charge            150000
rf_1 refund  ch_2      150000
rf_2 refund  ch_2      150000
```

`ch_2` was charged ₹1,500 and refunded ₹3,000. The customer was also emailed
zero times, because both runs died in the `send_email` model call.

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
ok  	github.com/pixperk/durable-refund-agent/llm
ok  	github.com/pixperk/durable-refund-agent/provider
ok  	github.com/pixperk/durable-refund-agent/tools
```

The race detector is not optional here. The provider's correctness rests on one
critical section covering an idempotency-key lookup *and* the append that
follows it, and a test suite that does not run with `-race` is not exercising
the concurrency it appears to.

Two tests are deliberately pinned to current, wrong behaviour, and are meant to
fail when it is fixed:

| Test | Why it exists |
|---|---|
| `tools.TestEveryRefundCallSendsADifferentKey` | The stage 0 bug. The key is generated inside the call, so two calls meaning one refund look like two refunds. Stage 3 derives it from the step instead, and this test has to be inverted then. |
| `provider.TestNoProtectionsReproduceTheDoubleRefund` | Prints the ledger under `-v`, so the failure in the post can be reproduced from the test suite alone. |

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
