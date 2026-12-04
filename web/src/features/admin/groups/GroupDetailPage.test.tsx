import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MeContext } from '../../../app/session'
import { ToastProvider } from '../../../components/ui'
import type { Me } from '../../../lib/types'
import type { UserRow } from '../types'
import { GroupDetailPage } from './GroupDetailPage'

const now = new Date().toISOString()

const me: Me = {
  user: { id: 1, sub: 'local:admin', username: 'admin', name: 'Admin', groups: [], localGroups: [], method: 'local' },
  scopedGrants: [],
  canView: {},
  permissions: ['users.manage'],
  envPermissions: {},
  canOperate: {},
  envOrder: [],
  environments: [],
  app: { siteName: 'Tide', confirmReadSeconds: 10, activeFreezes: [] },
}

function user(id: number, name: string, method: 'local' | 'oidc', groups: string[], localGroups: string[]): UserRow {
  return { id, sub: `${method}:${name}`, method, name, groups, localGroups, roles: [], disabled: false, lastLoginAt: now, createdAt: now }
}

function serve(members: UserRow[]) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init?: RequestInit) => {
      const ok = (data: unknown) => new Response(JSON.stringify({ code: 0, msg: 'ok', data }), { status: 200 })
      if (init?.method === 'DELETE' && url.startsWith('/api/v1/groups/approvers/members/')) return ok(null)
      if (url === '/api/v1/groups') return ok({ items: [{ name: 'approvers', description: '', memberCount: 3, localCount: 2, ssoCount: 2, createdAt: now }] })
      if (url === '/api/v1/groups/approvers/members') return ok({ items: members })
      return new Response(JSON.stringify({ code: 1004, msg: 'nf', data: null }), { status: 404 })
    }),
  )
}

afterEach(() => vi.unstubAllGlobals())

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <MemoryRouter initialEntries={['/admin/groups/approvers']}>
          <MeContext.Provider value={me}>
            <Routes>
              <Route path="/admin/groups/:name" element={<GroupDetailPage />} />
            </Routes>
          </MeContext.Provider>
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  )
}

describe('group members', () => {
  it('lists members held through SSO, and offers removal only of a Tide membership', async () => {
    serve([
      user(2, 'Alice', 'oidc', ['approvers'], []), // SSO only
      user(3, 'Bob', 'local', [], ['approvers']), // Tide only
      user(4, 'Carol', 'oidc', ['approvers'], ['approvers']), // both
    ])
    renderPage()

    expect(await screen.findByText('Alice')).toBeTruthy()
    expect(screen.getByText('3 人（本地 2 · SSO 2）')).toBeTruthy()
    expect(screen.getByText(/截至他们上次登录时/)).toBeTruthy()

    expect(screen.queryByRole('button', { name: '移出 Alice' })).toBeNull()
    expect(screen.queryByRole('button', { name: '把 Alice 移出本地组' })).toBeNull()
    expect(screen.getByText('在身份提供方管理')).toBeTruthy()

    expect(screen.getByRole('button', { name: '移出 Bob' })).toBeTruthy()
    expect(screen.getByRole('button', { name: '把 Carol 移出本地组' })).toBeTruthy()
    expect(screen.getAllByText(/来自 SSO（截至上次登录/)).toHaveLength(2)
  })

  it('says that removing someone also in the IdP group leaves their grants', async () => {
    serve([user(4, 'Carol', 'oidc', ['approvers'], ['approvers'])])
    renderPage()
    await userEvent.click(await screen.findByRole('button', { name: '把 Carol 移出本地组' }))

    expect(screen.getByText(/只移出 Tide 本地组/)).toBeTruthy()
    const dialog = screen.getByRole('dialog')
    await userEvent.click(within(dialog).getByRole('button', { name: '移出本地组' }))
    expect(await screen.findByText('已把 Carol 移出本地组 approvers；仍通过 SSO 拥有这个组的授权')).toBeTruthy()
  })

  it('says nothing about SSO when nobody holds the group that way', async () => {
    serve([user(3, 'Bob', 'local', [], ['approvers'])])
    renderPage()
    expect(await screen.findByText('Bob')).toBeTruthy()
    expect(screen.queryByText(/截至他们上次登录时/)).toBeNull()
    expect(screen.queryByText('在身份提供方管理')).toBeNull()
  })
})
