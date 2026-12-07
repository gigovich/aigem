import { render, screen } from '@testing-library/react'
import { expect, test } from 'vitest'
import { EventKind } from '@/lib/wire'
import { toRow } from '@/state/eventrow'
import { EventStream } from './EventStream'

test('thinking is drawn closed, and opens to the whole thought', () => {
  const row = toRow({ seq: 1, time: '2026-12-07T12:00:00Z', kind: EventKind.Reasoning, text: 'Read the store first.' })
  render(<EventStream rows={row ? [row] : []} label="Run" />)
  const details = screen.getByText('Thinking').closest('details')
  expect(details).not.toHaveAttribute('open')
  expect(details).toHaveTextContent('Read the store first.')
})
