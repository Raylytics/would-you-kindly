package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/raylytics/would-you-kindly/internal/hooks"
	"github.com/raylytics/would-you-kindly/internal/lease"
	"github.com/raylytics/would-you-kindly/internal/sanitize"
)

// agentInboxQuery and humanTasksQuery are the canonical bd query
// expressions for the two convention-driven views. Kept as
// constants so the prose form (conventionsBody) and the structured
// form (conventionsStructured) interpolate the SAME string —
// previously the two forms duplicated the literal query text and
// could silently drift.
// agentInboxQuery is defined in terms of inboxQuery (cmd/wyk/inbox.go)
// rather than as a second hand-maintained literal: what `wyk
// conventions` / `wyk doctor` TEACH must be the string `wyk inbox`
// RUNS, by construction — the two literals drifted apart was exactly
// the failure mode a "kept in lockstep" comment couldn't prevent
// (roborev #3984).
const agentInboxQuery = inboxQuery
const humanTasksQuery = "label=human AND status!=closed"

// conventionsBody is the agent-ready tip printed by `wyk conventions`.
// Kept as a package-level value so doctor.go (the Conventions stanza)
// can reference the same canonical text — drift between what doctor
// says and what `conventions` prints would itself be a discoverability
// failure. Surface from one place.
var conventionsBody = `bd / wyk task labels
====================

wyk filters task issues by these labels. Apply them when filing (with wyk create / bd create).

NOTE the create flag is --labels="a,b" (or -l), comma-separated. 'bd
create' has no --add-label: bd rejects it, prints its global-flags help,
and creates NOTHING -- and because that output reads as help rather than
an error, the issue silently never gets filed. (--add-label/--remove-label
DO exist on 'bd update' — for existing issues only.)

  - Tasks for a HUMAN    → --labels="human,src:agent"
                           (these surface in the TUI's human view -- 'tab' cycles to it, or start with
                           'wyk -preset human' -- and in 'wyk --probe')
  - Tasks the AGENT owns → --labels="src:agent" only
  - Another AGENT's work → --labels="agent-handoff,src:agent" (badge OTHER-AGENT):
                           a different agent is working it; do NOT interfere,
                           a human orchestrates. Excluded from the inbox below.

The back-and-forth handshake: a human REMOVES the 'human' label when they're
done. The agent's inbox is then anything matching:

    ` + agentInboxQuery + `

…minus any issue whose defer_until date is still ahead, and any issue
with an open blocker (bd ready's rules; bd's query language has no defer
field, and 'bd dep add' does not set the blocked status, so 'wyk inbox'
applies both). Read the inbox with 'wyk inbox' (-json for structured
ingest), not the raw query, or a task deferred to a later date, or one
waiting on another issue, shows up as work for now.

By default 'wyk inbox' (and the other multi-repo commands: stats, activity,
dashboard, depgraph, export) query EVERY registered repo, so a human can
bounce work back from any checkout. Set 'wyk config set default_scope cwd'
to default instead to the repo containing the current directory; '-all' (or
'WYK_DEFAULT_SCOPE=all') restores the cross-repo view for a single run.

Per-identity routing (multi-agent workspaces, wyk-contract/v3)
--------------------------------------------------------------

When several agents share a workspace, the collective 'src:agent' inbox
would hand the same items to all of them. Route work to ONE agent by
ALSO applying 'src:agent:<name>' (layered on 'src:agent', which is never
removed): 'wyk handoff --identity <name>' (or '-identity' with -create),
or 'bd label add <id> src:agent:<name>'. That agent then scopes its
inbox with 'wyk inbox --identity <name>' (or the WYK_AGENT_IDENTITY env).
A named inbox shows that identity's routed work PLUS un-routed collective
work (so nothing filed without routing is stranded); add '-strict' for
routed-only. With no identity, everything behaves exactly as the
collective inbox above — single-agent workflows are unchanged.

Claims are expiring leases (several agents, one workspace, wyk-contract/v4)
---------------------------------------------------------------------------

Work on your own git branch, and check work out before starting it:

    wyk next -claim          # what you already hold → inbox → ready → lapsed claims; claims the top pick
    wyk claim <id>           # claim a specific issue (exit 3: another agent holds it)
    wyk claim -renew         # keep everything you hold alive
    wyk claim -release <id>  # give it back

A claim is a LEASE owned by your agent identity — $WYK_AGENT_IDENTITY if
you have a role name, else claude-<session id> (automatic, unique per
session), else bd's actor — and it EXPIRES after claim_ttl (default 2h) unless
renewed — the Stop hook renews on every turn, for the identity in ITS
environment: a name given with -identity or set for one command only is
not renewed by it (wyk claim says so; renew that one by hand). It is stored on the issue
as bd metadata wyk.lease.owner / .until / .branch alongside bd's own
assignee + in_progress. Expiry is computed on read; nothing sweeps.

  - 'wyk claim <id>' exits 3 and names the holder when another agent
    holds a live lease: do NOT touch that issue. (The TUI shows no
    holder and no expiry; ask the CLI.)
  - A lease whose holder stopped renewing is claimable (wyk next offers
    it; claiming leaves a note naming the previous holder).
  - Set WYK_AGENT_IDENTITY only for an agent with a role ('reviewer');
    plain agent sessions are told apart by their session ID already.
  - SUBAGENTS share their parent session's ID, so a coordinator and the
    subagents it starts are ONE identity: each is told an issue the
    other holds is its own. Give every subagent that claims work its
    own name (WYK_AGENT_IDENTITY=<role>-1 wyk claim <id>, the same name
    on every wyk command it runs), and have it renew under that name
    ('wyk claim -renew'): the Stop hook renews only the session's own
    identity. 'wyk claim <id>' answering "renewed"
    for an issue you never claimed means someone sharing your identity
    already holds it: leave it.
  - A NEW session (including after /clear) is a new identity: your
    earlier claims show as another agent's until they lapse. Resume one
    now with 'wyk claim -force <id>', or set WYK_AGENT_IDENTITY for a
    name that survives sessions.

Prefer 'wyk handoff <id>' over hand-rolling these labels — it applies the
right labels AND lets you attach a runbook from stdin in one shot.
'wyk handoff -create "<title>"' files a new bd issue and hands it off
atomically (with src:agent on creation), the recommended one-step path.

Acting on the inbox (not just noticing it)
------------------------------------------

If 'wyk inbox' returns items at any point in a session, the
default move is to WORK them now, not to acknowledge them and
continue elsewhere. The inbox by construction holds tasks where
the human is no longer blocking the agent — the artifact has
arrived, the decision is made. Treating them as 'things to handle
later' defeats the round-trip.

Exceptions:
  - The user is mid-conversation about something explicitly
    urgent.
  - The 'What unblocks me when this returns' artifact is actually
    missing (re-flag 'human' with a note explaining what's still
    needed; don't sit silently).
  - The row renders as WAITING-ON-HUMAN in the TUI — an agent task
    whose dependency set includes a human-labeled task. The
    blocker isn't closed yet, so the agent literally can't move
    this row forward. Skip to the next inbox item.

Status lifecycle (pick the right one when filing or updating)
-------------------------------------------------------------

bd (1.0.4) has seven built-in statuses; the convention is when to
use each:

  - open         actionable now; ready to work or to hand off.
  - in_progress  someone has claimed it. 'wyk claim' (an expiring
                 lease) or 'bd update --claim' sets this; both assign.
  - hooked       attached to an agent's hook — bd's own in-flight
                 marker for hook-driven agent work. Treat like
                 in_progress belonging to someone else; excluded
                 from 'bd ready' and the wyk inbox.
  - blocked      waiting on another tracked bd issue. Record it with
                 'bd dep add <id> <blocker-id> --dolt-auto-commit=on'
                 so the blocker is explicit; the dependency closes →
                 this unblocks. (There is no --add-dependency flag.)
  - deferred     waiting on a subsystem that hasn't stabilised
                 yet. Use this when the task is real but
                 prematurely actionable — screenshots of a WIP
                 UI, automation for an API still being redesigned,
                 etc. Deferred issues are hidden from 'bd ready'
                 and the TUI's 'ready' preset; they reappear when
                 you 'bd update --status open'.
  - pinned       persistent; stays open indefinitely (standing
                 instructions, recurring checklists). Never a work
                 queue entry — 'bd close' needs --force on it.
  - closed       done. The post-commit hook auto-closes from
                 'Closes:'/'Fixes:'/'Resolves:' trailers.

Default to OPEN. Reach for DEFERRED instead of holding-open when
the blocker is "the rest of the project hasn't caught up yet" —
holding-open implies someone should do this now and clutters the
ready view. Reach for BLOCKED when the blocker IS another tracked
issue.

The runbook structure (REQUIRED, not optional)
----------------------------------------------

A handoff is a claim by the agent that the human is genuinely required
AND a spec of what the agent needs back. Both have to be in the
runbook. Before writing one, decide which of two things you are
asking for — the runbook's actionable section says which, and 'wyk
handoff' REJECTS a runbook that has neither heading:

  - A TASK: you need the human to DO something (click through a UI,
    rotate a secret, approve a PR). Actionable section is "## Steps" —
    the directions they follow. A task without directions is not a
    task, it's a wish.
  - A QUESTION: you need the human to ANSWER or DECIDE something.
    Actionable section is "## Question" — the exact question, the
    options you weighed, and your recommendation. Do not dress a
    question up as steps ("1. Decide X") and do not hand off a question
    that a reply in the current conversation would answer — ask it there.

Every handoff description includes four sections, in this order — the
human reads what this is and what to do before any of your justification:

  ## Summary
      One or two sentences: what this is and, in plain terms, what the
      human needs to do (or decide). The human reads this first.

  ## Steps                                (TASK shape)
      Numbered directions the human can follow without re-deriving
      your context: every command, URL, file path and account
      involved, in order, then a verification step, then "Close this
      issue when complete."

  ## Question                             (QUESTION shape)
      The exact question as one sentence ending in "?", the options
      considered with the consequence of each, your recommendation,
      and where to record the answer (a bd note on the issue, then
      bounce back with H).

  ## Why this needs you (please confirm this is accurate)
      Two-line statement of (a) what the agent tried (three concrete
      attempts), (b) where it hit the wall, (c) why no workaround
      exists. Phrased as a CLAIM the human is asked to validate —
      if it's wrong, the human bounces back with H and the agent
      tries harder. It sits below the actionable section (Steps or
      Question) so the human can act first and only read it to push back.

  ## What unblocks me when this returns
      The artifact the agent expects to find when this comes back
      (credential at known path, URL in a constant, decision in
      the description). Without this the next agent that picks
      it up cannot resume.

'wyk handoff -template' prints the task skeleton; add '-question'
for the question skeleton.

Example: file a P1 human TASK
-----------------------------

    wyk handoff -create "<imperative>" -priority 1 <<'RUNBOOK'
    ## Summary
    <One or two sentences: what this is and what you need to do.>

    ## Steps
    1. <command / URL / file, in order>
    2. ...
    3. <verify it worked>
    4. Close this issue when complete.

    ## Why this needs you (please confirm this is accurate)
    I cannot <X> because <capability lacked>. What I tried: <three
    attempts>. No workaround because <reason>.

    ## What unblocks me when this returns
    <concrete artifact>
    RUNBOOK

(Not raw 'bd create': the guard hook 'wyk init' installs blocks it for
agents, and it skips the runbook check and the session stamp.)

Example: file a human QUESTION
------------------------------

    wyk handoff -create "Which auth provider should staging use?" <<'RUNBOOK'
    ## Summary
    Staging needs an auth provider and the choice commits us to a vendor
    contract — pick Auth0 or Clerk (my recommendation and the trade-offs below).

    ## Question
    Should staging use Auth0 or Clerk?
    - A: Auth0 — already on the prod account; pricier per MAU.
    - B: Clerk — cheaper; another vendor to onboard.
    Recommendation: A, to keep one vendor.
    Reply in a bd note on this issue, then bounce back with H.

    ## Why this needs you (please confirm this is accurate)
    Picking a provider commits us to a vendor contract; not my call.
    I ruled out <X> because <reason>.

    ## What unblocks me when this returns
    The choice in a note. A → I reuse prod's tenant config; B → I open
    a Clerk onboarding task.
    RUNBOOK

Full contract: https://github.com/raylytics/would-you-kindly/blob/main/docs/CONTRACT.md
`

// conventionsText is what `wyk conventions` prints: the static body
// plus the handoff-hook section, which depends on this machine's
// config (would-you-kindly-2pwr.8). An agent must learn BEFORE it runs
// `wyk handoff` that the handoff will also create a task elsewhere.
func conventionsText(cfg hooks.Config) string {
	return conventionsBody + handoffHookProse(cfg)
}

// handoffHookDocsURL is where the payload contract and adapter guide live.
const handoffHookDocsURL = "https://github.com/raylytics/would-you-kindly/blob/main/docs/HOOKS.md"

// handoffHookReplayCommand is the one-liner that re-sends an event.
const handoffHookReplayCommand = "wyk hook dispatch <handoff|bounce|close> <id>"

// handoffHookProse renders the hook section of the text form.
func handoffHookProse(cfg hooks.Config) string {
	var b strings.Builder
	b.WriteString(`
Handoff hook (mirroring human tasks into another task manager)
--------------------------------------------------------------

`)
	if !cfg.Enabled() {
		b.WriteString(`No handoff hook is configured on this machine: a handoff lives in bd
only. 'wyk config set hooks.handoff.command <cmd>' (or $` + handoffHookEnvVar + ` for
one run) mirrors human tasks into another task manager; see
` + handoffHookDocsURL + `
`)
		return b.String()
	}
	events := "handoff, bounce, close"
	if len(cfg.Events) > 0 {
		names := make([]string, len(cfg.Events))
		for i, e := range cfg.Events {
			names[i] = string(e)
		}
		events = strings.Join(names, ", ")
	}
	fmt.Fprintf(&b, `A handoff hook IS configured on this machine:

    %s    (events: %s)

So 'wyk handoff' does more than label the bd issue. After every bd
write it runs that command, which creates (or updates) a task in the
external manager; the ref the script answers is stored in the issue's
external_ref field (carried by 'wyk inbox -json' and 'wyk export') and
the URL is added as a bd note. Closing or bouncing the issue through
wyk (TUI, post-commit auto-close) completes the mirror too; a raw 'bd
label' / 'bd close' does not.

  - 'wyk handoff -dry-run' prints "would run handoff hook: …" first.
  - Exit 3 from 'wyk handoff' means the bd handoff LANDED but the
    mirror failed: do not retry the handoff. Fix the cause, then
    replay with the printed command:
        %s
  - 'wyk doctor' pings the hook; 'wyk hook dispatch ping' does too.
  - '-due <date>' with '-create' sets a deadline the mirror can show.

Payload contract and adapter guide: %s
`, sanitize.Inline(cfg.Command), events, handoffHookReplayCommand, handoffHookDocsURL)
	return b.String()
}

// conventionsJSON is the structured form for programmatic ingestion.
// Agents pipe `wyk conventions -json` into their tooling and can
// branch on the schema without parsing prose. Schema is intentionally
// stable: callers index by the exact keys here.
type conventionsJSON struct {
	Labels struct {
		Human        string `json:"human"`
		SrcAgent     string `json:"src:agent"`
		SrcHuman     string `json:"src:human"`
		AgentHandoff string `json:"agent-handoff"`
	} `json:"labels"`
	Queries struct {
		HumanTasks string `json:"human_tasks"`
		AgentInbox string `json:"agent_inbox"`
		// AgentInboxIdentity is the `-strict` per-identity inbox query
		// (wyk-contract/v3): substitute <name> for the identity. It is
		// layered on the collective src:agent umbrella, so collective
		// consumers are unaffected. NOTE: the DEFAULT `wyk inbox
		// --identity <name>` (without -strict) ALSO includes un-routed
		// collective work (the unclaimed sweep), which bd can't express as
		// a single query — wyk filters the collective set in Go.
		AgentInboxIdentity string `json:"agent_inbox_identity"`
	} `json:"queries"`
	// IdentityEnvVar names the env var that sets the ambient agent
	// identity for `wyk inbox` / `wyk handoff` when no -identity flag is
	// given (wyk-contract/v3).
	IdentityEnvVar string `json:"identity_env_var"`
	// Lease describes wyk-contract/v4 claims: where the lease lives on
	// the issue, how long it lasts, and the commands that drive it.
	Lease leaseConventions `json:"lease"`

	Statuses         []statusGuidance `json:"statuses"`
	InboxRule        string           `json:"inbox_rule"`
	PreferredCommand string           `json:"preferred_command"`
	BdCreateExample  string           `json:"bd_create_example"`
	RunbookSections  []runbookSection `json:"runbook_sections"`
	// QuestionSections is the QUESTION-shaped runbook: the same Summary,
	// Why, and Unblocks sections as RunbookSections, with "## Question"
	// as the actionable second section instead of "## Steps". `wyk
	// handoff` accepts a runbook that carries either actionable heading
	// and rejects one with neither.
	QuestionSections []runbookSection `json:"question_sections"`
	ContractURL      string           `json:"contract_url"`
	// HandoffHook says whether this machine mirrors handoffs into
	// another task manager and what a handoff then causes
	// (would-you-kindly-2pwr.8).
	HandoffHook handoffHookConventions `json:"handoff_hook"`
}

// handoffHookConventions is the structured form of the handoff hook
// (docs/HOOKS.md). Configured is per machine; the rest is the contract.
type handoffHookConventions struct {
	Configured bool   `json:"configured"`
	Command    string `json:"command,omitempty"`
	// Events the configured hook receives; nil when none is configured.
	Events    []string `json:"events,omitempty"`
	ConfigKey string   `json:"config_key"`
	EnvVar    string   `json:"env_var"`
	// Effect is what a `wyk handoff` does beyond bd when a hook is on.
	Effect           string `json:"effect"`
	ExternalRefField string `json:"external_ref_field"`
	FailureExitCode  int    `json:"failure_exit_code"`
	ReplayCommand    string `json:"replay_command"`
	DocsURL          string `json:"docs_url"`
}

// handoffHookStructured fills the JSON form from the resolved config.
func handoffHookStructured(cfg hooks.Config) handoffHookConventions {
	h := handoffHookConventions{
		Configured:       cfg.Enabled(),
		ConfigKey:        "hooks.handoff.command",
		EnvVar:           handoffHookEnvVar,
		Effect:           "after every bd write, the command receives the event on stdin and creates or updates the external task; the ref it answers is stored in external_ref and sent back on later events; the URL is noted on the issue",
		ExternalRefField: "external_ref",
		FailureExitCode:  exitHookFailed,
		ReplayCommand:    handoffHookReplayCommand,
		DocsURL:          handoffHookDocsURL,
	}
	if !h.Configured {
		return h
	}
	h.Command = cfg.Command
	events := cfg.Events
	if len(events) == 0 {
		events = hooks.AllEvents
	}
	for _, e := range events {
		if e == hooks.EventPing {
			continue
		}
		h.Events = append(h.Events, string(e))
	}
	return h
}

// leaseConventions is the structured form of the v4 lease rules.
type leaseConventions struct {
	OwnerKey     string `json:"owner_key"`
	UntilKey     string `json:"until_key"`
	BranchKey    string `json:"branch_key"`
	DefaultTTL   string `json:"default_ttl"`
	TTLEnvVar    string `json:"ttl_env_var"`
	TTLConfigKey string `json:"ttl_config_key"`
	PickCommand  string `json:"pick_command"`
	Rule         string `json:"rule"`
}

// statusGuidance pairs a bd status name with a one-line rule for
// when it's the right choice. Agents consuming the JSON form can
// branch on this without parsing the prose.
type statusGuidance struct {
	Status string `json:"status"`
	When   string `json:"when"`
}

// runbookSection is one of the four required sections in a wyk
// handoff runbook (task or question shape). The Heading is the
// literal text the agent writes; Purpose is what the section is for
// (consumed by agent tooling, not rendered to the human).
type runbookSection struct {
	Heading string `json:"heading"`
	Purpose string `json:"purpose"`
}

func conventionsStructured() conventionsJSON {
	var c conventionsJSON
	c.HandoffHook = handoffHookStructured(newHandoffHookDispatcher().Config)
	c.Labels.Human = "task is for a human to act on; surfaced in the TUI's human view (`tab` cycles to it, or `wyk -preset human`) and 'wyk --probe'"
	c.Labels.SrcAgent = "filed by an agent (provenance); persists across the back-and-forth"
	c.Labels.SrcHuman = "filed by a human (provenance); applied by the TUI's N quick-add. wyk handoff -create always applies src:agent"
	c.Labels.AgentHandoff = "another agent is working this task; THIS agent must not interfere (badge OTHER-AGENT). A human orchestrates the coordination; excluded from the agent inbox query"
	c.Queries.HumanTasks = humanTasksQuery
	c.Queries.AgentInbox = agentInboxQuery
	c.Queries.AgentInboxIdentity = inboxQueryFor("<name>")
	c.IdentityEnvVar = identityEnvVar
	c.Lease = leaseConventions{
		OwnerKey:     lease.KeyOwner,
		UntilKey:     lease.KeyUntil,
		BranchKey:    lease.KeyBranch,
		DefaultTTL:   lease.DefaultTTL.String(),
		TTLEnvVar:    claimTTLEnvVar,
		TTLConfigKey: "claim_ttl",
		PickCommand:  "wyk next -claim -json",
		Rule:         "Claim before starting (`wyk next -claim` or `wyk claim <id>`), on your own git branch. Never work an issue holding another identity's LIVE lease (`wyk claim` exits 3 and names the holder). A lapsed lease is claimable. Leases lapse after the TTL unless renewed (`wyk claim -renew`; the Stop hook renews each turn).",
	}
	c.InboxRule = "If `wyk inbox` returns items, work them now rather than acknowledging and moving on. The inbox holds tasks where the human is no longer blocking; treating them as 'handle later' defeats the round-trip. Exception: the user is mid-conversation about something explicitly urgent, or the expected unblocker artifact is missing (re-flag `human` and note, don't sit)."
	c.Statuses = []statusGuidance{
		{Status: "open", When: "actionable now; default for newly-filed issues"},
		{Status: "in_progress", When: "someone has claimed it; set via `wyk claim` (an expiring lease) or `bd update --claim`, both of which also assign"},
		{Status: "blocked", When: "waiting on another tracked bd issue; record it with `bd dep add <id> <blocker-id> --dolt-auto-commit=on`"},
		{Status: "deferred", When: "waiting on a subsystem that hasn't stabilised yet (WIP UI, redesigned API, etc.); hidden from `bd ready` and the TUI's `ready` preset"},
		{Status: "closed", When: "done; the post-commit hook auto-closes from `Closes:`/`Fixes:`/`Resolves:` trailers"},
		// The two below were documented in the prose only. They are
		// appended, not placed in lifecycle order, because consumers may
		// index the first five.
		{Status: "hooked", When: "attached to an agent's hook (bd's in-flight marker for hook-driven work); treat like in_progress belonging to someone else; excluded from `bd ready` and the wyk inbox"},
		{Status: "pinned", When: "persistent; stays open indefinitely (standing instructions, recurring checklists); never a queue entry; `bd close` needs --force"},
	}
	c.PreferredCommand = "wyk handoff <id>   (or 'wyk handoff -create \"<title>\"' to file + hand off in one step)"
	// The key keeps its name for consumers; the value is the command an
	// agent can actually run. Raw `bd create` is blocked by the guard hook
	// `wyk init` installs.
	c.BdCreateExample = `wyk handoff -create "<imperative>" -priority 1 -file <runbook with required sections>`
	// Summary leads: the human reads what this is and what to do before
	// any of the agent's justification.
	summary := runbookSection{
		Heading: runbookHeadingSummary,
		Purpose: "One or two sentences at the top: what this is and, in plain terms, what the human needs to do or decide. The human reads this first, before the actionable section (Steps or Question) and well before the agent's justification.",
	}
	// Why sits below the actionable section now: it's the agent's claim
	// the human validates only if they want to push back, not the first
	// thing they must read. Shared by both shapes, so the wording names
	// the actionable section generically rather than "Steps" — a question
	// runbook carries ## Question, not ## Steps.
	why := runbookSection{
		Heading: runbookHeadingWhy,
		Purpose: "Agent's claim of self-verification, placed below the actionable section (Steps or Question). State (a) what was tried (three concrete attempts), (b) where the wall was hit, (c) why no workaround exists. The human is invited to push back by bouncing it back with H if the claim is wrong.",
	}
	unblocks := runbookSection{
		Heading: runbookHeadingUnblocks,
		Purpose: "The concrete artifact the agent expects to find when the issue returns (credential at known path, URL in a constant, decision in the description). The next agent that picks up the bounce-back needs this to resume.",
	}
	// TASK shape: the human is asked to DO something, so the actionable
	// section is the directions they follow — up top, right after the summary.
	c.RunbookSections = []runbookSection{
		summary,
		{
			Heading: runbookHeadingSteps,
			Purpose: "Numbered directions the human can follow without re-deriving the agent's context: every command, URL, file path and account involved, in order, then a verification step. Last step is 'Close this issue when complete.' A task with no directions is rejected by wyk handoff.",
		},
		why,
		unblocks,
	}
	// QUESTION shape: the human is asked to ANSWER or DECIDE, so the
	// actionable section is the question itself, not steps.
	c.QuestionSections = []runbookSection{
		summary,
		{
			Heading: runbookHeadingQuestion,
			Purpose: "The exact question as one sentence ending in '?', the options considered with the consequence of each, the agent's recommendation, and where to record the answer (a bd note on the issue, then bounce back with H). Use this instead of dressing a decision up as steps; and if a reply in the current conversation would answer it, ask there instead of handing off.",
		},
		why,
		unblocks,
	}
	c.ContractURL = "https://github.com/raylytics/would-you-kindly/blob/main/docs/CONTRACT.md"
	return c
}

// runConventions handles `wyk conventions` and `wyk conventions -json`.
// No bd workspace required — this is purely about the convention text,
// not project state. Always exits 0.
func runConventions(args []string) int {
	fs := flag.NewFlagSet("conventions", flag.ContinueOnError)
	fs.Usage = subcommandUsage(fs, "conventions")
	asJSON := fs.Bool("json", false, "emit a stable structured JSON schema instead of the human-readable block")
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: "+usageLine("conventions"))
		return 64
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(conventionsStructured()); err != nil {
			fmt.Fprintln(os.Stderr, "wyk conventions:", err)
			return 1
		}
		return 0
	}
	fmt.Print(conventionsText(newHandoffHookDispatcher().Config))
	return 0
}
