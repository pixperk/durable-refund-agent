// Command seed creates orders.db and gives the running provider the two charges
// that make up the order #4512 case: one order, charged twice.
//
// Run order for every demo is provider, then seed, then agent. The provider's
// ledger lives in memory, so restarting it means reseeding.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	_ "modernc.org/sqlite"
)

// dropping the table rather than the file keeps this rerunnable without ever
// deleting something the --db flag pointed at by mistake.
const schema = `
DROP TABLE IF EXISTS orders;
CREATE TABLE orders (
	id           TEXT    PRIMARY KEY,
	user_email   TEXT    NOT NULL,
	item         TEXT    NOT NULL,
	amount_paise INTEGER NOT NULL,
	status       TEXT    NOT NULL,
	created_at   TEXT    NOT NULL
);`

// ledgerEntry is the provider's entry as seen from outside the package.
type ledgerEntry struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	AmountPaise int64  `json:"amount_paise"`
}

func main() {
	if err := run(); err != nil {
		slog.Error("seed failed", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		dbPath   = flag.String("db", "orders.db", "path to the orders database")
		provider = flag.String("provider", "http://localhost:8081", "base url of the fake provider")
		orderID  = flag.String("order", "4512", "order id to create")
		amount   = flag.Int64("amount", 150000,
			"order amount in paise; stage 6 wants 250000 to cross the ₹2000 approval threshold")
		email = flag.String("email", "customer@example.com", "customer email")
		item  = flag.String("item", "headphones", "what was ordered")
	)
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 10 * time.Second}

	if err := requireEmptyLedger(ctx, client, *provider, *orderID); err != nil {
		return err
	}
	if err := writeOrder(ctx, *dbPath, *orderID, *email, *item, *amount); err != nil {
		return err
	}

	first, err := createCharge(ctx, client, *provider, *orderID, *amount)
	if err != nil {
		return err
	}
	second, err := createCharge(ctx, client, *provider, *orderID, *amount)
	if err != nil {
		return err
	}

	slog.Info("seeded",
		"db", *dbPath,
		"order", *orderID,
		"amount_paise", *amount,
		"charges", []string{first, second},
	)
	return nil
}

// requireEmptyLedger refuses to seed on top of existing charges. the provider
// holds its ledger in memory, so a second seed against the same process would
// add ch_3 and ch_4, and every later demo would quietly use the wrong pair.
func requireEmptyLedger(ctx context.Context, c *http.Client, base, orderID string) error {
	url := fmt.Sprintf("%s/charges?order_id=%s", base, orderID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("building charges request: %w", err)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("provider not reachable at %s (is it running?): %w", base, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("listing charges: %s", status(resp))
	}

	var entries []ledgerEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		return fmt.Errorf("decoding charges: %w", err)
	}
	if len(entries) > 0 {
		return fmt.Errorf(
			"provider already holds %d entries for order %s; restart it to clear the ledger, then seed again",
			len(entries), orderID)
	}
	return nil
}

func writeOrder(ctx context.Context, path, orderID, email, item string, amount int64) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return fmt.Errorf("opening %s: %w", path, err)
	}
	defer db.Close()

	if _, err := db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("creating schema in %s: %w", path, err)
	}

	_, err = db.ExecContext(ctx,
		`INSERT INTO orders (id, user_email, item, amount_paise, status, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		orderID, email, item, amount, "paid", time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("inserting order %s: %w", orderID, err)
	}
	return nil
}

func createCharge(ctx context.Context, c *http.Client, base, orderID string, amount int64) (string, error) {
	body, err := json.Marshal(map[string]any{"order_id": orderID, "amount_paise": amount})
	if err != nil {
		return "", fmt.Errorf("encoding charge: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/charges", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("building charge request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("creating charge for order %s: %w", orderID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("creating charge for order %s: %s", orderID, status(resp))
	}

	var e ledgerEntry
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		return "", fmt.Errorf("decoding charge: %w", err)
	}
	return e.ID, nil
}

// status renders a failed response for an error message, body included, because
// "unexpected status 400" on its own sends you to the server logs.
func status(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if len(b) == 0 {
		return resp.Status
	}
	return fmt.Sprintf("%s: %s", resp.Status, bytes.TrimSpace(b))
}
