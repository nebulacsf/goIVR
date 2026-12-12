// Package webhook delivers the durable outbox written by the correlator: a
// POST per interested lead, retried with a persisted backoff so a dead
// endpoint or an abrupt shutdown never loses the lead.
package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"goivr/internal/store"
)

// Defaults used when Config leaves a field at zero.
const (
	DefaultWorkers      = 4
	DefaultMaxAttempts  = 5
	DefaultHTTPTimeout  = 10 * time.Second
	DefaultPollInterval = 500 * time.Millisecond
	DefaultBatchSize    = 8
)

// backoffLadder is the delay before retry N+1, indexed by the attempts already
// made. Beyond the ladder the last value repeats until MaxAttempts is reached.
var backoffLadder = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// Config tunes the dispatcher.
type Config struct {
	// DefaultURL is used when the queued job carries no URL of its own.
	DefaultURL string

	Workers     int
	MaxAttempts int
	BatchSize   int

	HTTPTimeout  time.Duration
	PollInterval time.Duration

	// Client overrides the HTTP client (tests inject an httptest server).
	Client *http.Client
}

func (c *Config) applyDefaults() {
	if c.Workers <= 0 {
		c.Workers = DefaultWorkers
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	if c.BatchSize <= 0 {
		c.BatchSize = DefaultBatchSize
	}
	if c.HTTPTimeout <= 0 {
		c.HTTPTimeout = DefaultHTTPTimeout
	}
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.Client == nil {
		c.Client = &http.Client{Timeout: c.HTTPTimeout}
	}
}

// Dispatcher drains the webhook_queue table with a pool of workers.
type Dispatcher struct {
	cfg Config
	st  *store.Store
	log *slog.Logger

	sent   atomic.Int64
	failed atomic.Int64
	dead   atomic.Int64

	wg sync.WaitGroup
}

// New builds a dispatcher. Nothing runs until Start is called.
func New(st *store.Store, cfg Config, log *slog.Logger) (*Dispatcher, error) {
	if st == nil {
		return nil, errors.New("webhook: nil store")
	}
	cfg.applyDefaults()
	if cfg.DefaultURL == "" {
		// Without a URL the dispatcher can still be constructed (a campaign may
		// have no webhook); jobs simply fail and go DEAD with a clear reason.
		log.Debug("webhook: no default URL configured")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Dispatcher{cfg: cfg, st: st, log: log}, nil
}

// Start launches the worker pool. Each worker polls ClaimDueWebhooks; the claim
// is atomic, so workers never fight over the same row.
func (d *Dispatcher) Start(ctx context.Context) {
	for i := 0; i < d.cfg.Workers; i++ {
		d.wg.Add(1)
		go func(id int) {
			defer d.wg.Done()
			d.worker(ctx, id)
		}(i)
	}
}

// Wait blocks until every worker returned.
func (d *Dispatcher) Wait() { d.wg.Wait() }

// Drain processes whatever is due right now with a hard deadline, then returns.
// It is called on shutdown after the dialer stops so the final interested leads
// get their chance before the process exits.
func (d *Dispatcher) Drain(deadline time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	for ctx.Err() == nil {
		items, err := d.st.ClaimDueWebhooks(ctx, d.cfg.BatchSize)
		if err != nil {
			d.log.Error("webhook: claim during drain failed", "err", err)
			return
		}
		if len(items) == 0 {
			return
		}
		for i := range items {
			d.deliver(ctx, &items[i])
		}
	}
	d.log.Warn("webhook: drain deadline reached, jobs stay queued for the next run")
}

func (d *Dispatcher) worker(ctx context.Context, id int) {
	ticker := time.NewTicker(d.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		items, err := d.st.ClaimDueWebhooks(ctx, d.cfg.BatchSize)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			d.log.Error("webhook: claim failed", "worker", id, "err", err)
			continue
		}
		for i := range items {
			if ctx.Err() != nil {
				return
			}
			d.deliver(ctx, &items[i])
		}
	}
}

// deliver performs one POST and records the outcome. A failure reschedules the
// job with the next step of the ladder, or marks it DEAD once MaxAttempts is
// exhausted (the row stays visible in the webhook_queue table).
func (d *Dispatcher) deliver(ctx context.Context, item *store.WebhookItem) {
	url := item.URL
	if url == "" {
		url = d.cfg.DefaultURL
	}
	if url == "" {
		d.dead.Add(1)
		d.log.Error("webhook: job has no destination URL, marking DEAD",
			"webhook_id", item.ID, "lead_id", item.LeadID)
		if err := d.st.MarkWebhookDead(ctx, item.ID, "no destination URL"); err != nil {
			d.log.Error("webhook: could not mark dead", "webhook_id", item.ID, "err", err)
		}
		return
	}

	err := d.post(ctx, url, item.Payload)
	if err == nil {
		d.sent.Add(1)
		if err := d.st.MarkWebhookSent(ctx, item.ID); err != nil {
			d.log.Error("webhook: could not mark sent", "webhook_id", item.ID, "err", err)
		}
		// One line per interested lead would be the noisiest thing on screen
		// during a run; the durable trail is the webhook_queue row itself.
		d.log.Debug("webhook: delivered", "webhook_id", item.ID, "lead_id", item.LeadID, "phone", item.Phone)
		return
	}

	attempts := item.Attempts + 1
	if attempts >= d.cfg.MaxAttempts {
		d.dead.Add(1)
		d.log.Error("webhook: retry budget exhausted, marking DEAD",
			"webhook_id", item.ID, "lead_id", item.LeadID, "attempts", attempts, "err", err)
		if dbErr := d.st.MarkWebhookDead(ctx, item.ID, err.Error()); dbErr != nil {
			d.log.Error("webhook: could not mark dead", "webhook_id", item.ID, "err", dbErr)
		}
		return
	}

	delay := backoffFor(attempts)
	d.failed.Add(1)
	d.log.Warn("webhook: delivery failed, scheduled retry",
		"webhook_id", item.ID, "lead_id", item.LeadID, "attempts", attempts,
		"retry_in", delay, "err", err)
	if dbErr := d.st.MarkWebhookFailed(ctx, item.ID, time.Now().UTC().Add(delay), err.Error()); dbErr != nil {
		d.log.Error("webhook: could not reschedule", "webhook_id", item.ID, "err", dbErr)
	}
}

// post sends the JSON payload and treats any non-2xx status as a failure.
func (d *Dispatcher) post(ctx context.Context, url, payload string) error {
	reqCtx, cancel := context.WithTimeout(ctx, d.cfg.HTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader([]byte(payload)))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "goivr/1.0")

	resp, err := d.cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	return nil
}

// backoffFor returns the delay to wait after the given number of attempts.
func backoffFor(attempts int) time.Duration {
	if attempts <= 0 {
		return backoffLadder[0]
	}
	idx := attempts - 1
	if idx >= len(backoffLadder) {
		idx = len(backoffLadder) - 1
	}
	return backoffLadder[idx]
}

// Stats reports deliveries handled by this process.
func (d *Dispatcher) Stats() (sent, failed, dead int64) {
	return d.sent.Load(), d.failed.Load(), d.dead.Load()
}
