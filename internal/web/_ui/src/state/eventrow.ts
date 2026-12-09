/**
 * One event, as a line of the stream.
 *
 * The whole vocabulary is mapped in one place. A screen that decided per event
 * what glyph to draw would end up disagreeing with the other screen that draws
 * the same stream - the chat transcript and the run screen are the same
 * renderer over the same events, and the canvas draws them the same way.
 */

import { bytes as sizeOf, clock, count } from '@/lib/format'
import { readable } from '@/lib/text'
import { EventKind } from '@/lib/wire'
import type { RunEvent } from '@/lib/wire'

export type EventRow = {
  key: string
  time: string
  glyph: string
  color: string
  text: string
  meta: string
  /** Indentation: 0 the conversation, 1 its tools, 2 a subagent's. */
  level: number
  /** A step of the conversation rather than a detail under one. */
  phase: boolean
  mono: boolean
  /** Wraps and renders Markdown: what a person typed, what the agent said. */
  prose: boolean
  /** The model's thinking, streamed a token at a time into one closed row, or stored whole as a thought. */
  thinking?: boolean
  /** The event this row came from, for the rows that can be opened. */
  event: RunEvent
  /**
   * A bash result: its output carries terminal colour codes, and the row is
   * drawn with them interpreted rather than shown as `[32m`. Set on the result
   * rows only - a command's own arguments are never re-interpreted.
   */
  ansi?: boolean
  /**
   * The sequence whose whole body the daemon kept, when this row is the head of
   * a tool result that was trimmed. `blob` is set from the write that kept it
   * and never ahead of it, so a row that admits it was trimmed without
   * promising a body is the honest answer to a state directory that could not
   * be written - and offering a fetch there would 404.
   */
  blob?: number
}

const MUTED = 'var(--fg-subtle)'

/** Events that drive state but are not steps anybody reads in a timeline. */
const SILENT = new Set<string>([
  EventKind.Content,
  EventKind.ToolBatch,
  EventKind.SessionMeta,
  EventKind.Usage,
  EventKind.Presence,
  EventKind.Desync,
])

/**
 * The argument keys a tool is most likely to be judged by, in the order they
 * are worth reading. The first one present leads; the rest are appended rather
 * than dropped, because a row that shows only the command hides the flag that
 * made it dangerous.
 */
const ARG_KEYS = ['cmd', 'command', 'file_path', 'path', 'pattern', 'query', 'url', 'skill']

function scalar(v: unknown): string {
  if (typeof v === 'string') return v.trim()
  if (typeof v === 'number' || typeof v === 'boolean') return String(v)
  return ''
}

function toolText(e: RunEvent): string {
  const name = e.name ?? 'tool'
  if (!e.args || typeof e.args !== 'object') return name
  const args = e.args as Record<string, unknown>
  const parts: string[] = []
  const seen = new Set<string>()
  for (const key of ARG_KEYS) {
    const v = scalar(args[key])
    if (v) {
      parts.push(v)
      seen.add(key)
    }
  }
  for (const [key, v] of Object.entries(args)) {
    if (seen.has(key)) continue
    const s = scalar(v)
    if (s) parts.push(`${key}=${s}`)
  }
  // Through `readable`: a path with a bidi override in it displays as one name
  // and is another, and the timeline is where a person reads back what the
  // agent actually did.
  return parts.length ? `${name} ${readable(parts.join(' · '))}` : name
}

/**
 * A tool result as the timeline draws it: the name, the error when there is
 * one, and the output the daemon sent - which may be many lines, and is the
 * reason the row can be opened at all.
 */
function resultText(e: RunEvent): string {
  const name = e.name ?? 'tool'
  const parts = [name]
  if (e.error) parts.push(readable(e.error))
  const out = e.text?.trim()
  if (out) parts.push(readable(out))
  return parts.join('\n')
}

export function toRow(e: RunEvent): EventRow | null {
  if (SILENT.has(e.kind)) return null
  const base = {
    key: String(e.seq),
    time: clock(e.time),
    level: 0,
    phase: false,
    mono: false,
    prose: false,
    meta: '',
    event: e,
  }
  const sub = e.run_id ? 1 : 0
  switch (e.kind) {
    case EventKind.UserMessage:
      return {
        ...base,
        glyph: '›',
        color: 'var(--primary)',
        text: e.text ?? '',
        meta: e.images ? `${e.images} image${e.images > 1 ? 's' : ''}` : '',
        phase: true,
        prose: true,
      }
    case EventKind.TurnStart:
      return { ...base, glyph: '●', color: 'var(--running)', text: 'Agent started', phase: true }
    case EventKind.TurnEnd:
      // A turn that failed says so on the event that ends it, not on a separate
      // error event - a provider that could not be dialled, a budget that ran
      // out. Drawing every turn_end as a tick is how a conversation that never
      // happened reads as one that did.
      if (e.error) {
        return { ...base, glyph: '×', color: 'var(--danger)', text: e.error, phase: true, prose: true }
      }
      return {
        ...base,
        glyph: e.interrupted ? '■' : '✓',
        color: e.interrupted ? MUTED : 'var(--success)',
        text: e.interrupted ? 'Interrupted' : readable(e.text?.trim() || 'Turn finished'),
        phase: true,
        prose: !e.interrupted && !!e.text?.trim(),
      }
    case EventKind.AssistantMessage:
      if (!e.text?.trim()) return null
      return { ...base, glyph: '', color: MUTED, text: e.text, prose: true }
    case EventKind.Reasoning:
    case EventKind.Thought:
      return { ...base, glyph: '◇', color: 'var(--agent)', text: e.text ?? '', level: 1, thinking: true }
    case EventKind.ToolStart:
    case EventKind.SubToolStart:
      return {
        ...base,
        glyph: '',
        color: MUTED,
        text: toolText(e),
        level: 1 + sub,
        mono: true,
      }
    case EventKind.ToolEnd:
    case EventKind.SubToolEnd:
      return {
        ...base,
        glyph: e.error ? '×' : '✓',
        color: e.error ? 'var(--danger)' : 'var(--success)',
        text: resultText(e),
        meta: e.bytes ? sizeOf(e.bytes) : '',
        blob: e.blob ? e.seq : undefined,
        level: 1 + sub,
        mono: true,
        ansi: e.name === 'bash',
      }
    case EventKind.AgentStart:
      return {
        ...base,
        glyph: '◆',
        color: 'var(--agent)',
        text: `Spawned subagent: ${e.agent || e.name || 'agent'}`,
        meta: e.name ?? '',
        phase: true,
      }
    case EventKind.AgentEnd:
      return {
        ...base,
        glyph: '✓',
        color: 'var(--success)',
        text: `${e.agent || e.name || 'Subagent'} completed`,
        meta: e.tokens ? `${count(e.tokens)} tok` : '',
        level: 1,
      }
    case EventKind.SubNotice:
      return { ...base, glyph: '', color: MUTED, text: e.text ?? '', level: 2 }
    case EventKind.Notice:
      return { ...base, glyph: '·', color: MUTED, text: e.text ?? '' }
    case EventKind.Error:
      return {
        ...base,
        glyph: '×',
        color: 'var(--danger)',
        text: e.error || e.text || 'Failed',
        phase: true,
      }
    case EventKind.Todo:
      return {
        ...base,
        glyph: '≡',
        color: 'var(--primary)',
        text: 'Plan updated',
        meta: `${e.todos?.length ?? 0} items`,
        level: 1,
      }
    case EventKind.BudgetExhausted:
      return {
        ...base,
        glyph: '■',
        color: 'var(--warning)',
        text: e.text || 'The turn budget was exhausted',
        phase: true,
      }
    case EventKind.FileChanged:
      return {
        ...base,
        glyph: e.created ? '+' : '~',
        color: e.created ? 'var(--added)' : 'var(--modified)',
        text: e.path ?? '',
        meta: e.created ? 'created' : 'modified',
        level: 1,
        mono: true,
      }
    case EventKind.ApprovalRequest:
      return {
        ...base,
        glyph: '!',
        color: 'var(--attention)',
        text: `Approval required: ${e.approval?.tool ?? e.text ?? ''}`,
        phase: true,
      }
    case EventKind.ApprovalResolved:
      return {
        ...base,
        glyph: e.decision === 'deny' ? '×' : '✓',
        color: e.decision === 'deny' ? 'var(--danger)' : 'var(--success)',
        text: e.decision === 'deny' ? 'Refused' : 'Approved',
        meta: e.by ? `by ${e.by}` : '',
        level: 1,
      }
    default:
      return { ...base, glyph: '·', color: MUTED, text: e.text ?? e.kind }
  }
}

/**
 * The rows a screen draws: all of them, or only the conversation's own steps.
 *
 * The mapping itself happens once per event, in the fold - see RunView.rows.
 * This is the detail toggle and nothing else.
 */
export function visibleRows(rows: EventRow[], detail = true): EventRow[] {
  return detail ? rows : rows.filter((r) => r.level === 0)
}
