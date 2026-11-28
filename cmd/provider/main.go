// Command provider runs the fake payment provider: an append-only ledger with
// a switch for each way a payment provider can ruin your day.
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

	"github.com/pixperk/durable-refund-agent/provider"
)

func main() {
	if err := run(); err != nil {
		slog.Error("provider stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8081", "listen address")

	var opts provider.Options
	flag.BoolVar(&opts.IgnoreIdempotency, "ignore-idempotency", false,
		"skip the idempotency key lookup")
	flag.BoolVar(&opts.AllowOverRefunds, "allow-over-refunds", false,
		"let a refund exceed what is left on the charge")
	flag.BoolVar(&opts.CrashAfterRefund, "crash-after-refund", false,
		"append the refund, then drop the connection")
	flag.DurationVar(&opts.SlowRefunds, "slow-refunds", 0,
		"delay the refund response by this much")
	flag.BoolVar(&opts.RacyIdempotency, "racy-idempotency", false,
		"look the key up outside the lock that appends, so two requests can both create")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Handler:           provider.New(opts).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// has to outlast --slow-refunds, or the demo that flag exists for dies
		// as a dropped connection instead of a slow response.
		WriteTimeout:   opts.SlowRefunds + 15*time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *addr, err)
	}

	// the active failure modes go in the startup line, so a terminal screenshot
	// says which provider produced the ledger below it.
	slog.Info("provider listening",
		"addr", ln.Addr().String(),
		"ignore_idempotency", opts.IgnoreIdempotency,
		"allow_over_refunds", opts.AllowOverRefunds,
		"crash_after_refund", opts.CrashAfterRefund,
		"slow_refunds", opts.SlowRefunds,
		"racy_idempotency", opts.RacyIdempotency,
	)

	errc := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case err := <-errc:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
		slog.Info("shutting down")
	}

	// a fresh context: ctx is already cancelled, and passing it here would give
	// Shutdown no time at all.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
