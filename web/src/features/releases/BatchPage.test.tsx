import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MeContext } from '../../app/session'
import { ToastProvider } from '../../components/ui'
import type { Me } from '../../lib/types'
import { BatchPage } from './BatchPage'

const me: Me = {
  user: { id: 1, sub: 'local:alice', username: 'alice', name: 'Alice', groups: [], localGroups: [], method: 'local' },
  scopedGrants: [{ permissions: ['releases.create', 'releases.sync', 'releases.restart'], envs: ['dev'], projects: [], types: [] }],
  canView: {},
  permissions: [],
  envPermissions: { dev: ['releases.create', 'releases.sync', 'releases.restart'] },
  canOperate: {},
  envOrder: ['dev'],
  environments: [{ name: 'dev', displayName: 'dev', tier: 'development', description: '' }],
  app: { siteName: 'Tide', confirmReadSeconds: 10, activeFreezes: [] },
}

const dep = (service: string, readOnly: boolean) => ({
  service, env: 'dev', domain: 'shop', project: 'acme', upstream: readOnly ? 'acme-ro' : 'acme', app: `${service}-dev`, namespace: 'acme-dev',
  sync: 'OutOfSync', health: 'Healthy', images: [], kargoProject: 'acme', kargoStage: 'dev', autoPromotion: false, autoHeld: false, workload: true, readOnly,
})

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

// A service on a read-only upstream is listed with the others but cannot be
// picked: the whole batch would otherwise be refused for its sake.
describe('BatchPage on a read-only upstream', () => {
  it('shows the service but will not pick it, even where a sync would preselect it', async () => {
    localStorage.setItem('tide.batch.scope', JSON.stringify({ env: 'dev', kind: 'sync' }))
    const services = ['cart', 'billing'].map((name) => ({ name, project: 'acme', short: name, domain: 'shop', dimensions: {}, envs: { dev: dep(name, name === 'cart') } }))
    const data = { services, envOrder: ['dev'], upstreams: [], at: '2026-12-24T00:00:00Z', inFlight: {} }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url.startsWith('/api/v1/services')) return new Response(JSON.stringify({ code: 0, msg: 'ok', data }), { status: 200 })
        return new Response(JSON.stringify({ code: 1004, msg: 'nf', data: null }), { status: 404 })
      }),
    )
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <ToastProvider>
          <MemoryRouter initialEntries={['/releases/batch']}>
            <MeContext.Provider value={me}>
              <BatchPage />
            </MeContext.Provider>
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    )
    const cart = (await screen.findByRole('checkbox', { name: /cart/ })) as HTMLInputElement
    const billing = screen.getByRole('checkbox', { name: /billing/ }) as HTMLInputElement
    expect(cart.disabled).toBe(true)
    expect(cart.checked).toBe(false)
    expect(billing.disabled).toBe(false)
    // Sync mode really is on: the OutOfSync service that can be changed is preselected.
    expect(billing.checked).toBe(true)
    expect(screen.getByText(/上游未配置 Kargo（只读）/)).toBeTruthy()
  })

  // An image batch reused from last time: the read-only service is named as
  // missing and its versions are never asked for from the Kargo it lacks.
  it('leaves it out when the last image batch is reused', async () => {
    localStorage.setItem('tide.batch.scope', JSON.stringify({ env: 'dev', kind: 'image' }))
    localStorage.setItem('tide.batch.last', JSON.stringify({ dev: { at: '2026-12-23T00:00:00Z', kind: 'image', project: 'acme', type: '', services: [{ service: 'cart', sequence: '1' }, { service: 'billing', sequence: '1' }] } }))
    const services = ['cart', 'billing'].map((name) => ({ name, project: 'acme', short: name, domain: 'shop', dimensions: {}, envs: { dev: dep(name, name === 'cart') } }))
    const data = { services, envOrder: ['dev'], upstreams: [], at: '2026-12-24T00:00:00Z', inFlight: {} }
    const fetch = vi.fn(async (url: string) => {
      if (url.startsWith('/api/v1/services?') || url === '/api/v1/services') return new Response(JSON.stringify({ code: 0, msg: 'ok', data }), { status: 200 })
      return new Response(JSON.stringify({ code: 1004, msg: 'nf', data: null }), { status: 404 })
    })
    vi.stubGlobal('fetch', fetch)
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <ToastProvider>
          <MemoryRouter initialEntries={['/releases/batch']}>
            <MeContext.Provider value={me}>
              <BatchPage />
            </MeContext.Provider>
          </MemoryRouter>
        </ToastProvider>
      </QueryClientProvider>,
    )
    fireEvent.click(await screen.findByRole('button', { name: /复用上次/ }))
    const billing = (await screen.findByRole('checkbox', { name: /billing/ })) as HTMLInputElement
    expect(billing.checked).toBe(true)
    expect(screen.queryByRole('checkbox', { name: /cart/ })).toBeNull()
    expect(screen.getByText(/cart/)).toBeTruthy()
    const urls = fetch.mock.calls.map(([u]) => String(u))
    expect(urls.some((u) => u.includes('/services/billing/') && u.includes('/candidates'))).toBe(true)
    expect(urls.filter((u) => u.includes('/services/cart/'))).toEqual([])
  })
})
