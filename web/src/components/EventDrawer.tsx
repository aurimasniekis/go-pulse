import { Drawer } from '@mantine/core'
import type { EventDTO } from '@/api/client'
import { useSystemInfo } from '@/api/queries'
import { EventDetail } from './EventDetail'

/** Detail of one event in a drawer (the Live tail); the Explorer docks the same content in a pane. */
export function EventDrawer({ event, onClose }: { event: EventDTO | null; onClose: () => void }) {
  const publicUrl = useSystemInfo(event !== null).data?.connect.public_url ?? ''
  return (
    <Drawer opened={event !== null} onClose={onClose} position="right" size="xl" title={event ? `${event.stream} #${event.seq}` : ''} data-testid="event-drawer">
      {event && <EventDetail event={event} publicUrl={publicUrl} />}
    </Drawer>
  )
}
