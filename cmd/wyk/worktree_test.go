package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/raylytics/would-you-kindly/internal/registry"
)

// stubWorktreeInfo answers gitWorktreeInfo with fixed paths for a test.
func stubWorktreeInfo(t *testing.T, gitDir, common, top string, err error) {
	t.Helper()
	prev := gitWorktreeInfo
	gitWorktreeInfo = func(string) (string, string, string, error) { return gitDir, common, top, err }
	t.Cleanup(func() { gitWorktreeInfo = prev })
}

func TestMainCheckout(t *testing.T) {
	cases := []struct {
		name                string
		gitDir, common, top string
		err                 error
		wantMain, wantWT    string
		wantOK              bool
	}{
		{"main checkout", "/r/.git", "/r/.git", "/r", nil, "", "", false},
		{"linked worktree", "/r/.git/worktrees/feat", "/r/.git", "/r/.claude/worktrees/feat", nil, "/r", "/r/.claude/worktrees/feat", true},
		{"worktree outside the repo", "/r/.git/worktrees/x", "/r/.git", "/tmp/x", nil, "/r", "/tmp/x", true},
		{"bare repository worktree", "/r.git/worktrees/x", "/r.git", "/tmp/x", nil, "", "", false},
		{"not a git repo", "", "", "", errors.New("not a git repository"), "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubWorktreeInfo(t, c.gitDir, c.common, c.top, c.err)
			main, wt, ok := mainCheckout("/anywhere")
			if main != c.wantMain || wt != c.wantWT || ok != c.wantOK {
				t.Errorf("mainCheckout = (%q, %q, %v), want (%q, %q, %v)", main, wt, ok, c.wantMain, c.wantWT, c.wantOK)
			}
		})
	}
}

// From a worktree, the payload names the repository: its registered
// name and main checkout, with the worktree carried separately
// (would-you-kindly-ypas: BasicDo got a project per worktree).
func TestHookRepo_WorktreeNamesTheMainCheckout(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	main := mkWorkspace(t)
	wt := filepath.Join(main, ".claude", "worktrees", "hub-null-empty-days")
	stubWorktreeInfo(t, filepath.Join(main, ".git", "worktrees", "hub-null-empty-days"), filepath.Join(main, ".git"), wt, nil)

	// Unregistered: the main checkout's basename, not the worktree's.
	r := hookRepo(context.Background(), nil, wt)
	if r.Name != filepath.Base(main) || r.Path != main || r.WorktreePath != wt {
		t.Fatalf("unregistered: repo = %+v, want main %s with worktree %s", r, main, wt)
	}

	// Registered: the registry's name for the main checkout.
	path, _ := registry.DefaultPath()
	reg, _ := registry.Load(path)
	if err := reg.Add(main); err != nil {
		t.Fatal(err)
	}
	reg.Repos[0].Name = "raylytics-mission-control"
	if err := reg.Save(path); err != nil {
		t.Fatal(err)
	}
	r = hookRepo(context.Background(), nil, wt)
	if r.Name != "raylytics-mission-control" || r.Path != main || r.WorktreePath != wt {
		t.Fatalf("registered: repo = %+v", r)
	}
}

func TestHookRepo_MainCheckoutHasNoWorktreePath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	main := mkWorkspace(t)
	stubWorktreeInfo(t, filepath.Join(main, ".git"), filepath.Join(main, ".git"), main, nil)
	if r := hookRepo(context.Background(), nil, main); r.Path != main || r.WorktreePath != "" {
		t.Fatalf("repo = %+v, want the checkout itself and no worktree", r)
	}
}

// A write from a worktree registers the main checkout, never the
// worktree, even when the worktree has no .beads/ of its own.
func TestRealMaybeAutoRegister_WorktreeRegistersMainCheckout(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	main := mkWorkspace(t)
	wt := t.TempDir()
	stubWorktreeInfo(t, filepath.Join(main, ".git", "worktrees", "x"), filepath.Join(main, ".git"), wt, nil)
	var buf bytes.Buffer
	realMaybeAutoRegister("wyk handoff", wt, &buf)
	reg := readRegistry(t)
	if len(reg.Repos) != 1 || !reg.Has(main) {
		t.Fatalf("registry = %+v, want only the main checkout %s", reg.Repos, main)
	}
}

// Against real git: a linked worktree outside the repository resolves to
// the main checkout. Commit signing is off for this throwaway repo so
// the test does not depend on the developer's signing agent.
func TestMainCheckout_RealGitWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	main := mkWorkspace(t)
	wt := filepath.Join(t.TempDir(), "feature")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", main, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "--quiet")
	git("commit", "--quiet", "--allow-empty", "-m", "init")
	git("worktree", "add", "--quiet", wt)
	wtResolved, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}

	gotMain, gotWT, ok := mainCheckout(wt)
	if !ok || gotMain != main || gotWT != wtResolved {
		t.Fatalf("worktree: mainCheckout = (%q, %q, %v), want (%q, %q, true)", gotMain, gotWT, ok, main, wtResolved)
	}
	if _, _, ok := mainCheckout(main); ok {
		t.Error("the main checkout itself is not a linked worktree")
	}
	if root, ok := workspaceRoot(wt); !ok || root != main {
		t.Errorf("workspaceRoot(worktree) = (%q, %v), want the main checkout %s", root, ok, main)
	}
}

// A worktree with its own .beads/ while the main checkout has none is its
// own workspace. The hook payload and auto-register must name the same
// directory for it (roborev #8519): before, auto-register registered the
// worktree but the payload named the main checkout.
func TestWorktreeWithOwnBeads_PayloadAndRegistryAgree(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	main, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt := mkWorkspace(t)
	stubWorktreeInfo(t, filepath.Join(main, ".git", "worktrees", "x"), filepath.Join(main, ".git"), wt, nil)

	root, ok := workspaceRoot(wt)
	if !ok || root != wt {
		t.Fatalf("workspaceRoot = (%q, %v), want the worktree %s", root, ok, wt)
	}
	if r := hookRepo(context.Background(), nil, wt); r.Path != root || r.WorktreePath != "" {
		t.Fatalf("hookRepo = %+v, want Path %s (what auto-register registers) and no worktree_path", r, root)
	}
}

// From a subdirectory of the workspace the hook payload names the
// workspace, not the subdirectory (would-you-kindly-idv6).
func TestHookRepo_SubdirectoryNamesTheWorkspace(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	main := mkWorkspace(t)
	stubWorktreeInfo(t, filepath.Join(main, ".git"), filepath.Join(main, ".git"), main, nil)
	sub := filepath.Join(main, "cmd", "deep")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := hookRepo(context.Background(), nil, sub); r.Path != main || r.Name != filepath.Base(main) {
		t.Fatalf("repo = %+v, want the workspace %s", r, main)
	}
}

// A linked worktree with no .beads/ of its own, sitting under a
// DIFFERENT bd workspace's directory, belongs to its main checkout, not
// to the workspace it happens to be inside.
func TestHookRepo_WorktreeUnderAnotherWorkspaceNamesItsMainCheckout(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	main := mkWorkspace(t)
	other := mkWorkspace(t)
	wt := filepath.Join(other, "trees", "x")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	stubWorktreeInfo(t, filepath.Join(main, ".git", "worktrees", "x"), filepath.Join(main, ".git"), wt, nil)
	r := hookRepo(context.Background(), nil, wt)
	if r.Path != main || r.WorktreePath != wt {
		t.Fatalf("repo = %+v, want main checkout %s with worktree %s", r, main, wt)
	}
}
