package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// newOrdersDB builds the same table cmd/seed creates, so a change to that
// schema breaks these tests rather than the demo.
func newOrdersDB(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "orders.db"))
	if err != nil {
		t.Fatalf("opening sqlite: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if _, err := db.Exec(`CREATE TABLE orders (
		id           TEXT    PRIMARY KEY,
		user_email   TEXT    NOT NULL,
		item         TEXT    NOT NULL,
		amount_paise INTEGER NOT NULL,
		status       TEXT    NOT NULL,
		created_at   TEXT    NOT NULL)`); err != nil {
		t.Fatalf("creating schema: %v", err)
	}

	if _, err := db.Exec(`INSERT INTO orders VALUES
		('4512','customer@example.com','headphones',150000,'paid','2026-11-27T00:00:00Z')`); err != nil {
		t.Fatalf("inserting order: %v", err)
	}
	return db
}

func TestGetOrderReturnsTheFieldsItsDescriptionPromises(t *testing.T) {
	t.Parallel()

	got, err := GetOrder(newOrdersDB(t)).Run(context.Background(),
		json.RawMessage(`{"order_id":"4512"}`))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	var o map[string]any
	if err := json.Unmarshal([]byte(got), &o); err != nil {
		t.Fatalf("result is not valid JSON: %v", err)
	}
	// the description tells the model these five exist. the only thing making
	// that true is this result.
	for _, k := range []string{"id", "user_email", "item", "amount_paise", "status"} {
		if _, ok := o[k]; !ok {
			t.Errorf("result is missing %q: %s", k, got)
		}
	}

	// paise has to stay an unquoted integer. as a string the model does
	// arithmetic on text, and a hundredfold error reads like a rounding bug.
	if !strings.Contains(got, `"amount_paise":150000`) {
		t.Errorf("amount_paise is not an unquoted integer: %s", got)
	}
}

func TestGetOrderRefusesAnOrderThatIsNotThere(t *testing.T) {
	t.Parallel()

	got, err := GetOrder(newOrdersDB(t)).Run(context.Background(),
		json.RawMessage(`{"order_id":"9999"}`))

	// a model inventing an id is an answer, not a failure. aborting the run
	// here would make the agent brittle for no gain.
	if err != nil {
		t.Fatalf("Run returned an error for a missing order: %v", err)
	}

	var out struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("refusal is not valid JSON: %v", err)
	}
	if !strings.Contains(out.Error, "9999") {
		t.Errorf("refusal %q does not name the order the model asked for", out.Error)
	}
}

func TestGetOrderRejectsArgumentsItCannotUse(t *testing.T) {
	t.Parallel()

	tl := GetOrder(newOrdersDB(t))

	tests := []struct {
		name string
		args string
	}{
		// required in the schema does not stop a model omitting the field.
		{"no order_id at all", `{}`},
		{"an empty order_id", `{"order_id":""}`},
		{"an order_id of the wrong type", `{"order_id":4512}`},
		{"arguments that are not an object", `"4512"`},
	}

	// deliberately not parallel: these share one database whose Cleanup runs
	// when this function returns.
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tl.Run(context.Background(), json.RawMessage(tt.args)); err == nil {
				t.Errorf("Run accepted %s", tt.args)
			}
		})
	}
}

func TestGetOrderCarriesTheContextIntoTheQuery(t *testing.T) {
	t.Parallel()

	tl := GetOrder(newOrdersDB(t))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// the deadline the handler set has to reach sqlite, or a cancelled ticket
	// keeps working against the database it no longer has a caller for.
	if _, err := tl.Run(ctx, json.RawMessage(`{"order_id":"4512"}`)); err == nil {
		t.Error("Run succeeded on a cancelled context")
	}
}
