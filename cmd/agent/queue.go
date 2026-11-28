package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pixperk/durable-refund-agent/justonce"
	"github.com/upstash/qstash-go"
)

// publisher sends the only message this service publishes: continue this run.
//
// It is an interface so the handlers depend on that one sentence rather than on
// an sdk whose own README says experimental, and so a test can watch a round
// that ran out of time publish its successor without a qstash account.
type publisher interface {
	// publishContinue publishes the next round. A wait of zero asks for
	// delivery as soon as QStash can manage it; anything else becomes
	// Upstash-Delay, which is how a round that was told to come back later
	// does so without anything staying awake in the meantime.
	publishContinue(runID string, wait time.Duration) (messageID string, err error)
}

// verifier proves a request came from QStash. *qstash.Receiver satisfies it.
type verifier interface {
	Verify(qstash.VerifyOptions) error
}

const (
	// publishTimeout bounds one publish. qstash-go's client takes no context
	// and falls back to http.DefaultClient, which has no timeout at all, so
	// without this a hung publish holds a handler open long past every deadline
	// this server sets.
	publishTimeout = 10 * time.Second

	// publishSlack is how much longer than our own deadline QStash is allowed
	// to wait for a round. It only has to cover writing the response.
	publishSlack = 5 * time.Second

	// enqueueTimeout bounds recording the ticket. It is a single write, and the
	// client is holding the connection open for it.
	enqueueTimeout = 10 * time.Second
)

// queue is the QStash seam: what we publish to, and what we check signatures
// against. A nil *queue means stage 3, where /tickets runs the loop inline.
type queue struct {
	pub      publisher
	receiver verifier

	// continueURL is the address QStash dials. It is also what the signature's
	// sub claim is compared against, so the string published to and the string
	// verified against have to be the same string, character for character.
	continueURL string
}

type runPublisher struct {
	q           *qstash.Client
	continueURL string

	// roundTimeout becomes Upstash-Timeout. Left to the plan default, QStash
	// would wait minutes for a round that gives up in seconds, and would retry
	// one that is still working.
	roundTimeout time.Duration
}

func (p *runPublisher) publishContinue(runID string, wait time.Duration) (string, error) {
	opts := qstash.PublishJSONOptions{
		Url: p.continueURL,
		// the run id and nothing else. the ticket text stays in the step store,
		// so a round reads it from there and no round depends on what some
		// earlier publisher remembered to put in a message body.
		Body:    map[string]any{"run_id": runID},
		Timeout: upstashSeconds(p.roundTimeout + publishSlack),
	}
	if wait > 0 {
		// Upstash-Delay: the queue holds the message and nothing of ours is
		// awake while it waits. A sleep here would do the same job while
		// holding an invocation, a connection and the run lock.
		opts.Delay = upstashSeconds(wait)
	}

	res, err := p.q.PublishJSON(opts)
	if err != nil {
		return "", fmt.Errorf("publishing continue for run %s: %w", runID, err)
	}
	return res.MessageId, nil
}

// upstashSeconds renders a duration the way Upstash-Delay and Upstash-Timeout
// want it: <value><unit>. A Go duration string is not accepted, and the value
// rounds up, because rounding a wait down means arriving inside the window you
// were asked to wait out.
func upstashSeconds(d time.Duration) string {
	seconds := int(math.Ceil(d.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return strconv.Itoa(seconds) + "s"
}

// openQueue builds the QStash seam from the environment, or reports that it is
// switched off.
//
// No QSTASH_TOKEN means stage 3: /tickets runs the loop inline, and a run that
// outlives its deadline moves again only if the client retries. That keeps the
// earlier demos runnable with no QStash account, which is the same bargain
// openStore makes for Redis, and it carries the same hazard: a deploy that
// loses the token starts successfully and quietly stops resuming anything.
func openQueue(roundTimeout time.Duration) (*queue, error) {
	token := os.Getenv("QSTASH_TOKEN")
	if token == "" {
		slog.Warn("QSTASH_TOKEN is not set: tickets run inline",
			"consequence", "a run that outlives its deadline waits for the client to retry")
		return nil, nil
	}

	current := os.Getenv("QSTASH_CURRENT_SIGNING_KEY")
	next := os.Getenv("QSTASH_NEXT_SIGNING_KEY")
	public := strings.TrimSuffix(os.Getenv("PUBLIC_URL"), "/")

	// every missing variable at once. one per restart is a slow loop, and this
	// is the moment a person is pasting four values out of a console.
	var missing []string
	for _, v := range []struct {
		name, value string
	}{
		{"QSTASH_CURRENT_SIGNING_KEY", current},
		{"QSTASH_NEXT_SIGNING_KEY", next},
		{"PUBLIC_URL", public},
	} {
		if v.value == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("QSTASH_TOKEN is set but %s not set: set them all, or unset QSTASH_TOKEN to run tickets inline",
			strings.Join(missing, ", "))
	}

	u, err := url.Parse(public)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("PUBLIC_URL must be an http or https url with a host, got %q", public)
	}

	// QSTASH_URL is read by the sdk itself and overrides anything passed in
	// code, which is what makes the development server work with no code
	// change, and what makes a stale .env point production at a laptop.
	if dev := os.Getenv("QSTASH_URL"); dev != "" {
		slog.Warn("QSTASH_URL is set: publishing there instead of qstash.upstash.io", "url", dev)
	} else if isLoopback(u.Hostname()) {
		slog.Warn("PUBLIC_URL points at this machine and QSTASH_URL is unset",
			"consequence", "QStash cannot dial localhost, so no continue will ever arrive",
			"fix", "use a tunnel hostname, or run the development server and set QSTASH_URL")
	}

	continueURL := public + "/runs/continue"
	slog.Info("queue ready",
		"continue_url", continueURL,
		"round_timeout", roundTimeout+publishSlack,
		// whether the keys are set, never the keys.
		"signing_keys_set", true,
	)

	return &queue{
		pub: &runPublisher{
			// NewClientWith panics on an empty token, which is why the check
			// above is a check and not a fallback.
			q: qstash.NewClientWith(qstash.Options{
				Token:  token,
				Client: &http.Client{Timeout: publishTimeout},
			}),
			continueURL:  continueURL,
			roundTimeout: roundTimeout,
		},
		receiver:    qstash.NewReceiver(current, next),
		continueURL: continueURL,
	}, nil
}

func isLoopback(host string) bool {
	switch host {
	case "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return true
	}
	return false
}

// verified reads the body and proves QStash sent it.
//
// The raw bytes are read before anything decodes them, because the signature
// covers exactly these bytes: re-encoding a decoded body produces a different
// string and fails verification for a reason that looks nothing like the cause.
func (s *server) verified(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if s.queue == nil {
		return nil, fmt.Errorf("no queue is configured, so no signature can be verified")
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("reading body: %w", err)
	}

	err = s.queue.receiver.Verify(qstash.VerifyOptions{
		Signature: r.Header.Get("Upstash-Signature"),
		Body:      string(body),
		// Url is optional in this sdk, and omitting it skips the sub claim
		// check: a signature minted for one of our other endpoints would then
		// be accepted here. It is cheap to set and expensive to leave out.
		Url: s.queue.continueURL,
	})
	if err != nil {
		return nil, fmt.Errorf("bad signature: %w", err)
	}
	return body, nil
}

// enqueueTicket records the ticket and hands the run to QStash.
//
// Two writes and a return. No loop, no deadline of its own and no run lock,
// because nothing here touches the provider or the mailer.
func (s *server) enqueueTicket(w http.ResponseWriter, r *http.Request, log *slog.Logger, reqID string, req ticket) {
	ctx, cancel := context.WithTimeout(r.Context(), enqueueTimeout)
	defer cancel()

	// the message does not travel in the queue message, so a round has to be
	// able to read it back. Step is already the mechanism for a value that must
	// come out identical on every replay, and from stage 6 the approve endpoint
	// will publish a continue without ever having seen the ticket.
	//
	// no lock around it: the step is written once and replayed after that, so
	// two posts of one run id leave the first message standing. a second post
	// with a different message is the caller breaking the contract that a run
	// id names one piece of work, and the run already in flight does not
	// change under it.
	engine := justonce.New(req.RunID, s.store)
	if _, err := justonce.Step(ctx, engine, "ticket", func() (string, error) {
		return req.Message, nil
	}); err != nil {
		log.Error("could not record the ticket", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "could not record the ticket",
			"req":   reqID,
			"run":   req.RunID,
		})
		return
	}

	messageID, err := s.queue.pub.publishContinue(req.RunID, 0)
	if err != nil {
		// nothing has happened in the world yet, so this one fails loudly. the
		// client can post the same run id again and the ticket step replays.
		log.Error("could not publish the first round", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{
			"error": "could not hand the run to the queue",
			"req":   reqID,
			"run":   req.RunID,
		})
		return
	}

	log.Info("ticket accepted", "msg", messageID)
	// 202, not 200. the work has been accepted, not done, and the answer comes
	// back from whichever round finishes the run rather than from this request.
	writeJSON(w, http.StatusAccepted, map[string]string{
		"status": "accepted",
		"req":    reqID,
		"run":    req.RunID,
	})
}
