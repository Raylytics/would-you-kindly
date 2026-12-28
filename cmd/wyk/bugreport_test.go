package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/raylytics/would-you-kindly/internal/registry"
)

// TestBugreportEnv_Allowlist pins that the environment capture is a strict
// allowlist: WYK_*/XDG_* and the named vars are included, and an unrelated
// (potentially secret-bearing) var is never dumped.
func TestBugreportEnv_Allowlist(t *testing.T) {
	t.Setenv("WYK_DEFAULT_SCOPE", "cwd")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("SECRET_TOKEN", "do-not-leak")
	got := strings.Join(bugreportEnv(), "\n")
	for _, want := range []string{"WYK_DEFAULT_SCOPE=cwd", "NO_COLOR=1"} {
		if !strings.Contains(got, want) {
			t.Errorf("bugreportEnv missing allowlisted %q; got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "SECRET_TOKEN") || strings.Contains(got, "do-not-leak") {
		t.Errorf("bugreportEnv leaked a non-allowlisted var; got:\n%s", got)
	}
}

// TestWriteBugreport_SectionsConfigAndLogTail pins the report shape: the
// headers, version, the dumped config.json, and the tail of the crash log.
func TestWriteBugreport_SectionsConfigAndLogTail(t *testing.T) {
	cfgHome := t.TempDir()
	stateHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_STATE_HOME", stateHome)

	// Seed a config.json so the config section dumps real content.
	cfgPath := filepath.Join(cfgHome, "wyk", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"version":1,"compact_json":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed a crash log so the tail section has content.
	crashPath := filepath.Join(stateHome, "wyk", "crash.log")
	if err := os.MkdirAll(filepath.Dir(crashPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(crashPath, []byte("line-a\nline-b\nCRASH-MARKER\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var b strings.Builder
	writeBugreport(&b, 2)
	got := b.String()

	for _, want := range []string{
		"# wyk bug report", "version:",
		"## environment", "## doctor",
		"## config.json", "compact_json",
		"## crash log", "CRASH-MARKER",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report missing %q; full report:\n%s", want, got)
		}
	}
	// -tail 2 should have dropped the first crash-log line.
	if strings.Contains(got, "line-a") {
		t.Errorf("tail=2 should have trimmed the oldest crash line; got:\n%s", got)
	}
}

// TestRunBugreport_WritesFile pins the -o path.
func TestRunBugreport_WritesFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	out := filepath.Join(t.TempDir(), "report.txt")
	if code := runBugreport([]string{"-o", out, "-tail", "0"}); code != 0 {
		t.Fatalf("runBugreport exit %d, want 0", code)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("report file not written: %v", err)
	}
	if !strings.Contains(string(b), "# wyk bug report") {
		t.Fatalf("report file missing header:\n%s", b)
	}
}

// TestRunBugreport_UsageError: a trailing positional is a usage error (64).
func TestRunBugreport_UsageError(t *testing.T) {
	if code := runBugreport([]string{"extra-arg"}); code != 64 {
		t.Fatalf("runBugreport with a positional exit %d, want 64", code)
	}
}

// TestRunBugreport_WriteFailure: an unwritable -o target exits 1.
func TestRunBugreport_WriteFailure(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// A path whose parent is a regular file can't be created.
	notADir := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(notADir, "report.txt")
	if code := runBugreport([]string{"-tail", "0", "-o", bad}); code != 1 {
		t.Fatalf("runBugreport to an unwritable -o exit %d, want 1", code)
	}
}

// TestWriteBugreport_DebugLogSection: with WYK_DEBUG set, the report
// includes the debug-log tail section (exercises the debugLogPath()!="" branch).
func TestWriteBugreport_DebugLogSection(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("WYK_DEBUG", "1")
	var b strings.Builder
	writeBugreport(&b, 10)
	if !strings.Contains(b.String(), "## debug log") {
		t.Fatalf("expected a debug-log section when WYK_DEBUG is set; got:\n%s", b.String())
	}
}

// TestWriteBugreport_DoctorMultilineIndented: multi-line doctor details
// (the always-present handoff stanza) must be indented, not flush-left, so
// the report's structure holds (roborev on w5bf.3).
func TestWriteBugreport_DoctorMultilineIndented(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var b strings.Builder
	writeBugreport(&b, 0)
	// The handoff-convention check carries a multi-line detail; every one
	// of its continuation lines should be indented under the doctor section.
	inDoctor := false
	for _, line := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(line, "## ") {
			inDoctor = strings.Contains(line, "doctor")
			continue
		}
		if inDoctor && line != "" && !strings.HasPrefix(line, "  ") {
			t.Fatalf("doctor section line is flush-left (not indented): %q", line)
		}
	}
}

// A report is pasted into public issues: the home directory, registered
// repos' paths and names, the git user name, remote URL paths and Dolt
// database names must not be in it by default.
func TestRedactReport(t *testing.T) {
	pv := reportPrivate{
		home: "/Users/pat",
		repos: []registry.Repo{
			{Name: "acme-billing", Path: "/Users/pat/work/acme-billing"},
			{Name: "acme-billing-web", Path: "/Users/pat/work/acme-billing/web"},
			{Name: "api", Path: "/srv/api"},
			{Name: "repo", Path: "/Users/pat/repo"},
		},
		gitUser: "Pat Example",
	}
	in := strings.Join([]string{
		"[PASS] /Users/pat/work/acme-billing/web/.beads",
		"[PASS] /Users/pat/work/acme-billing/.beads",
		"[WARN] acme-billing: slow; acme-billing-web: ok; repo: ok",
		"bd show acme-billing-x1y2 in /srv/api failed",
		"git user.name = Pat Example",
		"config at /Users/pat/.config/wyk/config.json",
		"remote git+ssh://git@github.com/patco/secret-project.git — ok",
		"remote https://example.com:8443/patco/other.git",
		".beads/embeddeddolt/secret_project",
		"the api package and the wyk binary",
	}, "\n")
	got, red := redactReport(in, pv)
	for _, leak := range []string{"/Users/pat", "acme-billing", "Pat Example", "patco", "secret-project", "secret_project", "other.git", "/srv/api"} {
		if strings.Contains(got, leak) {
			t.Errorf("redacted report still contains %q:\n%s", leak, got)
		}
	}
	for _, want := range []string{
		"[PASS] <repo-2>/.beads",                     // the nested repo, not <repo-1>/web
		"[PASS] <repo-1>/.beads",                     // its parent
		"<repo-1>: slow; <repo-2>: ok; <repo-4>: ok", // adjacent names, and a repo named "repo"
		"bd show <repo-1>-x1y2 in <repo-3>",          // an issue id keeps its suffix
		"git user.name = <git-user>",
		"~/.config/wyk/config.json",
		"git+ssh://github.com/<remote>",
		"https://example.com:8443/<remote>",
		"embeddeddolt/<db>",
		"the api package and the wyk binary", // a short name is not replaced in prose
	} {
		if !strings.Contains(got, want) {
			t.Errorf("redacted report missing %q:\n%s", want, got)
		}
	}
	if red.repos != 4 || !red.home || !red.gitUser {
		t.Errorf("redaction counts = %+v, want 4 repos, home and git user", red)
	}
}

// -o lists what the report holds before writing it, writes it readable
// by the owner only, and -full keeps what the default leaves out.
func TestRunBugreport_ContentsModeAndFull(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// A named directory: the registry names a repo after its folder, and
	// a temp dir's own name ("001") is too short to be worth replacing.
	ws := filepath.Join(mkWorkspace(t), "acme-billing")
	if err := os.MkdirAll(filepath.Join(ws, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := runRegistry([]string{"add", ws}); code != 0 {
		t.Fatalf("registry add exit %d", code)
	}
	name := filepath.Base(ws)

	out := filepath.Join(t.TempDir(), "report.txt")
	// A report left by an older wyk as 0644 is tightened too.
	if err := os.WriteFile(out, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout := captureStdout(t, func() {
		if code := runBugreport([]string{"-o", out, "-tail", "0"}); code != 0 {
			t.Fatalf("runBugreport exit %d", code)
		}
	})
	if !strings.Contains(stdout, "## contents (read before sharing)") || !strings.Contains(stdout, "repos.json") {
		t.Errorf("-o should list what the report holds before writing it; stdout:\n%s", stdout)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("report mode = %o, want 600", got)
	}
	b, _ := os.ReadFile(out)
	if strings.Contains(string(b), ws) || strings.Contains(string(b), name) {
		t.Errorf("default report names the registered repo %s:\n%s", ws, b)
	}
	if !strings.Contains(string(b), "<repo-1>") {
		t.Errorf("default report should show the repo as <repo-1>:\n%s", b)
	}

	full := captureStdout(t, func() {
		if code := runBugreport([]string{"-full", "-tail", "0"}); code != 0 {
			t.Fatalf("runBugreport -full exit %d", code)
		}
	})
	if !strings.Contains(full, ws) || !strings.Contains(full, "left out: nothing (-full)") {
		t.Errorf("-full should keep the repo path and say nothing was left out:\n%s", full)
	}
}

// A sign-in in a URL is removed whether or not a path follows it.
func TestRedactReport_URLCredentials(t *testing.T) {
	in := "origin https://pat:ghp_tokenvalue@example.com/acme/app.git\nproxy https://pat:hunter2@proxy.example.com\nssh git+ssh://git@github.com/acme/app.git"
	got, _ := redactReport(in, reportPrivate{})
	for _, leak := range []string{"ghp_tokenvalue", "hunter2", "pat:", "acme"} {
		if strings.Contains(got, leak) {
			t.Errorf("redacted report still contains %q:\n%s", leak, got)
		}
	}
	for _, want := range []string{"https://example.com/<remote>", "https://proxy.example.com", "git+ssh://github.com/<remote>"} {
		if !strings.Contains(got, want) {
			t.Errorf("redacted report missing %q:\n%s", want, got)
		}
	}
}

// A registry that cannot be parsed is left out, not pasted verbatim: its
// paths and names are unknown, so nothing else could hide them.
func TestRunBugreport_UnparseableRegistryIsOmitted(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(cfg, "wyk"), 0o755); err != nil {
		t.Fatal(err)
	}
	broken := `{"version":1,"repos":[{"name":"acme-billing","path":"/work/acme-billing"},]}`
	if err := os.WriteFile(filepath.Join(cfg, "wyk", "repos.json"), []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	got := captureStdout(t, func() {
		if code := runBugreport([]string{"-tail", "0"}); code != 0 {
			t.Fatalf("runBugreport exit %d", code)
		}
	})
	_, section, _ := strings.Cut(got, "\n## repos.json\n")
	if strings.Contains(section, "acme-billing") {
		t.Errorf("an unparseable repos.json must not be pasted into the report:\n%s", section)
	}
	if !strings.Contains(got, "could not be parsed, so it is left out") || !strings.Contains(got, "NOT left out") {
		t.Errorf("the report should say repos.json was omitted and what could not be hidden:\n%s", got)
	}
}

// A password may hold characters that end a URL in prose. None of it may
// survive, with or without a path after the host.
func TestRedactReport_URLCredentialsWithPunctuation(t *testing.T) {
	for _, pw := range []string{"pa,ss", "pa)ss", "pa'ss", `pa"ss`, "p@ss@word"} {
		for _, tail := range []string{"", "/acme/app.git"} {
			in := "origin https://pat:" + pw + "@example.com" + tail + " (fetch)"
			got, _ := redactReport(in, reportPrivate{})
			if strings.Contains(got, "pat") || strings.Contains(got, "ss") || strings.Contains(got, "word") {
				t.Errorf("password %q, tail %q: sign-in survived in %q", pw, tail, got)
			}
			if !strings.Contains(got, "https://example.com") {
				t.Errorf("password %q, tail %q: host lost in %q", pw, tail, got)
			}
		}
	}
}

// Every URL scheme is reduced, not only the ones git uses: a Dolt remote
// may be a bucket, whose name is as private as a repository path.
func TestRedactReport_OtherURLSchemes(t *testing.T) {
	in := strings.Join([]string{
		"origin aws://[acme-table:acme-bucket]/billing",
		"backup gs://acme-backups/dolt/billing,",
		`"remote": "oci://acme-registry/billing",`,
		"local file:///Users/pat/work/acme.git",
		"docs https://example.com/",
		"see (https://example.com/acme/app).",
	}, "\n")
	got, _ := redactReport(in, reportPrivate{})
	for _, leak := range []string{"acme", "billing", "/Users/pat"} {
		if strings.Contains(got, leak) {
			t.Errorf("redacted report still contains %q:\n%s", leak, got)
		}
	}
	for _, want := range []string{
		"origin aws://<remote>",
		"backup gs://<remote>,",
		`"remote": "oci://<remote>",`,
		"local file://<remote>",
		"docs https://example.com/",
		"see (https://example.com/<remote>).",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("redacted report missing %q:\n%s", want, got)
		}
	}
}

// The version is in the report's header, above the contents list.
func TestRunBugreport_VersionComesBeforeContents(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	got := captureStdout(t, func() {
		if code := runBugreport([]string{"-tail", "0"}); code != 0 {
			t.Fatalf("runBugreport exit %d", code)
		}
	})
	if !strings.HasPrefix(got, "# wyk bug report\nversion: ") {
		t.Errorf("report should open with the header and the version line:\n%.200s", got)
	}
	v, c, e := strings.Index(got, "version:"), strings.Index(got, "## contents"), strings.Index(got, "## environment")
	if v >= c || c >= e {
		t.Errorf("want version, then contents, then environment; offsets %d, %d, %d", v, c, e)
	}
}

// The host of a URL is shown only when it is certain which part is the
// host. A sign-in whose password holds / ? or #, a query string and a
// fragment are all places a secret can sit.
func TestRedactReportURL_FailsClosed(t *testing.T) {
	for in, want := range map[string]string{
		"https://example.com/acme/app.git":        "https://example.com/<remote>",
		"https://example.com:8443/acme":           "https://example.com:8443/<remote>",
		"git+ssh://git@github.com/acme/app.git":   "git+ssh://github.com/<remote>",
		"https://example.com":                     "https://example.com",
		"https://example.com/":                    "https://example.com/",
		"https://[::1]:8080/x":                    "https://[::1]:8080/<remote>",
		"https://pat:pa/ss@example.com/acme":      "https://<remote>",
		"https://pat:pa?ss@example.com/acme":      "https://<remote>",
		"https://pat:pa#ss@example.com":           "https://<remote>",
		"https://example.com?token=s3cret":        "https://example.com/<remote>",
		"https://example.com#access_token=s3cret": "https://example.com/<remote>",
		"https://example.com/cb?token=s3cret":     "https://example.com/<remote>",
		"https://pat:s3cret":                      "https://<remote>",
		"https://exa mple":                        "https://exa mple",
		"gs://acme-bucket/x?token=s3cret":         "gs://<remote>",
		"https://example.com/acme/app.git).":      "https://example.com/<remote>).",
	} {
		if strings.Contains(in, " ") {
			continue // not one token; the report pattern would not pass it whole
		}
		got := redactReportURL(in)
		if got != want {
			t.Errorf("redactReportURL(%q) = %q, want %q", in, got, want)
		}
		for _, leak := range []string{"pat", "pa", "s3cret", "acme", "token"} {
			if strings.Contains(got, leak) {
				t.Errorf("redactReportURL(%q) = %q still contains %q", in, got, leak)
			}
		}
	}
}
