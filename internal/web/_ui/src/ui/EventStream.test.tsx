import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, test, vi } from 'vitest'
import { EventKind } from '@/lib/wire'
import type { RunEvent } from '@/lib/wire'
import { toRow } from '@/state/eventrow'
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

// In a browser the opened box measures as fitting its text; the control that
// closes it must stay all the same. jsdom lays nothing out, so the layout is faked:
// a row clamped by maxHeight is shorter than its text, an open one is not.
test('a row opened in a laid-out page can be closed again', async () => {
  const user = userEvent.setup()
  const proto = HTMLElement.prototype
  const spies = [
    vi.spyOn(proto, 'scrollHeight', 'get').mockReturnValue(200),
    vi.spyOn(proto, 'clientHeight', 'get').mockImplementation(function (this: HTMLElement) {
      return this.style.maxHeight ? 80 : 200
    }),
  ]
  try {
    const { rows } = applyAll(emptyRun(), [toolEnd(1, { text: 'one long line' })])
    render(<EventStream rows={rows} label="Run" />)
    const button = screen.getByRole('button', { name: 'show more' })
    await user.click(button)
    await user.click(screen.getByRole('button', { name: 'show less' }))
    // The same button, still focused: a keyboard user is not dropped to the page.
    expect(button).toHaveAttribute('aria-expanded', 'false')
    expect(button).toHaveFocus()
  } finally {
    for (const s of spies) s.mockRestore()
  }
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

// The small label at the end of a row is a fact of its own - how many images,
// which agent, what it cost, who answered - and every kind of row keeps it.
test('rows that are not tool rows keep their label', () => {
  const at = { time: '2026-12-07T12:00:00Z' }
  const rows = [
    { seq: 1, kind: EventKind.UserMessage, text: 'look', images: 2 },
    { seq: 2, kind: EventKind.AgentStart, id: 'a', name: 'code-writer', text: 'go' },
    { seq: 3, kind: EventKind.AgentEnd, id: 'a', text: 'done', tokens: 1200 },
    { seq: 4, kind: EventKind.Todo, todos: [{ text: 'a' }, { text: 'b' }] },
    { seq: 5, kind: EventKind.ApprovalResolved, id: 'ap-1', decision: 'once', by: 'tab w1kz' },
  ].map((e) => toRow({ ...at, ...e } as RunEvent)!)
  render(<EventStream rows={rows} label="Run" />)
  for (const label of ['2 images', 'code-writer', '1,200 tok', '2 items', 'by tab w1kz']) {
    expect(screen.getByText(label)).toBeInTheDocument()
  }
})
