package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

// cacheSchemaVersion is the on-disk format the loader requires.
// Bump when the JSON shape changes incompatibly so an older wyk
// reading a newer cache returns a clean "unsupported version"
// signal instead of best-effort-parsing into garbage.
const cacheSchemaVersion = 1

// cacheTTL is the oldest a saved fetch may be before LoadCache
// treats it as unusable. Stale-but-recent data beats a blank
// "loading…" screen; stale-by-weeks data is more confusing than
// helpful (the user assumes it's current).
const cacheTTL = 7 * 24 * time.Hour

// cacheMaxIssues bounds the persisted snapshot size. A pathological
// registry (thousands of open issues) shouldn't blow up the cache
// file unboundedly. The truncation keeps the first N issues in the
// order the fetch delivered them — no sort happens here; the live
// fetch that lands shortly after warm-start fills in the rest.
const cacheMaxIssues = 5000

// Cache is the on-disk snapshot of the last successful Fetch. It
// lets a fresh `wyk` paint rows on the first frame (sourced from
// disk) while the live fetch runs in parallel — eliminating the
// "loading…" beat for the user's most-frequent interaction.
type Cache struct {
	Version int          `json:"version"`
	Preset  string       `json:"preset"`
	SavedAt time.Time    `json:"saved_at"`
	Issues  cachedIssues `json:"issues"`
	// Scope fingerprints the source the rows came from (CacheScope of
	// the repo paths). A snapshot is only seeded into a model built
	// against the same scope — otherwise `wyk -C other`, a registry
	// edit, or a demo run under a throwaway XDG_CONFIG_HOME would
	// paint the previous workspace's rows until the live fetch
	// replaced them (would-you-kindly-mup1: the README screenshot
	// captured a private backlog that way). Empty on caches written
	// before the field existed; those no longer match any scope and
	// simply cold-start once.
	Scope string `json:"scope,omitempty"`
	// All is the most recent "all" fetch, carried along when the
	// snapshot above belongs to another preset. wyk restores the last
	// preset on launch, so a user who quit on human relaunches with
	// no "all" superset in memory — and switchPreset's instant derive
	// (would-you-kindly-ubhs) has nothing to derive from until the
	// all view is visited. This sidecar fills that gap from disk
	// (would-you-kindly-rqo9). Omitted when Preset is "all" itself:
	// Issues IS the all snapshot then (see AllSnapshot).
	All *AllSnapshot `json:"all,omitempty"`
}

// AllSnapshot is the "all" superset sidecar of a Cache whose main
// snapshot is for another preset.
type AllSnapshot struct {
	SavedAt time.Time    `json:"saved_at"`
	Issues  cachedIssues `json:"issues"`
}

// cachedIssues is a fetched issue list as the cache stores it. An
// Issue's Repo, Branch and BlockedByHuman are stamped by wyk after a
// fetch and are not part of bd's JSON (json:"-"), so a plain marshal
// drops them: warm-start rows then had no repo, and in multi-repo mode
// every write or Enter on one failed with "has no Repo set" until the
// live fetch landed. They are written beside bd's fields under wyk_*
// keys and put back on load. A cache written before this has no such
// keys and loads as it always did.
type cachedIssues []beads.Issue

type cachedStamp struct {
	Repo           string `json:"wyk_repo,omitempty"`
	Branch         string `json:"wyk_branch,omitempty"`
	BlockedByHuman bool   `json:"wyk_blocked_by_human,omitempty"`
}

func (c cachedIssues) MarshalJSON() ([]byte, error) {
	out := make([]json.RawMessage, len(c))
	for n, i := range c {
		b, err := json.Marshal(i)
		if err != nil {
			return nil, err
		}
		st := cachedStamp{Repo: i.Repo, Branch: i.Branch, BlockedByHuman: i.BlockedByHuman}
		if st != (cachedStamp{}) {
			extra, err := json.Marshal(st)
			if err != nil {
				return nil, err
			}
			// Splice the stamp's keys into the issue object.
			if len(b) <= 2 {
				b = extra
			} else {
				b = append(append(b[:len(b)-1:len(b)-1], ','), extra[1:]...)
			}
		}
		out[n] = b
	}
	return json.Marshal(out)
}

func (c *cachedIssues) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(cachedIssues, len(raw))
	for n, r := range raw {
		if err := json.Unmarshal(r, &out[n]); err != nil {
			return err
		}
		var st cachedStamp
		if err := json.Unmarshal(r, &st); err != nil {
			return err
		}
		out[n].Repo, out[n].Branch, out[n].BlockedByHuman = st.Repo, st.Branch, st.BlockedByHuman
	}
	*c = out
	return nil
}

// AllSnapshot returns the freshest "all" rows the cache carries and
// when they were fetched: the main snapshot when it is the all view,
// else the sidecar. Nil when neither exists or the sidecar has aged
// past cacheTTL (LoadCache only checks the main snapshot's age; the
// sidecar can be older, since it is carried forward unchanged across
// saves made from other presets).
func (c Cache) AllSnapshot() ([]beads.Issue, time.Time) {
	if c.Preset == "all" {
		return c.Issues, c.SavedAt
	}
	if c.All == nil || len(c.All.Issues) == 0 || time.Since(c.All.SavedAt) > cacheTTL {
		return nil, time.Time{}
	}
	return c.All.Issues, c.All.SavedAt
}

// CacheScope derives the scope fingerprint for a set of workspace
// paths: sorted and newline-joined, so the same registry in any
// order yields the same string. Empty input (no workspace) yields "".
func CacheScope(repoPaths []string) string {
	paths := slices.Clone(repoPaths)
	slices.Sort(paths)
	return strings.Join(paths, "\n")
}

// CacheDefaultPath returns the canonical cache-file location:
// $XDG_CACHE_HOME/wyk/last-fetch.json, falling back to
// ~/.cache/wyk/last-fetch.json. XDG_CACHE_HOME (not _CONFIG_) is
// the convention for ephemeral data the user can delete to force
// a cold start.
func CacheDefaultPath() (string, error) {
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		return filepath.Join(xdg, "wyk", "last-fetch.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, ".cache", "wyk", "last-fetch.json"), nil
}

// LoadCache reads the cache file. Returns a usable Cache (zero-
// valued Issues is fine — caller checks len) and a nil error on a
// missing file: a first-run user shouldn't see an error banner
// just because they've never opened wyk before. Other classes of
// failure (corrupt JSON, unsupported version, expired TTL) return
// a non-nil error so the caller can log + skip the seed, but
// never block startup.
func LoadCache(path string) (Cache, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Cache{}, nil
	}
	if err != nil {
		return Cache{}, fmt.Errorf("read %s: %w", path, err)
	}
	var c Cache
	if err := json.Unmarshal(b, &c); err != nil {
		return Cache{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.Version != cacheSchemaVersion {
		return Cache{}, fmt.Errorf("%s: cache schema version %d not supported (this wyk understands %d)",
			path, c.Version, cacheSchemaVersion)
	}
	if age := time.Since(c.SavedAt); age > cacheTTL {
		return Cache{}, fmt.Errorf("%s: cache is %s old (TTL %s); ignoring", path, age.Round(time.Hour), cacheTTL)
	}
	return c, nil
}

// saveCacheCmd returns a tea.Cmd that persists the snapshot off
// the Bubble Tea event loop. Inline persistence from Update would
// block input/render on every successful fetchedMsg for the
// duration of an fsync — exactly the latency the warm-start
// feature exists to eliminate. The command emits no message; the
// save is fire-and-forget. A failure is silently dropped — the
// next successful fetch will retry, and a permanently-broken
// cache directory just degrades to a cold start.
//
// all / allAt is the latest "all" superset the model knows (live
// this session, or carried from the previous launch's cache); it
// rides along as the All sidecar so a launch that restores onto
// another preset can still derive views from it. Dropped when the
// snapshot being saved IS the all view (no point storing it twice)
// or when there is none.
func saveCacheCmd(path, preset, scope string, issues, all []beads.Issue, allAt time.Time) tea.Cmd {
	return func() tea.Msg {
		c := Cache{
			Preset:  preset,
			SavedAt: time.Now(),
			Issues:  issues,
			Scope:   scope,
		}
		if preset != "all" && len(all) > 0 {
			c.All = &AllSnapshot{SavedAt: allAt, Issues: all}
		}
		_ = SaveCache(path, c)
		return nil
	}
}

// SaveCache atomically writes the cache via write-tmp-then-rename.
// Bounds the snapshot at cacheMaxIssues to keep the file size in
// check. Errors are returned so the caller can log them, but the
// save is best-effort — a failure here must never abort a TUI
// fetch.
func SaveCache(path string, c Cache) error {
	c.Version = cacheSchemaVersion
	if c.SavedAt.IsZero() {
		c.SavedAt = time.Now()
	}
	if len(c.Issues) > cacheMaxIssues {
		c.Issues = c.Issues[:cacheMaxIssues]
	}
	if c.All != nil && len(c.All.Issues) > cacheMaxIssues {
		all := *c.All
		all.Issues = all.Issues[:cacheMaxIssues]
		c.All = &all
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	b, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".last-fetch.json.*")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("sync %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close %s: %w", tmpPath, err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		cleanup()
		return fmt.Errorf("chmod %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("rename %s → %s: %w", tmpPath, path, err)
	}
	return nil
}
