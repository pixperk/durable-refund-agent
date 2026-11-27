package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// order is the shape the model sees. The json tags match the names promised in
// the tool description, because the description is all the model has to go on.
type order struct {
	ID          string `json:"id"`
	UserEmail   string `json:"user_email"`
	Item        string `json:"item"`
	AmountPaise int64  `json:"amount_paise"`
	Status      string `json:"status"`
}

// GetOrder reads one order from the orders database. This is the tool that
// reaches into a different system from the provider, which is why a refund
// decision needs both it and list_charges.
func GetOrder(db *sql.DB) Tool {
	return Tool{
		Name: "get_order",
		Description: "Look up one order by its id. Returns the customer email, the item, " +
			"the amount in paise and the order status.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"order_id":{"type":"string","description":"the order id, for example 4512"}},"required":["order_id"]}`),

		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				OrderID string `json:"order_id"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("get_order: bad arguments: %w", err)
			}

			if a.OrderID == "" {
				return "", errors.New("get_order: order_id is required")
			}

			var o order
			err := db.QueryRowContext(ctx,
				`SELECT id, user_email, item, amount_paise, status FROM orders WHERE id = ?`,
				a.OrderID,
			).Scan(&o.ID, &o.UserEmail, &o.Item, &o.AmountPaise, &o.Status)

			if errors.Is(err, sql.ErrNoRows) {
				return refusal("order %s not found", a.OrderID)
			}
			if err != nil {
				return "", fmt.Errorf("get_order %s: %w", a.OrderID, err)
			}

			out, err := json.Marshal(o)
			if err != nil {
				return "", fmt.Errorf("get_order %s: encoding result: %w", a.OrderID, err)
			}
			return string(out), nil
		},
	}
}
