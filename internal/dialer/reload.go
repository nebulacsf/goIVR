package dialer

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"goivr/internal/store"
)

// RestartOnlyFlags lists the `goivr setup` flags a running dialer cannot apply.
// They are decided when the process is built (the AMI client and the webhook
// dispatcher size themselves at construction), so a change to any of them needs
// a new `goivr run`. Everything else is reloadable in hot.
var RestartOnlyFlags = []string{
	"--ami-host", "--ami-port", "--ami-user", "--ami-secret", "--webhook-workers",
}

// Change is one configuration field moved by a reload, kept with both ends so
// the log says what actually changed instead of only that "something changed".
type Change struct {
	Field string
	From  string
	To    string
}

func (c Change) String() string { return fmt.Sprintf("%s: %s -> %s", c.Field, c.From, c.To) }

// ApplyConfig diffs a stored campaign row against the snapshot in force and
// publishes a new snapshot when anything reloadable moved. The fields that only
// exist in the objects built at construction (the AMI client and the webhook
// dispatcher workers) are not touched here: they are listed in RestartOnlyFlags.
//
// It returns the changes it made, which is what the caller logs.
func (d *Dialer) ApplyConfig(camp *store.Campaign) []Change {
	if camp == nil {
		return nil
	}
	cur := *d.current()
	// Start from the current snapshot so the intervals that `setup` does not own
	// (progress, heartbeat) keep their values.
	next := cur
	next.Trunk = camp.Trunk
	next.NumberPrefix = camp.NumberPrefix
	next.Context = camp.Context
	next.Exten = camp.Exten
	next.Originator = camp.Originator
	next.CPS = camp.CPS
	next.MaxChannels = camp.MaxChannels
	next.BatchSize = camp.BatchSize
	next.DrainTimeout = camp.DrainTimeout
	next.CallTimeout = camp.CallTimeout
	next.AutoReset = camp.AutoReset
	next.AutoResetLimit = camp.AutoResetLimit
	// Same normalisation the constructor applies, so a reload can never install
	// a value the initial load would have rejected or clamped.
	next.applyDefaults()

	var changes []Change
	add := func(field, from, to string) {
		if from != to {
			changes = append(changes, Change{Field: field, From: from, To: to})
		}
	}
	add("trunk", cur.Trunk, next.Trunk)
	add("number_prefix", cur.NumberPrefix, next.NumberPrefix)
	add("context", cur.Context, next.Context)
	add("exten", cur.Exten, next.Exten)
	add("originator", originatorForLog(cur.Originator), originatorForLog(next.Originator))
	add("cps", formatCPS(cur.CPS), formatCPS(next.CPS))
	add("max_channels", strconv.Itoa(cur.MaxChannels), strconv.Itoa(next.MaxChannels))
	add("batch_size", strconv.Itoa(cur.BatchSize), strconv.Itoa(next.BatchSize))
	add("drain_timeout", cur.DrainTimeout.String(), next.DrainTimeout.String())
	add("call_timeout", cur.CallTimeout.String(), next.CallTimeout.String())
	add("auto_reset", strconv.FormatBool(cur.AutoReset), strconv.FormatBool(next.AutoReset))
	add("auto_reset_limit", strconv.Itoa(cur.AutoResetLimit), strconv.Itoa(next.AutoResetLimit))

	urlFrom := ""
	if p := d.webhookURL.Load(); p != nil {
		urlFrom = *p
	}
	urlTo := strings.TrimSpace(camp.WebhookURL)
	add("webhook_url", urlFrom, urlTo)

	if len(changes) == 0 {
		return nil
	}
	// Publish the new snapshot first: the loops read it through current(), and
	// the resize helpers below only have to agree with what they will read.
	d.cfg.Store(&next)
	if next.MaxChannels != cur.MaxChannels {
		// Lowering the cap with calls in flight is safe: the live calls keep their
		// slot and no new Acquire succeeds until the occupancy is below the new
		// limit. Raising it wakes the waiters.
		d.slots.SetLimit(next.MaxChannels)
	}
	if next.CPS != cur.CPS {
		if err := d.limiter.SetRate(next.CPS); err != nil {
			d.log.Error("dialer: could not apply the new cps", "cps", next.CPS, "err", err)
		}
	}
	if urlFrom != urlTo {
		// The correlator reads the URL on every interested lead, so this takes
		// effect on the very next DTMF; the dispatcher uses the URL stamped on
		// each job, so the ones already queued keep the old destination.
		d.SetWebhookURL(urlTo)
	}
	return changes
}

// reloadConfig re-reads the campaign row and applies it when `setup` wrote a
// newer version. configured_at is the version: it is stamped on every setup and
// is the only change marker the schema has, so no column had to be added.
//
// It runs on the heartbeat tick, which already wakes every few seconds, so the
// reload costs one primary-key read per beat and nothing else.
func (d *Dialer) reloadConfig(ctx context.Context) {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()

	camp, err := d.st.CampaignByID(ctx, d.current().CampaignID)
	if err != nil {
		d.log.Debug("dialer: could not read the campaign for a hot reload", "err", err)
		return
	}
	if camp.ConfiguredAt == nil {
		return
	}
	if applied := d.appliedConfig.Load(); applied != nil && !camp.ConfiguredAt.After(*applied) {
		return
	}
	applied := *camp.ConfiguredAt
	changes := d.ApplyConfig(camp)
	// Mark the version as applied even when nothing reloadable moved: the row
	// changed in a restart-only field, and re-diffing it every tick would only
	// burn reads.
	d.appliedConfig.Store(&applied)
	if len(changes) == 0 {
		return
	}
	attrs := make([]any, 0, len(changes)*2)
	for _, ch := range changes {
		attrs = append(attrs, ch.Field, ch.To)
	}
	d.log.Info("dialer: applied configuration changes written by goivr setup while dialing", attrs...)
}

// formatCPS renders a rate the same way the limiter does, so a reload log line
// and the startup line can be compared without a unit in your head.
func formatCPS(cps float64) string {
	if cps <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%.2f cps", cps)
}

// ConfigVersion reports the campaign version this run last applied, or the zero
// time when the row had no configured_at. `goivr status` uses it to tell a
// change that is already live from one that is still waiting for the next tick.
func (d *Dialer) ConfigVersion() time.Time {
	if p := d.appliedConfig.Load(); p != nil {
		return *p
	}
	return time.Time{}
}
