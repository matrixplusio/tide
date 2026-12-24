import { describe, expect, it } from 'vitest'
import { bindingSchema, bindingSubject, catalogSchema, environmentsSchema, envSelectorsIssue, mapListField, notifySchema, parseServices, releasePolicySchema, securitySchema, servicesIssue, upstreamsSchema } from './schemas'

const security = {
  sessionTtlMinutes: '60',
  sessionMaxHours: '12',
  loginWindowMinutes: '15',
  captchaAfterUserFailures: '3',
  captchaAfterIpFailures: '5',
  lockAfterUserFailures: '10',
  lockAfterIpFailures: '30',
  localLoginAdminsOnly: false,
}

function issues(r: { success: boolean; error?: { issues: { path: PropertyKey[]; message: string }[] } }) {
  return Object.fromEntries((r.error?.issues ?? []).map((i) => [i.path.join('.'), i.message]))
}

describe('catalog', () => {
  const catalog = { serviceLabel: '', envLabel: '', domainLabel: '', projectLabel: '', batchDimension: '', dimensions: [] as { key: string; name: string; label: string; values: { value: string; name: string }[] }[] }

  it('takes argocd:project, which is a source and not a label key, in the four catalog fields', () => {
    const r = catalogSchema.safeParse({ ...catalog, serviceLabel: 'argocd:project', envLabel: ' argocd:project ', domainLabel: 'argocd:project', projectLabel: 'argocd:project' })
    expect(issues(r)).toEqual({})
  })

  it('still refuses anything else that is not a label key', () => {
    const r = catalogSchema.safeParse({ ...catalog, projectLabel: 'acme:project', envLabel: 'argocd:projects' })
    expect(Object.keys(issues(r)).sort()).toEqual(['envLabel', 'projectLabel'])
  })

  it('does not take argocd:project as a dimension label, which the server refuses', () => {
    const r = catalogSchema.safeParse({ ...catalog, dimensions: [{ key: 'tier', name: '层级', label: 'argocd:project', values: [] }] })
    expect(Object.keys(issues(r))).toEqual(['dimensions.0.label'])
  })
})

describe('security form', () => {
  it('accepts the defaults', () => {
    expect(securitySchema.safeParse(security).success).toBe(true)
  })

  it('requires lock thresholds above the captcha thresholds', () => {
    const r = securitySchema.safeParse({ ...security, captchaAfterUserFailures: '10', lockAfterUserFailures: '10', captchaAfterIpFailures: '40', lockAfterIpFailures: '30' })
    expect(issues(r)).toEqual({ lockAfterUserFailures: '锁定阈值需大于验证码阈值（10）', lockAfterIpFailures: '锁定阈值需大于验证码阈值（40）' })
  })

  it('checks ranges, and still reports the cross-field rule next to another field error', () => {
    const r = securitySchema.safeParse({ ...security, sessionTtlMinutes: '4', lockAfterIpFailures: '1001', lockAfterUserFailures: '2' })
    expect(issues(r)).toEqual({ sessionTtlMinutes: '需在 5 到 1440 之间', lockAfterIpFailures: '需在 2 到 1000 之间', lockAfterUserFailures: '锁定阈值需大于验证码阈值（3）' })
  })
})

describe('release policy', () => {
  const base = { confirmReadSeconds: '10', confirmTtlMinutes: '10', executeTimeoutMinutes: '15', switchTimeoutMinutes: '1440', minSoakMinutes: '30', multiVersionJump: '3', jiraBaseUrl: '', jiraRequired: ['tier:production'], reasonRequired: ['*'], approvals: [], soakEnforced: [], versionJumpEnforced: [], configDriftEnforced: [], jiraProjects: [], freezes: [] }
  it('confirm reading time never goes below 3 seconds', () => {
    expect(issues(releasePolicySchema.safeParse({ ...base, confirmReadSeconds: '2' }))).toEqual({ confirmReadSeconds: '需在 3 到 120 之间' })
    expect(issues(releasePolicySchema.safeParse({ ...base, confirmReadSeconds: '3' }))).toEqual({})
  })
  it('freeze windows end after they start and name environments', () => {
    const r = releasePolicySchema.safeParse({ ...base, jiraProjects: [{ value: 'ops' }, { value: 'OPS' }], freezes: [{ name: 'x', envs: [], startsAt: '2026-10-01T00:00', endsAt: '2026-09-30T00:00', reason: '' }] })
    expect(issues(r)).toEqual({ 'jiraProjects.1.value': '项目 OPS 重复', 'freezes.0.envs': '请至少选择一个环境', 'freezes.0.endsAt': '结束时间需晚于开始时间' })
  })
})

describe('release policy cross-field', () => {
  it('confirm TTL must outlast the reading time', () => {
    const base = { confirmReadSeconds: '120', confirmTtlMinutes: '2', executeTimeoutMinutes: '15', switchTimeoutMinutes: '1440', minSoakMinutes: '30', multiVersionJump: '3', jiraBaseUrl: '', jiraRequired: ['tier:production'], reasonRequired: ['*'], approvals: [], soakEnforced: [], versionJumpEnforced: [], configDriftEnforced: [], jiraProjects: [{ value: 'A' }], freezes: [] }
    expect(issues(releasePolicySchema.safeParse(base))).toEqual({ confirmTtlMinutes: '确认有效期需长于阅读时间' })
  })
})

describe('notify', () => {
  it('rules must point at existing channels and pick events', () => {
    const r = notifySchema.safeParse({
      channels: [{ name: 'ops', kind: 'lark', url: 'https://example.com/hook', secret: '', chatId: '', threadId: '', enabled: true }],
      rules: [{ name: 'prod', enabled: true, envs: ['*'], events: [], services: '', channels: ['dev'], mention: true }],
    })
    expect(issues(r)).toEqual({ 'rules.0.events': '请至少选择一个事件', 'rules.0.channels': '渠道 dev 不存在' })
  })

  // A Telegram channel has no address: it needs a token shaped like one and
  // a chat to post to, and the topic is optional.
  it('checks a Telegram channel by its own fields', () => {
    const tg = { name: 'tg', kind: 'telegram', url: '', enabled: true }
    expect(issues(notifySchema.safeParse({ channels: [{ ...tg, secret: '', chatId: 'ops', threadId: '0' }], rules: [] }))).toEqual({
      'channels.0.secret': '请填写机器人 Token',
      'channels.0.chatId': '群 ID 应为数字（群组以 - 开头）或 @频道名',
      'channels.0.threadId': '话题 ID 应为正整数，不用话题就留空',
    })
    expect(issues(notifySchema.safeParse({ channels: [{ ...tg, secret: '1:abc/../x', chatId: '-100123', threadId: '' }], rules: [] }))).toEqual({
      'channels.0.secret': 'Token 格式不对，应为 BotFather 给的「数字:字母串」',
    })
    expect(notifySchema.safeParse({ channels: [{ ...tg, secret: '123456:' + 'AAH-example_token_0123456789abc', chatId: '@acme_ops', threadId: '7' }], rules: [] }).success).toBe(true)
    expect(notifySchema.safeParse({ channels: [{ ...tg, secret: '••••••', chatId: '-100123', threadId: '' }], rules: [] }).success).toBe(true)
  })

  // The filter is typed as one line and sent as a list, so blank has to keep
  // meaning "every service" rather than "a service with no name".
  it('service patterns are optional, and checked when given', () => {
    expect(parseServices('')).toEqual([])
    expect(parseServices(' cart-*,  portal-api ')).toEqual(['cart-*', 'portal-api'])
    expect(servicesIssue('')).toBeNull()
    expect(servicesIssue('cart-*, portal-api')).toBeNull()
    expect(servicesIssue('Cart API')).not.toBeNull()
  })
})

describe('bindings', () => {
  it('builds subjects and validates env selectors', () => {
    expect(bindingSubject({ kind: 'group', group: ' ops ', userSub: '', envs: ['*'], projects: [], types: [] })).toBe('group:ops')
    expect(bindingSubject({ kind: 'all', group: '', userSub: '', envs: ['*'], projects: [], types: [] })).toBe('*')
    expect(envSelectorsIssue(['*', 'qa'])).toBe('选择「所有环境」时不能再选其他环境')
    expect(issues(bindingSchema('operator').safeParse({ kind: 'user', userSub: '', group: '', envs: [], projects: [], types: [] }))).toEqual({ userSub: '请选择用户', envs: '请至少选择一个环境' })
  })

  it('admin cannot go to everyone', () => {
    expect(issues(bindingSchema('admin').safeParse({ kind: 'all', userSub: '', group: '', envs: ['*'], projects: [], types: [] }))).toEqual({ kind: '不能把管理员授予所有登录用户' })
    expect(bindingSchema('viewer').safeParse({ kind: 'group', userSub: '', group: 'cn=ops,ou=groups', envs: ['*'], projects: [], types: [] }).success).toBe(true)
  })

  it('maps server field paths onto form controls', () => {
    expect(mapListField('rules.0.envs.1', { controls: ['envs'] })).toBe('rules.0.envs')
    expect(mapListField('envs.0', { controls: ['envs'] })).toBe('envs')
    expect(mapListField('jiraProjects.2', { scalarLists: ['jiraProjects'] })).toBe('jiraProjects.2.value')
    expect(mapListField('freezes.0.endsAt', { controls: ['envs'] })).toBe('freezes.0.endsAt')
  })
})

describe('environmentsSchema', () => {
  const env = (name: string, promotesFrom = '') => ({ name, displayName: '', tier: 'staging' as const, description: '', upstream: '', promotesFrom, ci: 'off' as 'off' | 'approve', discover: '' })
  it('allows a verification source only from an earlier environment', () => {
    expect(environmentsSchema.safeParse({ items: [env('qa'), env('uat', 'qa')] }).success).toBe(true)
    const later = environmentsSchema.safeParse({ items: [env('uat', 'qa'), env('qa')] })
    expect(later.error?.issues.map((i) => i.path.join('.'))).toEqual(['items.0.promotesFrom'])
    const self = environmentsSchema.safeParse({ items: [env('uat', 'uat')] })
    expect(self.success).toBe(false)
  })

  // Discovered builds are CI reports, so discovery with CI off does nothing.
  it('asks for CI to be on where builds are discovered', () => {
    const off = environmentsSchema.safeParse({ items: [{ ...env('dev'), discover: 'token-1' }] })
    expect(issues(off)).toEqual({ 'items.0.discover': '仓库发现的结果按 CI 处理，CI 触发方式不能是「关闭」' })
    expect(environmentsSchema.safeParse({ items: [{ ...env('dev'), ci: 'approve', discover: 'token-1' }] }).success).toBe(true)
  })
})

// Kargo is optional — without it the upstream is read-only — but its address
// and token go together. The server enforces the same; this is the early word.
describe('upstreamsSchema', () => {
  const item = (kargoUrl: string, kargoToken: string) => ({
    name: 'acme', kargoUrl, kargoToken, argocdUrl: 'https://argocd.example.com', argocdToken: 't0ken',
    registryUrl: '', registryUser: '', registryToken: '', kargoExpires: '', argocdExpires: '', registryExpires: '', insecureTls: false, grafanaUrl: '',
  })
  const paths = (kargoUrl: string, kargoToken: string) => {
    const r = upstreamsSchema.safeParse({ items: [item(kargoUrl, kargoToken)] })
    return r.success ? [] : r.error.issues.map((i) => i.path.join('.'))
  }
  it('accepts Argo CD alone, and both together', () => {
    expect(paths('', '')).toEqual([])
    expect(paths('https://kargo.example.com', 't0ken')).toEqual([])
  })
  it('refuses half a Kargo', () => {
    expect(paths('https://kargo.example.com', '')).toEqual(['items.0.kargoToken'])
    expect(paths('', 't0ken')).toEqual(['items.0.kargoUrl'])
  })
  it('lets the masked stored token through once the address is cleared', () => {
    expect(paths('', '••••••')).toEqual([])
  })
})
