/**
 * The HTTP half of the daemon's API.
 *
 * Every mutation goes through here, because that is where a status code and an
 * error body mean something; the sockets carry the conversation and the change
 * notifications. One function per route, named for the route, so a screen never
 * builds a URL and a route that moves is one edit.
 */

import type {
  Activity,
  Artifact,
  Command,
  DirListing,
  ForgetPaths,
  Login,
  Meta,
  Model,
  ModelRole,
  NewModels,
  NewProject,
  NewRun,
  PathGrant,
  Project,
  ProjectPatch,
  ProjectTrust,
  Providers,
  ProviderUsage,
  Repository,
  Run,
  RunEvent,
  Skill,
  SkillApproval,
  Skills,
  Ticket,
  NewTicket,
  TicketPatch,
  TrustApproval,
  TrustResult,
  Worktree,
} from './wire'

/**
 * ApiError carries what the daemon answered, because the status is the thing a
 * caller acts on: 409 means the run has no session, 410 means reload rather
 * than retry, 503 means try again once something is closed.
 *
 * `detail` is the daemon's own text and is only ever rendered as text. A 400
 * from this API is written for a person and may name a model or a path on the
 * machine; a 500 carries nothing, and this leaves it empty rather than
 * inventing a sentence.
 */
export class ApiError extends Error {
  readonly status: number
  readonly detail: string
  readonly retryAfter?: number

  constructor(status: number, detail: string, retryAfter?: number) {
    super(detail || `request failed: ${status}`)
    this.name = 'ApiError'
    this.status = status
    this.detail = detail
    this.retryAfter = retryAfter
  }

  /** Whether closing something and asking again is the fix. */
  get busy(): boolean {
    return this.status === 503
  }
}

/** The whole API is same-origin, so a path is the whole of a request's address. */
async function send(path: string, init?: RequestInit): Promise<Response> {
  const res = await fetch(path, init)
  if (res.ok) return res
  // Read once: a body is at most a sentence, and leaving it unread on an error
  // keeps the connection from being reused.
  const detail = (await res.text().catch(() => '')).trim()
  const after = Number(res.headers.get('Retry-After'))
  throw new ApiError(res.status, detail, Number.isFinite(after) && after > 0 ? after : undefined)
}

async function json<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await send(path, init)
  return (await res.json()) as T
}

function body(value: unknown): RequestInit {
  return {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(value),
  }
}

/** A cursor on this API is a non-negative whole number and nothing else. */
function query(params: Record<string, number | string | undefined>): string {
  const search = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) {
    if (v === undefined || v === '') continue
    search.set(k, String(v))
  }
  const s = search.toString()
  return s ? `?${s}` : ''
}

export const api = {
  meta: (signal?: AbortSignal) => json<Meta>('/api/meta', { signal }),

  runs: (signal?: AbortSignal) => json<Run[]>('/api/runs', { signal }),
  openRun: (req: NewRun, signal?: AbortSignal) =>
    json<Run>('/api/runs', { ...body(req), signal }),
  run: (id: string, signal?: AbortSignal) =>
    json<Run>(`/api/runs/${encodeURIComponent(id)}`, { signal }),
  removeRun: async (id: string, signal?: AbortSignal) => {
    await send(`/api/runs/${encodeURIComponent(id)}`, { method: 'DELETE', signal })
  },
  stopRun: async (id: string, signal?: AbortSignal) => {
    await send(`/api/runs/${encodeURIComponent(id)}/stop`, { method: 'POST', signal })
  },
  /** Pause keeps the run resumable: the same id, the same history, not live. */
  pauseRun: async (id: string, signal?: AbortSignal) => {
    await send(`/api/runs/${encodeURIComponent(id)}/pause`, { method: 'POST', signal })
  },
  /** Resume brings a paused run back under its own id. */
  resumeRun: async (id: string, signal?: AbortSignal) => {
    await send(`/api/runs/${encodeURIComponent(id)}/resume`, { method: 'POST', signal })
  },
  runEvents: (id: string, since = 0, limit = 0, signal?: AbortSignal) =>
    json<RunEvent[]>(
      `/api/runs/${encodeURIComponent(id)}/events${query({ since, limit: limit || undefined })}`,
      { signal },
    ),
  runArtifacts: (id: string, signal?: AbortSignal) =>
    json<Artifact[]>(`/api/runs/${encodeURIComponent(id)}/artifacts`, { signal }),
  /** The one route whose success body is text: a tool's own output, verbatim. */
  runBlob: async (id: string, seq: number, signal?: AbortSignal) => {
    const res = await send(`/api/runs/${encodeURIComponent(id)}/blobs/${seq}`, { signal })
    return await res.text()
  },

  dirs: (path: string, signal?: AbortSignal) =>
    json<DirListing>(`/api/fs?path=${encodeURIComponent(path)}`, { signal }),
  projects: (signal?: AbortSignal) => json<Project[]>('/api/projects', { signal }),
  addProject: (req: NewProject, signal?: AbortSignal) =>
    json<Project>('/api/projects', { ...body(req), signal }),
  updateProject: (id: string, patch: ProjectPatch, signal?: AbortSignal) =>
    json<Project>(`/api/projects/${encodeURIComponent(id)}`, {
      ...body(patch),
      method: 'PATCH',
      signal,
    }),
  removeProject: async (id: string, signal?: AbortSignal) => {
    await send(`/api/projects/${encodeURIComponent(id)}`, { method: 'DELETE', signal })
  },
  projectTrust: (id: string, signal?: AbortSignal) =>
    json<ProjectTrust>(`/api/projects/${encodeURIComponent(id)}/trust`, { signal }),
  approveHooks: (id: string, req: TrustApproval, signal?: AbortSignal) =>
    json<TrustResult>(`/api/projects/${encodeURIComponent(id)}/trust/hooks`, { ...body(req), signal }),
  approveMCP: (id: string, server: string, req: TrustApproval, signal?: AbortSignal) =>
    json<TrustResult>(
      `/api/projects/${encodeURIComponent(id)}/trust/mcp/${encodeURIComponent(server)}`,
      { ...body(req), signal },
    ),
  pathGrants: (id: string, signal?: AbortSignal) =>
    json<PathGrant[]>(`/api/projects/${encodeURIComponent(id)}/paths`, { signal }),
  forgetPathGrants: (id: string, req: ForgetPaths, signal?: AbortSignal) =>
    json<{ forgotten: number }>(`/api/projects/${encodeURIComponent(id)}/paths`, {
      ...body(req),
      method: 'DELETE',
      signal,
    }),
  projectRepos: (id: string, signal?: AbortSignal) =>
    json<Repository[]>(`/api/projects/${encodeURIComponent(id)}/repos`, { signal }),
  tickets: (project: string, signal?: AbortSignal) =>
    json<Ticket[]>(`/api/projects/${encodeURIComponent(project)}/tickets`, { signal }),
  /**
   * A ticket with files rides the multipart contract: one `ticket` field
   * holding the same JSON, plus repeated `files` parts. Without files the
   * request stays plain JSON, because that is the smaller of the two and the
   * one every other caller sends.
   */
  createTicket: (
    project: string,
    req: NewTicket,
    files?: File[],
    signal?: AbortSignal,
  ) => {
    const path = `/api/projects/${encodeURIComponent(project)}/tickets`
    if (!files || files.length === 0) {
      return json<Ticket>(path, { ...body(req), signal })
    }
    const form = new FormData()
    form.set('ticket', JSON.stringify(req))
    for (const f of files) form.append('files', f, f.name)
    // No Content-Type header: the browser has to write the boundary itself.
    return json<Ticket>(path, { method: 'POST', body: form, signal })
  },
  updateTicket: (project: string, id: string, patch: TicketPatch, signal?: AbortSignal) =>
    json<Ticket>(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}`, {
      ...body(patch),
      method: 'PATCH',
      signal,
    }),
  commentTicket: (project: string, id: string, text: string, signal?: AbortSignal) =>
    json<Ticket>(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}/comments`, {
      ...body({ text }),
      signal,
    }),
  deleteTicket: async (project: string, id: string, signal?: AbortSignal) => {
    await send(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}`, {
      method: 'DELETE',
      signal,
    })
  },
  runTicket: (project: string, id: string, signal?: AbortSignal) =>
    json<Run>(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}/run`, {
      method: 'POST',
      signal,
    }),
  mergeTicket: (project: string, id: string, signal?: AbortSignal) =>
    json<Ticket>(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}/merge`, {
      method: 'POST',
      signal,
    }),
  planTicket: (project: string, id: string, signal?: AbortSignal) =>
    json<Run>(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}/plan`, {
      method: 'POST',
      signal,
    }),
  approveTicket: (project: string, id: string, signal?: AbortSignal) =>
    json<Ticket>(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}/approve`, {
      method: 'POST',
      signal,
    }),
  rejectTicket: (project: string, id: string, reason: string, signal?: AbortSignal) =>
    json<Ticket>(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}/reject`, {
      ...body({ reason }),
      signal,
    }),
  reviseTicket: (project: string, id: string, text: string, signal?: AbortSignal) =>
    json<Ticket>(`/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(id)}/revise`, {
      ...body({ text }),
      signal,
    }),
  worktrees: (project: string, signal?: AbortSignal) =>
    json<Worktree[]>(`/api/projects/${encodeURIComponent(project)}/worktrees`, { signal }),
  discardWorktree: async (project: string, name: string, signal?: AbortSignal) => {
    await send(`/api/projects/${encodeURIComponent(project)}/worktrees/${encodeURIComponent(name)}`, {
      method: 'DELETE',
      signal,
    })
  },

  models: (signal?: AbortSignal) => json<Model[]>('/api/models', { signal }),
  addModels: (req: NewModels, signal?: AbortSignal) =>
    json<Model[]>('/api/models', { ...body(req), signal }),
  removeModel: async (ref: string, signal?: AbortSignal) => {
    await send(`/api/models${query({ ref })}`, { method: 'DELETE', signal })
  },
  providers: (signal?: AbortSignal) => json<Providers>('/api/providers', { signal }),
  /** What a configured provider serves, or the server at a typed URL. */
  providerModels: (from: { provider: string } | { url: string }, signal?: AbortSignal) =>
    json<Model[]>(`/api/providers/models${query(from)}`, { signal }),
  setDefaultModel: (ref: string, signal?: AbortSignal) =>
    json<Model>('/api/models/default', { ...body({ ref }), signal }),
  /** An empty ref stops using any model for the role. */
  setRoleModel: (role: ModelRole, ref: string, signal?: AbortSignal) =>
    json<Model>('/api/models/role', { ...body({ role, ref }), signal }),

  signOut: async (signal?: AbortSignal) => {
    await send('/api/auth/session', { method: 'DELETE', signal })
  },
  beginLogin: (provider: string, signal?: AbortSignal) =>
    json<Login>('/api/auth/login', { ...body({ provider }), signal }),
  login: (id: string, signal?: AbortSignal) =>
    json<Login>(`/api/auth/login/${encodeURIComponent(id)}`, { signal }),
  // The pasted callback is the request body itself, not a field in a JSON
  // document: the daemon reads it with io.ReadAll and hands the string to the
  // provider. Wrapping it in `{"value":...}` would paste the JSON.
  pasteLogin: (id: string, value: string, signal?: AbortSignal) =>
    json<Login>(`/api/auth/login/${encodeURIComponent(id)}/paste`, {
      method: 'POST',
      headers: { 'Content-Type': 'text/plain' },
      body: value,
      signal,
    }),
  cancelLogin: async (id: string, signal?: AbortSignal) => {
    await send(`/api/auth/login/${encodeURIComponent(id)}`, { method: 'DELETE', signal })
  },

  skills: (project: string, signal?: AbortSignal) =>
    json<Skills>(`/api/skills${query({ project })}`, { signal }),
  skill: (name: string, project: string, signal?: AbortSignal) =>
    json<Skill>(`/api/skills/${encodeURIComponent(name)}${query({ project })}`, { signal }),
  trustSkills: (project: string, signal?: AbortSignal) =>
    json<SkillApproval>('/api/skills/trust', { ...body({ project }), signal }),

  commands: (project: string, signal?: AbortSignal) =>
    json<Command[]>(`/api/commands${query({ project })}`, { signal }),
  usage: (signal?: AbortSignal) => json<ProviderUsage[]>('/api/usage', { signal }),
  activity: (since = 0, limit = 0, signal?: AbortSignal) =>
    json<Activity[]>(`/api/activity${query({ since, limit: limit || undefined })}`, { signal }),
}

/**
 * The websocket address for a same-origin path.
 *
 * The scheme has to follow the page's: a daemon behind an https proxy serves
 * this page over TLS, and a `ws://` socket from it is blocked as mixed content
 * with nothing in the console but a security error.
 */
export function socketURL(path: string, params?: Record<string, number | string | undefined>): string {
  const url = new URL(path + (params ? query(params) : ''), window.location.href)
  url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
  return url.toString()
}
