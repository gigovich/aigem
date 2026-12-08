# Security model

aigem runs a model that can read your files and, if you let it, run commands.
This page describes exactly what is enforced, so you can decide how much rope to
hand it. To report a vulnerability, see
[SECURITY.md](https://github.com/gigovich/aigem/blob/main/SECURITY.md).

## Capability profiles and approvals

**Interactive sessions** (the TUI and `--repl`) expose the full toolset and ask
before confirm-gated tools. `Shift+Tab` auto mode approves every confirm-gated
tool that is not classified destructive - which means file edits, non-destructive
shell, and any confirm-gated MCP tool - and still stops for irreversible shell
actions. Only `bash` is ever classified destructive, so an MCP tool that deletes
something is auto-approved in auto mode.

**Unattended sessions** (`-p`) have nobody to ask, so they use capability
profiles instead:

| Profile            | Read/search | File writes | `bash`                      |
| ------------------ | ----------- | ----------- | --------------------------- |
| `read-only`        | yes         | no          | no                          |
| `workspace-write`  | yes         | yes         | no                          |
| `shell`            | yes         | yes         | non-destructive only        |
| `dangerous-shell`  | yes         | yes         | yes, minus hard-deny patterns |

`workspace-write` is the default. Under it, `-y` can approve file edits but
cannot silently approve shell, because `bash` is not in the toolset at all.

The table describes the **workspace** file tools. One thing it does not cover:

- `browser_action` is a built-in read tool present in every profile, so even
  `read-only` can drive a browser session - clicking and submitting forms.

`shell` is the explicit opt-in for unattended non-destructive shell; destructive
commands (`rm`, `git reset --hard`, `git clean`, ...) are still denied.
`dangerous-shell` is the opt-in for unattended destructive shell - and even then,
catastrophic hard-deny patterns are blocked by the `bash` tool itself.

A ticket's run in `aigem web` uses `workspace-write`, or `shell` when its project turns
**Shell** on or the daemon runs with `--ticket-shell`. Commands recognised as destructive are
refused at once, with what to do instead (`.aigem/tmp/` for temporary files, `git rm` for a file
the ticket deletes); nobody is there to approve them, and a wait would only run out the turn's
clock. A path outside the worktree is refused the same way. Every other command runs without
asking, with the daemon's environment and network.

### Turn budgets

Unattended work also carries runaway budgets.

- **A `-p` turn:** 20 minutes wall-clock, 40 model rounds, 120 tool calls and 8 identical tool
  calls. Tune them with `--turn-timeout`, `--max-model-rounds`, `--max-tool-calls` and
  `--max-repeat-tool-calls`, or set a value to `0` to disable that budget.
- **A ticket run's turn** (implementer or planner): 300 model rounds, 2 hours, 8 identical tool
  calls, and 100 rounds with no progress: no new edit that worked and no `bash` output not seen
  before (numbers such as timings ignored). No tool-call limit. A budget stop is not continued, so
  this is the run's ceiling until a person replies; a reply starts a new turn with a new budget. The
  longest successful qwen run took 163 rounds and 29 minutes, and its longest stretch without an
  edit 66 rounds. A planner has no edits or `bash`, so 100 rounds is its cap; planners have used at
  most 20.

Identical tool calls are counted since the last new edit, so running the same test again after a
change is not a repeat. The fifth identical call gets a note in its result: its result will not
change, do something different. The ninth stops the turn.

Exhausting a budget ends the turn with a final answer and a notice. The **model-round** and
**no-progress** caps ask the model for a short wrap-up - what it did and what is left - and return
that; the others return a `Budget exhausted: ...` status - as does a wrap-up that fails or is
empty. The status lists the rounds and tool calls of the turn, the todo list's progress and the
last three tool calls. A stop during the wrap-up ends the turn as interrupted. A ticket run that a
budget stops blocks its ticket (see [runs on tickets](web.md#runs-on-tickets)).

## The filesystem sandbox

File tools resolve under `--cwd`. Path traversal is blocked, including through
symlinks.

When a tool asks for a path outside the sandbox, an interactive session does not
refuse outright: the confirmation box names the path and offers `Once`,
`Always (this folder)`, and `Deny`. `Always` records a directory, and everything
under it, as readable from this working directory - in this session and later
ones. The directory recorded is the one the box named: the containing directory
for a file, or the directory itself when the tool asked for a directory.
`--repl` asks the same question on stdin.

**Grants cover reads only.** A `write_file` or `edit_file` outside the working
directory is asked about every time and is never remembered, so its box offers
only `Once` and `Deny`.

Grants are scoped to the working directory they were made from, and stored in
`~/.local/state/aigem/path-grants.json`:

```sh
aigem paths                 # what this working directory may also read
aigem paths list --all      # every working directory's grants
aigem paths forget <dir>    # drop one
aigem paths forget --all    # drop all of this working directory's grants
```

Unattended sessions behave differently, deliberately: **`-p`** honors existing
grants but cannot create new ones, and refuses anything not already granted.

### What the sandbox does not defend against

The check resolves a path and then the tool opens it, so it is not atomic. A
process writing inside your working directory *at the same time* can replace a
component with a symlink in between and land the write outside. Closing that
properly needs per-component `openat2(RESOLVE_IN_ROOT)`, which is Linux-specific;
aigem does not attempt it.

In practice this needs an attacker who can already run code on your machine, at
which point the sandbox is not the thing standing in their way. It is listed here
because "path traversal is blocked" should not be read as more than it is.

## The `bash` caveat

The sandbox constrains the *file tools*. The `bash` tool runs a real shell, so it
is not sandboxed beyond its working directory - a command can touch anything your
user can. The deny lists catch the catastrophic cases, not every bad idea.

Only approve `bash` and `write_file` calls you actually understand. This is the
part of the model the deny list cannot do for you.

## Project trust

A repository you clone can carry configuration that *executes*: hooks, skills,
and MCP servers. None of it runs until you approve it.

Approvals are stored in `~/.local/state/aigem/project-trust.json`, scoped to the
canonical project path, the specific capability and target, and a SHA-256
fingerprint of its effective configuration. Editing an approved hook, skill, MCP
command/URL/credential, or approval policy invalidates **only** the affected
approval - it never silently authorizes the new configuration.

The five capabilities are approved separately: hooks, skills, stdio MCP servers,
HTTP MCP targets, and MCP `autoApprove` policy. In particular,
`--trust-project-mcp` approves each current stdio/HTTP target and each declared
`autoApprove` policy separately; it is not a permanent whole-project trust bit. A
transport can stay allowed while a changed approval policy is invalidated, in
which case the server starts with `autoApprove` disabled until you approve the
new policy.

HTTP approval is per named target and fingerprint, and never grants general
network access.

Project instruction files (`AGENTS.md`, `CLAUDE.md`) are prompt-only text. They
neither receive nor confer executable trust.

Entries in the legacy `trusted-hooks.json` store migrate lazily at first use, so
existing installations keep working without widening one migrated approval to
other capabilities or to targets added later. New approvals are only ever written
to `project-trust.json`.

## Credentials

Credentials live under the state directory, all `0600`, and are never logged:
`auth.json` for model providers, `search.json` for a search API key, and
`mcp-oauth/<server>.json` for MCP OAuth tokens.

A project-local `.aigem/models.json` may add providers and tweak an existing
provider's models, but never its `base_url`, `api`, `auth`, or `headers`. That
file ships with a possibly-cloned repository, and must not be able to aim a
credential you stored at another host.
