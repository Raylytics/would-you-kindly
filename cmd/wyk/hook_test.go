package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/raylytics/would-you-kindly/internal/beads"
	"github.com/raylytics/would-you-kindly/internal/hooks"
)

func TestBDCreateGuard(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    int // 0 allow, 2 block
	}{
		{"bd create blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create --title x"}}`, 2},
		{"chained bd create blocks", `{"tool_name":"Bash","tool_input":{"command":"cd x && bd create -t y"}}`, 2},
		{"subshell bd create blocks", `{"tool_name":"Bash","tool_input":{"command":"id=$(bd create -t y)"}}`, 2},
		{"backtick subshell bd create blocks", "{\"tool_name\":\"Bash\",\"tool_input\":{\"command\":\"id=`bd create -t y`\"}}", 2},
		{"bd create-template not matched", `{"tool_name":"Bash","tool_input":{"command":"bd create-template foo"}}`, 0},
		{"bd create with redirect blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create>out.txt"}}`, 2},
		{"bd createX concatenation not matched", `{"tool_name":"Bash","tool_input":{"command":"bd create\"x\""}}`, 0},
		{"wyk create allowed", `{"tool_name":"Bash","tool_input":{"command":"wyk create --title x"}}`, 0},
		{"bd list allowed", `{"tool_name":"Bash","tool_input":{"command":"bd list --json"}}`, 0},
		{"bd create as arg allowed", `{"tool_name":"Bash","tool_input":{"command":"echo bd create"}}`, 0},
		{"bd createX not matched", `{"tool_name":"Bash","tool_input":{"command":"bd createfoo"}}`, 0},
		{"double-quoted bd create allowed", `{"tool_name":"Bash","tool_input":{"command":"echo \"bd create\""}}`, 0},
		{"single-quoted bd create allowed", `{"tool_name":"Bash","tool_input":{"command":"echo 'bd create'"}}`, 0},
		{"bd create in single-line commit message allowed", `{"tool_name":"Bash","tool_input":{"command":"git commit -m \"docs: prefer wyk create over bd create\""}}`, 0},
		{"bd create at start of wrapped commit body line allowed", `{"tool_name":"Bash","tool_input":{"command":"git commit -m \"chore: integrate wyk\n\n- routes raw\n  bd create through wyk\""}}`, 0},
		{"real bd create with quoted title mentioning bd create blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create --title \"mentions bd create inside\""}}`, 2},
		// Command substitution nested INSIDE double quotes is an intentional
		// fail-open gap: the shell would execute it, but redactQuotes
		// collapses the whole double-quoted span, so the guard does NOT fire.
		// (The same forms at top level — see the $(...)/backtick cases above —
		// DO block.) Pinned so the trade-off is deliberate, not accidental.
		{"$() bd create inside double quotes intentionally allowed", `{"tool_name":"Bash","tool_input":{"command":"echo \"$(bd create -t y)\""}}`, 0},
		{"backtick bd create inside double quotes intentionally allowed", "{\"tool_name\":\"Bash\",\"tool_input\":{\"command\":\"echo \\\"`bd create -t y`\\\"\"}}", 0},
		// Heredoc bodies are data, not command positions
		// (would-you-kindly-vxfz, would-you-kindly-2sgh).
		{"commit message via heredoc mentioning bd create allowed", `{"tool_name":"Bash","tool_input":{"command":"git commit -F - <<EOF\nfeat: file issues\n\nbd create -f files several issues\nEOF"}}`, 0},
		{"quoted-tag heredoc with backtick bd create allowed", `{"tool_name":"Bash","tool_input":{"command":"python3 - <<'PYEOF'\ns = \"prefer ` + "`bd create`" + ` here\"\nPYEOF"}}`, 0},
		{"double-quoted-tag heredoc allowed", `{"tool_name":"Bash","tool_input":{"command":"cat <<\"EOF\" > notes.md\nbd create --title x\nEOF"}}`, 0},
		{"<<- heredoc with tab-indented terminator allowed", `{"tool_name":"Bash","tool_input":{"command":"cat <<-EOF\n\tbd create --title x\n\tEOF"}}`, 0},
		{"two heredocs on one line both redacted", `{"tool_name":"Bash","tool_input":{"command":"diff <(cat <<A\nbd create\nA\n) <(cat <<B\nbd create\nB\n)"}}`, 0},
		{"real bd create after a heredoc terminator still blocks", `{"tool_name":"Bash","tool_input":{"command":"cat <<EOF\nhello\nEOF\nbd create --title x"}}`, 2},
		{"real bd create on the heredoc's own line still blocks", `{"tool_name":"Bash","tool_input":{"command":"cat <<EOF && bd create --title x\nbody\nEOF"}}`, 2},
		{"unterminated heredoc fails open", `{"tool_name":"Bash","tool_input":{"command":"cat <<EOF\nbd create --title x\n"}}`, 0},
		{"here-string is not a heredoc: following bd create blocks", `{"tool_name":"Bash","tool_input":{"command":"cat <<< hello\nbd create --title x"}}`, 2},
		// Tag edge cases (roborev review of 571ae65): arithmetic shift is
		// not a heredoc, hyphenated tags find their terminator, and a
		// backslash-quoted tag is a literal heredoc.
		{"arithmetic shift is not a heredoc: following bd create blocks", `{"tool_name":"Bash","tool_input":{"command":"echo $((1<<2))\nbd create --title x"}}`, 2},
		{"hyphenated heredoc tag body allowed", `{"tool_name":"Bash","tool_input":{"command":"cat <<END-OF-TEXT\nbd create --title x\nEND-OF-TEXT"}}`, 0},
		{"real bd create after a hyphenated heredoc still blocks", `{"tool_name":"Bash","tool_input":{"command":"cat <<END-OF-TEXT\nhello\nEND-OF-TEXT\nbd create --title x"}}`, 2},
		{"backslash-quoted heredoc tag body allowed", `{"tool_name":"Bash","tool_input":{"command":"git commit -F - <<\\EOF\nbd create -f files several issues\nEOF"}}`, 0},
		{"inline WYK_ALLOW_BD_CREATE=1 prefix allowed", `{"tool_name":"Bash","tool_input":{"command":"WYK_ALLOW_BD_CREATE=1 bd create --title x"}}`, 0},
		{"inline export WYK_ALLOW_BD_CREATE=1 allowed", `{"tool_name":"Bash","tool_input":{"command":"export WYK_ALLOW_BD_CREATE=1; bd create --title x"}}`, 0},
		{"WYK_ALLOW_BD_CREATE mentioned in a quoted string does not bypass", `{"tool_name":"Bash","tool_input":{"command":"echo \"WYK_ALLOW_BD_CREATE=1\"; bd create --title x"}}`, 2},
		// Asking bd for help files nothing, and `wyk create -h` tells the
		// reader to run exactly this (would-you-kindly-ga11).
		{"bd create --help allowed", `{"tool_name":"Bash","tool_input":{"command":"bd create --help"}}`, 0},
		{"bd create -h allowed", `{"tool_name":"Bash","tool_input":{"command":"bd create -h"}}`, 0},
		{"bd create --help piped to a pager allowed", `{"tool_name":"Bash","tool_input":{"command":"bd create --help | grep -n stdin"}}`, 0},
		{"help after other flags allowed", `{"tool_name":"Bash","tool_input":{"command":"cd x && bd create --type bug --help"}}`, 0},
		{"help then a real create still blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create --help; bd create -t x"}}`, 2},
		{"real create then help still blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create -t x && bd create --help"}}`, 2},
		{"--help inside a quoted title still blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create --title \"see --help\""}}`, 2},
		{"--help after -- is a title and still blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create -- --help"}}`, 2},
		{"--helpful is not a help flag", `{"tool_name":"Bash","tool_input":{"command":"bd create --helpful"}}`, 2},
		// A help flag where another flag's value goes is that flag's value:
		// bd files an issue titled "--help" (roborev #8962).
		{"--help as the value of --title still blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create --title --help"}}`, 2},
		{"-h as the value of -t still blocks", `{"tool_name":"Bash","tool_input":{"command":"bd create -t -h"}}`, 2},
		{"--help after a --flag=value is help", `{"tool_name":"Bash","tool_input":{"command":"bd create --type=bug --help"}}`, 0},
		{"non-Bash tool allowed", `{"tool_name":"Edit","tool_input":{"command":"bd create x"}}`, 0},
		{"malformed payload allowed", `not json`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := runHookBDCreateGuard(strings.NewReader(c.payload)); got != c.want {
				t.Errorf("guard(%q) = %d, want %d", c.payload, got, c.want)
			}
		})
	}
}

// redactQuotes must leave the shape of the command intact outside the
// redacted spans, so the separator/anchor logic in bdCreateRE still sees
// real command positions.
func TestRedactQuotes_Heredoc(t *testing.T) {
	cases := []struct{ in, want string }{
		{"cat <<EOF\nbody\nEOF\n", "cat <<\x00\n\x00\n"},
		{"cat <<EOF\nbody\nEOF\nnext", "cat <<\x00\n\x00\nnext"},
		{"cat <<-EOF\n\tbody\n\tEOF\nnext", "cat <<-\x00\n\x00\nnext"},
		{"cat <<'E'\nbody\nE\n", "cat <<\x00\n\x00\n"},
		{"cat <<<word\nnext", "cat <<<word\nnext"},
		{"a <<X; b <<Y\nx\nX\ny\nY\nz", "a <<\x00; b <<\x00\n\x00\n\x00\nz"},
		{"cat <<EOF\nnever ends", "cat <<\x00\n\x00\n"},
		{"x << ", "x << "},
		{"x $((1<<2))\nnext", "x $((1<<2))\nnext"},
		{"cat <<END-OF\nbody\nEND-OF\nz", "cat <<\x00\n\x00\nz"},
		{"cat <<\\EOF\nbody\nEOF\nz", "cat <<\x00\n\x00\nz"},
		{"cat <<EOF;\nbody\nEOF\nz", "cat <<\x00;\n\x00\nz"},
	}
	for _, c := range cases {
		if got := redactQuotes(c.in); got != c.want {
			t.Errorf("redactQuotes(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestBDClaimGuard(t *testing.T) {
	// A raw `bd update --claim` records the claim under the human's git
	// user.name; the guard redirects it to `wyk claim`.
	cases := []struct {
		name string
		cmd  string
		want int // 0 allow, 2 block
	}{
		{"bd update --claim blocks", "bd update my-1 --claim", 2},
		{"claim before the id blocks", "bd update --claim my-1", 2},
		{"chained with other work blocks", "bd update my-1 --claim 2>&1 | tail -1 && mkdir -p x", 2},
		{"after cd blocks", "cd x && bd update my-1 --claim", 2},
		{"with other flags blocks", "bd update my-1 --notes=x --claim", 2},
		{"plain bd update allowed", "bd update my-1 --status=open", 0},
		{"wyk claim allowed", "wyk claim my-1", 0},
		{"--claim on a later command allowed", "bd update my-1 --notes=x; wyk claim --claim", 0},
		{"explicit actor allowed", "bd --actor reviewer update my-1 --claim", 0},
		{"quoted mention allowed", "git commit -m 'stop using bd update x --claim'", 0},
		{"a longer flag is not --claim", "bd update my-1 --claimed-by=x", 0},
		{"inline bypass allowed", "WYK_ALLOW_BD_CLAIM=1 bd update my-1 --claim", 0},
		{"--claim=true blocks", "bd update my-1 --claim=true", 2},
		{"global flag before update blocks", "bd --json update my-1 --claim", 2},
		{"global flag with a value blocks", "bd -C ../x update my-1 --claim", 2},
		{"explicit --actor= allowed", "bd --actor=reviewer update my-1 --claim", 0},
		{"--actor on another command does not exempt", "bd --actor x list; bd update my-1 --claim", 2},
		{"an exempt claim does not hide a later bare one", "bd --actor x update a --claim; bd update b --claim", 2},
		{"same, chained with &&", "bd --actor x update a --claim && bd update b --claim", 2},
		{"trailing --actor allowed", "bd update my-1 --claim --actor reviewer", 0},
		{"two exempt claims allowed", "bd --actor x update a --claim; bd update b --claim --actor=y", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"tool_name":  "Bash",
				"tool_input": map[string]string{"command": c.cmd},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := runHookBDCreateGuard(strings.NewReader(string(payload))); got != c.want {
				t.Errorf("%q: exit %d, want %d", c.cmd, got, c.want)
			}
		})
	}
}

func TestBDClaimGuard_CreateBypassDoesNotDisableIt(t *testing.T) {
	// Each guard has its own switch: allowing raw `bd create` must not
	// quietly allow raw claims too (roborev #7270).
	t.Setenv("WYK_ALLOW_BD_CREATE", "1")
	payload := `{"tool_name":"Bash","tool_input":{"command":"bd update my-1 --claim"}}`
	if got := runHookBDCreateGuard(strings.NewReader(payload)); got != 2 {
		t.Errorf("WYK_ALLOW_BD_CREATE must not bypass the claim guard; got exit %d", got)
	}
}

func TestBDClaimGuard_BypassEnv(t *testing.T) {
	t.Setenv("WYK_ALLOW_BD_CLAIM", "1")
	payload := `{"tool_name":"Bash","tool_input":{"command":"bd update my-1 --claim"}}`
	if got := runHookBDCreateGuard(strings.NewReader(payload)); got != 0 {
		t.Errorf("WYK_ALLOW_BD_CLAIM=1 should bypass; got exit %d", got)
	}
}

func TestBDCreateGuard_BypassEnv(t *testing.T) {
	t.Setenv("WYK_ALLOW_BD_CREATE", "1")
	payload := `{"tool_name":"Bash","tool_input":{"command":"bd create --title x"}}`
	if got := runHookBDCreateGuard(strings.NewReader(payload)); got != 0 {
		t.Errorf("WYK_ALLOW_BD_CREATE=1 should bypass; got exit %d", got)
	}
}

func TestParseCloseRefs(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "single Closes trailer",
			in:   "Subject line\n\nBody.\n\nCloses: bd-42",
			want: []string{"bd-42"},
		},
		{
			name: "Fixes and Resolves both match",
			in:   "Subject\n\nFixes: bd-1\nResolves: bd-2\n",
			want: []string{"bd-1", "bd-2"},
		},
		{
			name: "case-insensitive keyword",
			in:   "CLOSES: bd-1\ncloses: bd-2\nFiXeS: bd-3",
			want: []string{"bd-1", "bd-2", "bd-3"},
		},
		{
			name: "# separator (github-style)",
			in:   "Closes #bd-42",
			want: []string{"bd-42"},
		},
		{
			name: "hierarchical IDs with dots",
			in:   "Closes: would-you-kindly-ma5.4\nFixes: my-proj-abc.1.2",
			want: []string{"would-you-kindly-ma5.4", "my-proj-abc.1.2"},
		},
		{
			name: "duplicates collapsed, order preserved",
			in:   "Closes: bd-1\nCloses: bd-2\nCloses: bd-1",
			want: []string{"bd-1", "bd-2"},
		},
		{
			name: "inline mention not at line start is ignored",
			in:   "We are not going to close it. closes: bd-99 in the middle of a sentence",
			want: nil,
		},
		{
			name: "code-block-like prefix tolerated (> for quotes only)",
			in:   "> Closes: bd-1",
			want: []string{"bd-1"},
		},
		{
			name: "no refs",
			in:   "Just a subject\n\nNo trailers here.",
			want: nil,
		},
		{
			name: "blank message",
			in:   "",
			want: nil,
		},
		{
			// One ID per line is the documented behaviour. A trailer
			// listing multiple IDs is rejected wholesale rather than
			// partially matched — see the closeRefRE comment for why.
			name: "comma-separated IDs on one line are NOT matched (use separate lines)",
			in:   "Subject\n\nCloses: bd-1, bd-2",
			want: nil,
		},
		{
			name: "two separate Closes lines both match",
			in:   "Subject\n\nCloses: bd-1\nCloses: bd-2",
			want: []string{"bd-1", "bd-2"},
		},
		{
			name: "trailing text after ID rejects the line",
			in:   "Closes: bd-1 (we'll handle bd-2 next week)",
			want: nil,
		},
		// A word is not an ID (would-you-kindly-zzqa). Each of these was
		// read as a trailer and handed to `bd close`, which resolves a
		// partial ID: "Fixes CI" closed whichever single issue had "ci"
		// in its hash.
		{
			name: "subject that starts with Fixes is prose",
			in:   "Fixes CI\n\nThe runner image moved.",
			want: nil,
		},
		{
			name: "body line 'fixes it' is prose",
			in:   "Subject\n\nThe retry was racing the close; this\nfixes it\n",
			want: nil,
		},
		{
			name: "body line 'Resolves conflicts' is prose",
			in:   "Merge main\n\nResolves conflicts\n",
			want: nil,
		},
		{
			name: "a bare hash is not an ID",
			in:   "Subject\n\nCloses: ma5",
			want: nil,
		},
		{
			name: "the ID must be on the keyword's own line",
			in:   "Subject\n\nCloses:\n\nwould-you-kindly-ma5 is next",
			want: nil,
		},
		{
			name: "the ID must be on the keyword's own line, single word after",
			in:   "Subject\n\nCloses:\nbd-42",
			want: nil,
		},
		{
			name: "CRLF line endings still match",
			in:   "Subject\r\n\r\nCloses: bd-1\r\nFixes: bd-2\r\n",
			want: []string{"bd-1", "bd-2"},
		},
		{
			name: "indented trailer and tab separator still match",
			in:   "Subject\n\n  Closes:\tbd-7  ",
			want: []string{"bd-7"},
		},
		{
			name: "upper-case ID is lowercased",
			in:   "Closes: BD-42",
			want: []string{"bd-42"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseCloseRefs(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("parseCloseRefs() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestParseCloseRefs_RealWykCommit(t *testing.T) {
	// A real-shaped message from this project. The actual commits we
	// shipped used "Refs: <id>" (no auto-close) and "Closes: <id>"
	// (explicit auto-close) — only the latter should fire.
	msg := `feat(beads): wire bd CLI client

internal/beads/client.go shells out to the bd binary.

Refs: would-you-kindly-8et
Closes: would-you-kindly-ci6`
	got := parseCloseRefs(msg)
	want := []string{"would-you-kindly-ci6"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// `wyk hook post-commit <sha> -C <dir>` must read -C rather than treat
// it as a second positional (would-you-kindly-y6hv). A bad -C then
// fails at the git read (exit 1), which proves the flag was bound.
func TestHookPostCommit_FlagsAfterSHA(t *testing.T) {
	var code int
	_, stderr := captureOutErr(t, func() { code = runHookPostCommit([]string{"HEAD", "-C", "/no/such/dir"}) })
	if code != 1 || !strings.Contains(stderr, "read commit message") {
		t.Errorf("-C after sha: exit %d, stderr %q; want 1 and a git read failure", code, stderr)
	}
	_, stderr = captureOutErr(t, func() { code = runHookPostCommit([]string{"HEAD", "extra"}) })
	if code != 64 || !strings.Contains(stderr, `wyk hook post-commit: unexpected argument "extra" after <commit-sha>`) {
		t.Errorf("extra positional: exit %d, stderr %q", code, stderr)
	}
}

// postCommitStub is the bd slice the post-commit hook touches, with
// call counters so a test can assert a read happened only when a hook
// wanted the close event.
type postCommitStub struct {
	issue     beads.Issue
	showErr   error
	closeErr  error
	showCalls int
	closed    []string
}

func (s *postCommitStub) Show(context.Context, string) (beads.Issue, error) {
	s.showCalls++
	return s.issue, s.showErr
}
func (s *postCommitStub) Close(_ context.Context, id string) error {
	s.closed = append(s.closed, id)
	return s.closeErr
}
func (s *postCommitStub) SetExternalRef(context.Context, string, string) error { return nil }
func (s *postCommitStub) Note(context.Context, string, string) error           { return nil }
func (s *postCommitStub) IssuePrefix(context.Context) (string, error)          { return "wyk", nil }

// gitRepoWithCommit makes a throwaway repo whose HEAD carries msg. Hooks
// are pointed at an empty directory so a user-level core.hooksPath (a
// real wyk post-commit hook, say) cannot run inside the test.
func gitRepoWithCommit(t *testing.T, msg string) string {
	t.Helper()
	dir := t.TempDir()
	noHooks := filepath.Join(dir, "no-hooks")
	if err := os.MkdirAll(noHooks, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "core.hooksPath=" + noHooks}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "--quiet")
	run("commit", "--quiet", "--allow-empty", "-m", msg)
	return dir
}

// withPostCommitStubs swaps both seams the post-commit hook reaches
// through: the bd client and the handoff-hook dispatcher.
func withPostCommitStubs(t *testing.T, c *postCommitStub, d *hooks.Dispatcher) {
	t.Helper()
	prevClient, prevDisp := newPostCommitClient, newHandoffHookDispatcher
	newPostCommitClient = func(string) postCommitClient { return c }
	newHandoffHookDispatcher = func() *hooks.Dispatcher { return d }
	t.Cleanup(func() { newPostCommitClient, newHandoffHookDispatcher = prevClient, prevDisp })
}

// A commit that closes a HUMAN-labelled issue fires the hook's close
// event with the issue as it now is (would-you-kindly-2pwr.6).
func TestHookPostCommit_FiresCloseForHumanIssue(t *testing.T) {
	dir := gitRepoWithCommit(t, "fix: done\n\nCloses: wyk-42")
	c := &postCommitStub{issue: beads.Issue{ID: "wyk-42", Status: "open", Labels: []string{"human", "src:agent"}, ExternalRef: "basicdo:task:1"}}
	r := &stubHookRunner{}
	withPostCommitStubs(t, c, newTestDispatcher(r))

	var code int
	out, _ := captureOutErr(t, func() { code = runHookPostCommit([]string{"HEAD", "-C", dir}) })
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if !reflect.DeepEqual(c.closed, []string{"wyk-42"}) {
		t.Errorf("closed %v, want [wyk-42]", c.closed)
	}
	if !r.called {
		t.Fatal("close event not dispatched for a human-labelled issue")
	}
	if r.payload.Event != hooks.EventClose || r.payload.Actor != hooks.ActorHook {
		t.Errorf("payload event/actor = %s/%s, want close/hook", r.payload.Event, r.payload.Actor)
	}
	if r.payload.Issue == nil || r.payload.Issue.Status != "closed" {
		t.Errorf("payload issue = %+v, want status closed", r.payload.Issue)
	}
	if r.payload.External == nil || r.payload.External.Ref != "basicdo:task:1" {
		t.Errorf("payload external = %+v, want the recorded ref echoed back", r.payload.External)
	}
	if !strings.Contains(out, "closed wyk-42") || !strings.Contains(out, "hook (close)") {
		t.Errorf("stdout = %q, want the close line and the hook line", out)
	}
}

// An agent-owned issue has no external mirror; no event.
func TestHookPostCommit_NoCloseEventForAgentIssue(t *testing.T) {
	dir := gitRepoWithCommit(t, "fix: done\n\nCloses: wyk-7")
	c := &postCommitStub{issue: beads.Issue{ID: "wyk-7", Labels: []string{"src:agent"}}}
	r := &stubHookRunner{}
	withPostCommitStubs(t, c, newTestDispatcher(r))

	captureOutErr(t, func() { runHookPostCommit([]string{"HEAD", "-C", dir}) })
	if r.called {
		t.Error("close event fired for an issue without the human label")
	}
	if len(c.closed) != 1 {
		t.Errorf("closed %v, want exactly one close", c.closed)
	}
}

// With no hook (or one not subscribed to close) the commit pays for no
// extra read: the pre-close `bd show` is skipped entirely.
func TestHookPostCommit_NoHookSkipsTheRead(t *testing.T) {
	dir := gitRepoWithCommit(t, "fix: done\n\nCloses: wyk-42")
	c := &postCommitStub{issue: beads.Issue{ID: "wyk-42", Labels: []string{"human"}}}
	r := &stubHookRunner{}
	withPostCommitStubs(t, c, newTestDispatcher(r, hooks.EventHandoff))

	captureOutErr(t, func() { runHookPostCommit([]string{"HEAD", "-C", dir}) })
	if c.showCalls != 0 {
		t.Errorf("bd show called %d times with no close subscription, want 0", c.showCalls)
	}
	if r.called {
		t.Error("hook fired although its events exclude close")
	}
}

// A failing hook must not make the commit look failed: exit 0, the
// replay command on stderr.
func TestHookPostCommit_HookFailureKeepsExitZero(t *testing.T) {
	dir := gitRepoWithCommit(t, "fix: done\n\nCloses: wyk-42")
	c := &postCommitStub{issue: beads.Issue{ID: "wyk-42", Labels: []string{"human"}}}
	r := &stubHookRunner{err: &hooks.ExecError{ExitCode: 1, Stderr: "api down"}}
	withPostCommitStubs(t, c, newTestDispatcher(r))

	var code int
	_, stderr := captureOutErr(t, func() { code = runHookPostCommit([]string{"HEAD", "-C", dir}) })
	if code != 0 {
		t.Errorf("exit %d, want 0 — the close landed", code)
	}
	if !strings.Contains(stderr, "wyk hook dispatch -C "+dir+" close wyk-42") {
		t.Errorf("stderr = %q, want the replay command", stderr)
	}
}

// A read that fails leaves the close in place and simply fires nothing.
func TestHookPostCommit_ReadFailureStillCloses(t *testing.T) {
	dir := gitRepoWithCommit(t, "fix: done\n\nCloses: wyk-42")
	c := &postCommitStub{showErr: errors.New("dolt busy")}
	r := &stubHookRunner{}
	withPostCommitStubs(t, c, newTestDispatcher(r))

	var code int
	captureOutErr(t, func() { code = runHookPostCommit([]string{"HEAD", "-C", dir}) })
	if code != 0 || len(c.closed) != 1 {
		t.Errorf("exit %d, closed %v; want 0 and one close", code, c.closed)
	}
	if r.called {
		t.Error("hook fired without knowing the labels")
	}
}
