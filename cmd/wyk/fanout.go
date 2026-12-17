package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

// defaultCLIFanout is how many workspaces a one-shot multi-repo command
// queries at once. Measured 2026-12-17 on a 12-core Mac, 37 registered
// repos, `wyk inbox -all` with the 30s bd timeout: unbounded with the old
// 10s timeout lost 11 repos; 4 at a time took 35s idle / 29s under a
// test run, 8 took 17s / 19s, 12 took 15s idle, all with no failures. 8
// keeps most of the gain with headroom on smaller machines. The TUI's
// background refresh stays at its own, lower default.
const defaultCLIFanout = 8

// fanoutLimit is how many workspaces a multi-repo command queries at
// once: WYK_FETCH_CONCURRENCY (the knob the TUI also reads), else
// defaultCLIFanout. A var so tests can pin it.
var fanoutLimit = func() int { return beads.FanoutConcurrency(defaultCLIFanout) }

// boundedEach runs fn(i) for every i in [0, n), at most fanoutLimit() at
// a time, and returns once all have finished. The multi-repo commands
// used to start one bd process per registered repo at the same instant;
// with ~36 repos each cold-starting its embedded Dolt engine, every call
// missed the deadline although any one alone answered in about 2s
// (would-you-kindly-8sxl). The slot is taken before the goroutine starts,
// so a large registry never holds more than the cap in flight.
func boundedEach(n int, fn func(i int)) {
	limit := fanoutLimit()
	if limit < 1 {
		limit = 1
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}(i)
	}
	wg.Wait()
}

// readRetryBackoff is the pause before retrying a timed-out read; a var
// so tests do not sleep.
var readRetryBackoff = 250 * time.Millisecond

// retryRead runs a READ once more when its first attempt timed out — the
// usual cause is a cold Dolt engine that the first attempt has since
// warmed, the same reasoning as the TUI's retry. Any other error, and a
// cancelled ctx, return at once. Never wrap a write in this: a write that
// timed out may have landed, and a retry would apply it twice.
func retryRead[T any](ctx context.Context, read func(context.Context) (T, error)) (T, error) {
	v, err := read(ctx)
	if err == nil || !errors.Is(err, beads.ErrTimedOut) || ctx.Err() != nil {
		return v, err
	}
	select {
	case <-time.After(readRetryBackoff):
	case <-ctx.Done():
		return v, err
	}
	return read(ctx)
}
