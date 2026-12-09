# The browser UI

`aigem web` serves the UI and prints the address to open. It binds a loopback
port unless `--origin` says otherwise; behind a reverse proxy the printed
address is the public one, not the bound one.

```sh
aigem web                        # a port chosen by the kernel
aigem web --addr 127.0.0.1:7777  # a fixed one
aigem web --open                 # open it in the default browser too
aigem web --root ~/work          # pick projects from under ~/work
aigem web --ticket-shell         # let every project's ticket runs use bash
```

New projects can only be picked from under the root: the directory the daemon
was started in, or `--root`. A daemon with no projects shows the form to add
one in place of every screen. `--root` limits only what can be added: projects
added earlier stay listed wherever they are. Tickets run in a git repository, so
for a directory that is not one the form offers to run `git init` and make a first
empty commit on `main`. The daemon needs its state directory and refuses to start
without one.

`/healthz` says only that the process is up; `GET /api/meta`, behind the
credential, is where a page reads the version, the default model and which
features this daemon serves.

The screens are sessions, models, skills, activity, worktrees and a run viewer,
plus a command palette and a quick chat. Tickets are a screen per project, with
a page for each ticket. An open ticket can be planned and a runnable one run;
the worktrees screen lists the branches runs left behind.
This document is the protocol; how the client is put together is
in `internal/web/_ui/README.md`.

## Signing in

The printed URL carries a token: `http://127.0.0.1:7777/?token=...`. The page
spends it once on `POST /api/auth/session`, gets back an `HttpOnly;
SameSite=Strict` cookie, and rewrites the address bar without it - so a reload,
a bookmark or a screenshot does not carry the credential.

Until that exchange happens the token is a secret in plain sight: it is on
stdout, and with `--open` it is in this machine's process table for as long as
the browser takes to start. On a machine you share with people you would not
give a shell to, start the daemon without `--open` and paste the link yourself.

Sign-ins are kept in `$XDG_STATE_HOME/aigem/web-cookies.json` (0600), so
restarting the daemon - deploying a new binary, say - does not sign out the
phone whose token lives in a terminal on another machine.

`--sign-out` refuses to serve at all when it cannot forget the sessions. A
revocation that quietly did not happen is the one answer worth refusing to
start over.

That cuts both ways, and it is the one thing to know about this design:
**restarting is not how you revoke a leaked token.** A restart mints a new
token and leaves every cookie working, and a cookie renews itself for as long
as it is used. If the token got out, stop the daemon and start it with
`--sign-out`, which forgets every session first. Stopping it is not optional: a
daemon still running holds the sessions in memory, goes on honouring every
cookie, and records its next change against the file `--sign-out` removed.
`DELETE /api/auth/session` revokes just the browser that asks.

One more thing the cookie inherits from being a cookie: browsers do not scope
cookies by port. Any other service you visit on the same loopback host receives
the aigem session cookie in its request headers, and that value is a working
credential. The token in the URL is not sent anywhere, but the cookie it buys
is - so a loopback daemon is only as private as the other things listening on
that host.

Everything except the page, `/healthz` and the wrong-method 405s needs a
credential, and those are outside the origin check as well: the page is what a
browser fetches before it can hold any credential, `/healthz` is a liveness
probe, and a 405 carries nothing but an `Allow` header. They are served under
any `Host`, so on a daemon bound where the network can reach, the bundle and a
liveness bit are readable by anyone who can connect. Everything behind them -
every `/api/` route that does anything - is not.

## Release binaries have no UI

Building the bundle needs a Node toolchain, and neither the release pipeline nor
`go install` depends on one - so a downloaded binary and `go install
github.com/gigovich/aigem/cmd/aigem@latest` both answer every page with a 501
naming the missing step. That is deliberate: installing aigem must never require
Node.

From a checkout:

```sh
make web && make build
```

`make web` writes into `internal/web/dist`, which the binary embeds at compile
time. Only a `.gitkeep` is committed there.

## Reaching it from another device

The simplest shape needs no flag: keep the bind on loopback and put a proxy you
already trust in front of it.

```sh
tailscale serve --bg 7777
```

To bind an address the network can reach, say which public URL the daemon
answers to:

```sh
aigem web --addr 0.0.0.0:7777 --origin https://aigem.example.ts.net
```

Without `--origin` that bind is **refused**. An origin check needs the name the
daemon is reached under, and nothing in a request can be trusted to supply it -
`X-Forwarded-Host` is written by whoever is talking to you. So a person states
it, and the daemon matches both `Host` and `Origin` against it exactly - case
and a trailing root dot aside, which are the same name to a resolver.

A request that carries no `Origin` at all is allowed on the token alone. That is
not a browser page: browsers send the header on every request that could change
anything, and `SameSite=Strict` keeps the cookie off cross-site requests
regardless. It is what lets `curl` work.

An internationalised name has to be given in the punycode form a browser sends
(`https://xn--r8jz45g.jp`); the unicode spelling is refused at startup, because
it would match nothing and every request would 403.

With `--origin` the printed link is the public one, and the address the daemon
actually bound goes to stderr - which is the only way to learn it when the port
was left to the kernel. That line is the bound socket as the kernel reports it,
so a `0.0.0.0` bind on a dual-stack host reads back as `[::]`, and it is left
out when it would repeat the link.

Repeat `--origin` for a daemon reached under more than one name. A stated origin
**replaces** the derived allowlist rather than extending it - behind a proxy the
bind address is not the name requests arrive under, and leaving it allowed only
widens what a DNS rebinding attack may claim to be.

The loopback names survive that replacement, so `curl` and a browser on the
machine itself keep working - but only the ones the socket actually answers on.
A daemon bound to a loopback address or a wildcard keeps `127.0.0.1`, `[::1]`
and `localhost` as they apply; one bound to a routable address keeps nothing,
and answers to the stated origin alone, including from the machine it runs on.

The scheme is part of the match: `https://name` and `http://name` are different
origins, and a cookie issued under an `https` origin is marked `Secure` even
though the hop to the daemon is plain HTTP.

### Behind an OIDC proxy

For a daemon reached over the internet, let an OIDC proxy sign people in and have the
daemon check the ID token the proxy forwards:

```sh
aigem web --addr 100.64.0.5:7777 --origin https://aigem.example.com \
  --oidc-issuer https://auth.example.com --oidc-client-id 123 \
  --oidc-allow 456 --oidc-allow 789
```

`--oidc-issuer` and `--oidc-client-id` go together, and `--oidc-allow` (repeat it) is
required. The daemon contacts the issuer at startup and exits if it cannot. Every request
must then carry `Authorization: Bearer <ID token>`. The token is checked for its signature,
issuer, expiry, audience and `azp` (both the client id), and its `sub` must be one of
`--oidc-allow`. A valid token for a subject that is not listed gets `403`.

In this mode the internal token and the `aigem` cookie are not accepted at all, and the
daemon prints its address without `?token=`. The page and `/healthz` stay public, as before.

The settings in oauth2-proxy that matter:

- `pass_authorization_header = true`, so the ID token reaches the daemon as a Bearer.
- `cookie_expire` shorter than the ID token lifetime (for example `"11h"` for a 12h
  token). The proxy session then always ends before the token does.
- `code_challenge_method = "S256"`.

Without a refresh token the user logs in again when the proxy cookie expires.

`--sign-out-url` (only with `--oidc-issuer`) is where the page sends the browser when the
user signs out. It must be an `https://` URL or a path that starts with a single `/` and
has no `\`. With oauth2-proxy and Zitadel, this clears the proxy cookie and then the
Zitadel session, and returns to the app (`CID` is the client id; the inner URI is encoded
twice on purpose):

```
/oauth2/sign_out?rd=https%3A%2F%2Fauth.example.com%2Foidc%2Fv1%2Fend_session%3Fclient_id%3DCID%26post_logout_redirect_uri%3Dhttps%253A%252F%252Faigem.example.com%252F
```

Signing out does not close WebSockets that are already open on other devices.

## What it serves

| Path        | |
| ----------- | --------------------------------------------------------------- |
| `/healthz`  | `{"ok":true}`, unauthenticated: a liveness probe and nothing else |
| `POST /api/auth/session` | trades the token for a cookie, or renews one close to expiry (OIDC mode: 204, does nothing) |
| `DELETE /api/auth/session` | signs this browser out, on the daemon as well as in the browser (OIDC mode: 204, does nothing) |
| `GET /api/auth/sign-out` | outside the guard: 302 to `--sign-out-url`, else 404 |
| `GET /api/meta` | version, default model, `ui`, the feature map, and the revision it is at |
| `GET /api/socket` | the control stream: what changed elsewhere in the daemon |
| `GET /api/runs` | the conversations this daemon knows about, oldest first |
| `POST /api/runs` | opens one; answers 201 with the record |
| `GET /api/runs/{id}` | one record |
| `DELETE /api/runs/{id}` | ends its session and deletes the run and its files; 204 |
| `POST /api/runs/{id}/stop` | interrupts the turn and ends the session; the record stays; 204 |
| `GET /api/runs/{id}/events` | a page of the timeline, `?since=&limit=` |
| `GET /api/runs/{id}/socket` | the run stream, `?since=` |
| `GET /api/runs/{id}/blobs/{seq}` | the whole body of a tool result the timeline trimmed |
| `GET /api/runs/{id}/artifacts` | the files the run changed, both sides |
| `GET /api/models` | added model metadata and authentication/default state; `project` marks one only the project file declares, `removable` one you added |
| `POST /api/models` | adds models of one provider: `{"provider":"openai"}` or `{"baseUrl":"http://127.0.0.1:11434"}`, plus `"models"` as listed (a server's `ref` is the bare id); each needs a `contextWindow` |
| `DELETE /api/models?ref=` | removes a model you added; 204 |
| `GET /api/providers` | providers a model can be added from, and the model servers found on `127.0.0.1` |
| `GET /api/providers/models` | what `?provider=` serves to its credential, or the server at `?url=` serves without one; only models not added yet |
| `POST /api/models/default` | saves `{"ref":"provider/model"}` as the default |
| `POST /api/auth/login` | starts interactive login (`openai` or `xai`); 201 |
| `GET /api/auth/login/{id}` | polls that login's `pending`, `done`, `failed` or `cancelled` state |
| `POST /api/auth/login/{id}/paste` | supplies a redirect URL or code (8 KiB maximum) |
| `DELETE /api/auth/login/{id}` | cancels a login flow; 204, and the record stays readable |
| `GET /api/skills` | loaded skill summaries and pending project-skill names; takes `?project=` |
| `GET /api/skills/{name}` | static skill metadata and markdown; it runs no dynamic injection; takes `?project=` |
| `POST /api/skills/trust` | approves a project's skill set; body is `{"project":"PRJ-1"}` |
| `GET /api/commands` | the command palette catalogue from the active environment; takes `?project=` |
| `GET /api/usage` | stored provider quota snapshots |
| `GET /api/activity` | persistent mutation feed, paged with `?since=&limit=` |
| `GET /api/projects` | the registry, in the order projects were added; each with `slots`, `paused`, `shell` and `shellForced` |
| `POST /api/projects` | `{"dir":"app","name":"optional","gitInit":false}`, `dir` under the root; 201, or 400 |
| `GET /api/fs` | `?path=` under the root; `{root, path, dirs: [{name, git}], truncated}` |
| `DELETE /api/projects/{id}` | forgets the project; 409 while it has an open run; removes no files |
| `PATCH /api/projects/{id}` | `{slots?, paused?, shell?}`; 200 with the project, 400 out of range, 404 |
| `GET /api/projects/{id}/repos` | the git checkouts under the project, discovered on demand |
| `GET /api/projects/{id}/tickets` | the project's tickets, oldest first; `?status=` and `?parent=` filter |
| `POST /api/projects/{id}/tickets` | `{repo, title, body, parent, dependsOn, autoPlan?, autoApprove?}`; 201 |
| `GET /api/projects/{id}/tickets/{tid}` | one ticket with its comments |
| `PATCH /api/projects/{id}/tickets/{tid}` | `{status?, dependsOn?, autoApprove?}`; 200 with the ticket |
| `POST /api/projects/{id}/tickets/{tid}/comments` | `{text}`; 201 |
| `DELETE /api/projects/{id}/tickets/{tid}` | deletes the ticket; 204 |
| `POST /api/projects/{id}/tickets/{tid}/run` | starts a run on a runnable ticket; 201 with the run, 409 with why not |
| `POST /api/projects/{id}/tickets/{tid}/merge` | retries the merge of a ticket blocked on one; 200 with the ticket, 409 |
| `POST /api/projects/{id}/tickets/{tid}/plan` | starts a planner run on an open top-level ticket; 201 with the run, 409 |
| `POST /api/projects/{id}/tickets/{tid}/approve` | approves the plan in review; 200 with the ticket, 409 |
| `POST /api/projects/{id}/tickets/{tid}/reject` | `{reason}`; deletes the draft, back to `open`; 200 with the ticket, 409 |
| `POST /api/projects/{id}/tickets/{tid}/revise` | `{text}`; a new planner run gets the feedback; 200 with the ticket, 409 |
| `GET /api/projects/{id}/worktrees` | the `aigem/*` branches: `repo`, `name`, `path`, `ticket`, `run`, `state` |
| `DELETE /api/projects/{id}/worktrees/{name}` | removes the worktree and its branch; 204, 409 while its run is live |
| `/api/...`  | reserved; an unknown path here is a 404, never the page, in every build |
| everything else | the application, which routes in the browser |

A binary built without a bundle is the exception to the last row alone: it has
no page to serve, so it answers 501 there. `/healthz`, the wrong-method 405s and
the 404 for an unknown `/api/` path all answer as they always do.

501 is also how a route says this daemon does not have what is behind it. The
backend is one object implementing whichever seams the binary wired up, and a
route whose seam is absent - or whose seam is present but was handed nothing to
work with - answers 501 rather than pretending. It is decided before the query
string is read, so a bad cursor on a route this daemon does not serve is still
501 and not 400.

## Models, login, skills, usage and activity

Phase-one JSON uses camelCase field names. Model entries contain `ref`,
`provider`, `name`, `contextWindow`, `maxTokens`, `reasoning`, `needsAuth`,
`authenticated`, `default`, `project` and `removable`. They deliberately do not
contain provider base URLs, transport headers, or credential descriptions. The default-model and
provider-login request bodies are capped at 16 KiB, reject unknown fields and
accept exactly one JSON document. Those three rules belong to every JSON body
this API takes, `POST /api/runs` included: a field the daemon does not know is a
400 rather than something it silently does not do.

A login start returns an id and the user-facing authorization URL, plus a device
`code` when the provider supplied one and `acceptsPaste` when the flow can be
finished by handing back the address the provider redirected to - which is how a
login started on one machine is completed from another. Only one ChatGPT sign-in can be under way
at a time - it redirects to a single loopback port - and a second is refused
with 503 rather than failing on the bind. Polling returns `state` - `pending`,
`done`, `failed`, or `cancelled` for one the person abandoned - and a generic
failure message. A cancelled login keeps its record, so the page that started it
reads `cancelled` rather than a 404 or a provider failure. A start whose
provider does not answer within twenty seconds is refused with 503 and
`Retry-After`; the request never waits for the whole login. Token values, refresh endpoints and
provider response details never cross this API. Terminal records clear their URL
and device code and are retained only in a bounded recent set. Pending flows are
bounded globally and per provider. Login work is owned by the daemon rather than
by the POST request context, and is cancelled when the daemon closes.

`GET /api/skills` returns `{items: [...], pending: {names: [...],
invalidated: ...}}`; absent collections are always `[]`, not `null`. Skill
details include the unexpanded markdown `body` and declarative metadata. They
omit source directories, `SKILL.md` paths and hooks, remove absolute activation
paths, and never call skill rendering, so opening a detail cannot execute a
skill's dynamic shell injection. Bodies over 256 KiB are capped and marked with
`bodyTruncated`. Trust is the explicit mutation which loads the
current project definitions and updates every attached session. It is refused
when the project has nothing awaiting approval, and answered with 503 and
`Retry-After` while a turn is running. A project skill named `trust` cannot be
read through `GET /api/skills/{name}`: that name is the mutation, and the route
answers 405 for it.

Usage lists authenticated providers even before their first snapshot; each entry
has a `windows` array.
Activity is append-only in `activity.jsonl`. Its entries contain `seq`, `at`,
`kind`, `text`, and optional `runRef`; `since` is the last sequence already held
and `limit` is capped at 1000. Like run cursors, negative, fractional and
otherwise malformed values are rejected.

## The feature map

`features` in `/api/meta` and in the control stream's `hello` names what this
daemon can serve, and a page uses it to decide which screens exist at all. The
keys are `controlSocket`, `runs`, `models`, `modelSetup`, `providerLogin`,
`skills`, `commands`, `usage`, `activity`, `projects` and `tickets`.

A key is present when the daemon was built with that seam *and* was given what
the seam needs. A route whose key is absent answers 501, so the map is what a
page reads rather than something it has to discover by probing, and the two
cannot disagree: the routes are gated on the same map `/api/meta` returns.

## The control stream

`GET /api/socket` is one websocket per tab, and it only reads. Every mutation
goes over HTTP, where a status code and an error body mean something.

The daemon keeps one revision counter for the whole process. Every published
change takes the next number, and every frame carries the number that connection
is at once it has been read:

```json
{"type":"hello","rev":12,
 "data":{"version":"...","defaultModel":"...","rev":12,"ui":true,"features":{...}}}
{"type":"run.updated","rev":13,"data":{"id":"..."}}
```

The kinds this daemon publishes are `run.updated`, carrying the record;
`model.default`, carrying the model that is now the default; `models.updated`,
when a model was added or removed; `auth.updated`,
naming the provider whose credentials changed; `skills.updated`, carrying what
was loaded; `project.updated`, carrying the project that was added, removed or
whose environment failed to load; `ticket.updated`, carrying `{projectId, id}` of
the ticket that was created, changed, commented or deleted; and `activity.updated`,
naming the kind of entry appended. Each is a statement that a collection moved, and what a page
does with one is read that collection again - the payload is there to say
which, not to be applied.

`hello` arrives first and is the client's base - byte for byte the document
`/api/meta` serves, so a page that has just reconnected does not have to ask
again. Its `rev` is the same number as the envelope's, which is the point: every
snapshot says which revision it is current as of, or a page that refetched after
a gap could mark itself up to date at a revision the answer predates.

There is no replay. A client that sees a `rev` more than one past the last it
handled has missed something and refetches the collection it cares about. A
frame that is not a change - the refusal of an op this stream will not carry -
repeats the revision that client is already at, so a client's own mistake never
reads as a gap. A delta that arrives with no `data` carries nothing the client
can apply - the daemon had nothing to say, or could not encode what it had - so
treat it as a gap and refetch.

A client that stops reading is disconnected rather than skipped past, because a
skip is only ever noticed by a message that arrives after it, and the burst that
fills a queue is the burst that then ends. Its recovery is a reconnect, which
re-bases it.

The only thing a client may send up is `{"op":"ping"}`. Anything else comes back
as `{"type":"client_error", ...}` and the socket stays open - except a message
past the size limit below, which ends it. A binary frame is discarded in
silence.

The connection's own contract: the daemon sends a protocol ping every 30
seconds, hangs up after 90 seconds without a frame from the client, and caps one
frame at 1 MiB and one message at 2 MiB. A browser answers the ping itself,
so a page has nothing to do to stay connected. The daemon holds 64 websockets at
once across every tab; the 65th handshake is refused with a 503 and a
`Retry-After`, which is a retry rather than an error to show.

## Projects

A project is a directory on the daemon's machine, registered by the signed-in
person and kept in `$XDG_STATE_HOME/aigem/projects.json`. Its repositories are
the project directory itself when it is a checkout - listed first, with an empty
`name` - and then each direct child holding a `.git`, by name; a child that is a
symlink to a checkout counts as one. `main` on each is the branch a run will
merge into, `main` or `master`, and absent when the checkout has neither. The
daemon's own directory is not a project unless someone adds it: a run, the
skills catalogue and the command catalogue must name one, and are refused
without it. A run saved before this rule has no project; it is still listed
and can be deleted, but not opened.

Every project has one environment - its skills, hooks, MCP servers and system
prompt - loaded the first time something needs it and kept for the daemon's
life. Loading dials the project's MCP servers and runs its SessionStart hook,
so the first run opened in a project takes as long as those take. A load that
fails is recorded on the project as `loadError`, announced as
`project.updated`, and tried again by the next request; until one succeeds the
project cannot open runs. `aigem web` takes no `--trust-project-*` flag, so a
project is loaded without one: its hooks stay withheld, and its skills go
through `POST /api/skills/trust` with `{"project":"PRJ-1"}`. Approvals are
kept, so running `aigem --trust-project-hooks` (or `-mcp`) once in the project
directory approves them for the daemon too, from its next load. MCP servers are
not per project - they are shared through the per-root runtime - so projects
under one git root share that root's trusted servers.

`POST /api/runs` takes `projectId`, and a run record carries it. `GET
/api/skills`, `GET /api/skills/{name}` and `GET /api/commands` take
`?project=`, and are refused without it. The first of those reads loads the
project's environment, so `GET /api/skills?project=PRJ-1`
is not free of side effects: a page pays that load on boot, for whichever
project its saved selection names.

An id no project answers to is a `404`: on `POST /api/runs`, on the `?project=`
routes, on `DELETE /api/projects/{id}` and on `GET /api/projects/{id}/repos`.

`DELETE /api/projects/{id}` forgets the project and closes its environment. It
is refused with 409 while the project has an open run, and it never removes
anything from disk - the directory, and in later phases its tickets and
worktrees, stay where they are.

## Project settings

The sidebar picks the project with a select above the Tickets row; `+` beside it adds a
project. The gear beside the select opens `/settings/{id}` of the selected project, one page
per project, and so does the "Project settings" entry in the command palette. It renames the
project, sets its ticket dispatch controls, and removes it.

The Trust section shows every hook and MCP server definition in full, so a person approves
what will really run: a hook's event, matcher, type, command and args, shell and timeout; an
MCP server's transport, command and args or URL, env, headers, oauth, disabled and
autoApprove list. A command and its args are shown as a JSON array, so argument boundaries
are visible. A state is
shown as "approved", "waiting for approval", "changed since approval" or "denied". Approve
opens a confirmation that repeats the definitions, and sends the fingerprint the page read,
so a definition that changed in between is refused with 400 and the page reads trust again.
`GET /api/projects/{id}/trust` returns the definitions, `POST /api/projects/{id}/trust/hooks`
and `POST /api/projects/{id}/trust/mcp/{name}` approve them, each answering
`{"openRuns": n}`: an approval takes effect for new runs, and the `n` open runs keep the old
setup until they close. Skill approval stays on the Skills screen, which the section links to.
A project MCP config file that fails to parse is only logged by the daemon, and its servers are
missing from the page.

The Path grants section lists the directories outside the project that runs may use.
`GET /api/projects/{id}/paths` lists them, and `DELETE` on it with `{"root", "dir"}` forgets
one, or with `{"all": true}` forgets all of them. It answers `{"forgotten": n}`, the number of
grants removed.

## Tickets

A ticket is a unit of work in one project, kept in
`$XDG_STATE_HOME/aigem/projects/<projectID>/tickets.json`. Ids are `TCK-<n>`
per project and are never reused, also after a delete or a restart. A write
that fails is rolled back, so the file and the answer agree.

A ticket has `id`, `repo`, `title`, `body`, `status`, `parent`, `dependsOn`, `by`,
`created`, `updated`, `comments` (`[{at, by, text}]`), `runs`, `runnable` and
`progress` (`{done, total}`, the subtickets that are done). The title and body
cannot be changed after create. `PATCH` takes only `status` and `dependsOn`; any
other field is a 400.

The statuses are `open`, `planning`, `review`, `ready`, `running`, `blocked`,
`done` and `closed`. A person can make these moves:

- `open` to `ready`, and `ready` to `open`
- `blocked` to `open` or `ready`
- `ready` or `blocked` to `done`
- any status except `running`, `planning` and `review` to `closed`
- `closed` to `open`

The other statuses are set by later parts (planner and runs). There is one level
only: a subticket cannot have subtickets. A ticket with subtickets has a derived
status and no moves of its own: `done` when every subticket is done, `closed` when every one is
closed, and `blocked` when some are done and the rest closed, since a part was left undone; a
person opens the closed one again or deletes it. `runnable` is true when the status is `ready`, the
ticket has no subtickets and every ticket in `dependsOn` is `done`. Dependencies
may not make a cycle.

Errors are meant to be shown as text. An unknown project or ticket is a `404`. A
request that breaks a rule above is a `409` with a sentence for a person. Bad
input is a `400`: an empty title, an unknown field, or a body over 64 KiB or a
comment over 16 KiB. `GET` takes `?status=` and `?parent=` to filter.

Creating, closing and deleting appear in the activity feed as `ticket.created`
and `ticket.closed`. Every change is announced as `ticket.updated`. In the UI,
"Add subticket" is on every top-level ticket.

## Runs on tickets

"Run" on a runnable ticket creates the worktree `<project dir>/.aigem/worktrees/<TCK-n>` on a new
branch `aigem/<TCK-n>` from `main` (or `master`) in the ticket's repository, and opens an autonomous
run whose tools are rooted there. A worktree and branch an earlier run left are reused, so a ticket
blocked by a restart continues where it stopped. The daemon adds `/.aigem/worktrees/` to the
repository's `info/exclude` once. The run's first message is the ticket, the discussion, its
attachments and the rule: call `ticket_done` with a short Markdown summary when the work is
complete, and never install, deploy, restart or stop aigem or any other service. It also says not to
use docker, podman or nerdctl, and that `rm`, `git reset --hard`, `git clean` and other commands
that delete files or discard work are refused. Temporary files go under `.aigem/tmp/` in the
worktree and stay there; a file the ticket asks to delete is removed with `git rm`. The daemon adds
`/.aigem/tmp/` to the repository's `info/exclude`, so they are never committed or merged. A
subticket's run also reads the plan it is part of: the parent's text and discussion, including the
planner's summary, and its sibling subtickets with their status.

An autonomous run's `bash` refuses a command that names `systemctl`, `pkill`, `killall`,
`launchctl`, `make install`, `go install`, `docker`, `podman`, `nerdctl` or `go/bin/aigem`.
A container engine is refused because it acts as root: a run that used docker left files in its
worktree that the daemon could not delete. The check reads words: it stops a run that follows a
recipe, not one that hides the command, for example in a script it writes or by killing a
process id. It also refuses harmless commands that name these words, such as
`grep -rn docker .` or `rg "make install" Makefile`; a run can use its `grep` tool instead.

The first message of a ticket run and of a planner run lists every attachment of the ticket,
and of its parent for a subticket, by name, type and size. When the run's model has
`"vision": true` in `models.json`, the PNG and JPEG images among them are sent with that
message as images: at most 4, each at most 2 MiB; the list says which ones were shown.
Other files are only listed; a run cannot open them. The journal records only how many
images a message carried. Compaction keeps a note of them, not the images.

"Run" on a ticket whose last run is still live closes that run first, without a comment, and
starts a new one that reads the ticket and its discussion, so a ticket never has two live runs
in one worktree. A run in the middle of a turn is not closed: the start is refused until the
turn ends. Only the ticket's last run can start or finish it; an older run's turn ends
change nothing.

The agent's tools are rooted at the worktree; that is all the sandbox does. The repository's
check runs code the agent wrote there (tests, build scripts) with the daemon's rights and no
sandbox, so review what a ticket run may touch before you give a repository a check.

At the end of every turn the daemon decides. Without `ticket_done` the ticket is `blocked`
with the agent's last message. With it, the daemon commits the worktree as
`aigem: <title> (TCK-n, RUN-m)`, runs the check from `.aigem/project.json` in the main
checkout (`{"check": "make test"}`, 15 minutes, the last 4 KiB of output on failure) and
merges with `--no-ff` in the repository's own checkout - only when it is clean and on `main`,
one merge per repository at a time; a merge that has begun is never cancelled. This happens
only while the ticket is `running` under that run. A turn that ends interrupted or with an
error is not done, even after `ticket_done`. Then the ticket is `done`, the run is stopped,
the worktree is removed (kept, and the comment says so, when it has changes) and the branch is
kept. Untracked files the check leaves, such as `coverage.out` when not ignored, count as
changes and keep the worktree. A blocked merge sets `mergePending`, and "Retry merge" repeats
it. Nothing is pushed.

A ticket run's turn has a budget of 300 model rounds, 2 hours, 8 identical tool calls, and 100
rounds without progress ([turn budgets](security.md#turn-budgets)). A run the budget stops blocks
its ticket with the model's wrap-up (what it did and what is left) or the budget status. A turn that
ends with an empty answer and without `ticket_done` is not blocked: the daemon sends the run
"Automatic continue (n of 5)" as a new message and the ticket stays `running`. After 5 such
continues the next empty answer blocks the ticket, with steps to unblock. The count is per run and a
reply does not reset it. Nothing else continues: an error, an interrupt, a stop, a budget stop and a
planner run do not continue.

A blocked ticket keeps its run: typing into it moves the ticket back to `running`. Stopping
the run blocks the ticket with "stopped by a person", deleting it with "the run was deleted",
and a daemon restart blocks every running ticket with "the daemon restarted". The worktree
stays in all three; "Run" reuses it and the Worktrees screen discards it. "Stop" is offered
whenever the ticket's last run is live, because ticket runs share the daemon's limit on live
runs with chats. Activity: `ticket.done` and `ticket.blocked`.

A blocked ticket's page starts with what a person must do: the run's last message when it has
`**To unblock:**` steps, otherwise plain steps with the full message folded under "Blocker
details". The last step says how to go on: reply in the run while it is live (or "Mark ready"
and "Run" for a fresh run), "Retry merge" for a blocked merge, else "Mark ready" and "Run".

## Planner

"Plan" on a top-level `open` ticket without subtickets moves it to `planning` and opens a
planner run: an autonomous run with the `read-only` capability profile (read, list and search
tools; no writes, no shell) rooted at the ticket's repository main checkout. Its first message
is the ticket, the discussion, its attachments, the project's repositories and the planning
rules (`planRule` in `internal/runner/ticketplan.go`): read the code first and cite `path:line`,
keep a task one run can do as a single subticket, write each body in Markdown with the sections
`## Context`, `## Current code`, `## Change`, `## Interfaces`, `## Done when` and
`## Out of scope`, check the subtickets against the ticket before `plan_done`, and never plan a
deploy. `## Done when` lists only checks the run can do itself (tests, commands); a check that
needs a browser or a person goes on a last line `Person checks: ...`, which the ticket's
Description shows like the rest of the body. `create_subticket` refuses a body without those
sections and names the missing ones.
Its ticket tools are `list_tickets`, `get_ticket`, `create_subticket`, `update_subticket` (a
draft's body), `delete_subticket`, `set_dependencies` and `plan_done`; they act only while the
ticket is `planning` under that run, and write only its subtickets. A read outside the
repository is refused at once, as in a ticket run: nobody is there to approve it.

The plan is a draft of ordinary `open` subtickets (`by: run RUN-n`). While the parent is
`planning` or `review` its status is not derived from them, a draft has no status moves, and
no ticket outside the plan may wait for one. In `planning` a person cannot add, delete or
relink the parent's subtickets; in `review` they can.

At the end of every planner turn the ticket goes to `review` with the summary of `plan_done`,
else the agent's last message, or "interrupted" / "the turn ended with an error: ...", and the
planner run's session ends: no live run waits for the person. Then a person decides:

- "Approve": every subticket becomes `ready`, a review subticket is added (see Review subticket)
  and the parent follows its subtickets again. Refused while the plan has no subticket.
- "Reject" with a reason: the subtickets are deleted and the ticket is `open` again with the
  comment "Plan rejected: <reason>".
- "Revise" with feedback: the feedback is a comment, the ticket goes back to `planning` and a
  new planner run starts; its first message carries the draft and the discussion.

Deleting a ticket in `review` is refused: reject the plan first.

Stopping the planner run moves the ticket to `review` with "stopped by a person", deleting it
with "the run was deleted", and a daemon restart with "the daemon restarted"; the draft stays.
Activity: `ticket.planned`, `ticket.approved` and `ticket.rejected`. The Tickets screen's
"Needs you" filter lists `blocked` tickets and plans in `review`.

## Review subticket

An approved plan gets one more subticket, `Review: <title>` (`review: true`, by `aigem`, repo
`""`), that waits for every other subticket, so it runs last and the parent is not `done`
before it. Nothing may wait for it. A subticket closed by a person counts as finished for the
review, and deleting one drops it from the review's waits. A subticket added to the parent
later joins them, and a `done` review goes back to `ready` to review it.

A review round is read-only, at the project directory. It starts on the planner model, which
reads the parent, each subticket's summary and the files its merge changed (`merged` is the
merge commit), and `review_diff` for the diff itself. Every round ends with `review_done` and a
verdict: `approve`, `fixes`, or, for the planner's first run of a round, `delegate`, which hands
the round to the implementer model. Problems become fix subtickets through `create_fix` (same
body sections as a plan, at most 5 a round, `ready` at once, by the review's run); the review
then waits for them and runs again. Only the planner model closes the review: its `approve`
closes it. The implementer's `approve` opens a planner run on its report instead, which decides
and cannot delegate again. A verdict that contradicts the fixes filed is refused.

Fix subtickets run without a person, and a review reads text that models wrote (summaries,
diffs). A blocked fix holds the review, and so the parent, until a person acts on it.

At most 3 rounds may ask for fixes (`reviewRound`). In the next one `create_fix` is refused and
`fixes` blocks the review for a person; moving it back to `ready` starts the count again. A
review run takes a slot like any `running` ticket, and a stop, a delete or a restart blocks
the review as it does a ticket run.

## Dispatcher

The dispatcher presses "Run" by itself. Each project has `slots` (0 to 8, default 0: off) and
`paused`. While fewer of its tickets are `running` than there are slots, the daemon starts the
oldest runnable ticket. A slot is a `running` ticket, whoever started it, a review included;
blocked tickets and planner runs take none. A person's "Run" during a pass can briefly put one
ticket over the slots. The daemon's limit of 32 live runs still applies. The dispatcher never
plans.

It looks again after every ticket or project change and every 30 seconds. A start the ticket
itself cannot make (a path in the way of the worktree, not a git checkout) moves it to
`blocked` with the comment "the dispatcher could not start it: <error>". Any other error (a
project env that does not load, the model) is not the ticket's fault and blocks nothing: the
dispatcher logs it and holds until the next 30 second tick, but the other projects in that pass
still start. A full daemon (32 live runs) ends the pass. A ticket moved back to `ready` while
its run is still live gets a new run, as with "Run", once that run is not in a turn. Pause
stops new starts; lowering the slots stops nothing.

A ticket run edits files in its worktree but has no `bash` by default, so it cannot run tests. The
**Shell** switch on the Tickets screen (`shell` on the project) gives the project's ticket runs the
`shell` profile: bash runs without asking. A command aigem recognises as destructive (`rm`, `git
reset --hard`, ...) is refused at once with what to do instead, since nobody waits on the run to
approve it; a chat run still asks. The check reads words, so a command that only names one, such as
`grep "delete from"`, is refused too. It also misses a deletion it cannot read, such as `xargs rm`,
`bash -c 'rm x'` or `> file`. A path outside the worktree is refused too. Bash is not held to the
worktree: it has the daemon's environment (provider keys included), the network and your git
credentials. Text the agent reads, such as a web page or a planted file, can steer it, so turn Shell
on only where that risk is acceptable. `aigem web --ticket-shell` turns it on for every project
(`shellForced`), and the switch then shows on and cannot be turned off. Runs already started keep
the profile they started with.

## Runs

A run is one conversation. It is the same session the terminal opens - one
event stream, one approval queue, one journal - reached over HTTP instead of
over a keyboard, so a browser and a terminal looking at the same run see the
same thing rather than two renderings that drifted.

A record outlives the daemon; a session does not. `status` is `open` while there
is a session and `closed` once there is not, and `live` is the field a page
reads before it opens a socket. A restarted daemon finds every run closed: the
record and the timeline are still there to read, and nothing is left claiming a
session that went with the process. A third status, `removed`, appears only on
the `run.updated` that announces a deletion.

A conversation names itself on its first message, and the record catches up
then - so a run listed after a restart carries the name it gave itself and the
id its journal is under.

One daemon holds 32 open runs. The 33rd `POST` is answered `503` with a
`Retry-After` and a body saying how many are open, and deleting one gives its
place back: a run is a tools registry, a model handle and an event ring, and a
client looping on create would otherwise be an out-of-memory with nothing in the
way of it. The record of a closed run is not counted; it stays until it is
deleted.

Every change to a run - opened, named by its conversation, switched model,
deleted - is announced on the control stream as `run.updated`, carrying the
record (status `removed` for a deleted run). Most of them do not happen during a
request: a conversation takes its name on its first message, which arrives up
the run socket, so a page that listened only for the answers to its own requests
would show that run as untitled until something else moved.

`DELETE` deletes the run, live or closed. It ends the session if there is one,
removes the record, and deletes the conversation from disk: the journal (events,
blobs, artifacts) and the saved session with its `.precompact-<n>.json` backups,
so it is gone from the terminal's `/resume` too. It answers `204` with no body,
and `404` for a run that does not exist or is already deleted, so a second tab
pressing the same button gets a `404`. Every tab hears `run.updated` and drops the
row; a tab still showing the deleted run gets the `404` and says the run no
longer exists. The activity feed records it as `run.removed`, with no link to
the run. A deleted run's id is never given to a new run. A `DELETE` that arrives
while the daemon is shutting down is answered `500`, as a create is then. So is
one whose run table cannot be written; the run then stays, and the delete can be
retried.

There is no lock between processes. If a terminal has `/resume`d the same
conversation while the browser deletes it, the terminal keeps working, and its
next save writes the session file back. Deleting does not stop that.

Statuses a client has to tell apart:

- `404` - no such run; on a blob, an event with no stored body; or, from a route
  that names a project, no such project. They are told apart by the text: the
  first says the run is gone and the page reloads it, the second says to go on
  showing the head it already has, the third that the project is not one this
  daemon knows.
- `409` - the run has no live session. Its timeline and its artifacts still
  read; its socket does not, because it lives with the session.
- `409` on `DELETE /api/projects/{id}` - the project has an open run. The body
  says so; delete the run and ask again.
- `410` - the history no longer reaches the point asked for. Answered by
  reloading, not by retrying.
- `503` with a `Retry-After` - the daemon is holding as many runs as it will.
  The one refusal here that is worth retrying: nothing about the request is
  wrong, and deleting a run makes room.
- `400` - a sentence meant to be shown. It is written for a person, and a
  front-end must render it as text, never as markup. It may name a model, a
  provider or a path on the machine the daemon runs on: this daemon serves one
  signed-in person on their own machine, and "run `aigem auth login openai`" is
  worth more to them than a message that hides it.
- `500` - carries nothing. What it was is in the daemon's log.

Three more come from the credential layer rather than from a route, and apply to
every `/api/` path: `401` when the request carries no usable credential, `403`
when its `Origin` or `Host` is not one this daemon answers to, and `429` when
too many unauthenticated attempts have arrived from one place. A page that has
signed in sees `401` only after its cookie has expired, and answers it by
reloading.

A browser cannot read the status of a failed websocket handshake: the
`WebSocket` API reports only that it failed. So a page whose socket will not
open finds out why over HTTP - `GET /api/runs/{id}`, and
`GET /api/runs/{id}/events?since=` for the `410`, which is the request it would
have made anyway.

What that first request answers is worth being exact about, because getting it
wrong is a tab that redials for ever. `GET /api/runs/{id}` describes a closed
run perfectly well and answers `200` with `"live":false`; the `409` belongs to
the socket, which needs the session, and never to the record. So the field a
client reads there is `live`, not the status code.

`?since=` and `?limit=` are non-negative whole numbers. Every cursor on this API
is one: opaque to the client, compared only for equality and order. A timeline
is read in pages of at most 2000 events - an absent `limit`, a zero one, and one
past the cap or past the range of a number all mean a full page - and a client
that gets a full one asks again from the last sequence it saw, the same loop it
uses to catch up after a disconnect. There is no "more" marker: a page that came
back full is the signal to ask again.

A create body is capped at 16 KiB, and anything past that is a `400`.

A tool result over 2 KiB reaches a timeline as its head. The event then carries
`bytes`, the true length, and `blob`, which says the whole of it was kept and
can be fetched - `GET /api/runs/{id}/blobs/{seq}`, under the seq of the event
that was trimmed. `blob` is set from the write that kept it and never ahead of
it, so an event that admits it was trimmed without promising a body is the
honest answer to a state directory that could not be written, and a page renders
the head rather than offering a fetch that would 404. The `{seq}` is the same
non-negative whole number every other cursor here is.

That route is the one whose success body is not JSON: it answers `text/plain;
charset=utf-8` with the tool's own output and nothing around it. It carries the
same security headers as every other response, and a front-end must render it as
text, never as markup.

`GET /api/runs/{id}/artifacts` lists every file the run changed. A closed run
answers from what its session wrote beside its journal on every save, so a run
that ended with a daemon restart still lists what it changed; one that never
had a turn answers `[]`. The content of both sides comes with it, but only up
to a budget - a run that appended a line to a generated file holds both copies
of it, and a response carrying them would be several more. Past that,
`truncated` is set and the content is left out; `oldBytes` and `newBytes` are
the real sizes either way, so a page can always say how big a change is.

Booleans that are false are absent rather than present-and-false, the way Go's
`omitempty` writes them - `running`, `waiting`, `step` and `seq` all behave that
way. `live` is the exception and is always there, because it is the field a page
reads before it decides whether to open a socket.

## The run stream

`GET /api/runs/{id}/socket?since=<seq>` is one websocket per open run per tab.
It is the opposite of the control stream in both directions: it replays, and it
takes mutations.

`?since=` is the last sequence the client holds - the `seq` field of the last
event it applied; the backlog is spliced in front of the live events, so there
is no window in which an event is neither replayed nor delivered. `?kind=` and
`?label=` say who is attaching - they are what the presence event shows the
other tabs, and `kind` defaults to `web`. A `since` the run no longer reaches is
refused with a `410`, which a browser sees only as a failed handshake: see
above.

Down come the session's own events, in order and exactly as the session wrote
them. A client that falls too far behind is sent a `desync` event carrying the
last sequence it did get, and then **the socket ends**: recovery is to refetch
over `/api/runs/{id}/events?since=<that sequence>` and dial again, not to keep
waiting on a stream that has already closed.

The `content` and `reasoning` stream deltas are live-only: they are sent down the socket but
not kept, so `/events` never returns them. A block of reasoning is kept as one `thought`
event with its whole text, sent once the block ends; a client replaces the thinking it built
from deltas with it, so a reconnect mid-thought does not show the text twice. A journal
written before this reads back with each run of deltas joined into one `thought` event.

Up go the client's operations, one JSON document per frame:

```json
{"op":"submit","text":"...","images":[{"media_type":"image/png","data":"..."}]}
{"op":"interrupt"}
{"op":"resolve","id":"a1","decision":"once","label":"web"}
{"op":"command","name":"new","args":""}
{"op":"step_mode","on":true}
{"op":"switch_model","ref":"openai/gpt-5.6-sol","persist":true}
{"op":"ping"}
```

`step_mode` is the toggle a person sees, and `on` means "ask me about every tool
call" - the inverse of the session's auto mode. The run's current setting is the
`step` field of its record, absent when it is off, and changing it publishes
`run.updated` like every other change to a run. It has to: an applied operation
is answered with silence, so a client that re-read the record instead would be
racing the socket it had just written to.

`command` runs a slash command inside the conversation, and `name` is spelled
without its slash: `compact`, `skill:review`, `mcp__server__prompt`. The daemon
handles the ones that are a turn - a compaction, a skill a person may invoke,
an MCP prompt - and each is refused while a turn is running, as a message would
be. The rest of the catalogue `/api/commands` lists - `/new`, `/model`,
`/login`, `/resume`, `/skills`, `/artifacts` - is the page's own to carry out,
and sending one here comes back refused as unknown.

`switch_model` with `"persist":true` is the one operation whose effect leaves
the run: it writes the operator's saved model preference, which the next session
started anywhere - including the terminal - will use. It is refused while a turn
is running: the turn already started against the model being replaced, so
switching under it changes nothing about the answer being produced.

An operation that is applied is answered with nothing; the conversation's own
events are the acknowledgement. One that is refused comes back as
`{"kind":"client_error","op":"...","error":"..."}` and the socket stays open: an
approval somebody else answered first is the normal outcome of two people
answering at once, not a failure in the conversation, and it must not appear in
the timeline as one. An id this session never asked about is told apart from
that one - "no such approval in this session" rather than "already decided" -
because the two are different things to be told. `ping` is answered with
silence.

`interrupt` stops the turn and refuses anything parked on an approval. Both
halves matter: cancelling the turn alone leaves a blocked tool call waiting for
an answer the person has just said they do not want to give, and if somebody
then answers "yes" the call the interrupt was meant to stop runs first.

The connection's own contract - the pings, the timeouts, the frame and message
caps, the 64-socket ceiling - is the control stream's, above. The frame cap is
the one that bites here: a browser sends a message as a single frame, so a
submit may carry 1 MiB. `images` is an array of `{"media_type":
"image/png", "data": "<base64>"}`, and the page keeps a whole message - typed
text plus every image's base64 - under 700 KiB as it goes on the wire, below
the 1 MiB frame cap because base64 runs a third larger than the image it
encodes. A submit past the frame cap ends the socket, as any oversized frame
does.

Every response carries a content security policy, `X-Content-Type-Options:
nosniff` and `Referrer-Policy: no-referrer` - including the page and the bundle,
which are the responses the policy exists for. The agent reads pages an attacker
may have written and the UI renders model output, so `img-src` and `form-action`
are load-bearing rather than defence in depth: an `<img>` pointing at an outside
host and a `<form>` posting to one are both exfiltration with no script involved.

## Working on it

```sh
make web-dev       # Vite dev server with hot reload
make web-check     # lint, typecheck and test the UI
```

The dev server proxies `/api` and `/healthz` to a running daemon on
`127.0.0.1:7777`, so start one with `aigem web --addr 127.0.0.1:7777` in another
terminal, or point `AIGEM_ADDR` at wherever it landed - **as a full origin**,
`http://127.0.0.1:9000` rather than `127.0.0.1:9000`. The value is both the
proxy target and the `Origin` it sends, and without a scheme the proxy cannot
resolve the target at all: every request gets Vite's own 502 and the daemon
never sees it.

The proxy sends the daemon's own origin rather than `http://localhost:5173`, so
the dev cycle needs no `--origin`. Sign in by opening the dev server once with
the token the daemon printed: `http://localhost:5173/?token=...`.

The sources are under `internal/web/_ui`. The leading underscore is not
decoration: the Go tool skips directories named that way, and without it
`go build ./...` walks `node_modules` and compiles whatever Go files an npm
dependency happens to ship.
t:5173`, so
the dev cycle needs no `--origin`. Sign in by opening the dev server once with
the token the daemon printed: `http://localhost:5173/?token=...`.

The sources are under `internal/web/_ui`. The leading underscore is not
decoration: the Go tool skips directories named that way, and without it
`go build ./...` walks `node_modules` and compiles whatever Go files an npm
dependency happens to ship.
