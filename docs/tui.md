# The TUI

## Keys

| Key                          | Action                                                    |
| ---------------------------- | --------------------------------------------------------- |
| `Enter`                      | send                                                      |
| `Shift+Enter` / `Alt+Enter`  | newline                                                   |
| `↑` / `↓`                    | recall previous / next input (single-line input only)     |
| Mouse wheel, `PgUp`, `PgDn`  | scroll the conversation                                   |
| `Shift+↑` / `Shift+↓`        | scroll by two lines                                       |
| `Shift+←` / `Shift+→`        | scroll a wide diff horizontally                           |
| `Esc`                        | interrupt the turn (cancels generation and running `bash`) |
| `Ctrl+O`                     | show/hide tool output (the `⤷` result preview)            |
| `Ctrl+V`                     | paste, including an image from the clipboard              |
| `Ctrl+T`                     | show/hide the todo panel                                  |
| `Shift+Tab`                  | toggle auto mode                                          |
| `Ctrl+C`                     | quit                                                      |

The view follows new output only while you are at the bottom. Scroll up to read
history and it stays put - the status bar shows `↑ N%` until you `PgDn` back down.

## Confirmations and auto mode

When a tool needs approval, a small box above the input asks. Use `←`/`→` to
select and `Enter` to confirm. What it offers depends on what is being approved:

| Situation                          | Options                                    | Remembered              |
| ---------------------------------- | ------------------------------------------ | ----------------------- |
| A confirm-gated tool               | `Once`, `Always`, `Forbid`                 | rest of the session      |
| Reading a path outside the workdir | `Once`, `Always (this folder)`, `Deny`     | `Always` persists to disk |
| Writing a path outside the workdir | `Once`, `Deny`                             | never                    |

`Always (this folder)` is written to `path-grants.json` and so survives across
sessions - see [the security model](security.md#the-filesystem-sandbox).

`Shift+Tab` toggles **auto mode**, shown as `⇧⇥ auto` in the status bar. In auto
mode every edit and safe command is approved automatically, so the agent runs
without interruption - but an irreversible action that cannot be reconstructed
from the code (`rm`, `git reset --hard`, `git clean`, `truncate`, `DROP TABLE`, ...)
still stops for an explicit confirmation.

## Slash commands

| Command             | What it does                                        |
| ------------------- | --------------------------------------------------- |
| `/model`            | fuzzy picker of added models with **Add model…**; Del removes one; also `init`/`status`/`start`/`stop`/`reset` |
| `/model add`        | add models from a provider's listing or a server on this machine, or enter one by hand |
| `/login`, `/logout` | provider authentication                             |
| `/skills`           | scrollable skill browser                            |
| `/skill:<name>`     | run a skill directly                                |
| `/agents`           | subagent list, and the web-search config editor     |
| `/resume`           | pick a past session and continue it                 |
| `/new`              | start a fresh conversation                          |
| `/compact`          | summarize the conversation on demand                |
| `/artifacts`        | browse files the session produced                   |
| `/mcp`              | connected MCP servers                               |
| `/mcp__<server>__<prompt>` | run a prompt exposed by an MCP server        |

## Sessions

The last 500 submitted prompts for each working directory are saved verbatim in a
private file under `~/.local/state/aigem/input-history/`, named after a hash of
the directory rather than its path. Up/Down recall therefore continues after
restarting aigem and across `/new` sessions, but input from one working directory
is never offered in another. Avoid entering secrets that should not be retained on
disk; to clear the list, delete the file.

Slash commands are not recalled, nor is anything longer than 16 KiB - the point
of the list is prompts you would arrow back to. Several aigem instances open on
the same directory share one list, so a prompt submitted in one appears in the
others' recall. A file that cannot be read back is discarded and rebuilt rather
than reported.

Conversations are saved as JSON under `~/.local/state/aigem/sessions` (honoring
`XDG_STATE_HOME`) after every turn. `/resume` picks a past session from a list and
continues it; resumed sessions always run on the current system prompt.

The status bar shows an authentication dot, the model ref, a context-usage gauge
(`ctx used/window %`) that turns peach past 50% and red past 80%, the ready or
working state, and a `^O tools shown` / `^O tools hidden` hint.

## Context compaction

Long sessions are kept inside the context window by a three-stage cascade that escalates as the
context fills. The context window comes from the selected model and follows a `/model` switch;
`--ctx-size` is only the fallback for a model that advertises none:

1. At `--evict-at-pct` (default 65%) old `read_file` and tool outputs are replaced with an `[output
   elided to save context - re-run <tool> to retrieve it]` placeholder. The tool call itself is
   kept, and the most recent `--compact-keep-tools` results plus the verbatim tail stay intact. Each
   eviction makes a local server read the whole prompt again (about 50 s for qwen), so when the
   context would still be above 50% (15 points below the trigger) it also drops every older result
   but the newest, and the next eviction is far off.
2. The same pass drops any `read_file` output that a later read of the same file covers (the same
   lines or more), and any read of a file edited since.
3. When the context comes within a reserve of the window, older turns are summarized into a single
   `<summary>` message (goal, decisions, files touched, errors, what is done and how it was
   verified, todo, next step) that reads their reasoning too, preserving the system prompt, the
   original goal (a ticket run's ticket), and the most recent `--compact-keep-turns` messages
   verbatim. The reserve is 15% of the window, at least 16k tokens and at most a quarter: on a 96k
   window the summary comes at 80k. A share of the window gave a small window too little room and a
   large one too much. The summary reads the old tool output as stage 1 would leave it.

A self-hosted server gets every step's reasoning back (with `preserve_thinking`, so Qwen's template
keeps it) and caches the prompt, so stages 1 and 2 are skipped when stage 3 can run: the prompt
stays as it is until the summary, bar the hard trim below. A subagent, which has no summary, still
evicts.

Right before each call, a hard trim keeps the request within the window minus a reserve for the
reply and a margin (12k tokens or 1/8 of the window, at most 15%): 84k on a 96k window. It cuts the
original goal only when nothing else is left.

The used tokens are the provider's own count of the last request (`prompt_tokens`, which includes
the tool schemas) plus an estimate for what was added since. When a rewrite makes that count stale,
or a provider reports none, aigem counts with the server's `/tokenize` (a local server, or any
provider with no auth that has the endpoint), else it estimates: 2.5 bytes a token for tool output
and 3 for everything else, measured on qwen. The status bar shows the same count, estimated without
`/tokenize`. If the server still refuses a request as longer than the window, aigem drops every tool
result but the newest, halves the largest message, cuts the largest ones to 70% of the window and
retries; a second overflow in a row ends the turn.

A reply with neither text nor a tool call (a reasoning model that spent its whole answer on
thinking) is not taken as the answer: aigem asks once, in the same turn, for one step or the
final answer.

`/compact [instructions]` summarizes on demand; optional instructions tell the
model what to preserve. aigem validates the returned `<summary>` structure before
replacing the conversation; if it is malformed, it emits a notice and retries once
with corrective guidance.

Before each summarization the full history is backed up with private `0600`
permissions to `~/.local/state/aigem/sessions/<id>.precompact-<n>.json`, and a
`PreCompact` hook fires. An automatic summary says so in the timeline:
"context is over the M% limit, auto-compacting...". Disable the automatic path with
`--compact-auto=false`.

## Runaway handling

Two guards keep the agent from spinning:

- **Live repetition detection** aborts a response as soon as the model emits the
  same line about six times in a row - a common "thinking" loop - then forces a
  final answer.
- **`--max-tokens`** caps each response, so unbounded generation cannot run
  forever. A truncated response shows a notice.

Interactive turns keep unbounded tool-loop behavior, because a human can press
`Esc` or `Ctrl+C`. Unattended `-p` turns enforce the
[turn budgets](security.md#turn-budgets), returning `Budget exhausted: ...` when a
loop exceeds them.

Each guard shows a `⚠` notice when it fires.

## Rendering and theme

Completed assistant answers are rendered as Markdown via
[glamour](https://github.com/charmbracelet/glamour). Live streaming text and `-p`
output stay plain.

The interface uses the [Catppuccin Mocha](https://catppuccin.com/palette) palette
on a solid `#181825` canvas - the mantle shade rather than the lighter `#1e1e2e`
base, so the whole frame reads dark and flat. A truecolor terminal is
recommended.
