package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

func TestInboxQuery_IsTheDocumentedString(t *testing.T) {
	// The inbox subcommand and docs/CONTRACT.md must agree on the
	// canonical query string — drift here means the docs lie about
	// what wyk inbox does. The contract (wyk-contract/v3, amended
	// 2026-08-19) pins this exact string; a contract changelog entry
	// is the only license to change it (v2 added the agent-handoff
	// exclusion; the 2026-06-10 v3 amendment added the blocked
	// exclusion; the 2026-08-19 amendment added deferred + hooked,
	// bd 1.0.4's frozen/in-flight statuses, on the same rationale).
	want := `label=src:agent AND NOT label=human AND NOT label=agent-handoff AND status!=closed AND status!=blocked AND status!=deferred AND status!=hooked`
	if inboxQuery != want {
		t.Errorf("inboxQuery drift:\n  want: %q\n  got:  %q", want, inboxQuery)
	}
}

func TestFilterByMaxPriority(t *testing.T) {
	in := []beads.Issue{
		{ID: "a", Priority: 0},
		{ID: "b", Priority: 1},
		{ID: "c", Priority: 2},
		{ID: "d", Priority: 3},
	}
	cases := []struct {
		max  int
		want []string
	}{
		{0, []string{"a"}},
		{1, []string{"a", "b"}},
		{2, []string{"a", "b", "c"}},
		{3, []string{"a", "b", "c", "d"}},
	}
	for _, tc := range cases {
		got := filterByMaxPriority(append([]beads.Issue(nil), in...), tc.max)
		if len(got) != len(tc.want) {
			t.Errorf("max=%d: len=%d, want %d", tc.max, len(got), len(tc.want))
			continue
		}
		for i := range got {
			if got[i].ID != tc.want[i] {
				t.Errorf("max=%d: ids=%v, want %v", tc.max, idsOf(got), tc.want)
				break
			}
		}
	}
}

func idsOf(issues []beads.Issue) []string {
	ids := make([]string, len(issues))
	for i, x := range issues {
		ids[i] = x.ID
	}
	return ids
}

// mixedRepoInbox returns a slice mimicking fetchInbox's
// unsorted, repo-concatenated output so the limitByPriority
// tests can exercise the production sort+truncate against a
// realistic shape.
func mixedRepoInbox() []beads.Issue {
	return []beads.Issue{
		{ID: "r1-c", Priority: 3, Repo: "r1"},
		{ID: "r1-a", Priority: 0, Repo: "r1"},
		{ID: "r1-b", Priority: 2, Repo: "r1"},
		{ID: "r2-y", Priority: 1, Repo: "r2"},
		{ID: "r2-x", Priority: 0, Repo: "r2"},
	}
}

func TestLimitByPriority(t *testing.T) {
	cases := []struct {
		name  string
		limit int
		want  []string // expected order; nil = same as input
	}{
		{"top-3 by priority across repos", 3, []string{"r1-a", "r2-x", "r2-y"}},
		{"top-1 picks lowest priority + lowest ID tiebreak", 1, []string{"r1-a"}},
		{"limit zero empties the result", 0, []string{}},
		{"limit -1 returns input unchanged (no sort)", -1, nil},
		{"limit at len returns input unchanged (no sort)", 5, nil},
		{"limit > len returns input unchanged (no sort)", 99, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := mixedRepoInbox()
			got := limitByPriority(in, tc.limit)
			gotIDs := idsOf(got)
			var want []string
			if tc.want == nil {
				want = idsOf(mixedRepoInbox())
			} else {
				want = tc.want
			}
			if len(gotIDs) != len(want) {
				t.Fatalf("len=%d, want %d (got %v, want %v)", len(gotIDs), len(want), gotIDs, want)
			}
			for i := range want {
				if gotIDs[i] != want[i] {
					t.Errorf("position %d: got %q, want %q (full got=%v, want=%v)", i, gotIDs[i], want[i], gotIDs, want)
				}
			}
		})
	}
}

func TestSplitInboxResults_CollectsAllErrorsAndStampsRepo(t *testing.T) {
	subs := []inboxSub{{name: "a"}, {name: "broken1"}, {name: "c"}, {name: "broken2"}}
	issues := [][]beads.Issue{
		{{ID: "a-1"}},
		nil,
		{{ID: "c-1"}, {ID: "c-2"}},
		nil,
	}
	errs := []error{nil, errors.New("boom1"), nil, errors.New("boom2")}

	all, subErrs := splitInboxResults(subs, issues, errs)
	if len(all) != 3 {
		t.Errorf("expected 3 issues from the healthy repos; got %d", len(all))
	}
	// Every issue must be stamped with its repo for the multi-repo view.
	for _, i := range all {
		if i.Repo == "" {
			t.Errorf("issue %s not stamped with repo", i.ID)
		}
	}
	// BOTH failures must surface — not just the first.
	if len(subErrs) != 2 || subErrs[0].repo != "broken1" || subErrs[1].repo != "broken2" {
		t.Errorf("expected both failures in order; got %+v", subErrs)
	}
}

func TestInboxResult_OmitsErrorsWhenAllHealthy(t *testing.T) {
	b, err := json.Marshal(inboxResult{Issues: []beads.Issue{{ID: "a-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "errors") {
		t.Errorf("clean result should omit the errors key; got %s", b)
	}
	// And it must always carry an issues key (even when empty).
	b2, _ := json.Marshal(inboxResult{Issues: []beads.Issue{}})
	if !strings.Contains(string(b2), `"issues":[]`) {
		t.Errorf("empty result should still render issues:[]; got %s", b2)
	}
}

func TestEmitInboxJSON_EnvelopeShapeWithErrors(t *testing.T) {
	out := captureStdout(t, func() {
		emitInboxJSON(
			[]beads.Issue{{ID: "a-1", Title: "one"}},
			[]subError{{repo: "broken", err: errors.New("timed out")}},
			false,
		)
	})
	var res inboxResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("envelope should parse: %v\n%s", err, out)
	}
	if len(res.Issues) != 1 || res.Issues[0].ID != "a-1" {
		t.Errorf("issues lost: %+v", res.Issues)
	}
	if len(res.Errors) != 1 || res.Errors[0].Repo != "broken" || res.Errors[0].Error != "timed out" {
		t.Errorf("errors array wrong: %+v", res.Errors)
	}
}

func TestEmitInboxJSON_TotalFailureEmitsParseableEnvelope(t *testing.T) {
	// Total failure (nil issues) must still emit issues:[] + errors so
	// an agent gets parseable output instead of nothing.
	out := captureStdout(t, func() {
		emitInboxJSON(nil, []subError{{repo: "a", err: errors.New("x")}}, false)
	})
	if !strings.Contains(out, `"issues": []`) || !strings.Contains(out, `"errors"`) {
		t.Errorf("total-failure envelope should be parseable with issues:[] + errors; got %s", out)
	}
}

func TestSubErrorsToRepoErrors_Converts(t *testing.T) {
	got := subErrorsToRepoErrors([]subError{{repo: "a", err: errors.New("boom")}})
	if len(got) != 1 || got[0].Repo != "a" || got[0].Error != "boom" {
		t.Errorf("conversion wrong: %+v", got)
	}
	// Empty input → empty (non-nil) slice that omitempty still elides.
	if subErrorsToRepoErrors(nil) == nil {
		t.Error("expected a non-nil empty slice for nil input")
	}
}

func TestInbox_TotalFailureIsCountBased(t *testing.T) {
	// The total-vs-partial distinction must be "every queried repo
	// errored", not "zero issues gathered" — a healthy repo that
	// happens to return zero items alongside a failing one is a
	// PARTIAL success (exit 0), matching the activity command. We
	// exercise the classification directly via the count predicate the
	// handler now uses.
	subs := []inboxSub{{name: "healthy-empty"}, {name: "broken"}}
	// healthy returns nothing; broken errors.
	all, subErrs := splitInboxResults(subs,
		[][]beads.Issue{nil, nil},
		[]error{nil, errors.New("boom")})
	if len(all) != 0 {
		t.Fatalf("setup: expected zero gathered issues; got %d", len(all))
	}
	// One sub failed of two → NOT total failure (the old len(all)==0
	// heuristic would have mislabeled this).
	if len(subErrs) == len(subs) {
		t.Errorf("one healthy + one broken must be partial, not total; subErrs=%d subs=%d", len(subErrs), len(subs))
	}
}

func TestInboxSlim_ClearsBodiesKeepsCore(t *testing.T) {
	// Pins the inbox -slim wiring: the applied slimIssues must clear
	// description/notes on the emitted issues while keeping the core
	// metadata (mirrors export's TestSlimDump_AppliesToEveryIssue).
	all := []beads.Issue{
		{ID: "a-1", Title: "t", Status: "open", Priority: 0, Description: "body", Notes: "n"},
		{ID: "a-2", Title: "u", Status: "open", Priority: 2, Description: "body2"},
	}
	slimIssues(all)
	for _, i := range all {
		if i.Description != "" || i.Notes != "" {
			t.Errorf("slim should clear description/notes; got %+v", i)
		}
	}
	if all[0].ID != "a-1" || all[0].Title != "t" || all[0].Status != "open" || all[0].Priority != 0 {
		t.Errorf("slim dropped a core field: %+v", all[0])
	}
}

func pinInboxNow(t *testing.T, at time.Time) {
	t.Helper()
	prev := inboxNow
	inboxNow = func() time.Time { return at }
	t.Cleanup(func() { inboxNow = prev })
}

// The inbox hides an issue whose defer date is still ahead, whatever its
// status, as `bd ready` does, and shows it from that date on
// (would-you-kindly-wea1: ebay-watchlist-watch-3gu, open with
// defer_until 2026-12-29, was listed on 2026-12-17).
func TestSplitInboxResults_HidesIssuesDeferredToLater(t *testing.T) {
	deferUntil := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	subs := []inboxSub{{name: "ebay-watchlist-watch"}}
	rows := func() [][]beads.Issue {
		return [][]beads.Issue{{
			{ID: "3gu", Status: "open", Labels: []string{"src:agent"}, DeferUntil: deferUntil},
			{ID: "now", Status: "open", Labels: []string{"src:agent"}},
		}}
	}

	pinInboxNow(t, time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC))
	got, _ := splitInboxResults(subs, rows(), []error{nil})
	if len(got) != 1 || got[0].ID != "now" {
		t.Fatalf("before the defer date: got %+v, want only the undeferred issue", got)
	}

	pinInboxNow(t, deferUntil.Add(time.Minute))
	got, _ = splitInboxResults(subs, rows(), []error{nil})
	if len(got) != 2 {
		t.Fatalf("after the defer date: got %+v, want both", got)
	}
}

// -json carries the defer date, so a reader can see why an issue that
// matches the query is missing, or when it will appear.
func TestIssueJSON_CarriesDeferUntil(t *testing.T) {
	var i beads.Issue
	if err := json.Unmarshal([]byte(`{"id":"x","status":"open","defer_until":"2026-12-29T00:00:00Z"}`), &i); err != nil {
		t.Fatal(err)
	}
	if !i.DeferUntil.Equal(time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("DeferUntil = %v", i.DeferUntil)
	}
	out, _ := json.Marshal(i)
	if !strings.Contains(string(out), `"defer_until":"2026-12-29T00:00:00Z"`) {
		t.Errorf("marshalled = %s, want defer_until kept", out)
	}
	out, _ = json.Marshal(beads.Issue{ID: "y"})
	if strings.Contains(string(out), "defer_until") {
		t.Errorf("an issue with no defer date should not emit the field: %s", out)
	}
}

type fakeBlockedLister struct {
	ids   map[string]bool
	err   error
	calls int
}

func (f *fakeBlockedLister) BlockedIDs(context.Context) (map[string]bool, error) {
	f.calls++
	return f.ids, f.err
}

// An issue waiting on an open blocker is not inbox work: bd ready leaves
// it out and so does the inbox now, whatever its stored status
// (would-you-kindly-1ifa).
func TestDropBlocked(t *testing.T) {
	free := beads.Issue{ID: "x-free"}
	waiting := beads.Issue{ID: "x-waiting", DependencyCount: 1}
	done := beads.Issue{ID: "x-blocker-closed", DependencyCount: 1} // its blocker is closed: bd does not list it

	f := &fakeBlockedLister{ids: map[string]bool{"x-waiting": true}}
	got := dropBlocked(context.Background(), f, []beads.Issue{free, waiting, done})
	if len(got) != 2 || got[0].ID != "x-free" || got[1].ID != "x-blocker-closed" {
		t.Errorf("got %+v, want x-free and x-blocker-closed", got)
	}

	// No row has a dependency: bd is not asked.
	f = &fakeBlockedLister{ids: map[string]bool{"x-free": true}}
	if got := dropBlocked(context.Background(), f, []beads.Issue{free}); len(got) != 1 || f.calls != 0 {
		t.Errorf("no dependencies: got %d rows, %d bd calls; want 1 and 0", len(got), f.calls)
	}

	// bd cannot say: keep the rows rather than hide work.
	f = &fakeBlockedLister{err: errors.New("boom")}
	if got := dropBlocked(context.Background(), f, []beads.Issue{free, waiting}); len(got) != 2 {
		t.Errorf("bd failed: got %d rows, want both kept", len(got))
	}
}
