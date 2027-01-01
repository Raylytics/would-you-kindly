package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
	"github.com/raylytics/would-you-kindly/internal/filter"
	"github.com/raylytics/would-you-kindly/internal/workspace"
)

// BDSource is a single-repo Source backed by the bd CLI. It centralises
// the preset → bd-command mapping so the TUI itself stays free of
// command-line semantics. It also satisfies Mutator so the write
// keystrokes (c / H / n) dispatch through it.
//
// When Name is non-empty, Fetch decorates each returned Issue with
// Repo=Name and Branch=<git branch of Client.Dir>. The TUI uses
// those to render the Repo/Branch columns; setting Name is the way
// a caller in single-repo mode opts into the roborev-like layout
// rather than hiding the columns.
type BDSource struct {
	Client *beads.Client
	// Me is the current user, used by PresetMine. Empty means
	// "mine" degrades to all open issues.
	Me string
	// Name is the display label for the Repo column. Empty leaves
	// Repo blank on each issue (legacy behaviour).
	Name string
	// DepSem is an optional shared semaphore for the HUMAN-BLOCK
	// dep-scan. nil means "allocate a local channel" (the
	// single-repo path). MultiBDSource sets this to a single
	// shared channel across every sub so the global bd-subprocess
	// concurrency is bounded regardless of registry size.
	DepSem chan struct{}
	// IncludeClosed routes PresetAll through Client.ListAll
	// (bd list --all) and drops the status!=closed clause from
	// other presets' queries. Toggled by the C key.
	IncludeClosed bool
}

// Compile-time check that BDSource satisfies the three interfaces.
var (
	_ Source    = (*BDSource)(nil)
	_ Mutator   = (*BDSource)(nil)
	_ Detailer  = (*BDSource)(nil)
	_ DepLister = (*BDSource)(nil)
)

// Fetch dispatches to the right bd subcommand for the preset, then
// decorates the result with Repo/Branch when Name is set.
// depLister is the minimum surface markBlockedByHuman needs from
// a Client — the real *beads.Client satisfies it, and tests inject
// stubs that return canned dep lists so the dep-scan loop can be
// exercised without a real bd binary. Both methods are BATCHED: the
// per-issue form they replaced spawned one subprocess per row and
// starved the list fetches (would-you-kindly-3frr).
type depLister interface {
	ListDepsBatch(ctx context.Context, ids []string) (map[string][]beads.Dependency, error)
	ListByIDs(ctx context.Context, ids []string) ([]beads.Issue, error)
	// ListDeps is the per-issue fallback for the one case batching
	// cannot answer: bd replying in the single-issue shape to a
	// multi-id request (beads.ErrUnattributableDeps).
	ListDeps(ctx context.Context, id string) ([]beads.Issue, error)
}

// fetchCall identifies which bd subcommand BDSource.Fetch will
// invoke for a given preset + IncludeClosed combination. Exposing
// the routing decision as a value (rather than burying it inside
// Fetch's switch) lets tests assert "this combination resolves to
// list-all, not query-empty-string" without standing up a fake bd
// Client.
type fetchCall int

const (
	fetchReady fetchCall = iota
	fetchList
	fetchListAll
	fetchQuery
	// fetchBlocked is `bd list` (every non-closed issue, edges inline)
	// reduced by filterBlocked — what `bd blocked` computes. A
	// status=blocked query would miss the issues bd leaves `open`
	// while a `blocks` dependency is still open
	// (would-you-kindly-p00h.3).
	fetchBlocked
	// fetchMine is `bd list` (or `--all` with IncludeClosed) reduced to
	// the rows whose Turn badge is a human one (isMineRow). No bd query
	// can express it: HUMAN-BLOCK is computed from dependency edges, and
	// the old `assignee=<me>` query put agents' rows in the person's
	// view whenever bd recorded their name on a claim.
	fetchMine
	// fetchHuman is the same list reduced to the rows badged HUMAN
	// (isHumanRow): the `human` label, plus what the person claimed
	// for themselves — a claim no `label=human` query would find.
	fetchHuman
)

// pickFetchCall resolves the preset + flags to a bd subcommand
// choice. The query string is meaningful only when call==fetchQuery.
// Default-branch presets whose QueryWithClosed result collapses to
// "" (e.g. mine with no resolved identity and IncludeClosed=true)
// are routed to list/listall — bd query "" would error.
func (s *BDSource) pickFetchCall(p filter.Preset) (fetchCall, string) {
	switch p {
	case filter.PresetReady:
		// bd ready has blocker-aware semantics that bd query cannot
		// reproduce; defer to it. IncludeClosed has no effect — bd
		// ready is open-only by definition.
		return fetchReady, ""
	case filter.PresetBlocked:
		// Dependency-blocked issues stay status=open in bd; only the
		// list payload (edges inline) can tell them apart from ready
		// work. IncludeClosed has no effect: a closed issue is never
		// blocked, and its blockers no longer block.
		return fetchBlocked, ""
	case filter.PresetMine:
		return fetchMine, ""
	case filter.PresetHuman:
		return fetchHuman, ""
	case filter.PresetAll:
		// "all" in the TUI means "all non-closed" by default —
		// opening wyk should show actionable work, not the full
		// history. C toggles IncludeClosed and switches us to
		// `bd list --all` for the archive view.
		if s.IncludeClosed {
			return fetchListAll, ""
		}
		return fetchList, ""
	default:
		q := filter.QueryWithClosed(p, s.Me, s.IncludeClosed)
		if q == "" {
			// QueryWithClosed can legitimately return "" for a
			// preset where every clause has been dropped — e.g.
			// `mine` with no resolved identity (Me=="") and
			// IncludeClosed=true. The preset chip stays accurate
			// (user still sees the "mine" filter) even though the
			// result is "everything" — there's no narrower query
			// we can express, so degrading to all is more useful
			// than the bd-error banner an empty query produces.
			if s.IncludeClosed {
				return fetchListAll, ""
			}
			return fetchList, ""
		}
		return fetchQuery, q
	}
}

func (s *BDSource) Fetch(ctx context.Context, p filter.Preset) ([]beads.Issue, error) {
	var issues []beads.Issue
	var err error
	call, q := s.pickFetchCall(p)
	switch call {
	case fetchReady:
		issues, err = s.Client.Ready(ctx)
	case fetchListAll:
		issues, err = s.Client.ListAll(ctx)
	case fetchList:
		issues, err = s.Client.List(ctx)
	case fetchQuery:
		issues, err = s.Client.Query(ctx, q)
	case fetchBlocked:
		issues, err = s.Client.List(ctx)
		if err == nil {
			issues = filterBlocked(issues)
		}
	case fetchMine, fetchHuman:
		if s.IncludeClosed {
			issues, err = s.Client.ListAll(ctx)
		} else {
			issues, err = s.Client.List(ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	decorateIssues(issues, s.Name, func() string { return gitBranch(ctx, s.Client.Dir) })
	markBlockedByHuman(ctx, s.Client, issues, s.DepSem)
	if call == fetchMine || call == fetchHuman {
		keep := isMineRow
		if call == fetchHuman {
			keep = isHumanRow
		}
		kept := issues[:0]
		for _, i := range issues {
			if keep(i, s.Me) {
				kept = append(kept, i)
			}
		}
		issues = kept
	}
	return issues, nil
}

// filterBlocked keeps, from one workspace's non-closed issues, the rows
// a person means by "blocked": status is `blocked`, or the issue has a
// `blocks` dependency on another issue of the same non-closed set.
// That is the rule `bd blocked` and `bd ready` apply; bd leaves such an
// issue `open`, so `status=blocked` alone under-reports. A blocker that
// is not in the set is closed (or lives in another workspace, which
// wyk's single-workspace edges cannot see) and does not block.
func filterBlocked(nonClosed []beads.Issue) []beads.Issue {
	open := openIDSet(nonClosed)
	var out []beads.Issue
	for _, i := range nonClosed {
		if isBlockedRow(i, open) {
			out = append(out, i)
		}
	}
	return out
}

// openIDSet indexes the non-closed IDs of a slice.
func openIDSet(issues []beads.Issue) map[string]bool {
	open := make(map[string]bool, len(issues))
	for _, i := range issues {
		if i.Status != "closed" {
			open[i.ID] = true
		}
	}
	return open
}

// isBlockedRow is filterBlocked's per-row rule against a precomputed
// open-ID set; shared with the in-memory preset approximation so the
// instant paint and the live fetch agree.
func isBlockedRow(i beads.Issue, open map[string]bool) bool {
	if i.Status == "closed" {
		return false
	}
	if i.Status == "blocked" {
		return true
	}
	for _, id := range i.BlockingDependencies() {
		if open[id] {
			return true
		}
	}
	return false
}

// markBlockedByHumanConcurrency is the default cap on in-flight
// `bd dep list` subprocesses when markBlockedByHuman runs on its
// own (single-repo Source). Multi-repo callers (MultiBDSource)
// inject a shared semaphore sized to this same value, so the
// GLOBAL bd-subprocess count per refresh is bounded by this
// constant regardless of how many workspaces are registered —
// rather than scaling as M*8 with a per-workspace cap.
const markBlockedByHumanConcurrency = 8

// fetchConcurrency caps how many per-repo `bd list` fetches run at
// once inside FetchWithSubErrors. Each fetch can cold-start that
// workspace's embedded-Dolt engine, and launching all N at once
// (the old unbounded fan-out) made every engine contend for CPU/IO
// at the same instant — a thundering herd that routinely blew past
// the bd client's per-call 10s deadline once a few repos were
// registered. Throttling entry to a small window keeps each
// individual fetch under that deadline while still overlapping
// enough to beat the sequential cost. Kept below
// markBlockedByHumanConcurrency on purpose: the dep-scan is cheap
// `bd dep list` calls against an already-warm engine, whereas these
// are the expensive cold-start `bd list` calls we actually need to
// rate-limit.
//
// Overridable via WYK_FETCH_CONCURRENCY (whole number >= 1) so a user
// with many repos / a slow filesystem can tune the fan-out without a
// recompile (would-you-kindly-qhdf). beads.FanoutConcurrency is the one
// parser: the CLI's multi-repo commands read the same knob. A var, not a
// const, so the env is read once at package load and every call site
// below picks it up.
const defaultFetchConcurrency = 4

var fetchConcurrency = beads.FanoutConcurrency(defaultFetchConcurrency)

// fetchRetryBaseBackoff is the floor delay before a transient-timeout
// retry. fetchRetryBackoff staggers per-index on top of it so a wave
// of simultaneous timeouts doesn't all retry at the same instant and
// re-create the thundering herd. By retry time the first wave has
// warmed the OS/Dolt cache, so a single concurrency-capped retry
// almost always lands well under the deadline — the same thing the
// user's manual `r` does.
const fetchRetryBaseBackoff = 150 * time.Millisecond

func fetchRetryBackoff(i int) time.Duration {
	return fetchRetryBaseBackoff + time.Duration(i%fetchConcurrency)*80*time.Millisecond
}

// markBlockedByHuman stamps Issue.BlockedByHuman=true on every agent
// task that is blocked by a human task — the HUMAN-BLOCK badge. Spelled
// out, all three must hold:
//
//   - the row is an agent task: not human-labelled, not closed (whether
//     or not it carries src:agent — an unlabelled row is AGENT too);
//   - it depends on another issue through a `blocks` edge — parent-child,
//     related, discovered-from and the like do not gate work;
//   - that blocker is a human task that is still open. A closed human
//     task has stopped blocking anything.
//
// It costs at most TWO bd subprocesses for the whole slice: one
// batched `bd dep list id1 id2 …` for the edges, and one batched
// `bd list --id …` to resolve the labels of blockers that aren't
// already in the fetched set. It used to be one `bd dep list` PER
// candidate row, capped at 8 concurrent — on a 24-workspace refresh
// that meant 100+ subprocess spawns competing with the per-repo list
// fetches, so those fetches blew their deadline and whole repos
// reported "failed to load" (would-you-kindly-3frr).
//
// sem still bounds the calls so a many-workspace refresh can't put
// 2*M bd processes in flight at once; nil allocates a local one.
// Best-effort throughout: a failed lookup loses the badge for the
// affected rows, never the fetch.
//
// Same-workspace only — the blocker has to be reachable via the same
// bd Client. Cross-workspace deps (rare in practice) fall through and
// the row keeps the plain AGENT badge.
func markBlockedByHuman(ctx context.Context, c depLister, issues []beads.Issue, sem chan struct{}) {
	if c == nil {
		return
	}
	candidates := make([]int, 0, len(issues))
	for i := range issues {
		if isAgentInboxCandidate(issues[i]) {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		return
	}
	if sem == nil {
		sem = make(chan struct{}, markBlockedByHumanConcurrency)
	}
	// withSem runs one bd call against the SHARED budget. Note it wraps
	// each call rather than being held for the whole function: holding
	// one token throughout and then fanning out underneath it would let
	// each of the 8 holders spawn its own extra subprocesses, so the
	// global bound MultiBDSource's shared DepSem exists to enforce
	// would multiply by the fan-out width instead of capping it
	// (roborev #4034). Every bd call below goes through here, so total
	// in-flight dep subprocesses stay ≤ markBlockedByHumanConcurrency
	// across every workspace. Reports false when ctx ended first.
	withSem := func(fn func()) bool {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return false
		}
		fn()
		return true
	}

	// human/known are seeded from the rows we already hold: any blocker
	// that's also on screen needs no lookup at all.
	human := make(map[string]bool, len(issues))
	known := make(map[string]bool, len(issues))
	for i := range issues {
		known[issues[i].ID] = true
		if isOpenHumanTask(issues[i]) {
			human[issues[i].ID] = true
		}
	}

	// bd embeds each issue's edge set in `bd list` / `bd ready`, so the
	// default and ready presets already carry everything this scan
	// needs — asking bd again would be re-fetching data we were handed
	// (roborev #4031). Only issues that arrived WITHOUT edges (the
	// query-backed presets, whose payload omits `dependencies`) cost a
	// round-trip.
	deps := make(map[string][]beads.Dependency, len(candidates))
	var missing []string
	for _, i := range candidates {
		if len(issues[i].Dependencies) > 0 {
			deps[issues[i].ID] = issues[i].Dependencies
			continue
		}
		missing = append(missing, issues[i].ID)
	}
	if len(missing) > 0 {
		var fetched map[string][]beads.Dependency
		var err error
		if !withSem(func() { fetched, err = c.ListDepsBatch(ctx, missing) }) {
			return
		}
		switch {
		case errors.Is(err, beads.ErrUnattributableDeps):
			// bd answered in the single-issue shape for a multi-id
			// request (it does that when any id fails to resolve), so
			// nothing in the response says which issue owns which edge.
			// Fall back to the per-issue form rather than lose every
			// badge in the workspace. That form returns the blocker
			// ISSUES, labels included, so record their human-ness here
			// and skip the resolution round-trip below entirely.
			//
			// Concurrent, not a serial walk: on a query-backed preset
			// `missing` can hold dozens of candidates, and doing them
			// one after another inside BDSource.Fetch is slower than
			// either the batch it replaces or the 8-wide fan-out that
			// preceded it — the fetch-time blowout this whole path was
			// tuned to avoid (roborev #4033). The width comes from the
			// SHARED sem via withSem, so this fan-out competes for the
			// same global budget as every other workspace's rather than
			// multiplying it.
			var fallbackWG sync.WaitGroup
			var mu sync.Mutex
			for _, id := range missing {
				if ctx.Err() != nil {
					break // a canceled fetch stops dispatching more
				}
				fallbackWG.Add(1)
				go func(id string) {
					defer fallbackWG.Done()
					var single []beads.Issue
					var serr error
					if !withSem(func() { single, serr = c.ListDeps(ctx, id) }) || serr != nil {
						return
					}
					mu.Lock()
					defer mu.Unlock()
					for _, b := range single {
						known[b.ID] = true
						if isOpenHumanTask(b) {
							human[b.ID] = true
						}
						deps[id] = append(deps[id], beads.Dependency{IssueID: id, DependsOnID: b.ID})
					}
				}(id)
			}
			fallbackWG.Wait()
		case err != nil:
			// Best-effort: keep whatever the embedded edges gave us.
		default:
			for id, ds := range fetched {
				deps[id] = ds
			}
		}
	}
	if len(deps) == 0 {
		return
	}
	var unknown []string
	seen := make(map[string]bool)
	for _, ds := range deps {
		for _, d := range ds {
			if d.DependsOnID == "" || known[d.DependsOnID] || seen[d.DependsOnID] {
				continue
			}
			seen[d.DependsOnID] = true
			unknown = append(unknown, d.DependsOnID)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown) // stable argv → cacheable, and deterministic in tests
		var blockers []beads.Issue
		var err error
		withSem(func() { blockers, err = c.ListByIDs(ctx, unknown) })
		if err == nil {
			for _, b := range blockers {
				if isOpenHumanTask(b) {
					human[b.ID] = true
				}
			}
		}
	}

	for _, i := range candidates {
		for _, d := range deps[issues[i].ID] {
			// Only a `blocks` edge gates work; an untyped edge is one
			// (bd's default, and what the per-issue fallback yields).
			if (d.Type == "" || d.Type == "blocks") && human[d.DependsOnID] {
				issues[i].BlockedByHuman = true
				break
			}
		}
	}
}

// isAgentInboxCandidate reports whether the issue is in scope for
// the HUMAN-BLOCK dep-aware check: an agent task (NOT human-flagged —
// with or without src:agent, since an unlabelled row is AGENT too),
// still open, with at least one dependency (no point shelling out
// otherwise).
func isAgentInboxCandidate(i beads.Issue) bool {
	return !i.IsHuman() && i.Status != "closed" && i.DependencyCount > 0
}

// isOpenHumanTask is the blocker half of HUMAN-BLOCK: a human task that
// is not closed. Once the person closes it, it blocks nothing.
func isOpenHumanTask(i beads.Issue) bool {
	return i.IsHuman() && i.Status != "closed"
}

// decorateIssues stamps every issue with Repo=name and a lazily-
// resolved Branch — but only when name is non-empty. The branch
// lookup is deferred via a closure so callers don't pay the
// git-shell-out cost when name is empty (the legacy single-repo
// layout). Package-private; the seam exists for tests.
func decorateIssues(issues []beads.Issue, name string, branchFn func() string) {
	if name == "" {
		return
	}
	branch := branchFn()
	for i := range issues {
		issues[i].Repo = name
		issues[i].Branch = branch
	}
}

// --- Mutator implementation (single-repo) ---
// BDSource ignores Repo on the issue — it has only one workspace
// to write to. The Issue.ID field is the only thing that reaches bd.

func (s *BDSource) Close(ctx context.Context, i beads.Issue) error {
	return s.Client.Close(ctx, i.ID)
}

// CloseMany closes the issues in one bd call (BulkCloser). A batch
// error is attributed to every issue in it — bd doesn't tell us which
// ID it choked on in a way worth parsing, and the user's recovery is
// the same either way (the rows keep their marks; retry).
func (s *BDSource) CloseMany(ctx context.Context, issues []beads.Issue) []BulkFailure {
	ids := make([]string, len(issues))
	for i, iss := range issues {
		ids[i] = iss.ID
	}
	if err := s.Client.CloseMany(ctx, ids); err != nil {
		out := make([]BulkFailure, len(issues))
		for i, iss := range issues {
			out[i] = BulkFailure{Issue: iss, Err: err}
		}
		return out
	}
	return nil
}

func (s *BDSource) Reopen(ctx context.Context, i beads.Issue) error {
	return s.Client.Reopen(ctx, i.ID)
}

func (s *BDSource) SetDefer(ctx context.Context, i beads.Issue, when string) error {
	return s.Client.SetDefer(ctx, i.ID, when)
}

func (s *BDSource) SetPriority(ctx context.Context, i beads.Issue, p int) error {
	return s.Client.SetPriority(ctx, i.ID, p)
}

func (s *BDSource) SetIssueType(ctx context.Context, i beads.Issue, issueType string) error {
	return s.Client.SetIssueType(ctx, i.ID, issueType)
}

func (s *BDSource) RawBD(ctx context.Context, _ /* repo */ string, args []string) ([]byte, error) {
	return s.Client.RawRun(ctx, args)
}

func (s *BDSource) SetAssignee(ctx context.Context, i beads.Issue, assignee string) error {
	return s.Client.SetAssignee(ctx, i.ID, assignee)
}

func (s *BDSource) SetDescription(ctx context.Context, i beads.Issue, body string) error {
	return s.Client.SetDescription(ctx, i.ID, body)
}

func (s *BDSource) AddLabel(ctx context.Context, i beads.Issue, label string) error {
	return s.Client.AddLabel(ctx, i.ID, label)
}

func (s *BDSource) RemoveLabel(ctx context.Context, i beads.Issue, label string) error {
	return s.Client.RemoveLabel(ctx, i.ID, label)
}

func (s *BDSource) Note(ctx context.Context, i beads.Issue, text string) error {
	return s.Client.Note(ctx, i.ID, text)
}

// Create runs `bd create` with the given title and the src:human
// label (this user filed it for themselves). The repo arg is ignored
// in single-repo mode — BDSource only has one client to write to.
// assignee is the owner the new issue lands on; the caller is
// responsible for refusing to dispatch when assignee is empty so
// the orphan case never makes it to bd.
func (s *BDSource) Create(ctx context.Context, _ /* repo */, title, assignee string) (string, error) {
	return s.Client.Create(ctx, beads.CreateOptions{
		Title: title,
		// `N` means "a task for me": filed by a person (src:human) AND
		// waiting on one (human), so it is badged HUMAN and lands in the
		// human and mine views.
		Labels:    []string{"src:human", "human"},
		IssueType: "task",
		Assignee:  assignee,
	})
}

// ListDeps returns the direct dependencies of issue id, shelling
// through to the underlying bd Client. Satisfies DepLister so the
// TUI's topological deps-sort can resolve the visible set's edges
// without reaching past the Source. Best-effort by virtue of
// Client.ListDeps — a missing/malformed dep block yields an empty
// slice rather than an error.
func (s *BDSource) ListDeps(ctx context.Context, id string) ([]beads.Issue, error) {
	rows, err := s.Client.ListDeps(ctx, id)
	return s.stampName(rows), err
}

// stampName gives dependency rows the Repo that Fetch and Detail give
// every other row from this workspace. The model keys its dependency
// caches by Repo and ID, so a row without it would be a different issue
// to the model than the same issue in the list. A no-op when the source
// has no Name (a sub of MultiBDSource, which stamps rows itself).
func (s *BDSource) stampName(rows []beads.Issue) []beads.Issue {
	if s.Name == "" {
		return rows
	}
	for i := range rows {
		if rows[i].Repo == "" {
			rows[i].Repo = s.Name
		}
	}
	return rows
}

// ListDependents returns the direct dependents of issue id (the
// issues it blocks), shelling through to the underlying bd Client.
// Satisfies DepLister's reverse-direction half so the detail view's
// "dependents" section can render. Thin pass-through, same contract
// as ListDeps — see Client.ListDependents.
func (s *BDSource) ListDependents(ctx context.Context, id string) ([]beads.Issue, error) {
	rows, err := s.Client.ListDependents(ctx, id)
	return s.stampName(rows), err
}

// Detail runs `bd show <id>` and decorates the resulting issue with
// Repo/Branch so callers can treat it like any other Source-derived
// Issue.
func (s *BDSource) Detail(ctx context.Context, i beads.Issue) (beads.Issue, error) {
	full, err := s.Client.Show(ctx, i.ID)
	if err != nil {
		return beads.Issue{}, err
	}
	if s.Name != "" {
		full.Repo = s.Name
		full.Branch = gitBranch(ctx, s.Client.Dir)
	}
	return full, nil
}

// --- MultiBDSource: union of multiple bd workspaces -----------------

// fullSource is anything that can read, write, AND detail-fetch a bd
// workspace. Used by MultiBDSource so tests can inject a stub
// instead of going through a real BDSource with a hidden runner.
type fullSource interface {
	Source
	Mutator
	Detailer
	DepLister
}

// subRepo is one row in MultiBDSource's per-repo table. Held as an
// interface (fullSource) so tests can substitute a stub for the real
// BDSource; `branchFn` takes a context so a canceled Fetch (TUI
// quit, refresh-during-refresh) actually unblocks any in-flight
// `git rev-parse`. Tests pass a constant.
type subRepo struct {
	name string
	src  fullSource
	// path is the repo's working dir, used to stat .beads for the
	// per-repo fetch cache (would-you-kindly-jipr). Empty disables
	// caching for this sub (e.g. test stubs) — the stat fails, so the
	// fetch always runs live.
	path     string
	branchFn func(context.Context) string
	// prefixFn resolves this workspace's REAL bd issue_prefix, which
	// is not reliably `name` (that comes from the directory). Probed
	// at most once per process and memoized — it only changes if
	// someone runs `bd rename-prefix`. Returns "" when bd can't answer
	// (older bd, broken workspace), which the leak guard treats as
	// "fall back to name-based matching". Nil for test stubs.
	prefixFn func(context.Context) string
}

// memoPrefix wraps a prefix probe so the bd call happens at most once
// per sub for the process's lifetime, no matter how many refreshes run.
//
// TRANSIENT failures are deliberately not memoized. The likeliest
// failure here is a cold-start timeout — the same condition the fetch
// below retries — and caching it would silently downgrade that
// workspace to the weaker name-based guard for the life of the
// process, exactly when the user believes the exact check is on
// (roborev #4033). A timeout or cancellation therefore leaves the
// probe unsettled so the next refresh (by then warm) can retry.
// Permanent failures settle: a bd that has no `config get
// issue_prefix` won't grow one, and re-asking every refresh would add
// a subprocess per repo per tick for nothing. Either way the failure
// is already recorded — Client.run routes every failed bd call to
// beads.ErrorSink and the debug log — so the degraded guard is
// visible in `wyk bugreport` without a second log line here.
func memoPrefix(probe func(context.Context) (string, error)) func(context.Context) string {
	var (
		mu       sync.Mutex
		prefix   string
		settled  bool
		timeouts int
	)
	return func(ctx context.Context) string {
		mu.Lock()
		defer mu.Unlock()
		if settled {
			return prefix
		}
		p, err := probe(ctx)
		switch {
		case err == nil:
			prefix, settled = p, true
		case ctx.Err() != nil:
			// The refresh itself was canceled — that says nothing
			// about this workspace, so it doesn't count as an attempt.
		case errors.Is(err, beads.ErrTimedOut):
			// Retry, but only so many times. A workspace that keeps
			// timing out is a slow/cold one — precisely the kind whose
			// `bd list` is also struggling — and re-probing every
			// refresh burns a full 10s fetch slot ahead of its cache
			// fast path, starving the other subs and making THEIR
			// timeouts likelier (roborev #4034). After the cap it
			// settles onto the name-based guard for good.
			if timeouts++; timeouts >= maxTransientPrefixProbes {
				settled = true
			}
		default:
			settled = true // permanent; stop asking
		}
		return prefix
	}
}

// maxTransientPrefixProbes bounds how many times a timing-out
// issue_prefix probe is retried across refreshes before the sub gives
// up and keeps the weaker name-based guard. Small on purpose: the
// point of retrying at all is to survive ONE cold start, not to keep
// paying a subprocess per repo per tick forever.
const maxTransientPrefixProbes = 3

// FetchError pairs a sub-source's display name with the error that
// sub-source returned. Surfaced atomically with the fetched issues
// (via MultiSource.FetchWithSubErrors) so the TUI can render a
// banner — a sub that errors out otherwise contributes zero rows
// and is invisible to the user (the bug that hid domo-mcp's
// broken state).
type FetchError struct {
	Repo string
	Err  error
}

// MultiSource is the optional interface MultiBDSource satisfies so
// callers can fetch issues AND per-sub failures in a single atomic
// snapshot. Single-repo BDSource doesn't implement it — there's no
// "other repo" to fail. The model runtime type-asserts and prefers
// this method over plain Source.Fetch when available.
//
// Returning errors directly (rather than stashing them on the
// source and exposing a getter) is deliberate: a getter races with
// concurrent fetches scheduled by the auto-refresh tick — the model
// could read errors from fetch N+1 alongside issues from fetch N.
// Atomic return eliminates that window.
type MultiSource interface {
	FetchWithSubErrors(ctx context.Context, p filter.Preset) ([]beads.Issue, []FetchError, error)
}

// MultiBDSource queries every registered bd workspace and unions
// the results, populating Issue.Repo and Issue.Branch on each row
// so the TUI can show them as columns. Mutator methods route to the
// right sub by reading Issue.Repo (which Fetch populates) — there
// is no bare-ID fallback. Issues with an empty Repo are a
// programmer error in this package and produce a clear "repo not
// set" failure rather than a silent ID-collision mis-route.
type MultiBDSource struct {
	subs []subRepo

	// Per-repo fetch cache (would-you-kindly-jipr). A refresh re-queries
	// every registered repo via bd, which scales poorly with registry
	// size; most refreshes (a tick, or an fs-event from ONE repo's write)
	// leave the other repos unchanged. We skip the bd subprocess for a
	// repo whose .beads/ mtime matches a recent cache entry for the
	// requested preset. Keyed by (repo, preset) — not repo alone — so
	// the background "all" superset fetch (model.go's supersetCmd) and
	// the current view's refresh ticks each keep their own entry
	// instead of evicting each other's, which would turn every tick
	// after the prefetch back into a full fan-out
	// (would-you-kindly-t5ab). Invalidated by: an mtime change (covers
	// every bd write, local or external, since bd's temp-file+rename
	// writes bump the dir mtime), SetIncludeClosed (changes query
	// semantics without touching .beads), an explicit InvalidateCache
	// (the manual `r` refresh), and a TTL backstop that self-heals any
	// missed mtime signal.
	cacheMu sync.Mutex
	cache   map[subCacheKey]subCacheEntry

	// Per-preset fan-out progress for the TUI's loading band
	// (would-you-kindly-ocgy): how many subs have settled (cache hit,
	// result, or error) out of how many this fetch covers. Keyed by
	// preset because the background all-superset prefetch runs
	// concurrently with the current view's ticks; the model asks for
	// the preset it is showing. Read from the UI goroutine while the
	// fan-out writes it, hence the mutex.
	progMu   sync.Mutex
	progress map[filter.Preset]fetchProgress
}

// fetchProgress is one in-flight (or just-finished) fan-out's tally.
// gen identifies the fan-out that owns it: a cancelled fetch's
// goroutines still unwind through progressStep, and without the gen
// they would count against the fan-out that replaced them (`r` on
// all while the adopted prefetch runs, a C toggle, a quick
// ready→human→ready) and show "35/29 repos" (roborev #6937).
type fetchProgress struct {
	done, total int
	gen         uint64
}

// FetchProgress reports how far the most recent fan-out for p has got:
// done subs out of total. total == 0 means no fetch for p has started.
// Satisfies the model's optional progress interface.
func (m *MultiBDSource) FetchProgress(p filter.Preset) (done, total int) {
	m.progMu.Lock()
	defer m.progMu.Unlock()
	fp := m.progress[p]
	return fp.done, fp.total
}

// progressStart opens a new tally for p and returns its generation;
// any earlier fan-out for p is thereby disowned.
func (m *MultiBDSource) progressStart(p filter.Preset, total int) uint64 {
	m.progMu.Lock()
	defer m.progMu.Unlock()
	if m.progress == nil {
		m.progress = make(map[filter.Preset]fetchProgress)
	}
	gen := m.progress[p].gen + 1
	m.progress[p] = fetchProgress{total: total, gen: gen}
	return gen
}

// progressStep counts one settled sub for the fan-out identified by
// gen; a step from a superseded fan-out is dropped.
func (m *MultiBDSource) progressStep(p filter.Preset, gen uint64) {
	m.progMu.Lock()
	defer m.progMu.Unlock()
	fp := m.progress[p]
	if fp.gen != gen {
		return
	}
	fp.done++
	m.progress[p] = fp
}

// subCacheKey addresses one repo's cached result for one preset.
type subCacheKey struct {
	name   string
	preset filter.Preset
}

// subCacheEntry is one repo's cached fetch result for one preset.
type subCacheEntry struct {
	mtime  time.Time
	at     time.Time
	issues []beads.Issue
	// NB: the git branch is deliberately NOT cached — it's decoupled
	// from .beads mtime (a `git checkout` wouldn't invalidate), so the
	// fetch re-derives it live on every hit (roborev #1850).
}

// fetchCacheTTL bounds how long a cache entry is trusted even if its
// .beads mtime never changes — a backstop against a missed mtime signal.
// Generous because mtime + the manual `r` refresh are the real freshness
// mechanisms; the TTL just guarantees eventual self-heal.
const fetchCacheTTL = 5 * time.Minute

// beadsMtime returns the freshness stamp for repoPath's bd data, and
// ok=true when it can be stat'd. ok=false (empty path, missing dir, stat
// error) means "freshness unknown" — the caller must NOT serve from cache.
//
// The stamp is the newest of .beads itself and each embedded-Dolt
// database's noms manifest. bd's embedded Dolt backend commits under
// .beads/embeddeddolt/<db>/.dolt/noms/, which never changes the mtime of
// .beads: keyed on .beads alone, a close was followed by a fetch served
// from the pre-close cache, and the closed row came back for up to the
// TTL (would-you-kindly-06rm). Every Dolt commit rewrites the manifest.
func beadsMtime(repoPath string) (time.Time, bool) {
	if repoPath == "" {
		return time.Time{}, false
	}
	dir := filepath.Join(repoPath, ".beads")
	fi, err := os.Stat(dir)
	if err != nil {
		return time.Time{}, false
	}
	newest := fi.ModTime()
	manifests, _ := filepath.Glob(filepath.Join(dir, "embeddeddolt", "*", ".dolt", "noms", "manifest"))
	for _, p := range manifests {
		if mi, err := os.Stat(p); err == nil && mi.ModTime().After(newest) {
			newest = mi.ModTime()
		}
	}
	return newest, true
}

// cacheGet returns the cached issues+branch for name when the entry
// matches the requested preset, the current .beads mtime, and is within
// the TTL. Returns a COPY so a downstream in-place re-stamp can't corrupt
// the cached slice.
func (m *MultiBDSource) cacheGet(name string, p filter.Preset, mtime time.Time) ([]beads.Issue, bool) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	e, ok := m.cache[subCacheKey{name, p}]
	if !ok || !e.mtime.Equal(mtime) || time.Since(e.at) > fetchCacheTTL {
		return nil, false
	}
	return cloneIssues(e.issues), true
}

// cachePut snapshots a fresh fetch result for name. Stores a COPY so the
// fetch path's subsequent in-place re-stamp doesn't mutate the entry.
func (m *MultiBDSource) cachePut(name string, p filter.Preset, mtime time.Time, issues []beads.Issue) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.cache == nil {
		m.cache = make(map[subCacheKey]subCacheEntry)
	}
	m.cache[subCacheKey{name, p}] = subCacheEntry{mtime: mtime, at: time.Now(), issues: cloneIssues(issues)}
}

// InvalidateCache drops every cached fetch result, forcing the next
// FetchWithSubErrors to re-query every repo live. Called on the manual
// `r` refresh and whenever query semantics change (SetIncludeClosed).
func (m *MultiBDSource) InvalidateCache() {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	m.cache = nil
}

// cloneIssues returns a shallow copy of the slice (new backing array,
// shared inner slices like Labels — which the render/leak-guard paths
// never mutate). Enough to stop top-level struct aliasing between the
// cache and the live fetch result.
func cloneIssues(in []beads.Issue) []beads.Issue {
	if in == nil {
		return nil
	}
	out := make([]beads.Issue, len(in))
	copy(out, in)
	return out
}

// ClosedToggler is the optional interface a Source implements to
// honor the C-key "show closed" toggle. BDSource and MultiBDSource
// both satisfy it; the model runtime type-asserts.
type ClosedToggler interface {
	SetIncludeClosed(v bool)
}

// cacheInvalidator is the optional interface a Source implements to drop
// any internal fetch cache on demand. MultiBDSource satisfies it; the
// model calls it on the manual `r` refresh so the user can always force
// fresh data (would-you-kindly-jipr).
type cacheInvalidator interface {
	InvalidateCache()
}

// SetIncludeClosed makes BDSource satisfy ClosedToggler so a
// single-repo model can flip the state through the same seam as
// the multi-repo path.
func (s *BDSource) SetIncludeClosed(v bool) {
	s.IncludeClosed = v
}

// SetIncludeClosed propagates the C-key toggle to every sub-source
// in registry order so the next Fetch returns the requested scope
// across all repos in one shot.
func (m *MultiBDSource) SetIncludeClosed(v bool) {
	for _, sub := range m.subs {
		if bds, ok := sub.src.(*BDSource); ok {
			bds.IncludeClosed = v
		}
	}
	// The cache is keyed on (preset, mtime) but NOT on IncludeClosed, and
	// toggling it changes what a fetch returns without touching .beads —
	// so drop the cache to avoid serving the old closed-ness.
	m.InvalidateCache()
}

// Compile-time check.
var (
	_ Source      = (*MultiBDSource)(nil)
	_ Mutator     = (*MultiBDSource)(nil)
	_ Detailer    = (*MultiBDSource)(nil)
	_ DepLister   = (*MultiBDSource)(nil)
	_ MultiSource = (*MultiBDSource)(nil)
)

// NewMultiBDSource constructs a multi-repo source from a list of
// (client, displayName) pairs. The two slices are positionally
// coupled, so an explicit length check up front turns a programmer
// error into a real error instead of an `index out of range` panic
// at the first Fetch.
func NewMultiBDSource(clients []*beads.Client, names []string, me string) (*MultiBDSource, error) {
	if len(clients) != len(names) {
		return nil, fmt.Errorf("clients/names length mismatch: %d clients, %d names",
			len(clients), len(names))
	}
	// One shared semaphore across every sub so the GLOBAL count
	// of in-flight `bd dep list` subprocesses per refresh stays
	// bounded by markBlockedByHumanConcurrency, not M * that.
	// Without sharing, a 10-repo registry could fan out 80
	// concurrent subprocesses on each refresh tick.
	depSem := make(chan struct{}, markBlockedByHumanConcurrency)
	subs := make([]subRepo, len(clients))
	for i, c := range clients {
		dir := c.Dir
		client := c
		subs[i] = subRepo{
			name:     names[i],
			src:      &BDSource{Client: c, Me: me, DepSem: depSem},
			path:     dir,
			branchFn: func(ctx context.Context) string { return gitBranch(ctx, dir) },
			prefixFn: memoPrefix(client.IssuePrefix),
		}
	}
	return &MultiBDSource{subs: subs}, nil
}

// Fetch satisfies Source. Discards per-sub error detail; callers
// that need it should use FetchWithSubErrors via the MultiSource
// interface.
func (m *MultiBDSource) Fetch(ctx context.Context, p filter.Preset) ([]beads.Issue, error) {
	issues, _, err := m.FetchWithSubErrors(ctx, p)
	return issues, err
}

// FetchWithSubErrors queries every sub-source concurrently and
// concatenates their results in stable registry order. Each row is
// decorated with its repo name and the repo's current git branch.
// Per-repo errors are tolerated as long as at least one repo
// returned data; if every repo errored, the first error (in
// registry order) is surfaced as the top-level error. Either way
// the per-sub error slice is returned atomically with the issues so
// callers don't race a concurrent next fetch.
//
// Parallelism matters because each sub.Fetch shells out to `bd`,
// and with 4–5 registered workspaces the sequential cost was
// user-perceptible on every refresh.
func (m *MultiBDSource) FetchWithSubErrors(ctx context.Context, p filter.Preset) ([]beads.Issue, []FetchError, error) {
	type result struct {
		issues []beads.Issue
		err    error
	}
	results := make([]result, len(m.subs))
	branches := make([]string, len(m.subs))
	// prefixes is resolved inside the SAME fan-out as the fetches, not
	// in the sequential guard loop below: the probe is a bd subprocess,
	// and running 24 of them one after another added seconds to first
	// paint. memoPrefix makes it a once-per-process cost, so every
	// later refresh finds these already resolved.
	prefixes := make([]string, len(m.subs))

	// fetchSem bounds how many sub-fetches cold-start at once. It's
	// allocated per-call rather than held as a shared field (like
	// depSem): in practice only one refresh is ever in flight — the
	// model's tick chain coalesces overlapping ticks (see model.go's
	// in-flight guard) — so a per-call channel is simpler and just as
	// correct, and it can't accidentally serialise two legitimately
	// concurrent FetchWithSubErrors callers against each other.
	// Acquiring from a buffered channel never blocks past a token
	// release, and the bd call inside already respects ctx, so a
	// canceled fetch still unwinds promptly.
	fetchSem := make(chan struct{}, fetchConcurrency)

	progGen := m.progressStart(p, len(m.subs))
	var wg sync.WaitGroup
	for i, sub := range m.subs {
		wg.Add(1)
		go func(i int, sub subRepo) {
			defer wg.Done()
			defer m.progressStep(p, progGen)
			// A workspace whose metadata.json is missing or names a
			// database that isn't on disk makes bd open an EMPTY default
			// database and answer "no issues" without failing — so the
			// repo silently contributes zero rows while its real data
			// sits in .beads/embeddeddolt/<name> (would-you-kindly-dcby).
			// Report that as this sub's error instead of asking bd: the
			// banner then names the repo and points at wyk doctor. Also
			// skips the subprocess, which in that degraded state bumps
			// the .beads mtime on every read and defeated the cache
			// below (would-you-kindly-o9gq). Re-checked every refresh
			// (two stats and a readdir) so restoring the file heals the
			// view on the next tick.
			if sub.path != "" {
				if mm := workspace.Check(sub.path); mm != nil {
					results[i] = result{err: mm}
					return
				}
			}
			// Resolve this workspace's real bd prefix alongside its
			// fetch. Memoized, so only the first refresh pays — but it
			// IS a cold bd subprocess, so it takes a fetchSem slot like
			// any other: N unbounded concurrent cold spawns is the
			// precise thing that saturates Dolt and pushes the per-repo
			// list past its deadline (would-you-kindly-3frr, roborev
			// #4033). Done before the cache fast path on purpose — the
			// guard below needs a prefix on the cache-served path too,
			// and after the first refresh this costs nothing.
			if sub.prefixFn != nil {
				func() {
					select {
					case fetchSem <- struct{}{}:
						defer func() { <-fetchSem }()
					case <-ctx.Done():
						return
					}
					prefixes[i] = sub.prefixFn(ctx)
				}()
			}
			// Per-repo cache fast path (would-you-kindly-jipr): if .beads
			// can be stat'd and a recent entry matches this preset + mtime,
			// reuse it and SKIP the bd subprocess entirely. A failed stat
			// (ok==false) disables caching for this sub — always fetch live.
			mtime, statOK := beadsMtime(sub.path)
			if statOK {
				if cached, hit := m.cacheGet(sub.name, p, mtime); hit {
					results[i] = result{issues: cached}
					// Re-derive the branch LIVE even on a cache hit: a
					// `git checkout` changes the branch WITHOUT touching
					// .beads/, so the cached mtime wouldn't catch it. The
					// git rev-parse is far cheaper than the bd subprocess
					// the cache is skipping (roborev #1850/#1849).
					branches[i] = sub.branchFn(ctx)
					return
				}
			}
			// Each attempt acquires the semaphore for its own duration
			// so the retry stays concurrency-capped too — a retry wave
			// can't blow past fetchConcurrency.
			fetchOnce := func() ([]beads.Issue, error) {
				// A cancelled fetch (superseded by a preset switch)
				// shouldn't queue for a slot it will only use to fail.
				select {
				case fetchSem <- struct{}{}:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				defer func() { <-fetchSem }()
				return sub.src.Fetch(ctx, p)
			}
			issues, err := fetchOnce()
			// Retry ONCE on a transient timeout (cold Dolt engine under
			// concurrent-cold-start contention). errors.Is gates strictly
			// on ErrTimedOut so permanent failures (ErrNoWorkspace,
			// ErrBDNotFound, real bd errors) fail fast without doubling
			// latency. ctx.Err() guards against retrying a fetch the
			// caller already abandoned.
			if err != nil && errors.Is(err, beads.ErrTimedOut) && ctx.Err() == nil {
				select {
				case <-time.After(fetchRetryBackoff(i)):
				case <-ctx.Done():
				}
				if ctx.Err() == nil {
					issues, err = fetchOnce()
				}
			}
			results[i] = result{issues: issues, err: err}
			if err == nil {
				branches[i] = sub.branchFn(ctx)
				// Cache the fresh result so the next refresh can skip this
				// repo's bd call until its .beads/ changes (only when the
				// mtime is known — never cache on an unknown stat). Not
				// after a cancel either: the WAITING-ON-HUMAN scan returns
				// early without an error when its context ends, and caching
				// that would show those rows as AGENT until the entry aged
				// out.
				if statOK && ctx.Err() == nil {
					m.cachePut(sub.name, p, mtime, issues)
				}
			}
		}(i, sub)
	}
	wg.Wait()

	// Cross-workspace leak guard. Precompute every workspace's claim
	// token, sorted longest-first, so we can do longest-prefix-match on
	// each issue ID. A naive "ID starts with my token + '-'" check
	// misroutes when registrations nest — subs `foo` and `foo-bar`: an
	// issue `foo-bar-1` matches both `foo-` and `foo-bar-`, and the
	// shorter sub would mis-claim it. Resolving to the LONGEST matching
	// token catches foreign-prefix and nested-prefix collisions in one
	// rule, and the longest-first discipline has to survive the switch
	// to bd-reported prefixes or nesting silently returns
	// (roborev #4033).
	//
	// A sub's token is its bd-reported issue_prefix when the probe
	// succeeded, else its registry name as a best guess.
	claim := make([]string, len(m.subs))
	for i, sub := range m.subs {
		if prefixes[i] != "" {
			claim[i] = prefixes[i]
		} else {
			claim[i] = sub.name
		}
	}
	tokensByLen := append([]string(nil), claim...)
	sort.Slice(tokensByLen, func(i, j int) bool { return len(tokensByLen[i]) > len(tokensByLen[j]) })

	// longestPrefixMatch returns the longest workspace token T such
	// that id begins with T + "-". Empty string means no registered
	// workspace claims this ID.
	longestPrefixMatch := func(id string) string {
		for _, n := range tokensByLen {
			if strings.HasPrefix(id, n+"-") {
				return n
			}
		}
		return ""
	}

	var all []beads.Issue
	var firstErr error
	var fetchErrs []FetchError
	for i, sub := range m.subs {
		r := results[i]
		if r.err != nil {
			fetchErrs = append(fetchErrs, FetchError{Repo: sub.name, Err: r.err})
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", sub.name, r.err)
			}
			continue
		}
		// Drop any issue that demonstrably belongs to ANOTHER
		// registered workspace. bd has been observed serving foreign
		// workspace data when a sub's `.beads/` is broken (e.g. a dead
		// jsonl-only export alongside other healthy workspaces, bd's
		// daemon then returns whichever workspace is currently warm).
		// Without this guard, those foreign rows render attributed to
		// the wrong repo, hiding a P0 bug as a duplicate-looking row.
		//
		// Ask bd for this workspace's real issue_prefix rather than
		// inferring it from the folder. A workspace's prefix is chosen
		// at `bd init` and is frequently NOT its directory name — which
		// is where the registry name comes from — so requiring the ID
		// to start with the registry name emptied every such workspace
		// and reported it as failed even though bd was serving exactly
		// the right data (would-you-kindly-qp14).
		//
		// With the true prefix in hand the test is exact and works in
		// BOTH directions: rows that aren't ours are dropped no matter
		// whose they are. That matters beyond display, because
		// repoForIssue routes WRITES by Issue.Repo — a leaked row that
		// renders under the wrong repo would send a close to the wrong
		// workspace (roborev #4031).
		//
		// When bd can't tell us (older bd, broken workspace), fall back
		// to the weaker "some OTHER registered sub claims this ID"
		// rule: it still catches registered-workspace crossover and
		// still doesn't punish a prefix that merely differs from the
		// folder name.
		prefix := prefixes[i]
		isForeign := func(id string) bool {
			owner := longestPrefixMatch(id)
			if prefix != "" {
				// Probe succeeded: exact. `owner` (not a bare
				// HasPrefix) so a nested sibling's row — `wyk-web-1`
				// arriving in the `wyk` sub — resolves to the sibling
				// and is dropped instead of being stamped Repo=wyk and
				// making a later close target the wrong workspace.
				return owner != prefix
			}
			// Probe failed: fall back to the weaker "some OTHER
			// workspace claims this ID" rule, which still catches
			// crossover without punishing a prefix that merely differs
			// from the folder name (would-you-kindly-qp14).
			return owner != "" && owner != sub.name
		}
		var clean []beads.Issue
		var foreign int
		for j := range r.issues {
			if isForeign(r.issues[j].ID) {
				foreign++
				continue
			}
			r.issues[j].Repo = sub.name
			r.issues[j].Branch = branches[i]
			clean = append(clean, r.issues[j])
		}
		if foreign > 0 {
			expected := prefix
			if expected == "" {
				expected = sub.name
			}
			fetchErrs = append(fetchErrs, FetchError{
				Repo: sub.name,
				Err: fmt.Errorf("%d issue(s) did not carry this workspace's %q prefix — bd may be serving the wrong workspace; check `wyk doctor` and ~/.config/wyk/repos.json",
					foreign, expected+"-"),
			})
		}
		all = append(all, clean...)
	}

	if len(all) == 0 && firstErr != nil {
		return nil, fetchErrs, firstErr
	}
	return all, fetchErrs, nil
}

// repoForIssue returns the sub whose name matches issue.Repo.
// Routing strictly on Issue.Repo (populated by Fetch) guarantees
// writes can never mis-route via ID collisions across workspaces.
// An empty Repo is a programmer error: every in-tree caller obtains
// the Issue from a Source.Fetch which populates Repo. The explicit
// error is louder than a silent fallback would be.
func (m *MultiBDSource) repoForIssue(i beads.Issue) (fullSource, error) {
	if i.Repo == "" {
		return nil, fmt.Errorf("issue %q has no Repo set (multi-repo Mutator requires it; did you obtain the Issue from Fetch?)", i.ID)
	}
	for _, sub := range m.subs {
		if sub.name == i.Repo {
			return sub.src, nil
		}
	}
	return nil, fmt.Errorf("issue %q claims repo %q which is not in the registry", i.ID, i.Repo)
}

func (m *MultiBDSource) Close(ctx context.Context, i beads.Issue) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.Close(ctx, i)
}

// CloseMany groups the issues by workspace and closes each group in
// one call when the sub supports it (BDSource does), falling back to
// per-issue Close otherwise. Groups run sequentially — a triage
// selection rarely spans more than a couple of repos, and keeping the
// subprocess count flat matches the single-close path.
func (m *MultiBDSource) CloseMany(ctx context.Context, issues []beads.Issue) []BulkFailure {
	var order []string
	groups := map[string][]beads.Issue{}
	for _, i := range issues {
		if _, seen := groups[i.Repo]; !seen {
			order = append(order, i.Repo)
		}
		groups[i.Repo] = append(groups[i.Repo], i)
	}
	var failed []BulkFailure
	for _, repo := range order {
		group := groups[repo]
		sub, err := m.repoForIssue(group[0])
		if err != nil {
			for _, i := range group {
				failed = append(failed, BulkFailure{Issue: i, Err: err})
			}
			continue
		}
		if bc, ok := sub.(BulkCloser); ok {
			failed = append(failed, bc.CloseMany(ctx, group)...)
			continue
		}
		for _, i := range group {
			if err := sub.Close(ctx, i); err != nil {
				failed = append(failed, BulkFailure{Issue: i, Err: err})
			}
		}
	}
	return failed
}

func (m *MultiBDSource) Reopen(ctx context.Context, i beads.Issue) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.Reopen(ctx, i)
}

func (m *MultiBDSource) SetDefer(ctx context.Context, i beads.Issue, when string) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.SetDefer(ctx, i, when)
}

func (m *MultiBDSource) SetPriority(ctx context.Context, i beads.Issue, p int) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.SetPriority(ctx, i, p)
}

func (m *MultiBDSource) SetIssueType(ctx context.Context, i beads.Issue, issueType string) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.SetIssueType(ctx, i, issueType)
}

func (m *MultiBDSource) SetAssignee(ctx context.Context, i beads.Issue, assignee string) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.SetAssignee(ctx, i, assignee)
}

func (m *MultiBDSource) SetDescription(ctx context.Context, i beads.Issue, body string) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.SetDescription(ctx, i, body)
}

// RawBD routes a raw bd invocation to the named workspace. Empty
// repo falls back to the first sub — matches Create's behaviour
// for "I'm not on any row, just run it somewhere". Returns the
// stdout bytes; bd's stderr is folded into the error.
func (m *MultiBDSource) RawBD(ctx context.Context, repo string, args []string) ([]byte, error) {
	if repo == "" {
		if len(m.subs) == 0 {
			return nil, fmt.Errorf("no registered workspaces to run bd in")
		}
		if raw, ok := m.subs[0].src.(interface {
			RawBD(context.Context, string, []string) ([]byte, error)
		}); ok {
			return raw.RawBD(ctx, "", args)
		}
		return nil, fmt.Errorf("sub %q does not support raw bd invocation", m.subs[0].name)
	}
	for _, sub := range m.subs {
		if sub.name == repo {
			if raw, ok := sub.src.(interface {
				RawBD(context.Context, string, []string) ([]byte, error)
			}); ok {
				return raw.RawBD(ctx, "", args)
			}
			return nil, fmt.Errorf("sub %q does not support raw bd invocation", repo)
		}
	}
	return nil, fmt.Errorf("repo %q not in subs", repo)
}

func (m *MultiBDSource) AddLabel(ctx context.Context, i beads.Issue, label string) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.AddLabel(ctx, i, label)
}

func (m *MultiBDSource) RemoveLabel(ctx context.Context, i beads.Issue, label string) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.RemoveLabel(ctx, i, label)
}

func (m *MultiBDSource) Note(ctx context.Context, i beads.Issue, text string) error {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return err
	}
	return sub.Note(ctx, i, text)
}

// Detail routes the show request to the issue's repo. Same routing
// guarantees as the write methods — issue.Repo must be set.
func (m *MultiBDSource) Detail(ctx context.Context, i beads.Issue) (beads.Issue, error) {
	sub, err := m.repoForIssue(i)
	if err != nil {
		return beads.Issue{}, err
	}
	return sub.Detail(ctx, i)
}

// ListDeps routes a `bd dep list` to the workspace that owns id,
// resolved by longest-prefix match on the registered sub names
// (the same rule FetchWithSubErrors uses to guard against foreign
// rows). Satisfies DepLister so the TUI's topological deps-sort can
// resolve edges across the union. ListDeps takes a bare ID; a caller
// that knows the row's workspace uses ListDepsIn. An ID that no
// registered sub claims, or that two claim equally, returns an error
// so a caller can degrade rather than silently mis-route. Returned
// rows get Repo stamped so the detail
// view can drill into them (Detail/Mutator route on Repo).
func (m *MultiBDSource) ListDeps(ctx context.Context, id string) ([]beads.Issue, error) {
	return m.ListDepsIn(ctx, "", id)
}

// ListDepsIn is ListDeps for a row whose workspace is known: it asks
// the sub named repo, which is the only way to reach the right bd when
// two registered checkouts share a prefix. An empty repo routes by ID;
// a repo that is not registered is an error, never a guess.
func (m *MultiBDSource) ListDepsIn(ctx context.Context, repo, id string) ([]beads.Issue, error) {
	sub, err := m.subForRow(ctx, repo, id)
	if err != nil {
		return nil, err
	}
	deps, err := sub.src.ListDeps(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.stampRepos(ctx, deps, sub.name), nil
}

// ListDependents routes a `bd dep list --direction=up` to the
// workspace that owns id, returning the issues it blocks. Mirrors
// ListDeps's longest-prefix-ID routing and Repo stamping exactly —
// an ID no registered sub claims returns an error rather than
// silently mis-routing, so a caller can degrade.
func (m *MultiBDSource) ListDependents(ctx context.Context, id string) ([]beads.Issue, error) {
	return m.ListDependentsIn(ctx, "", id)
}

// ListDependentsIn is ListDependents for a row whose workspace is
// known; see ListDepsIn.
func (m *MultiBDSource) ListDependentsIn(ctx context.Context, repo, id string) ([]beads.Issue, error) {
	sub, err := m.subForRow(ctx, repo, id)
	if err != nil {
		return nil, err
	}
	dependents, err := sub.src.ListDependents(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.stampRepos(ctx, dependents, sub.name), nil
}

// subForRow picks the sub for a dependency lookup: the one named repo
// when the row carries one, else the one subForID picks from the ID.
func (m *MultiBDSource) subForRow(ctx context.Context, repo, id string) (subRepo, error) {
	if repo == "" {
		sub, ok := m.subForID(ctx, id)
		if !ok {
			return subRepo{}, fmt.Errorf("no registered workspace claims issue %q", id)
		}
		return sub, nil
	}
	for _, s := range m.subs {
		if s.name == repo {
			return s, nil
		}
	}
	return subRepo{}, fmt.Errorf("issue %q claims repo %q which is not in the registry", id, repo)
}

// subForID returns the sub whose name is the longest registered
// prefix of id (matching N such that id begins with N+"-"). ok ==
// false means no registered sub claims the ID. Mirrors the longest-
// prefix-match rule in FetchWithSubErrors so a nested-prefix
// registry (foo and foo-bar) routes to the more specific repo.
//
// A sub's token is its bd-reported issue prefix when that is known (the
// memoised probe the fetch path already ran), else its registry name. A
// workspace's prefix is often not its directory name, and matching on
// the name alone left every issue there with no dependency sections.
//
// Two subs claiming the id at the same length (two checkouts of one
// project, registered twice, share a prefix) is ambiguous and reports
// ok == false: guessing could show one workspace's dependencies under
// the other and send a later write on such a row to the wrong bd.
func (m *MultiBDSource) subForID(ctx context.Context, id string) (sub subRepo, ok bool) {
	var best subRepo
	var bestLen = -1
	tied := false
	for _, s := range m.subs {
		token := s.name
		if s.prefixFn != nil {
			if p := s.prefixFn(ctx); p != "" {
				token = p
			}
		}
		if !strings.HasPrefix(id, token+"-") {
			continue
		}
		switch {
		case len(token) > bestLen:
			best, bestLen, tied = s, len(token), false
		case len(token) == bestLen:
			tied = true
		}
	}
	if bestLen < 0 || tied {
		return subRepo{}, false
	}
	return best, true
}

// stampRepos returns a copy of the dep-list rows with Issue.Repo
// filled in so they can be drilled into: Detail and every Mutator
// method route on Repo via repoForIssue, and a blank Repo surfaces
// as a programmer error. Each row routes by its own ID prefix (a dep
// edge can cross repos); a row no sub claims falls back to the
// workspace the listing came from, which is where bd resolved it.
// Stamping a COPY keeps the sub-source's returned slice untouched —
// mutating in place would silently impose a caller-owns-the-slice
// contract on DepLister implementations, corrupting any future
// cached implementation's rows across queries.
func (m *MultiBDSource) stampRepos(ctx context.Context, issues []beads.Issue, fallback string) []beads.Issue {
	out := append([]beads.Issue(nil), issues...)
	for i := range out {
		if out[i].Repo != "" {
			continue
		}
		if sub, ok := m.subForID(ctx, out[i].ID); ok {
			out[i].Repo = sub.name
		} else {
			out[i].Repo = fallback
		}
	}
	return out
}

// Create routes the new issue to a specific sub by name. If repo is
// empty, falls back to the first sub — the registry's first repo.
// Empty repo is the multi-repo equivalent of "I'm not on any row
// right now, just file it somewhere".
func (m *MultiBDSource) Create(ctx context.Context, repo, title, assignee string) (string, error) {
	if repo == "" {
		if len(m.subs) == 0 {
			return "", fmt.Errorf("no registered workspaces to create in")
		}
		return m.subs[0].src.Create(ctx, "", title, assignee)
	}
	for _, sub := range m.subs {
		if sub.name == repo {
			return sub.src.Create(ctx, "", title, assignee)
		}
	}
	return "", fmt.Errorf("repo %q not in subs", repo)
}

// gitBranch returns the current branch name of the repo at dir, or
// the empty string if the lookup fails. A detached HEAD comes back
// as "HEAD"; we leave that as-is so the TUI shows the truth rather
// than masking the state. exec.CommandContext respects ctx, so a
// canceled fetch (TUI quit) doesn't leave a stranded git process.
func gitBranch(ctx context.Context, dir string) string {
	args := []string{"rev-parse", "--abbrev-ref", "HEAD"}
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}
