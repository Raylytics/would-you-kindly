package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

// This file holds modeDetail: the single-issue reading view, its link cycling, and
// dependency resolution.
//
// Split out of a single 6.7k-line model_test.go (would-you-kindly-380g);
// Go compiles the package identically either way, so this is navigation
// only — no test body was changed in the move.

func TestDetailClose_ConfirmsAndDispatches(t *testing.T) {
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := enterDetailWithMutator(t, s)

	// `a` opens the confirm prompt overlaid on the detail view.
	model, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = model.(Model)
	if m.mode != modeConfirmClose {
		t.Fatalf("`a` in detail should enter modeConfirmClose; got %v", m.mode)
	}
	if m.promptReturn != modeDetail {
		t.Errorf("promptReturn should be modeDetail; got %v", m.promptReturn)
	}
	if cmd != nil || len(s.closed) != 0 {
		t.Error("`a` alone must not dispatch a close")
	}
	// The confirm prompt must render over the detail view, not the list.
	if !strings.Contains(m.View(), "close "+s.issues[0].ID+"?") {
		t.Errorf("detail view should show the close confirm prompt; got:\n%s", m.View())
	}

	// `y` dispatches the close and drops back to the list (the
	// just-closed issue leaves the open view).
	model, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = model.(Model)
	if m.mode != modeList {
		t.Errorf("confirmed close from detail should land in modeList; got %v", m.mode)
	}
	if cmd == nil {
		t.Fatal("confirmed close must return a write command")
	}
	if wm := cmd().(writeMsg); wm.action != "close" || wm.id != s.issues[0].ID {
		t.Errorf("writeMsg action=%q id=%q", wm.action, wm.id)
	}
	if len(s.closed) != 1 || s.closed[0] != s.issues[0].ID {
		t.Errorf("expected Close(%q); got %+v", s.issues[0].ID, s.closed)
	}
}

// markTwoThenOpenThird marks the first two rows, moves to the third and
// opens it, which is how a user ends up in the detail view with marks
// still set in the list behind it.
func markTwoThenOpenThird(t *testing.T, m Model) Model {
	t.Helper()
	for _, k := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune{'v'}},
		{Type: tea.KeyRunes, Runes: []rune{'j'}},
		{Type: tea.KeyRunes, Runes: []rune{'v'}},
		{Type: tea.KeyRunes, Runes: []rune{'j'}},
		{Type: tea.KeyEnter},
	} {
		model, _ := m.Update(k)
		m = model.(Model)
	}
	if len(m.marked) != 2 || m.mode != modeDetail || m.detailIssue.ID != "a-3" {
		t.Fatalf("setup: marks=%d mode=%v detail=%q, want 2 marks and a-3 open", len(m.marked), m.mode, m.detailIssue.ID)
	}
	return m
}

// TestDetailClose_ClosesItsOwnIssueNotTheMarkedRows pins
// would-you-kindly-u0sy: with rows marked in the list, `a` then `y` in
// the detail view asked "close a-3?" and closed the marked a-1 and a-2.
func TestDetailClose_ClosesItsOwnIssueNotTheMarkedRows(t *testing.T) {
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := markTwoThenOpenThird(t, applyMutatorFetched(New(s), s))

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = model.(Model)
	if !strings.Contains(m.View(), "close a-3?") {
		t.Fatalf("the prompt should name the detail issue; got:\n%s", m.View())
	}
	model, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = model.(Model)
	if cmd == nil {
		t.Fatal("confirmed close must return a write command")
	}
	wm, ok := cmd().(writeMsg)
	if !ok || wm.action != "close" || wm.id != "a-3" {
		t.Fatalf("want a single close of a-3; got %#v", wm)
	}
	if len(s.closed) != 1 || s.closed[0] != "a-3" {
		t.Errorf("closed %v, want only the issue the prompt named (a-3)", s.closed)
	}
	if len(m.marked) != 2 {
		t.Errorf("the marks belong to the list and must survive; %d left", len(m.marked))
	}
}

// TestDetailDefer_DefersItsOwnIssueNotTheMarkedRows is the same defect
// on the defer prompt, which beginDeferDetail documents as single-target.
func TestDetailDefer_DefersItsOwnIssueNotTheMarkedRows(t *testing.T) {
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := markTwoThenOpenThird(t, applyMutatorFetched(New(s), s))

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	m = model.(Model)
	for _, r := range "+1d" {
		model, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = model.(Model)
	}
	model, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = model.(Model)
	if cmd == nil {
		t.Fatal("enter with a value should dispatch SetDefer")
	}
	wm, ok := cmd().(writeMsg)
	if !ok || wm.action != "defer" || wm.id != "a-3" {
		t.Fatalf("want a single defer of a-3; got %#v", wm)
	}
	if len(s.deferred) != 1 || s.deferred[0] != (labelOp{"a-3", "+1d"}) {
		t.Errorf("deferred %+v, want only a-3", s.deferred)
	}
	if len(m.marked) != 2 {
		t.Errorf("the marks belong to the list and must survive; %d left", len(m.marked))
	}
}

func TestDetailClose_CancelReturnsToDetail(t *testing.T) {
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := enterDetailWithMutator(t, s)

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = model.(Model)
	// Any non-y key cancels — and we land back in detail, not the list.
	model, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = model.(Model)
	if m.mode != modeDetail {
		t.Errorf("cancelling a detail-opened close should return to detail; got %v", m.mode)
	}
	if m.promptReturn != modeList {
		t.Errorf("promptReturn should reset to modeList after cancel; got %v", m.promptReturn)
	}
	if len(s.closed) != 0 {
		t.Errorf("cancel must not close; got %+v", s.closed)
	}
}

func TestDetailClose_ReopensWhenClosed(t *testing.T) {
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := enterDetailWithMutator(t, s)
	// Simulate viewing a closed issue's detail (reachable via show-closed).
	m.detailIssue.Status = "closed"

	model, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = model.(Model)
	if m.mode != modeDetail {
		t.Errorf("reopen is immediate — mode should stay modeDetail; got %v", m.mode)
	}
	if m.detailIssue.Status != "open" {
		t.Errorf("reopen should optimistically flip status to open; got %q", m.detailIssue.Status)
	}
	if cmd == nil {
		t.Fatal("`a` on a closed issue should dispatch a reopen")
	}
	if wm := cmd().(writeMsg); wm.action != "reopen" || wm.id != s.issues[0].ID {
		t.Errorf("writeMsg action=%q id=%q, want reopen", wm.action, wm.id)
	}
	if len(s.reopened) != 1 || s.reopened[0] != s.issues[0].ID {
		t.Errorf("expected Reopen(%q); got %+v", s.issues[0].ID, s.reopened)
	}
}

func TestDetailDefer_DispatchesAndReturnsToDetail(t *testing.T) {
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := enterDetailWithMutator(t, s)

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	m = model.(Model)
	if m.mode != modeDefer || m.promptReturn != modeDetail {
		t.Fatalf("`d` in detail should enter modeDefer with promptReturn=detail; got mode=%v ret=%v", m.mode, m.promptReturn)
	}
	if m.pendingTarget.ID != s.issues[0].ID {
		t.Errorf("defer should target the detail issue; got %q", m.pendingTarget.ID)
	}
	for _, r := range "+1d" {
		model, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = model.(Model)
	}
	model, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = model.(Model)
	if m.mode != modeDetail {
		t.Errorf("defer from detail should return to detail; got %v", m.mode)
	}
	if cmd == nil {
		t.Fatal("enter with a value should dispatch SetDefer")
	}
	if wm := cmd().(writeMsg); wm.action != "defer" || wm.id != s.issues[0].ID {
		t.Errorf("writeMsg action=%q id=%q", wm.action, wm.id)
	}
	if len(s.deferred) != 1 || s.deferred[0] != (labelOp{s.issues[0].ID, "+1d"}) {
		t.Errorf("SetDefer not dispatched correctly; got %+v", s.deferred)
	}
}

func TestDetailNote_DispatchesAppendsAndReturnsToDetail(t *testing.T) {
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := enterDetailWithMutator(t, s)

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = model.(Model)
	if m.mode != modeNote || m.promptReturn != modeDetail {
		t.Fatalf("`n` in detail should enter modeNote with promptReturn=detail; got mode=%v ret=%v", m.mode, m.promptReturn)
	}
	// The textarea overlay renders over the detail view (not the list).
	if !strings.Contains(m.View(), "ctrl+s save") {
		t.Errorf("detail note overlay should render the textarea hint; got:\n%s", m.View())
	}
	m.noteArea.SetValue("verified on staging")
	model, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	m = model.(Model)
	if m.mode != modeDetail {
		t.Errorf("note from detail should return to detail; got %v", m.mode)
	}
	if cmd == nil {
		t.Fatal("ctrl+s with a note should dispatch a write")
	}
	if wm := cmd().(writeMsg); wm.action != "note" || wm.id != s.issues[0].ID {
		t.Errorf("writeMsg action=%q id=%q", wm.action, wm.id)
	}
	// Optimistic append so the new note shows without re-opening the row.
	if !strings.Contains(m.detailIssue.Notes, "verified on staging") {
		t.Errorf("note should be optimistically appended to the detail body; Notes=%q", m.detailIssue.Notes)
	}
}

func TestDetailReopen_FailureRollsBackOptimisticStatus(t *testing.T) {
	// A failed reopen must restore Status="closed" so the detail body
	// doesn't contradict the error banner (which would otherwise show
	// an "open" issue with an "a: close" footer).
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}, reopenErr: errors.New("boom")}
	m := enterDetailWithMutator(t, s)
	m.detailIssue.Status = "closed"

	model, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = model.(Model)
	if m.detailIssue.Status != "open" {
		t.Fatalf("setup: reopen should optimistically flip to open; got %q", m.detailIssue.Status)
	}
	// Feed the real (failing) writeMsg back through Update.
	model, _ = m.Update(cmd().(writeMsg))
	m = model.(Model)
	if m.detailIssue.Status != "closed" {
		t.Errorf("failed reopen should roll the detail status back to closed; got %q", m.detailIssue.Status)
	}
	if !strings.Contains(m.status, "failed") {
		t.Errorf("failed reopen should surface a failure banner; got %q", m.status)
	}
}

func TestDetailNote_FailureRollsBackOptimisticAppend(t *testing.T) {
	// A failed note must strip the optimistically-appended body text
	// so the detail view doesn't show a phantom note.
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}, noteErr: errors.New("boom")}
	m := enterDetailWithMutator(t, s)

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = model.(Model)
	m.noteArea.SetValue("phantom note")
	model, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	m = model.(Model)
	if !strings.Contains(m.detailIssue.Notes, "phantom note") {
		t.Fatalf("setup: note should be optimistically appended; Notes=%q", m.detailIssue.Notes)
	}
	// Feed the real (failing) writeMsg back through Update.
	model, _ = m.Update(cmd().(writeMsg))
	m = model.(Model)
	if strings.Contains(m.detailIssue.Notes, "phantom note") {
		t.Errorf("failed note should roll the optimistic append back out; Notes=%q", m.detailIssue.Notes)
	}
	if !strings.Contains(m.status, "failed") {
		t.Errorf("failed note should surface a failure banner; got %q", m.status)
	}
	// The banner has to be on screen, not only in the model: the detail
	// view once never painted it (would-you-kindly-n6a4).
	if view := m.View(); !strings.Contains(view, "failed") {
		t.Errorf("the detail view should paint the failure banner; view:\n%s", view)
	}
}

func TestDetailView_PaintsStatusWithoutGrowing(t *testing.T) {
	s := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := enterDetailWithMutator(t, s)
	model, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = model.(Model)
	plain := strings.Count(m.View(), "\n")

	m.setStatus("deferred a-1 until tomorrow")
	view := m.View()
	if !strings.Contains(view, "deferred a-1 until tomorrow") {
		t.Fatalf("status banner not painted in the detail view:\n%s", view)
	}
	if got := strings.Count(view, "\n"); got != plain {
		t.Errorf("view is %d lines with a banner, %d without: the body should give up a row", got, plain)
	}

	// The next keypress clears it, as in the list.
	model, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = model.(Model)
	if m.status != "" || strings.Contains(m.View(), "deferred a-1") {
		t.Errorf("a detail keypress should clear the banner; status=%q", m.status)
	}
}

func TestDetailMsg_FailedFetchIsShown(t *testing.T) {
	src := &stubSource{issues: sampleIssues()}
	m := applyFetched(New(src), src)
	m.mode = modeDetail
	m.detailIssue = beads.Issue{ID: "a-1", Title: "t"}

	// A failure for some other issue (the user moved on) is ignored.
	model, _ := m.Update(detailMsg{id: "a-2", err: errors.New("bd show timed out")})
	m = model.(Model)
	if m.status != "" {
		t.Errorf("a failed fetch for another issue must not raise a banner; got %q", m.status)
	}

	model, _ = m.Update(detailMsg{id: "a-1", err: errors.New("bd show timed out")})
	m = model.(Model)
	if view := m.View(); !strings.Contains(view, "could not load the full issue") || !strings.Contains(view, "bd show timed out") {
		t.Errorf("a failed fetch for the issue on screen should be shown; view:\n%s", view)
	}
	if m.detailIssue.ID != "a-1" {
		t.Error("a failed fetch must leave the issue on screen in place")
	}

	// The error text can carry bd's output: no escape sequence may reach
	// the banner, which the list's chrome renders as it is.
	model, _ = m.Update(detailMsg{id: "a-1", err: errors.New("bad \x1b[31mred\x1b]0;title\x07 output")})
	m = model.(Model)
	if strings.ContainsAny(m.status, "\x1b\x07") {
		t.Errorf("status carries raw control bytes: %q", m.status)
	}
}

func TestDetailWrites_ReadOnlyWithoutMutator(t *testing.T) {
	// A plain Source (no Mutator) must refuse the detail write keys
	// with a status hint and stay in detail.
	src := &stubSource{issues: sampleIssues()}
	m := applyFetched(New(src), src)
	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = model.(Model)
	if m.mode != modeDetail {
		t.Fatalf("setup: expected modeDetail, got %v", m.mode)
	}
	for _, r := range []rune{'a', 'd', 'n'} {
		model, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = model.(Model)
		if m.mode != modeDetail {
			t.Errorf("%q without a mutator should stay in detail; got %v", string(r), m.mode)
		}
		if !strings.Contains(m.status, "read-only") {
			t.Errorf("%q without a mutator should set a read-only hint; got %q", string(r), m.status)
		}
	}
}

func TestDetailView_RendersNotesWhenPresent(t *testing.T) {
	// viewDetail should show a "notes" section when Notes is set,
	// hide it when Notes is empty. The detailIssue field (populated
	// via the Detail dispatch) is the source of truth.
	src := &stubSource{issues: sampleIssues()}
	m := applyFetched(New(src), src)
	m.mode = modeDetail
	m.detailIssue = beads.Issue{
		ID:          "would-you-kindly-42",
		Title:       "do the thing",
		Description: "the description",
		Status:      "open",
		Notes:       "first note\nsecond note",
	}
	out := m.View()
	if !strings.Contains(out, "comments") {
		t.Errorf("detail view should render the 'comments' label when Notes is set; got:\n%s", out)
	}
	if !strings.Contains(out, "second note") {
		t.Errorf("detail view should include the notes content; got:\n%s", out)
	}

	m.detailIssue.Notes = ""
	out = m.View()
	// Lowercase the haystack to avoid the "n note" key hint matching.
	lower := strings.ToLower(out)
	if strings.Contains(lower, "\nnotes\n") {
		t.Errorf("detail view should NOT render notes section when Notes is empty; got:\n%s", out)
	}
}

func TestDetailBody_WrapsLongDescription(t *testing.T) {
	// Long single-line description must wrap to the viewport
	// width — without this, the detail view spills horizontally
	// off the right edge and the body is unreadable.
	long := strings.Repeat("word ", 30) // ~150 chars, well past 40-col wrap
	i := beads.Issue{Description: long}
	out, _ := detailBody(i, 40, nil, nil, false, false, -1)
	// Each rendered line must be ≤ 40 cells. lipgloss may emit
	// ANSI; strip the test of ANSI by checking each line as-is
	// since this body has no foreground styles applied to its
	// body content.
	for _, line := range strings.Split(out, "\n") {
		if w := lipgloss.Width(line); w > 40 {
			t.Errorf("line wider than 40 cells (%d): %q", w, line)
		}
	}
}

func TestDetailView_YankCopiesDescriptionAndNotes(t *testing.T) {
	src := &stubSource{issues: []beads.Issue{
		{ID: "a-1", Title: "rotate", Description: "step one\nstep two", Notes: "first note"},
	}}
	m := applyFetched(New(src), src)
	m.mode = modeDetail
	m.detailIssue = m.visible[0]

	var copied string
	orig := clipboardCopy
	clipboardCopy = func(s string) error { copied = s; return nil }
	t.Cleanup(func() { clipboardCopy = orig })

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = model.(Model)
	want := "step one\nstep two\n\nfirst note"
	if copied != want {
		t.Errorf("y in detail mode copied %q, want %q", copied, want)
	}
	if !strings.Contains(m.status, "copied a-1 instructions") {
		t.Errorf("status should announce the copy; got %q", m.status)
	}
}

func TestDetailView_YankEmptyBodyNoOp(t *testing.T) {
	src := &stubSource{issues: []beads.Issue{
		{ID: "a-1", Title: "stub", Description: "", Notes: ""},
	}}
	m := applyFetched(New(src), src)
	m.mode = modeDetail
	m.detailIssue = m.visible[0]

	called := false
	orig := clipboardCopy
	clipboardCopy = func(s string) error { called = true; return nil }
	t.Cleanup(func() { clipboardCopy = orig })

	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = model.(Model)
	if called {
		t.Error("empty body must not touch the clipboard")
	}
	if !strings.Contains(m.status, "nothing to copy") {
		t.Errorf("status should explain the no-op; got %q", m.status)
	}
}

func TestDetailBody_WidthZeroSkipsWrap(t *testing.T) {
	// Pre-WindowSizeMsg the viewport width is zero; the body
	// should still render (without wrap) so the first paint
	// shows something legible. The next paint with a real width
	// re-wraps correctly.
	i := beads.Issue{Description: "a very long line that should not be touched here"}
	out, _ := detailBody(i, 0, nil, nil, false, false, -1)
	if !strings.Contains(out, "a very long line that should not be touched here") {
		t.Errorf("width=0 should pass body through verbatim; got %q", out)
	}
}

func TestDetailBody_RendersDependencySections(t *testing.T) {
	// Both directions populated: each section renders its header plus
	// one `ID — title (status)` row per edge.
	i := beads.Issue{ID: "a-1", Description: "root"}
	deps := []beads.Issue{{ID: "a-2", Title: "needs this", Status: "open"}}
	dependents := []beads.Issue{{ID: "a-3", Title: "blocks that", Status: "in_progress"}}
	out, _ := detailBody(i, 80, deps, dependents, false, false, -1)
	for _, want := range []string{
		"dependencies", "a-2 — needs this (open)",
		"dependents", "a-3 — blocks that (in_progress)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("detail body missing %q; got:\n%s", want, out)
		}
	}
}

func TestDetailBody_EmptySectionsCollapse(t *testing.T) {
	// Zero rows and no error → the section (and its header) is omitted
	// entirely so the body doesn't sprout empty "dependencies" labels.
	i := beads.Issue{ID: "a-1", Description: "lonely"}
	out, _ := detailBody(i, 80, nil, nil, false, false, -1)
	if strings.Contains(out, "dependencies") || strings.Contains(out, "dependents") {
		t.Errorf("empty dep sections should collapse; got:\n%s", out)
	}
}

func TestDetailBody_FailedLookupShowsUnavailable(t *testing.T) {
	// A failed fetch renders the header plus a single unavailable
	// line so the body still flows (and the user knows it's an error,
	// not a genuinely empty set).
	i := beads.Issue{ID: "a-1", Description: "boom"}
	out, _ := detailBody(i, 80, nil, nil, true, true, -1)
	for _, want := range []string{
		"dependencies", "(deps unavailable)",
		"dependents", "(dependents unavailable)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("detail body missing %q on failed lookup; got:\n%s", want, out)
		}
	}
}

func TestResolveDetailDeps_NilWhenAlreadyCached(t *testing.T) {
	// Re-opening an issue whose both directions are already cached
	// must not re-shell `bd dep list` — resolveDetailDeps returns nil.
	src := &stubDepSource{
		stubSource: stubSource{issues: []beads.Issue{{ID: "a-1"}}},
		edges:      map[string][]string{"a-1": {"a-2"}},
	}
	m := New(src)
	m.depCache["a-1"] = nil
	m.dependentCache["a-1"] = nil
	if cmd := m.resolveDetailDeps(beads.Issue{ID: "a-1"}); cmd != nil {
		t.Error("both directions cached → resolveDetailDeps should return nil")
	}
}

func TestResolveDetailDeps_FetchesAndCaches(t *testing.T) {
	// Opening a fresh issue resolves both directions via the
	// DepLister and merges them into the per-ID caches.
	src := &stubDepSource{
		stubSource: stubSource{issues: []beads.Issue{{ID: "a-1"}, {ID: "a-2"}}},
		edges:      map[string][]string{"a-1": {"a-2"}},
	}
	m := New(src)
	cmd := m.resolveDetailDeps(beads.Issue{ID: "a-1"})
	if cmd == nil {
		t.Fatal("uncached issue should produce a resolve Cmd")
	}
	msg := cmd()
	model, _ := m.Update(msg)
	m = model.(Model)
	// Forward: a-1 depends on a-2.
	if got := m.depCache["a-1"]; len(got) != 1 || got[0].ID != "a-2" {
		t.Errorf("depCache[a-1] = %+v, want [a-2]", got)
	}
	// Reverse: a-2 is a dependent of a-1, so a-1's dependents... the
	// stub inverts edges, so a-1's dependents are nodes that depend on
	// a-1 (none here → empty, but cached so it won't re-fetch).
	if _, ok := m.dependentCache["a-1"]; !ok {
		t.Error("dependentCache[a-1] should be populated after resolve")
	}
}

func TestPatchDepCacheStatus_OnCloseMutation(t *testing.T) {
	// Closing an issue must update its cached (status) wherever it
	// appears as a dependency/dependent row, so re-opening a related
	// issue's detail shows "closed", not the stale "open". Covers the
	// case refreshDepCachesFromList can't: a closed issue leaves the
	// open-only list, so only the explicit patch corrects it.
	src := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := applyMutatorFetched(New(src), src)
	// Seed caches: issue a-1 depends on b-2 (open); b-2 is a dependent
	// of a-3. Both cached rows mention b-2 with the now-stale status.
	m.depCache["a-1"] = []beads.Issue{{ID: "b-2", Title: "blocker", Status: "open"}}
	m.dependentCache["a-3"] = []beads.Issue{{ID: "b-2", Title: "blocker", Status: "open"}}

	model, _ := m.Update(writeMsg{action: "close", id: "b-2"})
	m = model.(Model)

	if got := m.depCache["a-1"][0].Status; got != "closed" {
		t.Errorf("depCache row for b-2 = %q, want closed", got)
	}
	if got := m.dependentCache["a-3"][0].Status; got != "closed" {
		t.Errorf("dependentCache row for b-2 = %q, want closed", got)
	}
}

func TestPatchDepCacheStatus_NonStatusActionNoOp(t *testing.T) {
	// A non-status mutation (e.g. note) must NOT touch cached dep
	// statuses — statusForAction returns false for it.
	src := &stubMutator{stubSource: stubSource{issues: sampleIssues()}}
	m := applyMutatorFetched(New(src), src)
	m.depCache["a-1"] = []beads.Issue{{ID: "b-2", Status: "open"}}

	model, _ := m.Update(writeMsg{action: "note", id: "b-2"})
	m = model.(Model)
	if got := m.depCache["a-1"][0].Status; got != "open" {
		t.Errorf("a non-status mutation should leave the cached status alone; got %q", got)
	}
}

func TestDetailMsg_PreservesBlockedByHumanBadge(t *testing.T) {
	// Regression: opening a HUMAN-BLOCK issue then having the Detail
	// (bd show) enrichment land must NOT flip the badge to AGENT. The
	// enriched issue from bd show has no BlockedByHuman (that flag is
	// computed only in Fetch's dep-scan), so the handler must carry it
	// forward from the opened row.
	src := &stubSource{issues: sampleIssues()}
	m := applyFetched(New(src), src)
	m.mode = modeDetail
	m.detailIssue = beads.Issue{ID: "a-1", Title: "t", Labels: []string{"src:agent"}, BlockedByHuman: true}

	// Enriched issue (same ID, fuller body) WITHOUT BlockedByHuman.
	enriched := beads.Issue{ID: "a-1", Title: "t", Description: "full body", Labels: []string{"src:agent"}}
	model, _ := m.Update(detailMsg{issue: enriched})
	m = model.(Model)

	if !m.detailIssue.BlockedByHuman {
		t.Error("BlockedByHuman must survive Detail enrichment so the badge stays HUMAN-BLOCK")
	}
	if m.detailIssue.Description != "full body" {
		t.Error("the enriched body should still be adopted")
	}
	// And the badge itself must render HUMAN-BLOCK, not AGENT.
	if got := responsibilityBadgeFor(m.detailIssue, m.me); !strings.Contains(got, "WAITING-ON-HUMAN") {
		t.Errorf("badge should be WAITING-ON-HUMAN; got %q", got)
	}
}

func TestDetailLinks_FlattensDepsThenDependents(t *testing.T) {
	m := detailWithLinks(t)
	links := m.detailLinks()
	got := []string{}
	for _, l := range links {
		got = append(got, l.ID)
	}
	want := []string{"a-2", "a-3", "a-9"}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("detailLinks = %v, want %v", got, want)
	}
}

func TestCycleDetailLink_TabSelectsThenWraps(t *testing.T) {
	m := detailWithLinks(t)
	if m.detailLinkIdx != -1 {
		t.Fatalf("fresh detail should have no link selected; got %d", m.detailLinkIdx)
	}
	tab := func(mm Model) Model { model, _ := mm.Update(tea.KeyMsg{Type: tea.KeyTab}); return model.(Model) }
	m = tab(m)
	if m.detailLinkIdx != 0 {
		t.Errorf("first Tab should select link 0; got %d", m.detailLinkIdx)
	}
	m = tab(m)
	m = tab(m)
	if m.detailLinkIdx != 2 {
		t.Errorf("three Tabs should land on link 2; got %d", m.detailLinkIdx)
	}
	m = tab(m)
	if m.detailLinkIdx != 0 {
		t.Errorf("Tab past the end should wrap to 0; got %d", m.detailLinkIdx)
	}
}

func TestCycleDetailLink_ShiftTabFromNoneSelectsLast(t *testing.T) {
	m := detailWithLinks(t)
	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	m = model.(Model)
	if m.detailLinkIdx != 2 {
		t.Errorf("Shift+Tab from no-selection should land on the last link; got %d", m.detailLinkIdx)
	}
}

func TestDetailBack_PopsStackThenReturnsToList(t *testing.T) {
	m := detailWithLinks(t)
	// Simulate having drilled a-1 -> a-3.
	m.detailStack = []beads.Issue{{ID: "a-1", Title: "root"}}
	m.detailIssue = beads.Issue{ID: "a-3"}
	// First Esc pops back to a-1, still in detail mode.
	model, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = model.(Model)
	if m.detailIssue.ID != "a-1" || len(m.detailStack) != 0 || m.mode != modeDetail {
		t.Fatalf("first Esc should pop to a-1 in detail mode; got issue=%q stack=%d mode=%v", m.detailIssue.ID, len(m.detailStack), m.mode)
	}
	// Second Esc (empty stack) leaves to the list.
	model, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = model.(Model)
	if m.mode != modeList {
		t.Errorf("Esc with empty stack should return to the list; mode=%v", m.mode)
	}
}

func TestCycleDetailLink_ScrollsOffScreenLinkIntoView(t *testing.T) {
	// A short viewport with many links: Tabbing down to a link below
	// the fold must advance YOffset to bring it on screen. Pins the
	// ensureDetailLinkVisible scroll math (the one piece of new arith).
	src := &stubSource{issues: sampleIssues()}
	m := applyFetched(New(src), src)
	m.mode = modeDetail
	m.detailIssue = beads.Issue{ID: "a-1", Title: "root", Description: "body"}
	// 30 dependency links; a 6-row viewport so most are below the fold.
	deps := make([]beads.Issue, 30)
	for i := range deps {
		deps[i] = beads.Issue{ID: fmt.Sprintf("a-%02d", i), Title: "dep", Status: "open"}
	}
	m.depCache["a-1"] = deps
	m.detailVP.Width = 80
	m.detailVP.Height = 6
	m.detailVP.SetContent(m.renderDetailBody(m.detailIssue))
	m.detailVP.GotoTop()

	// Tab to the last link (index 29) — far below the fold.
	for i := 0; i < 30; i++ {
		model, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
		m = model.(Model)
	}
	if m.detailLinkIdx != 29 {
		t.Fatalf("expected to land on link 29; got %d", m.detailLinkIdx)
	}
	if m.detailVP.YOffset == 0 {
		t.Errorf("cycling to an off-screen link should have scrolled the viewport; YOffset still 0")
	}
	// The selected line must now be within the visible window.
	_, selLine := m.renderDetailBodyWithLine(m.detailIssue)
	if selLine < m.detailVP.YOffset || selLine >= m.detailVP.YOffset+m.detailVP.Height {
		t.Errorf("selected line %d not in view [%d,%d)", selLine, m.detailVP.YOffset, m.detailVP.YOffset+m.detailVP.Height)
	}
}

func TestDetailBack_ReEnrichesPoppedParent(t *testing.T) {
	// Regression for the slim-parent race: drilling in can push a
	// not-yet-enriched parent (Enter before its detailMsg landed). On
	// pop we must re-dispatch Detail() so its notes come back rather
	// than stranding a body-less parent.
	src := &stubDetailSource{stubSource: stubSource{issues: sampleIssues()}}
	mm := New(src)
	mm.mode = modeDetail
	mm.detailStack = []beads.Issue{{ID: "a-1", Title: "parent"}} // slim (no notes)
	mm.detailIssue = beads.Issue{ID: "a-3"}

	model, cmd := mm.Update(tea.KeyMsg{Type: tea.KeyEsc})
	mm = model.(Model)
	if mm.detailIssue.ID != "a-1" {
		t.Fatalf("pop should restore a-1; got %q", mm.detailIssue.ID)
	}
	if cmd == nil {
		t.Fatal("pop should dispatch a re-enrich Detail() cmd for the restored parent")
	}
	// Run the cmd; it must produce a detailMsg for a-1 (enriched).
	msg := cmd()
	dm, ok := msg.(detailMsg)
	if !ok {
		t.Fatalf("expected a detailMsg from the pop cmd; got %T", msg)
	}
	if dm.issue.ID != "a-1" || dm.issue.Notes != "enriched" {
		t.Errorf("pop should re-enrich a-1; got id=%q notes=%q", dm.issue.ID, dm.issue.Notes)
	}
}

// bd's structured sections render as their own labelled blocks after
// the runbook, and collapse when empty (would-you-kindly-p00h.2).
func TestDetailBody_RendersAcceptanceCriteriaAndDesign(t *testing.T) {
	i := beads.Issue{Description: "do it", AcceptanceCriteria: "it is done when X", Design: "built with Y", Notes: "a note"}
	out, _ := detailBody(i, 80, nil, nil, false, false, -1)
	for _, want := range []string{"acceptance criteria", "it is done when X", "design", "built with Y", "comments", "a note"} {
		if !strings.Contains(out, want) {
			t.Errorf("detail body missing %q:\n%s", want, out)
		}
	}
	// Order: runbook, acceptance, design, notes.
	runbook, accept := strings.Index(out, "do it"), strings.Index(out, "it is done when X")
	design, notes := strings.Index(out, "built with Y"), strings.Index(out, "a note")
	if runbook > accept || accept > design || design > notes {
		t.Errorf("sections out of order (runbook %d, acceptance %d, design %d, notes %d):\n%s", runbook, accept, design, notes, out)
	}

	bare, _ := detailBody(beads.Issue{Description: "do it"}, 80, nil, nil, false, false, -1)
	for _, absent := range []string{"acceptance criteria", "design"} {
		if strings.Contains(bare, absent) {
			t.Errorf("empty %q section should collapse:\n%s", absent, bare)
		}
	}
}

func TestDetailFactLines(t *testing.T) {
	now := time.Now()
	open := beads.Issue{ID: "a-1.2", Parent: "a-1", StartedAt: now.Add(-3 * time.Hour), CommentCount: 2}
	got := detailFactLines(open)
	if len(got) != 2 || got[0].label != "parent" || got[0].text != "a-1" {
		t.Fatalf("open issue facts = %+v, want parent then activity", got)
	}
	if !strings.Contains(got[1].text, "started 3h ago") || !strings.Contains(got[1].text, "2 comments") {
		t.Errorf("activity line = %q", got[1].text)
	}

	closed := beads.Issue{ID: "a-2", Status: "closed", ClosedAt: now.Add(-48 * time.Hour), CloseReason: "shipped in v1", CommentCount: 1}
	got = detailFactLines(closed)
	if len(got) != 2 {
		t.Fatalf("closed issue facts = %+v, want activity then closed", got)
	}
	if got[0].text != "1 comment" {
		t.Errorf("singular comment line = %q", got[0].text)
	}
	if got[1].label != "closed" || !strings.Contains(got[1].text, "2d ago") || !strings.Contains(got[1].text, "shipped in v1") {
		t.Errorf("closed line = %+v", got[1])
	}

	// A close reason on an issue that is not closed (bd keeps the old
	// reason after a reopen) is not shown as a closure.
	if got := detailFactLines(beads.Issue{Status: "open", CloseReason: "stale"}); len(got) != 0 {
		t.Errorf("open issue with a stale close reason should show no facts, got %+v", got)
	}
	if got := detailFactLines(beads.Issue{ID: "leaf"}); len(got) != 0 {
		t.Errorf("a bare issue should add no lines, got %+v", got)
	}
}

// The header lines reach the rendered view, and a hostile value is
// sanitized like every other field.
func TestDetailView_RendersFactLines(t *testing.T) {
	src := &stubSource{issues: sampleIssues()}
	m := applyFetched(New(src), src)
	m.mode = modeDetail
	m.detailIssue = beads.Issue{
		ID: "a-9.1", Title: "child", Status: "closed", Parent: "a-9",
		ClosedAt: time.Now().Add(-time.Hour), CloseReason: "done\x1b[2Jreason",
	}
	out := m.View()
	for _, want := range []string{"parent: ", "a-9", "closed: ", "1h ago", "done", "reason"} {
		if !strings.Contains(out, want) {
			t.Errorf("detail view missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[2J") {
		t.Error("close reason escape sequence reached the screen")
	}
}

// The fact lines grow the header, so the viewport must shrink to match:
// a view taller than the terminal makes bubbletea drop the TOP lines,
// i.e. the badge and title (roborev review of b762ab4).
func TestDetailView_HeightStaysWithinTerminal(t *testing.T) {
	now := time.Now()
	cases := map[string]beads.Issue{
		"closed child with facts": {
			ID: "a-9.1", Title: "child", Status: "closed", Parent: "a-9",
			Labels:    []string{"human", "src:agent"},
			StartedAt: now.Add(-5 * time.Hour), CommentCount: 3,
			ClosedAt: now.Add(-time.Hour), CloseReason: "done",
			Description: strings.Repeat("line\n", 40),
		},
		// An in_progress row with an assignee carries an inferred lease,
		// which adds a `lease:` line (roborev review of 6f0fd37).
		"claimed child with facts": {
			ID: "a-9.2", Title: "claimed", Status: "in_progress", Parent: "a-9",
			Assignee: "claude-abc12345", UpdatedAt: now, StartedAt: now.Add(-time.Hour),
			Labels:       []string{"src:agent"},
			CommentCount: 2,
			Description:  strings.Repeat("line\n", 40),
		},
	}
	for name, issue := range cases {
		t.Run(name, func(t *testing.T) {
			src := &stubSource{issues: sampleIssues()}
			m := applyFetched(New(src), src)
			model, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
			m = model.(Model)
			m.mode = modeDetail
			m.detailIssue = issue
			(&m).syncDetailViewport()
			out := m.View()
			if h := lipgloss.Height(out); h > 20 {
				t.Errorf("detail view is %d lines tall on a 20-line terminal:\n%s", h, out)
			}
			for _, want := range []string{issue.Title, "parent: "} {
				if !strings.Contains(out, want) {
					t.Errorf("detail view missing %q:\n%s", want, out)
				}
			}
			if issue.Status == "in_progress" && !strings.Contains(out, "claimed by: ") {
				t.Errorf("claimed issue should show who claimed it:\n%s", out)
			}
		})
	}
}

// bd's comment thread renders under "comments", after the notes, oldest
// first so the newest reads last, each under its author and age
// (would-you-kindly-4hgm: BasicDo's relayed completion notes are bd
// comments, and the detail view did not show them).
func TestDetailBody_RendersCommentThreadNewestLast(t *testing.T) {
	now := time.Now()
	i := beads.Issue{
		Description: "the runbook",
		Notes:       "a note from c",
		Comments: []beads.Comment{
			{Author: "basicdo", Text: "[basicdo:completion-note task=t1] newer", CreatedAt: now.Add(-time.Hour)},
			{Author: "Evan J Ray", Text: "older", CreatedAt: now.Add(-48 * time.Hour)},
			{Author: "nobody", Text: "   ", CreatedAt: now},
		},
	}
	out, _ := detailBody(i, 0, nil, nil, false, false, -1)
	if strings.Count(out, "comments") != 1 {
		t.Fatalf("want one comments section holding notes and thread; got:\n%s", out)
	}
	note, older, newer := strings.Index(out, "a note from c"), strings.Index(out, "older"), strings.Index(out, "newer")
	if note < 0 || older < 0 || newer < 0 || note >= older || older >= newer {
		t.Fatalf("want notes, then the thread oldest first; got:\n%s", out)
	}
	for _, by := range []string{"Evan J Ray · " + relTime(now.Add(-48*time.Hour)), "basicdo · " + relTime(now.Add(-time.Hour))} {
		if !strings.Contains(out, by) {
			t.Errorf("missing byline %q; got:\n%s", by, out)
		}
	}
	if strings.Contains(out, "nobody") {
		t.Errorf("a blank comment should not render; got:\n%s", out)
	}
}

func TestDetailBody_CommentsWithoutNotesStillRender(t *testing.T) {
	i := beads.Issue{Comments: []beads.Comment{{Author: "a", Text: "only a comment"}}}
	out, _ := detailBody(i, 0, nil, nil, false, false, -1)
	if !strings.Contains(out, "comments") || !strings.Contains(out, "only a comment") {
		t.Fatalf("got:\n%s", out)
	}
	if out2, _ := detailBody(beads.Issue{}, 0, nil, nil, false, false, -1); strings.Contains(out2, "comments") {
		t.Errorf("no notes and no thread: the section should collapse; got:\n%s", out2)
	}
}

// After Detail, the issue comes from bd show, which has the comments but
// no comment_count; the activity line must still count them.
func TestDetailFactLines_CountsCommentsFromTheThread(t *testing.T) {
	i := beads.Issue{Comments: []beads.Comment{{Text: "a"}, {Text: "b"}}}
	var got string
	for _, f := range detailFactLines(i) {
		if f.label == "activity" {
			got = f.text
		}
	}
	if got != "2 comments" {
		t.Errorf("activity = %q, want %q", got, "2 comments")
	}
}

func TestDetailView_YankIncludesCommentThread(t *testing.T) {
	at := time.Date(2026, 12, 17, 18, 34, 0, 0, time.UTC)
	src := &stubSource{issues: []beads.Issue{{ID: "a-1", Title: "t", Description: "steps", Notes: "note"}}}
	m := applyFetched(New(src), src)
	m.mode = modeDetail
	m.detailIssue = m.visible[0]
	m.detailIssue.Comments = []beads.Comment{{Author: "basicdo", Text: "done", CreatedAt: at}}

	var copied string
	orig := clipboardCopy
	clipboardCopy = func(s string) error { copied = s; return nil }
	t.Cleanup(func() { clipboardCopy = orig })

	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if want := "steps\n\nnote\n\nbasicdo, 2026-12-17 18:34 UTC:\ndone"; copied != want {
		t.Errorf("copied %q, want %q", copied, want)
	}
}

// repoDepSource is a DepLister that can also route by workspace, and
// answers differently per workspace for one shared ID.
type repoDepSource struct {
	stubSource
	byRepo map[string][]beads.Issue
}

func (s *repoDepSource) ListDeps(context.Context, string) ([]beads.Issue, error) {
	return nil, errors.New("ambiguous id")
}

func (s *repoDepSource) ListDependents(context.Context, string) ([]beads.Issue, error) {
	return nil, errors.New("ambiguous id")
}

func (s *repoDepSource) ListDepsIn(_ context.Context, repo, _ string) ([]beads.Issue, error) {
	return s.byRepo[repo], nil
}

func (s *repoDepSource) ListDependentsIn(context.Context, string, string) ([]beads.Issue, error) {
	return nil, nil
}

// Two checkouts of one project share every issue ID. Each row's
// dependencies must come from its own workspace and stay under its own
// cache entry; keyed by bare ID, the second answer overwrote the first.
func TestResolveDetailDeps_SameIDInTwoWorkspacesKeepsSeparateEntries(t *testing.T) {
	rowA := beads.Issue{ID: "wyk-1", Repo: "checkout-a"}
	rowB := beads.Issue{ID: "wyk-1", Repo: "checkout-b"}
	src := &repoDepSource{
		stubSource: stubSource{issues: []beads.Issue{rowA, rowB}},
		byRepo: map[string][]beads.Issue{
			"checkout-a": {{ID: "wyk-2", Repo: "checkout-a"}},
			"checkout-b": {{ID: "wyk-3", Repo: "checkout-b"}},
		},
	}
	m := New(src)
	for _, row := range []beads.Issue{rowA, rowB} {
		cmd := m.resolveDetailDeps(row)
		if cmd == nil {
			t.Fatalf("no lookup dispatched for %s in %s", row.ID, row.Repo)
		}
		next, _ := m.Update(cmd())
		m = next.(Model)
	}
	if got := m.depCache[depKey(rowA)]; len(got) != 1 || got[0].ID != "wyk-2" {
		t.Errorf("checkout-a deps = %+v, want wyk-2", got)
	}
	if got := m.depCache[depKey(rowB)]; len(got) != 1 || got[0].ID != "wyk-3" {
		t.Errorf("checkout-b deps = %+v, want wyk-3", got)
	}
	if m.depErr[depKey(rowA)] || m.depErr[depKey(rowB)] {
		t.Error("a row that names its workspace must not take the bare-ID refusal")
	}
}

// One workspace opened by name: list rows and Detail() carry Repo, but
// a dependency row may not. Drilling into such a row caches its edges
// under the row's key; the enriched issue must keep that key, in either
// arrival order, or the dependency sections vanish.
func TestDetailMsg_KeepsTheDependencyKeyOfTheOpenedRow(t *testing.T) {
	for _, depsFirst := range []bool{true, false} {
		m := New(&stubSource{})
		m.mode = modeDetail
		m.detailIssue = beads.Issue{ID: "a-2"} // a dependency row with no Repo
		deps := depsResolvedMsg{deps: map[string][]beads.Issue{depKey(m.detailIssue): {{ID: "a-3"}}}}
		detail := detailMsg{id: "a-2", issue: beads.Issue{ID: "a-2", Repo: "ws", Notes: "full"}}
		msgs := []tea.Msg{deps, detail}
		if !depsFirst {
			msgs = []tea.Msg{detail, deps}
		}
		for _, msg := range msgs {
			next, _ := m.Update(msg)
			m = next.(Model)
		}
		if m.detailIssue.Notes != "full" {
			t.Fatalf("depsFirst=%v: the enriched issue was not adopted", depsFirst)
		}
		if links := m.detailLinks(); len(links) != 1 || links[0].ID != "a-3" {
			t.Errorf("depsFirst=%v: links = %+v, want the cached a-3", depsFirst, links)
		}
	}
}
