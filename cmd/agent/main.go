// Command agent serves the refund agent over HTTP.
//
// POST /tickets runs the whole loop inline, under a deadline that imitates a
// serverless function's limit. Nothing is saved anywhere: if the deadline fires
// mid-loop, the work done so far is gone and a client that retries starts the
// loop again from the beginning.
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
	"syscall"
	"time"

	"crypto/rand"

	"github.com/pixperk/durable-refund-agent/agent"
	"github.com/pixperk/durable-refund-agent/llm"
	"github.com/pixperk/durable-refund-agent/tools"

	_ "modernc.org/sqlite"
)

// a ticket body larger than this is not a support message.
const maxBody = 64 << 10

type server struct {
	agent   *agent.Agent
	timeout time.Duration
}

func main() {
	if err := run(); err != nil {
		slog.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		addr     = flag.String("addr", ":8080", "listen address")
		dbPath   = flag.String("db", "orders.db", "path to the orders database")
		provider = flag.String("provider", "http://localhost:8081", "base url of the fake provider")
		llmURL   = flag.String("llm", "http://localhost:8082/v1", "base url of the chat completions api")
		model    = flag.String("model", "mock", "model name to send; openai/gpt-oss-20b against groq")
		timeout  = flag.Duration("timeout", 10*time.Second,
			"deadline for one ticket, imitating a serverless limit")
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

	prov := tools.NewProviderClient(*provider, nil)
	reg := tools.New(
		tools.GetOrder(db),
		tools.ListCharges(prov),
		tools.GetRefundPolicy(),
		tools.IssueRefund(prov),
		tools.SendEmail(slog.Default()),
	)

	s := &server{
		agent:   agent.New(llm.NewClient(*llmURL, *model, apiKey), reg),
		timeout: *timeout,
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

	// a per-request id for the log only. it is not a run id: nothing in this
	// stage has an identity that outlives the request, which is the whole
	// reason a retry cannot be recognised as one.
	reqID := rand.Text()[:8]

	// the deadline a serverless platform would impose. the agent sets none of
	// its own, so this is the only thing bounding the loop.
	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	log := slog.With("req", reqID)
	log.Info("ticket received", "chars", len(req.Message))

	start := time.Now()
	answer, err := s.agent.Run(ctx, req.Message)
	took := time.Since(start)

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		// everything the loop did before this moment has already happened in
		// the provider and in the customer's inbox. none of it is recorded, and
		// the reply the client was waiting for never arrives.
		log.Error("ticket ran out of time", "took", took, "err", err)
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{
			"error": "the agent ran out of time",
			"req":   reqID,
		})
	case err != nil:
		log.Error("ticket failed", "took", took, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": err.Error(),
			"req":   reqID,
		})
	default:
		log.Info("ticket done", "took", took)
		writeJSON(w, http.StatusOK, map[string]string{
			"answer": answer,
			"req":    reqID,
		})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	// Content-Type before WriteHeader: setting a header afterwards is ignored.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
