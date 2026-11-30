export function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <section className="flex flex-col gap-2">
      <h2 className="m-0 text-[0.8125rem] font-semibold">{title}</h2>
      {children}
    </section>
  )
}
