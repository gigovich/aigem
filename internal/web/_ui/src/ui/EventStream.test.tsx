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

// Opening a long session must show the newest row without moving the page:
// the log scrolls itself, never an ancestor. jsdom has no layout, so the log
// is given a fake height and its scroll asks are recorded. Consecutive
// reasoning events merge into one row, so the rows use their own kinds.
test('a new row scrolls the log to its bottom, and follow off leaves it be', () => {
  const { rows: first } = applyAll(emptyRun(), [thought(1, 'thinking')])
  const { rows: second } = applyAll(emptyRun(), [
    thought(1, 'thinking'),
    toolEnd(2, { text: 'a result' }),
  ])
  const { rows: third } = applyAll(emptyRun(), [
    thought(1, 'thinking'),
    toolEnd(2, { text: 'a result' }),
    thought(3, 'more thinking'),
  ])
  expect(third.length).toBe(first.length + 2)
  const { container, rerender } = render(<EventStream rows={first} label="Run" />)
  const log = container.querySelector('[role="log"]')!
  const scrolls: number[] = []
  Object.defineProperty(log, 'scrollHeight', { get: () => 1234, configurable: true })
  Object.defineProperty(log, 'scrollTop', {
    get: () => 0,
    set: (v: number) => scrolls.push(v),
    configurable: true,
  })

  // A new row arrives while following: the log asks to sit at its own bottom.
  rerender(<EventStream rows={second} label="Run" />)
  expect(scrolls).toEqual([1234])

  // Not following: another row arrives, and the reader's place stays put.
  rerender(<EventStream rows={third} follow={false} label="Run" />)
  expect(scrolls).toEqual([1234])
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
  const opened: Array<[number, boolean]> = []
  render(<EventStream rows={rows} label="Run" onOpenBlob={(seq, bash) => opened.push([seq, bash])} />)
  const all = screen.getAllByRole('button', { name: /Show all output/ })
  expect(all).toHaveLength(1)
  expect(all[0]).toHaveAttribute('aria-label', expect.stringContaining('bash'))
  all[0]!.click()
  // The dialog is told the row was bash, so it can draw the codes it stored.
  expect(opened).toEqual([[1, true]])
})

// The small label at the end of a row is a fact of its own - how many images,
// which agent, what it cost, who answered - and every kind of row keeps it.
test('rows that are not tool rows keep their label', () => {
  const at = { time: '2026-12-07T12:00:00Z' }
  const rows = [
    { seq: 1, kind: EventKind.UserMessage, text: 'look', images: 2 },
    { seq: 2, kind: EventKind.AgentStart, id: 'a', name: 'code-writer', text: 'go' },
    { seq: 3, kind: EventKind.AgentEnd, id: 'a', text: 'done', tokens: 1200 },
    { seq: 5, kind: EventKind.ApprovalResolved, id: 'ap-1', decision: 'once', by: 'tab w1kz' },
  ].map((e) => toRow({ ...at, ...e } as RunEvent)!)
  render(<EventStream rows={rows} label="Run" />)
  for (const label of ['2 images', 'code-writer', '1,200 tok', 'by tab w1kz']) {
    expect(screen.getByText(label)).toBeInTheDocument()
  }
})

test('a legacy todo event draws no row', () => {
  const todo = {
    seq: 1,
    time: '2026-12-07T12:00:00Z',
    kind: 'todo' as RunEvent['kind'],
    todos: [{ text: 'x', status: 'pending' }],
  }
  const { rows } = applyAll(emptyRun(), [todo])
  render(<EventStream rows={rows} label="Run" />)
  expect(screen.queryByText(/todo/i)).toBeNull()
  expect(screen.queryByText(/Plan updated/)).toBeNull()
})

// The screenshot's own lines: a Vitest run whose output the daemon captured
// with its terminal codes intact. The codes are drawn, not shown - the visible
// text is what the run printed, and the styling sits on the fragments the
// codes surround.
const ESC = '\x1b'

test('a bash result draws its colour codes instead of showing them', () => {
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { text: `${ESC}[32m✓${ESC}[39m ${ESC}[2m47 tests${ESC}[22m` }),
  ])
  const { container } = render(<EventStream rows={rows} label="Run" />)
  const box = container.querySelector('.whitespace-pre-wrap')!
  // The codes are gone from what a person reads...
  expect(box.textContent).toBe('bash\n✓ 47 tests')
  // ...and the fragments carry the styling the codes asked for. The plain
  // space between them is a text node, not a span.
  const [check, tests] = box.querySelectorAll('span')
  expect(check?.textContent).toBe('✓')
  expect(check?.style.color).toBe('var(--success)')
  expect(tests?.textContent).toBe('47 tests')
  expect(tests?.style.opacity).toBe('0.65')
  // The reset closed the dim, so nothing after it keeps it.
  expect(box.textContent).not.toContain('[32m')
})

test('a failed result draws the red bold error name and the dimmed detail', () => {
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, {
      error: 'exit 1',
      text: `${ESC}[31m${ESC}[1mTestingLibraryElementError${ESC}[22m: Unable to find an accessible element`,
    }),
  ])
  const { container } = render(<EventStream rows={rows} label="Run" />)
  const box = container.querySelector('.whitespace-pre-wrap')!
  expect(box.textContent).toBe('bash\nexit 1\nTestingLibraryElementError: Unable to find an accessible element')
  const name = box.querySelector('span')!
  expect(name.textContent).toBe('TestingLibraryElementError')
  expect(name.style.color).toBe('var(--danger)')
  expect(name.style.fontWeight).toBe('700')
  // 22 clears bold only; the colour stays until 39 or a full reset.
  expect(name.style.opacity).toBe('')
})

test('style state carries across the lines of one result but not between results', () => {
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { text: `${ESC}[32mline one\nline two${ESC}[0m` }),
    toolEnd(2, { text: 'plain second result' }),
  ])
  const { container } = render(<EventStream rows={rows} label="Run" />)
  const boxes = container.querySelectorAll('.whitespace-pre-wrap')
  // The colour opened before the newline is still open after it.
  const spans = boxes[0]!.querySelectorAll('span')
  expect(spans[0]?.textContent).toBe('line one\nline two')
  expect(spans[0]?.style.color).toBe('var(--success)')
  // The second result starts plain: state does not leak between results.
  expect(boxes[1]!.querySelectorAll('span')).toHaveLength(0)
  expect(boxes[1]!.textContent).toBe('bash\nplain second result')
})

test('a multiline coloured result still opens and closes like any other', async () => {
  const user = userEvent.setup()
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { text: `${ESC}[31mFAIL${ESC}[39m ${'x'.repeat(60)}\nmore\nand more\nand yet more` }),
  ])
  render(<EventStream rows={rows} label="Run" />)
  const button = screen.getByRole('button', { name: 'show more' })
  await user.click(button)
  expect(button).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByText('FAIL')).toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'show less' }))
  expect(button).toHaveAttribute('aria-expanded', 'false')
})

// A literal `[32m` without its ESC is what a command that echoes its own codes
// prints, and re-interpreting it would show styling the run never asked for.
// HTML-like text stays text: React escapes it, and nothing here changes that.
test('codes without ESC and markup-like output stay literal text', () => {
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { text: '[32mliteral[39m and <b>markup</b> and \t tab' }),
  ])
  const { container } = render(<EventStream rows={rows} label="Run" />)
  const box = container.querySelector('.whitespace-pre-wrap')!
  expect(box.textContent).toBe('bash\n[32mliteral[39m and <b>markup</b> and \t tab')
  expect(box.querySelectorAll('span')).toHaveLength(0)
  expect(box.querySelector('b')).toBeNull()
})

// Only bash results are interpreted: another tool's output that happens to
// carry the same bytes is shown as it was captured.
test('another tool result is not interpreted', () => {
  const { rows } = applyAll(emptyRun(), [
    toolEnd(1, { name: 'grep', text: `${ESC}[32mgreen?${ESC}[39m` }),
  ])
  const { container } = render(<EventStream rows={rows} label="Run" />)
  const box = container.querySelector('.whitespace-pre-wrap')!
  expect(box.textContent).toBe(`grep\n${ESC}[32mgreen?${ESC}[39m`)
  expect(box.querySelectorAll('span')).toHaveLength(0)
})
