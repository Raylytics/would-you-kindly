package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
	"github.com/raylytics/would-you-kindly/internal/lease"
	"github.com/raylytics/would-you-kindly/internal/wykconfig"
)

var claimNow = time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)

// fakeClaimClient records the writes claimIssue / releaseIssue make
// against one issue and lets a test script bd's claim refusal.
type fakeClaimClient struct {
	issue    beads.Issue
	showErr  error
	claimErr error
	calls    []string
	meta     beads.Metadata
	noteText string
	// writeErr is returned by the lease writes other than Claim
	// (SetMetadata, Reassign, Release). land applies a failing write to
	// issue anyway — bd was only slow — so the re-read sees it.
	writeErr error
	land     bool
	// reReadErr, when set, fails every Show after the first write.
	reReadErr error
	wrote     bool
	// assignErr fails SetAssignee; assignLands applies it anyway.
	assignErr   error
	assignLands bool
}

func (f *fakeClaimClient) Show(context.Context, string) (beads.Issue, error) {
	f.calls = append(f.calls, "show")
	if f.wrote && f.reReadErr != nil {
		return beads.Issue{}, f.reReadErr
	}
	return f.issue, f.showErr
}

// apply lands a write on the fake's issue when it succeeds or when land
// says a failing write committed anyway.
func (f *fakeClaimClient) apply(err error, mutate func(*beads.Issue)) error {
	f.wrote = true
	if err == nil || f.land {
		mutate(&f.issue)
	}
	return err
}

func (f *fakeClaimClient) Claim(_ context.Context, _, actor string, meta beads.Metadata) error {
	f.calls = append(f.calls, "claim:"+actor)
	f.meta = meta
	f.wrote = true
	if f.land {
		f.issue.Assignee, f.issue.Status, f.issue.Metadata = actor, "in_progress", meta
	}
	return f.claimErr
}
func (f *fakeClaimClient) ReleaseHeldBy(_ context.Context, _, holder string) error {
	f.calls = append(f.calls, "release-held-by:"+holder)
	return f.apply(f.writeErr, func(i *beads.Issue) { i.Assignee, i.Status = "", "open" })
}
func (f *fakeClaimClient) Reassign(_ context.Context, _, actor string, meta beads.Metadata) error {
	f.calls = append(f.calls, "reassign:"+actor)
	f.meta = meta
	return f.apply(f.writeErr, func(i *beads.Issue) {
		i.Assignee, i.Status, i.Metadata = actor, "in_progress", meta
	})
}
func (f *fakeClaimClient) SetMetadata(_ context.Context, _ string, meta beads.Metadata) error {
	f.calls = append(f.calls, "setmeta")
	f.meta = meta
	return f.apply(f.writeErr, func(i *beads.Issue) { i.Metadata = meta })
}
func (f *fakeClaimClient) Release(_ context.Context, _, actor string, keys []string) error {
	f.calls = append(f.calls, "release:"+actor+":"+strings.Join(keys, ","))
	return f.apply(f.writeErr, func(i *beads.Issue) {
		i.Assignee, i.Status, i.Metadata = "", "open", nil
	})
}
func (f *fakeClaimClient) SetAssignee(_ context.Context, _ string, who string) error {
	f.calls = append(f.calls, "assign:"+who)
	if f.assignErr == nil || f.assignLands {
		f.issue.Assignee = who
	}
	return f.assignErr
}
func (f *fakeClaimClient) Note(_ context.Context, _ string, text string) error {
	f.calls = append(f.calls, "note")
	f.noteText = text
	return nil
}

func stampAt(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func baseOpts() claimOpts {
	return claimOpts{me: "claude-a", ttl: 2 * time.Hour, branch: "feat/x", now: claimNow}
}

func TestClaimIssue_UnclaimedUsesAtomicClaimWithStamp(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open"}}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil {
		t.Fatal(err)
	}
	if out.Action != actionClaimed || out.Owner != "claude-a" || !out.Until.Equal(claimNow.Add(2*time.Hour)) {
		t.Fatalf("outcome=%+v", out)
	}
	if strings.Join(f.calls, " ") != "show claim:claude-a" {
		t.Fatalf("calls=%v, want show then an atomic claim", f.calls)
	}
	if f.meta[lease.KeyOwner] != "claude-a" || f.meta[lease.KeyUntil] != stampAt(claimNow.Add(2*time.Hour)) || f.meta[lease.KeyBranch] != "feat/x" {
		t.Fatalf("stamp=%v", f.meta)
	}
}

func TestClaimIssue_MineRenewsWithoutTouchingStatus(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(10 * time.Minute))}}}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil || out.Action != actionRenewed {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if strings.Join(f.calls, " ") != "show claim:claude-a" {
		t.Fatalf("calls=%v, want the renewal to go through bd's --claim and nothing else", f.calls)
	}
}

func TestClaimIssue_LiveLeaseOfAnotherIsRefused(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "codex-1", Metadata: beads.Metadata{
		lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}}
	_, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	var held *errHeldByOther
	if !errors.As(err, &held) || held.l.Owner != "codex-1" {
		t.Fatalf("err=%v, want held-by codex-1", err)
	}
	if !strings.Contains(err.Error(), "codex-1") || !strings.Contains(err.Error(), "-force") {
		t.Fatalf("message should name the holder and the override: %v", err)
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls=%v, want no write on a refusal", f.calls)
	}
}

func TestClaimIssue_ExpiredLeaseIsTakenOverWithNote(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "codex-1", Metadata: beads.Metadata{
		lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(-15 * time.Minute))}}}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil || out.Action != actionTookOver || out.Previous != "codex-1" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if strings.Join(f.calls, " ") != "show release-held-by:codex-1 claim:claude-a note" {
		t.Fatalf("calls=%v, want the holder's claim released as the holder, then an atomic claim, then a note", f.calls)
	}
	if !strings.Contains(f.noteText, "codex-1") || !strings.Contains(f.noteText, "expired") || !strings.Contains(f.noteText, "claude-a") {
		t.Fatalf("note=%q should name both parties and the lapse", f.noteText)
	}
}

func TestClaimIssue_ImplicitBareClaimExpiresByUpdatedAt(t *testing.T) {
	// A raw `bd update --claim` by another actor, silent for longer than
	// the TTL, is claimable; silent for less, it isn't.
	stale := beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "jimbottle", UpdatedAt: claimNow.Add(-3 * time.Hour)}
	f := &fakeClaimClient{issue: stale}
	if out, err := claimIssue(context.Background(), f, "x-1", baseOpts()); err != nil || out.Action != actionTookOver {
		t.Fatalf("stale bare claim: out=%+v err=%v", out, err)
	}
	fresh := stale
	fresh.UpdatedAt = claimNow.Add(-10 * time.Minute)
	f = &fakeClaimClient{issue: fresh}
	if _, err := claimIssue(context.Background(), f, "x-1", baseOpts()); err == nil {
		t.Fatal("fresh bare claim by another actor must be refused")
	}
}

func TestClaimIssue_ForceTakesOverLiveLease(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Metadata: beads.Metadata{
		lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}}
	o := baseOpts()
	o.force = true
	out, err := claimIssue(context.Background(), f, "x-1", o)
	if err != nil || out.Action != actionTookOver {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if !strings.Contains(f.noteText, "forcibly") {
		t.Fatalf("note=%q should say the lease was live", f.noteText)
	}
}

func TestClaimIssue_RenewOnlyRefusesToClaim(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open"}}
	o := baseOpts()
	o.renew = true
	if _, err := claimIssue(context.Background(), f, "x-1", o); err == nil || len(f.calls) != 1 {
		t.Fatalf("err=%v calls=%v, want refusal with no write", err, f.calls)
	}
}

func TestClaimIssue_ClosedIsRefused(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "closed"}}
	if _, err := claimIssue(context.Background(), f, "x-1", baseOpts()); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("err=%v", err)
	}
}

func TestClaimIssue_LostRaceReportsActualHolder(t *testing.T) {
	// Our read saw it open; bd refused the claim because someone else got
	// there first. The refusal must name the winner from a re-read.
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open"},
		claimErr: errors.New("bd update x-1: Error claiming x-1: issue already claimed by codex-1")}
	// After the failed claim the re-read sees the winner.
	f.issue = beads.Issue{ID: "x-1", Status: "open"}
	calls := 0
	orig := f.issue
	_ = orig
	fc := &racingClient{fakeClaimClient: f, onShow: func() {
		calls++
		if calls == 2 {
			f.issue = beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "codex-1", UpdatedAt: claimNow}
		}
	}}
	_, err := claimIssue(context.Background(), fc, "x-1", baseOpts())
	var held *errHeldByOther
	if !errors.As(err, &held) || held.l.Owner != "codex-1" {
		t.Fatalf("err=%v, want held-by codex-1 from the re-read", err)
	}
}

// racingClient lets a test mutate the fake between Show calls.
type racingClient struct {
	*fakeClaimClient
	onShow func()
}

func (r *racingClient) Show(ctx context.Context, id string) (beads.Issue, error) {
	r.onShow()
	return r.fakeClaimClient.Show(ctx, id)
}

func TestReleaseIssue(t *testing.T) {
	mine := beads.Issue{ID: "x-1", Status: "in_progress", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}
	f := &fakeClaimClient{issue: mine}
	out, err := releaseIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil || out.Action != actionReleased {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if got := f.calls[1]; got != "release:claude-a:wyk.lease.owner,wyk.lease.until,wyk.lease.branch" {
		t.Fatalf("release call=%q", got)
	}

	theirs := mine
	theirs.Metadata = beads.Metadata{lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}
	f = &fakeClaimClient{issue: theirs}
	if _, err := releaseIssue(context.Background(), f, "x-1", baseOpts()); err == nil {
		t.Fatal("releasing someone else's live lease must be refused")
	}
	o := baseOpts()
	o.force = true
	if _, err := releaseIssue(context.Background(), f, "x-1", o); err != nil {
		t.Fatalf("forced release: %v", err)
	}

	f = &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open"}}
	if _, err := releaseIssue(context.Background(), f, "x-1", baseOpts()); err == nil {
		t.Fatal("releasing an unclaimed issue must be an error")
	}
}

func TestResolveClaimIdentity_PrecedenceAndSlug(t *testing.T) {
	prev := gitConfigValue
	t.Cleanup(func() { gitConfigValue = prev })
	gitConfigValue = func(key string) string { return "Evan Ray" }

	t.Setenv(sessionEnvVar, "") // the actor-chain cases below run outside a session
	t.Setenv(identityEnvVar, "claude-a")
	t.Setenv("BEADS_ACTOR", "bot")
	if name, src, _ := resolveClaimIdentity(""); name != "claude-a" || src != "$"+identityEnvVar {
		t.Fatalf("got %q from %q, want the explicit identity", name, src)
	}
	if name, src, _ := resolveClaimIdentity("codex-1"); name != "codex-1" || src != "-identity" {
		t.Fatalf("got %q from %q, want the flag", name, src)
	}
	t.Setenv(identityEnvVar, "")
	if name, src, _ := resolveClaimIdentity(""); name != "bot" || src != "$BEADS_ACTOR" {
		t.Fatalf("got %q from %q, want $BEADS_ACTOR", name, src)
	}
	t.Setenv("BEADS_ACTOR", "")
	if name, src, _ := resolveClaimIdentity(""); name != "Evan Ray" || src != "git user.name" {
		t.Fatalf("got %q from %q, want bd's raw actor (git user.name), unslugified so it matches a bare bd --claim", name, src)
	}
	gitConfigValue = func(string) string { return "" }
	t.Setenv("USER", "")
	if _, _, err := resolveClaimIdentity(""); err == nil {
		t.Fatal("no identity anywhere must be an error")
	}
	t.Setenv(identityEnvVar, "Bad Name")
	if _, _, err := resolveClaimIdentity(""); err == nil {
		t.Fatal("a malformed explicit identity must be an error, not a fallthrough")
	}
}

func TestResolveClaimTTL(t *testing.T) {
	t.Setenv(claimTTLEnvVar, "")
	if d, err := resolveClaimTTL(wykconfig.Config{}); err != nil || d != lease.DefaultTTL {
		t.Fatalf("default: %v %v", d, err)
	}
	if d, err := resolveClaimTTL(wykconfig.Config{ClaimTTL: "90m"}); err != nil || d != 90*time.Minute {
		t.Fatalf("config: %v %v", d, err)
	}
	t.Setenv(claimTTLEnvVar, "45m")
	if d, err := resolveClaimTTL(wykconfig.Config{ClaimTTL: "90m"}); err != nil || d != 45*time.Minute {
		t.Fatalf("env beats config: %v %v", d, err)
	}
	t.Setenv(claimTTLEnvVar, "soon")
	if _, err := resolveClaimTTL(wykconfig.Config{}); err == nil {
		t.Fatal("invalid env TTL must error, not fall through")
	}
	t.Setenv(claimTTLEnvVar, "")
	if _, err := resolveClaimTTL(wykconfig.Config{ClaimTTL: "0"}); err == nil {
		t.Fatal("invalid config TTL must error")
	}
}

func TestRunClaim_UsageErrors(t *testing.T) {
	cases := [][]string{
		{},                          // no id, no -renew
		{"-renew", "-release", "x"}, // mutually exclusive
		{"a", "b"},                  // two ids
	}
	for _, args := range cases {
		var code int
		captureOutErr(t, func() { code = runClaim(args) })
		if code != 64 {
			t.Errorf("args=%v: exit %d, want 64", args, code)
		}
	}
}

func TestClaimIssue_MyOwnLapsedLeaseRenewsNotTakesOver(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(-time.Hour))}}}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil || out.Action != actionRenewed {
		t.Fatalf("out=%+v err=%v, want a renewal", out, err)
	}
	if strings.Join(f.calls, " ") != "show claim:claude-a" {
		t.Fatalf("calls=%v, want no takeover note", f.calls)
	}
}

func TestClaimOutput_SanitizesHolderNames(t *testing.T) {
	// Owner names come from bd metadata / assignee: untrusted text that
	// must not reach the terminal with escape sequences intact.
	evil := "bad\x1b]0;pwned\x07guy"
	err := &errHeldByOther{id: "x-1", l: lease.Lease{Owner: evil, Until: claimNow.Add(time.Hour)}, now: claimNow}
	if strings.ContainsRune(err.Error(), '\x1b') {
		t.Fatalf("refusal leaked an escape: %q", err.Error())
	}
	out := captureHandoffStdout(t, func() {
		printClaimOutcome(claimOutcome{ID: "x-1", Action: actionTookOver, Owner: "me", Previous: evil, Until: claimNow}, false, false)
	})
	if strings.ContainsRune(out, '\x1b') {
		t.Fatalf("takeover line leaked an escape: %q", out)
	}
}

func TestSessionIdentity(t *testing.T) {
	cases := map[string]string{
		"88ef57f5-1924-4dab-9aab-24e4de33a1d0": "claude-88ef57f5",
		"ABCD-ef12-3456":                       "claude-abcdef12",
		"  ":                                   "",
		"../..":                                "",
	}
	for in, want := range cases {
		got := sessionIdentity(in)
		if got != want {
			t.Errorf("sessionIdentity(%q)=%q, want %q", in, got, want)
		}
		if got != "" && validateIdentity(got) != nil {
			t.Errorf("%q is not a legal identity slug", got)
		}
	}
}

func TestResolveClaimIdentity_SessionDefault(t *testing.T) {
	prev := gitConfigValue
	t.Cleanup(func() { gitConfigValue = prev })
	gitConfigValue = func(string) string { return "jimbottle" }
	t.Setenv("BEADS_ACTOR", "")

	// No role name: each Claude session gets its own identity, ahead of
	// the shared git user.
	t.Setenv(identityEnvVar, "")
	t.Setenv(sessionEnvVar, "88ef57f5-1924-4dab-9aab-24e4de33a1d0")
	if name, src, _ := resolveClaimIdentity(""); name != "claude-88ef57f5" || src != "Claude session" {
		t.Fatalf("got %q from %q, want the session default", name, src)
	}
	// Two concurrent sessions never collide.
	a, _, _ := resolveClaimIdentityFor("", "11111111-aaaa")
	b, _, _ := resolveClaimIdentityFor("", "22222222-bbbb")
	if a == b {
		t.Fatalf("two sessions share identity %q", a)
	}
	// A role-named agent outranks the session.
	t.Setenv(identityEnvVar, "reviewer")
	if name, _, _ := resolveClaimIdentity(""); name != "reviewer" {
		t.Fatalf("got %q, want the explicit role name", name)
	}
	// The Stop hook passes the payload's session even when the env lacks it.
	t.Setenv(identityEnvVar, "")
	t.Setenv(sessionEnvVar, "")
	if name, _, _ := resolveClaimIdentityFor("", "33333333-cccc"); name != "claude-33333333" {
		t.Fatalf("got %q, want the passed-in session", name)
	}
	// Outside any session: bd's actor, as before.
	if name, src, _ := resolveClaimIdentity(""); name != "jimbottle" || !isActorFallback(src) {
		t.Fatalf("got %q from %q, want the actor fallback", name, src)
	}
}

func TestClaimIssue_OpenButAssignedElsewhereIsClearedThenClaimed(t *testing.T) {
	// Project convention assigns issues at creation without checking them
	// out; bd's --claim refuses those. wyk clears the assignment, claims
	// atomically, confirms, and notes the previous assignee.
	f := &assignTracker{fakeClaimClient: &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "jimbottle"}}}
	f.afterClaim = func() {
		f.issue = beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a", Metadata: f.meta}
	}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil || out.Action != actionClaimed || out.Previous != "jimbottle" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if got := strings.Join(f.calls, " "); got != "show assign: show claim:claude-a note" {
		t.Fatalf("calls=%q, want clear → re-check → claim → note", got)
	}
	if !strings.Contains(f.noteText, "was assigned to jimbottle") {
		t.Fatalf("note=%q", f.noteText)
	}
}

func TestClaimIssue_AssignedElsewhereLosesRaceAndReportsWinner(t *testing.T) {
	f := &assignTracker{fakeClaimClient: &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "jimbottle"},
		claimErr: errors.New("bd update x-1: Error claiming x-1: issue already claimed by codex-1")}}
	f.afterClaim = func() {
		f.issue = beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "codex-1", UpdatedAt: claimNow}
	}
	_, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	var held *errHeldByOther
	if !errors.As(err, &held) || held.l.Owner != "codex-1" {
		t.Fatalf("err=%v, want held by the winner", err)
	}
	for _, c := range f.calls {
		if c == "assign:jimbottle" {
			t.Fatal("must not restore the old assignee over the winner")
		}
	}
}

func TestClaimIssue_ClaimFailureRestoresTheAssignment(t *testing.T) {
	f := &assignTracker{fakeClaimClient: &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "jimbottle"},
		claimErr: errors.New("bd update x-1: database is locked")}}
	f.afterClaim = func() { f.issue = beads.Issue{ID: "x-1", Status: "open"} }
	if _, err := claimIssue(context.Background(), f, "x-1", baseOpts()); err == nil {
		t.Fatal("want the bd error")
	}
	if last := f.calls[len(f.calls)-1]; last != "assign:jimbottle" {
		t.Fatalf("calls=%v, want the assignment restored", f.calls)
	}
}

// assignTracker records SetAssignee and lets a test change the issue the
// moment Claim runs.
type assignTracker struct {
	*fakeClaimClient
	afterClaim func()
}

func (a *assignTracker) SetAssignee(_ context.Context, _ string, who string) error {
	a.calls = append(a.calls, "assign:"+who)
	return nil
}

func (a *assignTracker) Claim(ctx context.Context, id, actor string, meta beads.Metadata) error {
	err := a.fakeClaimClient.Claim(ctx, id, actor, meta)
	if a.afterClaim != nil {
		a.afterClaim()
	}
	return err
}

func TestNeedsRenewal(t *testing.T) {
	ttl := 2 * time.Hour
	mk := func(owner string, left time.Duration) lease.Lease {
		l := lease.Lease{Owner: owner, Until: claimNow.Add(left), State: lease.Live}
		if left < 0 {
			l.State = lease.Expired
		}
		return l
	}
	cases := []struct {
		name  string
		l     lease.Lease
		below time.Duration
		want  bool
	}{
		{"fresh, throttled", mk("me", 110*time.Minute), ttl / 2, false},
		{"past half, throttled", mk("me", 30*time.Minute), ttl / 2, true},
		{"my lapsed lease is revived", mk("me", -time.Minute), ttl / 2, true},
		{"explicit renew ignores the throttle", mk("me", 110*time.Minute), 0, true},
		{"someone else's", mk("them", 10*time.Minute), ttl / 2, false},
		{"no lease", lease.Lease{State: lease.None}, 0, false},
	}
	for _, tc := range cases {
		if got := needsRenewal(tc.l, "me", claimNow, tc.below); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestClaimIssue_LateClearRestoresTheWinnersAssignee(t *testing.T) {
	// Our read saw it open and assigned to jimbottle; by the time our clear
	// landed, codex-1 had claimed it — so the clear wiped codex-1's
	// assignee. bd keeps status in_progress and the wyk owner stamp. We
	// must hand the assignee back (or codex-1's heartbeat loses it) and
	// refuse.
	f := &assignTracker{fakeClaimClient: &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "jimbottle"}}}
	shows := 0
	rc := &racingClient{fakeClaimClient: f.fakeClaimClient, onShow: func() {
		shows++
		if shows == 2 { // the post-clear re-check
			f.issue = beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "", UpdatedAt: claimNow,
				Metadata: beads.Metadata{lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}
		}
	}}
	_, err := claimIssue(context.Background(), &trackedRacer{rc, f}, "x-1", baseOpts())
	var held *errHeldByOther
	if !errors.As(err, &held) || held.l.Owner != "codex-1" {
		t.Fatalf("err=%v, want held by codex-1", err)
	}
	if got := strings.Join(f.calls, " "); got != "show assign: show assign:codex-1" {
		t.Fatalf("calls=%q, want our clear, the re-check, then codex-1's assignee restored — and no claim", got)
	}
}

func TestClaimIssue_RefusedClaimRepairsAWipedWinner(t *testing.T) {
	// The interleaving lands between our re-check and our claim: bd refuses
	// ("not claimable: status in_progress") and the re-read shows the
	// winner's stamp with our clear's empty assignee.
	f := &assignTracker{fakeClaimClient: &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "jimbottle"},
		claimErr: errors.New("bd update x-1: Error claiming x-1: issue not claimable: status in_progress")}}
	f.afterClaim = func() {
		f.issue = beads.Issue{ID: "x-1", Status: "in_progress", UpdatedAt: claimNow,
			Metadata: beads.Metadata{lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}
	}
	_, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if !isNotYours(err) {
		t.Fatalf("err=%v, want held-by-other", err)
	}
	if last := f.calls[len(f.calls)-1]; last != "assign:codex-1" {
		t.Fatalf("calls=%v, want codex-1's assignee restored", f.calls)
	}
}

// trackedRacer combines racingClient's Show hook with assignTracker's
// SetAssignee recording.
type trackedRacer struct {
	*racingClient
	t *assignTracker
}

func (r *trackedRacer) SetAssignee(ctx context.Context, id, who string) error {
	return r.t.SetAssignee(ctx, id, who)
}

func TestClaimIssue_FencedLabelsNeedForce(t *testing.T) {
	for _, label := range []string{"human", "agent-handoff"} {
		f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "jimbottle", Labels: []string{"src:agent", label}}}
		_, err := claimIssue(context.Background(), f, "x-1", baseOpts())
		var fenced *errFenced
		if !errors.As(err, &fenced) || !isNotYours(err) {
			t.Fatalf("%s: err=%v, want a fence refusal", label, err)
		}
		if len(f.calls) != 1 {
			t.Fatalf("%s: calls=%v, want no write", label, f.calls)
		}
		o := baseOpts()
		o.force = true
		f = &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Labels: []string{label}}}
		if _, err := claimIssue(context.Background(), f, "x-1", o); err != nil {
			t.Fatalf("%s with -force: %v", label, err)
		}
	}
	// My own lease on a fenced issue still renews.
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Labels: []string{"agent-handoff"},
		Metadata: beads.Metadata{lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}}
	if out, err := claimIssue(context.Background(), f, "x-1", baseOpts()); err != nil || out.Action != actionRenewed {
		t.Fatalf("own lease on a fenced issue: out=%+v err=%v", out, err)
	}
}

func TestClaimIssue_ClosedDuringClearRestoresAssigneeAndSaysSo(t *testing.T) {
	// Someone closes the issue between our read and our clear: not a
	// checkout, so restore the assignee and report the status change —
	// not "held by an unrecorded holder".
	f := &assignTracker{fakeClaimClient: &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "jimbottle"}}}
	shows := 0
	rc := &racingClient{fakeClaimClient: f.fakeClaimClient, onShow: func() {
		shows++
		if shows == 2 {
			f.issue = beads.Issue{ID: "x-1", Status: "closed"}
		}
	}}
	_, err := claimIssue(context.Background(), &trackedRacer{rc, f}, "x-1", baseOpts())
	if err == nil || isNotYours(err) || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("err=%v, want a plain status-change error", err)
	}
	if last := f.calls[len(f.calls)-1]; last != "assign:jimbottle" {
		t.Fatalf("calls=%v, want the assignee restored", f.calls)
	}
}

func TestRefusalJSON(t *testing.T) {
	// Drive the real refusals out of claimIssue, then the exact document
	// runClaim emits for them under -json (exit 3).
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Labels: []string{"human"}}}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	doc := refusalJSON(out, err)
	if doc == nil || doc.FencedBy != "human" || doc.HeldBy != "" {
		t.Fatalf("fenced refusal: doc=%+v err=%v", doc, err)
	}
	var buf strings.Builder
	if err := emitJSON(&buf, doc, true); err != nil || !strings.Contains(buf.String(), `"fenced_by":"human"`) || strings.Contains(buf.String(), "held_by") {
		t.Fatalf("json=%s err=%v", buf.String(), err)
	}

	f = &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Metadata: beads.Metadata{
		lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}}
	out, err = claimIssue(context.Background(), f, "x-1", baseOpts())
	doc = refusalJSON(out, err)
	if doc == nil || doc.HeldBy != "codex-1" || doc.HeldUntil.IsZero() || doc.FencedBy != "" {
		t.Fatalf("held refusal: doc=%+v err=%v", doc, err)
	}

	if refusalJSON(claimOutcome{}, errors.New("bd exploded")) != nil {
		t.Fatal("a plain error is not a refusal")
	}
}

// The TUI adapter routes by Issue.Repo and runs the CLI's own state
// machine under the TUI's identity (would-you-kindly-p00h.1).
func TestTUIClaimer(t *testing.T) {
	prevBranch := currentBranch
	currentBranch = func(dir string) string { return "br-" + dir }
	t.Cleanup(func() { currentBranch = prevBranch })

	var dirs []string
	f := &fakeClaimClient{issue: beads.Issue{ID: "alpha-1", Status: "open"}}
	c := &tuiClaimer{
		me: "claude-a", ttl: time.Hour, dirs: map[string]string{"alpha": "/repos/alpha"}, fallback: "/cwd",
		now:       func() time.Time { return claimNow },
		newClient: func(dir string) claimClient { dirs = append(dirs, dir); return f },
	}
	res, err := c.Claim(context.Background(), beads.Issue{ID: "alpha-1", Repo: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != "claimed" || res.Owner != "claude-a" || !res.Until.Equal(claimNow.Add(time.Hour)) {
		t.Errorf("result = %+v", res)
	}
	if len(dirs) != 1 || dirs[0] != "/repos/alpha" {
		t.Errorf("client dirs = %v, want the alpha path", dirs)
	}
	if f.meta[lease.KeyBranch] != "br-/repos/alpha" {
		t.Errorf("branch on the stamp = %q, want the workspace's branch", f.meta[lease.KeyBranch])
	}

	// A fenced row is refused with the CLI's own wording; nothing forced.
	f2 := &fakeClaimClient{issue: beads.Issue{ID: "x-2", Status: "open", Labels: []string{"human"}}}
	c.newClient = func(string) claimClient { return f2 }
	if _, err := c.Claim(context.Background(), beads.Issue{ID: "x-2"}); err == nil || !strings.Contains(err.Error(), "human label") {
		t.Errorf("fenced claim err = %v, want the human-label refusal", err)
	}
	if strings.Join(f2.calls, " ") != "show" {
		t.Errorf("a refused claim must not write; calls = %v", f2.calls)
	}

	// No identity: refused before any bd call.
	c.me = ""
	if _, err := c.Claim(context.Background(), beads.Issue{ID: "x-3"}); err == nil || !strings.Contains(err.Error(), identityEnvVar) {
		t.Errorf("empty identity err = %v", err)
	}
}

// errBDUpdateTimeout is what a lease write whose bd call outlived its deadline
// returns.
var errBDUpdateTimeout = fmt.Errorf("bd update: timed out after 30.02s: %w", beads.ErrTimedOut)

// A claim whose bd call timed out but which landed is a claim: the
// re-read finds our exact stamp, so wyk reports success instead of the
// false failure seen on ebay-watchlist-watch-uolg (would-you-kindly-5zbx).
func TestClaimIssue_TimedOutClaimThatLandedSucceeds(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open"}, claimErr: errBDUpdateTimeout, land: true}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil {
		t.Fatalf("err = %v, want success: the claim landed", err)
	}
	if out.Action != actionClaimed || !out.BDTimedOut {
		t.Fatalf("out = %+v, want claimed with bd_timed_out", out)
	}
	if strings.Join(f.calls, " ") != "show claim:claude-a show" {
		t.Fatalf("calls = %v, want the claim then one re-read", f.calls)
	}
}

func TestClaimIssue_TimedOutClaimThatDidNotLandSaysRetryIsSafe(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open"}, claimErr: errBDUpdateTimeout}
	_, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err == nil || !errors.Is(err, beads.ErrTimedOut) || !strings.Contains(err.Error(), "retry is safe") {
		t.Fatalf("err = %v, want the timeout, annotated that the claim did not land", err)
	}
}

// An older stamp of ours is not proof: only the expiry this call wrote
// is, so a re-read showing a previous lease of mine is "did not land".
func TestStampLanded(t *testing.T) {
	stamp := lease.Stamp("claude-a", claimNow.Add(2*time.Hour), "feat/x")
	mine := beads.Issue{Assignee: "claude-a", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(2 * time.Hour))}}
	older := beads.Issue{Assignee: "claude-a", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(-time.Hour))}}
	unassigned := beads.Issue{Metadata: mine.Metadata}
	cases := []struct {
		name     string
		cur      beads.Issue
		assignee string
		want     bool
	}{
		{"this call's stamp and assignee", mine, "claude-a", true},
		{"an older stamp of mine", older, "claude-a", false},
		{"stamp without the assignee a claim sets", unassigned, "claude-a", false},
		{"renew checks the stamp only", unassigned, "", true},
		{"nothing written", beads.Issue{}, "", false},
	}
	for _, c := range cases {
		if got := stampLanded(c.cur, stamp, c.assignee); got != c.want {
			t.Errorf("%s: stampLanded = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestClaimIssue_TimedOutClaimAndFailedReReadSaysCheck(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open"}, claimErr: errBDUpdateTimeout, reReadErr: errors.New("still slow")}
	_, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err == nil || !strings.Contains(err.Error(), "bd show x-1") || !strings.Contains(err.Error(), "still slow") {
		t.Fatalf("err = %v, want it to say check bd show and why the re-read failed", err)
	}
}

func TestClaimIssue_TimedOutRenewThatLandedSucceeds(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(10 * time.Minute))}}, claimErr: errBDUpdateTimeout, land: true}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil || out.Action != actionRenewed || !out.BDTimedOut {
		t.Fatalf("out=%+v err=%v, want a renewal flagged bd_timed_out", out, err)
	}
}

func TestClaimIssue_TimedOutRenewThatDidNotLandFails(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(10 * time.Minute))}}, claimErr: errBDUpdateTimeout}
	if _, err := claimIssue(context.Background(), f, "x-1", baseOpts()); err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Fatalf("err = %v, want did-not-land", err)
	}
}

func TestClaimIssue_TimedOutTakeoverThatLandedSucceeds(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "codex-1", Metadata: beads.Metadata{
		lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(-time.Hour))}}, writeErr: errBDUpdateTimeout, land: true}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil || out.Action != actionTookOver || !out.BDTimedOut {
		t.Fatalf("out=%+v err=%v, want a takeover flagged bd_timed_out", out, err)
	}
	if f.noteText == "" {
		t.Error("the takeover note should still be written after a landed takeover")
	}
}

func TestReleaseIssue_TimedOutReleaseThatLandedSucceeds(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}, writeErr: errBDUpdateTimeout, land: true}
	out, err := releaseIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil || !out.BDTimedOut {
		t.Fatalf("out=%+v err=%v, want a release flagged bd_timed_out", out, err)
	}
}

// Only a timeout is ambiguous; any other write error is final and is not
// re-read.
func TestClaimIssue_NonTimeoutWriteErrorIsNotReRead(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a", Metadata: beads.Metadata{
		lease.KeyOwner: "claude-a", lease.KeyUntil: stampAt(claimNow.Add(10 * time.Minute))}}, claimErr: errors.New("bd: database locked")}
	if _, err := claimIssue(context.Background(), f, "x-1", baseOpts()); err == nil || strings.Contains(err.Error(), "re-read") {
		t.Fatalf("err = %v, want the bd error unannotated", err)
	}
	if strings.Join(f.calls, " ") != "show claim:claude-a" {
		t.Fatalf("calls = %v, want no re-read", f.calls)
	}
}

// renewHeld (`wyk claim -renew`, the agent-nudge hook) re-stamps each held
// lease through renewOne. A timed-out stamp that bd committed is a renewal,
// not a failure (roborev #8517); one that did not land still fails.
func TestRenewOne_TimedOutStampThatLandedSucceeds(t *testing.T) {
	stamp := lease.Stamp("claude-a", claimNow.Add(2*time.Hour), "main")
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a"}, claimErr: errBDUpdateTimeout, land: true}
	if err := renewOne(context.Background(), f, "x-1", "claude-a", stamp, claimNow, 2*time.Hour); err != nil {
		t.Fatalf("err = %v, want the landed renewal reported as done", err)
	}
}

func TestRenewOne_TimedOutStampThatDidNotLandFails(t *testing.T) {
	stamp := lease.Stamp("claude-a", claimNow.Add(2*time.Hour), "main")
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "claude-a"}, claimErr: errBDUpdateTimeout}
	err := renewOne(context.Background(), f, "x-1", "claude-a", stamp, claimNow, 2*time.Hour)
	if err == nil || !strings.Contains(err.Error(), "did not land") {
		t.Fatalf("err = %v; a renewal bd never committed must still fail, as did-not-land", err)
	}
}

// Flags are accepted after the id, as in every other subcommand with a
// positional: `wyk claim <id> -release` used to print bare usage
// (would-you-kindly-dw1s). The mutual-exclusion message can only appear
// when both trailing flags were parsed.
func TestRunClaim_FlagsAfterTheID(t *testing.T) {
	var code int
	_, stderr := captureOutErr(t, func() { code = runClaim([]string{"some-id", "-renew", "-release"}) })
	if code != 64 || !strings.Contains(stderr, "mutually exclusive") {
		t.Errorf("exit %d, stderr %q; want 64 and the mutually-exclusive message", code, stderr)
	}
	_, stderr = captureOutErr(t, func() { code = runClaim([]string{"a", "b"}) })
	if code != 64 || !strings.Contains(stderr, `unexpected argument "b" after <issue-id>`) {
		t.Errorf("exit %d, stderr %q; want 64 naming the second id", code, stderr)
	}
}

// A refused release must not report "released": the action is set only
// once the release is on the issue (would-you-kindly-ugr5).
func TestReleaseIssue_RefusalDoesNotSayReleased(t *testing.T) {
	theirs := beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "codex-1", Metadata: beads.Metadata{
		lease.KeyOwner: "codex-1", lease.KeyUntil: stampAt(claimNow.Add(time.Hour))}}
	f := &fakeClaimClient{issue: theirs}
	out, err := releaseIssue(context.Background(), f, "x-1", baseOpts())
	if !isNotYours(err) {
		t.Fatalf("err=%v, want a held-by-other refusal", err)
	}
	if out.Action != "" {
		t.Errorf("refused release reports action %q, want none", out.Action)
	}
	if doc := refusalJSON(out, err); doc == nil || doc.Action != "" || doc.HeldBy != "codex-1" {
		t.Errorf("refusal document = %+v", doc)
	}
}

// Releasing a lease that is not mine leaves a note naming the holder:
// forced on a live lease, and unforced on an expired one. Releasing my
// own leaves none.
func TestReleaseIssue_NotesWhenTheLeaseWasNotMine(t *testing.T) {
	lease1 := func(owner string, until time.Time) beads.Issue {
		return beads.Issue{ID: "x-1", Status: "in_progress", Assignee: owner, Metadata: beads.Metadata{
			lease.KeyOwner: owner, lease.KeyUntil: stampAt(until)}}
	}
	forced := baseOpts()
	forced.force = true
	cases := []struct {
		name     string
		issue    beads.Issue
		opts     claimOpts
		wantNote string
	}{
		{"forced live", lease1("codex-1", claimNow.Add(time.Hour)), forced, "forcibly released from codex-1 by claude-a"},
		{"expired", lease1("codex-1", claimNow.Add(-time.Hour)), baseOpts(), "lease from codex-1 expired"},
		{"mine", lease1("claude-a", claimNow.Add(time.Hour)), baseOpts(), ""},
	}
	for _, tc := range cases {
		f := &fakeClaimClient{issue: tc.issue}
		out, err := releaseIssue(context.Background(), f, "x-1", tc.opts)
		if err != nil || out.Action != actionReleased {
			t.Fatalf("%s: out=%+v err=%v", tc.name, out, err)
		}
		if tc.wantNote == "" && f.noteText != "" {
			t.Errorf("%s: unexpected note %q", tc.name, f.noteText)
		}
		if tc.wantNote != "" && !strings.Contains(f.noteText, tc.wantNote) {
			t.Errorf("%s: note %q, want it to contain %q", tc.name, f.noteText, tc.wantNote)
		}
	}
}

// -ttl sets the length of the lease being written. It must not also
// shorten the TTL someone else's bare bd claim is judged against:
// `wyk claim -ttl 10m` used to take an issue bare-claimed 15 minutes ago
// without -force (would-you-kindly-ugr5).
func TestClaimIssue_ShortTTLDoesNotExpireAnotherHoldersImplicitLease(t *testing.T) {
	bare := beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "jimbottle", UpdatedAt: claimNow.Add(-15 * time.Minute)}
	o := baseOpts()
	o.ttl, o.judge = 10*time.Minute, 2*time.Hour
	f := &fakeClaimClient{issue: bare}
	if _, err := claimIssue(context.Background(), f, "x-1", o); !isNotYours(err) {
		t.Fatalf("err=%v, want the live implicit lease to be refused", err)
	}
	// The short TTL still sets my own lease's length.
	f = &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open"}}
	out, err := claimIssue(context.Background(), f, "x-1", o)
	if err != nil || !out.Until.Equal(claimNow.Add(10*time.Minute)) {
		t.Fatalf("out=%+v err=%v, want a 10m lease", out, err)
	}
}

// The assignee clear before claiming an open, assigned issue is a write
// like the others: if bd only timed out and the clear committed, the
// claim goes on instead of leaving the issue open with nobody on it.
func TestClaimIssue_TimedOutAssigneeClearThatLandedStillClaims(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "agent"},
		assignErr: errBDUpdateTimeout, assignLands: true}
	out, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err != nil {
		t.Fatalf("err = %v, want the claim to go on: the clear landed", err)
	}
	if out.Action != actionClaimed || !out.BDTimedOut || !strings.Contains(strings.Join(f.calls, " "), "claim:claude-a") {
		t.Fatalf("out = %+v calls=%v, want claimed by claude-a with bd_timed_out", out, f.calls)
	}
}

func TestClaimIssue_TimedOutAssigneeClearThatDidNotLandSaysRetryIsSafe(t *testing.T) {
	f := &fakeClaimClient{issue: beads.Issue{ID: "x-1", Status: "open", Assignee: "agent"}, assignErr: errBDUpdateTimeout}
	_, err := claimIssue(context.Background(), f, "x-1", baseOpts())
	if err == nil || !strings.Contains(err.Error(), "retry is safe") || f.issue.Assignee != "agent" {
		t.Fatalf("err = %v assignee=%q, want the retry-is-safe error and the assignee untouched", err, f.issue.Assignee)
	}
}

func TestRenewalCaveat(t *testing.T) {
	session := "113d5d9b-7072-49d9-98cf-5b3374e2d390"
	if got := renewalCaveat(sessionIdentity(session), session); got != "" {
		t.Fatalf("a claim under the session identity needs no caveat, got %q", got)
	}
	if got := renewalCaveat("reviewer", ""); got != "" {
		t.Fatalf("outside a session there is no Stop hook to warn about, got %q", got)
	}
	got := renewalCaveat("reviewer", session)
	for _, want := range []string{"reviewer", sessionIdentity(session), "WYK_AGENT_IDENTITY=reviewer wyk claim -renew"} {
		if !strings.Contains(got, want) {
			t.Fatalf("caveat %q is missing %q", got, want)
		}
	}
}
