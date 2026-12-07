import { render, screen } from '@testing-library/react'
import { expect, test } from 'vitest'
import { EventKind } from '@/lib/wire'
import type { RunEvent } from '@/lib/wire'
import { applyAll, emptyRun } from '@/state/run'
import { EventStream } from './EventStream'

const thought = (seq: number, text: string) =>
  ({ seq, time: '2026-12-07T12:00:00Z', kind: EventKind.Reasoning, text }) as RunEvent

test('thinking is drawn closed, and opens to the whole thought', () => {
  const { rows } = applyAll(emptyRun(), [thought(1, 'Read the'), thought(2, ' store first.')])
  render(<EventStream rows={rows} label="Run" />)
  const details = screen.getByText('Thinking').closest('details')
  expect(details).not.toHaveAttribute('open')
  expect(details).toHaveTextContent('Read the store first.')
})
