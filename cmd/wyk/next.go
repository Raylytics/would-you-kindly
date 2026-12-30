package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
	"github.com/raylytics/would-you-kindly/internal/lease"
	"github.com/raylytics/would-you-kindly/internal/registry"
	"github.com/raylytics/would-you-kindly/internal/sanitize"
)

// Exit code for `wyk next -claim` when the ranked list is empty: nothing
// to claim is a normal, branchable outcome for an agent loop, distinct
// from a failure (1) and from a contended claim (3).
const exitNothingToClaim = 4

// nextSource says which pool a row came from; it is the primary sort key.
type nextSource string

const (
	// sourceMine: I already hold a live lease on it — resume before
	// starting anything new.
	sourceMine nextSource = "mine"
	// sourceInbox: a human bounced it back (the `wyk inbox` set).
	sourceInbox nextSource = "inbox"
	// sourceReady: `bd ready` — open, unblocked, unclaimed.
	sourceReady nextSource = "ready"
	// sourceExpired: in_progress under someone else's LAPSED lease — work
	// an abandoned session left behind, claimable by takeover. Ranked in
	// the same band as ready so an abandoned P0 still beats a fresh P3.
	sourceExpired nextSource = "expired"
)

// sourceRank orders the pools: resume mine, then the human's bounce-backs
// (the round-trip the contract exists for), then fresh ready work and
// lapsed claims together.
func sourceRank(s nextSource) int {
	switch s {
	case sourceMine:
		return 0
	case sourceInbox:
		return 1
	default:
		return 2
	}
}

// nextRow is one ranked candidate: the issue plus what `wyk next`
// concluded about it. The lease is included so a JSON consumer sees
// why a row is "mine" without recomputing the expiry rules.
type nextRow struct {
	beads.Issue
	Source nextSource   `json:"source"`
	Lease  *lease.Lease `json:"lease,omitempty"`
}

// nextResult is the -json envelope.
type nextResult struct {
	Issues   []nextRow `json:"issues"`
	Identity string    `json:"identity"`
	// Claimed is set with -claim: the outcome of claiming the top row.
	Claimed *claimOutcome `json:"claimed,omitempty"`
	// Refused is set with -claim when the top row turned out to be someone
	// else's (exit 3): the same document `wyk claim -json` writes.
	Refused *claimRefusal `json:"refused,omitempty"`
	// ClaimError is set with -claim when the claim failed for any other
	// reason (exit 1). Claimed may be set alongside it: a takeover that
	// landed but whose trail note did not.
	ClaimError string `json:"claim_error,omitempty"`
	// Degraded / Errors mirror the inbox envelope: an empty list with
	// degraded=true must not be read as "nothing to do".
	Degraded bool        `json:"degraded"`
	Errors   []repoError `json:"errors,omitempty"`
}

// nextSub is one workspace's three fetches, kept together so the ranking
// can dedupe within a repo and -claim can find the right client.
type nextFetch struct {
	sub   inboxSub
	inbox []beads.Issue
	ready []beads.Issue
	// inProgress is every claimed issue in the workspace: mine to resume,
	// others' to skip while live and offer for takeover once lapsed.
	inProgress []beads.Issue
	// busyEpics holds the epics that still have an open child. They are
	// not offered: the work is in the children, and a lease on the
	// container starts nothing (would-you-kindly-a6xp).
	busyEpics map[string]bool
	err       error
}

// fetchNext pulls the inbox, ready, and in-progress sets from every
// sub in parallel. A sub whose inbox query fails is reported as a
// sub-error (its ready/mine sets are dropped too, so a repo is either
// fully in or honestly out); a failed ready or mine fetch alone is
// folded into the same error since the ranking would be misleading
// without it.
func fetchNext(ctx context.Context, subs []inboxSub) []nextFetch {
	out := make([]nextFetch, len(subs))
	boundedEach(len(subs), func(i int) {
		s := subs[i]
		f := nextFetch{sub: s}
		var errs []error
		var err error
		if f.inbox, err = retryRead(ctx, func(ctx context.Context) ([]beads.Issue, error) {
			return s.client.Query(ctx, inboxQuery)
		}); err != nil {
			errs = append(errs, fmt.Errorf("inbox: %w", err))
		} else {
			f.inbox = dropBlocked(ctx, s.client, f.inbox)
		}
		if f.ready, err = retryRead(ctx, s.client.Ready); err != nil {
			errs = append(errs, fmt.Errorf("ready: %w", err))
		}
		if f.inProgress, err = retryRead(ctx, s.client.ListInProgress); err != nil {
			errs = append(errs, fmt.Errorf("in-progress: %w", err))
		}
		// Only asked when an epic is a candidate, and best-effort: if bd
		// cannot say, the epic is offered as before rather than the whole
		// repo dropped from the ranking.
		if hasEpic(f.inbox) || hasEpic(f.ready) || hasEpic(f.inProgress) {
			f.busyEpics, _ = s.client.EpicsWithOpenChildren(ctx)
		}
		f.err = errors.Join(errs...)
		out[i] = f
	})
	return out
}

// hasEpic reports whether any issue in pool is an epic.
func hasEpic(pool []beads.Issue) bool {
	for _, i := range pool {
		if i.IssueType == "epic" {
			return true
		}
	}
	return false
}

// rankNext is the pure core: merge the pools into one deduped, ranked
// list, dropping rows that are not this identity's to work —
//
//   - `human`-labelled (a human's move),
//   - `agent-handoff` (fenced for another agent, human-orchestrated),
//   - held by another identity's LIVE lease (the whole point),
//   - an epic that still has an open child (the work is in the children;
//     one I already hold is kept, so I can see it and release it),
//   - closed (defensive: the pools shouldn't contain them).
//
// Order: mine → inbox → ready+expired, then priority (P0 first), then
// repo, id. Rows still assigned to me — live or lapsed — are reported as
// mine (resume); other identities' lapsed claims as expired (takeover).
func rankNext(fetches []nextFetch, me string, now time.Time, ttl time.Duration) (rows []nextRow, subErrs []subError) {
	type key struct{ repo, id string }
	seen := map[key]bool{}
	for _, f := range fetches {
		if f.err != nil {
			subErrs = append(subErrs, subError{repo: f.sub.name, err: f.err})
			continue
		}
		add := func(pool []beads.Issue, src nextSource) {
			for _, i := range pool {
				k := key{f.sub.name, i.ID}
				if seen[k] {
					continue
				}
				if i.Status == "closed" || i.IsHuman() || i.IsAgentHandoff() {
					continue
				}
				// An inbox row whose defer date is still ahead is not due
				// yet (bd ready's rule; the ready pool already obeys it).
				if src == sourceInbox && i.NotYetDue(now) {
					continue
				}
				l := lease.Of(i, now, ttl)
				if l.State == lease.Live && (me == "" || l.Owner != me) {
					continue
				}
				if src != sourceMine && i.IssueType == "epic" && f.busyEpics[i.ID] {
					continue
				}
				seen[k] = true
				i.Repo = f.sub.name
				row := nextRow{Issue: i, Source: src}
				if l.State != lease.None {
					ll := l
					row.Lease = &ll
					// Still assigned to me, live or lapsed: resume it. Anyone
					// else's lapsed claim keeps the pool it arrived through;
					// its lease tells the reader it's a takeover.
					if me != "" && l.Owner == me {
						row.Source = sourceMine
					}
				}
				rows = append(rows, row)
			}
		}
		// Mine first so a bounced-back row I hold dedupes as mine.
		var mine, lapsed []beads.Issue
		for _, i := range f.inProgress {
			l := lease.Of(i, now, ttl)
			switch {
			case me != "" && l.Owner == me:
				mine = append(mine, i)
			case l.State == lease.Expired:
				lapsed = append(lapsed, i)
			}
		}
		add(mine, sourceMine)
		add(f.inbox, sourceInbox)
		add(f.ready, sourceReady)
		add(lapsed, sourceExpired)
	}
	sort.SliceStable(rows, func(a, b int) bool {
		ra, rb := sourceRank(rows[a].Source), sourceRank(rows[b].Source)
		if ra != rb {
			return ra < rb
		}
		if rows[a].Priority != rows[b].Priority {
			return rows[a].Priority < rows[b].Priority
		}
		if rows[a].Repo != rows[b].Repo {
			return rows[a].Repo < rows[b].Repo
		}
		return rows[a].ID < rows[b].ID
	})
	return rows, subErrs
}

// runNext implements `wyk next`: the one command an agent runs to learn
// what to work on in a shared workspace (wyk-contract/v4).
//
// Exit codes: 0 list emitted (possibly empty or partial); 1 total fetch
// failure, or (-claim) the claim failed; 2 bd missing / no workspace;
// 3 (-claim) the top pick was taken by someone else between the read
// and the claim; 4 (-claim) nothing to claim; 64 usage. With -json the
// envelope is written on every one of these but 2 and 64.
func runNext(args []string) int {
	fs := flag.NewFlagSet("next", flag.ContinueOnError)
	fs.Usage = subcommandUsage(fs, "next")
	cfg := loadConfigBestEffort()
	dir := fs.String("C", "", "scope to a single workspace; default is the configured scope (every registered repo unless default_scope=cwd — see 'wyk config')")
	allFlag := fs.Bool("all", false, "query every registered repo, ignoring the configured default scope")
	repoName := fs.String("repo", "", "restrict to the registered repo with this name (mutually exclusive with -C/-all)")
	identity := fs.String("identity", "", "the agent asking, as identity `name`; falls back to $WYK_AGENT_IDENTITY, then the Claude session (claude-<id>), then bd's actor ($BEADS_ACTOR / git user.name / $USER). Leases held by this identity count as mine")
	limit := fs.Int("limit", -1, "cap the list at N rows (-1 disables)")
	claim := fs.Bool("claim", false, "atomically claim the top pick (the same lease wyk claim writes); from inside a registered workspace it lists and claims in that workspace only, unless -C, -repo or -all says otherwise; exit 4 when there is nothing to claim, exit 3 when the top pick was taken first (run it again)")
	asJSON := fs.Bool("json", false, "emit a JSON {issues, degraded, errors, identity, claimed} envelope on every exit; each issue carries its lease {owner, until, state}; a refused -claim adds refused, a failed one claim_error")
	compact := fs.Bool("compact", cfg.CompactJSON, "with -json, emit non-indented JSON")
	slim := fs.Bool("slim", cfg.SlimJSON, "with -json, drop the heavy description/notes bodies")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: "+usageLine("next"))
		return 64
	}
	me, _, err := resolveClaimIdentity(*identity)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wyk next:", err)
		return 64
	}
	ttl, err := resolveClaimTTL(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wyk next:", err)
		return 64
	}
	subs, code := inboxSubs(*dir, *repoName, *allFlag)
	if code != 0 {
		return code
	}
	if *claim && *dir == "" && *repoName == "" && !*allFlag {
		cwd, _ := os.Getwd()
		if narrowed, ok := claimScope(subs, cwd); ok {
			subs = narrowed
			fmt.Fprintf(os.Stderr, "wyk next: -claim is scoped to %s, the workspace you are in; pass -all to claim across every registered repo\n", narrowed[0].name)
		}
	}

	ctx := context.Background()
	now := time.Now()
	fetches := fetchNext(ctx, subs)
	rows, subErrs := rankNext(fetches, me, now, ttl)
	if code, msg, total := classifyTotalFetchFailure(len(subs), subErrs); total {
		if msg != "" {
			fmt.Fprintln(os.Stderr, msg)
		}
		if code == 1 {
			if *asJSON {
				emitNextJSON(nextResult{Identity: me, Degraded: true, Errors: subErrorsToRepoErrors(subErrs)}, *compact)
			} else {
				fmt.Fprintln(os.Stderr, "wyk next:", joinRepoErrors(subErrorsToRepoErrors(subErrs)))
			}
		}
		return code
	}
	// Per-identity routing (wyk-contract/v3) keys off the EXPLICIT identity
	// only (flag / $WYK_AGENT_IDENTITY), exactly like `wyk inbox`. The
	// session / actor fallback in `me` is for lease ownership: routing by
	// it would hide every routed bounce-back from an agent that never
	// named itself, while `wyk inbox` shows them (would-you-kindly-ahnz
	// review). Unset → the collective view, no filtering.
	route, _ := resolveIdentity(*identity)
	rows = filterRowsToIdentity(rows, route)

	res := nextResult{Identity: me, Degraded: len(subErrs) > 0, Errors: subErrorsToRepoErrors(subErrs)}
	exit := 0
	if *claim {
		// The pick is made from the full ranking: -limit caps what is
		// listed, and `-limit 0 -claim` must still claim.
		if len(rows) == 0 {
			if *asJSON {
				emitNextJSON(res, *compact)
			} else {
				fmt.Println("nothing to claim.")
			}
			return exitNothingToClaim
		}
		top := rows[0]
		sub := subByName(subs, top.Repo)
		cwd, _ := os.Getwd()
		opts := claimOpts{me: me, ttl: ttl, branch: currentBranch(leaseBranchDir(sub.client.Dir, cwd)), now: now}
		out, cerr := claimIssue(ctx, sub.client, top.ID, opts)
		out.Repo = top.Repo
		exit = recordNextClaim(&res, out, cerr, os.Stderr)
		if res.Claimed != nil && !*asJSON {
			printClaimOutcome(out, false, false)
		}
		if res.Claimed != nil && (out.Action == actionClaimed || out.Action == actionTookOver) {
			if note := renewalCaveat(me, os.Getenv(sessionEnvVar)); note != "" {
				fmt.Fprintln(os.Stderr, "wyk next: note:", note)
			}
		}
	}
	if *limit >= 0 && *limit < len(rows) {
		rows = rows[:*limit]
	}
	res.Issues = rows

	if *asJSON {
		if *slim {
			for i := range res.Issues {
				res.Issues[i].Issue = slimIssue(res.Issues[i].Issue)
			}
		}
		// The envelope is written on every exit, so a caller parsing
		// stdout never gets empty input for a refused or failed claim.
		emitNextJSON(res, *compact)
		return exit
	}
	if exit != 0 {
		return exit
	}
	renderNextAfterClaim(res, now)
	return 0
}

// renderNextAfterClaim prints the text list under the claim line (or on
// its own, without -claim). After a claim, an empty list is only empty
// because -limit cut it (the claimed row was in it), so the "nothing to
// work on" sentence would contradict the line above: only the
// repo-failure notice is printed, since it is the one sign the ranking
// was partial.
func renderNextAfterClaim(res nextResult, now time.Time) {
	if res.Claimed != nil && len(res.Issues) == 0 {
		printNextFailures(res)
		return
	}
	renderNextText(res, now)
}

// recordNextClaim files the result of claiming the top pick into the
// envelope, says what went wrong on w, and returns the exit code:
//
//   - claimed: Claimed, exit 0;
//   - someone else's by the time the claim was written (a live lease, or
//     a fence): Refused, exit 3. The message does not offer -force, which
//     `wyk next` does not have;
//   - a takeover that landed but whose note failed: Claimed and
//     ClaimError, exit 1, as `wyk claim` reports it;
//   - anything else: ClaimError, exit 1.
func recordNextClaim(res *nextResult, out claimOutcome, err error, w io.Writer) int {
	if err == nil {
		res.Claimed = &out
		if out.BDTimedOut {
			fmt.Fprintln(w, "wyk next: bd timed out on the claim, but a re-read shows it landed")
		}
		return 0
	}
	if doc := refusalJSON(out, err); doc != nil {
		res.Refused = doc
		why := "is fenced by the " + doc.FencedBy + " label"
		if doc.FencedBy == "" {
			why = "is held by " + orUnrecorded(doc.HeldBy)
		}
		fmt.Fprintf(w, "wyk next: the top pick %s %s, so it was not claimed; run `wyk next -claim` again for the next one\n", sanitize.Inline(out.ID), why)
		return exitHeldByOther
	}
	fmt.Fprintln(w, "wyk next:", err)
	res.ClaimError = err.Error()
	if out.Action == actionTookOver {
		res.Claimed = &out
	}
	return 1
}

// leaseBranchDir is the directory whose git branch a lease on an issue in
// the workspace at wsDir records. When cwd is in that workspace, cwd:
// from a linked worktree the agent's work is on the worktree's branch,
// not the main checkout's, and `wyk claim <id>` run there records the
// same (would-you-kindly-bh45). Otherwise the workspace itself.
func leaseBranchDir(wsDir, cwd string) string {
	if wsDir == "" || cwd == "" {
		return wsDir
	}
	root, ok := workspaceRoot(cwd)
	if !ok {
		return wsDir
	}
	a, errA := filepath.EvalSymlinks(root)
	b, errB := filepath.EvalSymlinks(wsDir)
	if errA == nil && errB == nil && a == b {
		return cwd
	}
	return wsDir
}

// claimScope narrows an implicitly scoped `wyk next -claim` to the
// workspace cwd is in. Listing across every registered repo is a fair
// default; claiming across them is not: an agent started in one repo's
// checkout is on that repo's branch with that repo's instructions, so a
// lease it takes on another repo's issue is one it cannot work and one
// that hides the issue from the agents that can (would-you-kindly-17cn:
// the skill's one-liner, run here, claimed an epic in cookbook-stack).
// ok=false leaves subs as they were: cwd unknown, cwd in none of them
// (the caller keeps the configured scope), or nothing to narrow. The
// most specific workspace wins for a nested one, as in RepoForDir.
func claimScope(subs []inboxSub, cwd string) ([]inboxSub, bool) {
	if cwd == "" || len(subs) < 2 {
		return subs, false
	}
	reg := registry.Registry{Repos: make([]registry.Repo, len(subs))}
	for i, s := range subs {
		reg.Repos[i] = registry.Repo{Name: s.name, Path: s.client.Dir}
	}
	repo, ok := reg.RepoForDir(cwd)
	if !ok {
		return subs, false
	}
	for _, s := range subs {
		if s.name == repo.Name && s.client.Dir == repo.Path {
			return []inboxSub{s}, true
		}
	}
	return subs, false
}

// filterRowsToIdentity applies the v3 routing rule to ranked rows: keep
// rows routed to me or un-routed; drop rows routed to someone else. An
// empty identity is the collective view and keeps everything.
func filterRowsToIdentity(rows []nextRow, me string) []nextRow {
	if me == "" {
		return rows
	}
	out := rows[:0]
	for _, r := range rows {
		if issueBelongsToIdentity(r.Issue, me) {
			out = append(out, r)
		}
	}
	return out
}

// subByName finds the sub a ranked row came from. Rows are stamped with
// the sub's name in rankNext; the single -C / cwd sub has an empty name,
// which matches the same way.
func subByName(subs []inboxSub, name string) inboxSub {
	for _, s := range subs {
		if s.name == name {
			return s
		}
	}
	return subs[0]
}

func emitNextJSON(res nextResult, compact bool) {
	if res.Issues == nil {
		res.Issues = []nextRow{}
	}
	if err := emitJSON(os.Stdout, res, compact); err != nil {
		fmt.Fprintln(os.Stderr, "wyk next: encode:", err)
	}
}

// renderNextText prints the ranked list, one row per line, with the
// pool it came from and (for rows I hold) the lease remaining.
func renderNextText(res nextResult, now time.Time) {
	if len(res.Issues) == 0 {
		if res.Degraded {
			fmt.Println("nothing to work on from the repos that responded — but some failed, so this may be INCOMPLETE.")
		} else {
			fmt.Println("nothing to work on: agent inbox empty and no ready, unclaimed issues.")
		}
	} else {
		multiRepo := false
		for _, r := range res.Issues {
			if r.Repo != "" {
				multiRepo = true
				break
			}
		}
		fmt.Printf("%d candidate(s) for %s, best first:\n", len(res.Issues), sanitize.Inline(res.Identity))
		for _, r := range res.Issues {
			tag := string(r.Source)
			if r.Lease != nil && r.Source == sourceMine {
				tag = "mine, " + lease.Remaining(*r.Lease, now)
			}
			if multiRepo {
				fmt.Printf("  [%s] %-22s P%d  %-18s %s\n", sanitize.Inline(r.Repo), sanitize.Inline(r.ID), r.Priority, tag, sanitize.Inline(r.Title))
			} else {
				fmt.Printf("  %-22s P%d  %-18s %s\n", sanitize.Inline(r.ID), r.Priority, tag, sanitize.Inline(r.Title))
			}
		}
	}
	printNextFailures(res)
}

// printNextFailures says which repos failed, when any did.
func printNextFailures(res nextResult) {
	if res.Degraded {
		fmt.Printf("\n%d repo(s) failed (list may be incomplete): %s\n", len(res.Errors), joinRepoErrors(res.Errors))
	}
}
