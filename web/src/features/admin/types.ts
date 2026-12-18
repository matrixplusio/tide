import type { Dimension, EffectiveBinding, Freeze, Permission, Tier } from '../../lib/types'

export const MASK = '••••••'

export interface UserRow {
  id: number
  sub: string
  method: 'local' | 'oidc'
  username?: string
  name: string
  email?: string
  groups: string[] | null
  localGroups: string[] | null
  roles: { id: string; name: string }[] | null
  disabled: boolean
  /** Lark user_id or open_id notifications mention this user by. */
  larkId?: string
  larkIdSource?: 'sso' | 'manual'
  /** Microsoft Entra object id Teams cards mention this user by. */
  teamsId?: string
  teamsIdSource?: 'sso' | 'manual'
  telegramId?: string
  lastLoginAt?: string
  createdAt: string
}

export interface UserDetail {
  user: UserRow
  bindings: EffectiveBinding[] | null
  sessionCount: number
}

export interface GroupRow {
  name: string
  description: string
  /** Everyone a group:<name> grant reaches; someone in both parts counts once. */
  memberCount: number
  localCount: number
  /** Users whose last SSO sign-in reported an IdP group of this name. */
  ssoCount: number
  createdAt: string
}

export interface Role {
  id: string
  name: string
  description: string
  builtin: boolean
  permissions: (Permission | '*')[]
  bindingCount: number
}

export interface PermissionInfo {
  key: Permission
  name: string
  description: string
  scope: 'global' | 'env'
  routes: { method: string; path: string }[] | null
}

export interface RbacCatalog {
  items: PermissionInfo[]
  tiers: { key: Tier; name: string }[]
}

// ---- settings sections ------------------------------------------------------

export interface Upstream {
  name: string
  kargoUrl: string
  kargoToken: string
  argocdUrl: string
  argocdToken: string
  registryUrl: string
  registryUser: string
  registryToken: string
  /** Day each credential stops working, "2026-10-22"; empty when unrecorded. */
  kargoExpires?: string
  argocdExpires?: string
  registryExpires?: string
  insecureTls: boolean
  grafanaUrl?: string
}

export interface Environment {
  name: string
  displayName: string
  tier: Tier
  description: string
  upstream: string
  /** Environment (on another Kargo) whose verification this one requires; "" = none. */
  promotesFrom: string
  /** What a build pipeline's webhook may do here. */
  ci: CIMode
  /** CI token Tide acts as when it finds new images here itself; "" = off. */
  discover?: string
}

/** off: refuse CI releases. notify: only have the new image found, release
 *  nothing. approve: create one and wait for a person. auto: start it (an
 *  approval rule still applies). */
export const CI_MODES = ['off', 'notify', 'approve', 'auto'] as const
export type CIMode = (typeof CI_MODES)[number]

export type ChannelKind = 'lark' | 'teams' | 'webhook' | 'telegram'
export type NotifyEvent = 'release.pending' | 'release.approval_requested' | 'release.awaiting_switch' | 'release.started' | 'release.succeeded' | 'release.failed' | 'release.rejected' | 'release.cancelled' | 'build.failed' | 'build.warning' | 'build.stranded' | 'build.ready'

export interface Channel {
  name: string
  kind: ChannelKind
  url: string
  secret: string
  // telegram only: where to post, and optionally the forum topic in it
  chatId?: string
  threadId?: number
  enabled: boolean
}

export interface NotifyRule {
  name: string
  enabled: boolean
  envs: string[]
  events: NotifyEvent[]
  channels: string[]
  /** Exact names or globs ("cart-*"). Empty means every service. */
  services?: string[]
  /** Turns off mentioning people in this rule's messages; absent means they are mentioned. */
  noMention?: boolean
}

export interface Notify {
  channels: Channel[] | null
  rules: NotifyRule[] | null
}

export interface OIDC {
  issuer: string
  clientId: string
  clientSecret: string
  groupsClaim: string
  /** Token claim with the user's Lark user_id or open_id; empty: not read. */
  larkIdClaim?: string
  /** Token claim with the user's Microsoft Entra object id; empty: not read. */
  teamsIdClaim?: string
  /** Empty means Tide's default: openid profile email groups. */
  scopes?: string[]
  redirectUrl: string
}

export interface Security {
  sessionTtlMinutes: number
  sessionMaxHours: number
  loginWindowMinutes: number
  captchaAfterUserFailures: number
  captchaAfterIpFailures: number
  lockAfterUserFailures: number
  lockAfterIpFailures: number
  localLoginAdminsOnly: boolean
}

export interface ReleasePolicy {
  confirmReadSeconds: number
  confirmTtlMinutes: number
  executeTimeoutMinutes: number
  switchTimeoutMinutes?: number
  minSoakMinutes: number
  multiVersionJump: number
  jiraBaseUrl: string
  jiraRequired: string[] | null
  reasonRequired: string[] | null
  approvals: ApprovalPolicy[] | null
  soakEnforced: string[] | null
  versionJumpEnforced: string[] | null
  configDriftEnforced: string[] | null
  jiraProjects: string[] | null
  freezes: Freeze[] | null
}

export interface SystemSettings {
  siteName: string
  baseUrl: string
  announcement: { enabled: boolean; level: 'info' | 'warning'; text: string }
}

export interface CatalogSettings {
  serviceLabel: string
  envLabel: string
  domainLabel: string
  projectLabel: string
  batchDimension: string
  dimensions: Dimension[] | null
}

export interface DiscoveredLabel {
  key: string
  count: number
  values: { value: string; count: number }[] | null
}

export interface SettingsData {
  catalog?: CatalogSettings | null
  upstreams?: { items: Upstream[] | null } | null
  environments?: { items: Environment[] | null } | null
  notify?: Notify | null
  oidc?: OIDC | null
  security?: Security | null
  release?: ReleasePolicy | null
  system?: SystemSettings | null
  pipeline?: PipelineRepo | null
  apps?: AppsRepo | null
}

/** The repository holding the service registry the ApplicationSet renders
 *  from. Tide edits one field of one row to take a service out of an
 *  environment, or put it back.
 *
 *  Separate from the pipeline repository even when both are the same host and
 *  the same credential: sharing one silently would leave a reader unable to
 *  tell which repositories Tide can write. */
export interface AppsRepo {
  provider?: 'gitlab' | 'gitea'
  baseUrl: string
  /** Path with namespace, e.g. "acme/k8s-apps". */
  project: string
  /** The branch the ApplicationSet reads. Writing anywhere else changes
   *  nothing, because the generator pulls one revision. */
  branch: string
  /** Where a line's registry file lives; {line} stands for the line. */
  registry?: string
  /** The catalog dimension holding the business line, when it is not the
   *  catalog's project. */
  lineDimension?: string
  token: string
}

/** Where generated Kargo pipelines are committed. Tide writes through
 *  GitLab's API rather than driving git. */
export interface PipelineRepo {
  /** Which API to speak; empty means gitlab. */
  provider?: 'gitlab' | 'gitea'
  baseUrl: string
  /** Path with namespace, e.g. "devops/k8s-pipelines". */
  project: string
  /** Created from the default branch when it does not exist yet. */
  branch: string
  pathPrefix?: string
  /** The name of the image entry in the deployment repo's kustomization.yaml —
   *  what kustomize matches on, which is not the image being pulled. */
  imageName?: string
  token: string
  /** Name Kargo projects after the domain alone instead of line-and-domain. */
  bareDomain?: boolean
  projectNamePrefix?: string
  /** How Kargo orders discovered tags; empty means Lexical. */
  imageStrategy?: string
  /** Which tags count as builds; empty means "starts with a digit". */
  tagPattern?: string
  /** The upstream this entry serves; empty means the first upstream. */
  name?: string
  /** Entries for the other upstreams, each with a name. One Kargo reads one
   *  repository directory, so each site's pipelines are pushed apart. */
  others?: PipelineRepo[]
}

export type SettingsSection = 'catalog' | 'upstreams' | 'environments' | 'notify' | 'oidc' | 'security' | 'release' | 'system' | 'pipeline' | 'apps'

/** An approval rule and the environments it covers (first match wins). */
export interface ApprovalPolicy {
  /** Projects / service types the rule is limited to; empty = all. */
  projects: string[] | null
  types: string[] | null
  name: string
  envs: string[] | null
  approvers: string[] | null
  mode: 'any' | 'all' | 'count'
  minApprovals: number
  timeoutMinutes: number
}

// ---- CI-triggered releases --------------------------------------------------

/** A credential a build pipeline presents. The token itself is only ever in
 *  the response that created it; Tide stores a hash. */
export interface CIToken {
  id: string
  name: string
  prefix: string
  createdBy: string
  createdByName: string
  createdAt: string
  lastUsedAt?: string | null
  revokedAt?: string | null
}

export type IntakeStatus = 'waiting' | 'released' | 'failed' | 'expired' | 'build_failed' | 'rejected' | 'ready'

/** One notification from a pipeline and what became of it. */
export interface CIIntake {
  id: number
  key: string
  service: string
  env: string
  image: string
  digest: string
  commit?: string
  stage?: string
  pipeline?: string
  actor?: string
  jiraTicket?: string
  status: IntakeStatus
  releaseId?: string
  error?: string
  warning?: string
  attempts: number
  createdAt: string
  updatedAt: string
}

export interface CISnippet {
  env: string
  mode: CIMode
  url: string
  variable: string
  snippet: string
}

// ---- kargo pipeline generation ----------------------------------------------

export interface KargoFile {
  /** Relative, "<domain>/<name>.yaml". */
  path: string
  yaml: string
}

/** A service that produced nothing, and why. Never silent: a generator that
 *  quietly drops one leaves a release process missing exactly one thing. */
export interface KargoSkipped {
  service: string
  env?: string
  reason: string
}

/** Everything generated for one business domain, which is also one Kargo
 *  project. Grouped rather than flat because the domain is what a person
 *  reviews. */
export interface KargoDomain {
  name: string
  services: number
  warehouses: number
  stages: number
  files: KargoFile[]
}

export interface KargoResult {
  domains: KargoDomain[]
  skipped: KargoSkipped[]
  services: number
  warehouses: number
  stages: number
  fileCount: number
}

export interface KargoPlan {
  /** The upstream this plan is for; the request's, or the first. */
  upstream: string
  upstreams: string[]
  result: KargoResult
  /** Every business domain in the catalog, for the picker. */
  domains: { name: string; services: number }[]
  at: string
  /** The pipeline repository is configured, so the push can be tried. */
  pushable: boolean
}

export interface KargoPushed {
  commit: { id: string; short_id?: string; title?: string; web_url?: string }
  branch: string
  files: number
  result: KargoResult
}

/** Who the pipeline-repository token belongs to. Commits land under this
 *  name, which a token string does not reveal. */
export interface RepoIdentity {
  username?: string
  name?: string
  project?: string
  canWrite?: boolean
  /** The host did not answer; the settings themselves are fine. */
  error?: string
}
