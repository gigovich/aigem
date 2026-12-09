import { memo, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { ansiNodes } from '@/lib/ansi'
import type { EventRow } from '@/state/eventrow'
import { Markdown } from './Markdown'
import { LiveDot } from './StatusChip'

/**
 * The preview height of a tool row: four lines of its own text, the name
 * included. A row that fits shows no control at all; one that does not gets a
 * keyboard-reachable button that opens the text already in hand - never a
 * fetch, which is what `show all` is for.
 */
const PREVIEW_LINES = 4

/**
 * Whether a preview holds its text.
 *
 * Measured rather than counted: a line that wraps at a narrow width is still
 * one line of text, and only the rendered height says whether four of them
 * carry it. jsdom lays nothing out - every box measures zero - so there the
 * line count is the answer, which is also the honest one for a browser that
 * has not painted yet.
 */
function overflowsText(el: HTMLElement | null, text: string): boolean {
  const lines = text.split('\n').length > PREVIEW_LINES
  if (!el) return lines
  const lineHeight = parseFloat(getComputedStyle(el).lineHeight)
  if (!Number.isFinite(lineHeight) || lineHeight <= 0) return lines
  // A laid-out box that measures nothing has not painted; fall back to lines.
  if (el.clientHeight === 0 && el.scrollHeight === 0) return lines
  return el.scrollHeight > el.clientHeight + 1
}

const ToolText = memo(function ToolText({
  row: r,
  onOpenBlob,
}: {
  row: EventRow
  onOpenBlob?: (seq: number, bash: boolean) => void
}) {
  const body = useRef<HTMLDivElement>(null)
  const [open, setOpen] = useState(false)
  const [overflows, setOverflows] = useState(false)

  // Re-measured when the text changes and whenever the box is resized, so
  // text hidden by a narrower window stays reachable through the button.
  // ResizeObserver is optional: a browser without it still gets the
  // line-count answer, just not the re-measure on width change. An open box
  // always fits its text, so it keeps the answer from before it opened.
  useLayoutEffect(() => {
    const el = body.current
    if (!el || open) return
    const measure = () => setOverflows(overflowsText(el, r.text))
    measure()
    if (typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(measure)
    ro.observe(el)
    return () => ro.disconnect()
  }, [r.text, open])

  const line = r.text.split('\n')[0] ?? r.text
  return (
    <div className="min-w-0">
      <div
        ref={body}
        className="overflow-hidden whitespace-pre-wrap break-words"
        style={{
          fontFamily: 'var(--mono)',
          fontSize: '0.78125rem',
          lineHeight: 1.5,
          maxHeight: open ? undefined : `calc(${PREVIEW_LINES} * 1.5em)`,
        }}
      >
        {r.ansi ? ansiNodes(r.text) : r.text}
      </div>
      <div className="flex flex-wrap items-baseline gap-2">
        {overflows && (
          <button
            type="button"
            aria-expanded={open}
            onClick={() => setOpen(!open)}
            className="font-mono text-[0.6875rem] text-primary hover:underline"
          >
            {open ? 'show less' : 'show more'}
          </button>
        )}
        {r.meta && <span className="font-mono text-[0.6875rem] text-fg-subtle">{r.meta}</span>}
        {r.blob !== undefined && onOpenBlob && (
          <button
            type="button"
            onClick={() => onOpenBlob(r.blob ?? 0, !!r.ansi)}
            aria-label={`Show all output of ${line || 'the tool'} at ${r.time}`}
            className="font-mono text-[0.6875rem] text-primary hover:underline"
          >
            show all
          </button>
        )}
      </div>
    </div>
  )
})

type Props = {
  rows: EventRow[]
  /** Scroll to the newest row as it arrives. */
  follow?: boolean
  /** The line under the stream while a turn is in flight. */
  live?: { time: string; text: string } | null
  label: string
  /** Open the whole body of a tool result whose timeline form was trimmed. */
  onOpenBlob?: (seq: number, bash: boolean) => void
}

const Row = memo(function Row({
  row: r,
  onOpenBlob,
}: {
  row: EventRow
  onOpenBlob?: (seq: number, bash: boolean) => void
}) {
  return (
    <div
      className="grid items-baseline gap-2 px-4.5 py-0.75 hover:bg-s0"
      style={{
        gridTemplateColumns: '4.75rem 1rem 1fr',
        background: r.glyph === '!' ? 'color-mix(in oklab, var(--attention) 9%, transparent)' : undefined,
      }}
    >
      <span className="font-mono text-[0.71875rem] text-fg-subtle opacity-75">{r.time}</span>
      <span aria-hidden="true" className="text-center font-mono text-[0.75rem]" style={{ color: r.color }}>
        {r.glyph}
      </span>
      <div className="flex min-w-0 items-baseline gap-2" style={{ paddingLeft: `${r.level * 0.875}rem` }}>
        {r.thinking ? (
          <details className="min-w-0 text-fg-muted">
            <summary className="cursor-pointer">Thinking</summary>
            <p className="m-0 mt-0.5 whitespace-pre-wrap">{r.text.trim()}</p>
          </details>
        ) : r.prose ? (
          <Markdown source={r.text} className={r.phase ? 'min-w-0 font-medium text-fg' : 'min-w-0'} />
        ) : r.mono ? (
          <ToolText row={r} onOpenBlob={onOpenBlob} />
        ) : (
          <span
            className="overflow-hidden text-ellipsis whitespace-nowrap"
            style={{
              fontFamily: 'var(--sans)',
              fontSize: '0.84375rem',
              fontWeight: r.phase ? 500 : 400,
              color: r.phase ? 'var(--fg)' : 'var(--fg-muted)',
            }}
          >
            {r.text}
          </span>
        )}
        {!r.mono && r.meta && <span className="flex-none font-mono text-[0.6875rem] text-fg-subtle">{r.meta}</span>}
      </div>
    </div>
  )
})

/**
 * The conversation, one event to a line.
 *
 * Three columns, fixed: the time, the glyph, and everything else. The
 * timestamps line up down the left because that is how a person scans for when
 * something happened, and the glyph column is what carries the state when the
 * colour cannot.
 */
export function EventStream({ rows, follow = true, live, label, onOpenBlob }: Props) {
  const log = useRef<HTMLDivElement>(null)
  const last = rows[rows.length - 1]?.key

  useEffect(() => {
    if (!follow) return
    const el = log.current
    if (!el) return
    // The log scrolls itself: scrollIntoView on a marker would scroll any
    // ancestor that can scroll too, dragging the whole page with it.
    el.scrollTop = el.scrollHeight
  }, [follow, last, live?.text])

  return (
    <div
      ref={log}
      className="flex-1 overflow-y-auto overscroll-y-contain pt-1.5 pb-10"
      role="log"
      aria-label={label}
    >
      {rows.map((r) => (
        <Row key={r.key} row={r} onOpenBlob={onOpenBlob} />
      ))}
      {live && (
        <div className="grid gap-2 px-4.5 py-1.25" style={{ gridTemplateColumns: '4.75rem 1rem 1fr' }}>
          <span className="font-mono text-[0.71875rem] text-fg-subtle opacity-75">{live.time}</span>
          <span className="text-center">
            <LiveDot />
          </span>
          <span className="text-fg-muted">{live.text}</span>
        </div>
      )}
    </div>
  )
}
