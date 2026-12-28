package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/raylytics/would-you-kindly/internal/registry"
	"github.com/raylytics/would-you-kindly/internal/wykconfig"
)

// bugreportEnvNames are the non-prefixed environment variables worth
// including in a report. Combined with the WYK_ / XDG_ prefix sweep, this
// is a strict allowlist — we never dump the full environment, so secrets
// (tokens, keys) in unrelated vars can't leak into a pasted report.
var bugreportEnvNames = []string{"NO_COLOR", "BEADS_ACTOR", "EDITOR", "TERM", "COLORTERM"}

// runBugreport implements `wyk bugreport`: a one-shot, pasteable capture
// of everything useful for triaging a field bug — wyk version, the
// allowlisted environment, the full `wyk doctor` verdicts (which runs the
// live per-repo bd probes), the config + registry files, and the tail of
// the crash/debug logs. Prints to stdout by default; -o writes a file.
//
// A report is made to be pasted into a public issue, so by default it
// leaves out what identifies the machine and the user's other work: the
// home directory, every registered repo's path and name, and the git
// user name (redactReport). -full keeps them, for a report that stays
// private. The report opens with a list of what it holds, and with -o
// that list is printed before the file is written, so the user sees what
// they are about to attach.
//
// Exit codes: 0 success, 1 write failure, 64 usage error.
func runBugreport(args []string) int {
	fs := flag.NewFlagSet("bugreport", flag.ContinueOnError)
	fs.Usage = subcommandUsage(fs, "bugreport")
	tail := fs.Int("tail", 50, "lines of the crash/debug logs to include (0 omits them)")
	outPath := fs.String("o", "", "write the report to this file instead of stdout")
	full := fs.Bool("full", false, "keep the home directory, registered repo paths and names, and the git user name (left out by default; use only for a report that stays private)")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: "+usageLine("bugreport"))
		return 64
	}

	var b strings.Builder
	writeBugreport(&b, *tail)
	body := b.String()
	var red reportRedaction
	if !*full {
		body, red = redactReport(body, reportPrivateValues())
	}
	contents := bugreportContents(body, red, *full)
	// Header and version line first, then the contents list.
	head, rest := body, ""
	if i := strings.Index(body, "\n\n"); i >= 0 {
		head, rest = body[:i+1], body[i+1:]
	}
	report := head + contents + rest

	if *outPath != "" {
		// Before the write: this is what the file will hold.
		fmt.Print(contents)
		// Owner-only: even redacted, it holds log tails and config.
		if err := os.WriteFile(*outPath, []byte(report), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "wyk bugreport:", err)
			return 1
		}
		// WriteFile keeps the mode of a file that already existed.
		_ = os.Chmod(*outPath, 0o600)
		fmt.Printf("wrote bug report to %s — read it before you share it\n", *outPath)
		return 0
	}
	fmt.Print(report)
	return 0
}

var (
	reportURLRE    = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S+`)
	reportDoltDBRE = regexp.MustCompile(`(embeddeddolt/)[^\s/"',)]+`)
)

// reportHostSchemes are the URL schemes whose authority is a host name,
// which a triager needs and which names nothing private. For any other
// scheme (Dolt's aws://[table:bucket]/db, gs://bucket/path, oci://…) the
// part after :// is itself a bucket or account name, so all of it goes.
var reportHostSchemes = map[string]bool{
	"http": true, "https": true, "ssh": true, "git": true,
	"git+ssh": true, "git+https": true, "git+http": true,
}

// reportHostRE is a plain host with an optional port: the only form of
// authority a report shows.
var reportHostRE = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?|\[[0-9A-Fa-f:.]+\])(?::[0-9]{1,5})?$`)

// redactReportURL reduces one URL to scheme://host/<remote>, and to
// scheme://<remote> whenever it is not certain which part is the host.
//
// Pulling a sign-in out of a URL by pattern is where this went wrong
// three times: a password may hold @ , ) ' " / ? or #, and each rule
// that stopped at one of them left the rest in the report. So the rule
// is the other way round. The host is shown only when what is left
// after the last @ of the authority is a plain host[:port] AND nothing
// after the authority contains an @ (which would mean the real
// authority ended later than it looked). Anything else shows no part of
// the URL but its scheme.
//
// Closing punctuation that followed the URL in the text is kept.
func redactReportURL(u string) string {
	scheme, rest, _ := strings.Cut(u, "://")
	body := strings.TrimRight(rest, `"',);.`)
	tail := rest[len(body):]
	hidden := scheme + "://<remote>" + tail
	if !reportHostSchemes[strings.ToLower(scheme)] {
		return hidden
	}
	authority, after := body, ""
	if i := strings.IndexAny(body, "/?#"); i >= 0 {
		authority, after = body[:i], body[i:]
	}
	if strings.Contains(after, "@") {
		return hidden
	}
	if i := strings.LastIndex(authority, "@"); i >= 0 {
		authority = authority[i+1:]
	}
	if !reportHostRE.MatchString(authority) {
		return hidden
	}
	switch after {
	case "":
		return scheme + "://" + authority + tail
	case "/":
		return scheme + "://" + authority + "/" + tail
	}
	return scheme + "://" + authority + "/<remote>" + tail
}

// reportPrivate is what a default report leaves out.
type reportPrivate struct {
	home    string
	repos   []registry.Repo
	gitUser string
	// reposUnknown: repos.json exists but could not be read or parsed, so
	// the names and paths in it are not known and cannot be replaced.
	reposUnknown bool
}

// reportPrivateValues gathers them from this machine. Each is
// best-effort: a value that cannot be read is simply not redacted.
func reportPrivateValues() reportPrivate {
	var pv reportPrivate
	pv.home, _ = os.UserHomeDir()
	if regPath, err := registry.DefaultPath(); err == nil {
		reg, err := registry.Load(regPath)
		if err == nil {
			pv.repos = reg.Repos
		} else {
			pv.reposUnknown = true
		}
	}
	pv.gitUser = strings.TrimSpace(gitConfigValue("user.name"))
	return pv
}

// reportRedaction counts what redactReport replaced, for the contents
// list.
type reportRedaction struct {
	repos   int
	home    bool
	gitUser bool
	// reposOmitted: the repos.json section was dropped (reposUnknown).
	reposOmitted bool
}

// redactReport replaces the private values in a rendered report:
//
//   - each registered repo's path and name become <repo-N>, N being its
//     position in repos.json, so two lines about one repo still read as
//     one repo. An issue id keeps its suffix (<repo-3>-ef5t), because bd
//     prefixes ids with the repo name;
//   - the home directory becomes ~;
//   - the git user name becomes <git-user>;
//   - the path of a remote URL becomes <remote> and a Dolt database
//     directory name <db>.
//
// Names shorter than four characters are left alone: replacing "api" or
// "bd" wherever it appears would make the report unreadable and hide
// nothing a path does not already show.
func redactReport(s string, pv reportPrivate) (string, reportRedaction) {
	var red reportRedaction
	if pv.reposUnknown {
		// Fail closed: a registry that cannot be parsed would otherwise
		// be pasted verbatim, with every path and name in it.
		s = dropReportSection(s, "repos.json", "  (could not be parsed, so it is left out; -full includes it as it is)")
		red.reposOmitted = true
	}
	// Placeholders go in as NUL-delimited tokens and are rendered last,
	// so a repo named "repo" cannot rewrite an earlier <repo-N>.
	token := func(i int) string { return fmt.Sprintf("\x00%d\x00", i) }

	order := make([]int, len(pv.repos))
	for i := range order {
		order[i] = i
	}
	// Longest path first: a repo nested inside another must not be cut
	// short by its parent's replacement.
	sort.SliceStable(order, func(a, b int) bool {
		return len(pv.repos[order[a]].Path) > len(pv.repos[order[b]].Path)
	})
	for _, i := range order {
		if p := pv.repos[i].Path; len(p) > 1 && strings.Contains(s, p) {
			s = strings.ReplaceAll(s, p, token(i))
		}
	}
	if len(pv.home) > 1 && strings.Contains(s, pv.home) {
		s = strings.ReplaceAll(s, pv.home, "~")
		red.home = true
	}
	sort.SliceStable(order, func(a, b int) bool {
		return len(pv.repos[order[a]].Name) > len(pv.repos[order[b]].Name)
	})
	for _, i := range order {
		name := pv.repos[i].Name
		if len(name) < 4 {
			continue
		}
		re, err := regexp.Compile(`(^|[^A-Za-z0-9_\x00-])` + regexp.QuoteMeta(name) + `($|[^A-Za-z0-9_])`)
		if err != nil {
			continue
		}
		// Twice: adjacent matches share a boundary character, which the
		// first pass consumes.
		for range 2 {
			s = re.ReplaceAllString(s, "${1}"+token(i)+"${2}")
		}
	}
	// A remote URL names the hosting account and the repository, and a
	// Dolt database directory is named after the project, whether or not
	// that project is registered here. Keep the scheme and host, which
	// are what a triager needs.
	s = reportURLRE.ReplaceAllStringFunc(s, redactReportURL)
	s = reportDoltDBRE.ReplaceAllString(s, "${1}<db>")
	if len(pv.gitUser) >= 3 && strings.Contains(s, pv.gitUser) {
		s = strings.ReplaceAll(s, pv.gitUser, "<git-user>")
		red.gitUser = true
	}
	for i := range pv.repos {
		if t := token(i); strings.Contains(s, t) {
			s = strings.ReplaceAll(s, t, fmt.Sprintf("<repo-%d>", i+1))
			red.repos++
		}
	}
	return s, red
}

// dropReportSection replaces the body of the "## <name>" section with
// one marker line.
func dropReportSection(s, name, marker string) string {
	lines := strings.Split(s, "\n")
	var out []string
	skipping := false
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			skipping = line == "## "+name
			out = append(out, line)
			if skipping {
				out = append(out, marker, "")
			}
			continue
		}
		if !skipping {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// bugreportContents is the list that opens a report: each section with
// its size, what was left out, and what was not, so the user can decide
// whether to share it without reading every line first.
func bugreportContents(body string, red reportRedaction, full bool) string {
	var b strings.Builder
	b.WriteString("\n## contents (read before sharing)\n")
	name, n := "", 0
	flush := func() {
		if name != "" {
			fmt.Fprintf(&b, "  %-34s %d line(s)\n", name, n)
		}
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "## ") {
			flush()
			name, n = strings.TrimPrefix(line, "## "), 0
			continue
		}
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	flush()
	if full {
		b.WriteString("  left out: nothing (-full). Paths, repo names and the git user name are included.\n")
	} else {
		var out []string
		if red.home {
			out = append(out, "the home directory (shown as ~)")
		}
		if red.repos > 0 {
			out = append(out, fmt.Sprintf("the paths and names of %d registered repo(s) (shown as <repo-N>)", red.repos))
		}
		if red.gitUser {
			out = append(out, "the git user name (shown as <git-user>)")
		}
		out = append(out, "sign-in details and paths in remote URLs, and Dolt database names")
		if red.reposOmitted {
			out = append(out, "repos.json itself, which could not be parsed. NOT left out: repo paths and names in the other sections, because they are not known; read the doctor section and the log tails before sharing")
		}
		fmt.Fprintf(&b, "  left out: %s. -full keeps them.\n", strings.Join(out, "; "))
	}
	b.WriteString("  still included: the log tails hold bd command lines, which can carry issue ids, titles and text;\n")
	b.WriteString("    config.json holds the handoff hook command. The environment is an allowlist (WYK_*, XDG_*, a few named vars).\n")
	return b.String()
}

// writeBugreport renders the full report into w. Pure-ish (reads files +
// env + runs doctor) so it can be unit-tested by inspecting the string.
func writeBugreport(w io.Writer, tail int) {
	fmt.Fprintln(w, "# wyk bug report")
	fmt.Fprintf(w, "version: %s\n", versionString())

	fmt.Fprintln(w, "\n## environment")
	for _, kv := range bugreportEnv() {
		fmt.Fprintf(w, "  %s\n", kv)
	}

	fmt.Fprintln(w, "\n## doctor")
	for _, c := range collectDoctorChecks() {
		// Mirror the doctor text renderer (doctor.go): honor leadingBlank
		// and indent each line of a multi-line detail, so a check with a
		// multi-line stanza (the always-present handoff/update blocks)
		// doesn't land flush-left and break the report's indentation.
		if c.leadingBlank {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "  [%s] %s\n", c.status, c.name)
		if c.detail != "" {
			for _, line := range strings.Split(c.detail, "\n") {
				fmt.Fprintf(w, "         %s\n", line)
			}
		}
	}

	fmt.Fprintln(w, "\n## config.json")
	writeFileSection(w, configPathForReport())
	fmt.Fprintln(w, "\n## repos.json")
	writeFileSection(w, registryPathForReport())

	if tail > 0 {
		fmt.Fprintf(w, "\n## bd error log (last %d lines)\n", tail)
		writeFileTail(w, errorLogPath(), tail)
		fmt.Fprintf(w, "\n## crash log (last %d lines)\n", tail)
		writeFileTail(w, crashLogPath(), tail)
		if dbg := debugLogPath(); dbg != "" {
			fmt.Fprintf(w, "\n## debug log (last %d lines)\n", tail)
			writeFileTail(w, dbg, tail)
		}
	}
}

// bugreportEnv returns the allowlisted environment as "KEY=value" lines,
// sorted for deterministic output.
func bugreportEnv() []string {
	named := make(map[string]bool, len(bugreportEnvNames))
	for _, n := range bugreportEnvNames {
		named[n] = true
	}
	var out []string
	for _, e := range os.Environ() {
		key, _, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(key, "WYK_") || strings.HasPrefix(key, "XDG_") || named[key] {
			out = append(out, e)
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		out = []string{"(none set)"}
	}
	return out
}

// configPathForReport / registryPathForReport resolve the two state-file
// paths, swallowing the (rare) path-resolution error to a sentinel string
// so the report still renders rather than aborting.
func configPathForReport() string {
	p, err := wykconfig.DefaultPath()
	if err != nil {
		return ""
	}
	return p
}

func registryPathForReport() string {
	p, err := registry.DefaultPath()
	if err != nil {
		return ""
	}
	return p
}

// writeFileSection dumps a small state file verbatim, or a clear marker
// when it's absent/unreadable. Used for config.json and repos.json, which
// are small and carry no secrets.
func writeFileSection(w io.Writer, path string) {
	if path == "" {
		fmt.Fprintln(w, "  (path could not be resolved)")
		return
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(w, "  (not present: %s)\n", path)
		return
	}
	if err != nil {
		fmt.Fprintf(w, "  (unreadable: %v)\n", err)
		return
	}
	fmt.Fprintf(w, "  # %s\n", path)
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		fmt.Fprintf(w, "  %s\n", line)
	}
}

// writeFileTail writes the last n lines of path, or a marker when it's
// absent. Reads the whole file (logs are bounded once rotation lands and
// are small in practice) then slices the tail.
func writeFileTail(w io.Writer, path string, n int) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(w, "  (none: %s)\n", path)
		return
	}
	if err != nil {
		fmt.Fprintf(w, "  (unreadable: %v)\n", err)
		return
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for _, line := range lines {
		fmt.Fprintf(w, "  %s\n", line)
	}
}
