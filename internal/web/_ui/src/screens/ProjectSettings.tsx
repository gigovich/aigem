import { useState } from 'react'
import { api } from '@/lib/api'
import { replace } from '@/lib/route'
import { explain, flash, reloadProjects, useApp } from '@/state/app'
import { EmptyState } from '@/ui/EmptyState'
import { Modal } from '@/ui/Modal'
import { BUTTON } from './Task'
import { DispatchControls, INPUT } from './Tickets'

const DANGER =
  'h-6.5 rounded-md border border-attention px-2.5 text-[0.78125rem] text-attention hover:brightness-110'

export function ProjectSettings({ id = '' }: { id?: string }) {
  const project = useApp((s) => s.projects.find((p) => p.id === id))
  if (!project) {
    return <EmptyState title="No such project." detail="It may have been removed. Choose one in the sidebar." />
  }
  return (
    <div className="flex min-h-0 flex-1 flex-col gap-5 overflow-auto px-4.5 py-3.5">
      <div>
        <h1 className="m-0 text-[1.0625rem] font-semibold tracking-[-0.015em]">{project.name}</h1>
        <p className="m-0 font-mono text-[0.75rem] text-fg-subtle">{project.dir}</p>
      </div>
      <General key={project.name} id={id} name={project.name} />
      <Section title="Tickets">
        <div className="flex items-center gap-2 text-[0.78125rem] text-fg-subtle">
          <DispatchControls id={id} />
        </div>
      </Section>
      <Section title="Trust">
        <p className="m-0 text-[0.78125rem] text-fg-subtle">Hooks and MCP servers approved for this project.</p>
      </Section>
      <Section title="Path grants">
        <p className="m-0 text-[0.78125rem] text-fg-subtle">Directories outside the project that runs may use.</p>
      </Section>
      <DangerZone id={id} name={project.name} />
    </div>
  )
}

function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <section className="flex flex-col gap-2">
      <h2 className="m-0 text-[0.8125rem] font-semibold">{title}</h2>
      {children}
    </section>
  )
}

function General({ id, name }: { id: string; name: string }) {
  const [value, setValue] = useState(name)
  const trimmed = value.trim()

  const save = async () => {
    try {
      await api.updateProject(id, { name: trimmed })
      await reloadProjects()
      flash('Saved')
    } catch (err) {
      flash(explain(err))
    }
  }

  return (
    <Section title="General">
      <form
        className="flex items-end gap-2"
        onSubmit={(e) => {
          e.preventDefault()
          void save()
        }}
      >
        <label className="flex flex-col gap-1 text-[0.78125rem] text-fg-subtle">
          Name
          <input value={value} onChange={(e) => setValue(e.target.value)} className={INPUT} />
        </label>
        <button type="submit" disabled={!trimmed || trimmed === name} className={`${BUTTON} disabled:opacity-50`}>
          Save
        </button>
      </form>
    </Section>
  )
}

function DangerZone({ id, name }: { id: string; name: string }) {
  const [asking, setAsking] = useState(false)

  const remove = async () => {
    setAsking(false)
    try {
      await api.removeProject(id)
      await reloadProjects()
      replace({ screen: 'chat' })
      flash(`Removed ${name}`)
    } catch (err) {
      flash(explain(err))
    }
  }

  return (
    <Section title="Danger zone">
      <div>
        <button type="button" onClick={() => setAsking(true)} className={DANGER}>
          Remove project
        </button>
      </div>
      {asking && (
        <Modal
          title={`Remove ${name}?`}
          onClose={() => setAsking(false)}
          confirm={{ label: 'Remove', danger: true, onClick: () => void remove() }}
        >
          The project leaves aigem. Its files are kept on disk as they are.
        </Modal>
      )}
    </Section>
  )
}
