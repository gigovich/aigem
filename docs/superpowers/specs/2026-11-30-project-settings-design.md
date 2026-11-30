# Project settings page - design

Date: 2026-11-30. Status: waiting for approval.

## Intent

The web UI can add projects but not manage them. The user cannot even remove one.
They want one place per project to see and change everything about it,
including approving project hooks and MCP servers from the browser, the same way
project skills are approved today.

## Goals

- A settings page per project at `/settings/{id}`, reachable from the
  sidebar (a gear on each project row) and from the command palette.
- Sections:
  1. **General** - rename the project. Show its directory (read-only).
  2. **Tickets** - slots, shell, pause. The same controls as the Tickets header,
     which stays as it is.
  3. **Trust** - skills, hooks and MCP servers that the project defines:
     - state of each: approved, waiting for approval, changed since approval
     - the exact definitions (hook commands per event, MCP command/args/URL,
       autoApprove list)
     - an Approve button per kind, with a confirm step
  4. **Path grants** - directories outside the project that sessions may use.
     List and Forget (one, or all).
  5. **Danger zone** - Remove project, with a confirm step.
- Approving hooks or MCP reloads the project's environment: new runs get the new
  setup at once; open runs keep the old one until they close.

## Non-goals

- Live update of hooks/MCP inside running sessions (approach B, rejected).
- Changing a project's directory.
- Adding path grants from the page (they still come from the in-session prompt).
- Revoking trust from the page (not asked for; the store supports it, so it can
  come later).
- Per-project models.
- Deleting any files on Remove.
- Binding skill approval to a fingerprint. The existing skill approval
  (`TrustSkills`) approves what is on disk at that moment; fixing that is a
  separate later change. (My call.)

## Anti-goals

- Approving something other than what the user saw. Approval must be bound to
  the definitions shown on the page.
- Hiding parts of what is approved. Hook and MCP definitions are shown in full,
  including MCP env and header values, because the approval must match what the
  user saw and the page is only reachable by allowlisted users. (My call.)
- Breaking a running turn by pulling its environment away.

## Constraints (from the code)

- Trust lives in `internal/trust`, one record per (project, capability, target,
  fingerprint). Capabilities: `hooks` (one target `project-hooks`), `skills`
  (`project-skills`), `mcp-stdio` / `mcp-http` (target = server name) and
  `mcp-policy` (the autoApprove list of a server). A record is valid only for
  the fingerprint it was made for; a changed file shows as `invalidated`.
- MCP servers are dialed and hooks are loaded once, in `runner.Load`, when a
  project's environment opens. Skills can be swapped live; hooks and MCP cannot.
- `runner.Projects` opens environments lazily and counts users (`refs`).
  `Remove` already refuses with `ErrProjectInUse` while `refs > 0`.
- Path grants are in `internal/pathgrant`, keyed by project root, with `List`,
  `Forget` and `ForgetProject`.
- The web is public at aigem.devinlab.com behind OIDC with an allowlist. Every
  web user on the allowlist is fully trusted already (they can run agents).

## Approaches

- **A. Settings page plus environment reload (picked).** Approve writes the
  trust record, then the project's environment is closed so the next run loads
  it fresh. Refused while a run uses the project. Simple and safe; the cost is
  sometimes waiting for runs to finish.
- **B. Settings page plus live update.** Hooks/MCP switch on inside running
  sessions. About 2-3 times the work, with risk around MCP connections mid-turn.
  Rejected.
- **C. Modal dialog instead of a page.** Same backend as A, but too cramped for
  hook commands and path grant lists. Rejected.

The user picked A.

## Design

### Backend

`runner.Projects`:
- `Rename(id, name string) (ProjectView, error)` - trims; refuses an empty name;
  saves and notifies like `SetDispatch`.
- `Reload(id string) (open int, err error)` - detaches the project's env: new
  `Env`/`Retain` calls load a fresh one; runs still holding the old env keep it,
  and the release that brings its own count to 0 closes it. Returns how many runs
  hold the old env. Needs per-env reference counts and race tests.
- Note: a web run holds its project for as long as its session is open, even
  when idle (`cmd/aigem/webruns.go`), so "open run" means an open chat or ticket
  run, not only a running turn. (User's decision: option (a), reload without
  user action; refined in planning so new runs do not wait for idle chats.)

Trust inspection (new, read-only functions next to the existing evaluate code):
- `hooks`: project hook definitions plus their fingerprint and trust state.
- `mcp`: per project-local server - name, transport, command/args or URL,
  autoApprove list, transport fingerprint and state, policy fingerprint and
  state, and every other field the fingerprint covers (env and header values,
  oauth, disabled), shown in full.
- `skills`: already exists (`skill.Pending`, the `/api/skills` routes and the
  Skills screen); the Trust section links to it or reuses its calls.

Trust approval (new):
- `ApproveHooks(project, fingerprint)` and
  `ApproveMCP(project, server, transportFingerprint, policyFingerprint)`.
- The server recomputes the current fingerprint and refuses with a clear message
  ("the definitions changed, reload the page") when it differs from the one the
  browser sent. This binds the approval to what the user saw.
- After writing trust, call `Projects.Reload`. The response carries the number
  of open runs; the UI says "active now" for 0, else "takes effect for new runs;
  N open runs keep the old setup until they close".
- Recorded in the activity feed (`project.trusted`), like skill approvals.

Path grants:
- Grants are keyed by the run's own root, which can be the project dir, a repo
  sub-dir, or a ticket worktree under `.aigem/worktrees/`. The page covers all of
  them: add prefix-based `ListUnder(dir)` / `ForgetUnder(dir)` to `pathgrant`,
  and each listed grant carries its root (shown relative to the project dir).
  (My call.)
- Forget one: `pathgrant.Forget(root, dir)`; forget all: `ForgetUnder(projectDir)`.
- A forgotten grant applies from the next tool call; no reload needed (to be
  confirmed by the builder against `internal/tools`).

### HTTP API (under existing auth and CSRF rules)

- `PATCH /api/projects/{id}` - add `name` to `ProjectPatch`.
- `GET /api/projects/{id}/trust` - `{hooks, mcp[]}` with definitions,
  fingerprints and states.
- `POST /api/projects/{id}/trust/hooks` - body `{fingerprint}`.
- `POST /api/projects/{id}/trust/mcp/{server}` - body `{fingerprint, policy}`.
- `GET /api/projects/{id}/paths`, `DELETE /api/projects/{id}/paths` with body
  `{root, dir}` or `{all: true}`.
- `DELETE /api/projects/{id}` - exists; the UI starts using it.

### Frontend

- New route `settings` in `lib/route`, screen `screens/ProjectSettings.tsx`,
  title and breadcrumb like other screens.
- Sidebar: gear button on each project row opening the settings route.
- Command palette: "Project settings".
- Trust section shows each definition in a monospace block. Approve opens a
  confirm modal repeating what will be approved.
- Remove: confirm modal ("files on disk are kept"); on success, reload projects,
  select another project (or show the first-project screen) and flash.
- Reuse existing building blocks (Modal, flash, `refresh.projects`, the Skills
  screen approval pattern).

## Left to the builder

- Exact component layout and styling within the existing UI style
  (`make web-check`, no prettier).
- Wire type names and Go function placement.
- Router shape (settled in planning: `/settings/{id}`, the router keeps one id).
- Tests: registry `Rename`/`Reload` (including reload while runs are open);
  fingerprint mismatch refusal; `ListUnder`/`ForgetUnder`; API handler tests;
  UI tests for remove and approve flows.
- Docs: update `docs/web.md`.
