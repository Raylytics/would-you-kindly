package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

// withStubCreate swaps the bd-create seam for the duration of a test and
// captures what runCreate forwarded.
type capturedCreate struct {
	dir         string
	passthrough []string
	labels      []string
	called      bool
}

func (c *capturedCreate) hasLabel(l string) bool {
	for _, got := range c.labels {
		if got == l {
			return true
		}
	}
	return false
}

func withStubCreate(t *testing.T, id string, err error) *capturedCreate {
	t.Helper()
	cap := &capturedCreate{}
	prev := runBDCreateWithLabels
	runBDCreateWithLabels = func(dir string, passthrough []string, labels []string) (string, error) {
		cap.called = true
		cap.dir = dir
		cap.passthrough = passthrough
		cap.labels = labels
		return id, err
	}
	t.Cleanup(func() { runBDCreateWithLabels = prev })
	return cap
}

func TestRunCreate_StampsSrcAgentAndSessionInSession(t *testing.T) {
	t.Setenv(sessionEnvVar, "abcd1234-5678-9012")
	cap := withStubCreate(t, "demo-xyz", nil)

	code := runCreate([]string{"--title", "A task", "--type=task"})
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if !cap.called {
		t.Fatal("bd create seam was not invoked")
	}
	// A Claude session filed it: src:agent (contract) + the session stamp.
	if !cap.hasLabel("src:agent") {
		t.Errorf("labels %v missing src:agent — wyk-filed agent issues must match `wyk inbox`", cap.labels)
	}
	if cap.hasLabel("src:human") {
		t.Errorf("labels %v should not carry src:human in a session", cap.labels)
	}
	if !cap.hasLabel(sessionLabelPrefix + "abcd1234-5678-9012") {
		t.Errorf("labels %v missing the session stamp", cap.labels)
	}
	// src: label comes first so provenance is stamped before the session.
	if len(cap.labels) == 0 || cap.labels[0] != "src:agent" {
		t.Errorf("labels %v: src:agent should be applied first", cap.labels)
	}
	// User args forwarded verbatim.
	want := []string{"--title", "A task", "--type=task"}
	if len(cap.passthrough) != len(want) {
		t.Fatalf("passthrough = %v, want %v", cap.passthrough, want)
	}
	for i := range want {
		if cap.passthrough[i] != want[i] {
			t.Errorf("passthrough[%d] = %q, want %q", i, cap.passthrough[i], want[i])
		}
	}
}

func TestRunCreate_StampsSrcHumanWithoutSession(t *testing.T) {
	t.Setenv(sessionEnvVar, "")
	cap := withStubCreate(t, "demo-xyz", nil)

	if code := runCreate([]string{"--title", "x"}); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	// No session → a person is filing → src:human, and no session stamp.
	if !cap.hasLabel("src:human") {
		t.Errorf("labels %v missing src:human when no session is set", cap.labels)
	}
	if cap.hasLabel("src:agent") {
		t.Errorf("labels %v should not carry src:agent without a session", cap.labels)
	}
	for _, l := range cap.labels {
		if strings.HasPrefix(l, sessionLabelPrefix) {
			t.Errorf("labels %v should carry no session stamp when the env is unset", cap.labels)
		}
	}
}

func TestRunCreate_PartialSuccessReportsIDAndExits1(t *testing.T) {
	// Issue created (non-empty id) but the session label failed to stamp:
	// runCreate must exit 1 AND still report the created ID on stdout, in
	// the same `wyk create: created <id>` format as the success path.
	t.Setenv(sessionEnvVar, "sess-1234")
	withStubCreate(t, "demo-xyz", errors.New("label add failed"))

	var code int
	out := captureStdout(t, func() {
		code = runCreate([]string{"--title", "x"})
	})
	if code != 1 {
		t.Errorf("exit %d, want 1 on partial success", code)
	}
	if !strings.Contains(out, "demo-xyz") {
		t.Errorf("partial-success stdout should still report the created ID; got %q", out)
	}
	if !strings.Contains(out, "wyk create: created") {
		t.Errorf("partial-success stdout should use the standard created line; got %q", out)
	}
}

// --silent is bd's scripting contract (only the ID on stdout) and wyk
// must keep it: `ID=$(wyk create --silent …)` used to capture the whole
// "wyk create: created <id> (src:agent, session:…)" banner, so the next
// `--parent $ID` failed with "parent issue not found"
// (would-you-kindly-nvxi).
func TestRunCreate_SilentPrintsBareID(t *testing.T) {
	t.Setenv(sessionEnvVar, "sess-1234")
	cap := withStubCreate(t, "demo-xyz", nil)

	var code int
	out := captureStdout(t, func() {
		code = runCreate([]string{"--title", "x", "--silent"})
	})
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if out != "demo-xyz\n" {
		t.Errorf("--silent stdout = %q, want the bare ID and a newline", out)
	}
	if !cap.hasLabel("src:agent") {
		t.Errorf("--silent must not skip the label stamp; labels = %v", cap.labels)
	}
}

// Single-dash -silent is the same flag to bd's parser and to hasFlag.
func TestRunCreate_SingleDashSilentPrintsBareID(t *testing.T) {
	withStubCreate(t, "demo-abc", nil)
	out := captureStdout(t, func() {
		runCreate([]string{"-silent", "--title", "x"})
	})
	if out != "demo-abc\n" {
		t.Errorf("-silent stdout = %q, want the bare ID", out)
	}
}

// Several IDs (a -f multi-issue create) come back joined; --silent
// prints one per line so a shell loop can consume them.
func TestRunCreate_SilentMultipleIDsOnePerLine(t *testing.T) {
	withStubCreate(t, "demo-1, demo-2", nil)
	out := captureStdout(t, func() {
		runCreate([]string{"-f", "issues.md", "--silent"})
	})
	if out != "demo-1\ndemo-2\n" {
		t.Errorf("--silent multi-ID stdout = %q, want one ID per line", out)
	}
}

// Partial success under --silent: the ID still lands on stdout (bare),
// the complaint on stderr, exit 1 — same contract as the banner path.
func TestRunCreate_SilentPartialSuccessStillBareID(t *testing.T) {
	withStubCreate(t, "demo-xyz", errors.New("label add failed"))
	var code int
	out := captureStdout(t, func() {
		code = runCreate([]string{"--title", "x", "--silent"})
	})
	if code != 1 {
		t.Errorf("exit %d, want 1 on partial success", code)
	}
	if out != "demo-xyz\n" {
		t.Errorf("--silent partial-success stdout = %q, want the bare ID only", out)
	}
}

func TestRunCreate_NoArgsIsUsageError(t *testing.T) {
	withStubCreate(t, "", nil)
	if code := runCreate(nil); code != 64 {
		t.Errorf("exit %d, want 64 for no args", code)
	}
}

func TestRunCreate_HelpExitsZero(t *testing.T) {
	withStubCreate(t, "", nil)
	if code := runCreate([]string{"--help"}); code != 0 {
		t.Errorf("exit %d, want 0 for --help", code)
	}
}

// --silent=false is off (pflag semantics), and a positional or value
// that merely equals "silent" is not the flag (roborev review of 04c3da2).
func TestRunCreate_SilentFalseAndPositionalKeepBanner(t *testing.T) {
	for _, args := range [][]string{
		{"--title", "x", "--silent=false"},
		{"--silent", "--title", "x", "--silent=false"},
		{"silent"},
		{"--title", "silent"},
		{"--labels", "silent"},
	} {
		withStubCreate(t, "demo-xyz", nil)
		out := captureStdout(t, func() { runCreate(args) })
		if !strings.Contains(out, "wyk create: created demo-xyz") {
			t.Errorf("args %v: stdout = %q, want the banner", args, out)
		}
	}
	withStubCreate(t, "demo-xyz", nil)
	out := captureStdout(t, func() { runCreate([]string{"--silent=false", "--title", "x", "--silent=true"}) })
	if out != "demo-xyz\n" {
		t.Errorf("last spelling wins: stdout = %q, want the bare ID", out)
	}
}

func TestBoolFlagOn(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"--silent"}, true},
		{[]string{"-silent"}, true},
		{[]string{"--silent=true"}, true},
		{[]string{"--silent=1"}, true},
		{[]string{"--silent=false"}, false},
		{[]string{"--silent=0"}, false},
		{[]string{"--silent=bogus"}, false},
		{[]string{"silent"}, false},
		{[]string{"--title", "silent"}, false},
		{[]string{"--silently"}, false},
		{[]string{}, false},
	}
	for _, c := range cases {
		if got := boolFlagOn(c.args, "--silent"); got != c.want {
			t.Errorf("boolFlagOn(%v) = %v, want %v", c.args, got, c.want)
		}
	}
}

// createWithLabels always runs bd with --silent on, dropping any user
// spelling of it, so bd's output stays parseable.
func TestCreateWithLabels_AlwaysRunsBDSilent(t *testing.T) {
	for _, in := range [][]string{
		{"--title", "x", "--silent=false"},
		{"--silent", "--title", "x"},
		{"--title", "x"},
	} {
		f := &fakeCreator{out: "wyk-1"}
		if _, err := createWithLabels(context.Background(), f, nil, in, nil); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, a := range f.args {
			if strings.HasPrefix(a, "--silent") || strings.HasPrefix(a, "-silent") {
				n++
				if a != "--silent" {
					t.Errorf("in %v: bd got %q, want a bare --silent", in, a)
				}
			}
		}
		if n != 1 {
			t.Errorf("in %v: bd args %v carry %d silent flags, want exactly one", in, f.args, n)
		}
	}
}

func TestHasFlag(t *testing.T) {
	args := []string{"--title", "x", "--dolt-auto-commit=on", "--silent"}
	if !hasFlag(args, "--silent") {
		t.Error("want hasFlag --silent true")
	}
	if !hasFlag(args, "--dolt-auto-commit") {
		t.Error("want hasFlag --dolt-auto-commit true (matches --flag=value form)")
	}
	if hasFlag(args, "--priority") {
		t.Error("want hasFlag --priority false")
	}
	// Single-dash forms are detected too (Go's flag package accepts them),
	// so we don't append a duplicate that could override an explicit value.
	if !hasFlag([]string{"-silent"}, "--silent") {
		t.Error("want hasFlag to detect single-dash -silent")
	}
	if hasFlag([]string{"silent", "--title", "silent"}, "--silent") {
		t.Error("a positional or flag value equal to the name is not the flag")
	}
	if !hasFlag([]string{"-dolt-auto-commit=off"}, "--dolt-auto-commit") {
		t.Error("want hasFlag to detect single-dash -dolt-auto-commit=off")
	}
}

// TestParseCreatedIDs pins that a caller-supplied --json (which overrides
// the appended --silent) still yields bare IDs, not the whole object, and
// that a multi-issue `-f` array yields every ID.
func TestParseCreatedIDs(t *testing.T) {
	cases := map[string]string{
		"wyk-abc\n": "wyk-abc",
		"✓ Created 2 issues from x.md:\n  wyk-a: one\n  wyk-b: two\n":                                     "",
		"{\n  \"created_at\": \"2026-09-27T17:35:42Z\",\n  \"id\": \"wyk-abc\",\n  \"title\": \"x\"\n}\n": "wyk-abc",
		"":                                    "",
		`[{"id":"wyk-abc","title":"x"}]`:      "wyk-abc",
		`[{"id":"wyk-a"},{"id":"wyk-b"}]`:     "wyk-a,wyk-b",
		`[{"id":"wyk-a"},{"title":"no id"}]`:  "",
		`{"id": "wyk-abc"`:                    "",
		`[{"id"`:                              "",
		`{"error":"failed to open database"}`: "",
	}
	for in, want := range cases {
		if got := strings.Join(parseCreatedIDs([]byte(in)), ","); got != want {
			t.Errorf("parseCreatedIDs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCreatesFromFile(t *testing.T) {
	for _, args := range [][]string{{"-f", "x.md"}, {"--file", "x.md"}, {"-f=x.md"}, {"-fx.md"}, {"--file=x.md"}} {
		if !createsFromFile(args) {
			t.Errorf("createsFromFile(%q) = false, want true", args)
		}
	}
	if createsFromFile([]string{"file", "--title", "f", "--force"}) {
		t.Error("createsFromFile: positional 'file' / --force must not count as the flag")
	}
}

// fakeCreator records the bd args and label stamps createWithLabels issues.
type fakeCreator struct {
	out    string
	rawErr error  // what the bd create call returns (e.g. a timeout)
	failOn string // "id=label" stamp that AddLabel rejects
	args   []string
	stamps []string
	// What the bd create call was given to read, and whether it was
	// given anything at all.
	stdin    string
	gotStdin bool
	// The re-read after a timeout: what ListCreatedSince returns, and the
	// labels / window it was asked for.
	created     []beads.Issue
	listErr     error
	listLabels  []string
	listSince   time.Time
	listedCalls int
}

func (f *fakeCreator) RawRunStdin(_ context.Context, stdin io.Reader, args []string) ([]byte, error) {
	f.args = args
	f.stdin, f.gotStdin = "", stdin != nil
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		f.stdin = string(b)
	}
	return []byte(f.out), f.rawErr
}

func (f *fakeCreator) ListCreatedSince(_ context.Context, since time.Time, labels []string) ([]beads.Issue, error) {
	f.listedCalls++
	f.listSince, f.listLabels = since, labels
	return f.created, f.listErr
}

func (f *fakeCreator) AddLabel(_ context.Context, id, label string) error {
	if id+"="+label == f.failOn {
		return errors.New("label boom")
	}
	f.stamps = append(f.stamps, id+"="+label)
	return nil
}

// TestCreateWithLabels_UnparseableOutput pins that a successful bd create
// whose stdout can't be parsed is reported as such (issues may exist,
// unlabelled), not as "nothing was filed".
func TestCreateWithLabels_UnparseableOutput(t *testing.T) {
	f := &fakeCreator{out: "✓ Created 2 issues from x.md:\n  wyk-a: one\n  wyk-b: two\n"}
	created, err := createWithLabels(context.Background(), f, nil, []string{"x"}, []string{"src:agent"})
	if created != "" || err == nil {
		t.Fatalf("got (%q, %v), want empty ID and an error", created, err)
	}
	for _, want := range []string{"succeeded", "NOT applied", "Created 2 issues"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err, want)
		}
	}
	if len(f.stamps) != 0 {
		t.Errorf("stamps = %q, want none", f.stamps)
	}
}

// TestCreateWithLabels_PartialStampFailure pins the partial-success path:
// the created IDs still come back, and the error names the label and ID.
func TestCreateWithLabels_PartialStampFailure(t *testing.T) {
	f := &fakeCreator{out: `[{"id":"wyk-a"},{"id":"wyk-b"}]`, failOn: "wyk-b=src:agent"}
	created, err := createWithLabels(context.Background(), f, nil, []string{"-f", "x.md"}, []string{"src:agent"})
	if created != "wyk-a, wyk-b" {
		t.Errorf("created = %q, want %q", created, "wyk-a, wyk-b")
	}
	if err == nil || !strings.Contains(err.Error(), `"src:agent" on wyk-b`) {
		t.Errorf("err = %v, want it to name label src:agent on wyk-b", err)
	}
}

// TestCreateWithLabels pins the arg wiring (--json added for -f only when
// absent) and that every returned ID gets every non-empty label.
func TestCreateWithLabels(t *testing.T) {
	cases := []struct {
		name        string
		passthrough []string
		out         string
		wantArgs    []string
		wantCreated string
		wantStamps  []string
	}{
		{
			// The labels ride in the create itself, so it lands whole or
			// not at all (would-you-kindly-5zbx): no follow-up stamps.
			name:        "single create carries its labels in the same write",
			passthrough: []string{"Quick task"},
			out:         "wyk-a\n",
			wantArgs:    []string{"create", "Quick task", "--silent", "--dolt-auto-commit=on", "--labels=src:agent,session:s"},
			wantCreated: "wyk-a",
		},
		{
			name:        "caller's own --labels is kept beside wyk's",
			passthrough: []string{"--title", "T", "--labels", "infra"},
			out:         "wyk-a\n",
			wantArgs:    []string{"create", "--title", "T", "--labels", "infra", "--silent", "--dolt-auto-commit=on", "--labels=src:agent,session:s"},
			wantCreated: "wyk-a",
		},
		{
			name:        "-f adds --json and stamps each ID",
			passthrough: []string{"-f", "x.md"},
			out:         `[{"id":"wyk-a"},{"id":"wyk-b"}]`,
			wantArgs:    []string{"create", "-f", "x.md", "--silent", "--dolt-auto-commit=on", "--json"},
			wantCreated: "wyk-a, wyk-b",
			wantStamps:  []string{"wyk-a=src:agent", "wyk-a=session:s", "wyk-b=src:agent", "wyk-b=session:s"},
		},
		{
			name:        "-f with caller --json is not duplicated",
			passthrough: []string{"-fx.md", "--json"},
			out:         `[{"id":"wyk-a"}]`,
			wantArgs:    []string{"create", "-fx.md", "--json", "--silent", "--dolt-auto-commit=on"},
			wantCreated: "wyk-a",
			wantStamps:  []string{"wyk-a=src:agent", "wyk-a=session:s"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCreator{out: tc.out}
			created, err := createWithLabels(context.Background(), f, nil, tc.passthrough, []string{"src:agent", "", "session:s"})
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if created != tc.wantCreated {
				t.Errorf("created = %q, want %q", created, tc.wantCreated)
			}
			if !reflect.DeepEqual(f.args, tc.wantArgs) {
				t.Errorf("args = %q, want %q", f.args, tc.wantArgs)
			}
			if !reflect.DeepEqual(f.stamps, tc.wantStamps) {
				t.Errorf("stamps = %q, want %q", f.stamps, tc.wantStamps)
			}
		})
	}
}

// TestDisplayLabels pins the success-line rendering (roborev on
// would-you-kindly-voef): a long session:<id> is shortened to 8 chars so
// the full session ID never lands on stdout, while src: and other labels
// pass through unchanged. This behavior regressed silently once before.
func TestDisplayLabels(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		want   string
	}{
		{
			name:   "long session id is shortened",
			labels: []string{"src:agent", "session:abcd1234-5678-9012"},
			want:   "src:agent, session:abcd1234",
		},
		{
			name:   "short session id passes through",
			labels: []string{"src:human", "session:abc"},
			want:   "src:human, session:abc",
		},
		{
			name:   "non-session labels untouched",
			labels: []string{"src:agent"},
			want:   "src:agent",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := displayLabels(tc.labels); got != tc.want {
				t.Errorf("displayLabels(%v) = %q, want %q", tc.labels, got, tc.want)
			}
		})
	}
}

// errBDCreateTimeout is what a bd call that outlived its deadline returns.
var errBDCreateTimeout = fmt.Errorf("bd create: timed out after 30.01s: %w", beads.ErrTimedOut)

// pinCreateClock fixes the create re-read window for a test.
func pinCreateClock(t *testing.T, at time.Time) {
	t.Helper()
	prev := createClock
	createClock = func() time.Time { return at }
	t.Cleanup(func() { createClock = prev })
}

// A create whose bd call timed out but which landed is reported as
// created — the ID comes back with an errLandedAfterTimeout note, not a
// failure a caller would retry into a duplicate (would-you-kindly-5zbx).
func TestCreateWithLabels_TimeoutButLandedReturnsID(t *testing.T) {
	at := time.Date(2026, 12, 17, 18, 0, 0, 500, time.UTC)
	pinCreateClock(t, at)
	f := &fakeCreator{rawErr: errBDCreateTimeout, created: []beads.Issue{
		{ID: "wyk-other", Title: "Someone else's"},
		{ID: "wyk-a", Title: "Fix the flaky test"},
	}}
	created, err := createWithLabels(context.Background(), f, nil, []string{"--title=Fix the flaky test", "-p", "1"}, []string{"src:agent", "", "session:s"})
	var landed *errLandedAfterTimeout
	if created != "wyk-a" || !errors.As(err, &landed) {
		t.Fatalf("got (%q, %v), want wyk-a and a landed-after-timeout note", created, err)
	}
	if !errors.Is(err, beads.ErrTimedOut) {
		t.Errorf("the note should still unwrap to ErrTimedOut: %v", err)
	}
	if !reflect.DeepEqual(f.listLabels, []string{"src:agent", "session:s"}) {
		t.Errorf("re-read labels = %q, want wyk's stamp labels", f.listLabels)
	}
	if want := at.Add(-2 * time.Second).Truncate(time.Second); !f.listSince.Equal(want) {
		t.Errorf("re-read window opens %v, want %v (a little before the call)", f.listSince, want)
	}
	if len(f.stamps) != 0 {
		t.Errorf("stamps = %q, want none: the labels were in the create", f.stamps)
	}
}

func TestCreateWithLabels_TimeoutNotLandedSaysRetryIsSafe(t *testing.T) {
	f := &fakeCreator{rawErr: errBDCreateTimeout}
	created, err := createWithLabels(context.Background(), f, nil, []string{"T"}, []string{"src:agent"})
	if created != "" || err == nil || !strings.Contains(err.Error(), "retry is safe") {
		t.Fatalf("got (%q, %v), want no ID and an error saying a retry is safe", created, err)
	}
}

// Issues with wyk's labels in the window, but none with this title: the
// re-read cannot tell, so it names them instead of guessing.
func TestCreateWithLabels_TimeoutAmbiguousNamesCandidates(t *testing.T) {
	f := &fakeCreator{rawErr: errBDCreateTimeout, created: []beads.Issue{{ID: "wyk-x", Title: "Other"}}}
	created, err := createWithLabels(context.Background(), f, nil, []string{"T"}, []string{"src:agent"})
	if created != "" || err == nil || !strings.Contains(err.Error(), "wyk-x") || !strings.Contains(err.Error(), "check before retrying") {
		t.Fatalf("got (%q, %v), want no ID and an error naming wyk-x", created, err)
	}
}

func TestCreateWithLabels_TimeoutAndFailedReReadSaysItMayExist(t *testing.T) {
	f := &fakeCreator{rawErr: errBDCreateTimeout, listErr: errors.New("also slow")}
	_, err := createWithLabels(context.Background(), f, nil, []string{"T"}, []string{"src:agent"})
	if err == nil || !strings.Contains(err.Error(), "may exist") || !strings.Contains(err.Error(), "also slow") {
		t.Fatalf("err = %v, want it to say the issue may exist and why the re-read failed", err)
	}
}

// A batch create cannot be re-read by title, so a timeout says so plainly.
func TestCreateWithLabels_BatchTimeoutSaysCheckBeforeRetrying(t *testing.T) {
	f := &fakeCreator{rawErr: errBDCreateTimeout}
	_, err := createWithLabels(context.Background(), f, nil, []string{"-f", "x.md"}, []string{"src:agent"})
	if err == nil || !strings.Contains(err.Error(), "check `bd list` before retrying") {
		t.Fatalf("err = %v", err)
	}
	if f.listedCalls != 0 {
		t.Errorf("a batch create should not attempt the title re-read")
	}
}

// A non-timeout bd error is final: no re-read.
func TestCreateWithLabels_OtherErrorsAreNotReRead(t *testing.T) {
	f := &fakeCreator{rawErr: errors.New("bd create: invalid type")}
	if _, err := createWithLabels(context.Background(), f, nil, []string{"T"}, []string{"src:agent"}); err == nil || f.listedCalls != 0 {
		t.Fatalf("err=%v listed=%d, want the error back and no re-read", err, f.listedCalls)
	}
}

func TestTitleCandidates(t *testing.T) {
	got := titleCandidates([]string{"Positional title", "--title=Eq form", "-title=Single dash", "--type", "bug"})
	for _, want := range []string{"Positional title", "Eq form", "Single dash"} {
		found := false
		for _, g := range got {
			if g == want {
				found = true
			}
		}
		if !found {
			t.Errorf("titleCandidates missing %q: %q", want, got)
		}
	}
}

// runCreate treats a landed-after-timeout create as a success: the
// "created" line on stdout, exit 0, the note on stderr.
func TestRunCreate_TimeoutButLandedExitsZero(t *testing.T) {
	t.Setenv(sessionEnvVar, "")
	withStubCreate(t, "wyk-a", &errLandedAfterTimeout{cause: errBDCreateTimeout, detail: "the issue was created with its labels"})
	var code int
	out := captureStdout(t, func() { code = runCreate([]string{"--title", "t"}) })
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if !strings.Contains(out, "created wyk-a") || strings.Contains(out, "NOT fully stamped") {
		t.Errorf("stdout = %q, want a clean created line", out)
	}
}

// TestReadsStdin pins which forwarded arguments make wyk hand its stdin
// to bd: the spellings `bd create --help` documents, and nothing else.
func TestReadsStdin(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"plain create", []string{"Title", "-p", "1"}, false},
		{"--stdin", []string{"Title", "--stdin"}, true},
		{"--stdin=true", []string{"Title", "--stdin=true"}, true},
		{"--stdin=false", []string{"Title", "--stdin=false"}, false},
		{"--body-file -", []string{"Title", "--body-file", "-"}, true},
		{"--body-file=-", []string{"Title", "--body-file=-"}, true},
		{"--description-file -", []string{"Title", "--description-file", "-"}, true},
		{"--description-file=-", []string{"Title", "--description-file=-"}, true},
		{"--design-file -", []string{"Title", "--design-file", "-"}, true},
		{"--design-file=-", []string{"Title", "--design-file=-"}, true},
		{"--body-file with a path", []string{"Title", "--body-file", "body.md"}, false},
		{"a title that is a dash", []string{"-"}, false},
		{"a description that is a dash", []string{"Title", "-d", "-"}, false},
	} {
		if got := readsStdin(tc.args); got != tc.want {
			t.Errorf("%s: readsStdin(%q) = %v, want %v", tc.name, tc.args, got, tc.want)
		}
	}
}

// TestCreateWithLabels_ForwardsStdin pins that the reader createWithLabels
// is given reaches the bd create call, alongside wyk's own flags.
func TestCreateWithLabels_ForwardsStdin(t *testing.T) {
	f := &fakeCreator{out: "demo-abc\n"}
	created, err := createWithLabels(context.Background(), f, strings.NewReader("the body"), []string{"T", "--stdin"}, []string{"src:agent"})
	if err != nil || created != "demo-abc" {
		t.Fatalf("created = %q, err = %v", created, err)
	}
	if f.stdin != "the body" {
		t.Errorf("bd was given stdin %q, want %q", f.stdin, "the body")
	}
	if !reflect.DeepEqual(f.args, []string{"create", "T", "--stdin", "--silent", "--dolt-auto-commit=on", "--labels=src:agent"}) {
		t.Errorf("args = %q", f.args)
	}
}

// standInBD puts a `bd` on PATH that copies whatever it is given on stdin
// to a file and prints an issue ID, and returns that file's path.
func standInBD(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	got := filepath.Join(dir, "stdin.txt")
	script := "#!/bin/sh\ncat > '" + got + "'\necho demo-abc\n"
	if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return got
}

func withCreateStdin(t *testing.T, r io.Reader) {
	t.Helper()
	prev := createStdin
	createStdin = r
	t.Cleanup(func() { createStdin = prev })
}

// TestRealBDCreate_PipedTextReachesBD pins would-you-kindly-nlkt end to
// end: `wyk create "T" --stdin <body` started bd with no stdin, so bd read
// nothing and the issue was filed with an empty description, exit 0.
func TestRealBDCreate_PipedTextReachesBD(t *testing.T) {
	for _, args := range [][]string{
		{"T", "--stdin"},
		{"T", "--body-file", "-"},
		{"T", "--body-file=-"},
	} {
		t.Run(strings.Join(args[1:], " "), func(t *testing.T) {
			got := standInBD(t)
			withCreateStdin(t, strings.NewReader("## Steps\n1. the piped body\n"))
			id, err := realBDCreateWithLabels("", args, []string{"src:agent"})
			if err != nil || id != "demo-abc" {
				t.Fatalf("id = %q, err = %v", id, err)
			}
			b, err := os.ReadFile(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != "## Steps\n1. the piped body\n" {
				t.Errorf("bd read %q from stdin, want the piped text", b)
			}
		})
	}
}

// TestRealBDCreate_LeavesStdinAloneUnlessAsked pins the other half: a
// create whose arguments do not mention stdin must not consume wyk's
// stdin (it may be a terminal, or the rest of a script) nor pass it on.
func TestRealBDCreate_LeavesStdinAloneUnlessAsked(t *testing.T) {
	got := standInBD(t)
	in := strings.NewReader("not for bd")
	withCreateStdin(t, in)
	if id, err := realBDCreateWithLabels("", []string{"T", "-d", "inline"}, []string{"src:agent"}); err != nil || id != "demo-abc" {
		t.Fatalf("id = %q, err = %v", id, err)
	}
	if b, _ := os.ReadFile(got); len(b) != 0 {
		t.Errorf("bd read %q from stdin, want nothing", b)
	}
	if in.Len() != len("not for bd") {
		t.Errorf("wyk consumed %d bytes of its stdin for a create that did not ask for it", len("not for bd")-in.Len())
	}
}
