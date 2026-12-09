/**
 * What the palette offers, and how it is filtered.
 *
 * The list is phase one's: the canvas also carries projects, tickets, epics and
 * worktrees, and every one of those would be a command that navigates to an
 * empty state. A palette that offers what does not work is worse than a short
 * palette.
 */

import { navigate } from '@/lib/route'
import type { Route } from '@/lib/route'
import {
  compose,
  flash,
  openSession,
  patchNewTicket,
  setPalette,
  setQuick,
  signOut,
  store,
  toggleInspector,
  toggleTheme,
} from '@/state/app'
import type { AppState } from '@/state/app'
import { NOT_HERE } from '@/state/slash'

export type PaletteGroup = 'Navigate' | 'Create' | 'Execute' | 'Preferences'

export type PaletteItem = {
  id: string
  label: string
  hint: string
  icon: string
  group: PaletteGroup
  /**
   * An alternative text a query may match, scored alongside the visible label
   * and hint with the same rules. Optional: items without it match exactly as
   * they did before.
   */
  search?: string
  run: () => void
}

const go = (route: Route) => () => {
  setPalette(false)
  navigate(route)
}

/** The commands this daemon can actually carry out, given its feature map. */
export function paletteItems(state: AppState): PaletteItem[] {
  const features = state.meta?.features ?? {}
  const items: PaletteItem[] = []

  if (features.runs) {
    items.push({
      id: 'sessions',
      label: 'Open agent session',
      hint: 'steer a run manually',
      icon: '▭',
      group: 'Navigate',
      run: go({ screen: 'chat' }),
    })
    items.push({
      id: 'new-session',
      label: 'New session',
      hint: 'empty transcript',
      icon: '+',
      group: 'Create',
      run: () => {
        setPalette(false)
        void openSession()
      },
    })
  }
  if (features.activity) {
    items.push({
      id: 'activity',
      label: 'Activity feed',
      hint: 'everything this daemon did',
      icon: '≡',
      group: 'Navigate',
      run: go({ screen: 'activity' }),
    })
  }
  if (features.models) {
    items.push({
      id: 'models',
      label: 'Switch model',
      hint: state.meta?.defaultModel ?? 'the routing pool',
      icon: '◇',
      group: 'Execute',
      run: go({ screen: 'models' }),
    })
  }
  if (features.skills) {
    items.push({
      id: 'skills',
      label: 'Open skill',
      hint: `${state.skills.items.length} loaded`,
      icon: '◈',
      group: 'Navigate',
      run: go({ screen: 'skills' }),
    })
    const pending = state.skills.pending?.names.length ?? 0
    if (pending > 0) {
      items.push({
        id: 'trust-skills',
        label: 'Review project skills',
        hint: `${pending} awaiting approval`,
        icon: '!',
        group: 'Execute',
        run: go({ screen: 'skills' }),
      })
    }
  }
  if (features.projects && state.project) {
    items.push({
      id: 'project-settings',
      label: 'Project settings',
      hint: 'of the selected project',
      icon: '⚙',
      group: 'Navigate',
      run: go({ screen: 'settings', id: state.project }),
    })
  }
  if (features.tickets && state.project) {
    items.push({
      id: 'new-ticket',
      label: 'New ticket',
      hint: 'in the selected project',
      icon: '+',
      group: 'Create',
      run: () => {
        setPalette(false)
        navigate({ screen: 'tickets' })
        patchNewTicket(true)
      },
    })
    for (const t of state.tickets) {
      items.push({
        id: `ticket-${t.id}`,
        // The ID and title are what tells one ticket from the next, so they lead
        // the row; what the row does stays searchable in the hint. The ID-first
        // layout pushed "Open ticket" past the ID, so a combined query like
        // "open ticket TCK-2" found nothing; the action-first text lives on as
        // an alternative match.
        label: `${t.id} · ${t.title}`,
        hint: 'Open ticket',
        search: `open ticket ${t.id} ${t.title}`,
        icon: '#',
        group: 'Navigate',
        run: go({ screen: 'task', id: t.id }),
      })
    }
  }
  items.push({
    id: 'quick-chat',
    label: 'Quick chat',
    hint: '⌘J · ask anything',
    icon: '▭',
    group: 'Navigate',
    run: () => {
      setPalette(false)
      setQuick(true)
    },
  })
  // The daemon's own catalogue. A command is run inside a conversation, so this
  // drops the person into the composer with it typed, which is where a slash
  // command is entered anyway.
  //
  // The daemon spells these with the slash already on ("/new"), so it is put
  // back only when it is missing - a label of "//new" would be a command nobody
  // could find by typing its name.
  for (const c of state.commands) {
    const name = c.name.startsWith('/') ? c.name : `/${c.name}`
    if (NOT_HERE.has(name)) continue
    items.push({
      id: `cmd-${name}`,
      label: name,
      hint: c.description,
      icon: '›',
      group: 'Execute',
      run: () => {
        setPalette(false)
        compose(`${name} `)
      },
    })
  }
  items.push(
    {
      id: 'theme',
      label: 'Toggle theme',
      hint: 'mocha / latte',
      icon: '◐',
      group: 'Preferences',
      run: () => {
        setPalette(false)
        toggleTheme()
        flash(`Theme: ${store.get().theme}`)
      },
    },
    {
      id: 'inspector',
      label: 'Toggle inspector',
      hint: 'the panel on the right',
      icon: '▤',
      group: 'Preferences',
      run: () => {
        setPalette(false)
        toggleInspector()
      },
    },
    {
      id: 'sign-out',
      label: 'Sign out',
      hint: 'this browser only',
      icon: '⏏',
      group: 'Preferences',
      run: () => {
        setPalette(false)
        void signOut()
      },
    },
  )
  return items
}

/**
 * A subsequence match over the label and the hint.
 *
 * Subsequence rather than substring because that is what makes a palette worth
 * having: "nsn" finds "New session". The score prefers an early, tight match,
 * so the thing whose name starts with what was typed comes first.
 */
/** The subsequence score of one text, or -1 when a character never shows up. */
function subsequenceScore(haystack: string, needle: string): number {
  let at = -1
  let first = -1
  let gaps = 0
  for (const ch of needle) {
    const found = haystack.indexOf(ch, at + 1)
    if (found < 0) return -1
    if (first < 0) first = found
    else gaps += found - at - 1
    at = found
  }
  return first * 2 + gaps
}

export function score(item: PaletteItem, query: string): number {
  if (!query) return 0
  const needle = query.toLowerCase().replace(/\s+/g, '')
  const visible = subsequenceScore(
    `${item.label} ${item.hint}`.toLowerCase(),
    needle,
  )
  // An item's alternative search text is a second way in, never a bonus: the
  // tighter of the two matches wins, so nothing is pushed down the list.
  const alternative =
    item.search === undefined
      ? -1
      : subsequenceScore(item.search.toLowerCase(), needle)
  if (visible < 0) return alternative
  if (alternative < 0) return visible
  return Math.min(visible, alternative)
}

export function filter(items: PaletteItem[], query: string): PaletteItem[] {
  if (!query.trim()) return items
  return items
    .map((item) => ({ item, s: score(item, query) }))
    .filter(({ s }) => s >= 0)
    .sort((a, b) => a.s - b.s)
    .map(({ item }) => item)
}

const GROUP_ORDER: PaletteGroup[] = ['Navigate', 'Create', 'Execute', 'Preferences']

/** The filtered list, grouped and flattened in the canvas's group order. */
export function ordered(items: PaletteItem[], query: string): PaletteItem[] {
  const matched = filter(items, query)
  if (query.trim()) return matched
  return GROUP_ORDER.flatMap((g) => matched.filter((i) => i.group === g))
}
