import { useEffect, useState } from 'react'
import { ansiNodes } from '@/lib/ansi'
import { api } from '@/lib/api'
import { explain } from '@/state/app'
import { Modal } from '@/ui/Modal'

/**
 * The whole of a tool result the timeline only kept the head of.
 *
 * The route answers `text/plain` with the tool's own output and nothing around
 * it, so this renders it as text - never as markup. It is the output of a
 * command the agent ran against files somebody else may have written. A bash
 * result is the exception to plain text: its terminal colour codes are drawn
 * as styling, the same way the timeline row draws them.
 */
export function BlobDialog({
  runId,
  seq,
  bash = false,
  onClose,
}: {
  runId: string
  seq: number
  /** The row that opened this was a bash result; interpret its ANSI codes. */
  bash?: boolean
  onClose: () => void
}) {
  const [body, setBody] = useState<string | null>(null)
  const [error, setError] = useState('')

  useEffect(() => {
    const abort = new AbortController()
    void api
      .runBlob(runId, seq, abort.signal)
      .then(setBody)
      .catch((err: unknown) => {
        if (abort.signal.aborted) return
        setError(explain(err))
      })
    return () => abort.abort()
  }, [runId, seq])

  return (
    <Modal title="Tool output" subtitle={`event ${seq}`} onClose={onClose} cancelLabel="Close" width={760}>
      {error && <p className="m-0 text-danger">{error}</p>}
      {body === null && !error && <p className="m-0">Reading it…</p>}
      {body !== null && (
        <pre className="m-0 max-h-[60vh] overflow-auto rounded-md border border-line bg-bg p-3 font-mono text-[0.78125rem] whitespace-pre-wrap">
          {bash ? ansiNodes(body) : body}
        </pre>
      )}
    </Modal>
  )
}
