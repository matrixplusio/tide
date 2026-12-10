import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { IntakeMessage } from './IntakeList'

// jsdom does no layout, so overflow is staged: scrollHeight above clientHeight
// is what a browser reports when three lines are not enough.
function stageOverflow(overflowing: boolean) {
  vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(54)
  vi.spyOn(HTMLElement.prototype, 'scrollHeight', 'get').mockReturnValue(overflowing ? 200 : 54)
}

afterEach(() => vi.restoreAllMocks())

// Regression: the reason a report was refused sat on the same line as the
// time, cut to an ellipsis, and there was no way to read the rest of it.
describe('intake message', () => {
  const long = 'GET https://kargo.example.com/v1beta1/projects/kargo-acme-base/stages/order-api-dev: HTTP 404: ' + 'x'.repeat(500)

  it('keeps the whole text in the page, folded to three lines', () => {
    stageOverflow(true)
    render(<IntakeMessage text={long} tone="red" />)
    const body = screen.getByText(long)
    expect(body.className).toBe('clamp3')
    expect(screen.getByRole('button', { name: '展开' }).getAttribute('aria-expanded')).toBe('false')
  })

  it('opens and closes', () => {
    stageOverflow(true)
    render(<IntakeMessage text={long} tone="red" />)
    fireEvent.click(screen.getByRole('button', { name: '展开' }))
    expect(screen.getByText(long).className).toBe('wraptext')
    fireEvent.click(screen.getByRole('button', { name: '收起' }))
    expect(screen.getByText(long).className).toBe('clamp3')
  })

  it('offers no toggle when it already fits', () => {
    stageOverflow(false)
    render(<IntakeMessage text="缺 tide.io/service 标签" tone="red" />)
    expect(screen.queryByRole('button')).toBeNull()
  })
})
