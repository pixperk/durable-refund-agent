# durable-refund-agent

An AI agent that issues refunds, and a small durable execution engine called
`justonce` that stops it issuing the same one twice.

The agent reads a support ticket, looks up the order, checks the payment
ledger, refunds the surplus and emails the customer. Every one of those steps
can crash halfway. This repo is about what you have to build so that a crash,
a timeout, a retry or two servers racing each other cannot turn one refund
into three.

The post that goes with this repo walks through the same build, with the bugs
in the order they happened: [Designing a durable execution engine in Go so my
AI agent never refunds twice](https://www.pixperk.tech/blog/durable-execution-engine-in-go).

Also on [dev.to](https://dev.to/pixperk/designing-a-durable-execution-engine-in-go-so-my-ai-agent-never-refunds-twice-1h64) (hands-on, run it yourself),
[Medium](https://medium.com/@pixperk/designing-a-durable-execution-engine-in-go-so-my-ai-agent-never-refunds-twice-c664dde66d76) (the idea in plain words) and
[LinkedIn](https://www.linkedin.com/pulse/building-durable-execution-engine-so-my-refund-agent-never-mishra-coqhc/) (lessons for teams building agents).

---

## The idea in thirty seconds

An agent loop is a conversation with a model, held in RAM: the model only
asks, your code runs the tool and appends the result. One crash and that
conversation is gone, so the retry starts from the top and refunds again.

`justonce.Step` fixes that. It gives a step a name, looks the name up in a
shared store, and runs the work only if nothing is recorded:

```go
answer, err := justonce.Step(ctx, engine, "tool-4-0", func() (string, error) {
	return issueRefund(ctx, chargeID, amountPaise) // runs once, ever
})
```

Two rules make it work, and most of this repo is the consequence of them:

- **Step names must be deterministic.** `llm-4`, `tool-4-0`, `ticket`. A name
  built from a clock or a random number misses the lookup on every retry, and
  the run refunds again, quietly.
- **A recorded step is permanent.** Validate before you record, because
  anything handed to `Step` is what every later attempt will believe.

---

## Run it locally

No cloud account needed. The mock provider and mock model make the whole
demo reproducible offline. Each of the first three wants its own terminal.

```sh
go run ./cmd/provider --allow-over-refunds   # fake payment provider, :8081
go run ./cmd/mockllm  --delay 2s             # fake model,             :8082
go run ./cmd/mailer                          # fake mailbox,           :8083
go build -o ./bin/agent ./cmd/agent && ./bin/agent --timeout 10s --dev
```

Open <http://localhost:8080>. Under `--dev` there is an Orders page, and the
whole demo is set up from it: add an order, say what it is worth, say how many
times it was charged, then start a run against it.

![the orders page](docs/ui-orders.png)

Worth is the lever. An order charged twice for ₹1,500 has ₹1,500 of surplus
and the agent refunds it alone; the same order worth ₹2,500 crosses the
approval threshold and the run stops for a person. `needs approval` on a row
says which one you are about to get.

Everything there is also an endpoint, if you would rather not click:

```sh
curl -X POST localhost:8080/api/orders -H 'content-type: application/json' \
  -d '{"id":"4512","item":"headphones","amount_paise":150000,"charges":2}'

curl -X POST localhost:8080/tickets -H 'content-type: application/json' \
  -d '{"run_id":"r1","message":"i was charged twice for order 4512"}'
```

`--dev` also mounts a reset that empties the orders, the ledger, the mailbox
and every recorded run, so the next demo starts from nothing.

**`--dev` is off by default and belongs nowhere reachable.** These endpoints
write to the orders database and the provider's ledger. Without it they are
not mounted at all, and `cmd/seed` still seeds one order from the terminal.

### See the three things it exists for

Each takes about a minute, all from the browser.

**A replay.** Start the agent with `--timeout 10s` against `./cmd/mockllm
--delay 2s`. The run needs six model calls at two seconds each, so the first
attempt dies partway. Start a run with the same `run_id` again and watch the
counters in the log: `replayed=8 ran=3`. The second attempt replayed the eight
steps that already happened, including the refund, and ran only the three that
had not. One refund in the ledger, not two.

**A pause for a person.** On the Orders page, add an order worth ₹2,500
charged twice. Its row says `needs approval`, because refunding the ₹2,500
surplus would cross the ₹2,000 threshold. Start a run against it: the loop
suspends at a named event, releases the lock and stops. Nothing is held open.
Approve it from the run page and it carries on from exactly there.

**A race.** Start two runs with the same `run_id` at once. One takes the run
lock, the other gets a 409 and refuses. One refund, one email.

### Watch it survive a crash

The mock model takes 2s per call and the run needs six calls, so a 10s
timeout kills it partway. Send the same `run_id` twice:

```
level=ERROR msg="ticket ran out of time" run=r1 replayed=0 ran=8
level=INFO  msg="ticket done"            run=r1 replayed=8 ran=3
```

`replayed=8 ran=3` is the whole point. The second attempt replayed the eight
steps that already happened, including the refund, and only ran the three
that had not. The ledger holds one refund, not two.

Kill the process with `kill -9` between attempts and the counters stay the
same, as long as `REDIS_URL` is set. That is what the next section is for.

---

## Making it durable for real

Everything above works against an in-memory store, which dies with the
process. Two environment variables move it off the box.

| | |
|---|---|
| `REDIS_URL` | [Upstash Redis](https://upstash.com/docs/redis?utm_source=yashaswi-mishra). Step results, run locks and approval decisions go here instead of a map, so a second instance can replay what the first one did. |
| `QSTASH_TOKEN` | [QStash](https://upstash.com/docs/qstash?utm_source=yashaswi-mishra). `POST /tickets` records the ticket, publishes one message and answers 202. QStash then drives the run through `POST /runs/continue`, one round per message, retrying on its own. |

Both are optional and independent. With neither, the loop runs inside the
HTTP request and you retry by hand. See [`.env.example`](.env.example), which
explains every variable and the traps in each.

```sh
set -a; source .env; set +a
./bin/agent --timeout 10s
```

---

## Pausing for a person

A refund above ₹2,000 cannot be issued by the agent alone. The loop suspends
at a named event, the lock is released, and the run waits. Nothing is held
open: no goroutine, no connection, no process.

![a run blocked on a person](docs/ui-approval.png)

The event is named after the step, so it is as deterministic as everything
else. Two refunds in one run are two decisions, and approving one has not
approved the other.

```sh
curl -X POST localhost:8080/runs/needs_a_person/approve \
  -H 'content-type: application/json' \
  -d '{"event":"approval-tool-4-0","decision":"approved","by":"yashaswi"}'
```

![the same run after approval](docs/ui-approved.png)

The resume logs `replayed=9 ran=4`: nine steps came back from the store, four
new ones ran after the decision. A person who never answers is not a hang
either, because QStash is holding a delayed message that writes a rejection
when the window expires. Whichever arrives first wins, once, through a Lua
`SET NX PX`.

---

## The run inspector

![the run list](docs/ui-runs.png)

Every step in the order it was recorded, with the payment ledger and the
mailbox beside it, polling once a second. It is the fastest way to see a
replay actually replaying.

![a finished run](docs/ui-run.png)

---

## What is in here

| | |
|---|---|
| `justonce/` | The engine. `Step`, `WaitForEvent`, the `Store` interface, and two implementations of it: in-memory and Redis. No knowledge of agents or refunds. |
| `agent/` | The model loop. Decides when a call needs a person, before the step is recorded. |
| `tools/` | What the model may ask for: `get_order`, `list_charges`, `get_refund_policy`, `issue_refund`, `send_email`. Plus the surplus and approval gates. |
| `llm/`, `provider/`, `mailer/` | Clients, each with a fake you can run locally. |
| `ui/` | The inspector. Embedded in the binary, no build step. |
| `cmd/` | `agent` is the service, and `cmd/agent/orders.go` is the dev API behind `--dev`. `provider`, `mockllm`, `mailer` and `seed` are the local stand-ins. |

---

## Tests

```sh
go test ./... -race
```

The interesting ones are the refusals: that a refund is capped at the
surplus, that splitting one refund into five equal parts does not walk past
that cap, that a rejected refund stays rejected for the whole order, and that
QStash's retry budget outlives the run lock. A demo proves the model
behaved. These prove the guards hold when it does not.

The Redis tests need a real instance and are behind a build tag:

```sh
REDIS_URL=... go test ./justonce -tags=redis -race
```

---

## What this is not

It is built to be read, so some things a production engine needs are
deliberately absent:

- **The run lock is time-based, with no fencing token and no renewal.** The
  TTL is the round timeout plus a margin, so a stalled process can in
  principle outlive its own lock.
- **Step results are a verbatim copy of everything the agent touched**, which
  makes the step TTL a data retention window, not just a cleanup setting.
- **Dead letter replay is manual**, and there is no flow control. `maxTurns`
  is the only thing standing between a confused model and your bill.

If you want these solved for you, use [Upstash
Workflow](https://upstash.com/docs/workflow?utm_source=yashaswi-mishra). This repo is the long way
round, on purpose.

---

## Licence

MIT. See [LICENSE](LICENSE).
