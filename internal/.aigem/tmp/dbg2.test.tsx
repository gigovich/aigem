import { expect, test } from 'vitest'
import { EventKind } from '@/lib/wire'
import type { RunEvent } from '@/lib/wire'
import { applyAll, emptyRun } from '@/state/run'

const thought = (seq: number, text: string) =>
  ({ seq, time: '2026-12-07T12:00:00Z', kind: EventKind.Reasoning, text }) as RunEvent

test('debug applyAll', () => {
  const r1 = applyAll(emptyRun(), [thought(1, 'first')])
  console.log('after first:', r1.rows.map(r => r.key))
  
  const r2 = applyAll(emptyRun(), [thought(1, 'first'), thought(2, 'second')])
  console.log('after both:', r2.rows.map(r => r.key))
  
  expect(r2.rows.length).toBe(2)
})
