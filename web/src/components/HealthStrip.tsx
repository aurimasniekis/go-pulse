import { Link } from '@tanstack/react-router'
import type { HealthItem } from '@/lib/overview'

/** A status dot: the tone is also spelled out in the card text, never colour alone. */
export function Dot({ tone }: { tone: HealthItem['tone'] }) {
  return <span className="pulse-dot" data-tone={tone} aria-hidden />
}

/** One health card: dot and title, the headline value, one line of detail. Links to the page with more. */
export function HealthCard({ item }: { item: HealthItem }) {
  const body = (
    <>
      <span className="pulse-hc-title">
        {!item.plain && <Dot tone={item.tone} />}
        {item.title}
      </span>
      <span className="pulse-hc-value">{item.value}</span>
      <span className="pulse-hc-meta">{item.meta.trim() || ' '}</span>
    </>
  )
  const props = { className: 'pulse-hc', 'data-tone': item.tone, 'data-testid': `health-${item.key}` }
  if (!item.to) return <div {...props}>{body}</div>
  return (
    <Link to={item.to} {...props} aria-label={`${item.title}: ${item.value}. ${item.meta}`.trim()}>
      {body}
    </Link>
  )
}

/** The strip that answers "is anything wrong?": one card per subsystem. */
export function HealthStrip({ items, label = 'Health' }: { items: HealthItem[]; label?: string }) {
  return (
    <section className="pulse-health" aria-label={label} data-testid="health-strip">
      {items.map((i) => (
        <HealthCard key={i.key} item={i} />
      ))}
    </section>
  )
}
