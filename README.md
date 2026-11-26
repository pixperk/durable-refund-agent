# durable-refund-agent

An AI agent that handles refund tickets, and a small durable execution engine
(`justonce`) that stops it refunding the same customer twice.

Go · Upstash Redis · QStash, with an Upstash Workflow comparison at the end.

> **Status: under construction.** The engine is built in stages, each tagged
> `stage-0` through `stage-7`, so you can check out any point in the story.
> Only the tests run today.

## What is here now

| Path | What it is |
|---|---|
| `provider/` | A fake payment provider: an append-only ledger, plus the idempotency rules a real one enforces |

Everything else in the layout below is still to be written.

## Running the tests

```sh
go test ./... -race
```

```
ok  	github.com/pixperk/durable-refund-agent/provider	1.4s
```

The race detector is not optional here. The provider's correctness rests on one
critical section covering an idempotency-key lookup *and* the append that
follows it, and a test suite that does not run with `-race` is not exercising
the concurrency it appears to.

## The shape it will take

```
cmd/
  agent/      the agent service: HTTP endpoints and the agent function
  provider/   thin main for the fake provider
  mockllm/    deterministic mock LLM, for repeatable demos
  seed/       creates orders.db and the two charges
justonce/     the engine: Step, Call, WaitForEvent, locks, suspend and resume
llm/          one LLM interface, two implementations (mock and Groq)
provider/     fake provider: ledger and idempotency
tools/        get_order, list_charges, get_refund_policy, issue_refund, send_email
agent/        the refund agent itself
ui/           server-rendered run timeline and ledger
scripts/      one crash, duplicate, or kill-and-resume demo per stage
workflow-ts/  the same agent on Upstash Workflow, for comparison
```

Running a demo will mean starting the provider, seeding, then starting the
agent, in that order. The ledger lives in memory, so every provider restart
gives you a clean one.

### Configuration

| Variable | Purpose |
|---|---|
| `REDIS_URL` | Upstash Redis connection string |
| `QSTASH_TOKEN` | Publishing token |
| `QSTASH_CURRENT_SIGNING_KEY`, `QSTASH_NEXT_SIGNING_KEY` | Verifying `Upstash-Signature` on every endpoint QStash calls |
| `PUBLIC_URL` | Where QStash reaches this service |
| `LLM_MODE` | `mock` (default) or `groq` |
| `LLM_MODEL` | Groq model, for example `openai/gpt-oss-20b` |
| `GROQ_API_KEY` | Only needed when `LLM_MODE=groq` |

QStash cannot reach `localhost`, so local development needs either the QStash
development server or a tunnel.

## Licence

TBD.
