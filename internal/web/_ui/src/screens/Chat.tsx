import { useMemo, useRef, useState } from 'react'
import { ago, percent } from '@/lib/format'
import { readImage, WIRE_LIMIT } from '@/lib/image'
import type { Attachment } from '@/lib/image'
import { navigate } from '@/lib/route'
import { displayPath } from '@/lib/text'
import { runStatus } from '@/lib/wire'
import type { Decision, Run, RunOp } from '@/lib/wire'
import { explain, inProject, setActiveRun, setBanner, useApp } from '@/state/app'
import { slash } from '@/state/slash'
import { tabLabel } from '@/hooks/useRunEvents'

import { usePublishInspector } from '@/state/inspector'
import { liveStatus, planRows } from '@/state/run'
import type { RunView } from '@/state/run'
import type { RunSocketState } from '@/lib/socket'
import { Back } from '@/ui/Back'
import { EmptyState } from '@/ui/EmptyState'
import { FilterInput } from '@/ui/FilterInput'
import { EventStream } from '@/ui/EventStream'
import { StatusChip } from '@/ui/StatusChip'
import { ApprovalCard } from './ApprovalCard'
import { BlobDialog } from './BlobDialog'

type Props = {
  run: RunView
  runId: string
  state: RunSocketState
  /** Why the stream ended, when the socket could say. */
  reason: string
  send: (op: RunOp) => boolean
  /** The run the address bar names; a phone shows the list without one. */
  selected?: string
  onNew: () => void
  onRemove: (id: string) => void
  onPause: (id: string) => void
  onResume: (id: string) => void
  /** The row a pause, resume or delete is in flight for, if any. */
  mutating: string
}

/**
 * The conversation, with the list of them beside it.
 *
 * A "session" here and a "run" are the same thing: one conversation, one
 * journal, one approval queue. The canvas draws them as two screens because in
 * a later phase a run is a ticket's autonomous execution and a session is the
 * one a person steers; in phase one only the second exists, and this is it.
 */
export function Chat({ run, runId, state, reason, send, selected, onNew, onRemove, onPause, onResume, mutating }: Props) {
  const { runs, models, pendingCommand, opening, phone, project, hasProjects } = useApp((s) => ({
    runs: s.runs,
    phone: s.phone,
    // Only the ones that can actually be opened: offering a model with no
    // credential is offering a switch that comes back refused.
    models: s.models.filter((m) => !m.needsAuth || m.authenticated),
    pendingCommand: s.pendingCommand,
    opening: s.opening,
    project: s.project,
    hasProjects: s.meta?.features.projects === true,
  }))
  const record = runs.find((r) => r.id === runId)
  const showList = !phone || !selected
  const showDetail = !phone || !!selected

  // The composer's own text. Kept here rather than in the application store,
  // which the shell subscribes to whole: a store that moved on every keystroke
  // would re-render the shell, the palette and the transcript per character.
  //
  // A command chosen in the palette has to land in a composer that is already
  // mounted - the ordinary case - and in one that mounts afterwards, which is
  // what choosing it from the models screen does. The first is the adjustment
  // below, during render so the text is never painted a frame late; the second
  // is the initial value.
  const [text, setText] = useState(pendingCommand.text)
  const [adopted, setAdopted] = useState(pendingCommand.nth)
  if (pendingCommand.nth !== adopted) {
    setAdopted(pendingCommand.nth)
    setText(pendingCommand.text)
  }
  const [images, setImages] = useState<Attachment[]>([])
  const picker = useRef<HTMLInputElement>(null)

  const attach = async (files: Iterable<File>) => {
    for (const file of files) {
      try {
        const image = await readImage(file)
        setImages((current) => [...current, image])
      } catch (err) {
        setBanner(explain(err))
      }
    }
  }

  const [blob, setBlob] = useState<{ seq: number; bash: boolean } | null>(null)
  const [filter, setFilter] = useState('')
  const [all, setAll] = useState(false)
  const scoped = all || !hasProjects ? runs : inProject(runs, project)
  const needle = filter.trim().toLowerCase()
  const shown = (
    needle ? scoped.filter((r) => `${r.title ?? ''} ${r.id} ${r.mode}`.toLowerCase().includes(needle)) : scoped
  )
    .slice()
    .reverse()

  const rows = run.rows
  const pending = run.pending[0]

  const panel = useMemo(() => {
    if (!record) return null
    return {
      kind: 'session',
      id: record.id,
      title: run.title || record.title || 'Untitled session',
      status: liveStatus(record, run),
      fields: [
        { key: 'model', value: run.model || record.model || '—' },
        { key: 'mode', value: record.mode },
        { key: 'root', value: record.root ?? '—' },
        {
          key: 'journal',
          value: run.sessionId || record.sessionId || 'not yet written',
        },
        { key: 'events', value: String(run.seq) },
        { key: 'updated', value: ago(record.updated) },
      ],
      progress: run.ctxSize ? { used: run.contextTokens, total: run.ctxSize } : undefined,
      plan: planRows(run.todos),
      listTitle: run.files.length > 0 ? 'Files touched' : undefined,
      list: run.files.map((f) => ({
        icon: f.created ? '+' : '~',
        color: f.created ? 'var(--added)' : 'var(--modified)',
        text: displayPath(f.path, record.root),
      })),
      actions: [
        {
          label: 'Open run',
          onClick: () => navigate({ screen: 'run', id: record.id }),
        },
      ],
    }
  }, [record, run])
  usePublishInspector(panel)

  // The composer is cleared only once the socket has actually taken the
  // message. `send` drops an operation while the socket is down - queueing one
  // would replay it into a conversation the person has since left - and a
  // composer that emptied anyway would be destroying what they typed.
  const submit = () => {
    const value = text.trim()
    if (!value && images.length === 0) return
    let sent: boolean
    if (value.startsWith('/')) {
      sent = slash(value, runId, send)
    } else {
      const wire = value.length + images.reduce((n, im) => n + im.data.length, 0)
      if (wire > WIRE_LIMIT) {
        setBanner('This message is too large to send - remove an attachment.')
        return
      }
      sent = send({
        op: 'submit',
        text: value,
        ...(images.length > 0
          ? { images: images.map(({ media_type, data }) => ({ media_type, data })) }
          : {}),
      })
    }
    if (sent) {
      setText('')
      setImages([])
    }
  }

  // Labelled with the tab, not with "browser": the point of saying who decided
  // is that the other clients can tell, and every browser tab saying the same
  // word tells them nothing.
  const decide = (id: string, decision: Decision) =>
    send({ op: 'resolve', id, decision, label: tabLabel() })

  return (
    <div className="flex min-h-0 flex-1">
      {showList && (
        <div
          className={`flex flex-none flex-col overflow-hidden border-r border-line ${phone ? 'w-full' : 'w-59.5'}`}
        >
          <div className="flex flex-none items-center gap-2 border-b border-line py-2.75 pr-2.5 pl-3">
            <h2 className="m-0 text-[0.6875rem] font-semibold tracking-[.07em] text-fg-subtle uppercase">
              Sessions
            </h2>
            <span className="font-mono text-[0.6875rem] text-fg-subtle">{scoped.length}</span>
            {hasProjects && (
              <button
                type="button"
                aria-pressed={all}
                aria-label="All projects"
                title="Show sessions from every project"
                onClick={() => setAll(!all)}
                className={`h-5 rounded-[0.3125rem] border px-1.75 text-[0.71875rem] ${
                  all ? 'border-primary text-fg' : 'border-line text-fg-muted'
                } hover:border-line-strong hover:text-fg`}
              >
                All
              </button>
            )}
            <button
              type="button"
              onClick={onNew}
              disabled={opening}
              title="New session"
              className="ml-auto h-5 rounded-[0.3125rem] border border-line px-1.75 text-[0.71875rem] text-fg-muted enabled:hover:border-line-strong enabled:hover:text-fg disabled:opacity-50"
            >
              New
            </button>
          </div>
          <div className="flex-none border-b border-line px-2 py-1.5">
            <FilterInput
              value={filter}
              onChange={setFilter}
              label="Filter sessions"
              className="w-full"
            />
          </div>
          {/* A list of links and not a listbox: each row carries a second control
            - the delete button - and an option is a leaf in the accessibility
            tree, so a button inside one is unreachable from the keyboard. */}
          <div className="flex-1 overflow-y-auto py-1">
            <ul aria-label="Sessions" className="m-0 list-none p-0">
              {shown.map((r) => (
                <SessionRow
                  key={r.id}
                  run={r}
                  active={r.id === runId}
                  busy={mutating === r.id}
                  // Both: the address bar so the conversation can be linked to,
                  // and the store so it survives a move to a screen that names no
                  // run of its own.
                  onOpen={() => {
                    setActiveRun(r.id)
                    navigate({ screen: 'chat', id: r.id })
                  }}
                  onRemove={() => onRemove(r.id)}
                  onPause={() => onPause(r.id)}
                  onResume={() => onResume(r.id)}
                />
              ))}
            </ul>
            {scoped.length === 0 && (
              <EmptyState inline title={all ? 'No sessions yet.' : 'No sessions in this project yet.'} />
            )}
            {scoped.length > 0 && shown.length === 0 && (
              <EmptyState inline title="Nothing matches that filter." />
            )}
          </div>
        </div>
      )}

      {showDetail && (
        <div className="flex min-w-0 flex-1 flex-col overflow-hidden">
          {!record ? (
            <EmptyState
              title="No session yet."
              detail="Start one to drive an agent step by step."
              action={{
                label: opening ? 'Starting…' : 'New session',
                onClick: onNew,
                busy: opening,
              }}
            />
          ) : (
            <>
              <div className="flex-none border-b border-line px-4.5 pt-3.5 pb-2.75">
                <div className="flex flex-wrap items-center gap-2.5">
                  {phone && <Back label="Sessions" to={{ screen: 'chat' }} />}
                  <h1 className="m-0 text-[1rem] font-semibold tracking-[-0.015em]">
                    {run.title || record.title || 'Untitled session'}
                  </h1>
                  <StatusChip status={liveStatus(record, run)} />
                  {/* The presence event exists for exactly this: an approval
                    blocks the turn, and knowing whether anyone else is here is
                    the difference between "thinking" and "waiting for somebody
                    who walked away". */}
                  {run.clients.length > 1 && (
                    <span
                      className="font-mono text-[0.71875rem] text-fg-subtle"
                      title={run.clients.map((c) => c.label || c.kind || c.id).join(', ')}
                    >
                      {run.clients.length} watching
                    </span>
                  )}
                  {/* Mounted always, with only the sentence appearing: a live
                    region inserted together with its text is announced by
                    nothing. */}
                  <span
                    className="font-mono text-[0.71875rem] text-warning"
                    role="status"
                    aria-live="polite"
                    aria-label="Stream"
                  >
                    {state === 'open'
                      ? ''
                      : state === 'gone'
                        ? reason || 'stream ended'
                        : 'reconnecting'}
                  </span>
                  <div className="ml-auto flex flex-none gap-1.5">
                    <button
                      type="button"
                      // Nothing is read back: the daemon announces the changed
                      // record, and this tab applies it like any other. Asking
                      // over HTTP as well would be racing the socket this line
                      // just wrote to - the request can be answered before the
                      // operation is applied, and the answer would then arrive
                      // after the announcement and undo it.
                      onClick={() => send({ op: 'step_mode', on: !record.step })}
                      title="Pause before each tool call"
                      className="h-6.5 rounded-md border px-2.5 text-[0.78125rem] whitespace-nowrap"
                      style={{
                        background: record.step ? 'var(--s0)' : 'transparent',
                        borderColor: record.step ? 'var(--primary)' : 'var(--border)',
                        color: record.step ? 'var(--fg)' : 'var(--fg-muted)',
                      }}
                      aria-pressed={record.step === true}
                    >
                      Step mode
                    </button>
                    {run.running && (
                      <button
                        type="button"
                        onClick={() => send({ op: 'interrupt' })}
                        className="h-6.5 rounded-md border border-line px-2.5 text-[0.78125rem] whitespace-nowrap text-fg-muted hover:border-line-strong hover:text-fg"
                      >
                        Interrupt
                      </button>
                    )}
                    <button
                      type="button"
                      onClick={() => navigate({ screen: 'run', id: record.id })}
                      className="h-6.5 rounded-md border border-line px-2.5 text-[0.78125rem] whitespace-nowrap text-fg-muted hover:border-line-strong hover:text-fg"
                    >
                      Open run
                    </button>
                  </div>
                </div>
                {/* Every value here is something the daemon chose, and two of
                  them - a model reference and a working directory - are as long
                  as the machine makes them. Each cell is clipped on its own so
                  one long path cannot push the rest off the row. */}
                <div className="mt-2.25 flex flex-wrap gap-x-4 gap-y-1.5 font-mono text-[0.71875rem] text-fg-subtle">
                  <label className="flex min-w-0 items-baseline gap-1 whitespace-nowrap">
                    model
                    <select
                      value={run.model || record.model || ''}
                      disabled={run.running || state !== 'open'}
                      aria-label="Model for this conversation"
                      onChange={(e) => send({ op: 'switch_model', ref: e.target.value })}
                      className="min-w-0 max-w-[28ch] truncate border-none bg-transparent font-mono text-[0.71875rem] text-fg-muted outline-none"
                    >
                      {/* The run's own model first, because it may be one the
                        registry no longer lists - a model removed from
                        models.json does not end the conversation using it. */}
                      {!models.some((m) => m.ref === (run.model || record.model)) && (
                        <option value={run.model || record.model || ''}>
                          {run.model || record.model || '—'}
                        </option>
                      )}
                      {models.map((m) => (
                        <option key={m.ref} value={m.ref}>
                          {m.ref}
                        </option>
                      ))}
                    </select>
                  </label>
                  <Meta label="root" value={record.root ?? '—'} />
                  <Meta label="mode" value={record.mode} />
                  <Meta
                    label="context"
                    value={run.ctxSize ? `${percent(run.contextTokens, run.ctxSize)}%` : '—'}
                  />
                </div>
              </div>

              {rows.length === 0 ? (
                <div className="flex-1 overflow-y-auto px-4.5">
                  <div className="max-w-[84ch] py-6">
                    <div className="text-[0.875rem] text-fg-muted">Nothing said yet.</div>
                    <div className="mt-1 max-w-[56ch] text-[0.8125rem] text-pretty text-fg-subtle">
                      Describe what the agent should do. With step mode on it will stop before every
                      tool call and wait for you.
                    </div>
                  </div>
                </div>
              ) : (
                <EventStream
                  rows={rows}
                  label="Transcript"
                  live={null}
                  onOpenBlob={(seq, bash) => setBlob({ seq, bash })}
                />
              )}

              {/* The region is permanent and only the card inside it appears:
                a live region inserted together with its content is announced by
                nothing, and this is the one moment the agent stops and waits
                for a person. */}
              <div
                role="region"
                aria-live="assertive"
                aria-label="Approval"
                className="max-h-[60dvh] min-h-0 flex-none overflow-y-auto px-4.5"
              >
                {pending && (
                  <div className="max-w-[84ch] pb-2">
                    <ApprovalCard
                      approval={pending.approval}
                      onDecide={(d) => decide(pending.id, d)}
                      disabled={state !== 'open'}
                    />
                  </div>
                )}
              </div>

              <div className="flex-none border-t border-line bg-shell px-4.5 pt-2.5 pb-3">
                <div className="max-w-[84ch]">
                  {images.length > 0 && (
                    <ul aria-label="Attachments" className="m-0 mb-2 flex list-none flex-wrap gap-1.5 p-0">
                      {images.map((im, i) => (
                        <li
                          key={`${im.name}-${i}`}
                          className="flex h-5.5 items-center gap-1.5 rounded-[0.3125rem] border border-line bg-bg px-2 font-mono text-[0.71875rem] text-fg-muted"
                        >
                          <span>{im.name}</span>
                          <span className="text-fg-subtle">{Math.ceil(im.bytes / 1024)}K</span>
                          <button
                            type="button"
                            onClick={() => setImages((list) => list.filter((_, j) => j !== i))}
                            aria-label={`Remove ${im.name}`}
                            className="text-fg-subtle hover:text-fg"
                          >
                            <span aria-hidden="true">×</span>
                          </button>
                        </li>
                      ))}
                    </ul>
                  )}
                  <div className="flex gap-2">
                    <textarea
                      data-composer
                      rows={2}
                      value={text}
                      onChange={(e) => setText(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key !== 'Enter' || !(e.metaKey || e.ctrlKey)) return
                        e.preventDefault()
                        submit()
                      }}
                      onPaste={(e) => {
                        const files = Array.from(e.clipboardData?.files ?? []).filter((f) =>
                          f.type.startsWith('image/'),
                        )
                        if (files.length === 0) return
                        e.preventDefault()
                        void attach(files)
                      }}
                      placeholder="Direct the agent — constraints, corrections, next step. ⌘↵ to send."
                      aria-label="Message"
                      className="min-w-0 flex-1 resize-y rounded-md border border-line bg-bg px-2.5 py-2 text-[0.84375rem] leading-[1.5] outline-none focus:border-primary"
                    />
                    <input
                      ref={picker}
                      type="file"
                      accept="image/*"
                      multiple
                      aria-label="Attach an image"
                      className="hidden"
                      onChange={(e) => {
                        void attach(e.target.files ?? [])
                        e.target.value = ''
                      }}
                    />
                    <button
                      type="button"
                      onClick={() => picker.current?.click()}
                      disabled={state !== 'open'}
                      aria-label="Attach"
                      title="Attach an image"
                      className="flex-none self-stretch rounded-md border border-line px-2.5 text-[0.9375rem] text-fg-muted enabled:hover:border-line-strong enabled:hover:text-fg disabled:opacity-50"
                    >
                      <span aria-hidden="true">⊕</span>
                    </button>
                    <button
                      type="button"
                      onClick={submit}
                      disabled={(!text.trim() && images.length === 0) || state !== 'open'}
                      className="flex-none self-stretch rounded-md border border-primary bg-primary px-3.5 text-[0.8125rem] font-medium text-bg enabled:hover:brightness-110 disabled:opacity-50"
                    >
                      Send
                    </button>
                  </div>
                </div>
              </div>
            </>
          )}
        </div>
      )}
      {blob !== null && runId && (
        <BlobDialog runId={runId} seq={blob.seq} bash={blob.bash} onClose={() => setBlob(null)} />
      )}
    </div>
  )
}

function Meta({ label, value }: { label: string; value: string }) {
  return (
    <span className="flex min-w-0 max-w-full items-baseline gap-1 whitespace-nowrap">
      {label}
      <span title={value} className="min-w-0 overflow-hidden text-ellipsis text-fg-muted">
        {value}
      </span>
    </span>
  )
}

function SessionRow({
  run,
  active,
  busy,
  onOpen,
  onRemove,
  onPause,
  onResume,
}: {
  run: Run
  active: boolean
  /** A pause, resume or delete is in flight for this row: its buttons rest. */
  busy: boolean
  onOpen: () => void
  onRemove: () => void
  onPause: () => void
  onResume: () => void
}) {
  const status = runStatus(run)
  // A paused run is not live but is not finished: it keeps its id and its
  // history, and the daemon will take it back. Everything else that is not
  // live has ended.
  const paused = !run.live && run.status === 'paused'
  const name = run.title || run.id
  const rowButton =
    'grid size-5 flex-none place-items-center rounded-[0.25rem] hover:bg-s0 focus-visible:outline focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-primary disabled:opacity-50'
  return (
    <li
      className={`border-l-2 ${active ? 'border-l-primary bg-s0' : 'border-l-transparent'} hover:bg-s0`}
    >
      <div className="min-w-0 py-1.75 pr-2.5 pl-3">
        <button
          type="button"
          onClick={onOpen}
          aria-current={active ? 'true' : undefined}
          className="block w-full min-w-0 text-left focus-visible:outline focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-primary"
        >
          <span className="flex min-w-0 items-center gap-1.75">
            <StatusChip status={status} compact />
            <span
              className="min-w-0 flex-1 overflow-hidden text-[0.8125rem] text-ellipsis whitespace-nowrap"
              style={{
                color: active ? 'var(--fg)' : 'var(--fg-muted)',
                fontWeight: active ? 500 : 400,
              }}
            >
              {run.title || 'Untitled session'}
            </span>
          </span>
        </button>
        <div className="mt-0.5 flex min-w-0 items-center gap-2 font-mono text-[0.6875rem] text-fg-subtle">
          <div className="flex min-w-0 flex-1 items-center gap-2 overflow-hidden whitespace-nowrap">
            {run.waiting && (
              <span className="flex-none rounded-[0.1875rem] border border-attention px-1 font-mono text-[0.625rem] text-attention">
                wait
              </span>
            )}
            {paused && (
              <span className="flex-none rounded-[0.1875rem] border border-line-strong px-1 font-mono text-[0.625rem] text-fg-subtle">
                paused
              </span>
            )}
            {!run.live && !paused && (
              <span className="flex-none rounded-[0.1875rem] border border-line-strong px-1 font-mono text-[0.625rem] text-fg-subtle">
                closed
              </span>
            )}
            <span className="min-w-0 truncate">{run.mode}</span>
            <span className="flex-none">{ago(run.updated)}</span>
          </div>
          {run.live ? (
            // A live run can only be paused: the daemon refuses to delete one,
            // so the trash shows up only once the pause has been confirmed.
            <button
              type="button"
              onClick={onPause}
              disabled={busy}
              aria-label={`Pause ${name}`}
              title="Pause session"
              className={`${rowButton} text-warning`}
            >
              <svg aria-hidden="true" viewBox="0 0 16 16" className="size-3.5" fill="currentColor">
                <rect x="4" y="3.25" width="2.75" height="9.5" rx="0.75" />
                <rect x="9.25" y="3.25" width="2.75" height="9.5" rx="0.75" />
              </svg>
            </button>
          ) : (
            <>
              {paused && (
                <button
                  type="button"
                  onClick={onResume}
                  disabled={busy}
                  aria-label={`Resume ${name}`}
                  title="Resume session"
                  className={`${rowButton} text-primary`}
                >
                  <svg aria-hidden="true" viewBox="0 0 16 16" className="size-3.5" fill="currentColor">
                    <path d="M5.5 3.5v9l7.5-4.5z" />
                  </svg>
                </button>
              )}
              <button
                type="button"
                onClick={onRemove}
                disabled={busy}
                aria-label={`Delete ${name}`}
                title="Delete session"
                className={`${rowButton} text-danger`}
              >
                <svg
                  aria-hidden="true"
                  viewBox="0 0 16 16"
                  className="size-3.5"
                  fill="none"
                  stroke="currentColor"
                  strokeWidth="1.3"
                >
                  <path d="M2.5 4h11M6 4V2.5h4V4M4 4l.7 9.5h6.6L12 4M6.75 6.5v4.5M9.25 6.5v4.5" />
                </svg>
              </button>
            </>
          )}
        </div>
      </div>
    </li>
  )
}
