import { useEffect, useRef, useState } from 'react'
import { api } from '@/lib/api'
import { bytes as sizeOf } from '@/lib/format'
import { navigate } from '@/lib/route'
import type { ProjectPatch, Repository, Ticket } from '@/lib/wire'
import {
  currentProject,
  explain,
  flash,
  patchNewTicket,
  refresh,
  setBanner,
  useApp,
} from '@/state/app'
import { TICKET_STATUS, treeRows, waitsFor } from '@/state/tickets'
import type { TicketFilter, TicketRow } from '@/state/tickets'
import { DataGrid } from '@/ui/DataGrid'
import type { Column } from '@/ui/DataGrid'
import { EmptyState } from '@/ui/EmptyState'
import { FilterInput } from '@/ui/FilterInput'
import { Modal } from '@/ui/Modal'
import { SegmentedControl } from '@/ui/SegmentedControl'
import { BUTTON } from './Task'

const PRIMARY =
  'h-6.5 rounded-md border border-primary bg-primary px-2.5 text-[0.78125rem] font-medium text-bg hover:brightness-110'

// The daemon's own caps on a ticket's files, mirrored here so a person learns
// about a refusal before the request leaves: at most 8 files, each at most
// 32 MiB. The daemon still has the last word.
export const MAX_FILES = 8
const MAX_FILE_BYTES = 32 << 20

/**
 * A file the draft holds, with the name it will be sent under.
 *
 * A pasted screenshot arrives with no name at all, so one is minted here
 * rather than at send time: the chip has to show something, and the name a
 * person sees is the name the daemon stores.
 */
type Draft = { file: File; name: string }

function named(file: File, nth: number): Draft {
  const name = file.name.trim()
  if (name) return { file, name }
  const kind = file.type ? `.${file.type.split('/', 2)[1]}` : ''
  return { file, name: `pasted-${nth}${kind}` }
}

export function Tickets() {
  const { project, tickets, name, newOpen, slots, paused } = useApp((s) => ({
    project: s.project,
    tickets: s.tickets,
    name: currentProject(s)?.name ?? '',
    newOpen: s.newTicketOpen,
    slots: currentProject(s)?.slots ?? 0,
    paused: currentProject(s)?.paused ?? false,
  }))
  const running = tickets.filter((t) => t.status === 'running' && !t.progress).length
  const [filter, setFilter] = useState<TicketFilter>('active')
  const [needle, setNeedle] = useState('')
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set())

  useEffect(() => {
    if (newOpen && !project) patchNewTicket(false)
  }, [newOpen, project])

  const toggle = (id: string) =>
    setCollapsed((s) => {
      const next = new Set(s)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })

  const columns: Column<TicketRow>[] = [
    {
      key: 'id',
      header: 'Id',
      width: '5.5rem',
      cell: (r) => (
        <span className="flex items-center gap-1 font-mono text-[0.75rem] text-fg-subtle">
          {r.open !== undefined && (
            <button
              type="button"
              aria-label={`${r.open ? 'Collapse' : 'Expand'} ${r.ticket.id}`}
              title={r.open ? 'Collapse' : 'Expand'}
              onKeyDown={(e) => e.stopPropagation()}
              onClick={(e) => {
                e.stopPropagation()
                toggle(r.ticket.id)
              }}
              className="text-fg-subtle hover:text-fg"
            >
              {r.open ? '▾' : '▸'}
            </button>
          )}
          <span className={r.depth ? 'pl-4' : ''}>{r.ticket.id}</span>
        </span>
      ),
    },
    {
      key: 'title',
      header: 'Title',
      width: 'minmax(12rem, 1fr)',
      cell: (r) => <TitleCell row={r} all={tickets} />,
    },
    { key: 'repo', header: 'Repo', width: '7rem', cell: (r) => r.ticket.repo || name },
    { key: 'status', header: 'Status', width: '6.5rem', cell: (r) => <TicketStatusLabel ticket={r.ticket} /> },
  ]

  return (
    <>
      {/* One toolbar, two shapes. Below sm the rows stack: the heading pairs
       * with New ticket, then the tabs, the filter and the dispatch controls
       * take left-aligned rows of their own, the dispatch group wrapping
       * whole items rather than running off the edge. From sm up the tab
       * wrapper dissolves (sm:contents) and New ticket returns to the right,
       * the compact line - the same nodes throughout, so nothing is drawn
       * twice and the tab order follows the reading order on phones. */}
      <div className="flex flex-none flex-wrap items-center gap-2.5 border-b border-line px-4.5 pt-3.5 pb-3">
        <h1 className="m-0 text-[1.0625rem] font-semibold tracking-[-0.015em]">Tickets</h1>
        {project && (
          <>
            <button
              type="button"
              onClick={() => patchNewTicket(true)}
              className={`${PRIMARY} ml-auto whitespace-nowrap sm:order-last sm:ml-0`}
            >
              New ticket
            </button>
            <div className="w-full sm:contents">
              <SegmentedControl
                label="Which tickets"
                value={filter}
                onChange={setFilter}
                segments={[
                  { value: 'active', label: 'Active' },
                  { value: 'ready', label: 'Ready' },
                  { value: 'needs', label: 'Needs you' },
                  { value: 'all', label: 'All' },
                ]}
              />
            </div>
            <FilterInput
              value={needle}
              onChange={setNeedle}
              label="Filter tickets"
              className="w-full sm:w-auto"
            />
            <div className="flex flex-wrap items-center gap-2 text-[0.78125rem] text-fg-subtle sm:ml-auto">
              {paused && (
                <span className="rounded-[0.1875rem] border border-line-strong px-1 text-[0.6875rem]">
                  Paused
                </span>
              )}
              {slots > 0 && <span className="whitespace-nowrap">{`${running} of ${slots} running`}</span>}
              <DispatchControls id={project} />
            </div>
          </>
        )}
      </div>
      {!project ? (
        <EmptyState
          title="Tickets need a project."
          detail="Choose or add a project in the sidebar. A ticket belongs to a repository inside it."
        />
      ) : (
        <DataGrid
          label="Tickets"
          columns={columns}
          rows={treeRows(tickets, filter, needle, collapsed)}
          rowKey={(r) => r.ticket.id}
          onSelect={(r) => navigate({ screen: 'task', id: r.ticket.id })}
          minWidth={560}
          empty={<EmptyState title="No tickets here." detail="Create one, or choose another filter." />}
        />
      )}
      {newOpen && project && (
        <NewTicketDialog project={project} tickets={tickets} onClose={() => patchNewTicket(false)} />
      )}
    </>
  )
}

function TitleCell({ row, all }: { row: TicketRow; all: Ticket[] }) {
  const t = row.ticket
  const waits = t.status === 'ready' && !t.runnable ? waitsFor(t, all) : []
  return (
    <span className="flex min-w-0 items-baseline gap-2">
      <span className={`truncate ${row.depth ? '' : 'font-medium'}`}>{t.title}</span>
      {t.progress && (
        <span className="flex-none text-[0.75rem] text-fg-subtle">
          {t.progress.done}/{t.progress.total} done
        </span>
      )}
      {waits.length > 0 && (
        <span className="flex-none text-[0.75rem] text-attention">⧗ waits for {waits.join(', ')}</span>
      )}
    </span>
  )
}

export function DispatchControls({ id }: { id: string }) {
  const { slots, paused, shell, shellForced } = useApp((s) => {
    const p = s.projects.find((x) => x.id === id)
    return {
      slots: p?.slots ?? 0,
      paused: p?.paused ?? false,
      shell: p?.shell ?? false,
      shellForced: p?.shellForced ?? false,
    }
  })

  const dispatch = async (change: ProjectPatch) => {
    try {
      await api.updateProject(id, change)
      await refresh.projects()
    } catch (err) {
      setBanner(explain(err))
    }
  }

  return (
    <>
      <label className="flex items-center gap-1">
        Slots
        <select
          value={slots}
          onChange={(e) => void dispatch({ slots: Number(e.target.value) })}
          className={INPUT}
        >
          <option value={0}>Off</option>
          {Array.from({ length: 8 }, (_, i) => i + 1).map((n) => (
            <option key={n} value={n}>
              {n}
            </option>
          ))}
        </select>
      </label>
      <label
        className="flex items-center gap-1"
        title={
          shellForced
            ? 'On for every project: the daemon runs with --ticket-shell'
            : "Ticket runs may use bash, with the daemon's environment and network"
        }
      >
        <input
          type="checkbox"
          checked={shell || shellForced}
          disabled={shellForced}
          onChange={(e) => void dispatch({ shell: e.target.checked })}
        />
        Shell
      </label>
      <button type="button" onClick={() => void dispatch({ paused: !paused })} className={BUTTON}>
        {paused ? 'Resume' : 'Pause'}
      </button>
    </>
  )
}

export function TicketStatusLabel({ ticket }: { ticket: Ticket }) {
  const s = TICKET_STATUS[ticket.status]
  return (
    <span className="text-[0.78125rem] whitespace-nowrap" style={{ color: s.color }}>
      <span aria-hidden="true">{s.icon}</span> {s.label}
      {ticket.review && (
        <span className="ml-1.5 rounded-[0.1875rem] border border-line-strong px-1 text-[0.6875rem] text-fg-subtle">
          Review
        </span>
      )}
    </span>
  )
}

export const INPUT =
  'rounded-md border border-line bg-bg px-2 py-1 text-[0.8125rem] text-fg outline-none focus:border-primary'

/**
 * The "Waits for" field: a multi-select with autocomplete over the project's
 * tickets.
 *
 * The search is local and covers every ticket handed in - the table's filter
 * and collapsed branches say nothing about what a ticket may depend on. Only
 * unfinished tickets are offered, and never the parent or an already chosen
 * id, so a selection can hold no duplicates and no dead ends.
 */
function WaitsForPicker({ tickets, parent, deps, onChange }: {
  tickets: Ticket[]
  parent: string
  deps: string[]
  onChange: (deps: string[]) => void
}) {
  const [query, setQuery] = useState('')
  const [open, setOpen] = useState(false)
  const [active, setActive] = useState(0)
  const input = useRef<HTMLInputElement>(null)
  const list = useRef<HTMLUListElement>(null)

  const q = query.trim().toLowerCase()
  const matches = tickets.filter(
    (t) =>
      t.id !== parent &&
      t.status !== 'done' &&
      t.status !== 'closed' &&
      !deps.includes(t.id) &&
      (!q || t.id.toLowerCase().includes(q) || t.title.toLowerCase().includes(q)),
  )
  const shown = open && matches.length > 0

  // The highlighted row follows the matches: a selection removed or a query
  // narrowed can leave the old index past the end of the list. Clamped during
  // the render rather than in an effect, so no state is set from one.
  const at = matches.length === 0 ? 0 : Math.min(active, matches.length - 1)

  // The highlighted row stays in view as the arrows walk the list.
  useEffect(() => {
    list.current?.children[at]?.scrollIntoView?.({ block: 'nearest' })
  }, [at])

  const pick = (id: string) => {
    onChange([...deps, id])
    // The query is cleared so the next search starts fresh, and focus stays in
    // the field so several dependencies can be chosen in a row.
    setQuery('')
    setActive(0)
    setOpen(true)
    input.current?.focus()
  }

  const keydown = (e: React.KeyboardEvent) => {
    if (e.key === 'Escape') {
      // Closes the suggestions only: the dialog's own Escape must not fire.
      e.stopPropagation()
      setOpen(false)
      return
    }
    if (!shown) {
      // The arrow brings back the list Escape closed, without typing.
      if (e.key === 'ArrowDown') {
        e.preventDefault()
        setOpen(true)
      }
      return
    }
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      setActive((i) => (i + 1) % matches.length)
    } else if (e.key === 'ArrowUp') {
      e.preventDefault()
      setActive((i) => (i - 1 + matches.length) % matches.length)
    } else if (e.key === 'Enter') {
      // Chooses the highlighted ticket instead of submitting the form.
      e.preventDefault()
      const t = matches[at]
      if (t) pick(t.id)
    }
  }

  return (
    <div className="flex flex-col gap-1 text-[0.78125rem] text-fg-subtle">
      <span>Waits for</span>
      {/* Above the field: the open suggestions overlay what is below it, and a
          click meant for a remove button would pick a ticket instead. */}
      {deps.length > 0 && (
        <ul aria-label="Waiting for" className="m-0 flex list-none flex-wrap gap-1.5 p-0">
          {deps.map((id) => (
            <li
              key={id}
              className="flex h-5.5 items-center gap-1.5 rounded-[0.3125rem] border border-line bg-bg px-2 font-mono text-[0.71875rem] text-fg-muted"
            >
              <span>{id}</span>
              <button
                type="button"
                onClick={() => onChange(deps.filter((d) => d !== id))}
                aria-label={`Remove ${id}`}
                className="text-fg-subtle hover:text-fg"
              >
                <span aria-hidden="true">×</span>
              </button>
            </li>
          ))}
        </ul>
      )}
      <div className="relative">
        <input
          ref={input}
          value={query}
          onChange={(e) => {
            setQuery(e.target.value)
            setActive(0)
            setOpen(true)
          }}
          onFocus={() => setOpen(true)}
          onBlur={() => setOpen(false)}
          onKeyDown={keydown}
          placeholder="Search by id or title…"
          aria-label="Waits for"
          role="combobox"
          aria-expanded={shown}
          aria-controls="waits-for-list"
          aria-autocomplete="list"
          aria-activedescendant={shown && matches[at] ? `waits-for-${matches[at].id}` : undefined}
          className={`${INPUT} w-full`}
        />
        {shown && (
          <ul
            id="waits-for-list"
            ref={list}
            role="listbox"
            aria-label="Matching tickets"
            className="absolute z-10 mt-1 max-h-40 w-full overflow-y-auto rounded-md border border-line-strong bg-surface p-1 shadow-panel"
          >
            {matches.map((t, i) => (
              // Presentational: a listbox owns options, and a wrapper between
              // them breaks that ownership.
              <li
                key={t.id}
                id={`waits-for-${t.id}`}
                role="option"
                aria-selected={i === at}
                // mousedown, not click: the list closes on blur, and a click
                // would arrive after the field has already lost focus.
                onMouseDown={(e) => {
                  e.preventDefault()
                  pick(t.id)
                }}
                onMouseEnter={() => setActive(i)}
                className={`flex cursor-pointer items-baseline gap-2 rounded px-2 py-1 ${i === at ? 'bg-s0' : ''}`}
              >
                <span className="font-mono text-[0.71875rem] text-fg-subtle">{t.id}</span>
                <span className="truncate text-[0.8125rem] text-fg">{t.title}</span>
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  )
}

export function NewTicketDialog({
  project,
  tickets,
  parent: fixedParent,
  onClose,
}: {
  project: string
  tickets: Ticket[]
  parent?: string
  onClose: () => void
}) {
  const [repos, setRepos] = useState<Repository[]>([])
  const [repo, setRepo] = useState('')
  const [title, setTitle] = useState('')
  const [body, setBody] = useState('')
  const [parent, setParent] = useState(fixedParent ?? '')
  const [deps, setDeps] = useState<string[]>([])
  // Both marks start on for a top-level ticket; a subticket never plans or
  // approves itself, so the form opens with both off and disabled.
  const [autoPlan, setAutoPlan] = useState(!fixedParent)
  const [autoApprove, setAutoApprove] = useState(!fixedParent)
  const [files, setFiles] = useState<Draft[]>([])
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const picker = useRef<HTMLInputElement>(null)
  const ready = title.trim() !== '' && !busy
  // The parent is out of the offered ids, but a selection made before the
  // parent was set must not ride along: only ids the picker still offers are
  // sent, so no unknown, done or closed ticket can reach the daemon.
  const waits = deps.filter(
    (d) => d !== parent && tickets.some((t) => t.id === d && t.status !== 'done' && t.status !== 'closed'),
  )
  // A subticket never plans or approves itself, and auto-approve only means
  // something while the ticket auto-plans: the marks sent are the effective
  // ones, whatever the boxes show.
  const subticket = !!fixedParent || parent !== ''
  const effectivePlan = !subticket && autoPlan
  const effectiveApprove = effectivePlan && autoApprove

  useEffect(() => {
    const abort = new AbortController()
    void api.projectRepos(project, abort.signal).then(setRepos, () => setRepos([]))
    return () => abort.abort()
  }, [project])

  /**
   * Add files to the draft, refusing the ones the daemon would refuse.
   *
   * The check is a copy of the daemon's, and only a copy: the reason a person
   * needs is "a file is at most 32 MiB", which is cheaper to say before the
   * bytes travel than after. A functional update per file, so a chip removed
   * while a slower one is still being named is not brought back.
   */
  const attach = (incoming: Iterable<File>) => {
    const room = MAX_FILES - files.length
    if (room <= 0) {
      setError(`A ticket holds at most ${MAX_FILES} files.`)
      return
    }
    const kept: Draft[] = []
    let refused = ''
    let nth = files.length + 1
    for (const file of incoming) {
      if (file.size > MAX_FILE_BYTES) {
        refused = `${file.name || 'A file'} is over the ${MAX_FILE_BYTES >> 20} MiB limit.`
        continue
      }
      if (kept.length >= room) {
        refused = `A ticket holds at most ${MAX_FILES} files.`
        break
      }
      kept.push(named(file, nth++))
    }
    if (refused) setError(refused)
    if (kept.length > 0) setFiles((current) => [...current, ...kept])
  }

  const create = async () => {
    if (!ready) return
    setBusy(true)
    setError('')
    try {
      const t = await api.createTicket(
        project,
        {
          title: title.trim(),
          ...(repo && { repo }),
          ...(body.trim() && { body }),
          ...(parent && { parent }),
          ...(waits.length > 0 && { dependsOn: waits }),
          // Both effective values ride along, `false` included: the daemon
          // reads the marks as they are, not as they were defaulted.
          autoPlan: effectivePlan,
          autoApprove: effectivePlan && effectiveApprove,
        },
        files.map((d) => d.file),
      )
      await refresh.tickets()
      flash(`Created ${t.id}`)
      onClose()
    } catch (err) {
      // The text and the files stay: a refusal is about the ticket, not about
      // what was typed, and retyping a screenshot is not a thing one can do.
      setError(explain(err))
      setBusy(false)
    }
  }

  return (
    <Modal
      title="New ticket"
      onClose={onClose}
      width={560}
      confirm={{ label: busy ? 'Creating…' : 'Create ticket', onClick: () => void create(), disabled: !ready }}
    >
      <form
        className="flex flex-col gap-3"
        onSubmit={(e) => {
          e.preventDefault()
          void create()
        }}
      >
        <label className="flex flex-col gap-1 text-[0.78125rem] text-fg-subtle">
          Title
          <input value={title} onChange={(e) => setTitle(e.target.value)} className={INPUT} />
        </label>
        <label className="flex flex-col gap-1 text-[0.78125rem] text-fg-subtle">
          Repository
          <select value={repo} onChange={(e) => setRepo(e.target.value)} className={INPUT}>
            <option value="">the project itself</option>
            {repos.filter((r) => r.name).map((r) => (
              <option key={r.name} value={r.name}>
                {r.name}
              </option>
            ))}
          </select>
        </label>
        {!fixedParent && (
          <label className="flex flex-col gap-1 text-[0.78125rem] text-fg-subtle">
            Parent
            <select value={parent} onChange={(e) => setParent(e.target.value)} className={INPUT}>
              <option value="">none (top-level)</option>
              {tickets.filter((t) => !t.parent).map((t) => (
                <option key={t.id} value={t.id}>
                  {t.id} {t.title}
                </option>
              ))}
            </select>
          </label>
        )}
        <WaitsForPicker tickets={tickets} parent={parent} deps={waits} onChange={setDeps} />
        <div className="flex flex-col gap-1.5 text-[0.78125rem] text-fg-subtle">
          <label className="flex items-start gap-2">
            <input
              type="checkbox"
              checked={autoPlan}
              disabled={subticket}
              onChange={(e) => {
                setAutoPlan(e.target.checked)
                // Auto-approve without auto-plan is refused, so unchecking
                // the plan clears the approve mark with it.
                if (!e.target.checked) setAutoApprove(false)
              }}
              className="mt-0.5"
            />
            <span>
              Auto-plan
              <span className="block text-[0.71875rem] text-fg-subtle">
                Plan starts as soon as a run slot frees up.
              </span>
            </span>
          </label>
          <label className="flex items-start gap-2">
            <input
              type="checkbox"
              checked={autoApprove}
              disabled={subticket || !autoPlan}
              onChange={(e) => setAutoApprove(e.target.checked)}
              className="mt-0.5"
            />
            <span>
              Auto-approve
              <span className="block text-[0.71875rem] text-fg-subtle">
                An approved plan sends its subtickets to execution.
              </span>
            </span>
          </label>
        </div>
        <div className="flex flex-col gap-1 text-[0.78125rem] text-fg-subtle">
          <span className="flex items-center gap-2">
            Description (markdown)
            <button
              type="button"
              onClick={() => picker.current?.click()}
              className="rounded-md border border-line px-1.5 py-0.5 text-[0.71875rem] text-fg-muted hover:text-fg"
            >
              Attach files
            </button>
          </span>
          <textarea
            value={body}
            onChange={(e) => setBody(e.target.value)}
            aria-label="Description (markdown)"
            onPaste={(e) => {
              // A paste carries files or text, never both worth acting on: a
              // screenshot has no text, and typing text has no files. Text is
              // left to the browser so the caret and the undo stack stay the
              // browser's.
              const dropped = Array.from(e.clipboardData?.files ?? [])
              if (dropped.length === 0) return
              e.preventDefault()
              attach(dropped)
            }}
            rows={6}
            className={INPUT}
          />
          <input
            ref={picker}
            type="file"
            multiple
            aria-label="Attach files"
            className="hidden"
            onChange={(e) => {
              attach(e.target.files ?? [])
              // Cleared so choosing the same file twice is a second choice.
              e.target.value = ''
            }}
          />
          {files.length > 0 && (
            <ul aria-label="Attached files" className="m-0 flex list-none flex-wrap gap-1.5 p-0">
              {files.map((d, i) => (
                <li
                  key={`${d.name}-${i}`}
                  className="flex h-5.5 items-center gap-1.5 rounded-[0.3125rem] border border-line bg-bg px-2 font-mono text-[0.71875rem] text-fg-muted"
                >
                  <span>{d.name}</span>
                  <span className="text-fg-subtle">{sizeOf(d.file.size)}</span>
                  <button
                    type="button"
                    onClick={() => setFiles((list) => list.filter((_, j) => j !== i))}
                    aria-label={`Remove ${d.name}`}
                    className="text-fg-subtle hover:text-fg"
                  >
                    <span aria-hidden="true">×</span>
                  </button>
                </li>
              ))}
            </ul>
          )}
        </div>
        {error && (
          <p role="alert" className="m-0 text-[0.78125rem] text-attention">
            {error}
          </p>
        )}
      </form>
    </Modal>
  )
}
