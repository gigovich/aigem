import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'
import type { Ticket } from '@/lib/wire'
import { store } from '@/state/app'
import { META, mountApp, RUN } from '@/test/harness'
import { filter, ordered, score } from './commands'
import type { PaletteItem } from './commands'

afterEach(() => {
  vi.unstubAllGlobals()
})

const item = (label: string, hint = '', group: PaletteItem['group'] = 'Navigate'): PaletteItem => ({
  id: label,
  label,
  hint,
  icon: '›',
  group,
  run: vi.fn(),
})

const commands = () => within(screen.getByRole('listbox', { name: 'Commands' })).queryAllByRole('option')

// Subsequence rather than substring is what makes a palette worth having:
// "nsn" has to find "New session".
test('matches on a subsequence and ranks the tighter match first', () => {
  const items = [item('New session'), item('Activity feed'), item('Open agent session')]
  // "Open agent session" is a subsequence match too - that is the point - but
  // the tighter one comes first.
  expect(filter(items, 'nsn').map((i) => i.label)[0]).toBe('New session')
  expect(filter(items, 'nsn').map((i) => i.label)).not.toContain('Activity feed')
  expect(filter(items, 'session').map((i) => i.label)[0]).toBe('New session')
  expect(filter(items, 'zzz')).toEqual([])
})

test('scores an early, tight match above a late, scattered one', () => {
  const early = item('New session')
  const late = item('Toggle theme', 'creates a new session eventually')
  expect(score(early, 'new')).toBeLessThan(score(late, 'new'))
  expect(score(early, 'zzz')).toBe(-1)
  // No query is no ranking: the unfiltered list keeps its group order.
  expect(score(early, '')).toBe(0)
})

test('groups the unfiltered list in the canvas order', () => {
  const items = [
    item('Toggle theme', '', 'Preferences'),
    item('New session', '', 'Create'),
    item('Open agent session', '', 'Navigate'),
    item('Switch model', '', 'Execute'),
  ]
  expect(ordered(items, '').map((i) => i.group)).toEqual([
    'Navigate',
    'Create',
    'Execute',
    'Preferences',
  ])
})

test('opens on the shortcut, filters, and runs the highlighted command', async () => {
  const user = userEvent.setup()
  await mountApp()

  await user.keyboard('{Control>}k{/Control}')
  const palette = await screen.findByRole('dialog', { name: 'Command palette' })
  expect(palette).toBeInTheDocument()

  await user.keyboard('activity')
  const options = commands()
  expect(options).toHaveLength(1)
  expect(options[0]).toHaveTextContent('Activity feed')

  await user.keyboard('{Enter}')
  await waitFor(() => expect(window.location.pathname).toBe('/activity'))
})

test('the arrows move the highlight, and Escape closes it', async () => {
  const user = userEvent.setup()
  await mountApp()

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })
  const first = commands()[0]
  expect(first).toHaveAttribute('aria-selected', 'true')

  await user.keyboard('{ArrowDown}')
  expect(commands()[1]).toHaveAttribute('aria-selected', 'true')
  expect(commands()[0]).toHaveAttribute('aria-selected', 'false')

  // The highlight never runs off either end.
  await user.keyboard('{ArrowUp}{ArrowUp}{ArrowUp}')
  expect(commands()[0]).toHaveAttribute('aria-selected', 'true')

  await user.keyboard('{Escape}')
  await waitFor(() =>
    expect(screen.queryByRole('dialog', { name: 'Command palette' })).not.toBeInTheDocument(),
  )
})

test('says so when nothing matches', async () => {
  const user = userEvent.setup()
  await mountApp()

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })
  await user.keyboard('zzzzzz')

  expect(screen.getByText('No matching command.')).toBeInTheDocument()
  expect(commands()).toHaveLength(0)
})

// The palette must not offer what this daemon cannot do: a command that
// navigates to a screen the feature map has withdrawn is a dead end.
test('offers only what the feature map allows', async () => {
  const user = userEvent.setup()
  await mountApp({ meta: { features: { controlSocket: true, runs: true } } })

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })
  const labels = commands().map((o) => o.textContent ?? '')

  expect(labels.some((l) => l.includes('New session'))).toBe(true)
  expect(labels.some((l) => l.includes('Activity feed'))).toBe(false)
  expect(labels.some((l) => l.includes('Switch model'))).toBe(false)
})

// The daemon spells its commands with the slash already on ("/new"). A palette
// that added another would list "//new", which nobody finds by typing its name.
test('lists the daemon catalogue without doubling the slash', async () => {
  const user = userEvent.setup()
  await mountApp({
    commands: [{ name: '/new', description: 'Start a fresh session' }],
  })

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })
  const labels = commands().map((o) => o.textContent ?? '')

  expect(labels.some((l) => l.includes('/new'))).toBe(true)
  expect(labels.some((l) => l.includes('//new'))).toBe(false)
})

// Choosing one drops the person into the composer with it typed, which is where
// a slash command is entered anyway.
test('a command from the palette lands in the composer', async () => {
  const user = userEvent.setup()
  await mountApp({
    runs: [RUN],
    commands: [{ name: '/compact', description: 'Compact the conversation' }],
  })

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })
  await user.keyboard('compact{Enter}')

  await waitFor(() =>
    expect(screen.getByRole('textbox', { name: 'Message' })).toHaveValue('/compact '),
  )
})

const LONG_TITLE =
  'Audit the aigem web UI and build a prioritized follow-up backlog of every remaining unwalked surface'
const ticketFixture = (id: string, title: string): Ticket => ({
  id,
  repo: '',
  title,
  body: '',
  status: 'open',
  dependsOn: [],
  by: 'you',
  comments: [],
  runs: [],
  runnable: false,
  attachments: [],
})

// What tells one ticket from the next is its ID and title, so they lead the row;
// what the row does - "Open ticket" - stays searchable as the hint.
test('ticket rows lead with their ID and title and open the ticket they name', async () => {
  const user = userEvent.setup()
  await mountApp({
    meta: { features: { ...META.features, tickets: true } },
    routes: {
      '/api/projects/PRJ-0/tickets': () =>
        new Response(
          JSON.stringify([ticketFixture('TCK-1', 'Roadmap'), ticketFixture('TCK-2', LONG_TITLE)]),
          { status: 200 },
        ),
    },
  })
  await waitFor(() => expect(store.get().tickets).toHaveLength(2))

  await user.keyboard('{Control>}k{/Control}')
  const palette = await screen.findByRole('dialog', { name: 'Command palette' })
  const field = within(palette).getByRole('combobox')

  const search = async (needle: string) => {
    await user.clear(field)
    await user.type(field, needle)
  }

  await search('TCK-2')
  expect(commands().some((o) => o.textContent?.includes(`TCK-2 · ${LONG_TITLE}`))).toBe(true)
  expect(commands().some((o) => o.textContent?.includes('Open ticket'))).toBe(true)

  await search('follow-up backlog')
  expect(commands().some((o) => o.textContent?.includes('TCK-2 ·'))).toBe(true)

  await search('open ticket')
  expect(commands().some((o) => o.textContent?.includes('TCK-2 ·'))).toBe(true)

  // Selecting the row opens the ticket it names.
  const row = commands().find((o) => o.textContent?.includes('TCK-2 ·'))
  expect(row).toBeDefined()
  await user.click(row!)
  await waitFor(() => expect(window.location.pathname).toBe('/task/TCK-2'))
})

// TCK-48 moved the ID and title ahead of "Open ticket", which broke the query
// that used to narrow two tickets to one: "open ticket TCK-2" matched the hint
// and left nothing of the ID to match. The action-first text is kept as an
// alternative match, so the combined query works as it always did.
test('"open ticket TCK-2" finds the second ticket and excludes the first', async () => {
  const user = userEvent.setup()
  await mountApp({
    meta: { features: { ...META.features, tickets: true } },
    routes: {
      '/api/projects/PRJ-0/tickets': () =>
        new Response(
          JSON.stringify([
            ticketFixture('TCK-1', 'Roadmap'),
            ticketFixture('TCK-2', LONG_TITLE),
          ]),
          { status: 200 },
        ),
    },
  })
  await waitFor(() => expect(store.get().tickets).toHaveLength(2))

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })
  await user.keyboard('open ticket tck-2')

  const labels = commands().map((o) => o.textContent ?? '')
  expect(labels.some((l) => l.includes('TCK-2 ·'))).toBe(true)
  expect(labels.some((l) => l.includes('TCK-1 ·'))).toBe(false)

  const row = commands().find((o) => o.textContent?.includes('TCK-2 ·'))
  expect(row).toBeDefined()
  await user.click(row!)
  await waitFor(() => expect(window.location.pathname).toBe('/task/TCK-2'))
})

// The section heading says the category once; the compact per-row category is
// only for the filtered list, where there are no headings to say it.
test('grouped options do not repeat their section heading', async () => {
  const user = userEvent.setup()
  await mountApp()

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })

  for (const option of commands()) {
    expect(option.textContent).not.toContain('Navigate')
  }
  expect(screen.getAllByText('Navigate')).toHaveLength(1)

  await user.keyboard('activity')
  expect(commands()[0]).toHaveTextContent('Navigate')
})

// The section headings are pruned from the accessibility tree, so in grouped
// mode the category rides along on each option's accessible name instead:
// arrow-key navigation still hears which section a row belongs to, while the
// row's visible text stays free of it.
test('grouped options announce their category to assistive technology', async () => {
  const user = userEvent.setup()
  await mountApp({ commands: [{ name: '/new', description: '' }] })

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })

  const options = commands()
  expect(options.length).toBeGreaterThan(0)
  for (const option of options) {
    expect(option).toHaveAccessibleName(/Navigate|Create|Execute|Preferences/)
  }

  const session = options.find((o) => o.textContent?.includes('Open agent session'))
  expect(session).toHaveAccessibleName(/Open agent session.*Navigate/)

  // An empty hint leaves no gap before the dash.
  const slash = options.find((o) => o.textContent?.includes('/new'))
  expect(slash?.getAttribute('aria-label')).toBe('/new — Execute')
})

// A command with no browser shape is worse than a short palette.
test('leaves out the catalogue entries the page cannot carry out', async () => {
  const user = userEvent.setup()
  await mountApp({
    commands: [
      { name: '/agents', description: 'Browse agents' },
      { name: '/logout', description: 'Clear a credential' },
      { name: '/compact', description: 'Summarize' },
    ],
  })

  await user.keyboard('{Control>}k{/Control}')
  await screen.findByRole('dialog', { name: 'Command palette' })
  const labels = commands().map((o) => o.textContent ?? '')

  expect(labels.some((l) => l.includes('/compact'))).toBe(true)
  expect(labels.some((l) => l.includes('/agents'))).toBe(false)
  expect(labels.some((l) => l.includes('/logout'))).toBe(false)
})
