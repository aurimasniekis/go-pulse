import { Box, Center, Text } from '@mantine/core'
import { useVirtualizer } from '@tanstack/react-virtual'
import { useEffect, useId, useRef, useState, type CSSProperties, type KeyboardEvent, type ReactNode } from 'react'
import classes from './VirtualTable.module.css'

export interface Column<T> {
  key: string
  header: ReactNode
  /** CSS grid track, e.g. "90px", "minmax(200px, 1fr)". */
  width: string
  render: (row: T) => ReactNode
  align?: 'left' | 'right'
}

interface Props<T> {
  rows: T[]
  columns: Column<T>[]
  rowKey: (row: T) => string | number
  /** A row was clicked, or Enter / Space was pressed on the active row. */
  onRowClick?: (row: T) => void
  selectedKey?: string | number
  height?: CSSProperties['height']
  empty?: ReactNode
  footer?: ReactNode
  rowHeight?: number
  testId?: string
  /** Accessible name of the grid. */
  label?: string
}

/**
 * Dense, virtualized grid for large lists (PL-UI-007). An ARIA grid: Tab focuses it, the arrow keys, Home, End and Page
 * Up/Down move the active row, Enter or Space activates it (onRowClick).
 */
export function VirtualTable<T>({ rows, columns, rowKey, onRowClick, selectedKey, height = 520, empty, footer, rowHeight = 28, testId, label }: Props<T>) {
  const parent = useRef<HTMLDivElement>(null)
  const uid = useId()
  const virt = useVirtualizer({ count: rows.length, getScrollElement: () => parent.current, estimateSize: () => rowHeight, overscan: 12 })
  // A new row height (the density) must replace the sizes the virtualizer measured at the old one.
  useEffect(() => virt.measure(), [rowHeight]) // eslint-disable-line react-hooks/exhaustive-deps
  const template = columns.map((c) => c.width).join(' ')
  const [active, setActive] = useState(-1)
  const selectedIndex = selectedKey === undefined ? -1 : rows.findIndex((r) => rowKey(r) === selectedKey)

  // The active row follows the selection (a click, a hotkey, the URL), and the selected row is kept in view.
  useEffect(() => {
    if (selectedIndex >= 0) {
      setActive(selectedIndex)
      virt.scrollToIndex(selectedIndex, { align: 'auto' })
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedIndex])
  const activeIndex = Math.min(active, rows.length - 1)

  // A row the virtualizer has unmounted has no element to point at.
  const activeMounted = activeIndex >= 0 && virt.getVirtualItems().some((vi) => vi.index === activeIndex)

  const move = (to: number) => {
    const i = Math.min(rows.length - 1, Math.max(0, to))
    setActive(i)
    virt.scrollToIndex(i, { align: 'auto' })
  }
  const onKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    if (rows.length === 0 || e.altKey || e.ctrlKey || e.metaKey) return
    const page = Math.max(1, Math.floor((parent.current?.clientHeight ?? 280) / rowHeight) - 1)
    const keys: Record<string, number> = {
      ArrowDown: activeIndex + 1,
      ArrowUp: activeIndex < 0 ? rows.length - 1 : activeIndex - 1,
      PageDown: activeIndex + page,
      PageUp: activeIndex - page,
      Home: 0,
      End: rows.length - 1,
    }
    if (e.key in keys) {
      e.preventDefault()
      move(keys[e.key])
    } else if ((e.key === 'Enter' || e.key === ' ') && activeIndex >= 0 && onRowClick) {
      e.preventDefault()
      onRowClick(rows[activeIndex])
    }
  }

  return (
    <Box className={classes.wrap} data-testid={testId}>
      <div
        role="grid"
        aria-label={label}
        aria-rowcount={rows.length + 1}
        aria-colcount={columns.length}
        tabIndex={rows.length > 0 ? 0 : -1}
        aria-activedescendant={activeMounted ? `${uid}-r${activeIndex}` : undefined}
        className={classes.grid}
        onKeyDown={onKeyDown}
      >
        <div role="row" aria-rowindex={1} className={classes.header} style={{ gridTemplateColumns: template }}>
          {columns.map((c) => (
            <div key={c.key} role="columnheader" className={classes.cell} style={{ textAlign: c.align }}>
              {c.header}
            </div>
          ))}
        </div>
        <div ref={parent} role="rowgroup" className={classes.body} style={{ height }}>
          {rows.length === 0 ? (
            <Center h="100%">{empty ?? <Text c="dimmed" size="sm">No rows</Text>}</Center>
          ) : (
            <div style={{ height: virt.getTotalSize(), position: 'relative' }}>
              {virt.getVirtualItems().map((vi) => {
                const row = rows[vi.index]
                const key = rowKey(row)
                return (
                  <div
                    key={key}
                    id={`${uid}-r${vi.index}`}
                    role="row"
                    aria-rowindex={vi.index + 2}
                    aria-selected={key === selectedKey}
                    data-selected={key === selectedKey || undefined}
                    data-active={vi.index === activeIndex || undefined}
                    className={classes.row}
                    onClick={
                      onRowClick
                        ? () => {
                            setActive(vi.index)
                            onRowClick(row)
                          }
                        : undefined
                    }
                    style={{ gridTemplateColumns: template, height: vi.size, transform: `translateY(${vi.start}px)`, cursor: onRowClick ? 'pointer' : undefined }}
                  >
                    {columns.map((c) => (
                      <div key={c.key} role="gridcell" className={classes.cell} style={{ textAlign: c.align }}>
                        {c.render(row)}
                      </div>
                    ))}
                  </div>
                )
              })}
            </div>
          )}
        </div>
      </div>
      {footer && <div className={classes.footer}>{footer}</div>}
    </Box>
  )
}
