# Project Settings Page Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development
> (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use
> checkbox (`- [ ]`) syntax for tracking.

**Goal:** A per-project settings page in the aigem web UI: rename, ticket dispatch, trust approval
for project hooks and MCP servers, path grants, and remove.

**Architecture:** Trust is read and approved straight from the project's files through
`internal/hooks`, `internal/mcp` and `internal/trust`, bound to the fingerprint the browser saw.
After an approval, `runner.Projects.Reload` detaches the project's environment: open runs keep the
old one until they close, new runs load a fresh one. A new screen `settings` in the hand-written
router shows everything.

**Tech Stack:** Go 1.27 (stdlib `net/http`), React + TypeScript + Tailwind (Vite), vitest.

**Spec:** `docs/superpowers/specs/2026-11-30-project-settings-design.md`

## Global Constraints

- Remove never deletes files, trust records or path grants.
- Approval is bound to the fingerprint the browser received; a mismatch is refused with
  `the definitions changed since they were shown; reload the page`.
- Hook and MCP definitions are returned in full (env and header values included).
- Slots stay limited to 0..8 (`maxSlots`).
- Do not commit unless the user asks. Deploy at the end with the aigem-deploy skill.
- Go: `gofmt`, `go vet ./...`, `go test ./...`. UI: `make web-check` (no prettier), `make web`.
- Lines max 120 chars; no comments except for non-obvious logic.

## Review Focus

1. A run opened after an approval while old runs are still open must get the new environment,
   not the old one (Task 1, `TestReloadDetachesWhileRetained`).
2. Files edited between page load and Approve: refused, nothing approved (Task 2,
   `TestApproveHooksRefusesChangedFingerprint`, `TestApproveServerRefusesChangedFingerprint`).
3. Rename to blank or whitespace: refused, name unchanged (Task 1, `TestRenameRefusesBlank`).
4. Forgetting a grant whose root is outside the project: refused (Task 4,
   `TestForgetPathGrantOutsideProject`).
5. Removing the project currently shown: UI moves to another project or the first-project screen
   (Task 6, `removes the project and leaves the page`).

---

### Task 1: Registry rename and reload

**Files:**
- Modify: `internal/runner/projects.go` (struct `project`, `open`, `retainLocked`, new methods)
- Test: `internal/runner/projects_test.go`

**Interfaces:**
- Produces: `func (p *Projects) Rename(id, name string) (ProjectView, error)`;
  `func (p *Projects) Reload(id string) (open int, err error)` - `open` is how many runs still hold
  the detached environment; `ErrNoProject` for an unknown id.

- [ ] **Step 1: Write the failing tests**

  - `TestRenameRefusesBlank`: `Rename(id, "  ")` returns an error; `Get(id).Name` unchanged.
  - `TestRenameSavesAndNotifies`: `Rename(id, " New ")` gives `Name == "New"`, the store reloaded
    from disk has `"New"`, and notify was called once with the view.
  - `TestReloadWhenIdle`: `Env` once (loadEnv count 1), `Reload` returns `0, nil`, the old env is
    closed, the next `Env` calls loadEnv again (count 2).
  - `TestReloadDetachesWhileRetained`: `Retain` (env A), `Reload` returns `1, nil`, A not closed;
    `Retain` again returns a new env B (A != B); calling A's release closes A; B stays open.
  - `TestRemoveCountsDetachedRuns`: after the case above, `Remove` returns `ErrProjectInUse` until
    both releases are called.

- [ ] **Step 2: Run them and see them fail**

  Run: `go test ./internal/runner -run 'TestRename|TestReload|TestRemoveCountsDetached'`
  Expected: FAIL (undefined `Rename`, `Reload`).

- [ ] **Step 3: Implement**

  - `project` gets `envRefs map[*Env]int`. `retainLocked(pr, env, retain)` increments `pr.refs` and
    `pr.envRefs[env]`; its release decrements both and, when `env != pr.env` and
    `pr.envRefs[env] == 0`, deletes the key and closes `env` outside the lock.
  - `Reload`: under the lock take `old := pr.env`, set `pr.env = nil`, `pr.loadErr = ""`;
    `n := pr.envRefs[old]`; if `n == 0` close `old` outside the lock. Notify the view. Return `n`.
  - `Rename`: trim; empty is an error `runner: a project needs a name`; save like `SetDispatch`
    (roll back on save error) and notify.
  - `Remove` keeps checking `pr.refs` (it counts runs on detached envs too).
  - `Close` also closes envs still held in `envRefs`.

- [ ] **Step 4: Run tests**

  Run: `go test ./internal/runner` - Expected: PASS. Also `go test -race ./internal/runner`.

---

### Task 2: Inspect and approve project hooks and MCP servers

**Files:**
- Modify: `internal/trust/trust.go` (add `ErrChanged`)
- Modify: `internal/hooks/trust.go` (add `Inspect`, `Approve`)
- Modify: `internal/mcp/config.go` (add `ProjectServers`, `ApproveServer`)
- Test: `internal/hooks/hooks_test.go`, `internal/mcp/mcp_test.go`

**Interfaces:**
- Produces:
  - `var trust.ErrChanged = errors.New(...)` with the text from Global Constraints.
  - `type hooks.Inspection struct { Hooks map[string][]Matcher; Disabled bool; Fingerprint string;
    State trust.State }` - `Fingerprint == ""` when the project has no hook config.
  - `func hooks.Inspect(cwd string) (Inspection, error)`
  - `func hooks.Approve(cwd, fingerprint string) error` - `trust.ErrChanged` on mismatch.
  - `type mcp.ProjectServer struct { Name string; Config ServerConfig; Transport string;
    Fingerprint string; State trust.State; PolicyFingerprint string; PolicyState trust.State }` -
    policy fields empty when `AutoApprove` is empty.
  - `func mcp.ProjectServers(cwd string) ([]ProjectServer, []error)` - project-local servers only,
    in config order.
  - `func mcp.ApproveServer(cwd, name, fingerprint, policyFingerprint string) error` -
    `trust.ErrChanged` when either fingerprint differs from the current one; an error
    `no project MCP server named <name>` for an unknown name.

- [ ] **Step 1: Write the failing tests** (use the existing temp-project helpers in each package)

  - `TestInspectHooks`: project `.aigem/settings.json` (whatever path `config.SettingsFiles` reads
    for the project) with one `PreToolUse` hook; `Inspect` returns that hook, a non-empty
    fingerprint and `trust.StatePending`.
  - `TestApproveHooks`: `Approve(cwd, insp.Fingerprint)` then `Inspect` gives `StateAllowed`;
    `hooks.Load(cwd)` runner has `HasUntrustedProjectHooks() == false`.
  - `TestApproveHooksRefusesChangedFingerprint`: edit the file after `Inspect`; `Approve` with the
    old fingerprint returns `errors.Is(err, trust.ErrChanged)`; state still pending.
  - `TestProjectServers`: one project stdio server with `env`, one with `autoApprove`; both
    returned with full `Config` (env values present) and `StatePending`; global servers absent.
  - `TestApproveServer`: approve both fingerprints; `RuntimeConfigs(cwd, false)` now includes the
    server with `AutoApprove` kept.
  - `TestApproveServerRefusesChangedFingerprint`: change `args` after listing -> `ErrChanged`.

- [ ] **Step 2: Run and see them fail**

  Run: `go test ./internal/hooks ./internal/mcp -run 'Inspect|Approve|ProjectServers'`

- [ ] **Step 3: Implement**

  - `Inspect` reuses `Load` (project map, `projectDisabled`, `fingerprint`) and `hookTrustStatus`.
  - `Approve` = `Inspect`, compare, `approveHooks`.
  - `ProjectServers` reuses `loadConfigsWithProject`, `mcpTransportFingerprint`,
    `mcpPolicyFingerprint` and `projecttrust.Evaluate` (with the same `MigrateLegacy` call as
    `RuntimeConfigs`; extract that block into a helper used by both, do not copy it).
  - `ApproveServer` = `ProjectServers`, find by name, compare, `projecttrust.Approve` with
    `by = "web"` for the transport and (when non-empty) the policy.

- [ ] **Step 4: Run tests**: `go test ./internal/hooks ./internal/mcp ./internal/trust` - PASS.

---

### Task 3: Path grants under a project

**Files:**
- Modify: `internal/pathgrant/pathgrant.go`
- Test: `internal/pathgrant/pathgrant_test.go`

**Interfaces:**
- Produces: `func ListUnder(dir string) ([]Grant, error)` (grants whose `Project` is `dir` or inside
  it, in stored order); `func ForgetUnder(dir string) (int, error)`.

- [ ] **Step 1: Failing tests**: `TestListUnder` - grants for `root`,
  `root/.aigem/worktrees/T-1` and `other`; `ListUnder(root)` returns the first two.
  `TestForgetUnder` - returns 2, `other` remains.
- [ ] **Step 2: Run**: `go test ./internal/pathgrant -run Under` - FAIL.
- [ ] **Step 3: Implement** with `canonical(dir)` and the existing `within(dir, g.Project)`.
- [ ] **Step 4: Run**: `go test ./internal/pathgrant` - PASS.

---

### Task 4: Web API and backend

**Files:**
- Modify: `internal/web/api_projects.go` (types, interface, handlers)
- Modify: `internal/web/server.go` (routes, next to `/api/projects/{id}/repos`)
- Modify: `cmd/aigem/webprojects.go` (implementation)
- Test: `internal/web/api_projects_test.go`, `cmd/aigem/webprojects_test.go`

**Interfaces:**
- Consumes: Tasks 1-3.
- Produces (wire, JSON camelCase):
  - `ProjectPatch` gains `Name *string \`json:"name,omitempty"\``.
  - `type ProjectTrust struct { Hooks *HookTrust; MCP []MCPTrust }` (`json:"hooks,omitempty"`,
    `json:"mcp"`).
  - `type HookTrust struct { Hooks map[string][]HookMatcher; Disabled bool; Fingerprint string;
    State string }`, `HookMatcher{Matcher string; Hooks []HookDef}`,
    `HookDef{Type, Command string; Args []string; Shell string; Timeout int}`.
  - `type MCPTrust struct { Name, Transport, Command string; Args []string;
    Env map[string]string; URL string; Headers map[string]string; AutoApprove []string;
    Fingerprint, State, PolicyFingerprint, PolicyState string }`.
  - `type TrustApproval struct { Fingerprint string; Policy string \`json:"policy,omitempty"\` }`;
    response `type TrustResult struct { OpenRuns int \`json:"openRuns"\` }`.
  - `type PathGrant struct { Root string; Dir string; GrantedAt time.Time }` - `Root` relative to
    the project dir, `"."` for the dir itself.
  - `type ForgetPaths struct { Root, Dir string; All bool }`; response `{ "forgotten": n }`.
  - New `ProjectsBackend` methods: `ProjectTrust(ctx, id) (ProjectTrust, error)`,
    `ApproveHooks(ctx, id string, req TrustApproval) (TrustResult, error)`,
    `ApproveMCP(ctx, id, server string, req TrustApproval) (TrustResult, error)`,
    `PathGrants(ctx, id) ([]PathGrant, error)`, `ForgetPathGrants(ctx, id string, req ForgetPaths)
    (int, error)`.
  - Routes: `GET /api/projects/{id}/trust`, `POST /api/projects/{id}/trust/hooks`,
    `POST /api/projects/{id}/trust/mcp/{server}`, `GET /api/projects/{id}/paths`,
    `DELETE /api/projects/{id}/paths`.

- [ ] **Step 1: Failing tests**
  - `internal/web/api_projects_test.go` (fake backend, like the existing tests): each route
    decodes its body and passes `id`/`server` through; `PATCH` with `{"name":"X"}` reaches
    `UpdateProject`; an empty `fingerprint` is `400`; a `web.Refuse` error is `400` with its text;
    `ForgetPaths` with neither `dir` nor `all` is `400`.
  - `cmd/aigem/webprojects_test.go`:
    - `TestUpdateProjectRename`: rename via `UpdateProject`, activity recorded.
    - `TestApproveHooksReloads`: project dir with hooks; `ProjectTrust` -> approve with its
      fingerprint -> `OpenRuns == 0`; state now `allowed`; next `envFor` gives a new env.
    - `TestApproveHooksChanged`: wrong fingerprint -> `web.Refuse` with the `ErrChanged` text.
    - `TestForgetPathGrantOutsideProject`: `Root: "../x"` -> refused, nothing forgotten.
- [ ] **Step 2: Run**: `go test ./internal/web ./cmd/aigem -run 'Project|Trust|PathGrant'` - FAIL.
- [ ] **Step 3: Implement**
  - Handlers follow `handleUpdateProject` (`decodeJSON`, `writeRunError`).
  - Backend resolves `v.Dir` via `b.projects.Get`; trust and grants read files, no env load.
  - `UpdateProject`: `Name` -> `b.projects.Rename`, then `SetDispatch` for the rest.
  - Approve: `errors.Is(err, trust.ErrChanged)` -> `web.Refuse(err)`; on success
    `b.projects.Reload(id)`, `recordActivity` kind `project.trusted`
    (`"Approved hooks for <name>"` / `"Approved MCP server <server> for <name>"`).
  - `ForgetPathGrants`: `All` -> `pathgrant.ForgetUnder(v.Dir)`; else
    `root := filepath.Join(v.Dir, req.Root)` must be inside `v.Dir` (`pathutil` or `within`
    style check), else `web.Refuse`; then `pathgrant.Forget(root, req.Dir)`.
- [ ] **Step 4: Run**: `gofmt -l . ; go vet ./... ; go test ./...` - clean and PASS.

---

### Task 5: UI - settings screen with General, Tickets and Danger zone

**Files:**
- Modify: `internal/web/_ui/src/lib/route.ts` (add `'settings'` to `SCREENS`; route is
  `/settings/{projectId}` - the router keeps one id, so no router change; spec's
  `/projects/{id}/settings` adjusted to fit, builder's call allowed by the spec)
- Modify: `internal/web/_ui/src/lib/wire.ts` (types from Task 4), `lib/api.ts` (`removeProject`,
  `projectTrust`, `approveHooks`, `approveMCP`, `pathGrants`, `forgetPathGrants`)
- Create: `internal/web/_ui/src/screens/ProjectSettings.tsx`
- Modify: `internal/web/_ui/src/App.tsx` (screen case, `TITLES`, `crumbs`),
  `shell/Sidebar.tsx` (gear button per project row), `shell/commands.ts` ("Project settings")
- Test: `internal/web/_ui/src/screens/projects.test.tsx`

**Interfaces:**
- Consumes: Task 4 routes.
- Produces: `export function ProjectSettings({ id }: { id: string })`, with section components
  `TrustSection` and `PathGrantsSection` filled in Task 6 (render placeholders here).

- [ ] **Step 1: Failing tests** (follow existing patterns in `projects.test.tsx`)
  - `renames the project`: type a name, Save -> `PATCH /api/projects/PRJ-1` body `{"name":"New"}`,
    sidebar shows `New`.
  - `removes the project and leaves the page`: Remove -> confirm modal mentions files are kept ->
    `DELETE /api/projects/PRJ-1`; route leaves `settings`, another project is selected (or the
    first-project screen when none is left).
  - `remove in use shows the conflict`: 409 response text is flashed; still on the page.
  - `gear opens settings`: clicking the gear on a sidebar row navigates to `/settings/PRJ-1`.
- [ ] **Step 2: Run**: `cd internal/web/_ui && npx vitest run src/screens/projects.test.tsx` - FAIL.
- [ ] **Step 3: Implement** the screen: header with name and dir; General (name input + Save);
  Tickets (reuse the slots/shell/pause controls from `screens/Tickets.tsx` - extract them into a
  shared component rather than copying); Danger zone (Remove with `Modal`). Use `flash`,
  `refresh.projects`, `selectProject` as the add flow does.
- [ ] **Step 4: Run**: `make web-check` and the vitest file - PASS.

---

### Task 6: UI - Trust and Path grants sections, docs, deploy

**Files:**
- Modify: `internal/web/_ui/src/screens/ProjectSettings.tsx`
- Test: `internal/web/_ui/src/screens/projects.test.tsx`
- Modify: `docs/web.md` (a "Project settings" section, max 100 chars per line)

- [ ] **Step 1: Failing tests**
  - `shows hook definitions and approves them`: `GET .../trust` returns one pending hook; the page
    shows its command in a monospace block; Approve -> confirm modal repeats the command ->
    `POST .../trust/hooks` body `{"fingerprint":"fp1"}`; response `{"openRuns":2}` flashes
    "takes effect for new runs; 2 open runs keep the old setup until they close";
    `{"openRuns":0}`
    flashes "active now".
  - `approves an MCP server with its policy`: body `{"fingerprint":"t1","policy":"p1"}` to
    `/trust/mcp/my%20srv` (name URL-encoded).
  - `changed definitions are reported`: 400 with the `ErrChanged` text is flashed and trust is
    re-fetched.
  - `skills link`: the Trust section links to the Skills screen for skill approval.
  - `forgets one grant and all grants`: rows show `root` and `dir`; Forget sends `{root, dir}`;
    "Forget all" (confirm) sends `{"all":true}`; the list is re-fetched.
- [ ] **Step 2: Run** the vitest file - FAIL.
- [ ] **Step 3: Implement** both sections; states shown as words (approved / waiting for approval /
  changed since approval); Approve hidden when state is `allowed`.
- [ ] **Step 4: Verify**: `make web-check`, `make web`, `go test ./...` - PASS.
- [ ] **Step 5: Docs**: update `docs/web.md`.
- [ ] **Step 6: Review**: 3 review/fix cycles (big change) with reviewers for code quality,
  logic, security/performance, tests/docs, architecture.
- [ ] **Step 7: Deploy** with the aigem-deploy skill; check `healthz` and open the page.
