import { describe, expect, it } from 'vitest'
import { membershipOf } from './membership'

describe('membershipOf', () => {
  it('tells Tide membership from an IdP group of the same name', () => {
    expect(membershipOf({ groups: ['approvers'], localGroups: [] }, 'approvers')).toEqual({ local: false, sso: true })
    expect(membershipOf({ groups: [], localGroups: ['approvers'] }, 'approvers')).toEqual({ local: true, sso: false })
    expect(membershipOf({ groups: ['approvers'], localGroups: ['approvers'] }, 'approvers')).toEqual({ local: true, sso: true })
  })

  it('treats missing lists as empty and matches names exactly', () => {
    expect(membershipOf({ groups: null, localGroups: null }, 'approvers')).toEqual({ local: false, sso: false })
    expect(membershipOf({ groups: ['Approvers'], localGroups: [] }, 'approvers')).toEqual({ local: false, sso: false })
  })
})
