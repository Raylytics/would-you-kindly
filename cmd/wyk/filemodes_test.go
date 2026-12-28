package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/raylytics/would-you-kindly/internal/filters"
	"github.com/raylytics/would-you-kindly/internal/registry"
	"github.com/raylytics/would-you-kindly/internal/tui"
	"github.com/raylytics/would-you-kindly/internal/uiconfig"
	"github.com/raylytics/would-you-kindly/internal/wykconfig"
)

// wyk's config, state and log files name the user's projects, hold the
// handoff hook command, cached issue titles and bd command lines. They
// are written readable by their owner only, and a file an older wyk left
// as 0644 is tightened the next time it is written.
func TestConfigStateAndLogFilesAreOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	writers := map[string]func(path string) error{
		"config.json":     func(p string) error { return wykconfig.Save(p, wykconfig.Config{}) },
		"repos.json":      func(p string) error { return (&registry.Registry{}).Save(p) },
		"filters.json":    func(p string) error { return filters.Save(p, filters.Aliases{}) },
		"ui.json":         func(p string) error { return uiconfig.Save(p, uiconfig.Config{}) },
		"state.json":      func(p string) error { return tui.SaveSession(p, tui.SessionState{}) },
		"last-fetch.json": func(p string) error { return tui.SaveCache(p, tui.Cache{}) },
		"nudge.json": func(p string) error {
			saveNudgeSweep(p, loadNudgeSweep(p))
			return nil
		},
		"surfaced.json": func(p string) error {
			saveSurfaced(p, map[string]bool{"a": true})
			return nil
		},
		"log": func(p string) error {
			f, err := openPrivateLog(p)
			if err != nil {
				return err
			}
			return f.Close()
		},
	}
	for name, write := range writers {
		for _, existing := range []bool{false, true} {
			sub := "new"
			if existing {
				sub = "existing"
			}
			path := filepath.Join(dir, sub, "wyk", name)
			// Always: openPrivateLog does not create its directory (its
			// callers do), and the map is walked in random order, so the
			// log writer may be the first to reach an empty directory.
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if existing {
				if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := write(path); err != nil {
				t.Errorf("%s (%s): %v", name, sub, err)
				continue
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Errorf("%s (%s): %v", name, sub, err)
				continue
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("%s (%s): mode %o, want 600", name, sub, got)
			}
		}
	}
	// The failure log goes through the same opener.
	recordBDFailure([]string{"show", "x"}, dir, errors.New("boom"))
	if info, err := os.Stat(errorLogPath()); err != nil {
		t.Errorf("error log: %v", err)
	} else if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("error log mode %o, want 600", got)
	}
}

// A log an older wyk wrote as 0644 and that is over the size cap is
// rotated with its whole history. The rotated file is never written
// again, so it has to be tightened at rotation.
func TestRotateLogIfLarge_TightensTheRotatedFile(t *testing.T) {
	t.Setenv("WYK_LOG_MAX_BYTES", "10")
	path := filepath.Join(t.TempDir(), "bd-errors.log")
	if err := os.WriteFile(path, []byte("an old log well over ten bytes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if logMaxBytes() != 10 {
		t.Skipf("log cap is %d, not overridable by $WYK_LOG_MAX_BYTES here", logMaxBytes())
	}
	rotateLogIfLarge(path)
	info, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("expected a rotated file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("rotated log mode %o, want 600", got)
	}
}
