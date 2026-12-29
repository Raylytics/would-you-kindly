# Agent Instructions

This project is **wyk** (`would-you-kindly`): a TUI over the `bd` (beads)
issue tracker, built around one convention — a task is a human's when it
carries the `human` label, and its description is the runbook the human
follows. wyk is developed with the same loop it implements, so everything
you do here is tracked in bd and handed off with `wyk handoff`.

Start here, in order:

1. **[`CLAUDE.md`](CLAUDE.md)** — the project's working conventions for
   agents: the Turn column contract, `make check` before pushing, the
   commit/`Closes:` trailer format, the status lifecycle, and the rule
   that friction you hit in wyk is wyk product feedback. It is written
   for Claude Code but every rule applies to any agent.
2. **`wyk conventions`** — the label contract, the agent-inbox query,
   and a filing example, straight from the binary (also
   [`docs/CONTRACT.md`](docs/CONTRACT.md)).
3. **`wyk inbox`** — tasks a human has bounced back to you. Work them.
4. **[`docs/WORKFLOW.md`](docs/WORKFLOW.md)** — the end-to-end
   agent ↔ human ↔ review loop this repo runs on, with real issue IDs.

Two rules that are easy to miss:

- File work with `wyk create …` (not bare `bd create`) so it carries
  `src:agent` and the session stamp; every issue needs an assignee.
- A task that needs a human **must** be handed off (`wyk handoff <id>`
  or `wyk handoff -create "…"`) — a task without the `human` label
  defaults to the agent and the human never sees it.

## Secrets

Every credential an agent uses (API keys, tokens, DSNs, OAuth secrets, webhook URLs) lives in **1Password**; local `.env` files, CI secrets, and server env files are derived copies, never the source of truth. Tracked files carry env var **names** and `op://<vault>/<item>/<field>` references only. Load secrets at run time with `op run --env-file=op.env -- <cmd>` or `op read`; never print, echo, or paste a value. The Secrets section of `CLAUDE.md` holds this repo's credential inventory.

The block below is bd's standard integration boilerplate. bd rewrites
it, so this repo's differences are stated here, and they win:

- **Do not push on your own.** The block says work is not complete until
  `git push` succeeds. In this repo every change lands as a squash-merged
  pull request with CI green, and an agent pushes a branch only with the
  owner's go-ahead for that push. Commit, run `make check`, then ask.
- **Claim with `wyk claim <id>`**, not `bd update <id> --claim`. The
  bd-create guard blocks the raw form, which would record the claim under
  the owner's name with no expiry.
- **File with `wyk create`**, not `bd create`.

<!-- BEGIN BEADS INTEGRATION v:1 profile:minimal hash:7510c1e2 -->
## Beads Issue Tracker

This project uses **bd (beads)** for issue tracking. Run `bd prime` to see full workflow context and commands.

### Quick Reference

```bash
bd ready              # Find available work
bd show <id>          # View issue details
bd update <id> --claim  # Claim work
bd close <id>         # Complete work
```

### Rules

- Use `bd` for ALL task tracking — do NOT use TodoWrite, TaskCreate, or markdown TODO lists
- Run `bd prime` for detailed command reference and session close protocol
- Use `bd remember` for persistent knowledge — do NOT use MEMORY.md files

**Architecture in one line:** issues live in a local Dolt DB; sync uses `refs/dolt/data` on your git remote; `.beads/issues.jsonl` is a passive export. See https://github.com/gastownhall/beads/blob/main/docs/SYNC_CONCEPTS.md for details and anti-patterns.

## Session Completion

**When ending a work session**, you MUST complete ALL steps below. Work is NOT complete until `git push` succeeds.

**MANDATORY WORKFLOW:**

1. **File issues for remaining work** - Create issues for anything that needs follow-up
2. **Run quality gates** (if code changed) - Tests, linters, builds
3. **Update issue status** - Close finished work, update in-progress items
4. **PUSH TO REMOTE** - This is MANDATORY:
   ```bash
   git pull --rebase
   git push
   git status  # MUST show "up to date with origin"
   ```
5. **Clean up** - Clear stashes, prune remote branches
6. **Verify** - All changes committed AND pushed
7. **Hand off** - Provide context for next session

**CRITICAL RULES:**
- Work is NOT complete until `git push` succeeds
- NEVER stop before pushing - that leaves work stranded locally
- NEVER say "ready to push when you are" - YOU must push
- If push fails, resolve and retry until it succeeds
<!-- END BEADS INTEGRATION -->

**`.beads/` is gitignored (decision 2026-10-20).** Nothing under `.beads/` — the JSONL export, hooks, config — is committed to the git tree; `git ls-files .beads` is empty and must stay that way (no `git add -f`, no `chore(bd): sync export` commits). Issue data never moves through the git tree; the JSONL export is a local convenience. **Do not run `bd dolt push` against this repository's GitHub remote, and do not add it as a Dolt remote (decision 2026-12-28, would-you-kindly-mit7):** the repository is public, and bd's Dolt sync writes the whole tracker (issue text, owner emails, notes) to `refs/dolt/data`, which anyone can fetch. That ref was deleted and this checkout has no Dolt remote. Moving issue data between machines needs a private Dolt remote; until one exists the tracker is local to the machine. bd's managed block above still describes sync through `refs/dolt/data` on "your git remote"; for this repo this paragraph overrides it. This rule lives outside bd's managed block above on purpose, so `bd` regenerating that block cannot drop it.
