// Package dialer contains the outbound engine: a strict CPS limiter, a
// channel semaphore, the AMI correlator that turns events into lead states and
// the Dialer that ties them together under a graceful shutdown.
package dialer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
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
	// CallTimeout bounds how long a single call may stay in flight without
	// reaching a terminal state. Asterisk does not always emit the closing
	// event (lost event, filtered subscription, correlator miss); without this
	// watchdog such a call would hold its channel slot until the process exits.
	CallTimeout time.Duration
	// Originator is the AMI header used as the caller id. Empty leaves
	// Asterisk's default.
	Originator string
	// ProgressInterval controls the periodic progress log.
	ProgressInterval time.Duration
	// HeartbeatInterval controls how often the run publishes its live counters
	// in SQLite (`goivr status` reads them). It is separate from
	// ProgressInterval because the log is for a human reading stderr while the
	// heartbeat is for another process polling every few seconds.
	HeartbeatInterval time.Duration
	// RunID is the row in `runs` this process records its history in. Zero
	// disables the durable counter update: the heartbeat is still written, so
	// a bare dialer (tests) keeps working without a test run row.
	RunID int64
	// AutoReset is the auto-reset policy: when the run has no PENDING lead left
	// and no call in flight, the leads of the ACTIVE lists that are not
	// PENDING/INTERESTED_1/ANSWERED_NO_DTMF go back to PENDING and the same run
	// keeps dialing instead of exiting.
	AutoReset bool
	// AutoResetLimit caps how many recycle passes one execution may do. Zero
	// means no limit: with AutoReset true the run then only ends with
	// `goivr stop`, a signal or an aborting error.
	AutoResetLimit int
	// MaxAttempts is the campaign retry budget. When AutoReset is on, the
	// recycle leaves alone the leads that already spent it, so the auto-reset
	// cannot undo the retry policy the operator configured.
	MaxAttempts int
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
	if c.CallTimeout <= 0 {
		c.CallTimeout = 120 * time.Second
	}
	if c.ProgressInterval <= 0 {
		c.ProgressInterval = 15 * time.Second
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = 5 * time.Second
	}
}

// Dialer originates calls for a campaign while respecting CPS and concurrency.
type Dialer struct {
	// cfg is an immutable snapshot published atomically. It is replaced, never
	// mutated, because `goivr setup` can rewrite the campaign row while the run
	// is dialing: originateLoop, watchdogLoop and the heartbeat all read it
	// concurrently with the reload. current() is the only reader.
	cfg    atomic.Pointer[Config]
	st     *store.Store
	client *ami.Client
	log    *slog.Logger

	corr    *Correlator
	limiter *CPSLimiter
	slots   *Semaphore

	// appliedConfig is the configured_at of the campaign row the current
	// snapshot was built from: it is the version that tells a hot reload
	// whether `setup` wrote something new, without adding a schema column.
	appliedConfig atomic.Pointer[time.Time]
	// webhookURL mirrors what was last handed to the correlator, so a reload
	// can tell whether the stored URL actually changed.
	webhookURL atomic.Pointer[string]
	// reloadMu serialises reloads: the startup one and the heartbeat one must
	// not interleave.
	reloadMu sync.Mutex

	// online gates new originates: while AMI is disconnected the loop waits
	// instead of burning leads against a dead socket.
	online atomic.Bool

	originated atomic.Int64
	interested atomic.Int64
	completed  atomic.Int64
	// autoResets counts the recycle passes this execution performed; it is what
	// AutoResetLimit is compared against and what `runs` persists.
	autoResets atomic.Int64
	// autoResetLimitHit records that the run stopped because it ran out of
	// recycle passes, so the caller can say so in `runs`.
	autoResetLimitHit atomic.Bool

	// pid and startedAt identify this run in the run_state heartbeat.
	pid       int
	startedAt time.Time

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
		st:        st,
		client:    client,
		log:       log,
		corr:      NewCorrelator(st, log),
		limiter:   limiter,
		slots:     NewSemaphore(cfg.MaxChannels),
		pid:       os.Getpid(),
		startedAt: time.Now().UTC(),
	}
	d.cfg.Store(&cfg)
	// Startup applies the stored version once (a no-op diff on a fresh process,
	// since the caller built the Config from the same row) and records it, so
	// the heartbeat tick only reloads when `setup` writes something newer.
	if camp, err := st.CampaignByID(context.Background(), cfg.CampaignID); err == nil && camp.ConfiguredAt != nil {
		applied := *camp.ConfiguredAt
		d.appliedConfig.Store(&applied)
	}
	// The correlator frees the semaphore slot when a call reaches a terminal
	// state; that is the only place that knows a channel is really gone.
	d.corr.SetRelease(func() {
		if d.slots.Release() {
			d.completed.Add(1)
		}
	})
	d.corr.SetInterestedCallback(func(string) { d.interested.Add(1) })
	return d, nil
}

// SetWebhookURL configures the destination stamped on the outbox rows created
// when a callee presses 1. Without it, interest is still persisted but no job
// is queued. It is safe to call while the run dials: that is how a webhook URL
// changed with `goivr setup` is applied in hot.
func (d *Dialer) SetWebhookURL(url string) {
	u := strings.TrimSpace(url)
	d.webhookURL.Store(&u)
	d.corr.SetWebhookURL(u)
}

// current returns the configuration snapshot in force. The returned pointer is
// read-only: a reload publishes a new snapshot instead of writing into this one.
func (d *Dialer) current() *Config { return d.cfg.Load() }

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

	// Only the events the correlator consumes: an unfiltered subscription drags
	// every channel of a shared Asterisk through the buffer for nothing.
	sub := d.client.Subscribe(correlatorEvents...)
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
	go d.watchdogLoop(progressCtx)

	// The heartbeat is what `goivr status --watch` reads to show the channel
	// occupancy and the live call rate: neither value exists in SQLite
	// otherwise. The row is removed on every exit path, so a heartbeat left
	// behind always means a process that was killed.
	heartbeatCtx, stopHeartbeat := context.WithCancel(context.Background())
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		d.heartbeatLoop(heartbeatCtx)
	}()
	defer func() {
		stopHeartbeat()
		<-heartbeatDone
		d.clearHeartbeat()
	}()

	d.log.Debug("dialer: starting",
		"campaign_id", d.current().CampaignID,
		"trunk", d.current().Trunk,
		"context", d.current().Context,
		"exten", d.current().Exten,
		"originator", originatorForLog(d.current().Originator),
		"cps", d.limiter.String(),
		"max_channels", d.current().MaxChannels,
		"call_timeout", d.current().CallTimeout)
	// Said out loud rather than implied: a `setup` that changes one of these
	// while the run dials is written to SQLite but cannot take effect here.
	d.log.Debug("dialer: fields that need a restart to apply",
		"flags", strings.Join(RestartOnlyFlags, ", "))

	origErr := d.originateLoop(ctx)

	stopProgress()
	// Stop originating, then give the live channels a bounded window to end.
	d.log.Debug("dialer: no new calls, draining active channels",
		"in_flight", d.corr.InFlight(), "timeout", d.current().DrainTimeout)
	// DrainTimeout is read here, not at startup, so a `setup --drain-timeout`
	// written while the campaign was dialing decides how long this shutdown
	// waits.
	if !d.drain(d.current().DrainTimeout) {
		d.log.Warn("dialer: drain timeout reached, marking remaining calls as FAILED",
			"in_flight", d.corr.InFlight())
		d.corr.FinishAll("shutdown: drain timeout")
	}

	sub.Close()
	<-eventsDone

	d.log.Debug("dialer: stopped",
		"originated", d.originated.Load(),
		"interested", d.interested.Load(),
		"completed", d.completed.Load(),
		"events_dropped", sub.Dropped())

	// A dropped event is a real failure (a lead that may never be classified),
	// so it must survive the level change that hid the counters above.
	if dropped := sub.Dropped(); dropped > 0 {
		d.log.Warn("dialer: AMI events were dropped because the consumer stalled",
			"events_dropped", dropped)
	}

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

		leads, err := d.st.ClaimPendingLeads(ctx, d.current().CampaignID, d.current().BatchSize)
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
			// The queue is exhausted and nothing is on the wire: the auto-reset
			// policy hands the leads of the ACTIVE lists back to PENDING so this
			// same run dials them again, bounded by AutoResetLimit.
			if done, err := d.maybeAutoReset(ctx); err != nil {
				return err
			} else if done {
				return nil
			}
			continue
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
			if err := d.slots.Acquire(ctx); err != nil {
				d.revertLeads(remaining)
				return nil
			}
			// Strict rate limit before touching the wire.
			if err := d.limiter.Wait(ctx); err != nil {
				d.slots.Release()
				d.revertLeads(remaining)
				return nil
			}
			if err := d.originate(ctx, lead); err != nil {
				d.log.Error("dialer: originate failed", "lead_id", lead.ID, "phone", lead.Phone, "err", err)
				if errors.Is(err, ErrOriginateRejected) {
					// A refusal is a configuration failure (unknown trunk, absent
					// context, unregistered peer), not a phone outcome: stop
					// before it burns the rest of the lead list. originate()
					// already reverted this lead and freed its slot; the tail
					// never reached Asterisk.
					d.revertLeads(remaining)
					return fmt.Errorf("dialer: aborting run after Asterisk refused the Originate: %w", err)
				}
			}
		}
	}
}

// maybeAutoReset applies the auto-reset policy when the queue is exhausted.
// It reports done=true when the run must stop: AutoReset is off, or the
// execution already used its AutoResetLimit passes. With AutoResetLimit == 0
// there is no limit, so it returns done=false forever and the run only ends
// with `goivr stop`, a signal or an aborting error.
func (d *Dialer) maybeAutoReset(ctx context.Context) (done bool, err error) {
	cfg := d.current()
	if !cfg.AutoReset {
		d.log.Debug("dialer: campaign finished, no pending leads")
		return true, nil
	}
	if used := d.autoResets.Load(); cfg.AutoResetLimit > 0 && used >= int64(cfg.AutoResetLimit) {
		d.autoResetLimitHit.Store(true)
		d.log.Info("dialer: auto-reset limit reached, campaign finished",
			"auto_resets", used, "auto_reset_limit", cfg.AutoResetLimit)
		return true, nil
	}
	// The queue is exhausted and nothing is on the wire, so the auto-reset
	// policy can safely hand leads back to PENDING.
	n, err := d.st.AutoResetCampaign(ctx, cfg.CampaignID, cfg.MaxAttempts)
	if err != nil {
		if ctx.Err() != nil {
			return true, nil
		}
		return false, fmt.Errorf("dialer: auto reset leads: %w", err)
	}
	if n == 0 {
		// Nothing to recycle: the ACTIVE lists have nothing but PENDING,
		// INTERESTED_1 and ANSWERED_NO_DTMF leads left. Repeating the query
		// would only burn SQLite reads, so the run ends here.
		d.log.Debug("dialer: campaign finished, auto-reset found no lead to recycle")
		return true, nil
	}
	used := d.autoResets.Add(1)
	d.log.Info("dialer: auto-reset applied, leads back in the queue",
		"count", n, "auto_resets", used, "auto_reset_limit", cfg.AutoResetLimit)
	return false, nil
}

// AutoResets reports how many auto-reset passes this execution performed.
func (d *Dialer) AutoResets() int64 { return d.autoResets.Load() }

// AutoResetLimitReached reports whether the run stopped because it used all
// the auto-reset passes the campaign allows.
func (d *Dialer) AutoResetLimitReached() bool { return d.autoResetLimitHit.Load() }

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

// ErrOriginateRejected reports that Asterisk refused the Originate action
// itself. No channel is created and no event is ever emitted for it, so the
// dialer has to undo the attempt on its own.
var ErrOriginateRejected = errors.New("dialer: originate rejected by Asterisk")

// outcomeOriginateRejected is the call_logs outcome written when Asterisk
// refuses an action. It is deliberately not a LeadState: the attempt failed
// before any call existed.
const outcomeOriginateRejected = "ORIGINATE_REJECTED"

// originateRejectedError carries the raw Asterisk reply, which is the only
// place the real cause (unknown trunk, missing context, unregistered peer)
// appears.
type originateRejectedError struct {
	channel string
	message string
}

func (e *originateRejectedError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("%s (channel %s)", ErrOriginateRejected, e.channel)
	}
	return fmt.Sprintf("%s: %s (channel %s)", ErrOriginateRejected, e.message, e.channel)
}

func (e *originateRejectedError) Unwrap() error { return ErrOriginateRejected }

// checkOriginateResponse turns the AMI reply to an Originate into an error.
// A synchronous rejection (unknown trunk, absent context/extension) is the
// case that matters: Asterisk sends "Response: Error" and then nothing else.
func checkOriginateResponse(resp *ami.Message, channel string) error {
	if resp == nil {
		return &originateRejectedError{channel: channel, message: "empty AMI response"}
	}
	if strings.EqualFold(resp.Get("Response"), "Success") {
		return nil
	}
	return &originateRejectedError{channel: channel, message: resp.Get("Message")}
}

// releaseSlot frees one channel slot without counting the call as completed.
// Every path where the Originate never produced a tracked call uses it.
func (d *Dialer) releaseSlot() { d.slots.Release() }

// auditReject records a refused Originate in the audit trail. The lead keeps
// its PENDING state: this is a configuration failure, not a call outcome.
func (d *Dialer) auditReject(lead store.Lead, actionID, cause string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := time.Now().UTC()
	entry := store.CallLog{
		CampaignID:  lead.CampaignID,
		ListID:      lead.ListID,
		LeadID:      lead.ID,
		Phone:       lead.Phone,
		Name:        lead.Name,
		ActionID:    actionID,
		Outcome:     outcomeOriginateRejected,
		HangupCause: cause,
		StartedAt:   now,
		FinishedAt:  now,
	}
	if err := d.st.InsertCallLog(ctx, entry); err != nil {
		d.log.Error("dialer: could not write originate-rejected call log", "lead_id", lead.ID, "err", err)
	}
}

// originate sends the async Originate for one lead. The correlator is
// registered *before* the write so an event arriving immediately still finds
// the call.
func (d *Dialer) originate(ctx context.Context, lead store.Lead) error {
	actionID := ami.NextActionID()
	d.corr.Register(actionID, lead)

	// Read the snapshot once: the channel string and the action it goes into
	// must be built from the same configuration, even if a reload lands in
	// between.
	cfg := d.current()
	channel := cfg.Channel(lead.Phone)
	action := ami.NewMessage(
		"Action", "Originate",
		"ActionID", actionID,
		"Channel", channel,
		"Context", cfg.Context,
		"Exten", cfg.Exten,
		"Priority", strconv.Itoa(cfg.Priority),
		// Async is mandatory: without it Asterisk blocks the AMI response
		// until the whole call finishes, which would serialise everything.
		"Async", "true",
		// InheritCallerIDVariables is not what we need; we need raw channel
		// variables so the correlator sees them through VarSet.
		"Variable", fmt.Sprintf("%s=%d", VarLeadID, lead.ID),
	)
	action.Add("Variable", fmt.Sprintf("%s=%d", VarCampaignID, lead.CampaignID))
	action.Add("Variable", fmt.Sprintf("%s=%d", VarListID, lead.ListID))
	if cfg.Originator != "" {
		action.Set("CallerID", cfg.Originator)
	}

	resp, err := d.client.Send(ctx, action)
	if err != nil {
		// The action never reached Asterisk: no channel, no events.
		d.corr.Cancel(actionID)
		d.releaseSlot()
		ctx2, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if revertErr := d.st.RevertLeadToPending(ctx2, lead.ID); revertErr != nil {
			d.log.Error("dialer: could not revert lead after failed originate", "lead_id", lead.ID, "err", revertErr)
		} else {
			logLeadState(d.log, lead.ID, lead.Phone, store.StatePending,
				"channel", channel, "source", "originate_error", "reason", err.Error())
		}
		return err
	}

	if rejectErr := checkOriginateResponse(resp, channel); rejectErr != nil {
		// Asterisk refused the action: no channel was created, so no event will
		// ever arrive for this ActionID. Undo the attempt completely instead of
		// leaving the call registered and the channel slot taken for the rest of
		// the run.
		d.corr.Cancel(actionID)
		d.releaseSlot()
		d.auditReject(lead, actionID, resp.Get("Message"))
		ctx2, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if revertErr := d.st.RevertLeadToPending(ctx2, lead.ID); revertErr != nil {
			d.log.Error("dialer: could not revert lead after rejected originate", "lead_id", lead.ID, "err", revertErr)
		} else {
			logLeadState(d.log, lead.ID, lead.Phone, store.StatePending,
				"channel", channel, "source", "originate_rejected", "reason", resp.Get("Message"))
		}
		return rejectErr
	}

	d.originated.Add(1)
	// The lead is already DIALING in SQLite: ClaimPendingLeads flipped it before
	// this Originate. Logging it here is what gives the console the first line
	// of every lead, in the same format as the rest of its transitions.
	logLeadState(d.log, lead.ID, lead.Phone, store.StateDialing,
		"channel", channel, "action_id", actionID)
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
	ticker := time.NewTicker(d.current().ProgressInterval)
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

// watchdogLoop closes calls that never received a final AMI event. Without it a
// single lost event would hold a channel slot until the process exits, silently
// shrinking --max-channels for the rest of the run.
func (d *Dialer) watchdogLoop(ctx context.Context) {
	interval := d.current().CallTimeout / 4
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// CallTimeout is read on every tick so a `setup --call-timeout`
			// applies to the calls already in flight, not only to the next run.
			timeout := d.current().CallTimeout
			for _, call := range d.corr.ExpireStale(time.Now().UTC().Add(-timeout)) {
				// Expiring a call always means Asterisk never told us how it
				// ended: a dropped event, a filtered subscription or a missed
				// correlation. Point at the cause instead of hiding it.
				d.log.Warn("dialer: call expired without a final AMI event, marking it FAILED",
					"lead_id", call.LeadID,
					"phone", call.Phone,
					"uniqueid", call.Uniqueid,
					"call_timeout", timeout)
			}
		}
	}
}

// Snapshot is the live state of one run: the counters that only exist in
// memory. It is what the heartbeat publishes so `goivr status` can show the
// channel occupancy of a process it is not part of.
type Snapshot struct {
	Originated  int64
	Interested  int64
	Completed   int64
	InFlight    int
	SlotsUsed   int
	MaxChannels int
	CPS         float64
}

// Snapshot reads the current counters. It is safe to call from any goroutine.
// SlotsUsed is the real channel occupancy: a slot is taken before the Originate
// and released only when the correlator sees the call end, so it is never lower
// than InFlight while the run is healthy.
func (d *Dialer) Snapshot() Snapshot {
	return Snapshot{
		Originated:  d.originated.Load(),
		Interested:  d.interested.Load(),
		Completed:   d.completed.Load(),
		InFlight:    d.corr.InFlight(),
		SlotsUsed:   d.slots.Used(),
		MaxChannels: d.slots.Limit(),
		CPS:         d.current().CPS,
	}
}

// heartbeatLoop persists the snapshot of this run on a timer. A failure is
// logged once per attempt but never aborts the run: the heartbeat is
// observability, not part of the dialing path.
func (d *Dialer) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(d.current().HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// The heartbeat already ticks every few seconds, so the campaign row
			// is compared against the applied version here instead of on a
			// second timer: a `setup` written while the run dials is picked up
			// in the next beat with no extra load on the WAL.
			d.reloadConfig(ctx)
			d.publishHeartbeat(ctx)
		}
	}
}

// publishHeartbeat writes the current snapshot to run_state and mirrors the
// counters into the durable `runs` row of this execution. run_state is the live
// pair of numbers `status --watch` polls; `runs` keeps them after the process
// is gone, which is what `goivr runs` prints.
func (d *Dialer) publishHeartbeat(ctx context.Context) {
	snap := d.Snapshot()
	now := time.Now().UTC()
	err := d.st.UpsertRunState(ctx, store.RunState{
		CampaignID:  d.current().CampaignID,
		PID:         d.pid,
		RunID:       int(d.current().RunID),
		StartedAt:   d.startedAt,
		HeartbeatAt: now,
		Originated:  int(snap.Originated),
		Interested:  int(snap.Interested),
		Completed:   int(snap.Completed),
		InFlight:    snap.InFlight,
		SlotsUsed:   snap.SlotsUsed,
		MaxChannels: snap.MaxChannels,
	})
	if err != nil {
		d.log.Debug("dialer: could not write run heartbeat", "err", err)
	}
	if runID := d.current().RunID; runID > 0 {
		if err := d.st.UpdateRunCounters(ctx, runID, int(snap.Originated), int(snap.Interested), int(snap.Completed), now); err != nil {
			d.log.Debug("dialer: could not update the run counters", "run_id", runID, "err", err)
		}
	}
}

// clearHeartbeat removes this run's row. It uses a background context because
// Run calls it after its own context may already be cancelled.
func (d *Dialer) clearHeartbeat() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.st.ClearRunState(ctx, d.current().CampaignID, d.pid); err != nil {
		d.log.Debug("dialer: could not clear run heartbeat", "err", err)
	}
}

// Stats reports the counters accumulated by this run.
func (d *Dialer) Stats() (originated, interested, completed int64) {
	return d.originated.Load(), d.interested.Load(), d.completed.Load()
}

// originatorForLog renders the caller id for the startup log without lying by
// omission: an unset value must be visible as such, because it means every call
// goes out with Asterisk's default caller id.
func originatorForLog(originator string) string {
	if strings.TrimSpace(originator) == "" {
		return "<asterisk default>"
	}
	return originator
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
