import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, test } from 'vitest'
import { navigate } from '@/lib/route'
import type { Run, Ticket } from '@/lib/wire'
import { selectProject, store } from '@/state/app'
import { needingYou } from '@/state/tickets'
import { HOME_PROJECT, mountApp } from '@/test/harness'
import { MAX_FILES } from './Tickets'

const PRJ = { id: 'PRJ-1', name: 'work', dir: '/home/dev/work' }
const META_TICKETS = {
  features: {
    controlSocket: true, runs: true, models: true, skills: true, commands: true, usage: true,
    activity: true, providerLogin: true, projects: true, tickets: true,
  },
}
const ticket = (id: string, extra: Partial<Ticket> = {}): Ticket => ({
  id, repo: '', title: `Title ${id}`, body: '', status: 'open', dependsOn: [], by: 'you',
  comments: [], runs: [], runnable: false, attachments: [], autoPlan: false, autoApprove: false, ...extra,
})
const json = (body: unknown) => new Response(JSON.stringify(body), { status: 200 })

test('tickets load for the selected project and follow a switch', async () => {
  const other = { id: 'PRJ-2', name: 'other', dir: '/home/dev/other' }
  await mountApp({
    meta: META_TICKETS,
    projects: [HOME_PROJECT, PRJ, other],
    routes: {
      '/api/projects/PRJ-1/tickets': () => json([ticket('TCK-1')]),
      '/api/projects/PRJ-2/tickets': () => json([ticket('TCK-7')]),
    },
  })
  expect(store.get().tickets).toEqual([])
  act(() => selectProject('PRJ-1'))
  await waitFor(() => expect(store.get().tickets.map((t) => t.id)).toEqual(['TCK-1']))
  act(() => selectProject('PRJ-2'))
  expect(store.get().tickets).toEqual([])
  await waitFor(() => expect(store.get().tickets.map((t) => t.id)).toEqual(['TCK-7']))
})

test('ticket.updated rereads, and an older answer does not win over a newer one', async () => {
  let answer: (r: Response) => void = () => {}
  let calls = 0
  const h = await mountApp({
    meta: META_TICKETS,
    projects: [HOME_PROJECT, PRJ],
    routes: {
      '/api/projects/PRJ-1/tickets': () => {
        calls++
        if (calls === 2) return new Promise<Response>((r) => (answer = r))
        return json(calls === 1 ? [ticket('TCK-1')] : [ticket('TCK-1'), ticket('TCK-2')])
      },
    },
  })
  act(() => selectProject('PRJ-1'))
  await waitFor(() => expect(store.get().tickets).toHaveLength(1))
  h.publish('ticket.updated', 2, { projectId: 'PRJ-1', id: 'TCK-2' })
  h.publish('ticket.updated', 3, { projectId: 'PRJ-1', id: 'TCK-2' })
  await waitFor(() => expect(store.get().tickets).toHaveLength(2))
  await act(() => Promise.resolve(answer(json([]))))
  expect(store.get().tickets).toHaveLength(2)
})

async function openTickets(tickets: Ticket[], routes: Record<string, () => Response | Promise<Response>> = {}) {
  const h = await mountApp({
    meta: META_TICKETS,
    projects: [HOME_PROJECT, PRJ],
    path: '/tickets',
    routes: { '/api/projects/PRJ-1/tickets': () => json(tickets), ...routes },
  })
  act(() => selectProject('PRJ-1'))
  await screen.findByRole('grid', { name: 'Tickets' })
  return h
}

const PLAN = [
  ticket('TCK-1', { title: 'Delete sessions', status: 'running', progress: { done: 1, total: 2 } }),
  ticket('TCK-2', { title: 'Journal helper', status: 'done', parent: 'TCK-1' }),
  ticket('TCK-3', { title: 'HTTP endpoint', status: 'ready', parent: 'TCK-1', dependsOn: ['TCK-4'] }),
  ticket('TCK-4', { title: 'Runner change', status: 'running' }),
]

test('the tree shows subtickets under their parent with progress and waits', async () => {
  await openTickets(PLAN)
  expect(await screen.findByText('Delete sessions')).toBeInTheDocument()
  expect(screen.getByText('1/2 done')).toBeInTheDocument()
  expect(screen.getByText(/waits for TCK-4/)).toBeInTheDocument()
  expect(screen.queryByText('Journal helper')).not.toBeInTheDocument()
  await userEvent.click(screen.getByRole('radio', { name: 'All' }))
  expect(screen.getByText('Journal helper')).toBeInTheDocument()
  await userEvent.click(screen.getByRole('button', { name: 'Collapse TCK-1' }))
  expect(screen.queryByText('HTTP endpoint')).not.toBeInTheDocument()
})

test('a review subticket is tagged Review', async () => {
  const review = ticket('TCK-5', { title: 'Review: Delete sessions', status: 'ready', parent: 'TCK-1', review: true })
  await openTickets([...PLAN, review])
  expect(await screen.findByText('Review: Delete sessions')).toBeInTheDocument()
  const row = screen.getByText('Review: Delete sessions').closest<HTMLElement>('[role="row"]')!
  expect(within(row).getByText('Review')).toBeInTheDocument()
  const other = screen.getByText('HTTP endpoint').closest<HTMLElement>('[role="row"]')!
  expect(within(other).queryByText('Review')).not.toBeInTheDocument()
})

test('the collapse button is reached with Tab and works from the keyboard', async () => {
  await openTickets(PLAN)
  const row = screen.getByText('Delete sessions').closest<HTMLElement>('[role="row"]')!
  act(() => row.focus())
  await userEvent.tab()
  expect(screen.getByRole('button', { name: 'Collapse TCK-1' })).toHaveFocus()
  await userEvent.keyboard('{Enter}')
  expect(screen.getByRole('button', { name: 'Expand TCK-1' })).toBeInTheDocument()
  expect(screen.queryByText('HTTP endpoint')).not.toBeInTheDocument()
  expect(window.location.pathname).toBe('/tickets')
})

test('a row opens the ticket page', async () => {
  await openTickets(PLAN)
  await userEvent.click(await screen.findByText('Runner change'))
  expect(window.location.pathname).toBe('/task/TCK-4')
})

test('the new ticket dialog sends the form and shows a refusal', async () => {
  let created = 0
  const h = await openTickets(PLAN, {
    'POST /api/projects/PRJ-1/tickets': () => {
      created++
      return created === 1
        ? new Response('TCK-2 is a subticket and cannot have subtickets', { status: 409 })
        : new Response(JSON.stringify(ticket('TCK-5', { title: 'New one' })), { status: 201 })
    },
  })
  await userEvent.click(screen.getByRole('button', { name: 'New ticket' }))
  await userEvent.type(screen.getByLabelText('Title'), 'New one')
  fireEvent.change(screen.getByLabelText('Parent'), { target: { value: 'TCK-1' } })
  await userEvent.click(screen.getByRole('button', { name: 'Create ticket' }))
  expect(await screen.findByRole('alert')).toHaveTextContent('cannot have subtickets')
  await userEvent.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  const post = h.sent.filter((s) => s.method === 'POST').pop()
  expect(JSON.parse(post!.body)).toMatchObject({ title: 'New one', parent: 'TCK-1' })
})

// The multipart contract of TCK-12: one `ticket` field holding the same JSON
// the plain route takes, plus repeated `files` parts. jsdom will not put a
// FormData into a request body, so the parts are read off the fetch init.
const png = (name = 'shot.png', bytes = 4) =>
  new File([new Uint8Array(bytes)], name, { type: 'image/png' })

function ticketForm(h: Awaited<ReturnType<typeof openTickets>>, nth = 0): FormData {
  const post = h.inits.filter((s) => s.method === 'POST' && s.path === '/api/projects/PRJ-1/tickets')
  const body = post[nth]?.init.body
  expect(body).toBeInstanceOf(FormData)
  return body as FormData
}

test('a chosen document rides the create as a multipart ticket and files', async () => {
  const user = userEvent.setup()
  const h = await openTickets(PLAN, {
    'POST /api/projects/PRJ-1/tickets': () =>
      new Response(JSON.stringify(ticket('TCK-5', { title: 'With a file' })), { status: 201 }),
  })
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  await user.type(screen.getByLabelText('Title'), 'With a file')
  await user.type(screen.getByLabelText('Description (markdown)'), 'see the log')
  await user.upload(screen.getByLabelText('Attach files'), png('trace.png', 9))

  const chip = await screen.findByRole('list', { name: 'Attached files' })
  expect(within(chip).getByText('trace.png')).toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())

  const form = ticketForm(h)
  expect(JSON.parse(form.get('ticket') as string)).toMatchObject({
    title: 'With a file',
    body: 'see the log',
  })
  const parts = form.getAll('files')
  expect(parts).toHaveLength(1)
  expect(parts[0]).toBeInstanceOf(File)
  expect((parts[0] as File).name).toBe('trace.png')
})

// A screenshot from the clipboard has no name, so the draft mints one; the
// chip shows it and the daemon stores it.
test('a pasted screenshot is named, and a pasted document is left to the browser', async () => {
  const user = userEvent.setup()
  await openTickets(PLAN)
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  const box = screen.getByLabelText('Description (markdown)')
  await user.click(box)

  await user.paste({ getData: () => '', files: [png('', 3)], items: [], types: ['Files'] } as never)
  const chip = await screen.findByRole('list', { name: 'Attached files' })
  expect(within(chip).getByText('pasted-1.png')).toBeInTheDocument()

  // Text is not a file: the paste is not prevented, so the textarea keeps it.
  await user.paste({ getData: () => 'plain words', files: [], items: [], types: ['text/plain'] } as never)
  expect(box).toHaveValue('plain words')
  expect(within(screen.getByRole('list', { name: 'Attached files' })).queryByText('plain words')).toBeNull()
})

test('a file can be removed before sending, and cancelling sends nothing', async () => {
  const user = userEvent.setup()
  const h = await openTickets(PLAN)
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  await user.type(screen.getByLabelText('Title'), 'Dropped')
  await user.upload(screen.getByLabelText('Attach files'), png('keep.png'))
  await user.upload(screen.getByLabelText('Attach files'), png('drop.png'))
  await screen.findByText('keep.png')

  await user.click(screen.getByRole('button', { name: 'Remove drop.png' }))
  expect(screen.queryByText('drop.png')).not.toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'Cancel' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  expect(h.inits.filter((s) => s.method === 'POST' && s.path.endsWith('/tickets'))).toHaveLength(0)
})

// The refusal is about the ticket, not about what was typed: the text and the
// files stay so the second attempt is one click.
test('a refused create keeps the text and the files for a retry', async () => {
  const user = userEvent.setup()
  let created = 0
  const h = await openTickets(PLAN, {
    'POST /api/projects/PRJ-1/tickets': () => {
      created++
      return created === 1
        ? new Response('a ticket holds at most 8 files', { status: 400 })
        : new Response(JSON.stringify(ticket('TCK-5', { title: 'Retry' })), { status: 201 })
    },
  })
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  await user.type(screen.getByLabelText('Title'), 'Retry')
  await user.type(screen.getByLabelText('Description (markdown)'), 'typed once')
  await user.upload(screen.getByLabelText('Attach files'), png('shot.png'))
  await screen.findByText('shot.png')

  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  expect(await screen.findByRole('alert')).toHaveTextContent('at most 8 files')
  expect(screen.getByLabelText('Description (markdown)')).toHaveValue('typed once')
  expect(screen.getByText('shot.png')).toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  expect(ticketForm(h, 1).getAll('files')).toHaveLength(1)
})

test('the file cap is the daemon cap, and the picker refuses past it', async () => {
  const user = userEvent.setup()
  await openTickets(PLAN)
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  for (let i = 0; i < MAX_FILES; i++) {
    await user.upload(screen.getByLabelText('Attach files'), png(`f${i}.txt`, 1))
  }
  const chip = screen.getByRole('list', { name: 'Attached files' })
  expect(within(chip).getAllByRole('button', { name: /^Remove / })).toHaveLength(MAX_FILES)

  await user.upload(screen.getByLabelText('Attach files'), png('one-too-many.txt', 1))
  expect(await screen.findByRole('alert')).toHaveTextContent(`at most ${MAX_FILES} files`)
  expect(within(screen.getByRole('list', { name: 'Attached files' })).queryByText('one-too-many.txt')).toBeNull()
})

async function openTask(
  id: string,
  tickets: Ticket[],
  routes: Record<string, () => Response | Promise<Response>> = {},
  runs: Run[] = [],
) {
  const h = await mountApp({
    meta: META_TICKETS,
    projects: [HOME_PROJECT, PRJ],
    path: `/task/${id}`,
    project: 'PRJ-1',
    runs,
    routes: { '/api/projects/PRJ-1/tickets': () => json(tickets), ...routes },
  })
  await screen.findByRole('heading', { level: 1, name: tickets.find((t) => t.id === id)!.title })
  return h
}

test('a subticket page shows its parent, waits, blocks and only allowed moves', async () => {
  const tickets = [
    ...PLAN,
    ticket('TCK-5', { title: 'Trash button', status: 'ready', parent: 'TCK-1', dependsOn: ['TCK-3'] }),
  ]
  const h = await openTask('TCK-3', tickets, {
    'PATCH /api/projects/PRJ-1/tickets/TCK-3': () => json(ticket('TCK-3', { status: 'open' })),
  })
  expect(screen.getByRole('button', { name: '‹ TCK-1' })).toBeInTheDocument()
  expect(screen.getByText(/waits for TCK-4/)).toBeInTheDocument()
  expect(screen.getByRole('link', { name: 'TCK-5' })).toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'Back to open' })).toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'Reopen' })).not.toBeInTheDocument()
  await userEvent.click(screen.getByRole('button', { name: 'Back to open' }))
  const patchReq = h.sent.find((s) => s.method === 'PATCH')
  expect(JSON.parse(patchReq!.body)).toEqual({ status: 'open' })
})

test('adding a dependency that makes a cycle shows the daemon sentence', async () => {
  await openTask('TCK-4', PLAN, {
    'PATCH /api/projects/PRJ-1/tickets/TCK-4': () =>
      new Response('that makes a cycle: TCK-4 -> TCK-3 -> TCK-4', { status: 409 }),
  })
  fireEvent.change(screen.getByLabelText('Add dependency'), { target: { value: 'TCK-3' } })
  expect(await screen.findByRole('alert')).toHaveTextContent('makes a cycle')
})

// TCK-43: on a phone the ticket is one full-width column - header, tabs,
// description, then the metadata below it - and the very same nodes form the
// desktop side-by-side layout. So every control is drawn exactly once and the
// reading order puts the content before the metadata at any viewport. This
// pins that order and the single dependency picker; pixel alignment is a
// person's check, not the DOM's.
test('the tab switcher and description precede the metadata, with one dependency picker', async () => {
  await openTask('TCK-9', [
    ticket('TCK-8', { title: 'Parent ticket' }),
    ticket('TCK-9', { title: 'Sub with a description', parent: 'TCK-8', body: 'Read this full width.' }),
  ])
  const tabs = screen.getByRole('radiogroup', { name: 'What to show' })
  const description = screen.getByText('Read this full width.')
  const pickers = screen.getAllByLabelText('Add dependency')
  expect(pickers).toHaveLength(1)
  const metadata = pickers[0]!.closest('aside')!
  const precedes = (a: Element, b: Element) =>
    !!(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING)
  expect(precedes(tabs, metadata)).toBe(true)
  expect(precedes(description, metadata)).toBe(true)
})

test('a parent page lists its subtickets and has no status buttons', async () => {
  await openTask('TCK-1', PLAN)
  expect(screen.getByText('1/2 done')).toBeInTheDocument()
  expect(screen.getByText('HTTP endpoint')).toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'Add subticket' })).toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'Close' })).not.toBeInTheDocument()
  expect(screen.getByText('1 of 2 done')).toBeInTheDocument()
})

test('a subticket shows its parent progress and cannot be split; a top-level ticket can', async () => {
  await openTask('TCK-3', PLAN)
  expect(screen.getByText('1 of 2 done')).toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'Add subticket' })).not.toBeInTheDocument()
  act(() => navigate({ screen: 'task', id: 'TCK-4' }))
  expect(await screen.findByRole('button', { name: 'Add subticket' })).toBeInTheDocument()
})

test('a draft comment does not follow to another ticket', async () => {
  await openTask('TCK-3', PLAN)
  await userEvent.click(screen.getByRole('radio', { name: /Discussion/ }))
  await userEvent.type(screen.getByLabelText('Comment'), 'half typed')
  await userEvent.click(screen.getByRole('link', { name: 'TCK-4' }))
  await screen.findByRole('heading', { level: 1, name: 'Runner change' })
  await userEvent.click(screen.getByRole('radio', { name: /Discussion/ }))
  expect(screen.getByLabelText('Comment')).toHaveValue('')
})

test('a comment is sent and the discussion shows who wrote what', async () => {
  const withComments = PLAN.map((t) =>
    t.id === 'TCK-4'
      ? { ...t, by: 'run RUN-12', comments: [{ at: '2026-10-09T10:00:00Z', by: 'run RUN-12', text: 'Split from TCK-1.' }] }
      : t,
  )
  const h = await openTask('TCK-4', withComments, {
    'POST /api/projects/PRJ-1/tickets/TCK-4/comments': () =>
      new Response(JSON.stringify(withComments[3]), { status: 201 }),
  })
  expect(screen.getByText(/created by run RUN-12/)).toBeInTheDocument()
  await userEvent.click(screen.getByRole('radio', { name: /Discussion/ }))
  expect(screen.getByText('Split from TCK-1.')).toBeInTheDocument()
  await userEvent.type(screen.getByLabelText('Comment'), 'Keep the 404')
  await userEvent.click(screen.getByRole('button', { name: 'Send comment' }))
  await waitFor(() => expect(h.sent.some((s) => s.path.endsWith('/comments'))).toBe(true))
})

// The description area shows the ticket's saved files even when the body is
// empty: a raster image inline with its name, everything else as a download
// link. The URL is built from the current project and this ticket's id.
test('the description shows saved attachments: a PNG inline and a document as a link', async () => {
  await openTask('TCK-8', [
    ticket('TCK-8', {
      title: 'With files',
      attachments: [
        { id: 'att-1', name: 'screenshot.png', size: 1024, mediaType: 'image/png' },
        { id: 'att-2', name: 'notes.txt', size: 12, mediaType: 'text/plain' },
      ],
    }),
  ])
  const files = screen.getByRole('group', { name: 'Attachments' })
  const img = within(files).getByRole('img', { name: 'screenshot.png' })
  expect(img).toHaveAttribute('src', '/api/projects/PRJ-1/tickets/TCK-8/attachments/att-1')
  expect(within(files).getByRole('link', { name: 'notes.txt' })).toHaveAttribute(
    'href',
    '/api/projects/PRJ-1/tickets/TCK-8/attachments/att-2',
  )
  // The image link carries the name too, so the download keeps it.
  expect(img.closest('a')).toHaveAttribute('download', 'screenshot.png')
  // An empty body with files is not "No description.".
  expect(screen.queryByText('No description.')).not.toBeInTheDocument()
})

test('an old ticket without attachments shows no empty block', async () => {
  await openTask('TCK-4', PLAN)
  expect(screen.queryByRole('group', { name: 'Attachments' })).not.toBeInTheDocument()
  expect(screen.getByText('No description.')).toBeInTheDocument()
})

test('an unknown ticket says so', async () => {
  await mountApp({ meta: META_TICKETS, projects: [HOME_PROJECT, PRJ], path: '/task/TCK-99', project: 'PRJ-1' })
  expect(await screen.findByText('No such ticket.')).toBeInTheDocument()
})

test('a deep link waits for the first read before saying a ticket is missing', async () => {
  let answer: (r: Response) => void = () => {}
  await mountApp({
    meta: META_TICKETS,
    projects: [HOME_PROJECT, PRJ],
    path: '/task/TCK-99',
    project: 'PRJ-1',
    routes: { '/api/projects/PRJ-1/tickets': () => new Promise<Response>((r) => (answer = r)) },
  })
  expect(await screen.findByText('Loading tickets…')).toBeInTheDocument()
  expect(screen.queryByText('No such ticket.')).not.toBeInTheDocument()
  await act(() => Promise.resolve(answer(json(PLAN))))
  expect(await screen.findByText('No such ticket.')).toBeInTheDocument()
})

test("a parent's dependencies show on its page and hold its subtickets back", async () => {
  const tickets = [
    ...PLAN.map((t) => (t.id === 'TCK-1' ? { ...t, dependsOn: ['TCK-6'] } : t)),
    ticket('TCK-6', { title: 'Schema' }),
  ]
  await openTask('TCK-1', tickets)
  expect(screen.getByRole('button', { name: 'Stop waiting for TCK-6' })).toBeInTheDocument()
  act(() => navigate({ screen: 'task', id: 'TCK-3' }))
  expect(await screen.findByText('⧗ waits for TCK-4, TCK-6')).toBeInTheDocument()
})

test('the new ticket dialog does not offer done or closed tickets to wait for', async () => {
  const user = userEvent.setup()
  await openTickets([
    ...PLAN,
    ticket('TCK-9', { title: 'Retired', status: 'closed' }),
  ])
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  const waits = screen.getByRole('combobox', { name: 'Waits for' })
  await user.click(waits)
  const list = await screen.findByRole('listbox', { name: 'Matching tickets' })
  const options = () => within(list).getAllByRole('option').map((o) => o.textContent)
  // TCK-2 is done and TCK-9 is closed, so neither is offered; TCK-4 is.
  expect(options().join(' ')).not.toContain('TCK-2')
  expect(options().join(' ')).not.toContain('TCK-9')
  expect(options().join(' ')).toContain('TCK-4')
})

test('a new subticket cannot wait for its own parent', async () => {
  const user = userEvent.setup()
  await openTask('TCK-4', PLAN)
  await user.click(screen.getByRole('button', { name: 'Add subticket' }))
  const waits = screen.getByRole('combobox', { name: 'Waits for' })
  await user.click(waits)
  const list = await screen.findByRole('listbox', { name: 'Matching tickets' })
  expect(within(list).getAllByRole('option').map((o) => o.textContent).join(' ')).not.toContain('TCK-4')
})

// The picker searches every ticket of the project, not the rows the table
// happens to show: the ready filter hides TCK-4, yet it is findable by its id
// digits, and TCK-3 by a title fragment in another case.
test('the waits-for picker searches ids and titles beyond the table filter and sends the exact selection', async () => {
  const user = userEvent.setup()
  const h = await openTickets(PLAN, {
    'POST /api/projects/PRJ-1/tickets': () =>
      new Response(JSON.stringify(ticket('TCK-5', { title: 'New one' })), { status: 201 }),
  })
  // The ready filter leaves only TCK-3 on the table; the picker ignores it.
  await user.click(screen.getByRole('radio', { name: 'Ready' }))
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  await user.type(screen.getByLabelText('Title'), 'New one')

  const waits = screen.getByRole('combobox', { name: 'Waits for' })
  await user.click(waits)
  // "4" finds TCK-4 by id digits although the ready filter hides it.
  await user.type(waits, '4')
  let list = await screen.findByRole('listbox', { name: 'Matching tickets' })
  expect(within(list).getByRole('option', { name: /TCK-4/ })).toBeInTheDocument()
  // "endpoint" finds TCK-3 by a title fragment in another case; the query is
  // cleared after each pick, so this is a fresh search.
  await user.clear(waits)
  await user.type(waits, 'endpoint')
  list = await screen.findByRole('listbox', { name: 'Matching tickets' })
  expect(within(list).getByRole('option', { name: /TCK-3/ })).toBeInTheDocument()

  await user.click(within(list).getByRole('option', { name: /TCK-3/ }))
  // The chosen ticket leaves the suggestions, so no duplicate can be picked.
  list = await screen.findByRole('listbox', { name: 'Matching tickets' })
  expect(within(list).queryByRole('option', { name: /TCK-3/ })).not.toBeInTheDocument()
  await user.type(waits, '4')
  list = await screen.findByRole('listbox', { name: 'Matching tickets' })
  await user.click(within(list).getByRole('option', { name: /TCK-4/ }))

  const chosen = screen.getByRole('list', { name: 'Waiting for' })
  expect(within(chosen).getAllByRole('button', { name: /^Remove / }).map((b) => b.getAttribute('aria-label'))).toEqual([
    'Remove TCK-3',
    'Remove TCK-4',
  ])
  await user.click(within(chosen).getByRole('button', { name: 'Remove TCK-4' }))
  expect(within(screen.getByRole('list', { name: 'Waiting for' })).queryByText('TCK-4')).not.toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  const post = h.sent.filter((s) => s.method === 'POST').pop()
  expect(JSON.parse(post!.body)).toMatchObject({ title: 'New one', dependsOn: ['TCK-3'] })
})

test('the waits-for picker works from the keyboard without closing or submitting the dialog', async () => {
  const user = userEvent.setup()
  const h = await openTickets(PLAN)
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  await user.type(screen.getByLabelText('Title'), 'Keyboard')
  const waits = screen.getByRole('combobox', { name: 'Waits for' })
  await user.click(waits)
  await user.keyboard('{Escape}')
  expect(screen.queryByRole('listbox', { name: 'Matching tickets' })).not.toBeInTheDocument()
  expect(screen.getByRole('dialog')).toBeInTheDocument()
  await user.keyboard('{ArrowDown}')
  const list = await screen.findByRole('listbox', { name: 'Matching tickets' })
  const second = within(list).getAllByRole('option')[1]!
  await user.keyboard('{ArrowDown}{Enter}')
  const chosen = second.textContent.match(/TCK-\d+/)?.[0] ?? ''
  expect(within(screen.getByRole('list', { name: 'Waiting for' })).getByText(chosen)).toBeInTheDocument()
  expect(screen.getByRole('dialog')).toBeInTheDocument()
  expect(h.sent.filter((s) => s.method === 'POST' && s.path.endsWith('/tickets'))).toHaveLength(0)
})

test('the palette opens a ticket found by its title', async () => {
  await openTickets(PLAN)
  await userEvent.keyboard('{Control>}k{/Control}')
  const palette = await screen.findByRole('dialog', { name: 'Command palette' })
  await userEvent.keyboard('Runner change')
  expect(within(palette).getAllByRole('option')[0]).toHaveTextContent('TCK-4 · Runner change')
  await userEvent.keyboard('{Enter}')
  await waitFor(() => expect(window.location.pathname).toBe('/task/TCK-4'))
})

test('the dependency picker leaves out own subtickets, own parent and done tickets', async () => {
  const options = () => Array.from(screen.getByLabelText('Add dependency').querySelectorAll('option')).map((o) => o.value)
  await openTask('TCK-1', PLAN)
  expect(options()).toEqual(['', 'TCK-4'])
  act(() => navigate({ screen: 'task', id: 'TCK-3' }))
  // TCK-2 is done, so it is not offered as a dependency.
  await waitFor(() => expect(options()).toEqual(['']))
})

const RUN5: Run = {
  id: 'RUN-5', mode: 'autonomous', title: 'TCK-4: Runner change', status: 'open', live: true,
  running: true, ticketId: 'TCK-4', created: '2026-10-09T10:00:00Z', updated: '2026-10-09T10:00:00Z',
}

test('Run is offered only on a runnable ticket and starts it', async () => {
  const tickets = PLAN.map((t) => (t.id === 'TCK-4' ? { ...t, status: 'ready' as const, runnable: true } : t))
  const h = await openTask('TCK-4', tickets, {
    'POST /api/projects/PRJ-1/tickets/TCK-4/run': () => new Response(JSON.stringify(RUN5), { status: 201 }),
  })
  await userEvent.click(screen.getByRole('button', { name: 'Run' }))
  await waitFor(() =>
    expect(h.sent.some((s) => s.method === 'POST' && s.path === '/api/projects/PRJ-1/tickets/TCK-4/run')).toBe(true),
  )
  act(() => navigate({ screen: 'task', id: 'TCK-3' }))
  await screen.findByRole('heading', { level: 1, name: 'HTTP endpoint' })
  expect(screen.queryByRole('button', { name: 'Run' })).not.toBeInTheDocument()
})

test('a running ticket stops its run, and the runs tab links each run', async () => {
  const tickets = PLAN.map((t) => (t.id === 'TCK-4' ? { ...t, runs: ['RUN-5'] } : t))
  const h = await openTask(
    'TCK-4',
    tickets,
    { 'POST /api/runs/RUN-5/stop': () => new Response(null, { status: 204 }) },
    [RUN5],
  )
  await userEvent.click(screen.getByRole('button', { name: 'Stop' }))
  await waitFor(() => expect(h.sent.some((s) => s.path === '/api/runs/RUN-5/stop')).toBe(true))
  await userEvent.click(screen.getByRole('radio', { name: /Runs/ }))
  const list = screen.getByRole('list', { name: 'Runs' })
  expect(within(list).getByText('running')).toBeInTheDocument()
  await userEvent.click(within(list).getByRole('link', { name: 'RUN-5' }))
  expect(window.location.pathname).toBe('/run/RUN-5')
})

test('a ticket blocked on a merge offers Retry merge and Stop, and shows why it still cannot', async () => {
  const tickets = PLAN.map((t) =>
    t.id === 'TCK-4' ? { ...t, status: 'blocked' as const, mergePending: true, runs: ['RUN-5'] } : t,
  )
  await openTask(
    'TCK-4',
    tickets,
    {
      'POST /api/projects/PRJ-1/tickets/TCK-4/merge': () =>
        new Response('the main checkout has uncommitted changes', { status: 409 }),
    },
    [{ ...RUN5, running: false }],
  )
  expect(screen.getByRole('button', { name: 'Stop' })).toBeInTheDocument()
  const note = screen.getByRole('note', { name: 'Why it is blocked' })
  expect(note).toHaveTextContent('Use Retry merge.')
  expect(note).not.toHaveTextContent('Mark ready')
  await userEvent.click(screen.getByRole('button', { name: 'Retry merge' }))
  expect(await screen.findByRole('alert')).toHaveTextContent('uncommitted changes')
  act(() => navigate({ screen: 'task', id: 'TCK-2' }))
  await screen.findByRole('heading', { level: 1, name: 'Journal helper' })
  expect(screen.queryByRole('button', { name: 'Retry merge' })).not.toBeInTheDocument()
})

const RUN6: Run = { ...RUN5, id: 'RUN-6', title: 'Plan TCK-6: Big goal', running: false, ticketId: 'TCK-6' }
const REVIEW = [
  ticket('TCK-6', { title: 'Big goal', status: 'review', runs: ['RUN-6'], progress: { done: 0, total: 2 } }),
  ticket('TCK-7', { title: 'Schema', parent: 'TCK-6', by: 'run RUN-6' }),
  ticket('TCK-8', { title: 'Handler', parent: 'TCK-6', by: 'run RUN-6', dependsOn: ['TCK-7'] }),
]

test('Plan is offered on an open top-level ticket without subtickets and starts a planner', async () => {
  const h = await openTask('TCK-6', [...PLAN, ticket('TCK-6', { title: 'Big goal' })], {
    'POST /api/projects/PRJ-1/tickets/TCK-6/plan': () => new Response(JSON.stringify(RUN6), { status: 201 }),
  })
  await userEvent.click(screen.getByRole('button', { name: 'Plan' }))
  await waitFor(() =>
    expect(h.sent.some((s) => s.method === 'POST' && s.path === '/api/projects/PRJ-1/tickets/TCK-6/plan')).toBe(true),
  )
  act(() => navigate({ screen: 'task', id: 'TCK-1' }))
  await screen.findByRole('heading', { level: 1, name: 'Delete sessions' })
  expect(screen.queryByRole('button', { name: 'Plan' })).not.toBeInTheDocument()
  act(() => navigate({ screen: 'task', id: 'TCK-3' }))
  await screen.findByRole('heading', { level: 1, name: 'HTTP endpoint' })
  expect(screen.queryByRole('button', { name: 'Plan' })).not.toBeInTheDocument()
})

test('a plan in review is approved, or rejected with a reason', async () => {
  const h = await openTask(
    'TCK-6',
    REVIEW,
    {
      'POST /api/projects/PRJ-1/tickets/TCK-6/approve': () =>
        new Response("TCK-6's plan has no subtickets; revise or reject it", { status: 409 }),
      'POST /api/projects/PRJ-1/tickets/TCK-6/reject': () => json(ticket('TCK-6', { title: 'Big goal' })),
    },
    [RUN6],
  )
  expect(screen.getByRole('button', { name: 'Stop' })).toBeInTheDocument()
  await userEvent.click(screen.getByRole('button', { name: 'Approve' }))
  expect(await screen.findByRole('alert')).toHaveTextContent('has no subtickets')
  await userEvent.click(screen.getByRole('button', { name: 'Reject' }))
  expect(screen.getByRole('button', { name: 'Reject plan' })).toBeDisabled()
  await userEvent.type(screen.getByLabelText('Reason'), 'too big')
  await userEvent.click(screen.getByRole('button', { name: 'Reject plan' }))
  await waitFor(() => expect(screen.queryByLabelText('Reason')).not.toBeInTheDocument())
  const sent = h.sent.find((s) => s.path === '/api/projects/PRJ-1/tickets/TCK-6/reject')
  expect(JSON.parse(sent!.body)).toEqual({ reason: 'too big' })
})

test('Revise sends the feedback from the keyboard, and Escape closes the box', async () => {
  const h = await openTask(
    'TCK-6',
    REVIEW,
    { 'POST /api/projects/PRJ-1/tickets/TCK-6/revise': () => json(REVIEW[0]) },
    [RUN6],
  )
  await userEvent.click(screen.getByRole('button', { name: 'Reject' }))
  await userEvent.type(screen.getByLabelText('Reason'), '{Escape}')
  expect(screen.queryByLabelText('Reason')).not.toBeInTheDocument()
  await userEvent.click(screen.getByRole('button', { name: 'Revise' }))
  await userEvent.type(screen.getByLabelText('Feedback'), 'Add a migration.')
  await userEvent.keyboard('{Control>}{Enter}{/Control}')
  await waitFor(() => expect(h.sent.some((s) => s.path === '/api/projects/PRJ-1/tickets/TCK-6/revise')).toBe(true))
  const sent = h.sent.find((s) => s.path === '/api/projects/PRJ-1/tickets/TCK-6/revise')
  expect(JSON.parse(sent!.body)).toEqual({ text: 'Add a migration.' })
})

test('a draft subticket page offers no status moves', async () => {
  await openTask('TCK-7', REVIEW, {}, [RUN6])
  expect(screen.queryByRole('button', { name: 'Mark ready' })).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'Close' })).not.toBeInTheDocument()
})

test('a ticket being planned offers Stop but no decisions, and no new subtickets', async () => {
  const planning = REVIEW.map((t) => (t.id === 'TCK-6' ? { ...t, status: 'planning' as const } : t))
  await openTask('TCK-6', planning, {}, [{ ...RUN6, running: true }])
  expect(screen.getByRole('button', { name: 'Stop' })).toBeInTheDocument()
  for (const name of ['Approve', 'Reject', 'Revise', 'Plan', 'Add subticket']) {
    expect(screen.queryByRole('button', { name })).not.toBeInTheDocument()
  }
})

test('a plan in review asks for a decision and still allows adding a subticket', async () => {
  await openTask('TCK-6', REVIEW, {}, [RUN6])
  const next = screen.getByRole('region', { name: 'Next step' })
  expect(within(next).getByRole('heading', { name: 'Your review is needed' })).toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'Add subticket' })).toBeInTheDocument()
})

test('the subtickets of a plan in progress or in review are drafts', async () => {
  await openTask('TCK-6', [...PLAN, ...REVIEW], {}, [RUN6])
  expect(screen.getAllByText('Draft')).toHaveLength(2)
  act(() => navigate({ screen: 'task', id: 'TCK-1' }))
  await screen.findByRole('heading', { level: 1, name: 'Delete sessions' })
  expect(screen.queryByText('Draft')).not.toBeInTheDocument()
})

test('Needs you lists the blocked tickets and the plans in review', async () => {
  await openTickets([...PLAN, ticket('TCK-9', { title: 'Stuck one', status: 'blocked' }), ...REVIEW])
  await userEvent.click(screen.getByRole('radio', { name: 'Needs you' }))
  expect(screen.getByText('Stuck one')).toBeInTheDocument()
  expect(screen.getByText('Big goal')).toBeInTheDocument()
  expect(screen.queryByText('Runner change')).not.toBeInTheDocument()
  expect(screen.queryByText('Schema')).not.toBeInTheDocument()
})

test('the dispatcher controls set slots, pause and resume, and count running tickets', async () => {
  let prj = { ...PRJ, slots: 2, paused: false }
  const h = await openTickets(PLAN, {
    '/api/projects': () => json([HOME_PROJECT, prj]),
    'PATCH /api/projects/PRJ-1': () => {
      prj = { ...prj, ...(JSON.parse(h.sent[h.sent.length - 1]?.body ?? '{}') as object) }
      return json(prj)
    },
  })
  expect(await screen.findByText('1 of 2 running')).toBeInTheDocument()
  expect(screen.getByLabelText('Slots')).toHaveValue('2')
  expect(screen.queryByText('Paused')).not.toBeInTheDocument()

  await userEvent.selectOptions(screen.getByLabelText('Slots'), '3')
  expect(await screen.findByText('1 of 3 running')).toBeInTheDocument()
  await userEvent.click(screen.getByRole('button', { name: 'Pause' }))
  expect(await screen.findByText('Paused')).toBeInTheDocument()
  await userEvent.click(screen.getByRole('button', { name: 'Resume' }))
  await waitFor(() => expect(screen.queryByText('Paused')).not.toBeInTheDocument())
  await userEvent.click(screen.getByRole('checkbox', { name: 'Shell' }))
  await waitFor(() => expect(screen.getByRole('checkbox', { name: 'Shell' })).toBeChecked())

  const patches = h.sent
    .filter((s) => s.method === 'PATCH')
    .map((s) => JSON.parse(s.body) as unknown)
  expect(patches).toEqual([{ slots: 3 }, { paused: true }, { paused: false }, { shell: true }])
})

// TCK-41: the toolbar stacks into rows on phones through layout classes
// alone - every control is still drawn exactly once, so each accessible name
// stays unique at any viewport. Pixel alignment is a person's check, not the
// DOM's: this counts the controls, it does not measure them.
test('a selected project exposes one create action, one filter field and one set of dispatch controls', async () => {
  await openTickets(PLAN, {
    '/api/projects': () => json([HOME_PROJECT, { ...PRJ, slots: 2 }]),
  })
  expect(screen.getAllByRole('button', { name: 'New ticket' })).toHaveLength(1)
  expect(screen.getAllByRole('textbox', { name: 'Filter tickets' })).toHaveLength(1)
  expect(screen.getAllByRole('combobox', { name: 'Slots' })).toHaveLength(1)
  expect(screen.getAllByRole('checkbox', { name: 'Shell' })).toHaveLength(1)
  expect(screen.getAllByRole('button', { name: /^(Pause|Resume)$/ })).toHaveLength(1)
})

// TCK-30: the automation marks. A top-level form opens with both on; a
// subticket form opens with both off and disabled; unchecking the plan
// disables and clears the approve mark; both effective values ride the POST.
test('the new ticket form opens with both automation marks on and sends them', async () => {
  const user = userEvent.setup()
  const h = await openTickets(PLAN, {
    'POST /api/projects/PRJ-1/tickets': () =>
      new Response(JSON.stringify(ticket('TCK-5', { title: 'New one' })), { status: 201 }),
  })
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  const plan = screen.getByRole('checkbox', { name: /Auto-plan/ })
  const approve = screen.getByRole('checkbox', { name: /Auto-approve/ })
  expect(plan).toBeChecked()
  expect(approve).toBeChecked()
  expect(approve).toBeEnabled()
  await user.type(screen.getByLabelText('Title'), 'New one')
  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  expect(JSON.parse(h.sent.filter((s) => s.method === 'POST').pop()!.body)).toMatchObject({
    autoPlan: true,
    autoApprove: true,
  })
})

test('unchecking auto-plan disables and clears auto-approve, and the POST carries false', async () => {
  const user = userEvent.setup()
  const h = await openTickets(PLAN, {
    'POST /api/projects/PRJ-1/tickets': () =>
      new Response(JSON.stringify(ticket('TCK-5', { title: 'New one' })), { status: 201 }),
  })
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  await user.type(screen.getByLabelText('Title'), 'New one')
  await user.click(screen.getByRole('checkbox', { name: /Auto-plan/ }))
  const approve = screen.getByRole('checkbox', { name: /Auto-approve/ })
  expect(approve).not.toBeChecked()
  expect(approve).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  expect(JSON.parse(h.sent.filter((s) => s.method === 'POST').pop()!.body)).toMatchObject({
    autoPlan: false,
    autoApprove: false,
  })
})

test('choosing a parent disables both automation marks and sends them off', async () => {
  const user = userEvent.setup()
  const h = await openTickets(PLAN, {
    'POST /api/projects/PRJ-1/tickets': () =>
      new Response(JSON.stringify(ticket('TCK-5', { title: 'New one' })), { status: 201 }),
  })
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  await user.type(screen.getByLabelText('Title'), 'New one')
  fireEvent.change(screen.getByLabelText('Parent'), { target: { value: 'TCK-1' } })
  expect(screen.getByRole('checkbox', { name: /Auto-plan/ })).toBeDisabled()
  expect(screen.getByRole('checkbox', { name: /Auto-approve/ })).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  expect(JSON.parse(h.sent.filter((s) => s.method === 'POST').pop()!.body)).toMatchObject({
    parent: 'TCK-1',
    autoPlan: false,
    autoApprove: false,
  })
})

test('a subticket form opens with both automation marks off and disabled', async () => {
  const user = userEvent.setup()
  const h = await openTask('TCK-4', PLAN, {
    'POST /api/projects/PRJ-1/tickets': () =>
      new Response(JSON.stringify(ticket('TCK-5', { title: 'Sub', parent: 'TCK-4' })), { status: 201 }),
  })
  await user.click(screen.getByRole('button', { name: 'Add subticket' }))
  const dialog = screen.getByRole('dialog')
  const plan = within(dialog).getByRole('checkbox', { name: /Auto-plan/ })
  const approve = within(dialog).getByRole('checkbox', { name: /Auto-approve/ })
  expect(plan).not.toBeChecked()
  expect(plan).toBeDisabled()
  expect(approve).not.toBeChecked()
  expect(approve).toBeDisabled()
  await user.type(screen.getByLabelText('Title'), 'Sub')
  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  expect(JSON.parse(h.sent.filter((s) => s.method === 'POST').pop()!.body)).toMatchObject({
    parent: 'TCK-4',
    autoPlan: false,
    autoApprove: false,
  })
})

test('the create with files carries the automation marks in the ticket part', async () => {
  const user = userEvent.setup()
  const h = await openTickets(PLAN, {
    'POST /api/projects/PRJ-1/tickets': () =>
      new Response(JSON.stringify(ticket('TCK-5', { title: 'With a file' })), { status: 201 }),
  })
  await user.click(screen.getByRole('button', { name: 'New ticket' }))
  await user.type(screen.getByLabelText('Title'), 'With a file')
  await user.upload(screen.getByLabelText('Attach files'), png('trace.png', 9))
  await user.click(screen.getByRole('checkbox', { name: /Auto-approve/ }))
  await user.click(screen.getByRole('button', { name: 'Create ticket' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
  const form = ticketForm(h)
  expect(JSON.parse(form.get('ticket') as string)).toMatchObject({
    title: 'With a file',
    autoPlan: true,
    autoApprove: false,
  })
  expect(form.getAll('files')).toHaveLength(1)
})

test('the card shows the saved auto-approve, toggles it through PATCH, and shows a refusal', async () => {
  const user = userEvent.setup()
  const h = await openTask('TCK-4', [ticket('TCK-4', { autoPlan: true, autoApprove: false })], {
    'PATCH /api/projects/PRJ-1/tickets/TCK-4': () =>
      new Response('auto-approve needs auto-plan', { status: 409 }),
  })
  const box = screen.getByRole('checkbox', { name: /Auto-approve/ })
  expect(box).not.toBeChecked()
  expect(box).toBeEnabled()
  await user.click(box)
  expect(await screen.findByRole('alert')).toHaveTextContent('auto-approve needs auto-plan')
  expect(box).not.toBeChecked()
  const patch = h.sent.find((s) => s.method === 'PATCH')
  expect(JSON.parse(patch!.body)).toEqual({ autoApprove: true })
})

test('the card turns auto-approve off through PATCH, and a ticket without auto-plan cannot', async () => {
  const user = userEvent.setup()
  // The list route serves the saved state, so the refresh after the PATCH
  // shows what the daemon kept, not what was clicked.
  let saved = ticket('TCK-4', { title: 'Runner change', autoPlan: true, autoApprove: true })
  const noPlan = ticket('TCK-3', { title: 'HTTP endpoint', status: 'ready' })
  const h = await openTask('TCK-4', [saved, noPlan], {
    '/api/projects/PRJ-1/tickets': () => json([saved, noPlan]),
    'PATCH /api/projects/PRJ-1/tickets/TCK-4': () => {
      saved = { ...saved, autoApprove: false }
      return json(saved)
    },
  })
  const box = screen.getByRole('checkbox', { name: /Auto-approve/ })
  expect(box).toBeChecked()
  await user.click(box)
  await waitFor(() => expect(h.sent.some((s) => s.method === 'PATCH')).toBe(true))
  const patch = h.sent.find((s) => s.method === 'PATCH')
  expect(JSON.parse(patch!.body)).toEqual({ autoApprove: false })
  // The refreshed list carries the saved state, not the clicked one.
  await waitFor(() => expect(screen.getByRole('checkbox', { name: /Auto-approve/ })).not.toBeChecked())

  act(() => navigate({ screen: 'task', id: 'TCK-3' }))
  await screen.findByRole('heading', { level: 1, name: 'HTTP endpoint' })
  const plain = screen.getByRole('checkbox', { name: /Auto-approve/ })
  expect(plain).not.toBeChecked()
  expect(plain).toBeDisabled()
  expect(screen.getByText(/Needs auto-plan/)).toBeInTheDocument()
})

test('a daemon that gives every project the shell shows the switch on and fixed', async () => {
  await openTickets(PLAN, { '/api/projects': () => json([HOME_PROJECT, { ...PRJ, shellForced: true }]) })
  const shell = await screen.findByRole('checkbox', { name: 'Shell' })
  expect(shell).toBeChecked()
  expect(shell).toBeDisabled()
})

test('a refused slot count shows the sentence; with no project there are no controls', async () => {
  await openTickets(PLAN, {
    'PATCH /api/projects/PRJ-1': () =>
      new Response('slots must be between 0 and 8', { status: 400 }),
  })
  await userEvent.selectOptions(screen.getByLabelText('Slots'), '5')
  expect(await screen.findByRole('alert')).toHaveTextContent('slots must be between 0 and 8')
  expect(screen.queryByText(/ of \d+ running$/)).not.toBeInTheDocument()
  act(() => selectProject(''))
  expect(await screen.findByText('Tickets need a project.')).toBeInTheDocument()
  expect(screen.queryByLabelText('Slots')).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'Pause' })).not.toBeInTheDocument()
})

test('a blocked ticket says on top what its last run needs, and its parent points to it', async () => {
  const tickets = [
    ticket('TCK-1', { title: 'Roadmap', status: 'blocked' }),
    ticket('TCK-2', {
      title: 'Audit access',
      status: 'blocked',
      parent: 'TCK-1',
      comments: [
        { at: '2026-11-30T12:00:00Z', by: 'aigem', text: 'An older note.' },
        { at: '2026-11-30T12:01:00Z', by: 'you', text: 'Any news?' },
        { at: '2026-11-30T12:02:00Z', by: 'aigem', text: 'Needs an **empty folder** for the demo.' },
      ],
    }),
  ]
  await openTask('TCK-2', tickets)
  const note = screen.getByRole('note', { name: 'Why it is blocked' })
  expect(within(note).getByRole('heading', { name: 'What you need to do' })).toBeInTheDocument()
  expect(note).toHaveTextContent('Read the blocker details below.')
  expect(note).toHaveTextContent('then use Mark ready and Run.')
  const details = within(note).getByText('Blocker details').closest('details')
  expect(details).not.toHaveAttribute('open')
  expect(details).toHaveTextContent('Needs an empty folder for the demo.')
  expect(note).not.toHaveTextContent('An older note.')
  act(() => navigate({ screen: 'task', id: 'TCK-1' }))
  const parent = await screen.findByRole('note', { name: 'Why it is blocked' })
  expect(within(parent).getByRole('heading', { name: 'No action on this ticket' })).toBeInTheDocument()
  expect(parent).not.toHaveTextContent('Mark ready')
  await userEvent.click(within(parent).getByRole('button', { name: /TCK-2/ }))
  await screen.findByRole('heading', { level: 1, name: 'Audit access' })
})

test('a blocked ticket whose run says how to unblock it shows those steps first', async () => {
  const text = '**Blocked:** The demo folder is missing.\n\n**To unblock:**\n1. Create an empty demo folder.'
  await openTask('TCK-2', [
    ticket('TCK-2', { status: 'blocked', comments: [{ at: '2026-12-07T12:00:00Z', by: 'aigem', text }] }),
  ])
  const note = screen.getByRole('note', { name: 'Why it is blocked' })
  expect(within(note).getByRole('heading', { name: 'What you need to do' })).toBeInTheDocument()
  expect(within(note).getByRole('listitem')).toHaveTextContent('Create an empty demo folder.')
  expect(note).toHaveTextContent(
    'When done: Write your answer in Discussion if it needs one, then use Mark ready and Run.',
  )
  expect(within(note).queryByText('Blocker details')).not.toBeInTheDocument()
})

test('a blocked ticket whose run is still live offers a reply in the run or a fresh run', async () => {
  await openTask(
    'TCK-4',
    [
      ticket('TCK-4', {
        status: 'blocked',
        runs: ['RUN-5'],
        comments: [{ at: '2026-12-07T12:00:00Z', by: 'aigem', text: 'Which database should I use?' }],
      }),
    ],
    {},
    [{ ...RUN5, running: false }],
  )
  const note = screen.getByRole('note', { name: 'Why it is blocked' })
  expect(note).toHaveTextContent(
    'Reply in the run on the Runs tab to continue where it stopped, or write in Discussion and use Mark ready',
  )
})

test('a blocked draft subticket offers no action and shows its blocker open', async () => {
  await openTask('TCK-2', [
    ticket('TCK-1', { status: 'planning' }),
    ticket('TCK-2', {
      status: 'blocked',
      parent: 'TCK-1',
      comments: [{ at: '2026-12-07T12:00:00Z', by: 'aigem', text: 'the daemon restarted' }],
    }),
  ])
  const note = screen.getByRole('note', { name: 'Why it is blocked' })
  const heading = within(note).getByRole('heading', { name: 'No ticket action until the blocker is resolved' })
  expect(heading).toBeInTheDocument()
  expect(within(note).queryByRole('list')).not.toBeInTheDocument()
  expect(within(note).getByText('Blocker details').closest('details')).toHaveAttribute('open')
})

test('a completed prerequisite is not presented as the cause of a blocked ticket', async () => {
  await openTask('TCK-6', [
    ticket('TCK-4', { status: 'done' }),
    ticket('TCK-6', { status: 'blocked', dependsOn: ['TCK-4'] }),
  ])
  expect(screen.getByText('Status:').parentElement).toHaveTextContent('blocked')
  expect(screen.getByText('Done · not blocking').parentElement).toContainElement(screen.getByRole('link', { name: 'TCK-4' }))
  expect(screen.queryByText(/waits for TCK-4/)).not.toBeInTheDocument()
  expect(within(screen.getByRole('group', { name: 'Ticket actions' })).getByRole('button', { name: 'Mark done' })).toBeInTheDocument()
})

test('the sidebar counts the tickets that need you, and a newly blocked one is announced', async () => {
  let blocked = false
  const h = await openTickets([], {
    '/api/projects/PRJ-1/tickets': () =>
      json([
        ticket('TCK-1', { status: 'review' }),
        ticket('TCK-2', { status: blocked ? 'blocked' : 'running', parent: 'TCK-1' }),
      ]),
  })
  const nav = screen.getByRole('navigation', { name: 'Navigation' })
  const row = () => within(nav).getByRole('button', { name: /Tickets/ })
  await waitFor(() => expect(row()).toHaveTextContent('1'))
  expect(store.get().toast).toBe('')
  blocked = true
  h.publish('ticket.updated', 2, { projectId: 'PRJ-1', id: 'TCK-2' })
  await waitFor(() => expect(store.get().toast).toBe('TCK-2 is blocked'))
  expect(row()).toHaveTextContent('2')
  expect(screen.getByText(/needs attention/)).toHaveTextContent('2 needs attention')
})

test('a parent blocked by its own run needs you; one blocked only through a subticket does not', () => {
  const kid = ticket('TCK-2', { status: 'blocked', parent: 'TCK-1' })
  expect(needingYou([ticket('TCK-1', { status: 'blocked' }), ticket('TCK-2', { parent: 'TCK-1' })])).toHaveLength(1)
  expect(needingYou([ticket('TCK-1', { status: 'blocked' }), kid]).map((t) => t.id)).toEqual(['TCK-2'])
  const closed = ticket('TCK-2', { status: 'closed', parent: 'TCK-1' })
  expect(needingYou([ticket('TCK-1', { status: 'blocked' }), closed]).map((t) => t.id)).toEqual(['TCK-1'])
})

test('a parent blocked by a closed subticket lists it with what to do', async () => {
  await openTask('TCK-1', [
    ticket('TCK-1', { title: 'goal', status: 'blocked' }),
    ticket('TCK-2', { title: 'part one', status: 'done', parent: 'TCK-1' }),
    ticket('TCK-3', { title: 'part two', status: 'closed', parent: 'TCK-1' }),
  ])
  const note = screen.getByRole('note', { name: 'Why it is blocked' })
  expect(note).toHaveTextContent('A closed subticket was not done')
  expect(within(note).getByRole('button', { name: /TCK-3/ })).toBeInTheDocument()
  expect(within(note).queryByRole('button', { name: /TCK-2/ })).not.toBeInTheDocument()
})
