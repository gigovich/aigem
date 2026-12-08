import type { CSSProperties, ReactNode } from 'react'

/**
 * The SGR sequences a command's output carries, drawn as React text nodes.
 *
 * A tool that runs in a terminal writes colour codes into its output, and the
 * timeline shows that output as it was captured - so the codes arrive here as
 * real `ESC[...m` bytes. This reads the subset a command actually emits (the
 * eight basic colours, their bright forms, bold and dim) and turns each run of
 * text into styled nodes. Everything else is left alone on purpose: unknown
 * control sequences, OSC hyperlinks and cursor moves are not emulated, and a
 * literal `[32m` without its ESC is ordinary text, because a command that
 * echoes its own codes must not have them re-interpreted twice.
 *
 * Style state carries across the lines of one output - a colour opened before
 * a newline is still open after it - but never across two results: each call
 * starts from the plain state the row itself draws in.
 */

/** A run of text with the styling the codes before it asked for. */
export type AnsiSpan = { text: string; style: CSSProperties }

/**
 * One SGR sequence, split into its parameters.
 *
 * `ESC [` then digits and `;` then `m`. A parameter may be empty (`ESC[m`),
 * which is the same reset as `0`; anything else - a letter, a colon, a second
 * digit run - is a sequence this renderer does not know and leaves as text.
 */
// The control character is the escape itself; there is no other way to spell
// an SGR sequence, and the rule's concern - a regex that silently matches
// something unintended - does not apply to a single fixed byte.
// eslint-disable-next-line no-control-regex
const SGR = /\x1b\[([\d;]*)m/g

/**
 * The eight basic colours, keyed by their SGR code. The names are the ones the
 * themes already use, so a green check stays the green this page draws checks
 * in rather than a terminal green from another palette.
 */
const COLORS: Record<number, string> = {
  30: 'var(--fg-muted)', // black: the dimmest the theme has
  31: 'var(--danger)',
  32: 'var(--success)',
  33: 'var(--warning)',
  34: 'var(--primary)',
  35: 'var(--agent)',
  36: 'var(--attention)',
  37: 'var(--fg)', // white: the brightest the theme has
  90: 'var(--fg-subtle)', // bright black
  91: 'var(--danger)',
  92: 'var(--success)',
  93: 'var(--warning)',
  94: 'var(--primary)',
  95: 'var(--agent)',
  96: 'var(--attention)',
  97: 'var(--fg)',
}

/**
 * Split one output into spans, applying the SGR codes as they are met.
 *
 * The state machine is deliberately small: `0` (or an empty parameter) clears
 * everything, `22` clears bold and dim independently, `39` clears the colour
 * independently, and anything unrecognised is ignored rather than guessed at.
 */
export function ansiSpans(text: string): AnsiSpan[] {
  const spans: AnsiSpan[] = []
  let plain = ''
  let color: string | undefined
  let bold = false
  let dim = false

  const flush = () => {
    if (!plain) return
    const style: CSSProperties = {}
    if (color) style.color = color
    if (bold) style.fontWeight = 700
    if (dim) style.opacity = 0.65
    spans.push({ text: plain, style })
    plain = ''
  }

  let at = 0
  for (const match of text.matchAll(SGR)) {
    const start = match.index ?? 0
    const seq = match[0]
    const params = match[1] ?? ''
    plain += text.slice(at, start)
    at = start + seq.length
    // The text before the code belongs to the state the code changes: flush it
    // under the styling in force when it was written.
    flush()
    for (const param of params.split(';')) {
      const code = param === '' ? 0 : Number(param)
      if (code === 0) {
        color = undefined
        bold = false
        dim = false
      } else if (code === 22) {
        bold = false
        dim = false
      } else if (code === 39) {
        color = undefined
      } else if (code === 1) {
        bold = true
      } else if (code === 2) {
        dim = true
      } else if (COLORS[code]) {
        color = COLORS[code]
      }
    }
  }
  plain += text.slice(at)
  flush()
  return spans
}

/**
 * The output as React nodes: text nodes only, styled from the fixed set above.
 *
 * Newlines and tabs pass through as they are - the row's box keeps them with
 * `whitespace-pre-wrap` - and a string with no codes at all comes back as the
 * one string it was, so nothing changes for the tools that never emit ANSI.
 */
export function ansiNodes(text: string): ReactNode {
  if (!text.includes('\x1b')) return text
  return ansiSpans(text).map((span, i) =>
    Object.keys(span.style).length > 0 ? (
      <span key={i} style={span.style}>
        {span.text}
      </span>
    ) : (
      span.text
    ),
  )
}