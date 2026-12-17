package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

func pinFanoutLimit(t *testing.T, n int) {
	t.Helper()
	prev := fanoutLimit
	fanoutLimit = func() int { return n }
	t.Cleanup(func() { fanoutLimit = prev })
}

// boundedEach never runs more than the cap at once, and runs every index
// exactly once (would-you-kindly-8sxl: the unbounded fan-out timed out
// every repo at once).
func TestBoundedEach_CapsConcurrencyAndCoversEveryIndex(t *testing.T) {
	pinFanoutLimit(t, 3)
	var inFlight, peak atomic.Int32
	var mu sync.Mutex
	seen := map[int]int{}
	boundedEach(20, func(i int) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		inFlight.Add(-1)
		mu.Lock()
		seen[i]++
		mu.Unlock()
	})
	if p := peak.Load(); p > 3 {
		t.Errorf("peak concurrency %d, want <= 3", p)
	}
	if len(seen) != 20 {
		t.Fatalf("ran %d distinct indexes, want 20", len(seen))
	}
	for i, n := range seen {
		if n != 1 {
			t.Errorf("index %d ran %d times", i, n)
		}
	}
}

func TestBoundedEach_ZeroItems(t *testing.T) {
	boundedEach(0, func(int) { t.Fatal("fn called for an empty fan-out") })
}

func noRetryPause(t *testing.T) {
	t.Helper()
	prev := readRetryBackoff
	readRetryBackoff = 0
	t.Cleanup(func() { readRetryBackoff = prev })
}

func TestRetryRead_RetriesATimeoutOnce(t *testing.T) {
	noRetryPause(t)
	calls := 0
	v, err := retryRead(context.Background(), func(context.Context) (int, error) {
		calls++
		if calls == 1 {
			return 0, fmt.Errorf("bd query: %w", beads.ErrTimedOut)
		}
		return 7, nil
	})
	if v != 7 || err != nil || calls != 2 {
		t.Fatalf("v=%d err=%v calls=%d, want the retry's result after 2 calls", v, err, calls)
	}
}

func TestRetryRead_GivesUpAfterTheSecondTimeout(t *testing.T) {
	noRetryPause(t)
	calls := 0
	_, err := retryRead(context.Background(), func(context.Context) (int, error) {
		calls++
		return 0, fmt.Errorf("bd query: %w", beads.ErrTimedOut)
	})
	if !errors.Is(err, beads.ErrTimedOut) || calls != 2 {
		t.Fatalf("err=%v calls=%d, want the timeout after exactly 2 calls", err, calls)
	}
}

func TestRetryRead_DoesNotRetryOtherErrors(t *testing.T) {
	calls := 0
	_, err := retryRead(context.Background(), func(context.Context) (int, error) {
		calls++
		return 0, beads.ErrNoWorkspace
	})
	if !errors.Is(err, beads.ErrNoWorkspace) || calls != 1 {
		t.Fatalf("err=%v calls=%d, want one call", err, calls)
	}
}

func TestRetryRead_DoesNotRetryACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	_, _ = retryRead(ctx, func(context.Context) (int, error) {
		calls++
		return 0, beads.ErrTimedOut
	})
	if calls != 1 {
		t.Fatalf("calls=%d, want no retry once the caller gave up", calls)
	}
}
