import { describe, expect, it } from 'vitest'
import { slowByKindText, slowReasonText, slowWho } from './slow'

describe('slow consumer text', () => {
  it('shortens the server reason', () => {
    expect(slowReasonText('Slow Consumer (Pending Bytes)')).toBe('pending bytes limit')
    expect(slowReasonText('Slow Consumer (Write Deadline)')).toBe('write deadline')
    expect(slowReasonText('')).toBe('—')
  })
  it('names the consumer: client, connection, address, then cid', () => {
    expect(slowWho({ client_name: 'media-indexer', connection_name: 'w1', ip: '192.0.2.1', cid: 4 })).toBe('media-indexer')
    expect(slowWho({ connection_name: 'w1', ip: '192.0.2.1', cid: 4 })).toBe('w1')
    expect(slowWho({ ip: '192.0.2.1', cid: 4 })).toBe('connection from 192.0.2.1')
    expect(slowWho({ cid: 4 })).toBe('connection 4')
  })
  it('lists the kinds that have a count', () => {
    expect(slowByKindText({ clients: 2, routes: 1, gateways: 0, leafs: 0 })).toBe('2 clients · 1 route')
    expect(slowByKindText({ clients: 0, routes: 0, gateways: 0, leafs: 3 })).toBe('3 leaf nodes')
    expect(slowByKindText(undefined)).toBe('')
  })
})
