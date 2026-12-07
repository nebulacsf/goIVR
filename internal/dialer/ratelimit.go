package dialer

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// CPSLimiter is a strict token bucket with burst = 1: the dialer waits for one
// tick before every Originate, so N CPS means one call per 1/N seconds and
// never a burst at startup. It uses only the standard library (time.Ticker),
// which is all a fixed-rate limiter needs.
type CPSLimiter struct {
	interval  time.Duration
	unlimited bool
	ticker    *time.Ticker
	ticks     <-chan time.Time
}

// NewCPSLimiter builds a limiter for the given calls per second. A value <= 0
// disables the limit entirely (useful for lab runs).
func NewCPSLimiter(cps float64) (*CPSLimiter, error) {
	if cps < 0 {
		return nil, errors.New("dialer: cps must be >= 0")
	}
	if cps == 0 {
		return &CPSLimiter{unlimited: true}, nil
	}
	interval := time.Duration(float64(time.Second) / cps)
	if interval <= 0 {
		interval = time.Nanosecond
	}
	t := time.NewTicker(interval)
	return &CPSLimiter{interval: interval, ticker: t, ticks: t.C}, nil
}

// Interval returns the spacing between two allowed calls (0 when unlimited).
func (l *CPSLimiter) Interval() time.Duration { return l.interval }

// Wait blocks until the next call is allowed or ctx is cancelled.
func (l *CPSLimiter) Wait(ctx context.Context) error {
	if l == nil || l.unlimited {
		return ctx.Err()
	}
	select {
	case <-l.ticks:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop releases the ticker. Safe to call more than once and on a nil limiter.
func (l *CPSLimiter) Stop() {
	if l == nil || l.ticker == nil {
		return
	}
	l.ticker.Stop()
}

// String is used in startup logs.
func (l *CPSLimiter) String() string {
	if l == nil || l.unlimited {
		return "unlimited"
	}
	return fmt.Sprintf("%s per call (%.2f cps)", l.interval, float64(time.Second)/float64(l.interval))
}
