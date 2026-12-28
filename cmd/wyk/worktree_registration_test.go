package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mkRepoWithWorktree builds a real git repository holding a bd workspace
// and one linked worktree of it, outside the main checkout. ownBeads
// gives the worktree a .beads/ directory of its own, as a checkout of
// tracked .beads/ files does. Both paths are symlink-resolved.
func mkRepoWithWorktree(t *testing.T, ownBeads bool) (main, wt string) {
	t.Helper()
	main = mustResolve(t, gitInit(t))
	if err := os.MkdirAll(filepath.Join(main, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", main, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("commit", "--quiet", "--allow-empty", "-m", "init")
	wt = filepath.Join(mustResolve(t, t.TempDir()), "wt")
	git("worktree", "add", "--quiet", wt)
	if ownBeads {
		if err := os.MkdirAll(filepath.Join(wt, ".beads"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return main, wt
}

// A linked worktree of a registered repo is that repo: doctor must pass
// it, whether or not the worktree carries .beads/ files of its own.
func TestCheckCwdRegistered_WorktreeOfRegisteredRepoPasses(t *testing.T) {
	for _, ownBeads := range []bool{false, true} {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		main, wt := mkRepoWithWorktree(t, ownBeads)
		if code := runRegistry([]string{"add", main}); code != 0 {
			t.Fatalf("registry add exit %d", code)
		}
		t.Chdir(wt)
		c, ok := checkCwdRegistered()
		if !ok || c.status != statusPass {
			t.Errorf("ownBeads=%v: got ok=%v status=%v detail=%q, want PASS", ownBeads, ok, c.status, c.detail)
		}
	}
}

// Unregistered: the remedy names the main checkout, never the worktree,
// and -fix registers the main checkout once.
func TestCwdRegistration_FromWorktreeTargetsMainCheckout(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	main, wt := mkRepoWithWorktree(t, true)
	t.Chdir(wt)

	c, ok := checkCwdRegistered()
	if !ok || c.status != statusFail {
		t.Fatalf("got ok=%v status=%v, want FAIL", ok, c.status)
	}
	if !strings.Contains(c.detail, "wyk registry add "+main) || strings.Contains(c.detail, wt) {
		t.Errorf("remedy should name the main checkout %s only: %q", main, c.detail)
	}

	reg, regPath, err := loadRegistryForCmd()
	if err != nil {
		t.Fatal(err)
	}
	if registered, failed := fixCwdRegistration(reg, regPath, false); !registered || failed {
		t.Fatalf("fix: registered=%v failed=%v", registered, failed)
	}
	got := readRegistry(t)
	if len(got.Repos) != 1 || got.Repos[0].Path != main {
		t.Errorf("registry = %+v, want the single main checkout %s", got.Repos, main)
	}
}

// `wyk registry add` from a worktree registers the main checkout: it
// must not refuse a worktree with no .beads/ of its own, and must not
// add a second entry for one that has tracked .beads/ files.
func TestRunRegistryAdd_WorktreeRegistersMainCheckout(t *testing.T) {
	for _, ownBeads := range []bool{false, true} {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		main, wt := mkRepoWithWorktree(t, ownBeads)
		for _, arg := range [][]string{{"add", wt}, {"add", main}} {
			if code := runRegistry(arg); code != 0 {
				t.Fatalf("ownBeads=%v: registry %v exit %d, want 0", ownBeads, arg, code)
			}
		}
		got := readRegistry(t)
		if len(got.Repos) != 1 || got.Repos[0].Path != main {
			t.Errorf("ownBeads=%v: registry = %+v, want the single main checkout %s", ownBeads, got.Repos, main)
		}
	}
}

// core.hooksPath is shared by every worktree; bd points it at the main
// checkout's .beads/hooks. From a worktree that is this repository's own
// hooks dir, so init installs there and does not call it stale.
func TestInit_WorktreeHooksPathInMainCheckoutIsNotStale(t *testing.T) {
	main, wt := mkRepoWithWorktree(t, false)
	hooks := filepath.Join(main, ".beads", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	gitConfigSet(t, main, "core.hooksPath", hooks)

	if !hooksDirInRepo(wt, hooks) {
		t.Error("the main checkout's hooks dir belongs to its worktree's repository")
	}
	if hooksDirInRepo(wt, t.TempDir()) {
		t.Error("a dir outside the worktree and its main checkout is not in the repository")
	}
	if _, redirected, inside, _, _ := hooksPathRedirect(wt); !redirected || !inside {
		t.Errorf("hooksPathRedirect from the worktree: redirected=%v insideRepo=%v, want true, true", redirected, inside)
	}

	if code := runInitIn(t, wt, "-skip-bd-init", "-skip-register"); code != 0 {
		t.Fatalf("init exit = %d", code)
	}
	if b, _ := os.ReadFile(filepath.Join(hooks, "post-commit")); !bytes.Contains(b, []byte(hookMarker)) {
		t.Error("init from the worktree should install the hook in the shared hooks dir")
	}
}

// `wyk init` in a linked worktree registers the main checkout (the
// owner's decision on would-you-kindly-grn9): one registry entry per bd
// database, and no `bd init` beside the real workspace.
func TestInit_WorktreeRegistersMainCheckout(t *testing.T) {
	for _, ownBeads := range []bool{false, true} {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		main, wt := mkRepoWithWorktree(t, ownBeads)

		// A dry run runs no bd: it says what a real run would do.
		preview := captureStdout(t, func() {
			if code := runInitIn(t, wt, "-dry-run", "-skip-hook", "-skip-claude-md"); code != 0 {
				t.Fatalf("ownBeads=%v: dry-run exit = %d", ownBeads, code)
			}
		})
		if strings.Contains(preview, "would run `bd init`") {
			t.Errorf("ownBeads=%v: init must not run `bd init` in a worktree whose main checkout has the workspace:\n%s", ownBeads, preview)
		}
		if !strings.Contains(preview, "would register "+main) {
			t.Errorf("ownBeads=%v: dry run should say it would register the main checkout %s:\n%s", ownBeads, main, preview)
		}

		if code := runInitIn(t, wt, "-skip-bd-init", "-skip-hook", "-skip-claude-md"); code != 0 {
			t.Fatalf("ownBeads=%v: init exit = %d", ownBeads, code)
		}
		got := readRegistry(t)
		if len(got.Repos) != 1 || got.Repos[0].Path != main {
			t.Errorf("ownBeads=%v: registry = %+v, want the single main checkout %s", ownBeads, got.Repos, main)
		}
	}
}
