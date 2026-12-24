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
)

// bdModel is one issue behind the claimClient interface with bd 1.0.4's
// OWN rules for each write, as checked against a real bd, so a test can
// put a second writer between two of the caller's calls and see what bd
// would have decided:
//
//   - --claim is accepted from the assignee of an in_progress issue and
//     for an open, unassigned one; refused "already claimed by <holder>"
//     when someone else is assigned, and "issue not claimable: status
//     <s>" for any other state (an in_progress issue nobody is assigned
//     to, hooked, blocked, …);
//   - every other write is unconditional.
//
// before, when set, runs ahead of the caller's n-th write (1-based) and
// may change the issue: that is the other agent. fail, when set, makes
// the n-th write return that error without landing: bd itself failing.
type bdModel struct {
	issue  beads.Issue
	writes int
	before map[int]func(*bdModel)
	fail   map[int]error
	notes  []string
	log    []string
}

func (m *bdModel) write(name string) error {
	m.writes++
	if f := m.before[m.writes]; f != nil {
		f(m)
	}
	m.log = append(m.log, name)
	return m.fail[m.writes]
}

func (m *bdModel) claimCheck(actor string) error {
	switch {
	case m.issue.Assignee != "" && m.issue.Assignee != actor:
		return fmt.Errorf("bd update %s: Error claiming %s: issue already claimed by %s", m.issue.ID, m.issue.ID, m.issue.Assignee)
	case m.issue.Status == "in_progress" && m.issue.Assignee == actor:
		return nil
	case m.issue.Status == "open":
		return nil
	default:
		return fmt.Errorf("bd update %s: Error claiming %s: issue not claimable: status %s", m.issue.ID, m.issue.ID, m.issue.Status)
	}
}

func (m *bdModel) setMeta(meta beads.Metadata) {
	merged := beads.Metadata{}
	for k, v := range m.issue.Metadata {
		merged[k] = v
	}
	for k, v := range meta {
		merged[k] = v
	}
	m.issue.Metadata = merged
}

func (m *bdModel) Show(context.Context, string) (beads.Issue, error) { return m.issue, nil }

func (m *bdModel) Claim(_ context.Context, _, actor string, meta beads.Metadata) error {
	if err := m.write("claim:" + actor); err != nil {
		return err
	}
	if err := m.claimCheck(actor); err != nil {
		return err
	}
	m.issue.Assignee, m.issue.Status = actor, "in_progress"
	m.setMeta(meta)
	return nil
}

func (m *bdModel) ReleaseHeldBy(_ context.Context, _, holder string) error {
	if err := m.write("release-held-by:" + holder); err != nil {
		return err
	}
	if err := m.claimCheck(holder); err != nil {
		return err
	}
	m.issue.Assignee, m.issue.Status = "", "open"
	return nil
}

func (m *bdModel) Reassign(_ context.Context, _, actor string, meta beads.Metadata) error {
	if err := m.write("reassign:" + actor); err != nil {
		return err
	}
	m.issue.Assignee, m.issue.Status = actor, "in_progress"
	m.setMeta(meta)
	return nil
}

func (m *bdModel) SetMetadata(_ context.Context, _ string, meta beads.Metadata) error {
	if err := m.write("setmeta"); err != nil {
		return err
	}
	m.setMeta(meta)
	return nil
}

func (m *bdModel) Release(_ context.Context, _, _ string, keys []string) error {
	if err := m.write("release"); err != nil {
		return err
	}
	m.issue.Assignee, m.issue.Status = "", "open"
	for _, k := range keys {
		delete(m.issue.Metadata, k)
	}
	return nil
}

func (m *bdModel) SetAssignee(_ context.Context, _ string, who string) error {
	if err := m.write("assign:" + who); err != nil {
		return err
	}
	m.issue.Assignee = who
	return nil
}

func (m *bdModel) Note(_ context.Context, _ string, text string) error {
	m.notes = append(m.notes, text)
	return nil
}

// lapsedBy is an issue whose wyk lease, held by holder, ran out 15
// minutes before claimNow.
func lapsedBy(holder string) beads.Issue {
	return beads.Issue{ID: "x-1", Status: "in_progress", Assignee: holder, Metadata: beads.Metadata{
		lease.KeyOwner: holder, lease.KeyUntil: stampAt(claimNow.Add(-15 * time.Minute))}}
}

func optsFor(me string) claimOpts {
	return claimOpts{me: me, ttl: 2 * time.Hour, branch: "feat/x", now: claimNow}
}

// assertHeldBy fails unless the issue is held, assignee and lease owner
// alike, by want.
func assertHeldBy(t *testing.T, m *bdModel, want string) {
	t.Helper()
	if m.issue.Status != "in_progress" || m.issue.Assignee != want || m.issue.Metadata[lease.KeyOwner] != want {
		t.Errorf("issue is status=%s assignee=%q lease owner=%q; want it held by %s on both counts (writes: %v)",
			m.issue.Status, m.issue.Assignee, m.issue.Metadata[lease.KeyOwner], want, m.log)
	}
}

func assertHeldByOther(t *testing.T, err error, want string) {
	t.Helper()
	var held *errHeldByOther
	if !errors.As(err, &held) || held.l.Owner != want {
		t.Fatalf("err = %v, want held-by %s (exit 3)", err, want)
	}
}

// TestTakeover_SecondTakerLosesWhenTheFirstFinishedFirst pins
// would-you-kindly-n63r. Two agents read the same lapsed lease; taker-b
// completes its takeover before taker-c's first write. The unconditional
// reassign let taker-c overwrite it, so both were told "took over" and
// both wrote a note. bd now refuses taker-c at its first write.
func TestTakeover_SecondTakerLosesWhenTheFirstFinishedFirst(t *testing.T) {
	m := &bdModel{issue: lapsedBy("holder-a")}
	m.before = map[int]func(*bdModel){1: func(m *bdModel) {
		// taker-b's whole takeover lands here.
		m.issue.Assignee, m.issue.Status = "taker-b", "in_progress"
		m.setMeta(lease.Stamp("taker-b", claimNow.Add(2*time.Hour), "feat/b"))
	}}
	out, err := claimIssue(context.Background(), m, "x-1", optsFor("taker-c"))
	assertHeldByOther(t, err, "taker-b")
	if out.Action == actionTookOver {
		t.Errorf("outcome says took-over for a takeover that lost: %+v", out)
	}
	assertHeldBy(t, m, "taker-b")
	if len(m.notes) != 0 {
		t.Errorf("a lost takeover must leave no note; got %q", m.notes)
	}
}

// The other interleaving: both takers have released the lapsed holder's
// claim, and taker-b's atomic claim lands before taker-c's.
func TestTakeover_SecondTakerLosesTheAtomicClaim(t *testing.T) {
	m := &bdModel{issue: lapsedBy("holder-a")}
	m.before = map[int]func(*bdModel){2: func(m *bdModel) {
		m.issue.Assignee, m.issue.Status = "taker-b", "in_progress"
		m.setMeta(lease.Stamp("taker-b", claimNow.Add(2*time.Hour), "feat/b"))
	}}
	_, err := claimIssue(context.Background(), m, "x-1", optsFor("taker-c"))
	assertHeldByOther(t, err, "taker-b")
	assertHeldBy(t, m, "taker-b")
	if strings.Join(m.log, " ") != "release-held-by:holder-a claim:taker-c" {
		t.Errorf("writes = %v", m.log)
	}
	if len(m.notes) != 0 {
		t.Errorf("a lost takeover must leave no note; got %q", m.notes)
	}
}

// An uncontended takeover still works, and ends with the taker holding
// the issue on both counts and the note written.
func TestTakeover_UncontendedEndsHeldByTheTaker(t *testing.T) {
	m := &bdModel{issue: lapsedBy("holder-a")}
	out, err := claimIssue(context.Background(), m, "x-1", optsFor("taker-b"))
	if err != nil || out.Action != actionTookOver || out.Previous != "holder-a" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	assertHeldBy(t, m, "taker-b")
	if len(m.notes) != 1 || !strings.Contains(m.notes[0], "holder-a") {
		t.Errorf("notes = %q, want one naming the lapsed holder", m.notes)
	}
}

// The lapsed holder comes back and renews while a takeover is under way.
// Its renewal used to be a bare metadata write: it landed on top of the
// taker's stamp and left the issue assigned to the taker and leased to
// the old holder, which neither heartbeat renews. bd now refuses it.
func TestRenew_LapsedHolderIsRefusedAfterATakeover(t *testing.T) {
	m := &bdModel{issue: lapsedBy("holder-a")}
	m.before = map[int]func(*bdModel){1: func(m *bdModel) {
		m.issue.Assignee, m.issue.Status = "taker-b", "in_progress"
		m.setMeta(lease.Stamp("taker-b", claimNow.Add(2*time.Hour), "feat/b"))
	}}
	out, err := claimIssue(context.Background(), m, "x-1", optsFor("holder-a"))
	assertHeldByOther(t, err, "taker-b")
	if out.Action == actionRenewed {
		t.Errorf("outcome says renewed for a lease someone else now holds: %+v", out)
	}
	assertHeldBy(t, m, "taker-b")
}

// The heartbeat renews through the same path.
func TestRenewOne_RefusedAfterATakeover(t *testing.T) {
	m := &bdModel{issue: lapsedBy("holder-a")}
	m.issue.Assignee = "taker-b"
	m.setMeta(lease.Stamp("taker-b", claimNow.Add(2*time.Hour), "feat/b"))
	err := renewOne(context.Background(), m, "x-1", "holder-a", lease.Stamp("holder-a", claimNow.Add(2*time.Hour), "main"), claimNow, 2*time.Hour)
	assertHeldByOther(t, err, "taker-b")
	assertHeldBy(t, m, "taker-b")
}

// bd refuses --claim for two states that are still the caller's own; a
// renewal there keeps working through the metadata-only write.
func TestRenew_FallsBackWhereBDWillNotClaimMyOwnIssue(t *testing.T) {
	for name, issue := range map[string]beads.Issue{
		"assignee wiped by a late clear": {ID: "x-1", Status: "in_progress", Metadata: beads.Metadata{
			lease.KeyOwner: "holder-a", lease.KeyUntil: stampAt(claimNow.Add(10 * time.Minute))}},
		"hooked": {ID: "x-1", Status: "hooked", Assignee: "holder-a", Metadata: beads.Metadata{
			lease.KeyOwner: "holder-a"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := &bdModel{issue: issue}
			out, err := claimIssue(context.Background(), m, "x-1", optsFor("holder-a"))
			if err != nil || out.Action != actionRenewed {
				t.Fatalf("out=%+v err=%v, want a renewal", out, err)
			}
			if got := m.issue.Metadata[lease.KeyUntil]; got != stampAt(claimNow.Add(2*time.Hour)) {
				t.Errorf("until = %q, want the new expiry", got)
			}
			if strings.Join(m.log, " ") != "claim:holder-a setmeta" {
				t.Errorf("writes = %v, want the refused claim then the metadata-only renewal", m.log)
			}
		})
	}
}

// A holder bd cannot name (in_progress, no assignee) still goes through
// the unconditional reassign, which is now re-read: a caller whose stamp
// was overwritten by a racing writer is told so, and writes no note.
func TestTakeover_UnnamedHolderIsReReadAfterTheReassign(t *testing.T) {
	unnamed := beads.Issue{ID: "x-1", Status: "in_progress", Metadata: beads.Metadata{
		lease.KeyOwner: "holder-a", lease.KeyUntil: stampAt(claimNow.Add(-15 * time.Minute))}}

	m := &bdModel{issue: unnamed}
	if out, err := claimIssue(context.Background(), m, "x-1", optsFor("taker-b")); err != nil || out.Action != actionTookOver {
		t.Fatalf("uncontended: out=%+v err=%v", out, err)
	}
	assertHeldBy(t, m, "taker-b")

	m = &bdModel{issue: unnamed}
	raced := &racingShow{bdModel: m, after: 1, then: func(m *bdModel) {
		m.issue.Assignee = "taker-c"
		m.setMeta(lease.Stamp("taker-c", claimNow.Add(2*time.Hour), "feat/c"))
	}}
	_, err := claimIssue(context.Background(), raced, "x-1", optsFor("taker-b"))
	assertHeldByOther(t, err, "taker-c")
	if len(m.notes) != 0 {
		t.Errorf("a lost takeover must leave no note; got %q", m.notes)
	}
}

// The failure paths of the two-write takeover. In each of them the
// caller must not be told "took over" and must leave no note, and the
// error has to say where the issue was left.

// bd timed out on the release and a re-read shows the lapsed holder
// still has the issue: nothing happened, and the caller is told a retry
// is safe.
func TestTakeover_ReleaseTimedOutWithoutLanding(t *testing.T) {
	m := &bdModel{issue: lapsedBy("holder-a"), fail: map[int]error{1: errBDUpdateTimeout}}
	out, err := claimIssue(context.Background(), m, "x-1", optsFor("taker-b"))
	if err == nil || !errors.Is(err, beads.ErrTimedOut) || !strings.Contains(err.Error(), "retry is safe") {
		t.Fatalf("err = %v, want the timeout with a retry-is-safe hint", err)
	}
	assertNotTakenOver(t, m, out)
	if m.issue.Status != "in_progress" || m.issue.Assignee != "holder-a" {
		t.Errorf("issue is status=%s assignee=%q; a release that did not land leaves it with holder-a", m.issue.Status, m.issue.Assignee)
	}
	if strings.Join(m.log, " ") != "release-held-by:holder-a" {
		t.Errorf("writes = %v, want the release alone", m.log)
	}
}

// The release landed and the claim then failed for a reason that is not
// another agent (bd's database was locked, say). The lapsed holder's
// claim is gone and nobody has the issue. This state did not exist when
// a takeover was one write, so the error has to name it.
func TestTakeover_ClaimFailsAfterTheRelease(t *testing.T) {
	locked := errors.New("bd update x-1: database is locked")
	m := &bdModel{issue: lapsedBy("holder-a"), fail: map[int]error{2: locked}}
	out, err := claimIssue(context.Background(), m, "x-1", optsFor("taker-b"))
	if err == nil || !errors.Is(err, locked) {
		t.Fatalf("err = %v, want bd's own error passed on", err)
	}
	for _, want := range []string{"released x-1 from holder-a", "nobody holds it now", "wyk claim x-1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to contain %q", err, want)
		}
	}
	var held *errHeldByOther
	if errors.As(err, &held) {
		t.Errorf("err = %v reads as held by another agent; nobody holds the issue", err)
	}
	assertNotTakenOver(t, m, out)
	if m.issue.Status != "open" || m.issue.Assignee != "" {
		t.Errorf("issue is status=%s assignee=%q; the model should have left it open and unassigned", m.issue.Status, m.issue.Assignee)
	}
}

// The same, and the re-read that would say whether the claim landed
// fails as well: the caller is sent to look before retrying.
func TestTakeover_ClaimFailsAndSoDoesTheReRead(t *testing.T) {
	m := &bdModel{issue: lapsedBy("holder-a"), fail: map[int]error{2: errBDUpdateTimeout}}
	blind := &failingShow{bdModel: m, from: 1, err: errors.New("bd show x-1: timed out")}
	out, err := claimIssue(context.Background(), blind, "x-1", optsFor("taker-b"))
	if err == nil || !errors.Is(err, beads.ErrTimedOut) {
		t.Fatalf("err = %v, want the claim's own error passed on", err)
	}
	for _, want := range []string{"released from holder-a", "also failed", "check `bd show x-1`"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to contain %q", err, want)
		}
	}
	assertNotTakenOver(t, m, out)
}

// A renewal goes through --claim, and bd will not claim a closed issue
// (checked against bd 1.0.4: "issue not claimable: status closed"). So
// a holder whose issue was closed between its read and its write is
// refused, and the issue stays closed.
func TestRenew_NeverReopensAClosedIssue(t *testing.T) {
	m := &bdModel{issue: beads.Issue{ID: "x-1", Status: "in_progress", Assignee: "holder-a", Metadata: beads.Metadata{
		lease.KeyOwner: "holder-a", lease.KeyUntil: stampAt(claimNow.Add(10 * time.Minute))}}}
	m.before = map[int]func(*bdModel){1: func(m *bdModel) { m.issue.Status = "closed" }}
	out, err := claimIssue(context.Background(), m, "x-1", optsFor("holder-a"))
	if err == nil || out.Action == actionRenewed {
		t.Fatalf("out=%+v err=%v, want the renewal refused", out, err)
	}
	if m.issue.Status != "closed" {
		t.Errorf("status = %s, want the issue left closed", m.issue.Status)
	}
	if strings.Join(m.log, " ") != "claim:holder-a" {
		t.Errorf("writes = %v, want the refused claim and nothing after it", m.log)
	}
}

// assertNotTakenOver fails if a takeover that did not complete reported
// itself as one or left the trail note.
func assertNotTakenOver(t *testing.T, m *bdModel, out claimOutcome) {
	t.Helper()
	if out.Action == actionTookOver {
		t.Errorf("outcome says took-over for a takeover that did not complete: %+v", out)
	}
	if len(m.notes) != 0 {
		t.Errorf("a takeover that did not complete must leave no note; got %q", m.notes)
	}
}

// failingShow makes the caller's Show number from+1 and every later one
// fail: bd too slow or broken to answer the re-read.
type failingShow struct {
	*bdModel
	shows int
	from  int
	err   error
}

func (f *failingShow) Show(ctx context.Context, id string) (beads.Issue, error) {
	f.shows++
	if f.shows > f.from {
		return beads.Issue{}, f.err
	}
	return f.bdModel.Show(ctx, id)
}

// racingShow lets another writer act just before the caller's Show
// number after+1 (the re-read that follows its write).
type racingShow struct {
	*bdModel
	shows int
	after int
	then  func(*bdModel)
}

func (r *racingShow) Show(ctx context.Context, id string) (beads.Issue, error) {
	if r.shows == r.after && r.then != nil {
		r.then(r.bdModel)
	}
	r.shows++
	return r.bdModel.Show(ctx, id)
}
