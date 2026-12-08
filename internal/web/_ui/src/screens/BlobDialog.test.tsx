import { render, screen } from '@testing-library/react'
import { expect, test, vi } from 'vitest'
import { api } from '@/lib/api'
import { BlobDialog } from './BlobDialog'

vi.mock('@/lib/api', () => ({
  api: { runBlob: vi.fn() },
}))

const body = (text: string) => {
  vi.mocked(api.runBlob).mockResolvedValue(text)
}

const open = (bash: boolean) =>
  render(<BlobDialog runId="r1" seq={7} bash={bash} onClose={() => {}} />)

// The stored body is the command's own output, verbatim: markup in it stays
// text, because it came from files somebody else may have written.
test('a non-bash body is drawn as text, markup and all', async () => {
  body('line one\n<b>not markup</b>')
  open(false)
  const pre = await screen.findByText((_c, el) => el?.tagName === 'PRE')
  expect(pre.textContent).toBe('line one\n<b>not markup</b>')
  expect(pre.querySelector('b')).toBeNull()
})

// A bash body carries the terminal codes the run printed; they are drawn as
// styling, the same way the timeline row draws them.
test('a bash body draws its colour codes', async () => {
  body('\x1b[32m✓\x1b[39m \x1b[2m47 tests\x1b[22m')
  open(true)
  const pre = await screen.findByText((_c, el) => el?.tagName === 'PRE')
  expect(pre.textContent).toBe('✓ 47 tests')
  const [check, tests] = pre.querySelectorAll('span')
  expect(check?.textContent).toBe('✓')
  expect(check?.style.color).toBe('var(--success)')
  expect(tests?.textContent).toBe('47 tests')
  expect(tests?.style.opacity).toBe('0.65')
})

// The same body without the flag is the same bytes shown as captured: a
// literal code is not re-interpreted.
test('a bash body without the flag stays literal', async () => {
  body('[32mliteral[39m')
  open(false)
  const pre = await screen.findByText((_c, el) => el?.tagName === 'PRE')
  expect(pre.textContent).toBe('[32mliteral[39m')
  expect(pre.querySelectorAll('span')).toHaveLength(0)
})