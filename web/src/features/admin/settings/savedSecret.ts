import { MASK } from '../types'

/** What a secret's box should hold after what it is sent to was edited. The
 *  server keeps a saved secret only for the address it was saved for, so the
 *  mask goes once that has changed, and comes back when the change is undone. */
export function secretAfterEdit(value: string, saved: string | undefined, sameTarget: boolean): string {
  if (!sameTarget && value === MASK) return ''
  if (sameTarget && value === '' && saved === MASK) return MASK
  return value
}

/** Whether to say that the empty box needs its secret typed again. */
export function secretNeeded(value: string | undefined, saved: string | undefined, sameTarget: boolean): boolean {
  return saved === MASK && !sameTarget && value === ''
}
