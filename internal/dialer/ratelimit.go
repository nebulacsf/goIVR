package dialer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// CPSLimiter is a strict token bucket with burst = 1: the dialer waits for one
// tick before every Originate, so N CPS means one call per 1/N seconds and
// never a burst at startup. It uses only the standard library (time.Ticker),
// which is all a fixed-rate limiter needs.
//
// The rate is mutable: `goivr setup --cps` can change while a run is dialing,
// and the new spacing has to apply from the next call without recreating the
// dialer. The ticker is therefore rebuilt under the mutex and the waiters are
// woken through a broadcast channel so they pick the new ticker up instead of
// sleeping on a stopped one.
type CPSLimiter struct {
	mu        sync.Mutex
	interval  time.Duration
	unlimited bool
	ticker    *time.Ticker
	ticks     <-chan time.Time
	// changed is closed and replaced on every rate change. Waiters select on it
	// so a rate change never leaves one blocked on the ticker that was stopped.
	changed chan struct{}
}

// NewCPSLimiter builds a limiter for the given calls per second. A value <= 0
// disables the limit entirely (useful for lab runs).
func NewCPSLimiter(cps float64) (*CPSLimiter, error) {
	l := &CPSLimiter{changed: make(chan struct{})}
	if err := l.SetRate(cps); err != nil {
		return nil, err
	}
	return l, nil
}

// SetRate changes the rate of the limiter in place. It is the hot-reload entry
// point: 0 disables the limit and anything below 0 is rejected.
//
// A caller already waiting for a tick is not granted a call by the change
// itself; it re-enters the wait and gets one tick from the new ticker, so
// raising the rate never produces a burst either.
func (l *CPSLimiter) SetRate(cps float64) error {
	if l == nil {
		return nil
	}
	if cps < 0 {
		return errors.New("dialer: cps must be >= 0")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.changed == nil {
		l.changed = make(chan struct{})
	}
	if l.ticker != nil {
		l.ticker.Stop()
		l.ticker = nil
		l.ticks = nil
	}
	switch {
	case cps == 0:
		l.unlimited = true
		l.interval = 0
	default:
		interval := time.Duration(float64(time.Second) / cps)
		if interval <= 0 {
			interval = time.Nanosecond
		}
		l.unlimited = false
		l.interval = interval
		l.ticker = time.NewTicker(interval)
		l.ticks = l.ticker.C
	}
	// Broadcast: a waiter blocked on the previous ticker must re-read the rate.
	close(l.changed)
	l.changed = make(chan struct{})
	return nil
}

// Interval returns the spacing between two allowed calls (0 when unlimited).
func (l *CPSLimiter) Interval() time.Duration {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.interval
}

// Wait blocks until the next call is allowed or ctx is cancelled.
func (l *CPSLimiter) Wait(ctx context.Context) error {
	if l == nil {
		return ctx.Err()
	}
	for {
		l.mu.Lock()
		unlimited, ticks, changed := l.unlimited, l.ticks, l.changed
		l.mu.Unlock()
		if unlimited {
			return ctx.Err()
		}
		select {
		case <-ticks:
			return nil
		case <-changed:
			// The rate changed while waiting: re-read it and wait again.
			continue
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Stop releases the ticker. Safe to call more than once and on a nil limiter.
func (l *CPSLimiter) Stop() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ticker == nil {
		return
	}
	l.ticker.Stop()
	l.ticker = nil
	l.ticks = nil
}

// String is used in startup logs.
func (l *CPSLimiter) String() string {
	if l == nil {
		return "unlimited"
	}
	l.mu.Lock()
	unlimited, interval := l.unlimited, l.interval
	l.mu.Unlock()
	if unlimited || interval <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%s per call (%.2f cps)", interval, float64(time.Second)/float64(interval))
}
