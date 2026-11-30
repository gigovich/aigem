import { memo } from 'react'
import ReactMarkdown from 'react-markdown'
import type { Components } from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { safeHref } from '@/lib/text'

type Props = { source: string; className?: string; inline?: boolean }

// The parser is quadratic on crafted input (20 KB of `*a` takes seconds), so longer text stays text.
const MAX_PARSED = 20_000

// Untrusted text: raw HTML stays text, images are named and never fetched, and `a` is the only
// URL check - `keep` turns react-markdown's own off so `safeHref` alone decides.
const keep = (url: string) => url

const COMPONENTS: Components = {
  a: ({ href = '', children }) => {
    const url = safeHref(href)
    if (!url) {
      return (
        <span>
          {children} ({href})
        </span>
      )
    }
    return (
      <a href={url} rel="noreferrer noopener" target="_blank">
        {children}
      </a>
    )
  },
  img: ({ alt }) => <span>{alt ? `[image: ${alt}]` : '[image]'}</span>,
}

const SPANS =
  '[&_strong]:font-semibold [&_strong]:text-fg ' +
  '[&_code]:rounded-sm [&_code]:bg-s0 [&_code]:px-1 [&_code]:font-mono [&_code]:text-[0.92em]'

const BLOCKS =
  '[&>:first-child]:mt-0 [&>:last-child]:mb-0 ' +
  '[&_h1]:mt-4 [&_h1]:mb-2 [&_h1]:text-[1rem] [&_h1]:font-semibold [&_h1]:text-fg ' +
  '[&_h2]:mt-4 [&_h2]:mb-2 [&_h2]:text-[0.90625rem] [&_h2]:font-semibold [&_h2]:text-fg ' +
  '[&_h3]:mt-3 [&_h3]:mb-1 [&_h3]:text-[0.84375rem] [&_h3]:font-semibold [&_h3]:text-fg ' +
  '[&_h4,&_h5,&_h6]:mt-3 [&_h4,&_h5,&_h6]:mb-1 [&_h4,&_h5,&_h6]:font-semibold [&_h4,&_h5,&_h6]:text-fg ' +
  '[&_p]:my-2 [&_li]:my-1 [&_ol]:my-2 [&_ol]:list-decimal [&_ol]:pl-5 [&_ul]:my-2 [&_ul]:list-disc [&_ul]:pl-5 ' +
  '[&_ul.contains-task-list]:list-none ' +
  '[&_blockquote]:my-2 [&_blockquote]:border-l-2 [&_blockquote]:border-line [&_blockquote]:pl-3 ' +
  '[&_hr]:my-3 [&_hr]:border-line ' +
  '[&_pre]:my-3 [&_pre]:overflow-x-auto [&_pre]:rounded-md [&_pre]:border [&_pre]:border-line ' +
  '[&_pre]:bg-bg [&_pre]:p-3 [&_pre]:text-[0.78125rem] [&_pre_code]:bg-transparent [&_pre_code]:p-0 ' +
  '[&_table]:my-3 [&_table]:block [&_table]:overflow-x-auto [&_table]:border-collapse [&_table]:text-[0.8125rem] ' +
  '[&_th]:border [&_th]:border-line [&_th]:bg-s0 [&_th]:px-2 [&_th]:py-1 [&_th]:text-left [&_th]:font-semibold ' +
  '[&_th]:text-fg [&_td]:border [&_td]:border-line [&_td]:px-2 [&_td]:py-1 [&_td]:align-top'

const INLINE = ['code', 'del', 'em', 'strong']

/** GitHub-flavoured Markdown; `inline` keeps only the spans of one line, for rows that are buttons. */
export const Markdown = memo(function Markdown({ source, className = '', inline = false }: Props) {
  // The caller's own text colour wins: two utilities for one property race on stylesheet order.
  const muted = className.includes('text-fg') ? '' : 'text-fg-muted'
  if (source.length > MAX_PARSED) {
    return <div className={`max-w-[88ch] whitespace-pre-wrap ${muted} ${className}`}>{source}</div>
  }
  const md = (
    <ReactMarkdown
      remarkPlugins={[remarkGfm]}
      components={COMPONENTS}
      urlTransform={keep}
      allowedElements={inline ? INLINE : undefined}
      unwrapDisallowed={inline}
    >
      {source}
    </ReactMarkdown>
  )
  if (inline) return <span className={`${SPANS} ${className}`}>{md}</span>
  const box = `max-w-[88ch] text-[0.84375rem] leading-[1.55] text-pretty ${SPANS} ${BLOCKS}`
  return <div className={`${box} ${muted} ${className}`}>{md}</div>
})
