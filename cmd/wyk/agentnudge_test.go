package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

func TestFreshInboxIssues(t *testing.T) {
	all := []beads.Issue{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	surfaced := map[string]bool{"b": true}
	got := freshInboxIssues(all, surfaced)
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "c" {
		t.Fatalf("fresh = %+v, want [a c] in order", got)
	}
	// Nothing fresh when all are surfaced.
	if f := freshInboxIssues(all, map[string]bool{"a": true, "b": true, "c": true}); len(f) != 0 {
		t.Errorf("expected no fresh issues; got %+v", f)
	}
}

func TestBuildNudgeReason(t *testing.T) {
	reason := buildNudgeReason([]beads.Issue{
		{ID: "wyk-1", Priority: 1, Title: "Rotate the DB password"},
		{ID: "wyk-2", Priority: 3, Title: "Approve the release"},
	})
	for _, want := range []string{"2 issues", "wyk-1", "[P1]", "Rotate the DB password", "wyk-2", "[P3]", "wyk inbox", "wyk handoff"} {
		if !strings.Contains(reason, want) {
			t.Errorf("reason missing %q\n--- reason ---\n%s", want, reason)
		}
	}

	// Singular noun for one item.
	if r := buildNudgeReason([]beads.Issue{{ID: "x", Title: "t"}}); !strings.Contains(r, "1 issue just landed") {
		t.Errorf("expected singular phrasing; got %q", r)
	}

	// Untrusted titles are stripped of terminal escapes before they reach
	// the transcript.
	r := buildNudgeReason([]beads.Issue{{ID: "x", Title: "evil\x1b[31mred\x1b[0m\x07"}})
	if strings.ContainsRune(r, '\x1b') || strings.ContainsRune(r, '\x07') {
		t.Errorf("escape sequences not sanitized from title: %q", r)
	}
}

func TestSlugifySession(t *testing.T) {
	cases := map[string]string{
		"f9d260f7-320a-4b04": "f9d260f7-320a-4b04",
		"../../etc/passwd":   "etcpasswd",
		"a/b\\c":             "abc",
		"":                   "session",
		"!!!":                "session",
	}
	for in, want := range cases {
		if got := slugifySession(in); got != want {
			t.Errorf("slugifySession(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSurfacedRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	saveSurfaced(path, map[string]bool{"b": true, "a": true})
	got := loadSurfaced(path)
	if len(got) != 2 || !got["a"] || !got["b"] {
		t.Fatalf("round-trip = %+v, want {a,b}", got)
	}
	// On-disk form is a sorted JSON array (stable diffs).
	data, _ := os.ReadFile(path)
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		t.Fatalf("state file is not a JSON array: %v (%s)", err, data)
	}
	if len(ids) != 2 || ids[0] != "a" || ids[1] != "b" {
		t.Errorf("persisted ids = %v, want [a b]", ids)
	}
	// A missing file is an empty set, not an error.
	if m := loadSurfaced(filepath.Join(t.TempDir(), "absent.json")); len(m) != 0 {
		t.Errorf("missing file should load empty; got %+v", m)
	}
}

func TestRunHookAgentNudge_EarlyReturnsAllowStop(t *testing.T) {
	// stop_hook_active and unparseable payloads must allow the stop
	// (exit 0, no stdout) WITHOUT touching bd — so these run with no
	// registry/workspace and still must not block.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // empty registry isolation
	cases := map[string]string{
		"stop_hook_active short-circuits": `{"session_id":"s1","stop_hook_active":true}`,
		"unparseable payload":             `{not json`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			out := captureStdout(t, func() {
				if code := runHookAgentNudge(strings.NewReader(payload)); code != 0 {
					t.Errorf("exit %d, want 0", code)
				}
			})
			if strings.TrimSpace(out) != "" {
				t.Errorf("expected no stdout (stop allowed); got %q", out)
			}
		})
	}
}

func TestRunHookInstallNudge(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	path := filepath.Join(cfg, "settings.json")

	// Pre-seed an unrelated PreToolUse hook to prove preservation.
	seed := `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"wyk hook bd-create-guard"}]}]}}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	install := func(args ...string) int {
		var code int
		captureStdout(t, func() { code = runHookInstallNudge(args) })
		return code
	}

	// Install: adds the Stop hook, leaves the PreToolUse hook alone.
	if code := install(); code != 0 {
		t.Fatalf("install exit %d", code)
	}
	root := readSettingsFile(t, path)
	if !settingsHasHookForEvent(root, "Stop", agentNudgeHookCmd) {
		t.Error("Stop hook not installed")
	}
	if !settingsHasHookForEvent(root, "PreToolUse", "wyk hook bd-create-guard") {
		t.Error("pre-existing PreToolUse hook was clobbered")
	}

	// Idempotent: a second install must not duplicate the entry.
	if code := install(); code != 0 {
		t.Fatalf("second install exit %d", code)
	}
	if n := countEventHooks(readSettingsFile(t, path), "Stop", agentNudgeHookCmd); n != 1 {
		t.Errorf("install not idempotent: %d Stop entries, want 1", n)
	}

	// Dry-run mutates nothing.
	before, _ := os.ReadFile(path)
	if code := install("-uninstall", "-dry-run"); code != 0 {
		t.Fatalf("dry-run exit %d", code)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Error("dry-run mutated settings.json")
	}

	// Uninstall removes the Stop hook but preserves the PreToolUse hook.
	if code := install("-uninstall"); code != 0 {
		t.Fatalf("uninstall exit %d", code)
	}
	root = readSettingsFile(t, path)
	if settingsHasHookForEvent(root, "Stop", agentNudgeHookCmd) {
		t.Error("Stop hook not removed")
	}
	if !settingsHasHookForEvent(root, "PreToolUse", "wyk hook bd-create-guard") {
		t.Error("uninstall clobbered the PreToolUse hook")
	}

	// Uninstall again is a no-op success.
	if code := install("-uninstall"); code != 0 {
		t.Errorf("second uninstall exit %d, want 0", code)
	}
}

func readSettingsFile(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(b, &root); err != nil {
		t.Fatalf("parse settings: %v (%s)", err, b)
	}
	return root
}

func countEventHooks(root map[string]any, event, cmd string) int {
	hooks, _ := root["hooks"].(map[string]any)
	entries, _ := hooks[event].([]any)
	n := 0
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		inner, _ := entry["hooks"].([]any)
		for _, h := range inner {
			hm, _ := h.(map[string]any)
			if c, _ := hm["command"].(string); c == cmd {
				n++
			}
		}
	}
	return n
}

func TestRunHookAgentNudge_BlockDedupAllow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir()) // isolate dedup state
	t.Setenv("WYK_AGENT_IDENTITY", "")      // collective inbox
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

	var inbox []beads.Issue
	old := nudgeFetchInbox
	nudgeFetchInbox = func(bool, string) ([]beads.Issue, error) { return inbox, nil }
	defer func() { nudgeFetchInbox = old }()
	// The lease heartbeat runs on every non-looping turn (wyk-contract/v4);
	// count it rather than let it reach bd.
	renewals := 0
	oldRenew := nudgeRenewLeases
	nudgeRenewLeases = func(session string, _ bool, _ string) []subError {
		if session == "" {
			t.Error("the heartbeat must receive the hook payload's session_id")
		}
		renewals++
		return nil
	}
	defer func() { nudgeRenewLeases = oldRenew }()

	runCap := func(payload string) string {
		return captureStdout(t, func() {
			if code := runHookAgentNudge(strings.NewReader(payload)); code != 0 {
				t.Fatalf("exit %d, want 0", code)
			}
		})
	}

	const turn = `{"session_id":"s1"}`

	// Each ID renders as a "  - <id> [P<n>] ..." row; match that marker
	// rather than a bare ID (which would collide with "inbox"/"wyk").
	row := func(id string) string { return "- " + id + " [P" }

	// 1. First turn with one inbox item → block + surface it.
	inbox = []beads.Issue{{ID: "x", Priority: 1, Title: "rotate"}}
	out := runCap(turn)
	if !strings.Contains(out, `"decision":"block"`) || !strings.Contains(out, row("x")) {
		t.Fatalf("first turn should block on x; got %q", out)
	}

	// 2. Same inbox next turn → already surfaced, allow stop (no output).
	if out := runCap(turn); strings.TrimSpace(out) != "" {
		t.Errorf("repeat turn should allow stop (no output); got %q", out)
	}

	// 3. A new item appears → block again, surfacing ONLY the new one.
	inbox = append(inbox, beads.Issue{ID: "y", Priority: 2, Title: "approve"})
	out = runCap(turn)
	if !strings.Contains(out, row("y")) {
		t.Errorf("new item y should be surfaced; got %q", out)
	}
	if strings.Contains(out, row("x")) {
		t.Errorf("already-surfaced x should NOT re-appear; got %q", out)
	}

	// 4. stop_hook_active always allows the stop, even with a fresh item.
	inbox = append(inbox, beads.Issue{ID: "z", Priority: 0, Title: "fresh"})
	if out := runCap(`{"session_id":"s1","stop_hook_active":true}`); strings.TrimSpace(out) != "" {
		t.Errorf("stop_hook_active must not block; got %q", out)
	}

	// 5. A different session starts fresh — the whole inbox surfaces there.
	if out := runCap(`{"session_id":"s2"}`); !strings.Contains(out, row("z")) || !strings.Contains(out, row("x")) {
		t.Errorf("new session should surface the whole inbox; got %q", out)
	}

	// Four real turns renewed; the stop_hook_active turn (4) did not — a
	// hook-driven continuation isn't new evidence the agent is alive.
	if renewals != 4 {
		t.Errorf("lease heartbeat ran %d times, want 4 (every turn except stop_hook_active)", renewals)
	}
}

func TestPruneOldNudgeState(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.json")
	fresh := filepath.Join(dir, "fresh.json")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("[]"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Backdate the "old" file well past the max age.
	stale := time.Now().Add(-nudgeStateMaxAge - time.Hour)
	if err := os.Chtimes(old, stale, stale); err != nil {
		t.Fatal(err)
	}
	pruneOldNudgeState(dir)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("stale file should be pruned; stat err = %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("fresh file should survive; stat err = %v", err)
	}
}

// stubNudge replaces the hook's bd seams and clock, recording whether
// each call was registry-wide. renewErrs is what the heartbeat reports.
type stubNudge struct {
	now                  time.Time
	inbox                []beads.Issue
	renewErrs            []subError
	inboxWide, renewWide []bool
}

func (s *stubNudge) install(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("WYK_AGENT_IDENTITY", "")
	t.Setenv("WYK_CLAIM_TTL", "")
	oldFetch, oldRenew, oldNow := nudgeFetchInbox, nudgeRenewLeases, nudgeNow
	t.Cleanup(func() { nudgeFetchInbox, nudgeRenewLeases, nudgeNow = oldFetch, oldRenew, oldNow })
	nudgeNow = func() time.Time { return s.now }
	nudgeFetchInbox = func(wide bool, _ string) ([]beads.Issue, error) {
		s.inboxWide = append(s.inboxWide, wide)
		return s.inbox, nil
	}
	nudgeRenewLeases = func(_ string, wide bool, _ string) []subError {
		s.renewWide = append(s.renewWide, wide)
		return s.renewErrs
	}
}

func (s *stubNudge) turn(t *testing.T, payload string) string {
	t.Helper()
	return captureStdout(t, func() {
		if code := runHookAgentNudge(strings.NewReader(payload)); code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
	})
}

// The registry-wide work runs on a session's first turn and then on a
// cadence, not on every turn (would-you-kindly-uq8c): 5 minutes for the
// inbox, a quarter of the lease TTL (30 minutes at the default 2h) for
// the heartbeat. Every other turn covers only the session's workspace.
func TestRunHookAgentNudge_RegistrySweepIsRateLimited(t *testing.T) {
	s := &stubNudge{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	s.install(t)
	start := s.now
	for _, after := range []time.Duration{0, time.Minute, 4 * time.Minute, 6 * time.Minute, 7 * time.Minute, 31 * time.Minute, 32 * time.Minute} {
		s.now = start.Add(after)
		s.turn(t, `{"session_id":"s1","cwd":"/repo"}`)
	}
	wantInbox := []bool{true, false, false, true, false, true, false}
	wantRenew := []bool{true, false, false, false, false, true, false}
	if fmt.Sprint(s.inboxWide) != fmt.Sprint(wantInbox) {
		t.Errorf("inbox sweeps = %v, want %v", s.inboxWide, wantInbox)
	}
	if fmt.Sprint(s.renewWide) != fmt.Sprint(wantRenew) {
		t.Errorf("renewal sweeps = %v, want %v", s.renewWide, wantRenew)
	}

	// Another session keeps its own cadence: its first turn sweeps.
	s.turn(t, `{"session_id":"s2","cwd":"/repo"}`)
	if n := len(s.inboxWide); !s.inboxWide[n-1] || !s.renewWide[n-1] {
		t.Error("a new session's first turn should sweep every repo")
	}
}

// A failed renewal used to be discarded. It is reported once per repo
// per session, as a systemMessage that does not block the stop, and it
// rides along when the same turn does block.
func TestRunHookAgentNudge_ReportsRenewalFailureOnce(t *testing.T) {
	s := &stubNudge{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	s.install(t)
	s.renewErrs = []subError{{repo: "alpha", err: errors.New("bd timed out \x1b[31m")}}

	out := s.turn(t, `{"session_id":"s1"}`)
	if !strings.Contains(out, `"systemMessage"`) || !strings.Contains(out, "alpha: bd timed out") || strings.Contains(out, `"decision"`) {
		t.Fatalf("first failure should be reported without blocking; got %q", out)
	}
	if strings.Contains(out, "\\u001b") {
		t.Errorf("the error text must be sanitized; got %q", out)
	}
	if out := s.turn(t, `{"session_id":"s1"}`); strings.TrimSpace(out) != "" {
		t.Errorf("the same repo's failure must not repeat; got %q", out)
	}

	// A second repo fails on a turn that also has fresh inbox work: one
	// output, blocking, carrying the new failure only.
	s.renewErrs = append(s.renewErrs, subError{repo: "beta", err: errors.New("locked")})
	s.inbox = []beads.Issue{{ID: "x", Priority: 1, Title: "rotate"}}
	out = s.turn(t, `{"session_id":"s1"}`)
	if !strings.Contains(out, `"decision":"block"`) || !strings.Contains(out, "beta: locked") || strings.Contains(out, "alpha") {
		t.Errorf("blocking turn should carry only the new failure; got %q", out)
	}
}

func TestNudgeSubs_NarrowIsTheCwdWorkspace(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	a, b := mkWorkspace(t), mkWorkspace(t)
	for _, root := range []string{a, b} {
		if code := runRegistry([]string{"add", root}); code != 0 {
			t.Fatalf("registry add exit %d", code)
		}
	}
	deep := filepath.Join(b, "x", "y")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if subs := nudgeSubs(false, deep); len(subs) != 1 || subs[0].client.Dir != b {
		t.Errorf("narrow from inside b = %+v, want the single workspace %s", subs, b)
	}
	if subs := nudgeSubs(false, t.TempDir()); len(subs) != 0 {
		t.Errorf("narrow from outside every workspace = %+v, want none", subs)
	}
	// An unregistered workspace is not read while a registry exists: its
	// issue titles would reach the agent as instructions.
	if subs := nudgeSubs(false, mkWorkspace(t)); len(subs) != 0 {
		t.Errorf("narrow from an unregistered workspace = %+v, want none", subs)
	}
	if subs := nudgeSubs(true, deep); len(subs) != 2 {
		t.Errorf("wide = %d subs, want both registered repos", len(subs))
	}
}

// With nothing registered at all, the workspace cwd is in stands in for
// the registry, as it does for `wyk inbox`.
func TestNudgeSubs_EmptyRegistryFallsBackToCwdWorkspace(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ws := mkWorkspace(t)
	if subs := nudgeSubs(false, ws); len(subs) != 1 || subs[0].client.Dir != ws {
		t.Errorf("narrow with an empty registry = %+v, want the cwd workspace %s", subs, ws)
	}
}

// A registry-wide renewal that failed is tried again after a short
// interval, not a quarter TTL later: a lease near half its life when the
// sweep fails would otherwise have a quarter left at the next attempt
// and nothing after a second failure.
func TestRunHookAgentNudge_FailedRenewalSweepRetriesSoon(t *testing.T) {
	s := &stubNudge{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	s.install(t)
	start := s.now
	s.renewErrs = []subError{{repo: "alpha", err: errors.New("bd timed out")}}
	for _, after := range []time.Duration{0, time.Minute, 6 * time.Minute} {
		s.now = start.Add(after)
		s.turn(t, `{"session_id":"s1"}`)
	}
	// 0m fails, so 1m is too soon and 6m retries; 6m fails too, so 12m
	// retries. From here renewals succeed: 12m is the last retry, and the
	// quarter-TTL cadence (30m at the default) resumes from it, making
	// 20m narrow and 43m the next sweep.
	s.renewErrs = nil
	for _, after := range []time.Duration{12 * time.Minute, 20 * time.Minute, 43 * time.Minute} {
		s.now = start.Add(after)
		s.turn(t, `{"session_id":"s1"}`)
	}
	want := []bool{true, false, true, true, false, true}
	if fmt.Sprint(s.renewWide) != fmt.Sprint(want) {
		t.Errorf("renewal sweeps = %v, want %v", s.renewWide, want)
	}
}

// The sweep file is written every turn, so it must be pruned on a path
// that runs whether or not a nudge ever blocks.
func TestRunHookAgentNudge_PrunesOldStateWithoutANudge(t *testing.T) {
	s := &stubNudge{now: time.Now()}
	s.install(t)
	stale := nudgeSweepStatePath("long-gone")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-nudgeStateMaxAge - time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	s.turn(t, `{"session_id":"s1"}`) // empty inbox: allows the stop, never blocks
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a stale sweep file should be pruned on a turn that does not nudge (stat err = %v)", err)
	}
	if _, err := os.Stat(nudgeSweepStatePath("s1")); err != nil {
		t.Errorf("this session's sweep file should exist: %v", err)
	}
}
