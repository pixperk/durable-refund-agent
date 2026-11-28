// Command agent serves the refund agent over HTTP.
//
// POST /tickets accepts one ticket, keyed by the caller's run_id. Every step is
// memoized against that id, so an attempt that stops partway replays what
// finished and resumes the rest.
//
// Set REDIS_URL and the steps go to Upstash Redis, so a restart or a second
// instance replays them. Leave it unset and the store is a map in this
// process, which is stage 1: a restart or a second copy finds nothing to
// replay and does the whole run again.
//
// Set QSTASH_TOKEN and the service stops running the loop inline. POST /tickets
// then records the ticket, publishes one message and answers 202, and QStash
// drives the run through POST /runs/continue, one round per delivery, until a
// round returns the final answer. Leave it unset and /tickets runs the loop in
// the request, which is stage 3: a run that outlives the deadline moves again
// only when the client retries.
//
// Run order for a demo is provider, mailer, mockllm, seed, then this.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"crypto/rand"

	"github.com/pixperk/durable-refund-agent/agent"
	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/llm"
	"github.com/pixperk/durable-refund-agent/tools"
	"github.com/pixperk/durable-refund-agent/ui"

	_ "modernc.org/sqlite"
)

// a ticket body larger than this is not a support message.
const maxBody = 64 << 10

// unlockTimeout bounds releasing the run lock on a context that is already
// finished with.
const unlockTimeout = 5 * time.Second

// lockMargin is how much longer than one round the run lock lives.
//
// It is small on purpose. The handler releases the lock on every path it
// returns through, so the ttl only decides how long a crashed invocation blocks
// the run, and that wants to be short: a 409 costs one of QStash's deliveries,
// and a generous margin here spends the whole budget refusing a run nobody is
// working on. It only has to outlast writing the response.
const lockMargin = 5 * time.Second

// runIDPattern bounds a value that arrives in the request body, goes into every
// log line for the run, and from stage 2 onwards becomes part of a redis key.
// 64 characters holds a uuid or a ulid with room to spare, and the character
// set leaves no way to smuggle in a separator, a newline or a key that
// addresses something else.
var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// errRunLocked says another invocation holds this run's lock. It is a refusal
// rather than a failure, and the two callers answer it differently: a client
// gets a 409 and decides for itself, QStash gets a 409 and delivers again.
var errRunLocked = errors.New("this run is already being worked on")

type server struct {
	agent *agent.Agent
	// one store for the process. built per request it would memoize nothing,
	// and the engine would look broken rather than merely not durable.
	store   justonce.Store
	timeout time.Duration

	// lockTTL bounds how long a run stays locked by an invocation that never
	// returns. It covers one invocation, not the whole run: a suspended run has
	// returned and released. Too short and a slow invocation loses its lock
	// while still working; too long and a crashed one blocks the run.
	lockTTL time.Duration

	// queue is nil when QSTASH_TOKEN is unset, and that nil is what selects
	// stage 3 behaviour in handleTicket rather than a flag or a mode constant.
	queue *queue

	// the two fake services, read only by the inspector's side panes. The
	// agent reaches the provider through a tool and the mailer through a tool;
	// these are here so a page can show what those tools did.
	providerURL string
	mailerURL   string

	// db is the orders database. The tools hold their own handle to it; this
	// one is here for the dev API, which is the only thing that writes to it.
	db *sql.DB

	// dev decides whether the order endpoints exist at all. Off by default,
	// because they write to the orders database and the ledger.
	dev bool
}

func main() {
	if err := run(); err != nil {
		slog.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		addr      = flag.String("addr", ":8080", "listen address")
		dbPath    = flag.String("db", "orders.db", "path to the orders database")
		provider  = flag.String("provider", "http://localhost:8081", "base url of the fake provider")
		mailerURL = flag.String("mailer", "http://localhost:8083", "base url of the fake email service")
		llmURL    = flag.String("llm", "http://localhost:8082/v1", "base url of the chat completions api")
		model     = flag.String("model", "mock", "model name to send; openai/gpt-oss-20b against groq")
		timeout   = flag.Duration("timeout", 10*time.Second,
			"deadline for one round, imitating a serverless limit")
		stepTTL = flag.Duration("step-ttl", justonce.DefaultTTL,
			"how long a step result lives in redis; must exceed the longest a run can take")
		approvalFor = flag.Duration("approval-window", approvalWindow,
			"how long a run waits for a person before the timer rejects it")
		dev = flag.Bool("dev", false,
			"mount the order endpoints the inspector needs to seed a demo; they write to the orders database and the ledger, so never in anything reachable")
	)
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	// a day is right in production and useless in a demo, where the whole
	// point is to watch the timer fire.
	approvalWindow = *approvalFor

	db, err := openOrders(*dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	// the key comes from the environment, never a flag: a flag lands in shell
	// history, in ps output, and in anything that logs a command line.
	apiKey := os.Getenv("GROQ_API_KEY")

	// the url comes from the environment for the same reason as the api key: a
	// flag lands in shell history and in ps output, and this one carries the
	// token that is also the password.
	store, closeStore, err := openStore(context.Background(), os.Getenv("REDIS_URL"), *stepTTL)
	if err != nil {
		return err
	}
	defer closeStore()

	// the token and the signing keys come from the environment too, and for the
	// same reason. this one refuses to start if it is half configured.
	q, err := openQueue(*timeout)
	if err != nil {
		return err
	}

	prov := tools.NewProviderClient(*provider, nil)
	reg := tools.New(
		tools.GetOrder(db),
		tools.ListCharges(prov),
		tools.GetRefundPolicy(),
		// the orders database as well as the provider: the surplus on an order
		// is what was charged less what the order is worth, and no single
		// service holds both halves of that.
		tools.IssueRefund(prov, db),
		// send_email now has a downstream that deduplicates, exactly as
		// issue_refund does, so it carries the same kind of key.
		tools.SendEmail(slog.Default(), tools.NewMailerClient(*mailerURL, nil)),
	)

	s := &server{
		agent:       agent.New(llm.NewClient(*llmURL, *model, apiKey), reg),
		store:       store,
		timeout:     *timeout,
		lockTTL:     *timeout + lockMargin,
		queue:       q,
		providerURL: strings.TrimSuffix(*provider, "/"),
		mailerURL:   strings.TrimSuffix(*mailerURL, "/"),
		db:          db,
		dev:         *dev,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /tickets", s.handleTicket)
	if q != nil {
		// mounted only when the signing keys are there. an endpoint that drives
		// refunds and cannot verify a signature is an endpoint anyone who
		// learns the url can drive.
		mux.HandleFunc("POST /runs/continue", s.handleContinue)
		// the timer's half of the approval race. Signed like any other
		// delivery, and verified against its own url rather than the
		// continue endpoint's.
		mux.HandleFunc("POST /runs/timeout", s.handleTimeout)
	}

	// a person's half. Not signed by QStash, because a person is not QStash:
	// this is the endpoint the inspector's buttons call, and in anything real
	// it is the one that would sit behind your staff login.
	mux.HandleFunc("POST /runs/{id}/approve", s.handleApprove)

	// the inspector. read only, and it reads the same store the engine writes,
	// so there is nothing for the page to disagree with.
	mux.HandleFunc("GET /api/runs", s.handleAPIRuns)
	mux.HandleFunc("GET /api/runs/{id}", s.handleAPIRun)

	// the dev API. Mounted only under --dev: these write to the orders
	// database, the ledger and the mailbox, and one of them empties the step
	// store. A reader is harmless; a writer reachable from outside is not.
	mux.HandleFunc("GET /api/dev", s.handleDevMode)
	if *dev {
		mux.HandleFunc("GET /api/orders", s.handleOrders)
		mux.HandleFunc("POST /api/orders", s.handleCreateOrder)
		mux.HandleFunc("PATCH /api/orders/{id}", s.handleUpdateOrder)
		mux.HandleFunc("DELETE /api/orders/{id}", s.handleDeleteOrder)
		mux.HandleFunc("POST /api/orders/{id}/charges", s.handleAddCharge)
		mux.HandleFunc("POST /api/reset", s.handleReset)
	}

	mux.Handle("GET /", ui.Handler())

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// must outlast the per-round deadline, or the server cuts the response
		// off before the handler can report that it ran out of time.
		WriteTimeout:   *timeout + 15*time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 1 << 20,
		ErrorLog:       slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *addr, err)
	}

	slog.Info("agent listening",
		"addr", ln.Addr().String(),
		"db", *dbPath,
		"provider", *provider,
		"mailer", *mailerURL,
		"llm", *llmURL,
		"model", *model,
		"round_timeout", *timeout,
		// which of the two shapes is running, in the line a screenshot shows.
		"tickets", ticketMode(q),
		"approval_window", approvalWindow,
		// whether a key is set, never the key.
		"api_key_set", apiKey != "",
		// loud, because it is a writable surface.
		"dev_endpoints", *dev,
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errs := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("serve: %w", err)
			return
		}
		errs <- nil
	}()

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
	}

	// a fresh context: ctx is already cancelled, and passing it would give
	// Shutdown no time at all and kill the round still in flight.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), *timeout+5*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return <-errs
}

func ticketMode(q *queue) string {
	if q == nil {
		return "inline"
	}
	return "queued"
}

// openOrders opens the database and proves it is there. sql.Open is lazy, so
// without the ping a wrong --db path surfaces as a confusing tool failure three
// turns into a run instead of at startup.
func openOrders(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}

	// one connection: sqlite serialises writers anyway, and a demo that returns
	// "database is locked" teaches the wrong lesson.
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("opening %s (did you run cmd/seed?): %w", path, err)
	}

	var orders int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM orders`).Scan(&orders); err != nil {
		db.Close()
		return nil, fmt.Errorf("reading orders from %s (did you run cmd/seed?): %w", path, err)
	}
	slog.Info("orders database ready", "path", path, "orders", orders)
	return db, nil
}

type ticket struct {
	RunID   string `json:"run_id"`
	Message string `json:"message"`
}

func (s *server) handleTicket(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeTicket(w, r)
	if !ok {
		return
	}

	// reqID identifies this attempt, req.RunID identifies the work. two retries
	// of one ticket carry the same run and different reqs, and that pair is what
	// makes a replay legible in the log.
	reqID := rand.Text()[:8]

	log := slog.With("req", reqID, "run", req.RunID)
	log.Info("ticket received", "chars", len(req.Message))

	if s.queue != nil {
		s.enqueueTicket(w, r, log, reqID, req)
		return
	}
	s.runTicketInline(w, r, log, reqID, req)
}

func decodeTicket(w http.ResponseWriter, r *http.Request) (ticket, bool) {
	var req ticket
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
		return ticket{}, false
	}
	if req.Message == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message is required"})
		return ticket{}, false
	}
	if req.RunID == "" {
		// the server cannot mint this. an id generated here would be new on
		// every attempt, so a retry would be a fresh run and would redo
		// everything, which is the failure the engine exists to stop.
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "run_id is required"})
		return ticket{}, false
	}
	if !runIDPattern.MatchString(req.RunID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "run_id must be 1 to 64 characters of letters, digits, underscore or hyphen",
		})
		return ticket{}, false
	}
	return req, true
}

// runTicketInline is stage 3: the whole loop inside the request.
//
// It is kept so every demo before stage 4 still runs with no QStash account,
// and because the two handlers side by side are the point. The work is the
// same, the deadline is the same, and the only difference is who is left
// holding the run when the deadline arrives. Here it is the client.
func (s *server) runTicketInline(w http.ResponseWriter, r *http.Request, log *slog.Logger, reqID string, req ticket) {
	// the deadline a serverless platform would impose. the agent sets none of
	// its own, so this is the only thing bounding the loop.
	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	answer, err := s.round(ctx, log, req.RunID, func() (string, error) { return req.Message, nil })

	switch {
	case errors.Is(err, errRunLocked):
		// 409 rather than a wait: holding a connection open for a run we cannot
		// see is worse than telling the caller to come back. this is also what
		// stripe answers when an idempotency key is still in flight.
		log.Warn("run is already in flight, refusing")
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "this run is already being worked on",
			"req":   reqID,
			"run":   req.RunID,
		})
	case errors.Is(err, context.DeadlineExceeded):
		// what the loop did before this moment has already happened in the
		// provider and in the customer's inbox. the difference from stage 0 is
		// that it is now written down: retry under the same run and the steps
		// below replay instead of happening twice.
		log.Error("ticket ran out of time", "err", err)
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{
			"error": "the agent ran out of time",
			"req":   reqID,
			"run":   req.RunID,
		})
	case err != nil:
		log.Error("ticket failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": err.Error(),
			"req":   reqID,
			"run":   req.RunID,
		})
	default:
		log.Info("ticket done")
		writeJSON(w, http.StatusOK, map[string]string{
			"answer": answer,
			"req":    reqID,
			"run":    req.RunID,
		})
	}
}

// round runs one round of a run under the run lock.
//
// It is the only place that drives the agent, so both shapes get the same
// guarantees: one invocation of a run at a time, the ticket replayed rather
// than re-read, and the lock released before round returns. That last part
// matters to the caller that publishes the next round, because a lock still
// held at that moment turns the next delivery into a 409 it did not need.
//
// ticket produces the ticket text the first time the run reaches this point.
// Afterwards the step replays and the function is never called, which is why
// the continue path can pass one that only returns an error.
func (s *server) round(ctx context.Context, log *slog.Logger, runID string, ticket func() (string, error)) (string, error) {
	// the token is random on purpose, and it is the only identifier here that
	// must never repeat: it is what proves the lock is still ours when we come
	// to release it. every other name in this engine has to be deterministic,
	// and this one has to not be.
	token := rand.Text()
	locked, err := s.store.TryLock(ctx, runID, token, s.lockTTL)
	if err != nil {
		return "", fmt.Errorf("taking the run lock: %w", err)
	}
	if !locked {
		return "", errRunLocked
	}
	defer func() {
		// the same hazard as the step save, for the same reason. by now ctx is
		// very likely cancelled or past its deadline, and an Unlock on a dead
		// context fails, which leaves the run locked until the ttl expires.
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), unlockTimeout)
		defer rcancel()

		if err := s.store.Unlock(rctx, runID, token); err != nil {
			log.Error("could not release the run lock", "err", err, "ttl", s.lockTTL)
		}
	}()

	// a fresh handle per attempt, the shared store behind it. the handle holds
	// the step names this attempt has claimed; the store holds the results.
	engine := justonce.New(runID, s.store)

	// the ticket is a step like any other, so the first round records it and
	// every round after replays it. that is the whole reason a continue message
	// can carry a run id and nothing else.
	message, err := justonce.Step(ctx, engine, "ticket", ticket)
	if err != nil {
		return "", err
	}

	start := time.Now()
	answer, err := s.agent.Run(ctx, engine, message)

	replayed, ran := engine.Stats()
	log.Info("round finished", "took", time.Since(start), "replayed", replayed, "ran", ran)

	return answer, err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	// Content-Type before WriteHeader: setting a header afterwards is ignored.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// openStore picks the step store from the environment and proves it works
// before the server starts accepting tickets.
//
// No url means the in-memory store. That keeps every demo runnable with no
// Upstash account, which is the whole reason MemoryStore still exists, but it
// also means a deploy that loses REDIS_URL starts successfully and silently
// stops being durable. The warning is the only thing standing between those
// two cases, so it is loud on purpose.
func openStore(ctx context.Context, url string, ttl time.Duration) (justonce.Store, func(), error) {
	if url == "" {
		slog.Warn("REDIS_URL is not set: using the in-memory store",
			"consequence", "a restart or a second instance loses every run in flight")
		return justonce.NewMemoryStore(), func() {}, nil
	}

	rdb, err := justonce.OpenRedis(ctx, url)
	if err != nil {
		return nil, nil, err
	}

	// Options().Addr is host:port. the url itself is never logged, because the
	// token is in it.
	slog.Info("step store ready", "backend", "redis", "addr", rdb.Options().Addr, "step_ttl", ttl)
	return justonce.NewRedisStore(rdb, ttl), func() { _ = rdb.Close() }, nil
}
