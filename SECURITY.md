# Security Policy

## Supported versions

`wyk` is pre-1.0 and ships fixes on the latest release only. Always run a
recent version (`wyk update`); older tags are not patched.

## Reporting a vulnerability

Please report security issues **privately**, not through public issues.

- Preferred: open a [private security advisory](https://github.com/raylytics/would-you-kindly/security/advisories/new)
  on this repository (GitHub → Security → Report a vulnerability).
- Include a description, reproduction steps, affected version
  (`wyk --version`), and the impact you observed.

You can expect an acknowledgement within a few days. Once a fix is
released, we're happy to credit you in the changelog unless you'd rather
stay anonymous.

## Scope notes

`wyk` is a local developer tool: it shells out to `bd`, `git`, and `go`,
and reads/writes files under your home and repo directories. It has no
network-service surface of its own. Its own outbound calls are to
GitHub's release API (see the security model below); a handoff hook, if
you configure one, runs your command, which may call out. Reports about local-only
behavior that requires an attacker to already control your shell,
`$PATH`, or repo contents are lower priority, but still welcome.

## Security model

`wyk` is a local, single-user tool. It has no daemon and no network
service. There is **no telemetry** — wyk never reports usage, repo
names, paths, or issue content anywhere.

**What it sends.** wyk itself makes one kind of outbound call: a request
to `api.github.com` for this project's release list. The TUI makes it in
the background by default, at most once every 24 hours (the answer is
cached), to show an "update available" hint; `wyk update` and
`wyk version --check` make it on demand. The request carries no repo or
issue data. Turn the background check off with
`wyk config set disable_update_check true`. Anything else that leaves
your machine does so through a command you configured: the handoff hook
below.

**What it executes.** wyk runs these on your behalf:

- **The `bd` binary on your `PATH`** — every read and write goes through
  bd (with `--dolt-auto-commit=on` on writes); wyk never touches the Dolt
  database directly. You trust the `bd` you've installed.
- **A git `post-commit` hook** that `wyk init` writes into the repos you
  initialize. The hook calls `wyk hook post-commit` to auto-close issues
  named in `Closes: <id>` commit trailers. wyk preserves a pre-existing
  hook with `-chain` (e.g. to sit after roborev's) and only clobbers one
  with explicit `-force`; `-uninstall` restores the saved `post-commit.pre-wyk`.
- **The handoff hook, if you set one** (`hooks.handoff.command` in
  config, off by default). wyk runs your command through `sh -c` when an
  issue is handed to a human, bounced back, or closed, and gives it the
  full issue (title, description, notes, labels) on standard input. The command
  is yours, and so is whatever it does with that content, including
  sending it to another service.
- **`$EDITOR`**, when you edit an issue from the TUI.
- **`go install`**, when `wyk update` installs a newer release on a
  machine where wyk was installed with Go.

**What it trusts.** Issue text (titles, descriptions, runbooks, labels)
from any bd workspace you register is **untrusted input** — it can contain
arbitrary bytes. Before rendering it in the TUI, wyk strips terminal
control and escape sequences (`internal/sanitize`, applied inline and
per-block), so a hostile issue can't smuggle ANSI escapes to move your
cursor, rewrite the screen, or hijack the terminal. Register only
workspaces whose contents — and whose `post-commit` hooks, which run when
*you* commit there — you're willing to trust.

**Local state.** wyk reads and writes the following; its config, state
and log files are created owner-only:

- `~/.config/wyk/` (XDG-aware): the registry `repos.json`, `config.json`,
  UI state, saved filters, and an optional `theme.json` color overlay;
- `~/.local/state/wyk/`: logs (`bd-errors.log`, crash logs) and the Stop
  hook's per-session state;
- `~/.cache/wyk/`: the last fetched issue list (issue titles and text,
  for a fast start) and the cached release check;
- `~/.claude/skills/`, when you run `wyk skills install`, and Claude
  Code's settings file, when you run `wyk hook install-nudge`;
- each initialized repo's git hooks directory (`post-commit`).

wyk sends none of this anywhere. The two ways content leaves your
machine are the release check above (no content) and a handoff hook you
configured.
