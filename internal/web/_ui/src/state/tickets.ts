import type { Ticket, TicketStatus } from '@/lib/wire'

export type TicketRow = { ticket: Ticket; depth: 0 | 1; open?: boolean }
export type TicketFilter = 'active' | 'ready' | 'needs' | 'all'

export const TICKET_STATUS: Record<TicketStatus, { label: string; icon: string; color: string }> = {
  open: { label: 'open', icon: '○', color: 'var(--fg-muted)' },
  planning: { label: 'planning', icon: '◇', color: 'var(--agent)' },
  review: { label: 'review', icon: '◆', color: 'var(--warning)' },
  ready: { label: 'ready', icon: '○', color: 'var(--success)' },
  running: { label: 'running', icon: '●', color: 'var(--running)' },
  blocked: { label: 'blocked', icon: '!', color: 'var(--danger)' },
  done: { label: 'done', icon: '✓', color: 'var(--fg-subtle)' },
  closed: { label: 'closed', icon: '×', color: 'var(--fg-subtle)' },
}

const MOVES: Record<TicketStatus, TicketStatus[]> = {
  open: ['ready', 'closed'],
  ready: ['open', 'done', 'closed'],
  blocked: ['open', 'ready', 'done', 'closed'],
  done: ['closed'],
  closed: ['open'],
  running: [],
  planning: [],
  review: [],
}

/** The moves the daemon lets a person make from a status. Keep in step with runner.personMove. */
export function personMoves(status: TicketStatus): TicketStatus[] {
  return MOVES[status]
}

/** A ticket that waits for a person: blocked, or a plan in review. */
export function needsYou(t: Ticket): boolean {
  return t.status === 'blocked' || t.status === 'review'
}

/** The blocked subtickets of a ticket. */
export function blockedKids(t: Ticket, tickets: Ticket[]): Ticket[] {
  return tickets.filter((k) => k.parent === t.id && k.status === 'blocked')
}

/** The tickets that need a person, without a parent blocked only through its subtickets. */
export function needingYou(tickets: Ticket[]): Ticket[] {
  return tickets.filter((t) => needsYou(t) && !(t.status === 'blocked' && blockedKids(t, tickets).length > 0))
}

function shown(t: Ticket, filter: TicketFilter, needle: string): boolean {
  if (needle && !`${t.id} ${t.title}`.toLowerCase().includes(needle)) return false
  if (filter === 'active') return t.status !== 'done' && t.status !== 'closed'
  if (filter === 'ready') return t.status === 'ready'
  if (filter === 'needs') return needsYou(t)
  return true
}

/** Roots newest-first (input order reversed), each followed by its shown subtickets in their stored order unless collapsed. */
export function treeRows(tickets: Ticket[], filter: TicketFilter, needle: string, collapsed: Set<string>): TicketRow[] {
  const q = needle.trim().toLowerCase()
  const rows: TicketRow[] = []
  for (const top of tickets.filter((t) => !t.parent).reverse()) {
    const kids = tickets.filter((t) => t.parent === top.id && shown(t, filter, q))
    if (!shown(top, filter, q) && kids.length === 0) continue
    const open = !collapsed.has(top.id)
    rows.push({ ticket: top, depth: 0, open: kids.length > 0 ? open : undefined })
    if (open) for (const k of kids) rows.push({ ticket: k, depth: 1 })
  }
  return rows
}

/** The unfinished tickets t waits for, its parent's dependencies included. */
export function waitsFor(t: Ticket, all: Ticket[]): string[] {
  const parent = all.find((x) => x.id === t.parent)
  const deps = new Set([...t.dependsOn, ...(parent?.dependsOn ?? [])])
  return [...deps].filter((id) => all.find((x) => x.id === id)?.status !== 'done')
}

export function blocks(t: Ticket, all: Ticket[]): Ticket[] {
  return all.filter((x) => x.dependsOn.includes(t.id))
}
