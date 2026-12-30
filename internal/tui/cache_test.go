package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

func TestCacheDefaultPath_HonorsXDGCacheHome(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "/tmp/xdg-cache")
	got, err := CacheDefaultPath()
	if err != nil {
		t.Fatalf("CacheDefaultPath: %v", err)
	}
	want := "/tmp/xdg-cache/wyk/last-fetch.json"
	if got != want {
		t.Errorf("CacheDefaultPath = %q, want %q", got, want)
	}
}

func TestCacheDefaultPath_FallsBackToHome(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "/tmp/fake-home")
	got, err := CacheDefaultPath()
	if err != nil {
		t.Fatalf("CacheDefaultPath: %v", err)
	}
	want := "/tmp/fake-home/.cache/wyk/last-fetch.json"
	if got != want {
		t.Errorf("CacheDefaultPath = %q, want %q", got, want)
	}
}

func TestSaveLoadCache_Roundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "last-fetch.json")
	issues := []beads.Issue{
		{ID: "wyk-1", Title: "first"},
		{ID: "wyk-2", Title: "second"},
	}
	now := time.Now().Truncate(time.Second)
	if err := SaveCache(path, Cache{Preset: "all", SavedAt: now, Issues: issues}); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}
	got, err := LoadCache(path)
	if err != nil {
		t.Fatalf("LoadCache: %v", err)
	}
	if got.Preset != "all" {
		t.Errorf("Preset = %q, want %q", got.Preset, "all")
	}
	if len(got.Issues) != 2 || got.Issues[0].ID != "wyk-1" {
		t.Errorf("Issues = %+v, want 2 entries starting with wyk-1", got.Issues)
	}
	if !got.SavedAt.Equal(now) {
		t.Errorf("SavedAt = %v, want %v", got.SavedAt, now)
	}
}

func TestLoadCache_MissingFileReturnsZeroNoError(t *testing.T) {
	// First-run users (no cache file yet) must not see an error.
	// The TUI's startup path treats nil err as "skip the seed" via
	// the empty-issues check.
	got, err := LoadCache(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Errorf("missing-file LoadCache error: %v", err)
	}
	if len(got.Issues) != 0 {
		t.Errorf("missing-file LoadCache issues = %d, want 0", len(got.Issues))
	}
}

func TestLoadCache_ExpiredTTLReturnsError(t *testing.T) {
	// A cache older than cacheTTL is worse than no cache (the user
	// assumes it's fresh). The TUI's caller treats a non-nil err
	// as "skip the seed" so this path keeps the load best-effort.
	dir := t.TempDir()
	path := filepath.Join(dir, "stale.json")
	oldTime := time.Now().Add(-cacheTTL - time.Hour)
	if err := SaveCache(path, Cache{Preset: "all", SavedAt: oldTime, Issues: []beads.Issue{{ID: "x"}}}); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}
	if _, err := LoadCache(path); err == nil {
		t.Error("expected error for expired cache; got nil")
	} else if !strings.Contains(err.Error(), "TTL") {
		t.Errorf("expected TTL error; got %v", err)
	}
}

func TestLoadCache_UnsupportedVersionReturnsError(t *testing.T) {
	// A future wyk's cache must not be interpreted as the current
	// schema. Errors out cleanly so the caller falls back to a
	// cold start without corrupting the on-disk data.
	dir := t.TempDir()
	path := filepath.Join(dir, "future.json")
	if err := os.WriteFile(path, []byte(`{"version":99,"preset":"all","saved_at":"2026-05-31T00:00:00Z","issues":[]}`), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := LoadCache(path); err == nil {
		t.Error("expected error for unsupported version; got nil")
	}
}

func TestSaveCache_CapsAtCacheMaxIssues(t *testing.T) {
	// A pathological registry (thousands of issues) shouldn't grow
	// the cache file unboundedly. The save bound keeps disk usage
	// predictable; the user's next live fetch fills in the rest.
	dir := t.TempDir()
	path := filepath.Join(dir, "huge.json")
	big := make([]beads.Issue, cacheMaxIssues+10)
	for i := range big {
		big[i] = beads.Issue{ID: "x", Title: "y"}
	}
	if err := SaveCache(path, Cache{Preset: "all", SavedAt: time.Now(), Issues: big}); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}
	got, err := LoadCache(path)
	if err != nil {
		t.Fatalf("LoadCache: %v", err)
	}
	if len(got.Issues) != cacheMaxIssues {
		t.Errorf("Issues = %d, want %d (cap)", len(got.Issues), cacheMaxIssues)
	}
}

func TestCacheScope_MismatchIsNeverSeeded(t *testing.T) {
	seed := Cache{
		Preset:  "all",
		SavedAt: time.Now(),
		Issues:  manyIssues(3),
		Scope:   CacheScope([]string{"/b", "/a"}),
	}
	// Same paths in a different order: same scope, seeds.
	m := New(&stubSource{}).WithCacheScope(CacheScope([]string{"/a", "/b"})).WithCacheSnapshot(seed, "")
	if len(m.all) != 3 {
		t.Fatalf("matching scope should seed; got %d rows", len(m.all))
	}
	// A different workspace set must cold-start, never paint the rows.
	m = New(&stubSource{}).WithCacheScope(CacheScope([]string{"/c"})).WithCacheSnapshot(seed, "")
	if len(m.all) != 0 {
		t.Fatalf("mismatched scope must not seed; got %d rows", len(m.all))
	}
	// A legacy cache (no scope) against a scoped model: cold start.
	seed.Scope = ""
	m = New(&stubSource{}).WithCacheScope(CacheScope([]string{"/a", "/b"})).WithCacheSnapshot(seed, "")
	if len(m.all) != 0 {
		t.Fatalf("unscoped legacy cache must not seed a scoped model; got %d rows", len(m.all))
	}
}

// TestCache_AllSidecar: a snapshot saved from a non-all preset carries
// the latest "all" rows as a sidecar so the next launch can derive
// other views from them; an all snapshot IS the superset and stores
// nothing twice; an expired sidecar is ignored (would-you-kindly-rqo9).
func TestCache_AllSidecar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "last-fetch.json")
	allAt := time.Now().Add(-2 * time.Hour)
	cmd := saveCacheCmd(path, "human", "scope", []beads.Issue{{ID: "h-1"}},
		[]beads.Issue{{ID: "a-1"}, {ID: "h-1"}}, allAt)
	_ = cmd()
	got, err := LoadCache(path)
	if err != nil {
		t.Fatalf("LoadCache: %v", err)
	}
	all, at := got.AllSnapshot()
	if len(all) != 2 || !at.Equal(allAt) {
		t.Errorf("sidecar should round-trip 2 all rows at %v; got %d rows at %v", allAt, len(all), at)
	}
	if len(got.Issues) != 1 || got.Issues[0].ID != "h-1" {
		t.Errorf("main snapshot should still be the human rows; got %+v", got.Issues)
	}

	// Saving the all view itself drops the sidecar; AllSnapshot
	// answers from the main rows.
	_ = saveCacheCmd(path, "all", "scope", []beads.Issue{{ID: "a-9"}}, []beads.Issue{{ID: "old"}}, allAt)()
	got, err = LoadCache(path)
	if err != nil {
		t.Fatalf("LoadCache: %v", err)
	}
	if got.All != nil {
		t.Error("an all snapshot should not carry a sidecar")
	}
	if all, _ := got.AllSnapshot(); len(all) != 1 || all[0].ID != "a-9" {
		t.Errorf("AllSnapshot of an all cache should be its own rows; got %+v", all)
	}

	// An expired sidecar is as good as none.
	stale := Cache{Preset: "human", Issues: []beads.Issue{{ID: "h-1"}},
		All: &AllSnapshot{SavedAt: time.Now().Add(-cacheTTL - time.Hour), Issues: []beads.Issue{{ID: "a-1"}}}}
	if all, _ := stale.AllSnapshot(); all != nil {
		t.Errorf("expired sidecar should be ignored; got %+v", all)
	}

	// The cap applies to the sidecar too.
	big := make([]beads.Issue, cacheMaxIssues+5)
	_ = saveCacheCmd(path, "human", "scope", []beads.Issue{{ID: "h-1"}}, big, allAt)()
	got, _ = LoadCache(path)
	if all, _ := got.AllSnapshot(); len(all) != cacheMaxIssues {
		t.Errorf("sidecar should be capped at %d; got %d", cacheMaxIssues, len(all))
	}
}

// Repo, Branch and BlockedByHuman are stamped by wyk, not bd, and are
// json:"-" on Issue. The cache must carry them or warm-start rows in
// multi-repo mode cannot be written to or opened (would-you-kindly-fwer).
func TestCache_RoundTripKeepsWykStampedFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "last-fetch.json")
	in := []beads.Issue{
		{ID: "a-1", Title: "one", Status: "open", Repo: "alpha", Branch: "feat/x", BlockedByHuman: true},
		{ID: "b-1", Title: "two", Status: "open"},
	}
	c := Cache{Preset: "human", Issues: in, Scope: "s", All: &AllSnapshot{SavedAt: time.Now(), Issues: in}}
	if err := SaveCache(path, c); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCache(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, rows := range map[string][]beads.Issue{"issues": got.Issues, "all": got.All.Issues} {
		if len(rows) != 2 || rows[0].Repo != "alpha" || rows[0].Branch != "feat/x" || !rows[0].BlockedByHuman || rows[0].Title != "one" {
			t.Fatalf("%s: row 0 = %+v, want the stamped fields back", name, rows)
		}
		if rows[1].Repo != "" || rows[1].BlockedByHuman || rows[1].ID != "b-1" {
			t.Fatalf("%s: row 1 = %+v, want an unstamped row unchanged", name, rows[1])
		}
	}
}

// A cache written before the wyk_* keys existed still loads.
func TestCache_LoadsIssuesWithoutStampKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "last-fetch.json")
	old := `{"version":1,"preset":"all","saved_at":"` + time.Now().UTC().Format(time.RFC3339) + `","issues":[{"id":"a-1","title":"one","status":"open"}]}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCache(path)
	if err != nil || len(got.Issues) != 1 || got.Issues[0].ID != "a-1" || got.Issues[0].Repo != "" {
		t.Fatalf("got %+v err=%v, want the one unstamped row", got.Issues, err)
	}
}
