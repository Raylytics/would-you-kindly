package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
	"github.com/raylytics/would-you-kindly/internal/lease"
)

func leased(id, owner string, until time.Time, prio int) beads.Issue {
	return beads.Issue{ID: id, Status: "in_progress", Priority: prio, Assignee: owner, Labels: []string{"src:agent"},
		Metadata: beads.Metadata{lease.KeyOwner: owner, lease.KeyUntil: until.UTC().Format(time.RFC3339)}}
}

func TestRankNext_OrderAndExclusions(t *testing.T) {
	now := claimNow
	ttl := time.Hour
	sub := inboxSub{name: "r1"}
	f := nextFetch{sub: sub,
		inProgress: []beads.Issue{
			leased("r1-mine", "me", now.Add(time.Hour), 3),
			leased("r1-abandoned", "ghost", now.Add(-time.Hour), 0), // lapsed → takeover candidate
			leased("r1-busy", "them", now.Add(time.Hour), 0),        // live, theirs → hidden
		},
		inbox: []beads.Issue{
			{ID: "r1-inbox-p2", Status: "open", Priority: 2, Labels: []string{"src:agent"}},
			{ID: "r1-inbox-p0", Status: "open", Priority: 0, Labels: []string{"src:agent"}},
			leased("r1-inbox-theirs", "them", now.Add(time.Hour), 0),  // live, someone else's → dropped
			leased("r1-inbox-lapsed", "them", now.Add(-time.Hour), 1), // expired → back in the pool
			{ID: "r1-fenced", Status: "open", Priority: 0, Labels: []string{"src:agent", "agent-handoff"}},
		},
		ready: []beads.Issue{
			{ID: "r1-ready-p1", Status: "open", Priority: 1},
			{ID: "r1-ready-p0", Status: "open", Priority: 0},
			{ID: "r1-inbox-p2", Status: "open", Priority: 2, Labels: []string{"src:agent"}}, // dup of an inbox row
			{ID: "r1-human", Status: "open", Priority: 0, Labels: []string{"human"}},
			{ID: "r1-closed", Status: "closed", Priority: 0},
		},
	}
	rows, errs := rankNext([]nextFetch{f}, "me", now, ttl)
	if len(errs) != 0 {
		t.Fatalf("errs=%v", errs)
	}
	// The abandoned P0 shares the ready band, so it sorts with ready-p0 by
	// priority then id.
	want := []string{"r1-mine", "r1-inbox-p0", "r1-inbox-lapsed", "r1-inbox-p2", "r1-abandoned", "r1-ready-p0", "r1-ready-p1"}
	got := make([]string, len(rows))
	for i, r := range rows {
		got[i] = r.ID
	}
	if len(got) != len(want) {
		t.Fatalf("ids=%v\nwant %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids=%v\nwant %v", got, want)
		}
	}
	if rows[0].Source != sourceMine || rows[0].Lease == nil || rows[0].Lease.Owner != "me" {
		t.Fatalf("top row should be mine with its lease: %+v", rows[0])
	}
	if rows[2].Lease == nil || rows[2].Lease.State != lease.Expired || rows[2].Source != sourceInbox {
		t.Fatalf("lapsed row should carry its expired lease and stay an inbox row: %+v", rows[2])
	}
	if rows[4].Source != sourceExpired || rows[4].Lease.Owner != "ghost" {
		t.Fatalf("abandoned row should be an expired takeover naming ghost: %+v", rows[4])
	}
	if rows[0].Repo != "r1" {
		t.Fatal("rows must be stamped with their repo")
	}
}

func TestRankNext_InboxRowIHoldIsMine(t *testing.T) {
	// A bounced-back issue I already hold a live lease on resumes at the
	// top, not in the inbox band.
	f := nextFetch{sub: inboxSub{name: "r"}, inbox: []beads.Issue{leased("r-1", "me", claimNow.Add(time.Hour), 2)}}
	rows, _ := rankNext([]nextFetch{f}, "me", claimNow, time.Hour)
	if len(rows) != 1 || rows[0].Source != sourceMine {
		t.Fatalf("rows=%+v", rows)
	}
}

func TestRankNext_MyLapsedLeaseIsStillMine(t *testing.T) {
	// Nobody took it over, so it is still assigned to me: resume, don't
	// present it as someone else's abandoned work.
	f := nextFetch{sub: inboxSub{name: "r"}, inProgress: []beads.Issue{leased("r-1", "me", claimNow.Add(-time.Hour), 2)}}
	rows, _ := rankNext([]nextFetch{f}, "me", claimNow, time.Hour)
	if len(rows) != 1 || rows[0].Source != sourceMine {
		t.Fatalf("rows=%+v", rows)
	}
}

func TestRankNext_NoIdentityTreatsEveryLiveLeaseAsOthers(t *testing.T) {
	f := nextFetch{sub: inboxSub{name: "r"}, ready: []beads.Issue{
		{ID: "r-open", Status: "open"},
	}, inbox: []beads.Issue{leased("r-held", "someone", claimNow.Add(time.Hour), 0)}}
	rows, _ := rankNext([]nextFetch{f}, "", claimNow, time.Hour)
	if len(rows) != 1 || rows[0].ID != "r-open" {
		t.Fatalf("rows=%+v, want only the open row", rows)
	}
}

func TestRankNext_FailedSubIsReportedNotSilentlyEmpty(t *testing.T) {
	ok := nextFetch{sub: inboxSub{name: "good"}, ready: []beads.Issue{{ID: "good-1", Status: "open"}}}
	bad := nextFetch{sub: inboxSub{name: "bad"}, err: errors.New("boom"), ready: []beads.Issue{{ID: "bad-1", Status: "open"}}}
	rows, errs := rankNext([]nextFetch{ok, bad}, "me", claimNow, time.Hour)
	if len(rows) != 1 || rows[0].ID != "good-1" {
		t.Fatalf("rows=%+v", rows)
	}
	if len(errs) != 1 || errs[0].repo != "bad" {
		t.Fatalf("errs=%v", errs)
	}
}

func TestRankNext_CrossRepoTieBreak(t *testing.T) {
	a := nextFetch{sub: inboxSub{name: "b-repo"}, ready: []beads.Issue{{ID: "b-repo-1", Status: "open", Priority: 1}}}
	b := nextFetch{sub: inboxSub{name: "a-repo"}, ready: []beads.Issue{{ID: "a-repo-1", Status: "open", Priority: 1}}}
	rows, _ := rankNext([]nextFetch{a, b}, "me", claimNow, time.Hour)
	if rows[0].Repo != "a-repo" {
		t.Fatalf("same priority should order by repo name: %+v", rows)
	}
}

func TestFilterRowsToIdentity(t *testing.T) {
	rows := []nextRow{
		{Issue: beads.Issue{ID: "mine", Labels: []string{"src:agent", "src:agent:me"}}},
		{Issue: beads.Issue{ID: "theirs", Labels: []string{"src:agent", "src:agent:them"}}},
		{Issue: beads.Issue{ID: "unrouted", Labels: []string{"src:agent"}}},
		{Issue: beads.Issue{ID: "ready-plain"}},
	}
	got := filterRowsToIdentity(rows, "me")
	if len(got) != 3 || got[0].ID != "mine" || got[1].ID != "unrouted" || got[2].ID != "ready-plain" {
		t.Fatalf("got=%+v", got)
	}
}

func TestFilterRowsToIdentity_EmptyIsCollective(t *testing.T) {
	// With no explicit identity, wyk next shows routed bounce-backs just as
	// wyk inbox does; the session / actor fallback never routes.
	rows := []nextRow{{Issue: beads.Issue{ID: "routed", Labels: []string{"src:agent", "src:agent:reviewer"}}}}
	if got := filterRowsToIdentity(rows, ""); len(got) != 1 {
		t.Fatalf("got=%+v, want the routed row kept", got)
	}
}

// An inbox row whose defer date is still ahead is not offered: bd ready's
// rule, which the ready pool already follows (would-you-kindly-wea1).
func TestRankNext_InboxRowDeferredToLaterIsNotOffered(t *testing.T) {
	f := nextFetch{sub: inboxSub{name: "r1"}, inbox: []beads.Issue{
		{ID: "r1-later", Status: "open", Labels: []string{"src:agent"}, DeferUntil: claimNow.Add(48 * time.Hour)},
		{ID: "r1-due", Status: "open", Labels: []string{"src:agent"}, DeferUntil: claimNow.Add(-time.Hour)},
	}}
	rows, _ := rankNext([]nextFetch{f}, "me", claimNow, time.Hour)
	if len(rows) != 1 || rows[0].ID != "r1-due" {
		t.Fatalf("rows=%+v, want only the issue whose defer date has passed", rows)
	}
}

func TestClaimScope(t *testing.T) {
	root := t.TempDir()
	mk := func(name string) inboxSub {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o755); err != nil {
			t.Fatal(err)
		}
		c := beads.NewClient()
		c.Dir = dir
		return inboxSub{client: c, name: filepath.Base(name)}
	}
	a, b := mk("a"), mk("b")
	nested := mk(filepath.Join("a", "sub"))
	subs := []inboxSub{a, b, nested}

	// Inside one workspace: only that workspace.
	got, ok := claimScope(subs, filepath.Join(root, "b"))
	if !ok || len(got) != 1 || got[0].client.Dir != b.client.Dir {
		t.Errorf("cwd in b: got ok=%v %d subs", ok, len(got))
	}
	// Inside a nested workspace: the most specific one, not its parent.
	got, ok = claimScope(subs, filepath.Join(root, "a", "sub", "deep"))
	if !ok || len(got) != 1 || got[0].client.Dir != nested.client.Dir {
		t.Errorf("cwd in nested workspace should pick it; got ok=%v %+v", ok, got)
	}
	// Outside every workspace, or cwd unknown: the configured scope stands.
	for _, cwd := range []string{root, ""} {
		if got, ok := claimScope(subs, cwd); ok || len(got) != len(subs) {
			t.Errorf("cwd %q is in no workspace: got ok=%v %d subs", cwd, ok, len(got))
		}
	}
	// A single source (-C, -repo, cwd scope) has nothing to narrow.
	if _, ok := claimScope([]inboxSub{a}, a.client.Dir); ok {
		t.Error("one sub: nothing to narrow")
	}
}

// recordNextClaim decides the envelope and the exit code for every way
// claiming the top pick can end, so `wyk next -claim -json` always has a
// document on stdout (would-you-kindly-bh45).
func TestRecordNextClaim(t *testing.T) {
	out := claimOutcome{ID: "x-1", Owner: "claude-a"}
	held := &errHeldByOther{id: "x-1", l: lease.Lease{Owner: "codex-1", State: lease.Live, Until: claimNow.Add(time.Hour)}, now: claimNow}

	var res nextResult
	var w bytes.Buffer
	if code := recordNextClaim(&res, out, nil, &w); code != 0 || res.Claimed == nil || res.Refused != nil || res.ClaimError != "" {
		t.Errorf("claimed: code=%d res=%+v", code, res)
	}

	res, w = nextResult{}, bytes.Buffer{}
	if code := recordNextClaim(&res, out, held, &w); code != exitHeldByOther || res.Claimed != nil || res.Refused == nil || res.Refused.HeldBy != "codex-1" {
		t.Errorf("held by another: code=%d res=%+v", code, res)
	}
	if msg := w.String(); strings.Contains(msg, "-force") || !strings.Contains(msg, "codex-1") || !strings.Contains(msg, "wyk next -claim") {
		t.Errorf("refusal message %q: want the holder and the retry, and no -force (wyk next has none)", msg)
	}

	res, w = nextResult{}, bytes.Buffer{}
	if code := recordNextClaim(&res, out, &errFenced{id: "x-1", label: "human"}, &w); code != exitHeldByOther || res.Refused == nil || res.Refused.FencedBy != "human" {
		t.Errorf("fenced: code=%d res=%+v", code, res)
	}

	// The takeover landed and only its note failed: the outcome is real,
	// so it is reported next to the error.
	res, w = nextResult{}, bytes.Buffer{}
	took := out
	took.Action = actionTookOver
	if code := recordNextClaim(&res, took, errors.New("took over x-1 but could not record the note: boom"), &w); code != 1 || res.Claimed == nil || res.ClaimError == "" {
		t.Errorf("takeover with a failed note: code=%d res=%+v", code, res)
	}

	res, w = nextResult{}, bytes.Buffer{}
	if code := recordNextClaim(&res, out, errors.New("bd exploded"), &w); code != 1 || res.Claimed != nil || res.ClaimError != "bd exploded" {
		t.Errorf("plain failure: code=%d res=%+v", code, res)
	}
}

// A lease taken from a linked worktree records the worktree's branch, as
// `wyk claim <id>` run there does; from anywhere else it records the
// workspace's own (would-you-kindly-bh45).
func TestLeaseBranchDir(t *testing.T) {
	main, wt := mkRepoWithWorktree(t, false)
	if got := leaseBranchDir(main, wt); got != wt {
		t.Errorf("cwd in a worktree of the workspace: got %q, want the worktree %q", got, wt)
	}
	if got := leaseBranchDir(main, main); got != main {
		t.Errorf("cwd is the workspace: got %q", got)
	}
	other := t.TempDir()
	if got := leaseBranchDir(main, other); got != main {
		t.Errorf("cwd outside the workspace: got %q, want the workspace %q", got, main)
	}
	if got := leaseBranchDir("", wt); got != "" {
		t.Errorf("no workspace dir (the cwd workspace): got %q, want it left empty", got)
	}
}

// An epic with an open child is a container, not work: it is not offered,
// its children are. One with no open child is offered (someone has to
// plan or close it), and one I already hold stays visible so I can
// release it (would-you-kindly-a6xp).
func TestRankNext_EpicWithOpenChildrenIsNotOffered(t *testing.T) {
	now := claimNow
	epic := func(id string) beads.Issue {
		return beads.Issue{ID: id, Status: "open", Priority: 0, IssueType: "epic"}
	}
	held := leased("r1-held-epic", "me", now.Add(time.Hour), 0)
	held.IssueType = "epic"
	f := nextFetch{sub: inboxSub{name: "r1"},
		inProgress: []beads.Issue{held},
		ready: []beads.Issue{
			epic("r1-busy-epic"),
			epic("r1-empty-epic"),
			{ID: "r1-busy-epic.1", Status: "open", Priority: 2, IssueType: "task", Parent: "r1-busy-epic"},
		},
		busyEpics: map[string]bool{"r1-busy-epic": true, "r1-held-epic": true},
	}
	rows, _ := rankNext([]nextFetch{f}, "me", now, time.Hour)
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	if got, want := strings.Join(ids, " "), "r1-held-epic r1-empty-epic r1-busy-epic.1"; got != want {
		t.Errorf("ranked %q, want %q", got, want)
	}
}

// After a claim, a list that -limit cut to nothing prints no "nothing to
// work on" sentence under the claim line, with or without a failed repo;
// the repo-failure notice is still printed. Without a claim, and with
// rows left, the output is as before.
func TestRenderNextAfterClaim(t *testing.T) {
	claimed := &claimOutcome{ID: "x-1"}
	row := []nextRow{{Issue: beads.Issue{ID: "x-1", Title: "probe"}}}
	failed := []repoError{{Repo: "r2", Error: "boom"}}
	cases := []struct {
		name     string
		res      nextResult
		wantNone bool // no "nothing to work on" sentence
		want     string
	}{
		{"claimed, list cut to nothing", nextResult{Claimed: claimed}, true, ""},
		{"claimed, cut to nothing, a repo failed", nextResult{Claimed: claimed, Degraded: true, Errors: failed}, true, "1 repo(s) failed"},
		{"claimed, rows left", nextResult{Claimed: claimed, Issues: row}, true, "1 candidate(s)"},
		{"no claim, empty list", nextResult{}, false, "nothing to work on"},
		{"no claim, empty, a repo failed", nextResult{Degraded: true, Errors: failed}, false, "1 repo(s) failed"},
	}
	for _, tc := range cases {
		out, _ := captureOutErr(t, func() { renderNextAfterClaim(tc.res, claimNow) })
		if tc.wantNone && strings.Contains(out, "nothing to work on") {
			t.Errorf("%s: output %q says nothing to work on right after a claim", tc.name, out)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%s: output %q, want it to contain %q", tc.name, out, tc.want)
		}
		if tc.name == "claimed, list cut to nothing" && out != "" {
			t.Errorf("%s: output %q, want nothing", tc.name, out)
		}
	}
}
