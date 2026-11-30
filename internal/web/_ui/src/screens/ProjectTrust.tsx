import { useCallback, useEffect, useState } from 'react'
import { api } from '@/lib/api'
import { navigate } from '@/lib/route'
import type { HookTrust, MCPTrust, PathGrant, ProjectTrust as Trust, TrustApproval } from '@/lib/wire'
import { explain, flash } from '@/state/app'
import { Modal } from '@/ui/Modal'
import { Section } from './Section'
import { BUTTON } from './Task'

const STATES: Record<string, string> = {
  allowed: 'approved',
  pending: 'waiting for approval',
  invalidated: 'changed since approval',
  denied: 'denied',
}
const word = (state: string) => STATES[state] ?? state

const pairs = (m: Record<string, string>) => Object.entries(m).map(([k, v]) => `${k}=${v}`)

function hookLines(h: HookTrust): string[] {
  return Object.entries(h.hooks).flatMap(([event, matchers]) =>
    matchers.flatMap((m) =>
      m.hooks.map((d) =>
        [
          `${event} [${m.matcher || '*'}]`,
          [d.command, ...(d.args ?? [])].join(' '),
          d.shell && `shell=${d.shell}`,
          d.timeout && `timeout=${d.timeout}`,
        ]
          .filter(Boolean)
          .join('  '),
      ),
    ),
  )
}

function mcpLines(s: MCPTrust): string[] {
  const target = s.url || [s.command, ...(s.args ?? [])].join(' ')
  return [
    `${s.transport}  ${target}`,
    ...pairs(s.env ?? {}).map((l) => `env ${l}`),
    ...pairs(s.headers ?? {}).map((l) => `header ${l}`),
    ...(s.autoApprove?.length ? [`autoApprove ${s.autoApprove.join(', ')}`] : []),
  ]
}

function Definition({ lines }: { lines: string[] }) {
  return <pre className="m-0 overflow-auto rounded-md bg-surface-2 p-2 font-mono text-[0.75rem]">{lines.join('\n')}</pre>
}

type Pending = { title: string; lines: string[]; run: () => Promise<{ openRuns: number }> }

export function TrustSection({ id }: { id: string }) {
  const [trust, setTrust] = useState<Trust>()
  const [pending, setPending] = useState<Pending>()

  const load = useCallback(
    (signal?: AbortSignal) =>
      api
        .projectTrust(id, signal)
        .then(setTrust)
        .catch((err) => {
          if (!signal?.aborted) flash(explain(err))
        }),
    [id],
  )
  useEffect(() => {
    const abort = new AbortController()
    void load(abort.signal)
    return () => abort.abort()
  }, [load])

  const approve = async () => {
    const run = pending?.run
    setPending(undefined)
    try {
      const { openRuns } = await run!()
      flash(
        openRuns > 0
          ? `takes effect for new runs; ${openRuns} open ${openRuns === 1 ? 'run keeps' : 'runs keep'} the old setup until they close`
          : 'active now',
      )
    } catch (err) {
      flash(explain(err))
    }
    await load()
  }

  const ask = (title: string, lines: string[], run: () => Promise<{ openRuns: number }>) =>
    setPending({ title, lines, run })
  const hooks = trust?.hooks

  return (
    <Section title="Trust">
      <p className="m-0 text-[0.78125rem] text-fg-subtle">Hooks and MCP servers approved for this project.</p>
      <div>
        <button type="button" onClick={() => navigate({ screen: 'skills' })} className={BUTTON}>
          Approve skills on the Skills screen
        </button>
      </div>
      {hooks && (
        <Item
          title="Hooks"
          state={hooks.state}
          lines={hookLines(hooks)}
          approvable={hooks.state !== 'allowed'}
          label="Approve hooks"
          onApprove={() =>
            ask('Approve hooks?', hookLines(hooks), () => api.approveHooks(id, { fingerprint: hooks.fingerprint }))
          }
        />
      )}
      {trust?.mcp.map((s) => (
        <Item
          key={s.name}
          title={`MCP ${s.name}`}
          state={s.state === 'allowed' ? s.policyState : s.state}
          lines={mcpLines(s)}
          approvable={s.state !== 'allowed' || s.policyState !== 'allowed'}
          label={`Approve ${s.name}`}
          onApprove={() => {
            const req: TrustApproval = { fingerprint: s.fingerprint, policy: s.policyFingerprint }
            ask(`Approve ${s.name}?`, mcpLines(s), () => api.approveMCP(id, s.name, req))
          }}
        />
      ))}
      {pending && (
        <Modal
          title={pending.title}
          onClose={() => setPending(undefined)}
          confirm={{ label: 'Approve', onClick: () => void approve() }}
        >
          <Definition lines={pending.lines} />
        </Modal>
      )}
    </Section>
  )
}

function Item(p: {
  title: string
  state: string
  lines: string[]
  approvable: boolean
  label: string
  onApprove: () => void
}) {
  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex items-center gap-2 text-[0.78125rem]">
        <span className="font-medium">{p.title}</span>
        <span className="text-fg-subtle">{word(p.state)}</span>
        {p.approvable && (
          <button type="button" onClick={p.onApprove} className={BUTTON}>
            {p.label}
          </button>
        )}
      </div>
      <Definition lines={p.lines} />
    </div>
  )
}

export function PathGrantsSection({ id }: { id: string }) {
  const [grants, setGrants] = useState<PathGrant[]>([])
  const [asking, setAsking] = useState(false)

  const load = useCallback(
    (signal?: AbortSignal) =>
      api
        .pathGrants(id, signal)
        .then(setGrants)
        .catch((err) => {
          if (!signal?.aborted) flash(explain(err))
        }),
    [id],
  )
  useEffect(() => {
    const abort = new AbortController()
    void load(abort.signal)
    return () => abort.abort()
  }, [load])

  const forget = async (req: Parameters<typeof api.forgetPathGrants>[1]) => {
    setAsking(false)
    try {
      await api.forgetPathGrants(id, req)
    } catch (err) {
      flash(explain(err))
    }
    await load()
  }

  return (
    <Section title="Path grants">
      <p className="m-0 text-[0.78125rem] text-fg-subtle">Directories outside the project that runs may use.</p>
      {grants.length === 0 && <p className="m-0 text-[0.78125rem] text-fg-subtle">None.</p>}
      {grants.map((g) => (
        <div key={`${g.root}\n${g.dir}`} className="flex items-center gap-2 text-[0.78125rem]">
          <span className="font-mono">{g.dir}</span>
          <span className="font-mono text-fg-subtle">{g.root}</span>
          <button
            type="button"
            aria-label={`Forget ${g.dir}`}
            onClick={() => void forget({ root: g.root, dir: g.dir })}
            className={BUTTON}
          >
            Forget
          </button>
        </div>
      ))}
      {grants.length > 0 && (
        <div>
          <button type="button" onClick={() => setAsking(true)} className={BUTTON}>
            Forget all
          </button>
        </div>
      )}
      {asking && (
        <Modal
          title="Forget all path grants?"
          onClose={() => setAsking(false)}
          confirm={{ label: 'Forget all', danger: true, onClick: () => void forget({ all: true }) }}
        >
          Runs will ask again before using these directories.
        </Modal>
      )}
    </Section>
  )
}
