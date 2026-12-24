import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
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

type Svc = { name: string; readOnly?: boolean; sync?: string }
const catalog = (list: Svc[]) => ({
  services: list.map(({ name, readOnly = false, sync = 'Synced' }) => ({
    name, project: 'acme', short: name, domain: 'shop', dimensions: {},
    envs: {
      dev: {
        service: name, env: 'dev', domain: 'shop', project: 'acme', upstream: 'acme', app: `${name}-dev`, namespace: 'acme-dev',
        sync, health: 'Healthy', images: [], kargoProject: 'acme', kargoStage: 'dev', autoPromotion: false, autoHeld: false, workload: true, readOnly,
      },
    },
  })),
  envOrder: ['dev'], upstreams: [], at: '2026-12-24T00:00:00Z', inFlight: {},
})

function setup(kind: 'restart' | 'sync', first: Svc[]) {
  localStorage.setItem('tide.batch.scope', JSON.stringify({ env: 'dev', kind }))
  let current = first
  const posted: { items: { service: string; sequence: number }[] }[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url.startsWith('/api/v1/releases')) {
        posted.push(JSON.parse(String(init.body)))
        // Refused on purpose: what was sent is all these tests look at.
        return new Response(JSON.stringify({ code: 1001, msg: 'refused', data: null }), { status: 400 })
      }
      if (url.startsWith('/api/v1/services')) return new Response(JSON.stringify({ code: 0, msg: 'ok', data: catalog(current) }), { status: 200 })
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
  const refresh = async (next: Svc[]) => {
    current = next
    // The same refetch the page's own 30-second interval makes.
    await act(() => qc.refetchQueries({ queryKey: ['services'] }))
  }
  return { refresh, posted }
}

const box = (name: string) => screen.getByRole('checkbox', { name: new RegExp(`选择 ${name}$`) }) as HTMLInputElement
const order = (name: string) => screen.getByRole('textbox', { name: new RegExp(`${name}.*顺序`) }) as HTMLInputElement
const notice = () => screen.queryByText(/变成只读/)

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('BatchPage when the catalogue refreshes', () => {
  it('unpicks the services that became read-only, says how many, and keeps the rest', async () => {
    const { refresh } = setup('restart', [{ name: 'billing' }, { name: 'cart' }, { name: 'order' }, { name: 'search' }])
    await screen.findByRole('checkbox', { name: /billing/ })
    for (const n of ['billing', 'cart', 'order']) fireEvent.click(box(n))
    fireEvent.change(order('billing'), { target: { value: '3' } })
    expect(notice()).toBeNull()

    await refresh([{ name: 'billing' }, { name: 'cart', readOnly: true }, { name: 'order', readOnly: true }, { name: 'search', readOnly: true }])
    await waitFor(() => expect(box('cart').checked).toBe(false))
    expect(box('order').checked).toBe(false)
    expect(box('billing').checked).toBe(true)
    expect(order('billing').value).toBe('3')
    expect(screen.getByText('服务 · 已选 1')).toBeTruthy()
    // search was never picked, so it is not one of the two.
    expect(notice()?.textContent).toMatch(/^2 个服务.*cart.*order/)
    expect(notice()?.textContent).not.toContain('search')
  })

  it('sends only the services that can still be changed', async () => {
    const { refresh, posted } = setup('restart', [{ name: 'billing' }, { name: 'cart' }])
    await screen.findByRole('checkbox', { name: /billing/ })
    fireEvent.click(box('billing'))
    fireEvent.click(box('cart'))
    await refresh([{ name: 'billing' }, { name: 'cart', readOnly: true }])
    await waitFor(() => expect(box('cart').disabled).toBe(true))
    fireEvent.click(screen.getByRole('button', { name: '提交，进入确认' }))
    await waitFor(() => expect(posted).toHaveLength(1))
    expect(posted[0]?.items.map((x) => x.service)).toEqual(['billing'])
  })

  it('keeps the selection when nothing became read-only', async () => {
    const { refresh } = setup('sync', [{ name: 'billing', sync: 'OutOfSync' }, { name: 'cart' }])
    await screen.findByRole('checkbox', { name: /billing/ })
    fireEvent.click(box('billing'))
    fireEvent.click(box('cart'))
    await refresh([{ name: 'billing', sync: 'OutOfSync' }, { name: 'cart', sync: 'OutOfSync' }])
    // Both rows now read as unsynced: the refreshed list is the one on screen.
    await waitFor(() => expect(screen.getAllByText(/有未同步的配置/)).toHaveLength(2))
    expect(box('billing').checked).toBe(false)
    expect(box('cart').checked).toBe(true)
    expect(notice()).toBeNull()
  })

  // A service deployed or removed meanwhile changes the list, not the scope.
  it('keeps the selection when the list itself changed', async () => {
    const { refresh } = setup('sync', [{ name: 'billing', sync: 'OutOfSync' }, { name: 'cart' }, { name: 'order' }, { name: 'search' }])
    await screen.findByRole('checkbox', { name: /billing/ })
    fireEvent.click(box('billing'))
    fireEvent.click(box('cart'))
    fireEvent.change(order('cart'), { target: { value: '2' } })
    fireEvent.click(box('order'))
    await refresh([{ name: 'admin', sync: 'OutOfSync' }, { name: 'billing', sync: 'OutOfSync' }, { name: 'cart' }, { name: 'order', readOnly: true }])
    expect((await screen.findByRole('checkbox', { name: /admin/ }) as HTMLInputElement).checked).toBe(false)
    expect(box('billing').checked).toBe(false)
    expect(box('cart').checked).toBe(true)
    expect(order('cart').value).toBe('2')
    expect(box('order').checked).toBe(false)
    expect(notice()?.textContent).toMatch(/^1 个服务.*order/)
  })

  it('drops the notice with the selection when the scope is changed by hand', async () => {
    const { refresh } = setup('restart', [{ name: 'billing' }, { name: 'cart' }])
    await screen.findByRole('checkbox', { name: /billing/ })
    fireEvent.click(box('billing'))
    fireEvent.click(box('cart'))
    await refresh([{ name: 'billing' }, { name: 'cart', readOnly: true }])
    await waitFor(() => expect(notice()).toBeTruthy())
    fireEvent.click(screen.getByRole('tab', { name: '配置同步' }))
    await waitFor(() => expect(notice()).toBeNull())
    expect(box('billing').checked).toBe(false)
  })
})
