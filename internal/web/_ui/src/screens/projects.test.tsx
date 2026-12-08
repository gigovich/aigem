import { act, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'
import type { HookDef, MCPTrust, Project } from '@/lib/wire'
import { navigate } from '@/lib/route'
import { store } from '@/state/app'
import { HOME_PROJECT, META, mountApp, RUN } from '@/test/harness'

afterEach(() => {
  vi.unstubAllGlobals()
  window.localStorage.removeItem('aigem.project')
})

const WORK: Project = { id: 'PRJ-1', name: 'work', dir: '/home/dev/work' }
const PROJECTS = [HOME_PROJECT, WORK]
const picker = () => screen.findByRole('combobox', { name: 'Project' })

test('the sidebar picks the project above the screens and remembers the chosen one', async () => {
  const user = userEvent.setup()
  const h = await mountApp({ projects: PROJECTS })
  const box = await picker()
  const nav = screen.getByRole('navigation', { name: 'Navigation' })
  expect(box.compareDocumentPosition(within(nav).getByRole('button', { name: /^Tickets/ }))).toBe(
    Node.DOCUMENT_POSITION_FOLLOWING,
  )
  expect(screen.queryByRole('list', { name: 'Projects' })).not.toBeInTheDocument()
  expect(box).toHaveValue(HOME_PROJECT.id)

  await user.selectOptions(box, 'work')
  expect(box).toHaveValue('PRJ-1')
  expect(window.localStorage.getItem('aigem.project')).toBe('PRJ-1')
  await waitFor(() => expect(h.paths).toContain('/api/skills?project=PRJ-1'))
})

test('a project whose environment failed to load says so', async () => {
  const user = userEvent.setup()
  await mountApp({ projects: [HOME_PROJECT, { ...WORK, loadError: 'hook exited 1' }] })
  const box = await picker()
  await user.selectOptions(box, 'work (failed to load)')
  expect(box).toHaveAttribute('title', 'hook exited 1')
})

// The frame says the registry moved; the list is read again rather than
// patched from what the frame carried.
test('a project.updated frame re-reads the list', async () => {
  const h = await mountApp({ projects: PROJECTS })
  await picker()
  const reads = () => h.paths.filter((p) => p === '/api/projects').length
  const before = reads()
  h.publish('project.updated', 2, WORK)
  await waitFor(() => expect(reads()).toBe(before + 1))
})

// A project.updated frame can arrive after the chosen project was removed
// elsewhere; the reset selection must pull fresh catalogues behind it, not
// leave the screen showing the gone project's skills and commands.
test('a project.updated frame that drops the selection rereads its catalogues', async () => {
  const user = userEvent.setup()
  let calls = 0
  const h = await mountApp({
    projects: PROJECTS,
    routes: {
      '/api/projects': () => {
        calls++
        return new Response(JSON.stringify(calls === 1 ? PROJECTS : [HOME_PROJECT]), { status: 200 })
      },
    },
  })
  const box = await picker()
  await user.selectOptions(box, 'work')
  await waitFor(() => expect(h.paths).toContain('/api/skills?project=PRJ-1'))
  const homeSkillReads = () => h.paths.filter((p) => p === '/api/skills?project=PRJ-0').length
  const before = homeSkillReads()

  h.publish('project.updated', 2, { ...WORK })
  await waitFor(() => expect(homeSkillReads()).toBe(before + 1))
  await waitFor(() => expect(box).toHaveValue(HOME_PROJECT.id))
})

test('a new project is added from the dialog, and a refusal is shown as text', async () => {
  const user = userEvent.setup()
  const THING: Project = { id: 'PRJ-2', name: 'the thing', dir: '/home/dev/thing' }
  const listed = [...PROJECTS]
  let attempts = 0
  const h = await mountApp({
    projects: PROJECTS,
    routes: {
      '/api/projects': () => new Response(JSON.stringify(listed), { status: 200 }),
      'POST /api/projects': () => {
        attempts++
        if (attempts === 1) {
          return new Response('only directories under /home/dev can be used', { status: 400 })
        }
        listed.push(THING)
        return new Response(JSON.stringify(THING), { status: 201 })
      },
    },
  })
  await user.click(await screen.findByRole('button', { name: 'New project' }))
  const dialog = await screen.findByRole('dialog', { name: 'New project' })
  expect(within(dialog).getByRole('button', { name: 'Add project' })).toBeDisabled()
  await user.click(await within(dialog).findByRole('button', { name: /^thing/ }))
  await user.click(within(dialog).getByRole('button', { name: 'Add project' }))
  expect(await within(dialog).findByRole('alert')).toHaveTextContent('only directories under /home/dev')

  await user.type(within(dialog).getByRole('textbox', { name: /Name/ }), 'the thing')
  await user.click(within(dialog).getByRole('button', { name: 'Add project' }))
  await waitFor(() => expect(screen.queryByRole('dialog', { name: 'New project' })).not.toBeInTheDocument())
  expect(h.sent.filter((r) => r.path === '/api/projects').pop()?.body).toBe(
    '{"dir":"thing","name":"the thing"}',
  )
  expect(window.localStorage.getItem('aigem.project')).toBe('PRJ-2')
})

test('with no projects the page is the add form, and a folder is opened to pick from', async () => {
  const user = userEvent.setup()
  const THING: Project = { id: 'PRJ-2', name: 'thing', dir: '/home/dev/thing' }
  const listed: Project[] = []
  const h = await mountApp({
    projects: [],
    routes: {
      '/api/projects': () => new Response(JSON.stringify(listed), { status: 200 }),
      'POST /api/projects': () => {
        listed.push(THING)
        return new Response(JSON.stringify(THING), { status: 201 })
      },
    },
  })
  expect(await screen.findByRole('heading', { name: 'Add your first project' })).toBeInTheDocument()
  expect(await screen.findByRole('button', { name: '/home/dev' })).toBeInTheDocument()
  expect(h.paths.some((p) => p.startsWith('/api/skills') || p.startsWith('/api/commands'))).toBe(false)

  await user.click(screen.getByRole('button', { name: 'Expand thing' }))
  expect(await screen.findByText('no sub-directories')).toBeInTheDocument()
  expect(h.paths).toContain('/api/fs?path=thing')

  await user.click(screen.getByRole('button', { name: /^thing/ }))
  expect(screen.queryByRole('checkbox', { name: /run git init/ })).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Add project' }))
  await waitFor(() => expect(screen.queryByRole('heading', { name: 'Add your first project' })).not.toBeInTheDocument())
  expect(h.sent.filter((r) => r.path === '/api/projects').pop()?.body).toBe('{"dir":"thing"}')
  expect(window.localStorage.getItem('aigem.project')).toBe('PRJ-2')
  await waitFor(() => expect(h.paths).toContain('/api/skills?project=PRJ-2'))
  expect(h.paths).toContain('/api/commands?project=PRJ-2')
})

test('the root itself can be picked', async () => {
  const user = userEvent.setup()
  const ROOT: Project = { id: 'PRJ-3', name: 'dev', dir: '/home/dev' }
  const h = await mountApp({
    projects: [],
    routes: { 'POST /api/projects': () => new Response(JSON.stringify(ROOT), { status: 201 }) },
  })
  await user.click(await screen.findByRole('button', { name: '/home/dev' }))
  await user.click(screen.getByRole('button', { name: 'Add project' }))
  await waitFor(() => expect(h.sent.find((r) => r.path === '/api/projects')?.body).toBe('{"dir":"."}'))
})

test('a folder that is not a git repository can be made one', async () => {
  const user = userEvent.setup()
  const PLAIN: Project = { id: 'PRJ-3', name: 'plain', dir: '/home/dev/plain' }
  const h = await mountApp({
    projects: [],
    routes: { 'POST /api/projects': () => new Response(JSON.stringify(PLAIN), { status: 201 }) },
  })
  await user.click(await screen.findByRole('button', { name: 'plain' }))
  await user.click(screen.getByRole('checkbox', { name: /run git init/ }))
  await user.click(screen.getByRole('button', { name: 'Add project' }))
  await waitFor(() =>
    expect(h.sent.find((r) => r.path === '/api/projects')?.body).toBe('{"dir":"plain","gitInit":true}'),
  )
})

test('/projects/{id} selects the project and lands on the sessions', async () => {
  await mountApp({ projects: PROJECTS, path: '/projects/PRJ-1' })
  await waitFor(() => expect(window.location.pathname).toBe('/chat'))
  expect(await picker()).toHaveValue('PRJ-1')
})

test('without the projects feature the sidebar offers nothing to add', async () => {
  await mountApp({ meta: { features: { controlSocket: true, runs: true } } })
  await screen.findByRole('navigation', { name: 'Navigation' })
  expect(screen.queryByRole('button', { name: 'New project' })).not.toBeInTheDocument()
  expect(screen.getByText('This daemon serves no projects.')).toBeInTheDocument()
})

test('the session list shows the current project, and "All projects" widens it', async () => {
  const user = userEvent.setup()
  const theirs = { ...RUN, id: 'r-2', title: 'Theirs', projectId: 'PRJ-1' }
  await mountApp({ projects: PROJECTS, runs: [RUN, theirs] })
  const list = await screen.findByRole('list', { name: 'Sessions' })
  expect(within(list).getByText('Rotate the signing keys')).toBeInTheDocument()
  expect(within(list).queryByText('Theirs')).not.toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'All projects' }))
  expect(within(list).getByText('Theirs')).toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'All projects' }))
  await user.selectOptions(await picker(), 'work')
  expect(within(list).getByText('Theirs')).toBeInTheDocument()
  expect(within(list).queryByText('Rotate the signing keys')).not.toBeInTheDocument()
})

test('a new session opens in the chosen project', async () => {
  const user = userEvent.setup()
  const h = await mountApp({
    projects: PROJECTS,
    routes: {
      'POST /api/runs': () =>
        new Response(JSON.stringify({ ...RUN, id: 'r-9', projectId: 'PRJ-1' }), { status: 201 }),
    },
  })
  await user.selectOptions(await picker(), 'work')
  await user.click(screen.getByRole('button', { name: 'New session' }))
  await waitFor(() =>
    expect(h.sent.find((r) => r.path === '/api/runs')?.body).toBe('{"projectId":"PRJ-1"}'),
  )
})

test('the skills screen reads and trusts the chosen project', async () => {
  const user = userEvent.setup()
  const detail = {
    name: 'review',
    description: 'd',
    userInvocable: true,
    modelInvocable: true,
    allowedTools: [],
    disallowedTools: [],
    paths: [],
    body: 'x',
  }
  const h = await mountApp({
    projects: PROJECTS,
    skills: {
      items: [{ name: 'review', description: 'd', userInvocable: true, modelInvocable: true }],
      pending: { names: ['theirs'] },
    },
    routes: {
      '/api/skills/review?project=PRJ-1': () => new Response(JSON.stringify(detail), { status: 200 }),
      '/api/skills/review': () => new Response(JSON.stringify(detail), { status: 200 }),
      'POST /api/skills/trust': () => new Response('{"loaded":["theirs"],"notices":[]}', { status: 200 }),
    },
  })
  await user.selectOptions(await picker(), 'work')
  act(() => navigate({ screen: 'skills' }))
  await waitFor(() => expect(h.paths).toContain('/api/skills/review?project=PRJ-1'))

  await user.click(await screen.findByRole('button', { name: 'Review and load' }))
  await user.click(await screen.findByRole('button', { name: 'Load them' }))
  await waitFor(() =>
    expect(h.sent.find((r) => r.path === '/api/skills/trust')?.body).toBe('{"project":"PRJ-1"}'),
  )
})

test('the worktrees screen lists the repositories of the chosen project', async () => {
  const user = userEvent.setup()
  await mountApp({
    projects: PROJECTS,
    routes: {
      '/api/projects/PRJ-1/repos': () =>
        new Response(
          JSON.stringify([
            { name: '', dir: '/home/dev/work', main: 'main' },
            { name: 'api', dir: '/home/dev/work/api' },
          ]),
          { status: 200 },
        ),
    },
  })
  act(() => navigate({ screen: 'repos' }))
  await user.selectOptions(await picker(), 'work')
  const grid = await screen.findByRole('grid', { name: 'Repositories' })
  expect(within(grid).getByText('work (the project itself)')).toBeInTheDocument()
  expect(within(grid).getByText('api')).toBeInTheDocument()
  expect(within(grid).getByText('main')).toBeInTheDocument()
  expect(within(grid).getByText('neither main nor master')).toBeInTheDocument()
  expect(within(grid).getAllByText('no worktrees')).toHaveLength(2)
})

test('the worktrees screen lists the aigem branches and discards one after asking', async () => {
  const user = userEvent.setup()
  let trees = [
    { repo: '', name: 'TCK-4', path: '/home/dev/work/.aigem/worktrees/TCK-4', ticket: 'TCK-4', run: 'RUN-5', state: 'running' },
    { repo: '', name: 'TCK-2', ticket: 'TCK-2', run: 'RUN-3', state: 'merged' },
    { repo: '', name: 'TCK-3', path: '/home/dev/work/.aigem/worktrees/TCK-3', ticket: 'TCK-3', run: 'RUN-4', state: 'kept' },
  ]
  const h = await mountApp({
    meta: { features: { ...META.features, tickets: true } },
    projects: PROJECTS,
    routes: {
      '/api/projects/PRJ-1/repos': () =>
        new Response(JSON.stringify([{ name: '', dir: '/home/dev/work', main: 'main' }]), { status: 200 }),
      '/api/projects/PRJ-1/worktrees': () => new Response(JSON.stringify(trees), { status: 200 }),
      'DELETE /api/projects/PRJ-1/worktrees/TCK-3': () => {
        trees = trees.filter((w) => w.name !== 'TCK-3')
        return new Response(null, { status: 204 })
      },
    },
  })
  act(() => navigate({ screen: 'repos' }))
  await user.selectOptions(await picker(), 'work')

  const grid = await screen.findByRole('grid', { name: 'Worktrees' })
  expect(await within(grid).findByText('aigem/TCK-4')).toBeInTheDocument()
  expect(within(grid).getByText('removed')).toBeInTheDocument()
  expect(within(screen.getByRole('grid', { name: 'Repositories' })).getByText('3 worktrees')).toBeInTheDocument()
  expect(within(grid).getByRole('button', { name: 'Discard aigem/TCK-4' })).toBeDisabled()

  await user.click(within(grid).getByRole('button', { name: 'Discard aigem/TCK-3' }))
  const dialog = await screen.findByRole('dialog', { name: 'Discard TCK-3?' })
  await user.click(within(dialog).getByRole('button', { name: 'Discard' }))
  await waitFor(() =>
    expect(h.sent.some((s) => s.method === 'DELETE' && s.path === '/api/projects/PRJ-1/worktrees/TCK-3')).toBe(true),
  )
  await waitFor(() => expect(screen.queryByText('aigem/TCK-3')).not.toBeInTheDocument())

  await user.click(within(screen.getByRole('grid', { name: 'Worktrees' })).getByRole('button', { name: 'Open run RUN-5' }))
  expect(window.location.pathname).toBe('/run/RUN-5')
})

test('the worktrees row is offered only with projects', async () => {
  await mountApp({ meta: { features: { controlSocket: true, runs: true } } })
  const nav = await screen.findByRole('navigation', { name: 'Navigation' })
  expect(within(nav).queryByRole('button', { name: /Worktrees/ })).not.toBeInTheDocument()
})

test('the settings screen renames the project', async () => {
  const user = userEvent.setup()
  let name = 'work'
  const h = await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: {
      '/api/projects': () => new Response(JSON.stringify([HOME_PROJECT, { ...WORK, name }]), { status: 200 }),
      'PATCH /api/projects/PRJ-1': () => {
        name = 'New'
        return new Response(JSON.stringify({ ...WORK, name }), { status: 200 })
      },
    },
  })
  const box = await screen.findByRole('textbox', { name: 'Name' })
  await user.clear(box)
  await user.type(box, 'New')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(h.sent.find((r) => r.method === 'PATCH')?.body).toBe('{"name":"New"}'))
  expect(await within(await picker()).findByRole('option', { name: 'New' })).toBeInTheDocument()
})

test('the settings screen removes the project and leaves the page', async () => {
  const user = userEvent.setup()
  let listed = PROJECTS
  const h = await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: {
      '/api/projects': () => new Response(JSON.stringify(listed), { status: 200 }),
      'DELETE /api/projects/PRJ-1': () => {
        listed = [HOME_PROJECT]
        return new Response(null, { status: 204 })
      },
    },
  })
  await user.click(await screen.findByRole('button', { name: 'Remove project' }))
  const dialog = await screen.findByRole('dialog', { name: /Remove work/ })
  expect(dialog).toHaveTextContent('files are kept')
  await user.click(within(dialog).getByRole('button', { name: 'Remove' }))
  await waitFor(() =>
    expect(h.sent.some((r) => r.method === 'DELETE' && r.path === '/api/projects/PRJ-1')).toBe(true),
  )
  await waitFor(() => expect(window.location.pathname).not.toMatch(/^\/settings/))
  expect(window.localStorage.getItem('aigem.project')).toBe('PRJ-0')
})

test('removing a project in use shows the conflict', async () => {
  const user = userEvent.setup()
  await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: { 'DELETE /api/projects/PRJ-1': () => new Response('a run is open in this project', { status: 409 }) },
  })
  await user.click(await screen.findByRole('button', { name: 'Remove project' }))
  const dialog = await screen.findByRole('dialog', { name: /Remove work/ })
  await user.click(within(dialog).getByRole('button', { name: 'Remove' }))
  expect(await screen.findAllByText('a run is open in this project')).not.toHaveLength(0)
  expect(window.location.pathname).toBe('/settings/PRJ-1')
})

test('the gear beside the project select opens the chosen project settings', async () => {
  const user = userEvent.setup()
  await mountApp({ projects: PROJECTS })
  await user.selectOptions(await picker(), 'work')
  await user.click(screen.getByRole('button', { name: 'Settings for work' }))
  expect(window.location.pathname).toBe('/settings/PRJ-1')
})

test('removing the last project leaves the settings and offers the first-project form', async () => {
  const user = userEvent.setup()
  let listed: Project[] = [WORK]
  await mountApp({
    projects: [WORK],
    path: '/settings/PRJ-1',
    routes: {
      '/api/projects': () => new Response(JSON.stringify(listed), { status: 200 }),
      'DELETE /api/projects/PRJ-1': () => {
        listed = []
        return new Response(null, { status: 204 })
      },
    },
  })
  await user.click(await screen.findByRole('button', { name: 'Remove project' }))
  const dialog = await screen.findByRole('dialog', { name: /Remove work/ })
  await user.click(within(dialog).getByRole('button', { name: 'Remove' }))
  expect(await screen.findByRole('heading', { name: 'Add your first project' })).toBeInTheDocument()
  expect(window.location.pathname).not.toMatch(/^\/settings/)
})

const HOOK: HookDef = { type: 'command', command: 'make lint', args: [], shell: 'sh', timeout: 30 }
const trustBody = (state = 'pending', srv: Partial<MCPTrust> = {}, hook = HOOK) => ({
  hooks: {
    hooks: { PreToolUse: [{ matcher: 'bash', hooks: [hook] }] },
    disabled: false,
    fingerprint: 'fp1',
    state,
  },
  mcp: [
    {
      name: 'my srv',
      transport: 'stdio',
      command: 'node',
      args: ['srv.js'],
      env: { KEY: 'v' },
      url: '',
      headers: {},
      oauth: false,
      disabled: false,
      autoApprove: ['read'],
      fingerprint: 't1',
      state: 'pending',
      policyFingerprint: 'p1',
      policyState: 'pending',
      ...srv,
    },
  ],
})
const jsonResponse = (body: unknown, status = 200) => () => new Response(JSON.stringify(body), { status })

test('shows hook definitions and approves them', async () => {
  const user = userEvent.setup()
  const h = await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: {
      '/api/projects/PRJ-1/trust': jsonResponse(trustBody()),
      'POST /api/projects/PRJ-1/trust/hooks': jsonResponse({ openRuns: 2 }),
    },
  })
  expect(await screen.findByText(/make lint/)).toBeInTheDocument()
  expect(screen.getAllByText('waiting for approval').length).toBeGreaterThan(0)
  await user.click(screen.getByRole('button', { name: 'Approve hooks' }))
  const dialog = await screen.findByRole('dialog')
  expect(within(dialog).getByText(/make lint/)).toBeInTheDocument()
  await user.click(within(dialog).getByRole('button', { name: 'Approve' }))
  expect(
    await screen.findAllByText('takes effect for new runs; 2 open runs keep the old setup until they close'),
  ).not.toHaveLength(0)
  expect(h.sent.find((s) => s.path.endsWith('/trust/hooks'))?.body).toBe('{"fingerprint":"fp1"}')
})

test('flashes active now when no run is open', async () => {
  const user = userEvent.setup()
  await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: {
      '/api/projects/PRJ-1/trust': jsonResponse(trustBody()),
      'POST /api/projects/PRJ-1/trust/hooks': jsonResponse({ openRuns: 0 }),
    },
  })
  await user.click(await screen.findByRole('button', { name: 'Approve hooks' }))
  await user.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Approve' }))
  expect(await screen.findAllByText('active now')).not.toHaveLength(0)
})

test('approves an MCP server with its policy', async () => {
  const user = userEvent.setup()
  const h = await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: {
      '/api/projects/PRJ-1/trust': jsonResponse(trustBody()),
      'POST /api/projects/PRJ-1/trust/mcp/my%20srv': jsonResponse({ openRuns: 0 }),
    },
  })
  expect(await screen.findByText(/srv\.js/)).toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Approve my srv' }))
  await user.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Approve' }))
  const body = () => h.sent.find((s) => s.path.endsWith('/trust/mcp/my%20srv'))?.body
  await waitFor(() => expect(body()).toBe('{"fingerprint":"t1","policy":"p1"}'))
})

test('changed definitions are reported and trust is re-read', async () => {
  const user = userEvent.setup()
  const changed = 'the definitions changed since they were shown; reload the page'
  const h = await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: {
      '/api/projects/PRJ-1/trust': jsonResponse(trustBody()),
      'POST /api/projects/PRJ-1/trust/hooks': () => new Response(changed, { status: 400 }),
    },
  })
  await user.click(await screen.findByRole('button', { name: 'Approve hooks' }))
  await user.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Approve' }))
  expect(await screen.findAllByText(changed)).not.toHaveLength(0)
  await waitFor(() => expect(h.paths.filter((p) => p === '/api/projects/PRJ-1/trust').length).toBe(2))
})

test('approved hooks have no approve button', async () => {
  await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: { '/api/projects/PRJ-1/trust': jsonResponse(trustBody('allowed')) },
  })
  await screen.findByText(/make lint/)
  expect(screen.queryByRole('button', { name: 'Approve hooks' })).not.toBeInTheDocument()
})

test('the trust section links to the skills screen of its own project', async () => {
  const user = userEvent.setup()
  const h = await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: { '/api/projects/PRJ-1/trust': jsonResponse({ mcp: [] }) },
  })
  const link = await screen.findByRole('button', { name: 'Approve skills on the Skills screen' })
  expect(h.paths).not.toContain('/api/skills?project=PRJ-1')
  await user.click(link)
  expect(window.location.pathname).toBe('/skills')
  await waitFor(() => expect(h.paths).toContain('/api/skills?project=PRJ-1'))
})

test('an approved MCP server without a policy says approved and offers no approval', async () => {
  const body = trustBody('pending', { autoApprove: [], state: 'allowed', policyFingerprint: '', policyState: '' })
  await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: { '/api/projects/PRJ-1/trust': jsonResponse(body) },
  })
  const title = await screen.findByText('MCP my srv')
  expect(within(title.parentElement as HTMLElement).getByText('approved')).toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'Approve my srv' })).not.toBeInTheDocument()
})

test('every approved field is shown, with argument boundaries', async () => {
  const body = trustBody(
    'pending',
    { args: ['a b'], oauth: true, disabled: true },
    { ...HOOK, command: 'node', args: ['a b'] },
  )
  await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: { '/api/projects/PRJ-1/trust': jsonResponse(body) },
  })
  expect(await screen.findByText(/PreToolUse \[bash\] type=command \["node","a b"\]/)).toBeInTheDocument()
  const mcp = screen.getByText(/stdio \["node","a b"\]/)
  expect(mcp).toHaveTextContent('oauth: true')
  expect(mcp).toHaveTextContent('disabled: true')
})

test('forgets one grant and all grants', async () => {
  const user = userEvent.setup()
  const grants = [
    { root: '.aigem/worktrees/T-1', dir: '/data/a', grantedAt: '2026-01-01T00:00:00Z' },
    { root: '.', dir: '/data/b', grantedAt: '2026-01-02T00:00:00Z' },
  ]
  const h = await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: {
      '/api/projects/PRJ-1/trust': jsonResponse({ mcp: [] }),
      '/api/projects/PRJ-1/paths': jsonResponse(grants),
      'DELETE /api/projects/PRJ-1/paths': jsonResponse({ forgotten: 1 }),
    },
  })
  expect(await screen.findByText('/data/a')).toBeInTheDocument()
  const reads = () => h.paths.filter((p) => p === '/api/projects/PRJ-1/paths').length
  let before = reads()
  await user.click(screen.getByRole('button', { name: 'Forget /data/a' }))
  await waitFor(() =>
    expect(h.sent.find((s) => s.method === 'DELETE')?.body).toBe('{"root":".aigem/worktrees/T-1","dir":"/data/a"}'),
  )
  await waitFor(() => expect(reads()).toBeGreaterThan(before))
  before = reads()
  await user.click(screen.getByRole('button', { name: 'Forget all' }))
  await user.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Forget all' }))
  await waitFor(() => expect(h.sent.filter((s) => s.method === 'DELETE')[1]?.body).toBe('{"all":true}'))
  await waitFor(() => expect(reads()).toBeGreaterThan(before))
})

test('shows when all hooks are disabled', async () => {
  const body = trustBody()
  body.hooks.disabled = true
  await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-1',
    routes: { '/api/projects/PRJ-1/trust': jsonResponse(body) },
  })
  expect(await screen.findByText(/disableAllHooks: true/)).toBeInTheDocument()
})

test('with one project the select holds it and offers its settings', async () => {
  await mountApp({ projects: [WORK] })
  const box = await picker()
  expect(box).toHaveValue('PRJ-1')
  expect(within(box).getAllByRole('option')).toHaveLength(1)
  expect(screen.getByRole('button', { name: 'Settings for work' })).toBeInTheDocument()
})

test('with no project chosen the select says so and offers no settings', async () => {
  await mountApp({ projects: PROJECTS })
  const box = await picker()
  act(() => store.set((s) => ({ ...s, project: '' })))
  expect(box).toHaveValue('')
  expect(within(box).getByRole('option', { name: 'No project' })).toBeInTheDocument()
  expect(screen.queryByRole('button', { name: /^Settings for/ })).not.toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'New project' })).toBeInTheDocument()
})

test('switching the project moves the project-bound screens with it', async () => {
  const user = userEvent.setup()
  await mountApp({ projects: PROJECTS, path: '/settings/PRJ-0', runs: [RUN] })
  const name = await screen.findByRole('textbox', { name: 'Name' })
  await user.type(name, ' edited')
  await user.selectOptions(await picker(), 'work')
  expect(window.location.pathname).toBe('/settings/PRJ-1')
  expect(await screen.findByRole('textbox', { name: 'Name' })).toHaveValue('work')

  act(() => navigate({ screen: 'task', id: 'TCK-1' }))
  await user.selectOptions(await picker(), 'aigem')
  expect(window.location.pathname).toBe('/tickets')

  act(() => navigate({ screen: 'run', id: RUN.id }))
  await user.selectOptions(await picker(), 'work')
  expect(window.location.pathname).toBe('/chat')
})

test('a project added from another project page leaves that page', async () => {
  const user = userEvent.setup()
  const THING: Project = { id: 'PRJ-2', name: 'thing', dir: '/home/dev/thing' }
  const listed = [...PROJECTS]
  await mountApp({
    projects: PROJECTS,
    path: '/settings/PRJ-0',
    routes: {
      '/api/projects': () => new Response(JSON.stringify(listed), { status: 200 }),
      'POST /api/projects': () => {
        listed.push(THING)
        return new Response(JSON.stringify(THING), { status: 201 })
      },
    },
  })
  await user.click(await screen.findByRole('button', { name: 'New project' }))
  const dialog = await screen.findByRole('dialog', { name: 'New project' })
  await user.click(await within(dialog).findByRole('button', { name: /^thing/ }))
  await user.click(within(dialog).getByRole('button', { name: 'Add project' }))
  await waitFor(() => expect(window.location.pathname).toBe('/settings/PRJ-2'))
})
