package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// gitWorktreeInfo is the seam mainCheckout asks git through: the git dir,
// the common dir and the top level of the checkout containing dir, all
// absolute. A var so tests can describe a worktree without running git.
var gitWorktreeInfo = realGitWorktreeInfo

func realGitWorktreeInfo(dir string) (gitDir, commonDir, toplevel string, err error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir", "--show-toplevel")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", "", "", err
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		return "", "", "", errors.New("git rev-parse: unexpected output")
	}
	return filepath.Clean(lines[0]), filepath.Clean(lines[1]), filepath.Clean(lines[2]), nil
}

// mainCheckout reports whether dir is inside a linked git worktree and,
// if it is, returns the main checkout's root and the worktree's root.
//
// bd shares one database across every worktree of a repository (it finds
// it through git's common dir), so an issue filed or handed off from a
// worktree belongs to the main checkout. Naming the worktree's directory
// as the repo sent BasicDo a project per worktree that it could not map
// back to a bd workspace (would-you-kindly-ypas). A linked worktree has a
// git dir of <main>/.git/worktrees/<name> and a common dir of <main>/.git;
// in the main checkout the two are the same. A worktree of a bare
// repository has no main checkout, so it is not resolved.
func mainCheckout(dir string) (main, worktree string, ok bool) {
	gitDir, common, top, err := gitWorktreeInfo(dir)
	if err != nil || gitDir == common || filepath.Base(common) != ".git" {
		return "", "", false
	}
	return filepath.Dir(common), top, true
}

// mainWorkspace is mainCheckout narrowed to the case where the main
// checkout holds the bd workspace (.beads/). A worktree whose main
// checkout has none (one with its own .beads/) is its own workspace, and
// ok is false. hookRepo and workspaceRoot both resolve through this, so
// the hook payload names the directory auto-register registers
// (roborev #8519).
func mainWorkspace(dir string) (main, worktree string, ok bool) {
	main, worktree, ok = mainCheckout(dir)
	if !ok {
		return "", "", false
	}
	if fi, err := os.Stat(filepath.Join(main, beadsDirName)); err != nil || !fi.IsDir() {
		return "", "", false
	}
	return main, worktree, true
}
