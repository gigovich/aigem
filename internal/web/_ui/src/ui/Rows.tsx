export type Row = { icon: string; color?: string; text: string; meta?: string }

type Props = {
  title?: string
  rows: Row[]
  mono?: boolean
}

export function Rows({ title, rows, mono = false }: Props) {
  return (
    <div className="p-3">
      <h3 className="mb-1.75 text-[0.6875rem] font-semibold tracking-[.07em] text-fg-subtle uppercase">
        {title}
      </h3>
      {rows.map((row, i) => (
        <div
          key={i}
          className={`flex min-h-6.5 items-center gap-2 ${mono ? 'font-mono' : ''}`}
        >
          <span
            aria-hidden="true"
            className="text-[0.6875rem]"
            style={{ color: row.color ?? 'var(--fg-subtle)' }}
          >
            {row.icon}
          </span>
          <span className="overflow-hidden text-[0.78125rem] text-ellipsis whitespace-nowrap text-fg-muted">
            {row.text}
          </span>
          {row.meta && (
            <span className="ml-auto font-mono text-[0.6875rem] text-fg-subtle">{row.meta}</span>
          )}
        </div>
      ))}
    </div>
  )
}
