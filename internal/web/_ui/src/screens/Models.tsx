import { useCallback, useMemo, useState } from 'react'
import { api } from '@/lib/api'
import { compact } from '@/lib/format'
import { navigate } from '@/lib/route'
import { explain, flash, refresh, reveal, setBanner, setLogin, useApp } from '@/state/app'
import { MODEL_STATUS } from '@/lib/wire'
import type { Model, ModelRole, StatusInfo } from '@/lib/wire'
import { DataGrid } from '@/ui/DataGrid'
import type { Column } from '@/ui/DataGrid'
import { EmptyState } from '@/ui/EmptyState'
import { FilterInput } from '@/ui/FilterInput'
import { StatusChip } from '@/ui/StatusChip'
import { Modal } from '@/ui/Modal'
import { AddModelDialog } from '@/screens/AddModelDialog'
import { usePublishInspector } from '@/state/inspector'

/** Available / No key, from the shared dictionary rather than a local copy. */
function state(m: Model): StatusInfo {
  return !m.needsAuth || m.authenticated ? MODEL_STATUS.available : MODEL_STATUS.noKey
}

/** Display names are optional; retain the entire model ID, including its slashes. */
function modelName(m: Model): string {
  return m.name || m.ref.slice(m.ref.indexOf('/') + 1)
}

export function Models({ selected }: { selected?: string }) {
  const { models, runs, usage, defaultModel, plannerModel, implementerModel, canAdd } = useApp((s) => ({
    models: s.models,
    runs: s.runs,
    usage: s.usage,
    defaultModel: s.meta?.defaultModel ?? '',
    plannerModel: s.meta?.plannerModel ?? '',
    implementerModel: s.meta?.implementerModel ?? '',
    canAdd: s.meta?.features?.modelSetup === true,
  }))
  const [confirming, setConfirming] = useState<Model | null>(null)
  const [removing, setRemoving] = useState<Model | null>(null)
  const [adding, setAdding] = useState(false)
  const [filter, setFilter] = useState('')

  const inUse = (ref: string) => runs.filter((r) => r.live && r.model === ref).length
  // What `/` focuses, and what the status bar has been promising. A project can
  // declare a thousand models in .aigem/models.json; a table that long is not
  // read, it is searched.
  const needle = filter.trim().toLowerCase()
  const shown = needle
    ? models.filter((m) => `${m.name} ${m.ref}`.toLowerCase().includes(needle))
    : models

  const makeDefault = async (m: Model) => {
    setConfirming(null)
    try {
      await api.setDefaultModel(m.ref)
      flash(`${modelName(m)} is the default model`)
      // The daemon announces this on the control stream, but the tab that asked
      // should not have to wait for its own change to come back around.
      await refresh.models()
    } catch (err) {
      setBanner(explain(err))
    }
  }

  const setRole = useCallback(async (role: ModelRole, work: string, m: Model, use: boolean) => {
    try {
      await api.setRoleModel(role, use ? m.ref : '')
      flash(use ? `${modelName(m)} is the ${role} model` : `Stopped using ${modelName(m)} for ${work}`)
      await refresh.models()
    } catch (err) {
      setBanner(explain(err))
    }
  }, [])

  const remove = async (m: Model) => {
    setRemoving(null)
    try {
      await api.removeModel(m.ref)
      flash(`Removed ${modelName(m)}`)
      await refresh.models()
    } catch (err) {
      setBanner(explain(err))
    }
  }

  const chosen = models.find((m) => m.ref === selected)
  const askDefault = useCallback((m: Model) => setConfirming(m), [])
  // The provider's quota, if it has reported one. It belongs beside the model
  // rather than on a screen of its own: what a person wants to know about a
  // limit is whether the model they are about to choose is near it.
  const quota = usage.find((u) => u.provider === chosen?.provider)

  // Memoised because it is the publish effect's dependency: a fresh object per
  // render would republish the panel on every keystroke elsewhere on the page.
  const panel = useMemo(() => {
    if (!chosen) return null
    const s = state(chosen)
    return {
      kind: 'model',
      id: chosen.ref,
      title: modelName(chosen),
      fields: [
        { key: 'provider', value: chosen.provider },
        { key: 'context', value: chosen.contextWindow ? compact(chosen.contextWindow) : '—' },
        { key: 'max output', value: chosen.maxTokens ? compact(chosen.maxTokens) : '—' },
        { key: 'reasoning', value: chosen.reasoning ? 'yes' : 'no' },
        { key: 'status', value: s.label, color: s.color },
        { key: 'default', value: chosen.default ? 'yes' : 'no' },
      ],
      listTitle: quota ? `${quota.provider} usage` : undefined,
      list: (quota?.windows ?? []).map((w) => ({
        icon: '·',
        text: w.name,
        meta: w.remaining || (w.usedPercent ? `${Math.round(w.usedPercent)}%` : ''),
      })),
      actions: [
        ...(chosen.default ? [] : [{ label: 'Make default', onClick: () => askDefault(chosen) }]),
        ...ROLES.flatMap(([role, work]) => {
          const held = chosen[role] === true
          if (!held && (chosen.project || (chosen.needsAuth && !chosen.authenticated))) return []
          const label = held ? `Stop using for ${work}` : `Use for ${work}`
          return [{ label, onClick: () => void setRole(role, work, chosen, !held) }]
        }),
        ...(chosen.needsAuth && !chosen.authenticated
          ? [{ label: `Sign in to ${chosen.provider}`, onClick: () => setLogin(chosen.provider) }]
          : []),
        ...(chosen.removable ? [{ label: 'Remove', onClick: () => setRemoving(chosen) }] : []),
      ],
    }
  }, [chosen, quota, askDefault, setRole])
  usePublishInspector(panel)

  const columns: Column<Model>[] = [
    {
      key: 'model',
      header: 'Model',
      width: 'minmax(10rem,1.4fr)',
      cell: (m) => (
        <span className="flex min-w-0 items-baseline gap-2">
          <span className="overflow-hidden text-[0.84375rem] font-medium text-ellipsis whitespace-nowrap">
            {modelName(m)}
          </span>
          <span className="flex-none font-mono text-[0.6875rem] text-fg-subtle">{m.provider}</span>
          {m.project && <span className="flex-none font-mono text-[0.6875rem] text-fg-subtle">project</span>}
          {m.default && <Tag>default</Tag>}
          {m.planner && <Tag>planner</Tag>}
          {m.implementer && <Tag>implementer</Tag>}
        </span>
      ),
    },
    {
      key: 'status',
      header: 'Status',
      width: '6rem',
      cell: (m) => <StatusChip status={state(m)} />,
    },
    {
      key: 'context',
      header: 'Context',
      width: '4.5rem',
      cell: (m) => (
        <span className="font-mono text-[0.75rem] text-fg-muted">
          {m.contextWindow ? compact(m.contextWindow) : '—'}
        </span>
      ),
    },
    {
      key: 'reason',
      header: 'Reason',
      width: '4.25rem',
      cell: (m) => (
        <span className="font-mono text-[0.75rem] text-fg-muted">{m.reasoning ? 'yes' : '—'}</span>
      ),
    },
    {
      key: 'used',
      header: 'In use by',
      width: '6.25rem',
      cell: (m) => {
        const n = inUse(m.ref)
        return (
          <span className="font-mono text-[0.71875rem] text-fg-subtle">
            {n === 0 ? '—' : `${n} run${n > 1 ? 's' : ''}`}
          </span>
        )
      },
    },
    {
      // The canvas's last column is a price per million tokens. The daemon does
      // not carry pricing on this API and inventing a number for a screen a
      // person makes a choice on would be worse than the column being absent,
      // so the slot shows the output cap, which is on the wire.
      key: 'maxout',
      header: 'Max out',
      width: '4.5rem',
      align: 'right',
      cell: (m) => (
        <span className="font-mono text-[0.75rem] text-fg-subtle">
          {m.maxTokens ? compact(m.maxTokens) : '—'}
        </span>
      ),
    },
  ]

  return (
    <>
      <div className="flex-none border-b border-line px-4.5 pt-3.5 pb-3">
        <h1 className="m-0 text-[1.0625rem] font-semibold tracking-[-0.015em]">Models</h1>
        <p className="mt-1 mb-0 text-[0.8125rem] text-fg-muted">
          The routing pool available to agents. Select a row to inspect it; the default is what a
          new session starts on{defaultModel ? ` — currently ${defaultModel}` : ''}.
          {plannerModel && ` Tickets are planned on ${plannerModel}.`}
          {implementerModel && ` Tickets are implemented on ${implementerModel}.`}
        </p>
        <div className="mt-2.5 flex items-center gap-2">
          <FilterInput value={filter} onChange={setFilter} label="Filter models" className="w-70" />
          {canAdd && (
            <button
              type="button"
              onClick={() => setAdding(true)}
              className="h-6.5 rounded-md border border-line px-2.5 text-[0.78125rem] text-fg-muted hover:bg-s0"
            >
              Add models
            </button>
          )}
        </div>
      </div>
      <DataGrid
        label="Models"
        columns={columns}
        rows={shown}
        rowKey={(m) => m.ref}
        minWidth={720}
        selected={(m) => m.ref === selected}
        onSelect={(m) => {
          navigate({ screen: 'models', id: m.ref })
          reveal()
        }}
        empty={
          needle ? (
            <EmptyState inline title={`No model matches “${filter.trim()}”.`} />
          ) : (
            <EmptyState title="No models are added." detail="Add one with Add models." />
          )
        }
      />

      {confirming && (
        <Modal
          title="Make this the default model?"
          subtitle={confirming.ref}
          onClose={() => setConfirming(null)}
          confirm={{ label: 'Set as default', onClick: () => void makeDefault(confirming) }}
        >
          Every session started after this - in a browser or in a terminal - opens on{' '}
          {modelName(confirming)} unless it names another. Conversations already running keep the model
          they started on.
        </Modal>
      )}
      {removing && (
        <Modal
          title="Remove this model?"
          subtitle={removing.ref}
          onClose={() => setRemoving(null)}
          confirm={{ label: 'Remove', danger: true, onClick: () => void remove(removing) }}
        >
          It is taken off the list. Conversations already on it keep it.
        </Modal>
      )}
      {adding && <AddModelDialog onClose={() => setAdding(false)} />}
    </>
  )
}

const ROLES: [ModelRole, string][] = [
  ['planner', 'planning'],
  ['implementer', 'implementation'],
]

function Tag({ children }: { children: string }) {
  return (
    <span className="flex-none rounded-[0.1875rem] border border-line-strong px-1.25 py-px font-mono text-[0.65625rem] text-fg-muted">
      {children}
    </span>
  )
}
