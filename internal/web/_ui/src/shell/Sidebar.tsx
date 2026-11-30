import { navigate } from '@/lib/route'
import type { Route, Screen } from '@/lib/route'
import type { Feature } from '@/lib/wire'
import { inProject, selectProject, setNav, signOut, useApp } from '@/state/app'
import { needingYou } from '@/state/tickets'
import type { AppState } from '@/state/app'

type Item = { screen: Screen; label: string; icon: string; feature?: Feature }

const TOP: Item[] = [
  { screen: 'tickets', label: 'Tickets', icon: '▤' },
  { screen: 'chat', label: 'Sessions', icon: '▭', feature: 'runs' },
  { screen: 'activity', label: 'Activity', icon: '≡', feature: 'activity' },
]

const BOTTOM: Item[] = [
  { screen: 'models', label: 'Models', icon: '◇', feature: 'models' },
  { screen: 'skills', label: 'Skills', icon: '◈', feature: 'skills' },
  { screen: 'repos', label: 'Worktrees', icon: '⌥', feature: 'projects' },
]

type Props = { route: Route; onNewProject: () => void }

/**
 * The navigation column.
 *
 * A row whose feature the daemon does not serve is not drawn at all. That is
 * the feature map doing its job: a build without a state directory has no
 * activity feed, and offering the screen would be offering one that can never
 * hold anything.
 */
function countsOf(s: AppState): Partial<Record<Screen, number>> {
  // With projects on, the Sessions screen shows one project at a time, and a
  // badge counting every run the daemon holds would not match the list below it.
  const runs = s.meta?.features?.projects === true ? inProject(s.runs, s.project) : s.runs
  return {
    chat: runs.filter((r) => r.live).length,
    models: s.models.length,
    skills: s.skills.items.length,
    tickets: needingYou(s.tickets).length,
  }
}

export function Sidebar({ route, onNewProject }: Props) {
  const { features, counts, phone, projects, project } = useApp((s) => ({
    features: s.meta?.features ?? {},
    phone: s.phone,
    // Partial on purpose: three of the rows have nothing to count, and a full
    // record would need a zero for each - which the row would then draw.
    counts: countsOf(s),
    projects: s.projects,
    project: s.project,
  }))

  const hasProjects = features.projects === true

  const row = (item: Item) => {
    if (item.feature && features[item.feature] !== true) return null
    const active = route.screen === item.screen
    const count = counts[item.screen]
    const needs = item.screen === 'tickets'
    return (
      <button
        key={item.screen}
        type="button"
        aria-current={active ? 'page' : undefined}
        onClick={() => {
          navigate({ screen: item.screen })
          setNav(false)
        }}
        className={`flex h-6.5 w-full items-center gap-2 rounded-[0.3125rem] px-2 text-left hover:bg-s0 ${
          active ? 'bg-s0 font-medium text-fg' : 'text-fg-muted'
        }`}
      >
        <span aria-hidden="true" className="w-3.25 text-center text-[0.75rem] text-fg-subtle">
          {item.icon}
        </span>
        <span>{item.label}</span>
        {count ? (
          <span
            title={needs ? `${count} tickets of this project need you` : undefined}
            className={`ml-auto font-mono text-[0.6875rem] ${needs ? 'text-attention' : 'text-fg-subtle'}`}
          >
            {count}
          </span>
        ) : null}
      </button>
    )
  }

  return (
    <nav
      aria-label="Navigation"
      className="flex flex-none flex-col overflow-y-auto border-r border-line bg-shell"
      style={{ width: phone ? '100%' : 'var(--rail)' }}
    >
      <div className="px-1.5 pt-2 pb-1.5">{TOP.map(row)}</div>

      <div aria-hidden="true" className="mx-2.5 mt-0.5 mb-2 h-px bg-line" />

      <div className="px-1.5">
        <div className="flex items-center pt-0 pr-1 pb-1.25 pl-2">
          <h2 className="m-0 text-[0.6875rem] font-semibold tracking-[.07em] text-fg-subtle uppercase">
            Projects
          </h2>
          {hasProjects && (
            <button
              type="button"
              onClick={onNewProject}
              aria-label="New project"
              title="New project"
              className="ml-auto grid size-4.5 place-items-center rounded-[0.25rem] text-[0.875rem] text-fg-subtle hover:bg-s0 hover:text-fg"
            >
              <span aria-hidden="true">+</span>
            </button>
          )}
        </div>
        {hasProjects ? (
          <ul aria-label="Projects" className="m-0 list-none p-0">
            {projects.map((p) => {
              const active = p.id === project
              return (
                <li key={p.id} className="flex items-center">
                  <button
                    type="button"
                    aria-current={active ? 'true' : undefined}
                    title={p.loadError ?? p.dir}
                    onClick={() => {
                      selectProject(p.id)
                      setNav(false)
                    }}
                    className={`flex h-6.5 min-w-0 flex-1 items-center gap-2 rounded-[0.3125rem] px-2 text-left
                      hover:bg-s0 ${active ? 'bg-s0 font-medium text-fg' : 'text-fg-muted'}`}
                  >
                    <span aria-hidden="true" className="w-3.25 text-center text-[0.75rem] text-fg-subtle">
                      ▪
                    </span>
                    <span className="min-w-0 flex-1 overflow-hidden text-ellipsis whitespace-nowrap">
                      {p.name}
                    </span>
                    {p.loadError && (
                      <>
                        <span aria-hidden="true" className="text-[0.6875rem] text-attention">
                          !
                        </span>
                        <span className="sr-only">failed to load</span>
                      </>
                    )}
                  </button>
                  <button
                    type="button"
                    aria-label={`Settings for ${p.name}`}
                    title={`Settings for ${p.name}`}
                    onClick={() => {
                      navigate({ screen: 'settings', id: p.id })
                      setNav(false)
                    }}
                    className={`h-6.5 w-6 flex-none rounded-[0.3125rem] text-[0.75rem] text-fg-subtle
                      hover:bg-s0 hover:text-fg`}
                  >
                    ⚙
                  </button>
                </li>
              )
            })}
          </ul>
        ) : (
          <p className="m-0 px-2 pb-1 text-[0.75rem] text-fg-subtle">This daemon serves no projects.</p>
        )}
      </div>

      <div aria-hidden="true" className="mx-2.5 my-2 h-px bg-line" />

      <div className="px-1.5 pb-2.5">{BOTTOM.map(row)}</div>

      <div className="mt-auto flex items-center gap-2 border-t border-line p-2.5">
        <span
          aria-hidden="true"
          className="grid size-5 flex-none place-items-center rounded-[0.25rem] bg-s1 text-[0.6875rem] font-semibold text-fg-muted"
        >
          ⌂
        </span>
        <div className="min-w-0">
          <div className="overflow-hidden text-[0.78125rem] text-ellipsis whitespace-nowrap">Local</div>
          <div className="font-mono text-[0.65625rem] text-fg-subtle">local · agent host</div>
        </div>
        <button
          type="button"
          onClick={() => void signOut()}
          aria-label="Sign out"
          title="Sign out of this browser"
          className="ml-auto grid size-5.5 flex-none place-items-center rounded-[0.25rem] text-[0.8125rem] text-fg-subtle hover:bg-s0 hover:text-fg"
        >
          <span aria-hidden="true">⏏</span>
        </button>
      </div>
    </nav>
  )
}
