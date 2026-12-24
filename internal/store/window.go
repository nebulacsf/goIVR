package store

import "time"

// Window is a half-open time range [Since, Until) applied to the timestamped
// tables of the store: call_logs.started_at, runs.started_at and
// webhook_queue.created_at. A zero bound means "open on that side", so a zero
// Window is the whole history, which is what every caller that predates the
// window selector keeps getting.
//
// Timestamps are persisted in the fixed-width UTC layout (timeLayout), so a
// Window is translated once, here, into the two strings the SQL comparisons
// expect. This is the only place where "how a window compares against the
// storage" is decided: the day/week/month arithmetic that turns a human
// selection into a Window belongs to the caller.
type Window struct {
	Since time.Time
	Until time.Time
}

// IsZero reports whether the window is open on both sides, i.e. the whole
// history.
func (w Window) IsZero() bool { return w.Since.IsZero() && w.Until.IsZero() }

// SinceStamp returns the inclusive lower bound in storage layout, or "" when
// the lower side is open.
func (w Window) SinceStamp() string {
	if w.Since.IsZero() {
		return ""
	}
	return w.Since.UTC().Format(timeLayout)
}

// UntilStamp returns the exclusive upper bound in storage layout, or "" when
// the upper side is open.
func (w Window) UntilStamp() string {
	if w.Until.IsZero() {
		return ""
	}
	return w.Until.UTC().Format(timeLayout)
}

// clause appends the window predicates for one column to a WHERE list and
// returns the extended arguments. Every windowed aggregate goes through it, so
// the five of them cannot disagree on inclusive/exclusive bounds.
func (w Window) clause(column string, where []string, args []any) ([]string, []any) {
	if since := w.SinceStamp(); since != "" {
		where = append(where, column+" >= ?")
		args = append(args, since)
	}
	if until := w.UntilStamp(); until != "" {
		where = append(where, column+" < ?")
		args = append(args, until)
	}
	return where, args
}
