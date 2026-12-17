package beads

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestIsAgentOwned pins the owner-badge predicate: an issue is agent-owned
// (AGENT / HUMAN-BLOCK in the TUI) when it is NOT `human`-flagged and carries
// a src label. A human FILING a task (`src:human`) is agent-owned work unless
// the task is also flagged `human`. responsibilityBadgeFor and the doctor's
// owner guard both lean on this.
func TestIsAgentOwned(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		want   bool
	}{
		{"src:agent", []string{"src:agent"}, true},
		{"src:human (human-filed agent work)", []string{"src:human"}, true},
		{"human only", []string{"human"}, false},
		{"human + src:agent (bounced back)", []string{"human", "src:agent"}, false},
		{"human + src:human", []string{"human", "src:human"}, false},
		{"no labels", nil, false},
		{"unrelated label only", []string{"priority:hi"}, false},
	}
	for _, c := range cases {
		if got := (Issue{Labels: c.labels}).IsAgentOwned(); got != c.want {
			t.Errorf("%s: IsAgentOwned(%v) = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
}

func TestBlockingDependencies(t *testing.T) {
	i := Issue{Dependencies: []Dependency{
		{DependsOnID: "a", Type: "blocks"},
		{DependsOnID: "b", Type: "parent-child"},
		{DependsOnID: "c", Type: ""},
		{DependsOnID: "", Type: "blocks"},
		{DependsOnID: "d", Type: "related"},
	}}
	got := i.BlockingDependencies()
	if len(got) != 2 || got[0] != "a" || got[1] != "c" {
		t.Errorf("BlockingDependencies = %v, want [a c]", got)
	}
	if got := (Issue{}).BlockingDependencies(); got != nil {
		t.Errorf("no edges should yield nil, got %v", got)
	}
}

func TestDeferredPast(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		until time.Time
		want  bool
	}{
		{"no defer date", time.Time{}, false},
		{"date ahead", now.Add(time.Hour), true},
		{"date passed", now.Add(-time.Hour), false},
		{"exactly now is due", now, false},
	}
	for _, c := range cases {
		if got := (Issue{DeferUntil: c.until}).DeferredPast(now); got != c.want {
			t.Errorf("%s: DeferredPast = %v, want %v", c.name, got, c.want)
		}
	}
}

// bd show --json embeds the comment thread; it parses into Comments with
// author, text and time (would-you-kindly-4hgm).
func TestIssue_ParsesCommentThread(t *testing.T) {
	raw := `{"id":"probe-14v","status":"open","comments":[{"id":"01a2","issue_id":"probe-14v","author":"Evan J Ray","text":"done","created_at":"2026-12-17T18:34:58Z"}]}`
	var i Issue
	if err := json.Unmarshal([]byte(raw), &i); err != nil {
		t.Fatal(err)
	}
	if len(i.Comments) != 1 {
		t.Fatalf("Comments = %+v", i.Comments)
	}
	c := i.Comments[0]
	if c.Author != "Evan J Ray" || c.Text != "done" || !c.CreatedAt.Equal(time.Date(2026, 12, 17, 18, 34, 58, 0, time.UTC)) {
		t.Errorf("comment = %+v", c)
	}
	if out, _ := json.Marshal(Issue{ID: "x"}); strings.Contains(string(out), "comments") {
		t.Errorf("an issue with no comments should not emit the field: %s", out)
	}
}
