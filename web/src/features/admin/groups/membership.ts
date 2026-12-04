import { i18n } from '../../../lib/i18n'
import type { GroupRow, UserRow } from '../types'

/**
 * How a user holds a group. A group:<name> grant matches Tide members and an
 * IdP group of the same name alike; the IdP side is what the user's last SSO
 * sign-in reported, and only Tide membership can be removed here.
 */
export interface Membership {
  local: boolean
  sso: boolean
}

export function membershipOf(u: Pick<UserRow, 'groups' | 'localGroups'>, group: string): Membership {
  return { local: (u.localGroups ?? []).includes(group), sso: (u.groups ?? []).includes(group) }
}

/** The count, split by source once SSO is part of it: "3 members" alone would not say that some of them cannot be removed here. */
export function memberCountLabel(g: Pick<GroupRow, 'memberCount' | 'localCount' | 'ssoCount'>): string {
  if (!g.ssoCount) return i18n.t('admin.memberCount', { count: g.memberCount })
  return i18n.t('admin.memberCountSplit', { count: g.memberCount, local: g.localCount, sso: g.ssoCount })
}
