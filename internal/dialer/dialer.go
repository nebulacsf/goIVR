// Package dialer contains the outbound engine: a strict CPS limiter, a
// channel semaphore, the AMI correlator that turns events into lead states and
// the Dialer that ties them together under a graceful shutdown.
package dialer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"goivr/internal/ami"
	"goivr/internal/store"
)

// Config holds everything the dial engine needs for one campaign run.
type Config struct {
	CampaignID int64
	// Trunk is the Asterisk channel technology plus trunk, e.g.
	// "PJSIP/troncal_salida". The phone number is appended with a slash.
	Trunk string
	// NumberPrefix is a literal prepended to the phone number when the channel
	// string is built, never to the number stored in SQLite. It exists for
	// switches whose trunk requires a route prefix, e.g. Vicidial dialing
	// Dial(SIP/Concentratrunk3/69${EXTEN:3}) needs "69".
	NumberPrefix string
	Context      string
	Exten        string
	Priority     int

	// CPS caps the originate rate; 0 disables the cap.
	CPS float64
	// MaxChannels is the semaphore size: how many calls may be in flight.
	MaxChannels int

	// BatchSize is how many PENDING leads are claimed from SQLite per query.
	BatchSize int
	// DrainTimeout bounds how long shutdown waits for active calls to finish.
	DrainTimeout time.Duration
	// Originator is the AMI header used as the caller id. Empty leaves
	// Asterisk's default.
	Originator string
	// ProgressInterval controls the periodic progress log.
	ProgressInterval time.Duration
}

func (c *Config) applyDefaults() {
	if c.Priority <= 0 {
		c.Priority = 1
	}
	// A whitespace-only prefix would otherwise end up inside the channel
	// string and make Asterisk reject the Originate.
	c.NumberPrefix = strings.TrimSpace(c.NumberPrefix)
	if c.MaxChannels <= 0 {
		c.MaxChannels = 10
	}
	if c.CPS < 0 {
		c.CPS = 0
	}
	if c.BatchSize <= 0 {
		c.BatchSize = c.MaxChannels * 2
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = 60 * time.Second
	}
	if c.ProgressInterval <= 0 {
		c.ProgressInterval = 15 * time.Second
	}
}

// Dialer originates calls for a campaign while respecting CPS and concurrency.
type Dialer struct {
	cfg    Config
	st     *store.Store
	client *ami.Client
	log    *slog.Logger

	corr    *Correlator
	limiter *CPSLimiter
	slots   chan struct{}

	// online gates new originates: while AMI is disconnected the loop waits
	// instead of burning leads against a dead socket.
	online atomic.Bool

	originated atomic.Int64
	interested atomic.Int64
	completed  atomic.Int64

	// eventSub is consumed by a single goroutine that feeds the correlator.
	eventSub *ami.Subscription
}

// New builds a dialer. It does not connect: call Run for that.
func New(cfg Config, st *store.Store, client *ami.Client, log *slog.Logger) (*Dialer, error) {
	cfg.applyDefaults()
	if st == nil {
		return nil, errors.New("dialer: nil store")
	}
	if client == nil {
		return nil, errors.New("dialer: nil ami client")
	}
	if cfg.Trunk == "" {
		return nil, errors.New("dialer: trunk is required (e.g. PJSIP/troncal_salida)")
	}
	if cfg.Context == "" {
		return nil, errors.New("dialer: context is required (e.g. ivr-marca1)")
	}
	limiter, err := NewCPSLimiter(cfg.CPS)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	d := &Dialer{
		cfg:     cfg,
		st:      st,
		client:  client,
		log:     log,
		corr:    NewCorrelator(st, log),
		limiter: limiter,
		slots:   make(chan struct{}, cfg.MaxChannels),
	}
	// The correlator frees the semaphore slot when a call reaches a terminal
	// state; that is the only place that knows a channel is really gone.
	d.corr.SetRelease(func() {
		select {
		case <-d.slots:
			d.completed.Add(1)
		default:
		}
	})
	d.corr.SetInterestedCallback(func(string) { d.interested.Add(1) })
	return d, nil
}

// SetWebhookURL configures the destination stamped on the outbox rows created
// when a callee presses 1. Without it, interest is still persisted but no job
// is queued.
func (d *Dialer) SetWebhookURL(url string) { d.corr.SetWebhookURL(url) }

// Channel builds the Asterisk channel string for one phone number:
// "<trunk>/<number-prefix><phone>". It is the single place that knows how the
// dial string is assembled, so the route prefix never leaks into the stored
// number. The prefix is trimmed here as well as in applyDefaults, so callers
// that build a channel from a bare Config (the --dry-run report) get exactly the
// dial string a real run would send.
func (c Config) Channel(phone string) string {
	return c.Trunk + "/" + strings.TrimSpace(c.NumberPrefix) + phone
}

// Run dials until every PENDING lead is done or ctx is cancelled. Cancelling
// ctx stops originating immediately and then waits up to DrainTimeout for the
// active channels to close.
func (d *Dialer) Run(ctx context.Context) error {
	defer d.limiter.Stop()

	sub := d.client.Subscribe()
	d.eventSub = sub
	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for msg := range sub.C() {
			switch msg.Event() {
			case ami.EventConnected:
				d.online.Store(true)
			case ami.EventDisconnected:
				d.online.Store(false)
			}
			d.corr.Handle(msg)
		}
	}()
	d.online.Store(d.client.Connected())

	progressCtx, stopProgress := context.WithCancel(context.Background())
	go d.progressLoop(progressCtx)

	d.log.Info("dialer: starting",
		"campaign_id", d.cfg.CampaignID,
		"trunk", d.cfg.Trunk,
		"context", d.cfg.Context,
		"exten", d.cfg.Exten,
		"cps", d.limiter.String(),
		"max_channels", d.cfg.MaxChannels)

	origErr := d.originateLoop(ctx)

	stopProgress()
	// Stop originating, then give the live channels a bounded window to end.
	d.log.Info("dialer: no new calls, draining active channels",
		"in_flight", d.corr.InFlight(), "timeout", d.cfg.DrainTimeout)
	if !d.drain(d.cfg.DrainTimeout) {
		d.log.Warn("dialer: drain timeout reached, marking remaining calls as FAILED",
			"in_flight", d.corr.InFlight())
		d.corr.FinishAll("shutdown: drain timeout")
	}

	sub.Close()
	<-eventsDone

	d.log.Info("dialer: stopped",
		"originated", d.originated.Load(),
		"interested", d.interested.Load(),
		"completed", d.completed.Load(),
		"events_dropped", sub.Dropped())

	if origErr != nil && !errors.Is(origErr, context.Canceled) && !errors.Is(origErr, context.DeadlineExceeded) {
		return origErr
	}
	return nil
}

// originateLoop is the producer: claim a batch, then push each lead through the
// channel semaphore and the CPS limiter.
func (d *Dialer) originateLoop(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		// Do not claim leads while AMI is down; the leads stay PENDING.
		if !d.online.Load() {
			d.log.Debug("dialer: amI offline, waiting before claiming leads")
			if !sleepCtx(ctx, 500*time.Millisecond) {
				return nil
			}
			continue
		}

		leads, err := d.st.ClaimPendingLeads(ctx, d.cfg.CampaignID, d.cfg.BatchSize)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("dialer: claim leads: %w", err)
		}
		if len(leads) == 0 {
			// Nothing pending right now: if calls are still in flight, wait for
			// them to finish so late events are still correlated.
			if d.corr.InFlight() > 0 {
				if !sleepCtx(ctx, 250*time.Millisecond) {
					return nil
				}
				continue
			}
			d.log.Info("dialer: campaign finished, no pending leads")
			return nil
		}

		for i, lead := range leads {
			// Only the tail that was never sent back to Asterisk is reverted: the
			// leads before it already own a channel and are tracked by the
			// correlator.
			remaining := leads[i:]
			if ctx.Err() != nil {
				d.revertLeads(remaining)
				return nil
			}
			if !d.client.Connected() {
				d.revertLeads(remaining)
				break
			}
			// Semaphore: block until a channel slot is free.
			select {
			case d.slots <- struct{}{}:
			case <-ctx.Done():
				d.revertLeads(remaining)
				return nil
			}
			// Strict rate limit before touching the wire.
			if err := d.limiter.Wait(ctx); err != nil {
				<-d.slots
				d.revertLeads(remaining)
				return nil
			}
			if err := d.originate(ctx, lead); err != nil {
				d.log.Error("dialer: originate failed", "lead_id", lead.ID, "phone", lead.Phone, "err", err)
			}
		}
	}
}

// revertLeads returns claimed-but-never-dialed leads to PENDING.
func (d *Dialer) revertLeads(leads []store.Lead) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, l := range leads {
		if err := d.st.RevertLeadToPending(ctx, l.ID); err != nil {
			d.log.Error("dialer: could not revert lead", "lead_id", l.ID, "err", err)
		}
	}
}

// originate sends the async Originate for one lead. The correlator is
// registered *before* the write so an event arriving immediately still finds
// the call.
func (d *Dialer) originate(ctx context.Context, lead store.Lead) error {
	actionID := ami.NextActionID()
	d.corr.Register(actionID, lead)

	channel := d.cfg.Channel(lead.Phone)
	action := ami.NewMessage(
		"Action", "Originate",
		"ActionID", actionID,
		"Channel", channel,
		"Context", d.cfg.Context,
		"Exten", d.cfg.Exten,
		"Priority", strconv.Itoa(d.cfg.Priority),
		// Async is mandatory: without it Asterisk blocks the AMI response
		// until the whole call finishes, which would serialise everything.
		"Async", "true",
		// InheritCallerIDVariables is not what we need; we need raw channel
		// variables so the correlator sees them through VarSet.
		"Variable", fmt.Sprintf("%s=%d", VarLeadID, lead.ID),
	)
	action.Add("Variable", fmt.Sprintf("%s=%d", VarCampaignID, lead.CampaignID))
	if d.cfg.Originator != "" {
		action.Set("CallerID", d.cfg.Originator)
	}

	resp, err := d.client.Send(ctx, action)
	if err != nil {
		// The action never reached Asterisk: no channel, no events.
		d.corr.Cancel(actionID)
		ctx2, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if revertErr := d.st.RevertLeadToPending(ctx2, lead.ID); revertErr != nil {
			d.log.Error("dialer: could not revert lead after failed originate", "lead_id", lead.ID, "err", revertErr)
		}
		return err
	}
	d.originated.Add(1)
	d.log.Debug("dialer: originate accepted",
		"lead_id", lead.ID, "phone", lead.Phone, "channel", channel, "action_id", actionID,
		"response", resp.Get("Response"), "message", resp.Get("Message"))
	return nil
}

// drain waits until no call is in flight or the timeout expires.
func (d *Dialer) drain(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if d.corr.InFlight() == 0 {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return d.corr.InFlight() == 0
}

func (d *Dialer) progressLoop(ctx context.Context) {
	ticker := time.NewTicker(d.cfg.ProgressInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if d.corr.InFlight() == 0 && d.originated.Load() == 0 {
				continue
			}
			d.log.Info("dialer: progress",
				"originated", d.originated.Load(),
				"in_flight", d.corr.InFlight(),
				"interested", d.interested.Load(),
				"completed", d.completed.Load())
		}
	}
}

// Stats reports the counters accumulated by this run.
func (d *Dialer) Stats() (originated, interested, completed int64) {
	return d.originated.Load(), d.interested.Load(), d.completed.Load()
}

// sleepCtx sleeps for d and reports whether ctx is still alive afterwards.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}
