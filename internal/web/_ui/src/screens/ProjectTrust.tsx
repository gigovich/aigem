import { useCallback, useEffect, useState } from 'react'
import { api } from '@/lib/api'
import { navigate } from '@/lib/route'
import type { HookTrust, MCPTrust, TrustApproval } from '@/lib/wire'
import { explain, flash, selectProject } from '@/state/app'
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
const argv = (command: string, args?: string[]) => JSON.stringify([command, ...(args ?? [])])

function hookLines(h: HookTrust): string[] {
  const lines = Object.entries(h.hooks).flatMap(([event, matchers]) =>
    matchers.flatMap((m) =>
      m.hooks.map((d) =>
        [
          `${event} [${m.matcher || '*'}]`,
          `type=${d.type}`,
          argv(d.command, d.args),
          d.shell && `shell=${d.shell}`,
          d.timeout && `timeout=${d.timeout}`,
        ]
          .filter(Boolean)
          .join('  '),
      ),
    ),
  )
  return h.disabled ? ['disableAllHooks: true', ...lines] : lines
}

function mcpLines(s: MCPTrust): string[] {
  return [
    `${s.transport}  ${s.url || argv(s.command, s.args)}`,
    ...pairs(s.env ?? {}).map((l) => `env ${l}`),
    ...pairs(s.headers ?? {}).map((l) => `header ${l}`),
    ...(s.oauth ? ['oauth: true'] : []),
    ...(s.disabled ? ['disabled: true'] : []),
    ...(s.autoApprove?.length ? [`autoApprove ${s.autoApprove.join(', ')}`] : []),
  ]
}

function Definition({ lines }: { lines: string[] }) {
  return (
    <pre className="m-0 overflow-auto rounded-md bg-surface-2 p-2 font-mono text-[0.75rem]">{lines.join('\n')}</pre>
  )
}

function useLoaded<T>(get: (id: string, signal?: AbortSignal) => Promise<T>, id: string) {
  const [data, setData] = useState<T>()
  const load = useCallback(
    (signal?: AbortSignal) =>
      get(id, signal)
        .then(setData)
        .catch((err) => {
          if (!signal?.aborted) flash(explain(err))
        }),
    [get, id],
  )
  useEffect(() => {
    const abort = new AbortController()
    void load(abort.signal)
    return () => abort.abort()
  }, [load])
  return [data, load] as const
}

type Pending = { title: string; lines: string[]; run: () => Promise<{ openRuns: number }> }

export function TrustSection({ id }: { id: string }) {
  const [trust, load] = useLoaded(api.projectTrust, id)
  const [pending, setPending] = useState<Pending>()

  const approve = async (run: Pending['run']) => {
    setPending(undefined)
    try {
      const { openRuns } = await run()
      const keeps = openRuns === 1 ? 'run keeps' : 'runs keep'
      flash(
        openRuns > 0
          ? `takes effect for new runs; ${openRuns} open ${keeps} the old setup until they close`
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
        <button
          type="button"
          onClick={() => {
            selectProject(id)
            navigate({ screen: 'skills' })
          }}
          className={BUTTON}
        >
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
          state={s.state === 'allowed' && s.policyFingerprint ? s.policyState : s.state}
          lines={mcpLines(s)}
          approvable={s.state !== 'allowed' || (!!s.policyFingerprint && s.policyState !== 'allowed')}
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
          confirm={{ label: 'Approve', onClick: () => void approve(pending.run) }}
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
  const [loaded, load] = useLoaded(api.pathGrants, id)
  const grants = loaded ?? []
  const [asking, setAsking] = useState(false)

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
