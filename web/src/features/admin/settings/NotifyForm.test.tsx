import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { ToastProvider } from '../../../components/ui'
import type { Notify } from '../types'
import { NotifyForm } from './NotifyForm'

function show(initial: Notify) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <MemoryRouter>
      <QueryClientProvider client={qc}>
        <ToastProvider>
          <NotifyForm initial={initial} />
        </ToastProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  )
}

const oneChannel: Notify = {
  channels: [{ name: 'ops', kind: 'lark', url: 'https://example.com/hook', secret: '', enabled: true }],
  rules: [],
}

describe('NotifyForm', () => {
  // The kind list holds catalogue keys, and a Select renders its options as
  // given: passing the list straight through put "notifyForm.kindLark" in
  // front of the person choosing a channel type.
  it('shows channel kinds as words, not as catalogue keys', () => {
    show(oneChannel)
    const select = screen.getByLabelText(/类型/) as HTMLSelectElement
    const labels = [...select.options].map((o) => o.text)
    expect(labels.some((l) => l.startsWith('notifyForm.'))).toBe(false)
    expect(labels).toContain('Teams')
    expect(labels).toContain('Telegram')
  })

  // A Telegram channel posts to the Bot API: it asks for a token and a chat,
  // not for an address.
  it('asks a Telegram channel for its token and chat instead of an address', async () => {
    show(oneChannel)
    expect(screen.getByLabelText(/^地址/)).toBeTruthy()
    await userEvent.selectOptions(screen.getByLabelText(/类型/), 'telegram')
    expect(screen.queryByLabelText(/^地址/)).toBeNull()
    expect(screen.getByLabelText(/机器人 Token/)).toBeTruthy()
    expect(screen.getByLabelText(/群 ID/)).toBeTruthy()
    expect(screen.getByLabelText(/话题 ID/)).toBeTruthy()
  })

  // What was stored belongs to the old kind: switching asks for it again
  // instead of showing the mask that would bring it back.
  it('asks again for a stored secret when the kind changes', async () => {
    show({ channels: [{ name: 'ops', kind: 'lark', url: '••••••', secret: '••••••', enabled: true }], rules: [] })
    await userEvent.selectOptions(screen.getByLabelText(/类型/), 'telegram')
    expect((screen.getByLabelText(/机器人 Token/) as HTMLInputElement).value).toBe('')
  })
})
