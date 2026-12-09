import { render } from '@testing-library/react'
import { expect, test, vi } from 'vitest'
import { EventKind } from '@/lib/wire'
import type { RunEvent } from '@/lib/wire'
import { applyAll, emptyRun } from '@/state/run'
import { EventStream } from './EventStream'

const thought = (seq: number, text: string) =>
  ({ seq, time: '2026-12-07T12:00:00Z', kind: EventKind.Reasoning, text }) as RunEvent

test('debug', () => {
  const { rows: first } = applyAll(emptyRun(), [thought(1, 'first')])
  const { rows: second } = applyAll(emptyRun(), [thought(1, 'first'), thought(2, 'second')])
  console.log('keys', first.map(r => r.key), second.map(r => r.key))
  const { container, rerender } = render(<EventStream rows={first} label="Run" />)
  const log = container.querySelector('[role="log"]')!
  console.log('log found', !!log, log.className)
  const scrolls: number[] = []
  Object.defineProperty(log, 'scrollHeight', { get: () => 1234, configurable: true })
  Object.defineProperty(log, 'scrollTop', {
    get: () => 0,
    set: (v: number) => scrolls.push(v),
    configurable: true,
  })
  console.log('own scrollTop desc', !!Object.getOwnPropertyDescriptor(log, 'scrollTop'))
  log.scrollTop = 999
  console.log('after manual set', scrolls)
  rerender(<EventStream rows={second} label="Run" />)
  console.log('scrolls', scrolls)
  expect(log).toBeTruthy()
})
