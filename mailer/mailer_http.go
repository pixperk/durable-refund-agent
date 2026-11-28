package mailer

import (
	"encoding/json"
	"log"
	"net/http"
	"time"
)

func (m *Mailer) Handler() http.Handler { return m.Routes() }

func (m *Mailer) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /emails", m.handleSend)
	mux.HandleFunc("GET /emails", m.handleList)
	// dev only, for the inspector's reset button.
	mux.HandleFunc("POST /reset", m.handleReset)
	return mux
}

// handleReset empties the mailbox, including the keys that deduplicate a
// resend. Dev only: a mailbox left over from the last demo makes the next one
// look like it sent mail it never sent.
func (m *Mailer) handleReset(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	dropped := len(m.sends)
	m.sends = nil
	clear(m.byKey)
	m.seq = 0
	m.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]int{"dropped": dropped})
}

// errorBody is the shape Resend answers with, so a caller written against the
// real thing meets a familiar error here.
type errorBody struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

func (m *Mailer) handleSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		To      string `json:"to"`
		Subject string `json:"subject"`
		Body    string `json:"body"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", "body is not valid json")
		return
	}
	if req.To == "" || req.Body == "" {
		writeErr(w, http.StatusBadRequest, "validation_error", "to and body are required")
		return
	}

	key := r.Header.Get("Idempotency-Key")
	switch {
	case key == "":
		// resend allows this and we do not: a send with no key is a caller bug
		// that would surface later as a duplicate nobody can explain.
		writeErr(w, http.StatusBadRequest, "missing_idempotency_key",
			"an Idempotency-Key header is required")
		return
	case len(key) > 256:
		writeErr(w, http.StatusBadRequest, "invalid_idempotency_key",
			"the idempotency key has to be between 1-256 characters")
		return
	}

	e, created, conflict := m.record(key, req.To, req.Subject, req.Body)
	if conflict {
		// the one error a retry cannot fix. resend says the same thing.
		writeErr(w, http.StatusConflict, "invalid_idempotent_request",
			"this idempotency key has already been used on a request with a different payload")
		return
	}

	// everything below is the response going wrong. the email has already been
	// recorded, so both of these are gated on created: a replay has to be
	// allowed to succeed or a retry can never converge.
	if created && m.opts.CrashAfterSend {
		panic(http.ErrAbortHandler) // drops the connection: no status, no body
	}
	if created && m.opts.SlowSends > 0 {
		time.Sleep(m.opts.SlowSends)
	}

	status := http.StatusOK // replayed: nothing new was sent
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, e)
}

func (m *Mailer) handleList(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	out := make([]sent, len(m.sends))
	copy(out, m.sends)
	m.mu.Unlock()

	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, name, msg string) {
	log.Printf("mailer: %d %s: %s", status, name, msg)
	writeJSON(w, status, errorBody{Name: name, Message: msg})
}
