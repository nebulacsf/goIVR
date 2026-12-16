package dialer

import (
	"context"
	"sync"
)

// Semaphore caps how many calls may be in flight. It replaces the buffered
// channel the dialer used before because a channel cannot be resized: `goivr
// setup` can change --max-channels while a run is dialing, and the new cap has
// to apply without restarting the process.
//
// The resize is safe with calls still in flight. Raising the limit wakes the
// waiters immediately. Lowering it never pulls a slot out from under a live
// call: the calls already tracked keep theirs, no new Acquire succeeds until
// the occupancy is below the new limit again, and every slot is still released
// by the correlator, which is the only code that knows a channel is really
// gone.
type Semaphore struct {
	mu    sync.Mutex
	limit int
	used  int
	// wakeup is closed and replaced every time a slot frees or the limit grows,
	// which is how the waiters are told to re-check the condition without a
	// sync.Cond (that one cannot be selected on alongside ctx.Done()).
	wakeup chan struct{}
}

// NewSemaphore builds a semaphore with the given limit, which must be > 0.
func NewSemaphore(limit int) *Semaphore {
	if limit <= 0 {
		limit = 1
	}
	return &Semaphore{limit: limit, wakeup: make(chan struct{})}
}

// Acquire takes one slot, blocking until one is free or ctx is cancelled. It
// returns ctx.Err() when the wait was cut short, in which case no slot is held.
func (s *Semaphore) Acquire(ctx context.Context) error {
	for {
		s.mu.Lock()
		if s.used < s.limit {
			s.used++
			s.mu.Unlock()
			return nil
		}
		// Read the signal channel under the lock: a Release or SetLimit that
		// happens after this point closes this exact channel, so the wakeup
		// cannot be missed.
		ch := s.wakeup
		s.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Release frees one slot and reports whether there was one to free. The dialer
// uses the return value to keep its completed counter honest: a call that never
// owned a slot must not be counted as finished.
func (s *Semaphore) Release() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used == 0 {
		return false
	}
	s.used--
	s.wakeupLocked()
	return true
}

// Used is the current occupancy, never above the limit that was in force when
// the slots were taken.
func (s *Semaphore) Used() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Limit is the cap currently in force.
func (s *Semaphore) Limit() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limit
}

// SetLimit changes the cap in hot. A lower limit takes effect as the calls in
// flight finish; the occupancy is never forced down, because a slot belongs to
// a live AMI channel until the correlator sees it end.
func (s *Semaphore) SetLimit(limit int) {
	if limit <= 0 {
		return
	}
	s.mu.Lock()
	if s.limit != limit {
		s.limit = limit
		// Raising the cap has to wake the waiters: they are asleep on the old
		// condition and would otherwise stay blocked until some call ended.
		s.wakeupLocked()
	}
	s.mu.Unlock()
}

// wakeupLocked broadcasts to every waiter that the condition changed. The
// caller must hold the mutex.
func (s *Semaphore) wakeupLocked() {
	close(s.wakeup)
	s.wakeup = make(chan struct{})
}
