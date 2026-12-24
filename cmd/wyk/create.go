package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
	"github.com/raylytics/would-you-kindly/pkg/handoff"
)

// sessionEnvVar is the environment variable Claude Code exports with the
// current session's ID. `wyk create` reads it to stamp the new issue
// with which conversation filed it — the capture half of the TUI's
// Session column. Empty (e.g. outside Claude Code) means "no session to
// record", which is not an error: the issue is still created.
const sessionEnvVar = "CLAUDE_CODE_SESSION_ID"

// sessionLabelPrefix is the bd label namespace under which the Claude
// session ID is recorded (`session:<id>`). The TUI's Session column
// reads the same prefix (internal/tui.sessionLabelPrefix) — keep the two
// in sync.
const sessionLabelPrefix = "session:"

// sessionLabel returns the `session:<id>` label for a (trimmed) session
// ID, or "" when the ID is empty. Shared by `wyk create` and `wyk handoff
// -create` so any issue filed through wyk records which conversation
// filed it; an empty session (e.g. outside Claude Code) records nothing.
func sessionLabel(session string) string {
	if session == "" {
		return ""
	}
	return sessionLabelPrefix + session
}

// sessionLabelFromEnv is sessionLabel applied to $CLAUDE_CODE_SESSION_ID.
func sessionLabelFromEnv() string {
	return sessionLabel(strings.TrimSpace(os.Getenv(sessionEnvVar)))
}

// debugLogPath resolves where the TUI should tee its debug log, or ""
// to disable. WYK_LOG_FILE sets an explicit path; otherwise WYK_DEBUG
// (any truthy value) enables logging to "wyk-debug.log" in the cwd.
// (would-you-kindly-2vyt)
func debugLogPath() string {
	if p := strings.TrimSpace(os.Getenv("WYK_LOG_FILE")); p != "" {
		return p
	}
	switch strings.TrimSpace(os.Getenv("WYK_DEBUG")) {
	case "", "0", "false", "no", "off":
		return ""
	default:
		return "wyk-debug.log"
	}
}

// createUsage describes `wyk create`. It is intentionally thin: every
// flag is forwarded verbatim to `bd create`, so the authoritative flag
// reference is bd's own (`bd create --help`).
func createUsage(w *os.File) {
	fmt.Fprintln(w, "usage: wyk create <bd create args...>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Thin wrapper over `bd create`: forwards every argument verbatim and adds")
	fmt.Fprintln(w, "the new issue's provenance to the same write — `src:agent` when a Claude")
	fmt.Fprintln(w, "session filed it (else `src:human`), so it matches `wyk inbox` — plus a")
	fmt.Fprintln(w, "`session:<id>` label (from $"+sessionEnvVar+") for the TUI's Session")
	fmt.Fprintln(w, "column. Use it instead of `bd create` so both are applied.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "If bd times out, wyk re-reads before reporting: an issue that landed is")
	fmt.Fprintln(w, "reported as created (exit 0, with a note on stderr), and one that did")
	fmt.Fprintln(w, "not is reported as not filed, so a retry never makes a duplicate.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Examples:")
	fmt.Fprintln(w, `  wyk create --title "Fix the flaky test" --type=bug -a alice`)
	fmt.Fprintln(w, `  wyk create "Quick task" --priority=1`)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Run `bd create --help` for the full flag reference.")
}

// runBDCreateWithLabels is the seam `runCreate` calls to do the actual bd
// work: file the issue (returning its ID) then stamp each non-empty label
// in order. Production wires it to beads.Client; tests swap a stub so they
// can assert the forwarded args + labels without a real bd.
var runBDCreateWithLabels = realBDCreateWithLabels

func realBDCreateWithLabels(dir string, passthrough []string, labels []string) (string, error) {
	c := beads.NewClient()
	c.Dir = dir
	stdin, err := stdinForCreate(passthrough)
	if err != nil {
		return "", err
	}
	return createWithLabels(context.Background(), c, stdin, passthrough, labels)
}

// createStdin is where `wyk create` reads text meant for bd; a var for tests.
var createStdin io.Reader = os.Stdin

// stdinForCreate returns what bd should read as its standard input: the
// whole of wyk's own stdin when the forwarded arguments tell bd to read
// it, nil otherwise. bd was started with no stdin at all, so
// `wyk create "t" --stdin <body.md` filed the issue with an empty
// description and said nothing (would-you-kindly-nlkt).
//
// The text is read here, before the bd call, so the time someone spends
// typing or a slow pipe spends producing it does not count against the
// bd timeout, and the window a timed-out create is re-read from opens
// when bd starts.
func stdinForCreate(passthrough []string) (io.Reader, error) {
	if !readsStdin(passthrough) {
		return nil, nil
	}
	body, err := io.ReadAll(createStdin)
	if err != nil {
		return nil, fmt.Errorf("read stdin: %w", err)
	}
	return bytes.NewReader(body), nil
}

// readsStdin reports whether the forwarded `bd create` arguments ask bd
// to read its standard input: --stdin, or "-" as the file given to
// --body-file or --design-file (`bd create --help`), or to
// --description-file, an alias of --body-file that bd 1.0.4 accepts
// without listing it (roborev #8958).
func readsStdin(passthrough []string) bool {
	if boolFlagOn(passthrough, "--stdin") {
		return true
	}
	for i, a := range passthrough {
		for _, name := range []string{"--body-file", "--description-file", "--design-file"} {
			if a == name+"=-" {
				return true
			}
			if a == name && i+1 < len(passthrough) && passthrough[i+1] == "-" {
				return true
			}
		}
	}
	return false
}

// bdCreator is the slice of beads.Client that createWithLabels needs, so
// tests can assert the forwarded args and per-ID label stamps with a fake.
type bdCreator interface {
	RawRunStdin(ctx context.Context, stdin io.Reader, args []string) ([]byte, error)
	AddLabel(ctx context.Context, id, label string) error
	createdLister
}

// createdLister finds issues filed since a moment that carry given
// labels: how a create whose bd call timed out learns whether it landed.
type createdLister interface {
	ListCreatedSince(ctx context.Context, since time.Time, labels []string) ([]beads.Issue, error)
}

// createClock is the time source for the re-read window; a var for tests.
var createClock = time.Now

// createWindowStart is where the re-read window opens for a create that
// starts now: bd stamps created_at in whole seconds, so open the window a
// little before the call began rather than risk missing the issue.
func createWindowStart() time.Time {
	return createClock().Add(-2 * time.Second).Truncate(time.Second)
}

// createWithLabels files the issue(s) with wyk's labels. stdin is what bd
// reads as its standard input (nil for none; see stdinForCreate).
func createWithLabels(ctx context.Context, c bdCreator, stdin io.Reader, passthrough []string, labels []string) (string, error) {
	// Forward the user's args verbatim. --silent makes bd emit only the
	// new ID on stdout (clean to capture); --dolt-auto-commit=on is the
	// project's mandatory write flag. Add each only if absent so a user
	// who passed it themselves doesn't get a duplicate.
	// bd's --silent is what makes its stdout parseable (bare IDs), so
	// bd always runs with it ON whatever the user passed: a
	// `--silent=false` would hand back the human summary wyk cannot
	// read. The user's own flag decides only wyk's OUTPUT (runCreate).
	stamp := nonEmpty(labels)
	// A single create carries wyk's labels in the same bd write, so it
	// lands whole or not at all: stamping them afterwards is what left
	// issues without src:/session: when a call timed out after the create
	// (would-you-kindly-5zbx). bd merges a repeated --labels with any the
	// caller passed. Batch creates (-f, --graph) keep stamping afterwards:
	// wyk does not rely on bd applying --labels to every issue in a batch.
	batch := createsFromFile(passthrough) || hasFlag(passthrough, "--graph")
	args := []string{"create"}
	for _, a := range passthrough {
		if isFlagNamed(a, "silent") {
			continue
		}
		args = append(args, a)
	}
	args = append(args, "--silent")
	if !hasFlag(passthrough, "--dolt-auto-commit") {
		args = append(args, "--dolt-auto-commit=on")
	}
	// `bd create -f <file>` files several issues and ignores --silent,
	// printing a human summary instead; --json makes it a parseable array
	// so every created issue gets stamped.
	if createsFromFile(passthrough) && !hasFlag(passthrough, "--json") {
		args = append(args, "--json")
	}
	if !batch && len(stamp) > 0 {
		args = append(args, "--labels="+strings.Join(stamp, ","))
	}

	since := createWindowStart()
	out, err := c.RawRunStdin(ctx, stdin, args)
	if err != nil {
		if !errors.Is(err, beads.ErrTimedOut) {
			return "", err
		}
		if batch {
			return "", fmt.Errorf("%w; bd may have filed some or all of the issues anyway, and wyk cannot tell which for a batch create — check `bd list` before retrying", err)
		}
		return recoverTimedOutCreate(c, since, stamp, titleCandidates(passthrough), err)
	}
	ids := parseCreatedIDs(out)
	if len(ids) == 0 {
		// bd exited 0, so it may well have filed something — say so rather
		// than implying nothing was created, or a retry files a duplicate.
		return "", fmt.Errorf("bd create succeeded but wyk could not parse issue IDs from its output, so labels were NOT applied (check `bd list` before retrying): %q", truncOutput(out))
	}
	created := strings.Join(ids, ", ")
	if !batch {
		return created, nil
	}
	for _, id := range ids {
		for _, l := range stamp {
			if lerr := c.AddLabel(ctx, id, l); lerr != nil {
				// The issues exist; only a label stamp failed. Surface which
				// label but return the IDs so the caller can still report the
				// create itself succeeded (partial success).
				return created, fmt.Errorf("created %s but failed to stamp label %q on %s: %w", created, l, id, lerr)
			}
		}
	}
	return created, nil
}

// errLandedAfterTimeout reports a write whose bd call timed out but which
// a re-read shows landed in full. The caller treats it as success and
// prints it as a note, so nobody retries a write that already happened.
type errLandedAfterTimeout struct {
	cause  error
	detail string
}

func (e *errLandedAfterTimeout) Error() string {
	return fmt.Sprintf("bd timed out, but a re-read shows %s (%v)", e.detail, e.cause)
}

func (e *errLandedAfterTimeout) Unwrap() error { return e.cause }

// findLandedCreate re-reads after a timed-out create: the issues created
// since `since` that carry every label in stamp, and among them those
// whose title is one of titles. The read gets a fresh context; the
// client bounds the call itself.
func findLandedCreate(c createdLister, since time.Time, stamp, titles []string) (matched, found []beads.Issue, err error) {
	found, err = c.ListCreatedSince(context.Background(), since, stamp)
	if err != nil {
		return nil, nil, err
	}
	want := map[string]bool{}
	for _, t := range titles {
		if t = strings.TrimSpace(t); t != "" {
			want[t] = true
		}
	}
	for _, i := range found {
		if want[strings.TrimSpace(i.Title)] {
			matched = append(matched, i)
		}
	}
	return matched, found, nil
}

// recoverTimedOutCreate answers "did the create land?" after its bd call
// timed out, instead of reporting a failure that may be false
// (would-you-kindly-5zbx). bd is killed at the deadline, so what a re-read
// sees is final: the issue, labels included, or nothing.
func recoverTimedOutCreate(c createdLister, since time.Time, stamp, titles []string, cause error) (string, error) {
	matched, found, err := findLandedCreate(c, since, stamp, titles)
	if err != nil {
		return "", fmt.Errorf("%w; re-reading to see whether bd filed the issue anyway also failed (%v), so it may exist — check `bd list` before retrying", cause, err)
	}
	if len(matched) > 0 {
		ids := issueIDs(matched)
		return strings.Join(ids, ", "), &errLandedAfterTimeout{cause: cause, detail: "the issue was created with its labels"}
	}
	window := since.UTC().Format(time.RFC3339)
	if len(found) == 0 {
		return "", fmt.Errorf("%w; a re-read found no issue created since %s with labels %s, so bd did not file it and a retry is safe", cause, window, strings.Join(stamp, ","))
	}
	return "", fmt.Errorf("%w; a re-read found %s created since %s with these labels but none with the title given — check before retrying", cause, strings.Join(issueIDs(found), ", "), window)
}

func issueIDs(is []beads.Issue) []string {
	ids := make([]string, len(is))
	for k, i := range is {
		ids[k] = i.ID
	}
	return ids
}

// titleCandidates is every value in a `bd create` argv that could be the
// title: each argument as written, plus the value of a --title=X
// spelling. Matching a re-read issue's title against the whole set
// avoids having to parse which arguments are flag values.
func titleCandidates(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		out = append(out, a)
		bare := strings.TrimLeft(a, "-")
		if v, ok := strings.CutPrefix(bare, "title="); ok && strings.HasPrefix(a, "-") {
			out = append(out, v)
		}
	}
	return out
}

func nonEmpty(ss []string) []string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// truncOutput bounds raw bd output quoted into an error message.
func truncOutput(out []byte) string {
	const maxRunes = 200
	r := []rune(strings.TrimSpace(string(out)))
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return string(r)
}

// createsFromFile reports whether the bd create args use -f/--file in any
// form bd's pflag parser accepts: `-f x`, `-f=x`, `-fx`, `--file x`,
// `--file=x`.
func createsFromFile(args []string) bool {
	for _, a := range args {
		if a == "--file" || strings.HasPrefix(a, "--file=") ||
			(strings.HasPrefix(a, "-f") && !strings.HasPrefix(a, "--")) {
			return true
		}
	}
	return false
}

// parseCreatedIDs extracts the new issues' IDs from `bd create` stdout.
// --silent normally reduces it to the bare ID, but a caller-supplied
// --json wins over --silent and bd prints the full issue object instead —
// which used to be taken verbatim as the "ID", so every label stamp failed
// and the issue landed without its src:/session: provenance. An array
// (`bd create -f` with --json) yields every element's ID. JSON that can't
// be decoded, an issue without an ID, or plain text that can't be a single
// ID (e.g. bd's multi-line "Created N issues" summary) yields nil, so the
// caller reports the create as succeeded with labels NOT applied (quoting
// the raw output) rather than stamping a blob.
func parseCreatedIDs(out []byte) []string {
	trimmed := strings.TrimSpace(string(out))
	type created struct {
		ID string `json:"id"`
	}
	var issues []created
	switch {
	case strings.HasPrefix(trimmed, "{"):
		var issue created
		if json.Unmarshal([]byte(trimmed), &issue) != nil {
			return nil
		}
		issues = []created{issue}
	case strings.HasPrefix(trimmed, "["):
		if json.Unmarshal([]byte(trimmed), &issues) != nil {
			return nil
		}
	case trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n"):
		return nil
	default:
		return []string{trimmed}
	}
	ids := make([]string, 0, len(issues))
	for _, i := range issues {
		if i.ID == "" {
			return nil
		}
		ids = append(ids, i.ID)
	}
	return ids
}

// hasFlag reports whether args contains the given flag in any accepted
// form — -flag, --flag, -flag=value, or --flag=value. Leading dashes on
// both `flag` and each arg are normalised away before comparison, so the
// single-dash form (which Go's flag package also accepts) is detected
// too and we don't append a duplicate that could override an explicit
// value (e.g. a user's `-dolt-auto-commit=off`). Only arguments that
// ARE flags count: a positional or flag value that happens to equal the
// name (`wyk create silent`, `--title silent`) is not the flag.
func hasFlag(args []string, flag string) bool {
	name := strings.TrimLeft(flag, "-")
	for _, a := range args {
		if isFlagNamed(a, name) {
			return true
		}
	}
	return false
}

// isFlagNamed reports whether one argument is the flag `name` in any
// of its spellings (-name, --name, -name=value, --name=value).
func isFlagNamed(arg, name string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	bare := strings.TrimLeft(arg, "-")
	return bare == name || strings.HasPrefix(bare, name+"=")
}

// boolFlagOn reports whether a boolean flag is ON in args, with bd's
// (pflag's) semantics: a bare -name/--name is true, -name=value parses
// the value (`--silent=false` is off), and the last spelling wins.
func boolFlagOn(args []string, flag string) bool {
	name := strings.TrimLeft(flag, "-")
	on := false
	for _, a := range args {
		if !isFlagNamed(a, name) {
			continue
		}
		bare := strings.TrimLeft(a, "-")
		if bare == name {
			on = true
			continue
		}
		v, err := strconv.ParseBool(bare[len(name)+1:])
		on = err == nil && v
	}
	return on
}

// runCreate implements `wyk create`: a thin `bd create` wrapper that
// records the Claude session in a `session:` label so the TUI can show
// which conversation filed each task.
//
// Exit codes: 0 created (session stamped when available); 1 bd error or
// session-stamp failure; 64 usage (-h/--help).
func runCreate(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			createUsage(os.Stdout)
			return 0
		}
	}
	if len(args) == 0 {
		createUsage(os.Stderr)
		return 64
	}

	session := strings.TrimSpace(os.Getenv(sessionEnvVar))
	// Every wyk-filed issue carries a src: provenance label (docs/CONTRACT.md):
	// src:agent when a Claude session filed it, src:human otherwise. Without
	// it an agent-filed task never matches `wyk inbox` (would-you-kindly-voef).
	// The session env var IS the agent-context discriminator. The src: label
	// goes first, then the session:<id> stamp (when in a session).
	labels := []string{srcLabelForSession(session)}
	if sl := sessionLabel(session); sl != "" {
		labels = append(labels, sl)
	}

	// Filing into an unregistered workspace files into a void: every
	// multi-repo view reads the registry (would-you-kindly-afo3). Register
	// BEFORE the write so the notice precedes the "created <id>" line and
	// still lands if bd then fails. Best-effort — never changes the exit
	// code, and a no-op when this isn't a bd workspace at all.
	maybeAutoRegister("wyk create", "", os.Stderr)

	id, err := runBDCreateWithLabels("", args, labels)
	var landed *errLandedAfterTimeout
	if errors.As(err, &landed) {
		// The issue exists, labels and all: report the slow call, then
		// carry on exactly as for a clean create.
		fmt.Fprintln(os.Stderr, "wyk create:", err)
		err = nil
	}
	if id == "" {
		// No ID came back: either bd failed (nothing filed) or bd succeeded
		// with output wyk couldn't parse — err says which.
		fmt.Fprintln(os.Stderr, "wyk create:", err)
		return 1
	}
	// The issue exists. stdout uniformly carries the "created <id>" line
	// regardless of exit code, so a caller parses it the same way whether
	// or not the labels stamped; the error (if any) goes to stderr and only
	// the exit code distinguishes partial success.
	//
	// --silent is bd's scripting contract — "only the new ID on stdout" —
	// and wyk honours it the same way: bare IDs, one per line, nothing
	// else, so `ID=$(wyk create --silent …)` captures an ID and not a
	// banner (would-you-kindly-nvxi). The label summary that the banner
	// carried is implied by the exit code; a partial stamp still reports
	// its error on stderr.
	silent := boolFlagOn(args, "--silent")
	switch {
	case err != nil:
		// Partial success: created, but a label didn't stamp.
		if silent {
			fmt.Println(silentIDs(id))
		} else {
			fmt.Printf("wyk create: created %s (labels NOT fully stamped)\n", id)
		}
		fmt.Fprintln(os.Stderr, "wyk create:", err)
		return 1
	case silent:
		fmt.Println(silentIDs(id))
	default:
		fmt.Printf("wyk create: created %s (%s)\n", id, displayLabels(labels))
	}
	return 0
}

// silentIDs renders the created IDs for --silent output: one per line,
// which is what bd itself prints for a single create and what a shell
// loop over a multi-issue (-f) create would expect. createWithLabels
// joins several IDs with ", " for the banner; split that back apart.
func silentIDs(joined string) string {
	return strings.ReplaceAll(joined, ", ", "\n")
}

// displayLabels renders the stamped labels for the success line, shortening
// any session:<id> to its leading 8 chars so a full session ID doesn't land
// on stdout / in logs — the full value is still stamped on the issue. Keeps
// the short-display behavior a prior commit added while now also surfacing
// the src: provenance label.
func displayLabels(labels []string) string {
	out := make([]string, len(labels))
	for i, l := range labels {
		if id, ok := strings.CutPrefix(l, sessionLabelPrefix); ok && len(id) > 8 {
			out[i] = sessionLabelPrefix + id[:8]
			continue
		}
		out[i] = l
	}
	return strings.Join(out, ", ")
}

// srcLabelForSession returns the provenance label for a create: src:agent
// when a Claude session ID is present (an agent is filing), src:human
// otherwise. Mirrors the agent/person split in docs/CONTRACT.md.
func srcLabelForSession(session string) string {
	if session != "" {
		return handoff.SrcAgentLabel
	}
	return handoff.SrcHumanLabel
}
