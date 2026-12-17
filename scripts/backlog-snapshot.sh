#!/usr/bin/env bash
# Render docs/backlog-snapshot.md: a scrubbed, read-only view of this repo's
# bd tracker so a GitHub visitor can check the README's numbers against the
# issues themselves (would-you-kindly-j9fu).
#
# The pipeline is wyk export -> jq allowlist -> markdown. Only these fields
# survive: id, title, type, status, priority, labels, created date, closed
# date. Owner, assignee, description, notes, dependencies and every other
# field are dropped at the projection, not filtered out afterwards, so a new
# bd field can never leak by default. Labels keep only the contract
# vocabulary (human, src:agent, src:human, meta, review:*): session UUIDs
# are dropped and per-identity src:agent:<name> collapses to src:agent.
# Titles are scrubbed of emails, UUIDs, home-directory paths and every
# pattern in docs/backlog-snapshot.redact.
#
# scripts/backlog-snapshot-check.sh lints the committed file for anything
# that should have been scrubbed; `make check` and CI run it. CI has no bd,
# so regeneration is local: `make backlog-snapshot`, review the diff, commit.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
OUT=${1:-$ROOT/docs/backlog-snapshot.md}
REDACT=${BACKLOG_SNAPSHOT_REDACT:-$ROOT/docs/backlog-snapshot.redact}
REPO=${WYK_SNAPSHOT_REPO:-would-you-kindly}

command -v jq >/dev/null || { echo "backlog-snapshot: jq is required" >&2; exit 1; }

WORK=$(mktemp -d)
cleanup() { rm -rf "$WORK" "$OUT.tmp"; }   # a failed run leaves no .tmp in docs/
trap cleanup EXIT
WYK=${WYK:-}
if [ -z "$WYK" ]; then
  (cd "$ROOT" && go build -o "$WORK/wyk" ./cmd/wyk)
  WYK=$WORK/wyk
fi

# Redaction patterns: one Oniguruma regex per line, # comments and blanks
# ignored. Each match in a title becomes [redacted]. Filtered inside jq so a
# list with no patterns (or no file) is simply [] — a grep pipeline under
# pipefail exits 1 on "nothing selected" and doubled the fallback (roborev
# #6174).
REDACTS='[]'
if [ -f "$REDACT" ]; then
  REDACTS=$(jq -Rs 'split("\n") | map(select(test("^\\s*(#|$)") | not))' "$REDACT")
fi
TODAY=$(date -u +%Y-%m-%d)

# Export to a file and check it before rendering. Piped straight into the
# renderer, a failed export surfaced only as jq's "Cannot iterate over
# null": wyk export exits 1 and records the repo's error in the JSON with
# no issue list, but under pipefail the pipeline reports jq's status, and
# the error itself was never printed (would-you-kindly-howl).
EXPORT=$WORK/export.json
export_rc=0
"$WYK" export -repo "$REPO" -closed -compact > "$EXPORT" || export_rc=$?
problem=$(jq -r --arg repo "$REPO" '
  ([.repos[]? | select(.name == $repo)] | first) as $r
  | if $r == null then "repo \($repo) is not in the export; is it registered? (wyk registry list)"
    elif ($r.error // "") != "" then "wyk export could not read \($repo): \($r.error)"
    elif ($r.issues | type) != "array" then "the export has no issue list for \($repo)"
    else empty end' "$EXPORT" 2>/dev/null) || problem="wyk export did not write JSON (exit $export_rc)"
if [ -z "$problem" ] && [ "$export_rc" -ne 0 ]; then
  problem="wyk export exited $export_rc"
fi
if [ -n "$problem" ]; then
  echo "backlog-snapshot: $problem" >&2
  echo "backlog-snapshot: $OUT not changed" >&2
  exit 1
fi

jq -r --arg today "$TODAY" --arg repo "$REPO" --argjson redacts "$REDACTS" '
  def day: if . == null or . == "" then "" else .[0:10] end;
  def epoch: sub("\\.[0-9]+"; "") | sub("Z$"; "+0000")
             | sub("(?<h>[+-][0-9]{2}):(?<m>[0-9]{2})$"; "\(.h)\(.m)")
             | strptime("%Y-%m-%dT%H:%M:%S%z") | mktime;
  def median: sort | if length == 0 then null
                     elif length % 2 == 1 then .[length / 2 | floor]
                     else (.[length / 2 - 1] + .[length / 2]) / 2 end;
  def scrub:
    gsub("[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\\.[A-Za-z]{2,}"; "[email]")
    | gsub("[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}"; "[uuid]")
    | gsub("(/Users|/home)/[^ ]+"; "[path]")
    | reduce $redacts[] as $re (.; gsub($re; "[redacted]"))
    | gsub("\\|"; "\\|");
  def keep_label: . == "human" or . == "src:agent" or . == "src:human" or . == "meta" or startswith("review:");
  def labels: [ (.labels // [])[] | if startswith("src:agent:") then "src:agent" else . end | select(keep_label) ] | unique | join(" ");
  def row: "| \(.id) | \(.status) | P\(.priority) | \(.issue_type) | \(.title | scrub) | \(labels) | \(.created_at | day) |";
  def closed_row: "| \(.id) | P\(.priority) | \(.issue_type) | \(.title | scrub) | \(labels) | \(.created_at | day) | \(.closed_at | day) |";

  (.repos[] | select(.name == $repo) | .issues) as $all
  | ($all | map(select(.status != "closed")) | sort_by(.priority, .id)) as $open
  | ($all | map(select(.status == "closed")) | sort_by(.closed_at, .id) | reverse) as $closed
  | ($all | map(select(.status == "closed" and ((.labels // []) | index("human")) and .closed_at != null and .created_at != null)
           | ((.closed_at | epoch) - (.created_at | epoch)) / 3600) | median) as $human_median_h
  | ($all | map(select((.labels // []) | index("human"))) | length) as $human_total
  | ($all | map(select((.labels // []) | index("src:agent"))) | length) as $agent_filed
  | ($all | group_by(.status) | map({key: .[0].status, value: length}) | from_entries) as $by_status
  | [
      "# Backlog snapshot",
      "",
      "<!-- generated by scripts/backlog-snapshot.sh — do not edit; run `make backlog-snapshot` -->",
      "",
      "Generated: \($today)",
      "",
      "A read-only, scrubbed view of this repo'"'"'s own bd tracker, so the numbers in",
      "the README can be checked against the issues behind them. The live tracker",
      "is not in git (it holds owner emails and working notes); this file keeps",
      "only id, title, type, status, priority, the contract labels",
      "(`human`, `src:agent`, `src:human`, plus `meta` and `review:*`), and",
      "created/closed dates. Titles are scrubbed of emails, UUIDs and paths. See",
      "`docs/CONTRACT.md` for what the labels mean and `docs/WORKFLOW.md` for",
      "the loop they drive.",
      "",
      "## Summary",
      "",
      "| Measure | Value |",
      "|---|---|",
      "| Issues | \($all | length) |",
      ( $by_status | to_entries | sort_by(.key)[] | "| \(.key) | \(.value) |" ),
      "| Human-flagged (lifetime) | \($human_total) |",
      "| Agent-filed (`src:agent`) | \($agent_filed) |",
      "| Median time-to-close, human-flagged | \(if $human_median_h == null then "n/a" else "\(($human_median_h * 10 | round) / 10)h" end) |",
      "",
      "## Not closed (\($open | length))",
      "",
      "| ID | Status | Pri | Type | Title | Labels | Created |",
      "|---|---|---|---|---|---|---|",
      ( $open[] | row ),
      "",
      "## Closed (\($closed | length))",
      "",
      "| ID | Pri | Type | Title | Labels | Created | Closed |",
      "|---|---|---|---|---|---|---|",
      ( $closed[] | closed_row ),
      ""
    ] | join("\n")
' "$EXPORT" > "$OUT.tmp"
# Not an && chain: under set -e a failing member of `a && b` does not abort,
# so a jq error used to print "wrote" and exit 0 (found fixing roborev #6174).
mv "$OUT.tmp" "$OUT"
echo "backlog-snapshot: wrote $OUT"
