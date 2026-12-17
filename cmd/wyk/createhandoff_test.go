package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
)

// fakeHandoffCreator scripts `wyk handoff -create`'s bd calls.
type fakeHandoffCreator struct {
	createErr error
	createID  string
	opts      beads.CreateOptions
	creates   int

	created []beads.Issue // what the re-read finds
	listErr error

	labels []string // AddLabel calls, for the BounceToHuman repair
	descs  []string // UpdateDescription calls
}

func (f *fakeHandoffCreator) Create(_ context.Context, opts beads.CreateOptions) (string, error) {
	f.creates++
	f.opts = opts
	return f.createID, f.createErr
}

func (f *fakeHandoffCreator) ListCreatedSince(context.Context, time.Time, []string) ([]beads.Issue, error) {
	return f.created, f.listErr
}

func (f *fakeHandoffCreator) AddLabel(_ context.Context, _, label string) error {
	f.labels = append(f.labels, label)
	return nil
}

func (f *fakeHandoffCreator) UpdateDescription(_ context.Context, _, d string) error {
	f.descs = append(f.descs, d)
	return nil
}

func handoffOpts() beads.CreateOptions {
	return beads.CreateOptions{Title: "Rotate the key", Labels: []string{"src:agent", "session:s"}, Description: "## Steps\n1. rotate"}
}

// The handoff is filed in ONE bd write: the human label and the runbook
// ride with the create, so no timeout can leave an issue that has its
// labels but no runbook (would-you-kindly-5zbx).
func TestCreateHandedOff_OneWriteCarriesHumanAndRunbook(t *testing.T) {
	f := &fakeHandoffCreator{createID: "wyk-1"}
	id, err := createHandedOff(context.Background(), f, handoffOpts())
	if err != nil || id != "wyk-1" {
		t.Fatalf("got (%q, %v)", id, err)
	}
	if f.creates != 1 || len(f.labels) != 0 || len(f.descs) != 0 {
		t.Fatalf("creates=%d labels=%v descs=%d, want one create and no follow-up writes", f.creates, f.labels, len(f.descs))
	}
	if strings.Join(f.opts.Labels, ",") != "src:agent,session:s,human" {
		t.Errorf("labels = %v, want the caller's plus human", f.opts.Labels)
	}
	if f.opts.Description != "## Steps\n1. rotate" {
		t.Errorf("description = %q, want the runbook", f.opts.Description)
	}
}

func TestCreateHandedOff_TimeoutButLandedReportsTheIssue(t *testing.T) {
	f := &fakeHandoffCreator{createErr: errBDCreateTimeout, created: []beads.Issue{
		{ID: "wyk-1", Title: "Rotate the key", Description: "## Steps\n1. rotate"},
	}}
	id, err := createHandedOff(context.Background(), f, handoffOpts())
	var landed *errLandedAfterTimeout
	if id != "wyk-1" || !errors.As(err, &landed) {
		t.Fatalf("got (%q, %v), want wyk-1 with a landed note", id, err)
	}
	if len(f.descs) != 0 {
		t.Errorf("the runbook was already there; nothing should be rewritten")
	}
}

// Landed without its runbook (which the single write should rule out):
// finish the handoff rather than leave a human task without directions.
func TestCreateHandedOff_TimeoutLandedWithoutRunbookFinishesHandoff(t *testing.T) {
	f := &fakeHandoffCreator{createErr: errBDCreateTimeout, created: []beads.Issue{{ID: "wyk-1", Title: "Rotate the key"}}}
	id, err := createHandedOff(context.Background(), f, handoffOpts())
	var landed *errLandedAfterTimeout
	if id != "wyk-1" || !errors.As(err, &landed) || !strings.Contains(err.Error(), "runbook it was missing") {
		t.Fatalf("got (%q, %v)", id, err)
	}
	if len(f.descs) != 1 || f.descs[0] != "## Steps\n1. rotate" {
		t.Errorf("descs = %q, want the runbook written once", f.descs)
	}
}

func TestCreateHandedOff_TimeoutNotLandedSaysRetryIsSafe(t *testing.T) {
	f := &fakeHandoffCreator{createErr: errBDCreateTimeout}
	id, err := createHandedOff(context.Background(), f, handoffOpts())
	if id != "" || err == nil || !strings.Contains(err.Error(), "retry is safe") {
		t.Fatalf("got (%q, %v)", id, err)
	}
}

func TestCreateHandedOff_TimeoutTwoMatchesRefusesToGuess(t *testing.T) {
	f := &fakeHandoffCreator{createErr: errBDCreateTimeout, created: []beads.Issue{
		{ID: "wyk-1", Title: "Rotate the key"}, {ID: "wyk-2", Title: "Rotate the key"},
	}}
	id, err := createHandedOff(context.Background(), f, handoffOpts())
	if id != "" || err == nil || !strings.Contains(err.Error(), "wyk-1, wyk-2") {
		t.Fatalf("got (%q, %v), want both named and no ID chosen", id, err)
	}
}

func TestCreateHandedOff_NonTimeoutErrorIsReturned(t *testing.T) {
	boom := errors.New("bd create: invalid type")
	f := &fakeHandoffCreator{createErr: boom}
	if _, err := createHandedOff(context.Background(), f, handoffOpts()); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the bd error", err)
	}
}

func TestAppendMissing(t *testing.T) {
	in := []string{"a", "human"}
	if got := appendMissing(in, "human"); strings.Join(got, ",") != "a,human" {
		t.Errorf("got %v", got)
	}
	if got := appendMissing(in[:1], "human"); strings.Join(got, ",") != "a,human" {
		t.Errorf("got %v", got)
	}
}
