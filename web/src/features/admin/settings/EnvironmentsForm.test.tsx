import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { ToastProvider } from '../../../components/ui'
import { MeContext } from '../../../app/session'
import type { Me, Permission } from '../../../lib/types'
import { EnvironmentsForm } from './EnvironmentsForm'

function show(permissions: Permission[]) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const me = { permissions } as unknown as Me
  return render(
    <MemoryRouter>
      <QueryClientProvider client={qc}>
        <MeContext.Provider value={me}>
          <ToastProvider>
            <EnvironmentsForm initial={{ items: [{ name: 'dev', displayName: '', description: '', upstream: '', promotesFrom: '', tier: 'development', ci: 'approve' }] }} upstreams={[]} />
          </ToastProvider>
        </MeContext.Provider>
      </QueryClientProvider>
    </MemoryRouter>,
  )
}

function tokenRequests(fetch: ReturnType<typeof vi.fn>) {
  return fetch.mock.calls.filter(([url]) => String(url).includes('/api/v1/ci/tokens')).length
}

describe('EnvironmentsForm', () => {
  afterEach(() => vi.unstubAllGlobals())

  // Listing CI tokens is refused, and audited as refused, without ci.manage
  // or settings.manage: someone who only manages environments must not
  // leave a denial in the audit log every time the page opens.
  it('asks for CI tokens only when it may list them', async () => {
    const fetch = vi.fn(async () => new Response(JSON.stringify({ code: 0, data: { items: [] } }), { headers: { 'Content-Type': 'application/json' } }))
    vi.stubGlobal('fetch', fetch)
    show(['environments.manage'])
    await screen.findByDisplayValue('dev')
    await new Promise((r) => setTimeout(r, 20))
    expect(tokenRequests(fetch)).toBe(0)

    show(['environments.manage', 'ci.manage'])
    await vi.waitFor(() => expect(tokenRequests(fetch)).toBe(1))
  })
})
