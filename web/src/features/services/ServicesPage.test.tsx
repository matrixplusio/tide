import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MeContext } from '../../app/session'
import { ToastProvider } from '../../components/ui'
import type { Me } from '../../lib/types'
import { ServicesPage } from './ServicesPage'

const me: Me = {
  user: { id: 1, sub: 'local:alice', username: 'alice', name: 'Alice', groups: [], localGroups: [], method: 'local' },
  scopedGrants: [],
  canView: {},
  permissions: ['services.view'],
  envPermissions: {},
  canOperate: {},
  envOrder: ['dev'],
  environments: [],
  app: { siteName: 'Tide', confirmReadSeconds: 10, activeFreezes: [] },
}

afterEach(() => vi.unstubAllGlobals())

// Regression: an upstream that listed no Applications came back as
// "services": null from older servers, and the page went blank.
describe('ServicesPage', () => {
  it('shows the empty state when the server sends no services list', async () => {
    const data = { services: null, envOrder: ['dev'], upstreams: [{ name: 'acme', envs: null, catalog: { applications: 0, kept: 0 } }], at: '2026-12-24T00:00:00Z', inFlight: {} }
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(JSON.stringify({ code: 0, msg: 'ok', data }), { status: 200 })),
    )
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <ToastProvider>
          <MemoryRouter initialEntries={['/services']}>
            <MeContext.Provider value={me}>
              <ServicesPage />
            </MeContext.Provider>
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    )
    expect(await screen.findByText('还没有服务')).toBeTruthy()
  })
})
