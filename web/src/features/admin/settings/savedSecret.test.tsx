import type { ReactNode } from 'react'
import { describe, expect, it } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { ToastProvider } from '../../../components/ui'
import { MASK, type Upstream } from '../types'
import { AppsRepoForm } from './AppsRepoForm'
import { NotifyForm } from './NotifyForm'
import { PipelineRepoForm } from './PipelineRepoForm'
import { SsoForm } from './SsoForm'
import { UpstreamsForm } from './UpstreamsForm'

function show(form: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, enabled: false } } })
  return render(
    <MemoryRouter>
      <QueryClientProvider client={qc}>
        <ToastProvider>{form}</ToastProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  )
}

const box = (label: RegExp) => screen.getByLabelText(label) as HTMLInputElement
const type = (label: RegExp, value: string) => fireEvent.change(box(label), { target: { value } })
const ADDRESS_CHANGED = /地址改了，请重新填写/
const TLS_OFF = /打开了「跳过证书校验」/

const home = 'https://git.example.com'
const acme: Upstream = {
  name: 'acme',
  kargoUrl: 'https://kargo.example.com',
  kargoToken: MASK,
  argocdUrl: 'https://argocd.example.com',
  argocdToken: MASK,
  registryUrl: 'https://registry.example.com',
  registryUser: 'robot',
  registryToken: MASK,
  insecureTls: false,
}

// The server keeps a saved secret only for the address it was saved for. The
// form says so while the address is being changed, not after a failed save.
describe('a saved secret whose address changes', () => {
  it.each([
    ['pipeline repository', () => <PipelineRepoForm section={{ baseUrl: home, project: 'acme/pipelines', branch: 'main', token: MASK }} upstream="acme" first="acme" multi={false} />, /^服务地址/, /^访问令牌/],
    ['apps repository', () => <AppsRepoForm initial={{ baseUrl: home, project: 'acme/apps', branch: 'main', token: MASK }} />, /^服务地址/, /^令牌/],
    ['single sign-on', () => <SsoForm initial={{ issuer: home, clientId: 'tide', clientSecret: MASK, groupsClaim: 'groups', redirectUrl: 'https://tide.example.com/api/v1/auth/sso/callback' }} />, /^Issuer/, /^Client secret/],
  ])('is asked for again: %s', (_name, form, address, secret) => {
    show(form())
    expect(box(secret).value).toBe(MASK)
    type(address, 'https://git.example.org')
    expect(box(secret).value).toBe('')
    expect(screen.getByText(ADDRESS_CHANGED)).toBeTruthy()
    type(address, home)
    expect(box(secret).value).toBe(MASK)
    expect(screen.queryByText(ADDRESS_CHANGED)).toBeNull()
    type(address, 'https://git.example.org')
    type(secret, 'typed')
    type(address, 'https://git.example.net')
    expect(box(secret).value).toBe('typed')
  })

  it.each([
    [/^Kargo 地址/, /^Kargo token(?!.*到期)/, [/^Argo CD token(?!.*到期)/, /^Registry 密码/]],
    [/^Argo CD 地址/, /^Argo CD token(?!.*到期)/, [/^Kargo token(?!.*到期)/, /^Registry 密码/]],
    [/^Registry 地址/, /^Registry 密码/, [/^Kargo token(?!.*到期)/, /^Argo CD token(?!.*到期)/]],
  ])('is asked for again, and only that one: upstream %s', (address, token, others) => {
    show(<UpstreamsForm initial={{ items: [acme] }} />)
    type(address, 'https://elsewhere.example.org')
    expect(box(token).value).toBe('')
    for (const o of others) expect(box(o).value).toBe(MASK)
    expect(screen.getAllByText(ADDRESS_CHANGED)).toHaveLength(1)
  })

  it('is asked for again once certificates are not checked', () => {
    show(<UpstreamsForm initial={{ items: [acme] }} />)
    const tokens = [/^Kargo token(?!.*到期)/, /^Argo CD token(?!.*到期)/, /^Registry 密码/]
    fireEvent.click(box(/跳过证书校验/))
    for (const l of tokens) expect(box(l).value).toBe('')
    expect(screen.getAllByText(TLS_OFF)).toHaveLength(3)
    fireEvent.click(box(/跳过证书校验/))
    for (const l of tokens) expect(box(l).value).toBe(MASK)
  })

  it('stays when certificates are checked again', () => {
    show(<UpstreamsForm initial={{ items: [{ ...acme, insecureTls: true }] }} />)
    fireEvent.click(box(/跳过证书校验/))
    expect(box(/^Argo CD token(?!.*到期)/).value).toBe(MASK)
  })

  it('is asked for again: notification channel', () => {
    show(<NotifyForm initial={{ channels: [{ name: 'ops', kind: 'lark', url: MASK, secret: MASK, enabled: true }], rules: [] }} />)
    type(/^地址/, 'https://hooks.example.org/x')
    expect(box(/^签名密钥/).value).toBe('')
    expect(screen.getByText(ADDRESS_CHANGED)).toBeTruthy()
  })
})
