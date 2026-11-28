// Command mailer serves the fake transactional email service.
//
// It exists so send_email has a downstream that deduplicates, the way
// issue_refund has one. Run order for a demo is provider, mailer, mockllm,
// seed, then agent.
package main

import (
	"context"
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

	"github.com/pixperk/durable-refund-agent/mailer"
)

func main() {
	if err := run(); err != nil {
		slog.Error("mailer stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8083", "listen address")

	var opts mailer.Options
	flag.BoolVar(&opts.IgnoreIdempotency, "ignore-idempotency", false,
		"skip the idempotency key lookup, so every request sends")
	flag.DurationVar(&opts.SlowSends, "slow-sends", 0,
		"delay the response after the email is recorded")
	flag.BoolVar(&opts.CrashAfterSend, "crash-after-send", false,
		"record the email, then drop the connection")
	flag.DurationVar(&opts.KeyTTL, "key-ttl", mailer.KeyTTL,
		"how long an idempotency key is remembered")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	m := mailer.New(opts)
	srv := &http.Server{
		Handler:           m.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// must outlast a deliberately slow send, or the server cuts the
		// response off before the handler finishes stalling.
		WriteTimeout:   opts.SlowSends + 15*time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 1 << 20,
		ErrorLog:       slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *addr, err)
	}

	// the active failure modes go in the startup line, so a terminal
	// screenshot says which mailer produced the sends below it.
	slog.Info("mailer listening",
		"addr", ln.Addr().String(),
		"ignore_idempotency", opts.IgnoreIdempotency,
		"slow_sends", opts.SlowSends,
		"crash_after_send", opts.CrashAfterSend,
		"key_ttl", opts.KeyTTL,
	)

	errc := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("serve: %w", err)
			return
		}
		errc <- nil
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
	}

	// a fresh context: ctx is already cancelled, and passing it would give
	// Shutdown no time at all.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return <-errc
}
