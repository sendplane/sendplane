import type { Transport } from '@sendplane/api'

/** Where a transport hands mail over to; which fields exist depends on its `kind`. */
export function transportEndpoint(transport: Transport): string {
  if (transport.kind === 'cloudflare') {
    return ['Cloudflare', transport.account_id].filter(Boolean).join(' ')
  }
  return transport.host ? `${transport.host}:${transport.port}` : '—'
}
