import { useState } from 'react'
import { api } from '@/lib/api'
import { ago } from '@/lib/format'
import { format, navigate } from '@/lib/route'
import type { Run, Ticket, TicketAttachment, TicketStatus } from '@/lib/wire'
import { currentProject, explain, refresh, setBanner, useApp } from '@/state/app'
import { blocks, personMoves, waitsFor } from '@/state/tickets'
import { Back } from '@/ui/Back'
import { EmptyState } from '@/ui/EmptyState'
import { Markdown } from '@/ui/Markdown'
import { SegmentedControl } from '@/ui/SegmentedControl'
import { INPUT, NewTicketDialog, TicketStatusLabel } from './Tickets'

const MOVE_LABEL: Record<TicketStatus, string> = {
  open: 'Back to open',
  ready: 'Mark ready',
  done: 'Mark done',
  closed: 'Close',
  planning: '',
  review: '',
  running: '',
  blocked: '',
}

export const BUTTON =
  'h-6.5 rounded-md border border-line px-2.5 text-[0.78125rem] text-fg-muted hover:border-line-strong hover:text-fg'

const NEXT_STEP =
  'mb-3 rounded-r-[0.4375rem] border border-l-2 border-line border-l-attention bg-bg px-3 py-2.5'

// The raster types the daemon serves inline (api_tickets.go inlineRasterTypes);
// anything else is offered as a download, so it is drawn as a link.
const INLINE_RASTER = ['image/png', 'image/jpeg', 'image/gif', 'image/webp']

/**
 * The ticket's saved files, beside the description. The URL is built from the
 * current project and this ticket's own id, so an attachment can only ever be
 * fetched from the ticket that holds it - never from a name or a path in the
 * body.
 */
function Attachments({ project, ticket }: { project: string; ticket: Ticket }) {
  const files = ticket.attachments ?? []
  if (files.length === 0) return null
  const url = (a: TicketAttachment) =>
    `/api/projects/${encodeURIComponent(project)}/tickets/${encodeURIComponent(ticket.id)}/attachments/${encodeURIComponent(a.id)}`
  return (
    <div role="group" aria-label="Attachments" className="mt-2.5 flex flex-wrap gap-2.5">
      {files.map((a) =>
        INLINE_RASTER.includes(a.mediaType) ? (
          <a key={a.id} href={url(a)} className="flex max-w-[16rem] flex-col gap-1" download={a.name}>
            <img
              src={url(a)}
              alt={a.name}
              className="max-h-40 rounded-md border border-line object-contain"
            />
            <span className="truncate text-[0.75rem] text-fg-subtle">{a.name}</span>
          </a>
        ) : (
          <a
            key={a.id}
            href={url(a)}
            download={a.name}
            className="self-start rounded-md border border-line px-2.5 py-1 text-[0.78125rem] text-fg-muted hover:border-line-strong hover:text-fg"
          >
            {a.name}
          </a>
        ),
      )}
    </div>
  )
}

function Blocked({
  ticket,
  kids,
  canRetry,
  live,
  waits,
}: {
  ticket: Ticket
  kids: Ticket[]
  canRetry: boolean
  live: boolean
  waits: string[]
}) {
  const reason = [...ticket.comments].reverse().find((c) => c.by === 'aigem')
  const hasSteps = !!reason?.text.includes('**To unblock:**')
  const waitingOnChild = kids.length > 0
  const heading = waitingOnChild
    ? 'No action on this ticket'
    : waits.length > 0
      ? 'Wait for prerequisites before retrying'
      : canRetry || hasSteps
        ? 'What you need to do'
        : 'No ticket action until the blocker is resolved'
  const resume = ticket.mergePending ? (
    <>
      Use <strong>Retry merge</strong>.
    </>
  ) : live ? (
    <>
      Reply in the run on the <strong>Runs</strong> tab to continue where it stopped, or write in{' '}
      <strong>Discussion</strong> and use <strong>Mark ready</strong> and <strong>Run</strong> to start a fresh run.
    </>
  ) : (
    <>
      Write your answer in <strong>Discussion</strong> if it needs one, then use <strong>Mark ready</strong> and{' '}
      <strong>Run</strong>.
    </>
  )
  return (
    <div
      role="note"
      aria-label="Why it is blocked"
      className={NEXT_STEP}
    >
      <div className="text-[0.6875rem] tracking-[.07em] text-fg-subtle uppercase">Next step</div>
      <h2 className="m-0 mt-0.5 text-[0.875rem] font-semibold text-fg">{heading}</h2>
      {waitingOnChild ? (
        <>
          <p className="m-0 mt-1 text-fg-muted">
            Check the blocked subtickets for what needs to happen next. A closed subticket was not done: open it
            again, or delete it if its work is not needed.
          </p>
          <div className="mt-2.5 border-t border-line pt-2">
            <div className="text-[0.75rem] font-medium text-attention">Blocked or closed subtickets</div>
            {kids.map((k) => (
              <button
                key={k.id}
                type="button"
                onClick={() => navigate({ screen: 'task', id: k.id })}
                className="mt-1 flex w-full gap-2.5 text-left hover:underline"
              >
                <span className="font-mono text-[0.75rem] text-fg-subtle">{k.id}</span>
                <span className="truncate">{k.title}</span>
              </button>
            ))}
          </div>
        </>
      ) : reason && hasSteps ? (
        <div className="mt-1">
          <Markdown source={reason.text} />
          {canRetry && <p className="m-0 mt-1 text-fg-muted">When done: {resume}</p>}
        </div>
      ) : (
        <>
          {canRetry && (
            <ol className="m-0 mt-1 list-decimal pl-5 text-fg-muted">
              {reason && <li>Read the blocker details below.</li>}
              <li>Fix the problem, or decide what should happen.</li>
              <li>{resume}</li>
            </ol>
          )}
          {reason ? (
            <details open={!canRetry} className="mt-2.5 border-t border-line pt-2">
              <summary className="cursor-pointer text-[0.75rem] font-medium text-attention">Blocker details</summary>
              <div className="mt-1.5">
                <Markdown source={reason.text} />
              </div>
            </details>
          ) : (
            <p className="m-0 mt-2.5 border-t border-line pt-2 text-fg-subtle">No reason was recorded.</p>
          )}
        </>
      )}
    </div>
  )
}

export function Task({ id = '' }: { id?: string }) {
  const { project, tickets, runs, loaded, name } = useApp((s) => ({
    project: s.project,
    tickets: s.tickets,
    runs: s.runs,
    loaded: s.ticketsLoaded,
    name: currentProject(s)?.name ?? '',
  }))
  const t = tickets.find((x) => x.id === id)
  const [tab, setTab] = useState<'overview' | 'discussion' | 'runs'>('overview')
  const [error, setError] = useState('')
  const [adding, setAdding] = useState(false)
  const [busy, setBusy] = useState(false)
  const [asking, setAsking] = useState<'' | 'reject' | 'revise'>('')

  if (!project) return <EmptyState title="Tasks need a project." detail="Choose a project in the sidebar." />
  if (!t && !loaded) return <p className="m-0 px-4.5 py-3.5 text-fg-subtle">Loading tickets…</p>
  if (!t) {
    return (
      <EmptyState
        title="No such ticket."
        detail={`${id} is not a ticket of ${name}.`}
        action={{ label: 'Back to tickets', onClick: () => navigate({ screen: 'tickets' }) }}
      />
    )
  }

  const parent = tickets.find((x) => x.id === t.parent)
  const draft = parent?.status === 'planning' || parent?.status === 'review'
  const kids = tickets.filter((x) => x.parent === t.id)
  const isParent = kids.length > 0
  const waits = waitsFor(t, tickets)

  const change = async (patch: { status?: TicketStatus; dependsOn?: string[]; autoApprove?: boolean }) => {
    setError('')
    try {
      await api.updateTicket(project, t.id, patch)
      await refresh.tickets()
    } catch (err) {
      setError(explain(err))
    }
  }

  const act = async (call: () => Promise<unknown>) => {
    if (busy) return
    setBusy(true)
    setError('')
    try {
      await call()
      await Promise.all([refresh.tickets(), refresh.runs()])
    } catch (err) {
      setError(explain(err))
    } finally {
      setBusy(false)
    }
  }
  const lastRun = t.runs[t.runs.length - 1]
  const lastLive = runs.some((r) => r.id === lastRun && r.live)

  return (
    <>
      {/* One DOM, two shapes. Below lg the whole ticket - header, tabs, content,
       * metadata - is one full-width column in one vertical scroller, so the
       * description gets the phone's width and even a tall header scrolls away;
       * the panes keep their natural height and are never shrunk to fit. From lg
       * up the same nodes form the desktop layout: a fixed header over two
       * independently scrolling panes with the metadata in a left-divided side
       * column. The nodes are the same throughout, so every control is drawn
       * exactly once and the tab order follows the reading order on phones. */}
      <div className="flex min-h-0 flex-1 flex-col overflow-y-auto lg:overflow-hidden">
        <div className="flex-none border-b border-line px-4.5 pt-3.5 pb-3">
          <div className="flex flex-wrap items-center gap-2.5">
            <Back
              label={t.parent || 'Tickets'}
              to={t.parent ? { screen: 'task', id: t.parent } : { screen: 'tickets' }}
            />
            <span className="font-mono text-[0.8125rem] text-fg-subtle">{t.id}</span>
            <h1 className="m-0 min-w-0 break-words text-[1rem] font-semibold">{t.title}</h1>
            <span className="inline-flex items-center gap-1.5 rounded-md border border-line bg-bg px-2 py-0.5 text-[0.75rem]">
              <span className="text-fg-subtle">Status:</span>
              <TicketStatusLabel ticket={t} />
            </span>
            {waits.length > 0 && (
              <span className="text-[0.75rem] text-attention">⧗ waits for {waits.join(', ')}</span>
            )}
            <div role="group" aria-label="Ticket actions" className="ml-auto flex flex-wrap gap-1.5">
              {!t.parent && !isParent && t.status === 'open' && (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => void act(() => api.planTicket(project, t.id))}
                  className={BUTTON}
                >
                  Plan
                </button>
              )}
              {t.runnable && (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => void act(() => api.runTicket(project, t.id))}
                  className={BUTTON}
                >
                  Run
                </button>
              )}
              {lastRun && lastLive && (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => void act(() => api.stopRun(lastRun))}
                  className={BUTTON}
                >
                  Stop
                </button>
              )}
              {t.status === 'review' && (
                <>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void act(() => api.approveTicket(project, t.id))}
                    className={BUTTON}
                  >
                    Approve
                  </button>
                  {(['reject', 'revise'] as const).map((k) => (
                    <button
                      key={k}
                      type="button"
                      aria-expanded={asking === k}
                      onClick={() => setAsking(asking === k ? '' : k)}
                      className={BUTTON}
                    >
                      {k === 'reject' ? 'Reject' : 'Revise'}
                    </button>
                  ))}
                </>
              )}
              {!isParent && t.status === 'blocked' && t.mergePending && (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => void act(() => api.mergeTicket(project, t.id))}
                  className={BUTTON}
                >
                  Retry merge
                </button>
              )}
              {!isParent &&
                !draft &&
                personMoves(t.status).map((to) => (
                  <button key={to} type="button" onClick={() => void change({ status: to })} className={BUTTON}>
                    {MOVE_LABEL[to]}
                  </button>
                ))}
            </div>
          </div>
          <div className="mt-1.5 font-mono text-[0.71875rem] text-fg-subtle">
            {t.repo || name} · created by {t.by || 'you'}
            {t.created && ` · created ${ago(t.created)}`}
            {t.updated && ` · updated ${ago(t.updated)}`}
          </div>
          {error && (
            <p role="alert" className="m-0 mt-1.5 text-[0.78125rem] text-attention">
              {error}
            </p>
          )}
          {asking && t.status === 'review' && (
            <PlanAnswer
              key={asking}
              kind={asking}
              busy={busy}
              onCancel={() => setAsking('')}
              onSend={(text) =>
                void act(async () => {
                  await (asking === 'reject'
                    ? api.rejectTicket(project, t.id, text)
                    : api.reviseTicket(project, t.id, text))
                  setAsking('')
                })
              }
            />
          )}
        </div>

        <div className="flex flex-col lg:min-h-0 lg:flex-1 lg:flex-row">
          <div className="flex min-w-0 flex-col px-4.5 py-2.5 *:flex-none lg:flex-1 lg:overflow-y-auto">
            {t.status === 'blocked' && (
              <Blocked
                ticket={t}
                kids={tickets.filter((k) => k.parent === t.id && (k.status === 'blocked' || k.status === 'closed'))}
                waits={waits}
                live={lastLive}
                canRetry={!isParent && (!draft || !!t.mergePending)}
              />
            )}
            {t.status === 'review' && (
              <section
                aria-label="Next step"
                className={NEXT_STEP}
              >
                <div className="text-[0.6875rem] tracking-[.07em] text-fg-subtle uppercase">Next step</div>
                <h2 className="m-0 mt-0.5 text-[0.875rem] font-semibold text-fg">Your review is needed</h2>
                <p className="m-0 mt-1 text-fg-muted">Review the proposed subtickets, then approve, request changes, or reject the plan.</p>
              </section>
            )}
            <SegmentedControl
              label="What to show"
              value={tab}
              onChange={setTab}
              segments={[
                { value: 'overview', label: 'Overview' },
                { value: 'discussion', label: `Discussion ${t.comments.length}` },
                { value: 'runs', label: `Runs ${t.runs.length}` },
              ]}
            />
            {tab === 'overview' && (
              <div className="mt-3">
                {t.body ? <Markdown source={t.body} /> : (t.attachments?.length ?? 0) === 0 && (
                  <p className="text-fg-subtle">No description.</p>
                )}
                <Attachments project={project} ticket={t} />
                {!t.parent && (
                  <div className="mt-4">
                    <div className="mb-1.5 flex items-center gap-2">
                      <span className="text-[0.6875rem] tracking-[.07em] text-fg-subtle uppercase">Subtickets</span>
                      {isParent && (
                        <span className="text-[0.75rem] text-fg-subtle">
                          {t.progress?.done ?? 0}/{t.progress?.total ?? kids.length} done
                        </span>
                      )}
                      {t.status !== 'planning' && (
                        <button type="button" onClick={() => setAdding(true)} className={`ml-auto ${BUTTON}`}>
                          Add subticket
                        </button>
                      )}
                    </div>
                    {kids.map((k) => (
                      <button
                        key={k.id}
                        type="button"
                        onClick={() => navigate({ screen: 'task', id: k.id })}
                        className="flex w-full items-center gap-2.5 border-b border-line py-1.5 text-left hover:bg-s0"
                      >
                        <span className="font-mono text-[0.75rem] text-fg-subtle">{k.id}</span>
                        <span className="flex-1 truncate">{k.title}</span>
                        {(t.status === 'planning' || t.status === 'review') && (
                          <span className="rounded-[0.1875rem] border border-line-strong px-1 text-[0.6875rem] text-fg-subtle">
                            Draft
                          </span>
                        )}
                        <TicketStatusLabel ticket={k} />
                      </button>
                    ))}
                  </div>
                )}
              </div>
            )}
            {tab === 'discussion' && <Discussion project={project} ticket={t} />}
            {tab === 'runs' && <TicketRuns ids={t.runs} />}
          </div>

          <aside className="border-t border-line bg-shell px-3.5 py-3 text-[0.75rem] lg:flex-none lg:overflow-y-auto lg:border-t-0 lg:border-l lg:w-[var(--panel)]">
            {t.parent && (
              <Section title="Parent">
                <TicketLink id={t.parent} all={tickets} />
                {parent?.progress && (
                  <div className="mt-0.5 text-fg-subtle">
                    {parent.progress.done} of {parent.progress.total} done
                  </div>
                )}
              </Section>
            )}
            {isParent && (
              <Section title="Progress">
                {t.progress?.done ?? 0} of {t.progress?.total ?? kids.length} done
              </Section>
            )}
            <Section title="Prerequisites">
              {t.dependsOn.map((d) => (
                <div key={d} className="flex items-center gap-2 py-0.5">
                  <TicketLink id={d} all={tickets} prerequisite />
                  <button
                    type="button"
                    aria-label={`Stop waiting for ${d}`}
                    title="Remove dependency"
                    onClick={() => void change({ dependsOn: t.dependsOn.filter((x) => x !== d) })}
                    className="ml-auto text-fg-subtle hover:text-danger"
                  >
                    ×
                  </button>
                </div>
              ))}
              <label className="mt-1 flex flex-col gap-1 text-fg-subtle">
                Add dependency
                <select
                  value=""
                  onChange={(e) => e.target.value && void change({ dependsOn: [...t.dependsOn, e.target.value] })}
                  className="w-full min-w-0 rounded-md border border-line bg-bg px-1.5 py-0.5 text-fg"
                >
                  <option value="">choose a ticket…</option>
                  {tickets
                    .filter(
                      (x) =>
                        x.id !== t.id &&
                        x.id !== t.parent &&
                        x.parent !== t.id &&
                        x.status !== 'done' &&
                        !t.dependsOn.includes(x.id),
                    )
                    .map((x) => (
                      <option key={x.id} value={x.id}>
                        {x.id} {x.title}
                      </option>
                    ))}
                </select>
              </label>
            </Section>
            <Section title="Blocks">
              {blocks(t, tickets).map((b) => (
                <div key={b.id} className="py-0.5">
                  <TicketLink id={b.id} all={tickets} />
                </div>
              ))}
            </Section>
            <Section title="Automation">
              <label className="flex items-start gap-2 text-fg-muted">
                <input
                  type="checkbox"
                  checked={!!t.autoApprove}
                  disabled={busy || !t.autoPlan}
                  onChange={(e) => void change({ autoApprove: e.target.checked })}
                  className="mt-0.5"
                />
                <span>
                  Auto-approve
                  <span className="block text-[0.6875rem] text-fg-subtle">
                    {t.autoPlan
                      ? 'An approved plan sends its subtickets to execution.'
                      : 'Needs auto-plan, which this ticket does not have.'}
                  </span>
                </span>
              </label>
            </Section>
            <Section title="Repository">{t.repo || name}</Section>
          </aside>
        </div>
      </div>
      {adding && (
        <NewTicketDialog project={project} tickets={tickets} parent={t.id} onClose={() => setAdding(false)} />
      )}
    </>
  )
}

function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <div className="mb-3">
      <div className="mb-1 text-[0.65625rem] tracking-[.06em] text-fg-subtle uppercase">{title}</div>
      {children}
    </div>
  )
}

function TicketLink({ id, all, prerequisite = false }: { id: string; all: Ticket[]; prerequisite?: boolean }) {
  const t = all.find((x) => x.id === id)
  return (
    <span className="inline-flex items-center gap-1.5">
      <a
        href={format({ screen: 'task', id })}
        onClick={(e) => {
          e.preventDefault()
          navigate({ screen: 'task', id })
        }}
        className="rounded-[0.1875rem] border border-line-strong px-1 font-mono text-[0.6875rem] text-fg-muted"
      >
        {id}
      </a>
      {prerequisite && t?.status === 'done' ? (
        <span className="text-fg-subtle">Done · not blocking</span>
      ) : t && (
        <TicketStatusLabel ticket={t} />
      )}
    </span>
  )
}

function runState(r?: Run): string {
  if (!r) return 'deleted'
  if (r.running) return 'running'
  return r.live ? 'live' : r.status
}

function TicketRuns({ ids }: { ids: string[] }) {
  const runs = useApp((s) => s.runs)
  if (ids.length === 0) return <p className="mt-3 text-fg-subtle">No runs yet. Run starts one on a runnable ticket.</p>
  return (
    <ul aria-label="Runs" className="m-0 mt-3 list-none p-0">
      {[...ids].reverse().map((id) => {
        const r = runs.find((x) => x.id === id)
        return (
          <li key={id} className="flex items-center gap-2.5 border-b border-line py-1.5">
            <a
              href={format({ screen: 'run', id })}
              onClick={(e) => {
                e.preventDefault()
                navigate({ screen: 'run', id })
              }}
              className="font-mono text-[0.75rem] text-fg-muted hover:text-fg"
            >
              {id}
            </a>
            <span className="flex-1 truncate">{r?.title ?? ''}</span>
            <span className="font-mono text-[0.71875rem] text-fg-subtle">{runState(r)}</span>
          </li>
        )
      })}
    </ul>
  )
}

function Discussion({ project, ticket }: { project: string; ticket: Ticket }) {
  const [text, setText] = useState('')
  const [busy, setBusy] = useState(false)
  const send = async () => {
    if (!text.trim() || busy) return
    setBusy(true)
    try {
      await api.commentTicket(project, ticket.id, text)
      setText('')
      await refresh.tickets()
    } catch (err) {
      setBanner(explain(err))
    } finally {
      setBusy(false)
    }
  }
  return (
    <div className="mt-3">
      {ticket.comments.map((c, i) => (
        <div key={i} className="border-b border-line py-2">
          <div
            className="font-mono text-[0.6875rem]"
            style={{ color: c.by === 'you' ? 'var(--primary)' : 'var(--agent)' }}
          >
            {c.by}
          </div>
          <Markdown source={c.text} />
        </div>
      ))}
      <div className="mt-2 flex gap-2">
        <textarea
          aria-label="Comment"
          value={text}
          onChange={(e) => setText(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) void send()
          }}
          rows={3}
          placeholder="Write a comment… ⌘↵ to send"
          className={`flex-1 ${INPUT}`}
        />
        <button type="button" onClick={() => void send()} disabled={!text.trim() || busy} className={BUTTON}>
          Send comment
        </button>
      </div>
    </div>
  )
}

function PlanAnswer({
  kind,
  busy,
  onSend,
  onCancel,
}: {
  kind: 'reject' | 'revise'
  busy: boolean
  onSend: (text: string) => void
  onCancel: () => void
}) {
  const [text, setText] = useState('')
  const send = () => {
    if (text.trim() && !busy) onSend(text)
  }
  return (
    <div className="mt-2 flex gap-2">
      <textarea
        aria-label={kind === 'reject' ? 'Reason' : 'Feedback'}
        value={text}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) send()
          if (e.key === 'Escape') onCancel()
        }}
        rows={2}
        placeholder={
          kind === 'reject' ? 'Why is this plan wrong? ⌘↵ to send' : 'What should the planner change? ⌘↵ to send'
        }
        className={`flex-1 ${INPUT}`}
      />
      <div className="flex flex-col gap-1.5">
        <button type="button" disabled={!text.trim() || busy} onClick={send} className={BUTTON}>
          {kind === 'reject' ? 'Reject plan' : 'Send feedback'}
        </button>
        <button type="button" onClick={onCancel} className={BUTTON}>
          Cancel
        </button>
      </div>
    </div>
  )
}
