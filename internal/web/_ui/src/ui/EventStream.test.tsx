import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, test } from 'vitest'
import { EventKind } from '@/lib/wire'
import type { RunEvent } from '@/lib/wire'
import { applyAll, emptyRun } from '@/state/run'
import { EventStream } from './EventStream'

const thought = (seq: number, text: string) =>
  ({ seq, time: '2026-12-07T12:00:00Z', kind: EventKind.Reasoning, text }) as RunEvent

const toolEnd = (seq: number, over: Partial<RunEvent> = {}): RunEvent => ({
  seq,
  time: '2026-12-07T12:00:00Z',
  kind: EventKind.ToolEnd,
  name: 'bash',
  ...over,
})

test('thinking is drawn closed, and opens to the whole thought', () => {
  const { rows } = applyAll(emptyRun(), [thought(1, 'Read the'), thought(2, ' store first.')])
  render(<EventStream rows={rows} label="Run" />)
  const details = screen.getByText('Thinking').closest('details')
  expect(details).not.toHaveAttribute('open')
  expect(details).toHaveTextContent('Read the store first.')
})

// jsdom lays nothing out, so the preview falls back to counting lines: four
// or fewer need no control, five do. The name is a line of the preview too.
// The matcher is a function because testing-library normalises the newlines a
// preview exists to keep; the class check picks the preview box out of the
// row's wrappers, which carry the same textContent.
const hasText = (text: string) => (_content: string, el: Element | null): boolean =>
  !!el?.classList.contains('whitespace-pre-wrap') && el.textContent === text

test('a result that fits in four lines shows no expand control', () => {
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { text: 'one\ntwo\nthree' }),
  ])
  render(<EventStream rows={rows} label="Run" />)
  expect(screen.getByText(hasText('bash\none\ntwo\nthree'))).toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'show more' })).not.toBeInTheDocument()
})

test('a five-line result opens to its last line and closes again', async () => {
  const user = userEvent.setup()
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { text: 'one\ntwo\nthree\nfour' }),
    toolEnd(2, { text: 'other\nresult' }),
  ])
  render(<EventStream rows={rows} label="Run" />)
  const button = screen.getByRole('button', { name: 'show more' })
  expect(button).toHaveAttribute('aria-expanded', 'false')

  await user.click(button)
  expect(button).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByRole('button', { name: 'show less' })).toBeInTheDocument()
  // The opened row shows the whole text; the neighbour is untouched.
  expect(screen.getByText(hasText('bash\none\ntwo\nthree\nfour'))).toBeInTheDocument()
  expect(screen.getByText(hasText('bash\nother\nresult'))).toBeInTheDocument()
  expect(screen.getAllByRole('button', { name: 'show less' })).toHaveLength(1)

  await user.click(screen.getByRole('button', { name: 'show less' }))
  expect(screen.getByRole('button', { name: 'show more' })).toHaveAttribute('aria-expanded', 'false')
})

// A failed call says so on the row, and the output it produced is still there
// to read - the error is a line of the preview, not a replacement for it.
test('a failed result shows the error and the output under the name', () => {
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { error: 'exit 1', text: 'boom\nstack' }),
  ])
  render(<EventStream rows={rows} label="Run" />)
  expect(screen.getByText(hasText('bash\nexit 1\nboom\nstack'))).toBeInTheDocument()
})

// A subagent's call is drawn under the one that spawned it, with the same
// preview as any other row.
test('a subagent result carries its output like any other', () => {
  const sub: RunEvent = {
    seq: 1,
    time: '2026-12-07T12:00:00Z',
    kind: EventKind.SubToolEnd,
    name: 'bash',
    run_id: 'a-1',
    text: 'l1\nl2\nl3\nl4',
  }
  const { rows } = applyAll(emptyRun(), [sub])
  render(<EventStream rows={rows} label="Run" />)
  expect(screen.getByText(hasText('bash\nl1\nl2\nl3\nl4'))).toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'show more' })).toBeInTheDocument()
})

// `show all` stays a separate action for the stored body; opening the preview
// never fetches it.
test('show all is offered only when the daemon kept a body', () => {
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { text: 'one\ntwo', bytes: 9000, blob: true }),
    toolEnd(2, { text: 'three', bytes: 9000 }),
  ])
  const opened: number[] = []
  render(<EventStream rows={rows} label="Run" onOpenBlob={(seq) => opened.push(seq)} />)
  const all = screen.getAllByRole('button', { name: /Show all output/ })
  expect(all).toHaveLength(1)
  expect(all[0]).toHaveAttribute('aria-label', expect.stringContaining('bash'))
})
