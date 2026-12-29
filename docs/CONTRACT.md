# Human-in-the-loop contract

`would-you-kindly` (binary `wyk`) surfaces beads issues that an agent has handed
back to a human. The convention below uses only features bd already supports —
no schema changes, no parallel storage — so any bd CLI or compatible tool can
read and write it.

## The convention

A task is "for a human" when it carries the **`human`** label. That single
label is the only signal `wyk` requires.

Two supporting conventions complete the contract:

| Concern               | Encoding                                                                                                                                                |
| --------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Needs human action**| Label `human`. Set by an agent (or a person) the moment a task requires hands-on work that an agent cannot or should not perform.                       |
| **Instructions**      | The issue **description** holds the specific, ordered steps the human must perform. Treat it as a runbook the human can follow without further context.|
| **Who filed it**      | Label `src:agent` if an agent created the issue, `src:human` if a person did. New issues created through `wyk` or the agent skill always set one; pre-existing issues with no `src:` label are treated as unknown source.|

### Why these and not others

- **`human` label, not status.** bd's built-in statuses (`open`, `in_progress`,
  `blocked`, …) describe workflow state, not audience. A task can be `open` and
  for a human, or `open` and for an agent. Conflating audience with status
  would lose information.
- **Description, not notes.** `bd show --json` and `bd list --json` return
  `description` in their default payload; `notes` is a separate field intended
  for ongoing context. The description is the right place for the *single
  authoritative set of instructions*; notes accrete around it.
- **`src:` prefix on the source label.** Namespaced label prefixes are the
  ecosystem-standard way to encode small, controlled vocabularies in bd
  without inventing a custom field.

### Closing the loop

When the human finishes the task, they close the issue (`bd close <id>`,
or `a` in the TUI). If they cannot complete it and want to bounce it
back to the agent, they remove the `human` label (`bd label remove
<id> human`, or `H` in the TUI).

bd (1.0.4) ships a native **`bd human`** command family that reads the
same `human` label this contract writes, so the two interoperate
directly: `bd human list` is the human-side view (wyk's `human` preset),
`bd human stats` summarizes it, and `bd human respond <id>` adds a
comment **and closes** — equivalent to "done, with an answer". Note the
asymmetry: `bd human respond` ends the round-trip; it is NOT the
bounce-back gesture. To return work to the agent's inbox, remove the
`human` label as above.

The agent discovers bounced-back work via **`wyk inbox`**:

```bash
wyk inbox          # human-readable list across every registered repo
wyk inbox -json    # structured output for LLM ingestion
```

`wyk inbox` runs the canonical query

```
label=src:agent AND NOT label=human AND NOT label=agent-handoff AND status!=closed AND status!=blocked AND status!=deferred AND status!=hooked
```

across every registered workspace. The intent: an issue an agent
filed (`src:agent`) that no longer carries `human`, isn't closed,
and is in a workable status is sitting in the agent's lap — the
human acted on it but left follow-up work. `blocked`, `deferred`,
and `hooked` are excluded for the same reason `bd ready` excludes
them: the blocker is tracked elsewhere — a dependency (`blocked`),
a future date or unstable subsystem (`deferred`), or another
agent's hook (`hooked`, bd 1.0.4's in-flight marker) — and
surfacing the issue as "work this now" sends the agent chasing an
unblocker that hasn't arrived (it reappears the moment its status
returns to open). An issue with an open blocker is left out the same
way even when its status was never set to `blocked` (`bd dep add` does
not change the status; wyk asks `bd blocked`). An issue whose `defer_until` date is still ahead
is left out as well, whatever its status, as `bd ready` does: `bd
update <id> --defer <date> --status open` leaves an issue open but not
yet due. bd's query language has no defer field, so `wyk inbox`
applies this rule to the query's results, and the issue appears on
that date. The agent picks it up, either closes it (work is
done) or re-applies `human` after another step (back to the human
for another round). The label flips trace the conversation.

**Assumption: one agent per workspace (with a coordination escape
hatch).** The `src:agent` label is collective, not per-identity. If two
agents share a workspace (e.g. Claude and another assistant running
concurrently, or two sessions of the same agent), they will both see —
and may both act on — the same inbox items. `wyk-contract/v2` adds the
`agent-handoff` label as a partial mechanism: an agent can fence off a
task another agent owns (it renders **OTHER-AGENT** and is excluded
from the inbox query), with a human expected to orchestrate the overall
coordination. `wyk-contract/v3` adds the per-identity routing described
in the next section for the assignment the `agent-handoff` fence can't
express; `agent-handoff` remains the orthogonal "no agent auto-works
this" signal. `wyk-contract/v4` adds expiring, identity-owned claims
(leases) so concurrent agents can see what is checked out right now —
see "Claims are expiring leases" below.

### Per-identity routing (`src:agent:<name>`, wyk-contract/v3)

When multiple agents share a workspace, route an inbox item to ONE of
them by applying **`src:agent:<name>`** *in addition to* the collective
`src:agent` (which is never removed — so identity-routed work still
matches the collective query and every consumer that keys off exactly
`src:agent`). `<name>` is a label-safe slug: `[a-z0-9][a-z0-9-]*` (no
colon — labels are colon-namespaced — no space, no uppercase).

- **Route** with `wyk handoff --identity <name>` (also valid with
  `-create`), or `bd label add <id> src:agent:<name>` directly.
- **Read** with `wyk inbox --identity <name>`. By default a named inbox
  shows **that identity's routed work PLUS un-routed collective work**
  (`src:agent` with no `src:agent:<other>` sublabel), so a task filed
  without routing isn't stranded where no named agent sees it. Only work
  routed to a *different* identity is hidden. Pass `-strict` to show
  *only* `<name>`'s routed work:

  ```
  # -strict — bd-expressible, routed work only:
  label=src:agent:<name> AND NOT label=human AND NOT label=agent-handoff AND status!=closed AND status!=blocked AND status!=deferred AND status!=hooked

  # default — the routed set above UNION the un-routed collective set.
  # bd 1.0.4 can't express `NOT label=src:agent:*`, so wyk fetches the
  # collective inbox and filters to {routed-to-name} ∪ {no sublabel} in
  # Go (would-you-kindly-r4h7).
  ```

- **Resolve** the identity from `--identity` (highest precedence), then
  the `WYK_AGENT_IDENTITY` env var, then unset. **Unset is exactly the
  collective, pre-v3 behavior**, so single-agent workflows are unchanged.
  A set-but-malformed identity is a usage error, not a silent fall back
  to the collective inbox.

Routed work is private to its identity; un-routed `src:agent` work is
shared (any named agent's default inbox surfaces it, first-come). That's
the intended split — explicit assignment isolates, un-assigned work
stays claimable.

Routing decides whose inbox a bounce-back lands in. It does not say who
is working an issue *right now* — that is the lease, next.

### Claims are expiring leases (wyk-contract/v4)

Several agents working one repo at the same time (each on its own git
branch — assumed practice, not something wyk enforces) need to see,
unambiguously, what is checked out and by whom, without a claim being
tied to a session that may already be dead. v4 makes a claim a
**lease**: owned by a stable agent identity, and expiring unless renewed.

| Concern            | Encoding                                                                                       |
| ------------------ | ---------------------------------------------------------------------------------------------- |
| **The lock**       | bd's own `assignee` + `status=in_progress`, set atomically by `bd update --claim`, which refuses a second holder. |
| **Who holds it**   | bd metadata `wyk.lease.owner` — the agent identity, never a session ID.                        |
| **Until when**     | bd metadata `wyk.lease.until` — RFC3339. Default TTL 2h (`wyk config set claim_ttl …`, `$WYK_CLAIM_TTL`). |
| **Where the work is** | bd metadata `wyk.lease.branch` — the holder's git branch at claim time.                     |

**Identity.** Resolved in this order, so concurrent agents never share
one without anyone configuring anything:

1. `-identity`, then `$WYK_AGENT_IDENTITY` — for an agent with a role and
   the context to name itself (`reviewer`, `release-bot`). The name
   survives restarts.
2. The Claude Code session: `claude-<first 8 chars of the session ID>`,
   from `$CLAUDE_CODE_SESSION_ID` (the Stop hook reads it from its
   payload). The default for an ordinary agent session — unique per
   concurrent agent, zero setup. Tying it to the session is safe because
   leases expire: a session that ends stops renewing and its claims lapse
   one TTL later. A NEW session is a new identity, so it sees its
   predecessor's still-live claims as someone else's until they lapse
   (or it takes one over with `-force`).
3. bd's actor chain (`$BEADS_ACTOR`, git `user.name`, `$USER`) — a human
   at the CLI or TUI outside any agent session; the same value a bare
   `bd update --claim` writes as assignee.

Only claims use the session default. Inbox routing (`src:agent:<name>`)
keeps requiring an explicit identity, since a bounce-back routed to a
session would be stranded when it ends. `wyk doctor` warns when the
identity falls through to bd's actor while several lease owners exist.

**Expiry is computed on read.** Nothing sweeps the workspace and no
daemon runs. A reader compares `wyk.lease.until` with the clock: past
it, the lease is **expired** and the issue is claimable by takeover. The
gate is bd's status — only `in_progress` (and `hooked`) issues can carry
a lease, so a stale stamp on a reopened issue holds nothing. A claim
made with raw `bd update --claim` (no stamp) gets an **implicit** lease:
owner = assignee, expiry = `updated_at` + the configured TTL (`wyk claim
-ttl` sets the length of the new lease only). `hooked` issues are held
by a non-wyk agent with no knowable expiry and stay held.

**Renewal is the heartbeat.** `wyk claim -renew [<id>]` extends a lease
(with no id: every lease the identity holds). The agent-nudge Stop hook
(`wyk hook install-nudge`) renews on every turn, so a working Claude
session never lets its claims lapse and a dead one loses them one TTL
later.

**The commands.**

```bash
wyk next                   # inbox → ready → lapsed claims, minus other identities' live leases
wyk next -claim -json      # claim the top pick in the workspace you are in (exit 4: nothing to claim; exit 3: taken first, run it again; -all for every repo)
wyk claim <id>             # take a lease; exit 3 names the holder if it's live and not yours
wyk claim -renew           # keep everything I hold alive
wyk claim -release <id>    # unassign, reopen, drop the stamp (a note names the holder when the lease was not yours)
wyk claim -force <id>      # take over a LIVE lease (leaves a note naming the previous holder)
```

An open issue that is merely *assigned* (this project assigns at
creation) is not checked out: `wyk claim` clears the assignment and
claims atomically, noting the previous assignee. If its clear raced
another agent's successful claim, it hands that agent's assignee back.
Issues labelled `human` or `agent-handoff` are fenced: `wyk next` never
offers them and `wyk claim` refuses them (exit 3) without `-force`.

Taking over an expired lease is not an error: it reassigns the issue
and appends a note (`lease from <old> expired at <t>; taken over by
<new>`), so the trail stays on the issue. A row still assigned to me
whose lease lapsed is mine to resume; re-claiming it just renews.

**One winner.** Wherever bd allows it, a lease write ends in bd's atomic
`--claim`, the one write bd will refuse. A takeover first releases the
lapsed holder's claim *as that holder* (`bd --actor <old> update <id>
--claim --status open --assignee ""`, which bd refuses once anyone else
has claimed the issue) and then claims it; of several agents taking over
the same lapsed lease, one gets it and the rest get exit 3 naming the
winner. A renewal is a `--claim` too, so a holder whose lease was taken
over is refused rather than stamped back on top of the new holder. bd's
history therefore shows the release under the old holder's name; the
note says who did it.

What remains open, because bd checks who holds an issue and nothing
else:

- **A renewal during a takeover.** bd does not look at when the lease
  runs out, so a holder that renews between a taker's read and the
  taker's release still loses the lease to that taker.
- **A renewal during a release.** bd accepts `--claim` on an open,
  unassigned issue, so a holder whose issue is returned to the pool
  between its read and its write takes it back and is told "renewed".
  A closed issue is not claimable; a renewal never reopens one.
- **Holders bd cannot name.** bd refuses `--claim` on an in-progress
  issue with no assignee and on a `hooked` one. A takeover there is
  still an unconditional reassign, followed by a re-read that tells a
  caller whose stamp was overwritten; a taker whose re-read comes
  before a second taker's write is still told it took over, and so is
  the second. A renewal of the caller's own issue in those two states
  is still a metadata-only write.

**What a reader does with a lease** — the rule every consumer (`wyk
next`, the TUI's owner badge, the agent's own judgement) follows:

- Live, someone else's → **don't touch it.** (`wyk claim` names the holder; the TUI shows only `AGENT`.)
- Live, mine → resume it; renew while working.
- Expired → claimable; `wyk next` offers it. The TUI does not show expiry.

`agent-handoff` stays the orthogonal, human-orchestrated fence: a lease
says who is on an issue *now* and lapses on its own; `agent-handoff`
says no agent should auto-work it until a human lifts the label.

Prefer scoping heavy multi-agent collaboration to separate workspaces
(one bd workspace per agent identity) only when leases plus per-identity
routing within one workspace prove insufficient.

**Partial-failure visibility for `wyk inbox -json`.** When one
registered repo's bd is broken (moved, deleted, daemon unreachable),
`wyk inbox` silently omits its contribution and returns the union
from the working repos. The exit code is non-zero only if *every*
repo fails. An LLM consuming the JSON should treat an unexpectedly
empty inbox as a possible-failure signal rather than ground truth —
the silent-partial-failure policy matches the multi-repo TUI's
behaviour but is worth knowing.

### The agent's side: `pkg/handoff` and `wyk handoff`

When an agent decides to hand a task back, the canonical call is
[`pkg/handoff.BounceToHuman`](../pkg/handoff/handoff.go):

```go
import "github.com/raylytics/would-you-kindly/pkg/handoff"

// c is any handoff.Mutator — beads.Client satisfies it directly.
err := handoff.BounceToHuman(ctx, c, "wyk-42", runbook)
```

For agents that aren't Go programs, `wyk handoff` exposes the same
operation at the CLI:

```bash
cat <<EOF | wyk handoff wyk-42
## Summary
The staging database password is due for rotation.

## Steps
1. Open 1Password vault 'Engineering / Staging'.
2. Rotate the entry 'staging-postgres'.
3. Update Heroku config: heroku config:set …

## Why this needs you (please confirm this is accurate)
The vault and the Heroku account need your sign-in; I have neither.

## What unblocks me when this returns
A note on this issue saying the password is rotated. I then re-run the
staging deploy to confirm it still connects.
EOF
```

Both routes tag the issue with `human` first, then overwrite its
description with the runbook. If the description write fails after
the label landed, the issue is left flagged with the previous
description — a retry preserves the flag, so the human can still
discover the handoff while the agent figures out the recovery.

**`-create` mode and the orphan policy.** `wyk handoff -create
"<title>"` runs `bd create` first, then `BounceToHuman` against the
new ID. The two steps are NOT transactional: if `bd create` succeeds
but `BounceToHuman` fails afterwards, the issue exists with the
`src:agent` label and the bd-default description, but without the
`human` label or the runbook. We deliberately do NOT auto-delete the
orphan — losing data on a transient bd hiccup is worse than the
orphan, and a recoverable orphan can be retried. The CLI prints an
explicit WARNING with the orphan ID and cleanup commands; agents
consuming the CLI's exit codes should check stderr too.

**The handoff hook and `external_ref`.** When a handoff hook is
configured (`wyk config set hooks.handoff.command …`), every
transition on the human side of this contract — `human` added,
`human` removed, a human-labelled issue closed — is also sent to that
command as JSON, so another task manager can mirror the human's list.
The hook runs after every bd write has landed and never rolls one
back. Whatever reference the hook returns is stored in bd's own
`external_ref` field on the issue (not a label), and echoed back on
later events so the script can update rather than duplicate. The
full payload and result contract is [`HOOKS.md`](HOOKS.md). Nothing
here changes for workspaces without a hook, and transitions made with
the raw `bd` CLI do not fire it.

## Acting on the inbox

The inbox query (`label=src:agent AND NOT label=human AND NOT
label=agent-handoff AND status!=closed AND status!=blocked AND
status!=deferred AND status!=hooked`) returns issues an agent filed
that nothing is blocking — neither the human, another tracked
issue, a defer date, nor another agent's hook. The convention is to **work them**, not just note
them. If `wyk inbox` returns items, the agent's default next move
is to pick up the highest-priority one and resume — that's the loop
the round-trip is designed to enable. Letting inbox items
accumulate without action defeats the contract.

Exceptions are narrow:

- The user is mid-conversation about something explicitly urgent
  (production fire, release window).
- The "What unblocks me when this returns" artifact is genuinely
  missing (re-flag `human` with a note explaining what's still
  needed — don't sit silently with a half-resolved issue).
- The row renders as **WAITING-ON-HUMAN** in the TUI's Turn column.
  This is an `src:agent` issue with at least one `human`-labeled
  blocker via `bd dep add`. The agent cannot make progress on
  these rows until the blocker closes; the convention treats them
  as inbox-excluded so the "work them now" imperative does not
  fire on tasks that can't move.

## Cross-agent coordination: the `agent-handoff` label

When more than one agent works the same repo, an agent that must
**not** touch a task another agent owns flags it with the
`agent-handoff` label. The row then renders as **OTHER-AGENT** in
the TUI's Turn column (a distinct fourth state alongside HUMAN,
AGENT, and WAITING-ON-HUMAN), and the inbox query excludes it so the
"work them now" imperative never fires on it.

The assumption is that **a human orchestrates** the coordination —
wyk deliberately does not arbitrate which agent does what. The label
exists only to call the situation out distinctly so it's handled on
purpose rather than two agents colliding on the same work. Remove the
label (`bd label remove <id> agent-handoff`) once the coordination is
resolved and the task is yours to act on.

## Status lifecycle

bd 1.0.4's seven built-in statuses, with the convention for picking each:

| Status        | Use when                                                                |
|---------------|--------------------------------------------------------------------------|
| `open`        | Actionable now. The default for newly-filed issues.                      |
| `in_progress` | Someone has claimed it — `wyk claim` (a lease with an expiry, v4) or `bd update --claim`. Both set this AND assign. |
| `hooked`      | Attached to an agent's hook — bd's own in-flight marker for hook-driven agent work. Treat like `in_progress` belonging to someone else; excluded from `bd ready` and the wyk inbox. |
| `blocked`     | Waiting on another tracked bd issue. Record it with `bd dep add <id> <blocker-id> --dolt-auto-commit=on`. |
| `deferred`    | Waiting on a subsystem that hasn't stabilised yet (WIP UI, redesigned API, polish that depends on an unfinished feature). Hidden from `bd ready` and the TUI's `ready` preset. |
| `pinned`      | Persistent — stays open indefinitely (standing instructions, recurring checklists). Never a queue entry; `bd close` requires `--force` on it. |
| `closed`      | Done. Post-commit hook auto-closes from `Closes:`/`Fixes:`/`Resolves:` trailers. |

Default to **open**. Reach for **deferred** instead of holding-open
when the blocker is "the rest of the project hasn't caught up yet" —
holding-open implies someone should do this now and clutters the
ready view. Reach for **blocked** when the blocker IS another
tracked issue (use `bd dep add <id> <blocker-id>` so the
unblock-on-close chain works). Reach for **the `human` label + handoff** only when a
human is genuinely required to do the remaining work.

A common failure mode: filing a task for screenshots / docs /
follow-up polish on a feature that isn't shipped yet and leaving
it open. That task should be deferred; opening it implies it's
ready for someone to pick up, which it isn't.

## The runbook structure (required)

A handoff is more than a label change — it's a **claim** by the
agent that the human is genuinely required, and a **spec** of
what the agent needs back. Both have to be in the description
text the human reads.

A human task is one of two shapes, and the agent decides which
**before** writing the runbook:

- A **task** — the human is asked to **do** something (click through
  a third-party UI, rotate a secret, approve a PR). The runbook's
  actionable section is `## Steps`: the directions the human follows.
  A task without directions is not a task; the human would have to
  re-derive the agent's context to act on it.
- A **question** — the human is asked to **answer or decide**
  something (which vendor, whether to spend, which of two designs).
  The runbook's actionable section is `## Question`: the exact question,
  the options weighed, and the agent's recommendation. A question
  must not be dressed up as steps ("1. Decide X"), and a question
  that a reply in the current conversation would answer is asked
  there, not handed off.

`wyk handoff` **refuses** a runbook that carries neither heading
(exit 64) — the check runs in `-dry-run` too, so a dry run vouches
for a runbook the real write would accept. `wyk handoff -template`
prints the task skeleton; `wyk handoff -template -question` prints
the question skeleton.

Every handoff description carries four sections, in this order. The
human reads **what this is and what to do** before any of the agent's
justification — the summary and the actionable section lead, the
agent's self-verification sits below them:

1. **`## Summary`** — one or two sentences: what this is and, in
   plain terms, what the human needs to do or decide. The human
   reads this first, at a glance, before the actionable section
   (Steps or Question) and well before the agent's reasoning.
2. One of:
   - **`## Steps`** (task) — numbered directions the human can
     follow without re-deriving the agent's context: every command,
     URL, file path and account involved, in order, then a
     verification step. Last step: "Close this issue when complete."
   - **`## Question`** (question) — the exact question as one
     sentence ending in `?`, the options considered with the
     consequence of each, the agent's recommendation, and where to
     record the answer (a `bd note` on the issue, then bounce back
     with `H`; close if the question is moot).
3. **`## Why this needs you (please confirm this is accurate)`** —
   the agent's self-verification. Names three concrete attempts
   the agent ran, the boundary it hit, and why no workaround
   exists. Phrased as a claim the human is invited to push back
   on. It sits **below** the steps on purpose: the human acts first
   and reads this only to decide whether to push back. If the agent
   overclaimed, the human bounces it back with `H` and the issue
   lands in `wyk inbox` for the agent to try harder.
4. **`## What unblocks me when this returns`** — the concrete
   artifact the agent expects when the issue closes or bounces
   back (credential at a known path, URL in a constant, decision
   recorded in the description). For a question: what the agent
   will do with each answer. Without this, the next agent that
   picks up the bounce-back has no idea what changed.

These sections are not aesthetic preference — they are how the
contract makes the handoff legible to the human and keeps state
visible across the round-trip. The order is load-bearing too: lead
with the agent's justification and the human has to wade through
"here's what I tried" before learning what they're even being asked
to do. Skip the sections and you get either (a) a handoff for
something the agent could have done itself, with no way for the
human to push back, (b) a "please do X" with no directions, which
the human bounces straight back, or (c) a returned issue the next
agent can't resume from.

## Exact bd commands

### File a human-flagged task (agent)

```bash
wyk handoff -create "Configure production OAuth client" -priority 1 <<'EOF'
## Summary

Create a production Google OAuth client in the Cloud Console and drop
its client ID into this issue — I can't reach the prod console myself.

## Steps

1. Sign in to console.cloud.google.com as the prod service account.
2. Create an OAuth 2.0 client of type "Web application".
3. Add https://app.example.com/auth/callback to authorized redirect URIs.
4. Copy the client ID and secret into 1Password at "Prod / OAuth / Google".
5. Paste the client ID (only) into this issue's notes via `bd note`.
6. Close this issue when complete.

## Why this needs you (please confirm this is accurate)

I cannot create the OAuth client myself: the Google Cloud Console
requires interactive auth with the prod service account, which is
behind your hardware key. What I tried: `gcloud iam service-accounts
list` (returned only my dev account), `gcloud auth print-access-token`
(no prod scope), and checking ~/.config/gcloud (no prod credentials
cached). No workaround — the console click flow is the only path.

## What unblocks me when this returns

The client ID in a `bd note` on this issue. With that ID I can
update the config file at `config/oauth.ts` and verify the auth
flow. The secret stays in 1Password — I don't need it.
EOF
```

`wyk handoff -create` runs `bd create` with `src:agent`, checks the
runbook has the required sections, then adds `human`. An agent does not
call `bd create` itself: the guard hook `wyk init` installs blocks it.

### File a human-flagged question (agent)

```bash
wyk handoff -create "Which auth provider should staging use?" <<'EOF'
## Summary

Staging needs an auth provider and the choice commits us to a vendor
contract. Pick Auth0 or Clerk (I recommend Auth0; trade-offs below).

## Question

Should staging use Auth0 or Clerk?

- A: Auth0 — already on the prod account; pricier per MAU.
- B: Clerk — cheaper; a second vendor to onboard and pay.
Recommendation: A, to keep one vendor until usage justifies a switch.

Reply in a `bd note` on this issue, then bounce it back with H.
Close it instead if the question is moot.

## Why this needs you (please confirm this is accurate)

Choosing a provider commits us to a vendor contract, which is not
mine to sign. I ruled out rolling our own (auth is out of scope for
this milestone) and confirmed both candidates support our OIDC flow.

## What unblocks me when this returns

The choice in a note. A → I reuse prod's tenant config in
`config/auth.ts`; B → I open a Clerk onboarding task and wire the
new keys.
EOF
```

### File a human-flagged task (person, at the CLI)

```bash
bd create "Review the Q3 access audit before Friday" \
  --description="Open the audit at https://example.atlassian.net/wiki/Q3-access and confirm or revoke each row by Friday EOD." \
  --labels=human,src:human \
  --priority=1
```

### Filter to exactly the human-flagged work

The canonical query — used by `wyk`'s dedicated human-view keystroke — is:

```bash
bd query "label=human AND status!=closed" --json
```

Near-equivalent flag-based form (handy in shell pipelines):

```bash
bd list --label=human --status=open,in_progress,blocked --json
```

This omits `deferred` (and any future non-closed statuses bd may add),
so it can return a strict subset of the canonical query. `wyk` uses the
`bd query` form because it composes cleanly with future predicates
(e.g. `AND priority<=1`) and won't drift if bd adds new statuses.

### Discover handoffs from an agent specifically

```bash
bd query "label=human AND label=src:agent AND status!=closed" --json
```

### See what humans have filed for themselves

```bash
bd query "label=human AND label=src:human AND status!=closed" --json
```

## Versioning the contract

This document is the contract. If the labels or the field-mapping change,
bump the **Schema** line below and update `wyk`'s preset query strings in the
same commit.

### Migrating between contract versions

The contract is **additive by design**, which keeps migration cheap:

- Every version so far only *adds* an optional label (`v2` added
  `agent-handoff`; a future `v3` adds `src:agent:<name>`). Existing issues
  stay valid — an issue filed under `v1` is still a correct `v2`/`v3` issue;
  it simply doesn't carry the newer optional labels. **No relabeling is
  required to upgrade.**
- Because the encoding is plain bd labels with no parallel storage,
  *downgrading* is just as safe: an older `wyk` ignores labels it doesn't
  know, so a newer-version issue still shows up (minus the newer behavior).
- The one hard rule: `wyk`'s query strings and this document move together
  in the same commit (above), so a given `wyk` build and the contract it
  speaks are never out of sync.

There is intentionally **no `wyk migrate` command** — additive versioning
means there's nothing to rewrite. If a future version ever makes a
*breaking* change (renaming or repurposing a label), it will ship a
one-shot relabel command and call it out here explicitly.

**Schema:** `wyk-contract/v4`

Changelog:
- **v4** — claims become expiring, identity-owned leases: bd metadata
  `wyk.lease.{owner,until,branch}` on top of bd's own `--claim`, expiry
  computed on read (no daemon), implicit leases for bare bd claims, and
  the `wyk claim` / `wyk next` commands plus Stop-hook renewal. New
  config key `claim_ttl` and env `$WYK_CLAIM_TTL`. The TUI's `mine`
  preset now defaults to the claim identity (`$WYK_AGENT_IDENTITY`, then
  bd's actor) instead of git `user.email`, so it matches the assignee bd
  writes. Additive: no labels change, the inbox query is unchanged, and
  an issue without lease metadata reads exactly as before (its
  in_progress claim simply gains an implicit expiry).
- **v3 (amended 2026-08-19)** — the inbox queries additionally exclude
  bd 1.0.4's `status=deferred` and `status=hooked`, on the 2026-06-10
  amendment's exact rationale: a deferred issue's unblocker (a date, a
  stabilising subsystem) hasn't arrived, and a hooked issue is already
  attached to another agent's hook — neither is "work this now". Same
  additive narrowing; issues reappear when their status returns to open.
- **v3 (amended 2026-06-10)** — the inbox queries additionally exclude
  `status=blocked`: a task whose tracked blocker is still outstanding
  isn't actionable, and surfacing it as work-now contradicted the
  inbox's "the unblocker has arrived" reading. Additive narrowing in
  the same spirit as v2's `agent-handoff` exclusion; no relabeling,
  no behavior change for issues without a blocked status.
- **v3** — adds optional per-identity routing: the `src:agent:<name>`
  label (layered on the collective `src:agent`), `wyk inbox --identity`
  / `wyk handoff --identity`, and the `WYK_AGENT_IDENTITY` env var.
  Fully backward-compatible — with no identity, behavior is identical to
  v2. A named inbox defaults to routed + un-routed work (the unclaimed
  sweep); `wyk inbox --identity <name> -strict` narrows to routed-only.
- **v2** — adds the `agent-handoff` label (badge AGENT-HANDOFF) and
  excludes it from the agent inbox query.
- **v1** — initial contract: `human` / `src:agent` / `src:human` labels
  and the agent inbox query.
