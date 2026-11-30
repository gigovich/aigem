import { render, screen } from '@testing-library/react'
import { expect, test } from 'vitest'
import { Markdown } from './Markdown'

test('renders basic markdown', () => {
  const { container } = render(
    <Markdown source={'# Title\n\nSome **bold** and `code`.\n\n- one\n- two\n\n```\nrun me\n```'} />,
  )
  expect(screen.getByRole('heading', { name: 'Title' })).toBeInTheDocument()
  expect(container.querySelector('strong')).toHaveTextContent('bold')
  expect(container.querySelectorAll('li')).toHaveLength(2)
  expect(container.querySelector('pre')).toHaveTextContent('run me')
})

/*
 * This page draws model output and the text of skills the agent may have been
 * pointed at by a page an attacker wrote. The parser produces React elements
 * and never HTML, so a tag it does not know how to build cannot be built - and
 * these are the cases that would matter if it did.
 */

test('never builds an element out of the text it is given', () => {
  const { container } = render(
    <Markdown source={'<img src=x onerror="alert(1)"> and <script>alert(2)</script>'} />,
  )
  expect(container.querySelector('img')).toBeNull()
  expect(container.querySelector('script')).toBeNull()
  // It is shown as what it said, because that is what the document contained.
  expect(container.textContent).toContain('<img src=x')
})

test('follows only a scheme this page will navigate to', () => {
  const { container } = render(
    <Markdown
      source={
        '[safe](https://example.test/x)\n\n[local](/models)\n\n' +
        '[bad](javascript:alert(1))\n\n[worse](data:text/html,<script>)\n\n' +
        // Protocol-relative: it begins with a slash and is not same-origin.
        '[sneaky](//evil.example/steal)'
      }
    />,
  )
  const links = [...container.querySelectorAll('a')].map((a) => a.getAttribute('href'))
  expect(links).toEqual(['https://example.test/x', '/models'])
  expect(container.textContent).toContain('//evil.example/steal')
  // The refused ones are still visible, so a reader can see there was a link
  // and that it was not made live.
  expect(container.textContent).toContain('javascript:alert(1)')
})

test('an external link cannot reach back into this page', () => {
  const { container } = render(<Markdown source="[out](https://example.test/)" />)
  const link = container.querySelector('a')
  expect(link).toHaveAttribute('rel', 'noreferrer noopener')
  expect(link).toHaveAttribute('target', '_blank')
})

test('an empty document renders nothing rather than failing', () => {
  const { container } = render(<Markdown source="" />)
  expect(container.textContent).toBe('')
})

// A fence the writer never closed must not swallow the parser.
test('an unterminated code fence still terminates', () => {
  const { container } = render(<Markdown source={'```\nnever closed'} />)
  expect(container.querySelector('pre')).toHaveTextContent('never closed')
})

// A URL with a space in it is not one URL; treating everything up to the
// closing paren as the address swallows the sentence after it.
test('a link stops at whitespace rather than eating the sentence', () => {
  const { container } = render(<Markdown source="[a](https://example.test/x and more text)" />)
  const links = [...container.querySelectorAll('a')].map((a) => a.getAttribute('href'))
  expect(links).toEqual(['https://example.test/x'])
  expect(container.textContent).toContain('and more text')
})

// A fragment is a link within this page and has no scheme to check.
test('a fragment link is followed', () => {
  const { container } = render(<Markdown source="[top](#top)" />)
  expect(container.querySelector('a')).toHaveAttribute('href', '#top')
})

test('renders tables, numbered and nested lists, quotes, task lists and strike', () => {
  const { container } = render(
    <Markdown
      source={
        '| Check | Result |\n|---|---|\n| Browser | **Pass** |\n\n' +
        '1. first\n2. second\n   - nested\n\n> quoted\n\n- [x] done\n- [ ] todo\n\n~~gone~~\n\n---\n\n#### Four'
      }
    />,
  )
  expect(screen.getByRole('table')).toBeInTheDocument()
  expect(screen.getByRole('cell', { name: 'Pass' })).toBeInTheDocument()
  expect(container.querySelector('ol')).toHaveTextContent('first')
  expect(container.querySelector('ol ul li')).toHaveTextContent('nested')
  expect(container.querySelector('blockquote')).toHaveTextContent('quoted')
  expect(container.querySelectorAll('input[type=checkbox]')).toHaveLength(2)
  expect(container.querySelector('del')).toHaveTextContent('gone')
  expect(container.querySelector('hr')).not.toBeNull()
  expect(screen.getByRole('heading', { level: 4, name: 'Four' })).toBeInTheDocument()
})

test('an image is named, never fetched', () => {
  const { container } = render(<Markdown source="![tracker](https://evil.example/p.png)" />)
  expect(container.querySelector('img')).toBeNull()
  expect(container.textContent).toBe('[image: tracker]')
})

test('inline keeps one line of spans and drops blocks', () => {
  const { container } = render(<Markdown inline source={'**TCK-2 is blocked.** See `log`.\n\n# Not a heading'} />)
  expect(container.querySelector('strong')).toHaveTextContent('TCK-2 is blocked.')
  expect(container.querySelector('code')).toHaveTextContent('log')
  expect(container.querySelector('h1, p, div')).toBeNull()
})

test('inline shows a link as its label, since its rows are often buttons', () => {
  const { container } = render(<Markdown inline source="see [the log](https://example.test/log)" />)
  expect(container.querySelector('a')).toBeNull()
  expect(container.textContent).toBe('see the log')
})

test('text too long to parse safely is shown as it is', () => {
  const source = `**x** ${'*a'.repeat(15_000)}`
  const { container } = render(<Markdown source={source} />)
  expect(container.querySelector('strong')).toBeNull()
  expect(container.textContent).toBe(source)
})
