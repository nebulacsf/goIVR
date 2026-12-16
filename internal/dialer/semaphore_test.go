package dialer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSemaphoreRespectsLimit(t *testing.T) {
	s := NewSemaphore(2)
	ctx := context.Background()
	if err := s.Acquire(ctx); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := s.Acquire(ctx); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if got := s.Used(); got != 2 {
		t.Fatalf("Used = %d, want 2", got)
	}

	// The third acquire has to block until a slot is released.
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := s.Acquire(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire over the limit = %v, want DeadlineExceeded", err)
	}
	if got := s.Used(); got != 2 {
		t.Fatalf("Used after a cancelled Acquire = %d, want 2", got)
	}

	if !s.Release() {
		t.Fatal("Release = false, want true")
	}
	if err := s.Acquire(ctx); err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	if got := s.Used(); got != 2 {
		t.Fatalf("Used = %d, want 2", got)
	}
}

func TestSemaphoreReleaseWithoutSlot(t *testing.T) {
	s := NewSemaphore(1)
	if s.Release() {
		t.Fatal("Release on an empty semaphore = true, want false")
	}
	if got := s.Used(); got != 0 {
		t.Fatalf("Used = %d, want 0", got)
	}
}

// Raising the cap in hot must wake the waiters instead of leaving them asleep
// on a condition that is already satisfied.
func TestSemaphoreSetLimitRaisesAndWakes(t *testing.T) {
	s := NewSemaphore(1)
	ctx := context.Background()
	if err := s.Acquire(ctx); err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	acquired := make(chan error, 1)
	go func() { acquired <- s.Acquire(ctx) }()

	select {
	case err := <-acquired:
		t.Fatalf("Acquire returned %v while the limit was still 1", err)
	case <-time.After(50 * time.Millisecond):
	}

	s.SetLimit(2)
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("Acquire after SetLimit: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Acquire was not woken by SetLimit")
	}
	if got := s.Used(); got != 2 {
		t.Fatalf("Used = %d, want 2", got)
	}
	if got := s.Limit(); got != 2 {
		t.Fatalf("Limit = %d, want 2", got)
	}
}

// Lowering the cap below the current occupancy must not yank a slot from a live
// call: the calls in flight keep theirs and nothing new is admitted until the
// occupancy is back under the new limit.
func TestSemaphoreSetLimitBelowOccupancy(t *testing.T) {
	s := NewSemaphore(4)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := s.Acquire(ctx); err != nil {
			t.Fatalf("Acquire %d: %v", i, err)
		}
	}

	s.SetLimit(1)
	if got := s.Used(); got != 3 {
		t.Fatalf("Used after lowering the limit = %d, want 3 (live calls keep their slot)", got)
	}
	if got := s.Limit(); got != 1 {
		t.Fatalf("Limit = %d, want 1", got)
	}

	// Still blocked while three calls are alive.
	shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := s.Acquire(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire with occupancy above the limit = %v, want DeadlineExceeded", err)
	}

	// Two calls end: the occupancy is 1, which equals the limit, so a new call
	// still cannot start until one more finishes.
	s.Release()
	s.Release()
	if got := s.Used(); got != 1 {
		t.Fatalf("Used = %d, want 1", got)
	}
	blockedCtx, cancelBlocked := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelBlocked()
	if err := s.Acquire(blockedCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire at exactly the limit = %v, want DeadlineExceeded", err)
	}

	// The last live call ends and the cap is honoured from now on.
	s.Release()
	if err := s.Acquire(ctx); err != nil {
		t.Fatalf("Acquire after the calls drained: %v", err)
	}
	if got := s.Used(); got != 1 {
		t.Fatalf("Used = %d, want 1", got)
	}
	overCtx, cancelOver := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelOver()
	if err := s.Acquire(overCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Acquire with limit 1 = %v, want DeadlineExceeded", err)
	}
}

// Concurrent Acquire/Release/SetLimit must keep the invariant occupancy <= limit
// of the moment the slots were taken, with no slot lost or duplicated.
func TestSemaphoreConcurrentResizeKeepsAccounting(t *testing.T) {
	s := NewSemaphore(3)
	ctx := context.Background()
	var wg sync.WaitGroup
	const workers = 16

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if err := s.Acquire(ctx); err != nil {
					return
				}
				s.Release()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 200; j++ {
			s.SetLimit(1 + j%5)
			time.Sleep(time.Millisecond)
		}
	}()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent Acquire/Release/SetLimit deadlocked")
	}
	if got := s.Used(); got != 0 {
		t.Fatalf("Used after every Release = %d, want 0", got)
	}
	// Every worker must be able to take a slot again: no slot was leaked.
	s.SetLimit(workers)
	for i := 0; i < workers; i++ {
		if err := s.Acquire(ctx); err != nil {
			t.Fatalf("Acquire %d after the storm: %v", i, err)
		}
	}
}
