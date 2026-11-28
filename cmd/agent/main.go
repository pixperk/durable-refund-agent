// Command agent serves the refund agent over HTTP.
//
// POST /tickets runs the whole loop inline, under a deadline that imitates a
// serverless function's limit. Every step is memoized against the caller's
// run_id, so a client that retries under the same id replays what finished and
// resumes the rest.
//
// Set REDIS_URL and the steps go to Upstash Redis, so a restart or a second
// instance replays them. Leave it unset and the store is a map in this
// process, which is stage 1: a restart or a second copy finds nothing to
// replay and does the whole run again.
//
// Run order for a demo is provider, mockllm, seed, then this.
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
	"syscall"
	"time"

	"crypto/rand"

	"github.com/pixperk/durable-refund-agent/agent"
	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/pixperk/durable-refund-agent/llm"
	"github.com/pixperk/durable-refund-agent/tools"

	_ "modernc.org/sqlite"
)

// a ticket body larger than this is not a support message.
const maxBody = 64 << 10

// runIDPattern bounds a value that arrives in the request body, goes into every
// log line for the run, and from stage 2 onwards becomes part of a redis key.
// 64 characters holds a uuid or a ulid with room to spare, and the character
// set leaves no way to smuggle in a separator, a newline or a key that
// addresses something else.
var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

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
			"deadline for one ticket, imitating a serverless limit")
		stepTTL = flag.Duration("step-ttl", justonce.DefaultTTL,
			"how long a step result lives in redis; must exceed the longest a run can take")
	)
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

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

	prov := tools.NewProviderClient(*provider, nil)
	reg := tools.New(
		tools.GetOrder(db),
		tools.ListCharges(prov),
		tools.GetRefundPolicy(),
		tools.IssueRefund(prov),
		// send_email now has a downstream that deduplicates, exactly as
		// issue_refund does, so it carries the same kind of key.
		tools.SendEmail(slog.Default(), tools.NewMailerClient(*mailerURL, nil)),
	)

	s := &server{
		agent:   agent.New(llm.NewClient(*llmURL, *model, apiKey), reg),
		store:   store,
		timeout: *timeout,
		// generous margin over the request deadline: the handler releases the
		// lock itself, so the ttl only matters when it never gets the chance.
		lockTTL: *timeout + 30*time.Second,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /tickets", s.handleTicket)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// must outlast the per-ticket deadline, or the server cuts the response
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
		"ticket_timeout", *timeout,
		// whether a key is set, never the key.
		"api_key_set", apiKey != "",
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
	// Shutdown no time at all and kill the ticket still in flight.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), *timeout+5*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return <-errs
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

func (s *server) handleTicket(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RunID   string `json:"run_id"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
		return
	}
	if req.Message == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message is required"})
		return
	}
	if req.RunID == "" {
		// the server cannot mint this. an id generated here would be new on
		// every attempt, so a retry would be a fresh run and would redo
		// everything, which is the failure the engine exists to stop.
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "run_id is required"})
		return
	}
	if !runIDPattern.MatchString(req.RunID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "run_id must be 1 to 64 characters of letters, digits, underscore or hyphen",
		})
		return
	}

	// reqID identifies this attempt, req.RunID identifies the work. two retries
	// of one ticket carry the same run and different reqs, and that pair is what
	// makes a replay legible in the log.
	reqID := rand.Text()[:8]

	// the deadline a serverless platform would impose. the agent sets none of
	// its own, so this is the only thing bounding the loop.
	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	log := slog.With("req", reqID, "run", req.RunID)
	log.Info("ticket received", "chars", len(req.Message))

	// one invocation of a run at a time. the token is random on purpose, and it
	// is the only identifier here that must never repeat: it is what proves the
	// lock is still ours when we come to release it. every other name in this
	// engine has to be deterministic, and this one has to not be.
	token := rand.Text()
	locked, err := s.store.TryLock(ctx, req.RunID, token, s.lockTTL)
	if err != nil {
		log.Error("could not take the run lock", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "could not take the run lock",
			"req":   reqID,
			"run":   req.RunID,
		})
		return
	}
	if !locked {
		// 409 rather than a wait: holding a connection open for a run we cannot
		// see is worse than telling the caller to come back. this is also what
		// stripe answers when an idempotency key is still in flight.
		log.Warn("run is already in flight, refusing")
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "this run is already being worked on",
			"req":   reqID,
			"run":   req.RunID,
		})
		return
	}
	defer func() {
		// the same hazard as the step save, for the same reason. by now ctx is
		// very likely cancelled or past its deadline, and an Unlock on a dead
		// context fails, which leaves the run locked until the ttl expires.
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer rcancel()

		if err := s.store.Unlock(rctx, req.RunID, token); err != nil {
			log.Error("could not release the run lock", "err", err, "ttl", s.lockTTL)
		}
	}()

	// a fresh handle per attempt, the shared store behind it. the handle holds
	// the step names this attempt has claimed; the store holds the results.
	engine := justonce.New(req.RunID, s.store)

	start := time.Now()
	answer, err := s.agent.Run(ctx, engine, req.Message)
	took := time.Since(start)

	replayed, ran := engine.Stats()
	log = log.With("replayed", replayed, "ran", ran)

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		// what the loop did before this moment has already happened in the
		// provider and in the customer's inbox. the difference from stage 0 is
		// that it is now written down: retry under the same run and the steps
		// below replay instead of happening twice.
		log.Error("ticket ran out of time", "took", took, "err", err)
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{
			"error": "the agent ran out of time",
			"req":   reqID,
			"run":   req.RunID,
		})
	case err != nil:
		log.Error("ticket failed", "took", took, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": err.Error(),
			"req":   reqID,
			"run":   req.RunID,
		})
	default:
		log.Info("ticket done", "took", took)
		writeJSON(w, http.StatusOK, map[string]string{
			"answer": answer,
			"req":    reqID,
			"run":    req.RunID,
		})
	}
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
