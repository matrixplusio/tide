import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MeContext } from '../../app/session'
import { ToastProvider } from '../../components/ui'
import type { Me } from '../../lib/types'
import { EnvDetailPage } from './EnvDetailPage'

const me: Me = {
  user: { id: 1, sub: 'local:alice', username: 'alice', name: 'Alice', groups: [], localGroups: [], method: 'local' },
  scopedGrants: [],
  canView: {},
  permissions: ['services.view', 'releases.create'],
  envPermissions: {},
  canOperate: {},
  envOrder: ['dev'],
  environments: [],
  app: { siteName: 'Tide', confirmReadSeconds: 10, activeFreezes: [] },
}

afterEach(() => vi.unstubAllGlobals())

function renderWith(readOnly: boolean) {
  const deployment = {
    service: 'cart', env: 'dev', domain: 'acme', upstream: 'acme', app: 'cart-dev', namespace: 'acme-dev', sync: 'Synced', health: 'Healthy',
    images: [], kargoProject: 'acme', kargoStage: 'dev', autoPromotion: false, autoHeld: false, workload: true, readOnly,
  }
  const data = { deployment, live: { pods: [], rollouts: [], resources: [] }, releases: [], promotions: [], canOperate: true, can: { create: true, sync: true, restart: true, scale: true, pods: true } }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string) => {
      if (url.startsWith('/api/v1/services/cart/envs/dev')) return new Response(JSON.stringify({ code: 0, msg: 'ok', data }), { status: 200 })
      return new Response(JSON.stringify({ code: 1004, msg: 'nf', data: null }), { status: 404 })
    }),
  )
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <MemoryRouter initialEntries={['/services/cart/envs/dev']}>
          <MeContext.Provider value={me}>
            <Routes>
              <Route path="/services/:service/envs/:env" element={<EnvDetailPage />} />
            </Routes>
          </MeContext.Provider>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  )
}

// On an upstream without Kargo the change forms would only collect input for
// a request the server refuses; the page says why instead.
describe('EnvDetailPage on a read-only upstream', () => {
  it('explains instead of offering changes', async () => {
    renderWith(true)
    expect(await screen.findByText(/上游 acme 未配置 Kargo，只读/)).toBeTruthy()
    expect(screen.queryByRole('tablist', { name: '变更类型' })).toBeNull()
  })
  it('offers changes when the upstream has a Kargo', async () => {
    renderWith(false)
    expect(await screen.findByRole('tablist', { name: '变更类型' })).toBeTruthy()
    expect(screen.queryByText(/未配置 Kargo，只读/)).toBeNull()
  })
})
