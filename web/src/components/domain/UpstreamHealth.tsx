import { useTranslation } from 'react-i18next'
import { Link } from 'react-router-dom'
import { StatusDot } from '../ui'
import type { UpstreamStatus } from '../../lib/types'
import { hasKargo, kargoDown } from '../../lib/catalog'

/**
 * Upstream reachability, in as few lines as it can be said.
 *
 * It used to be one line per system per upstream — "Kargo · onprem up" six times
 * over for three upstreams — which is six lines to say nothing, and buries
 * the one line that matters on the day something breaks. Now it is a single
 * quiet line while everything answers, and lists only what does not.
 */
export function UpstreamHealth({ upstreams, detailPath }: { upstreams: UpstreamStatus[]; detailPath?: string }) {
  const { t } = useTranslation()
  if (upstreams.length === 0) return null
  const down = upstreams.flatMap((u) => [
    ...(kargoDown(u) ? [{ key: `${u.name}-kargo`, label: `Kargo · ${u.name}`, error: u.kargoError }] : []),
    ...(u.argocdOk ? [] : [{ key: `${u.name}-argocd`, label: `Argo CD · ${u.name}`, error: u.argocdError }]),
  ])
  // A read-only upstream has one system to answer, not two.
  const rest = upstreams.reduce((n, u) => n + (hasKargo(u) ? 2 : 1), 0) - down.length
  // A credential nearing its date is not "down" — everything still answers —
  // but it is the only warning anyone will get before it stops. It goes in
  // the same place as the outage it is about to cause.
  const expiring = upstreams.flatMap((u) => u.expiring ?? [])
  const soonest = expiring.reduce<number | null>((m, e) => (m === null || e.days < m ? e.days : m), null)
  const rows =
    down.length === 0 ? (
      <div className="hrow">
        <StatusDot state="ok" />
        {t('nav.upstreamsAllOk', { count: upstreams.length })}
      </div>
    ) : (
      <>
        {down.map((d) => (
          <div key={d.key} className="hrow bad" title={d.error}>
            <StatusDot state="bad" />
            <span className="ellipsis">{d.label}</span>
          </div>
        ))}
        {rest > 0 && <div className="hrow">{t('nav.upstreamsRestOk', { count: rest })}</div>}
      </>
    )
  const warning = soonest === null ? null : (
    <div className="hrow warn" title={expiring.map((e) => `${e.upstream} · ${e.kind} · ${e.expires}`).join('\n')}>
      <StatusDot state="warn" />
      <span className="ellipsis">
        {soonest < 0 ? t('nav.credentialExpired', { count: expiring.length }) : t('nav.credentialExpiring', { count: soonest })}
      </span>
    </div>
  )
  // Summarising means the detail has to live somewhere reachable, and a
  // tooltip is not somewhere: this links to the page that shows all of it.
  const all = (
    <>
      {rows}
      {warning}
    </>
  )
  if (!detailPath) return all
  return (
    <Link to={detailPath} className="hlink" title={t('nav.upstreamsDetail')}>
      {all}
    </Link>
  )
}
