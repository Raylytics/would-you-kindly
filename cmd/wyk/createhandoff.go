package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/raylytics/would-you-kindly/internal/beads"
	"github.com/raylytics/would-you-kindly/pkg/handoff"
)

// handoffCreator is the slice of beads.Client that `wyk handoff -create`
// needs: file the issue, find it again after a timeout, and finish a
// handoff the re-read shows incomplete.
type handoffCreator interface {
	Create(ctx context.Context, opts beads.CreateOptions) (string, error)
	createdLister
	handoff.Mutator
}

// createHandedOff files a new issue that is already handed to a human:
// the `human` label, the provenance labels and the runbook all ride in
// ONE bd create. It used to be a create followed by BounceToHuman's
// label and description writes, and a timeout between them left an
// issue that had its labels but no runbook (would-you-kindly-5zbx).
//
// When the create times out, a re-read decides what happened, because bd
// may have filed the issue before it was killed: found with its runbook,
// it is reported as created (the error is an *errLandedAfterTimeout note);
// found without it, BounceToHuman finishes the handoff; not found, the
// error says nothing was filed and a retry is safe.
func createHandedOff(ctx context.Context, c handoffCreator, opts beads.CreateOptions) (string, error) {
	opts.Labels = appendMissing(opts.Labels, handoff.HumanLabel)
	since := createWindowStart()
	id, err := c.Create(ctx, opts)
	if err == nil || !errors.Is(err, beads.ErrTimedOut) {
		return id, err
	}
	matched, found, rerr := findLandedCreate(c, since, opts.Labels, []string{opts.Title})
	switch {
	case rerr != nil:
		return "", fmt.Errorf("%w; re-reading to see whether bd filed the issue anyway also failed (%v), so it may exist — check `bd list --label human` before retrying", err, rerr)
	case len(matched) == 0 && len(found) == 0:
		return "", fmt.Errorf("%w; a re-read found no issue created since %s with these labels, so bd did not file it and a retry is safe", err, since.UTC().Format(time.RFC3339))
	case len(matched) == 0:
		return "", fmt.Errorf("%w; a re-read found %s created since then with these labels but none titled %q — check before retrying", err, strings.Join(issueIDs(found), ", "), opts.Title)
	case len(matched) > 1:
		return "", fmt.Errorf("%w; a re-read found %d issues titled %q created since then (%s) — keep one, close the rest, then hand it off with `wyk handoff <id>`", err, len(matched), opts.Title, strings.Join(issueIDs(matched), ", "))
	}
	got := matched[0]
	if strings.TrimSpace(got.Description) == strings.TrimSpace(opts.Description) {
		return got.ID, &errLandedAfterTimeout{cause: err, detail: got.ID + " was created and handed off"}
	}
	// Filed, but without the runbook bd should have written in the same
	// call. Finish the handoff rather than leave a human task with no
	// directions.
	if berr := handoff.BounceToHuman(context.Background(), c, got.ID, opts.Description); berr != nil {
		return got.ID, fmt.Errorf("%w; a re-read found %s without its runbook, and writing the runbook failed (%v) — run `wyk handoff %s` with the runbook", err, got.ID, berr, got.ID)
	}
	return got.ID, &errLandedAfterTimeout{cause: err, detail: got.ID + " was created; wyk then wrote the runbook it was missing"}
}

// appendMissing returns ls with l appended unless it is already present.
func appendMissing(ls []string, l string) []string {
	for _, x := range ls {
		if x == l {
			return ls
		}
	}
	return append(append([]string(nil), ls...), l)
}
