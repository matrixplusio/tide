import { i18n } from '../../lib/i18n'
import { useTranslation } from 'react-i18next'
import { useEffect, useMemo, useRef, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { useNavigate } from 'react-router-dom'
import { useFieldArray, useForm, type UseFormReturn } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { useMe } from '../../app/session'
import { apiFetch, isApiError } from '../../lib/api'
import { dimensionOptions, matchesSearch } from '../../lib/catalog'
import { approvalFor, approvalText, enforcedThresholds } from '../../lib/release'
import { ErrCode } from '../../lib/errcode'
import { applyServerError } from '../../lib/forms'
import { canEnv, canService } from '../../lib/permissions'
import { fmtTime } from '../../lib/format'
import type { Candidates, Permission, Release } from '../../lib/types'
import {
  Banner,
  Button,
  ButtonRow,
  EmptyState,
  ErrorState,
  Form,
  FormErrorBanner,
  FormField,
  Group,
  GroupHeader,
  Input,
  Loading,
  Note,
  Page,
  Segmented,
  Checkbox,
  Select,
  Textarea,
  Toolbar,
} from '../../components/ui'
import { ConfirmSheet, ServiceName, VersionLabel } from '../../components/domain'
import { useCandidates, useServices } from '../services/queries'
import { normalizeJira } from '../services/schema'
import { useCreateRelease } from './queries'
import { batchCandidates, batchSchema, loadBatchScope, loadLastBatch, mapBatchField, reuseLastBatch, saveBatchScope, saveLastBatch, tidyPaste, matchPastedFreight, parsePaste, requiredFields, resolvePasteScope, shownAfterPaste, type BatchKind, type BatchRow, type BatchValues, type PasteProblem } from './batch'

const KINDS = [
  ['image', 'releases.kindImage'],
  ['sync', 'releases.kindSync'],
  ['restart', 'releases.kindRestart'],
] as const
const KIND_PERMISSION: Record<BatchKind, Permission> = { image: 'releases.create', restart: 'releases.restart', sync: 'releases.sync' }
const kindVerb = (k: BatchKind): string => i18n.t(k === 'image' ? 'batch.verbImage' : k === 'restart' ? 'batch.verbRestart' : 'batch.verbSync')

/**
 * Batch release: several services of one project (and one type when the
 * catalog has a batch dimension) in one environment, one kind of change,
 * one confirmation. Items with the same sequence run in parallel; a higher
 * sequence waits for the lower ones and is skipped if any of them fails.
 */
export function BatchPage() {
  const { t } = useTranslation()
  const me = useMe()
  const nav = useNavigate()
  const services = useServices()
  const create = useCreateRelease()

  const envs = (me.environments ?? []).filter((e) => KINDS.some(([k]) => canEnv(me, KIND_PERMISSION[k], e.name)))
  const qc = useQueryClient()
  // Pasted service → freight / sequence, applied when the rows for the matching scope are built.
  const [imported, setImported] = useState<Record<string, { freight: string; sequence?: string }> | null>(null)
  // After a paste, only the pasted services are listed until asked otherwise.
  const [onlyPasted, setOnlyPasted] = useState(true)
  const [pasteOpen, setPasteOpen] = useState(false)
  const [pasteText, setPasteText] = useState('')
  const [pasteBusy, setPasteBusy] = useState(false)
  const [pasteResult, setPasteResult] = useState<{ applied: number; filled?: number; tagged?: boolean; problems: PasteProblem[]; renamed?: { from: string; to: string }[] } | null>(null)
  // Restored from the last batch; each value still has to be on offer, or the default applies.
  const [saved] = useState(loadBatchScope)
  // Services the last reuse could not bring back; null when nothing was reused.
  const [reused, setReused] = useState<{ count: number; missing: { service: string; msg: string }[] } | null>(null)
  const [env, setEnvState] = useState(saved.env && envs.some((e) => e.name === saved.env) ? saved.env : (envs[0]?.name ?? ''))
  const kinds = KINDS.filter(([k]) => canEnv(me, KIND_PERMISSION[k], env))
  const [kind, setKindState] = useState<BatchKind>(saved.kind ?? 'image')
  const effectiveKind: BatchKind = kinds.some(([k]) => k === kind) ? kind : (kinds[0]?.[0] ?? 'image')

  const all = useMemo(() => services.data?.services ?? [], [services.data])
  const projects = [...new Set(all.filter((s) => s.project && s.envs[env]).map((s) => s.project ?? ''))].sort()
  const [project, setProjectState] = useState('')
  const effectiveProject = projects.includes(project) ? project : (projects[0] ?? '')

  const dim = (me.app.dimensions ?? []).find((d) => d.key === me.app.batchDimension)
  const typeOptions = dim ? dimensionOptions(dim, all.filter((s) => s.project === effectiveProject && s.envs[env])) : []
  const [type, setTypeState] = useState('')
  // Changing the scope by hand drops a previous paste import.
  const manual =
    <T,>(set: (v: T) => void) =>
    (v: T) => {
      setImported(null)
      setReused(null)
      set(v)
    }
  const setEnv = manual(setEnvState)
  const setKind = manual(setKindState)
  const setProject = manual(setProjectState)
  const setType = manual(setTypeState)
  const effectiveType = typeOptions.some(([v]) => v === type) ? type : (typeOptions[0]?.[0] ?? '')

  const list = useMemo(() => batchCandidates(all, env, effectiveProject, dim, effectiveType), [all, env, effectiveProject, dim, effectiveType])

  // Narrowing the list on screen, not the batch. A hundred services in one
  // project is a long way to scroll for the four you meant, but a filter that
  // also unpicked what you had already chosen would make choosing across two
  // domains impossible. So these hide rows; they never clear them.
  const [domain, setDomain] = useState('')
  const [query, setQuery] = useState('')
  const domains = useMemo(() => [...new Set(list.map((s) => s.domain).filter(Boolean))].sort(), [list])
  // A remembered domain the list no longer has would hide every row.
  const effectiveDomain = domains.includes(domain) ? domain : ''
  const shown = useMemo(() => {
    const byName = new Map(list.map((s) => [s.name, s]))
    return (service: string) => {
      const svc = byName.get(service)
      if (!svc) return false
      if (effectiveDomain && svc.domain !== effectiveDomain) return false
      if (!shownAfterPaste(imported, onlyPasted, service)) return false
      return matchesSearch(svc.name, query)
    }
  }, [list, effectiveDomain, query, imported, onlyPasted])
  useEffect(() => {
    // What was picked, not what is in effect: until the catalog has loaded
    // the effective kind is a fallback, and saving it would forget the
    // choice the page is about to restore.
    saveBatchScope({ env, kind })
  }, [env, kind])
  const req = requiredFields(me.app, env)
  const [formError, setFormError] = useState<unknown>(null)
  const [confirming, setConfirming] = useState<Release | null>(null)
  const form = useForm<BatchValues>({
    resolver: zodResolver(batchSchema(req, effectiveKind)),
    mode: 'onTouched',
    defaultValues: { rows: [], title: '', jiraTicket: '', reason: '', prune: false, restart: false, withConfig: false },
  })
  const { register, handleSubmit, formState, control, setValue, getValues } = form
  const rows = useFieldArray({ control, name: 'rows' })

  // Picked services a refresh found read-only, unpicked since the scope was set.
  const [turnedReadOnly, setTurnedReadOnly] = useState<string[]>([])
  const scopeKey = `${env}|${effectiveKind}|${effectiveProject}|${effectiveType}`
  const built = useRef<{ scopeKey: string; imported: typeof imported } | null>(null)
  useEffect(() => {
    const refreshed = built.current?.scopeKey === scopeKey && built.current.imported === imported
    built.current = { scopeKey, imported }
    if (!refreshed) {
      // A different scope is a different list: start the selection over.
      // A config sync starts with every service that has unsynced git changes picked.
      // Never a row that cannot be changed: it would sit checked behind a
      // disabled box, and take the whole batch down with it on submit.
      const pick = (s: (typeof list)[number]) => !s.envs[env]?.readOnly && (!!imported?.[s.name] || (effectiveKind === 'sync' && s.envs[env]?.sync === 'OutOfSync' && !s.conflicts?.length))
      setValue('rows', list.map((s): BatchRow => ({ service: s.name, selected: pick(s), freight: imported?.[s.name]?.freight ?? '', sequence: imported?.[s.name]?.sequence ?? '1' })))
      setFormError(null)
      setTurnedReadOnly([])
      return
    }
    // The same scope read again: what was picked by hand stays picked.
    const before = getValues('rows')
    const readOnly = new Set(list.filter((s) => s.envs[env]?.readOnly).map((s) => s.name))
    const dropped = before.filter((r) => r.selected && readOnly.has(r.service)).map((r) => r.service)
    if (before.length === list.length && list.every((s, i) => s.name === before[i]?.service)) {
      // One field at a time: replacing the rows would take the focus from
      // whoever is typing in one of them.
      before.forEach((r, i) => {
        if (dropped.includes(r.service)) setValue(`rows.${i}.selected`, false)
      })
    } else {
      const byName = new Map(before.map((r) => [r.service, r]))
      // A service new to the list is left for the person to pick: a refresh
      // in the background must not add to a batch.
      setValue('rows', list.map((s): BatchRow => {
        const r = byName.get(s.name)
        return r ? { ...r, selected: r.selected && !readOnly.has(s.name) } : { service: s.name, selected: false, freight: '', sequence: '1' }
      }))
      setFormError(null)
    }
    if (dropped.length > 0) setTurnedReadOnly((v) => [...new Set([...v, ...dropped])])
  }, [scopeKey, imported, list, env, effectiveKind, getValues, setValue])

  // Read on every change of environment; a batch sent from this page updates it on the way out.
  const last = useMemo(() => loadLastBatch(env), [env])
  const onReuse = () => {
    if (!last) return
    const { picked, missing } = reuseLastBatch(last, all, env, dim, (s) =>
      canService(me, KIND_PERMISSION[last.kind], env, s.project || undefined, dim ? s.dimensions?.[dim.key] : undefined),
    )
    setKindState(last.kind)
    setProjectState(last.project)
    setTypeState(last.type)
    setDomain('')
    setPasteResult(null)
    setOnlyPasted(true)
    setImported(picked)
    setReused({ count: Object.keys(picked).length, missing })
  }

  const onPaste = async () => {
    setPasteBusy(true)
    setPasteResult(null)
    setReused(null)
    try {
      const { entries, problems } = parsePaste(pasteText)
      if (entries.length === 0) {
        setPasteResult({ applied: 0, problems: problems.length ? problems : [{ line: 0, text: '', msg: t('batch.noServicesRecognised') }] })
        return
      }
      const scope = resolvePasteScope(entries, all, env, dim, effectiveProject)
      problems.push(...scope.problems)
      if (scope.problems.some((x) => x.line === 0)) {
        setPasteResult({ applied: 0, problems })
        return
      }
      const next: Record<string, { freight: string; sequence?: string }> = {}
      for (const e of scope.entries) {
        // Only the service was pasted: pick it, and leave the version to the person.
        if (!e.ref) {
          next[e.service] = { freight: '', sequence: e.sequence }
          continue
        }
        // One service that cannot list its versions (not on Kargo, say) is
        // that line's problem, not a reason to drop every other line.
        let cands: Candidates
        try {
          cands = await qc.fetchQuery({
            queryKey: ['candidates', e.service, env, true],
            queryFn: ({ signal }) => apiFetch<Candidates>(`/api/v1/services/${encodeURIComponent(e.service)}/envs/${encodeURIComponent(env)}/candidates`, { query: { all: true }, signal }),
          })
        } catch (err) {
          problems.push({ line: e.line, text: e.service, msg: `${e.service}: ${isApiError(err) ? err.msg : t('batch.readFreightFailed')}` })
          continue
        }
        const m = matchPastedFreight(cands.items ?? [], e.service, e.ref, env)
        if (m.freight) next[e.service] = { freight: m.freight, sequence: e.sequence }
        else problems.push({ line: e.line, text: `${e.service} ${e.ref}`, msg: m.msg ?? t('batch.unrecognised') })
      }
      // Tags mean an upgrade; bare names can as well be a restart or a sync.
      if (scope.entries.some((e) => e.ref)) setKindState('image')
      // Nothing recognised says nothing about the project: keep the one picked.
      if (scope.project) {
        setProjectState(scope.project)
        setTypeState(scope.type)
      }
      // Nothing filled in: leave the list whole rather than show an empty one.
      setImported(Object.keys(next).length ? next : null)
      setOnlyPasted(true)
      setPasteResult({ applied: Object.keys(next).length, filled: Object.values(next).filter((x) => x.freight).length, tagged: scope.entries.some((e) => e.ref), problems: problems.sort((a, b) => a.line - b.line), renamed: scope.renamed })
    } catch (e) {
      setPasteResult({ applied: 0, problems: [{ line: 0, text: '', msg: isApiError(e) ? e.msg : t('batch.readFreightFailed') }] })
    } finally {
      setPasteBusy(false)
    }
  }

  const onSubmit = handleSubmit(async (v) => {
    setFormError(null)
    const picked = v.rows.filter((r) => r.selected)
    try {
      const r = await create.mutateAsync({
        env,
        title: v.title.trim(),
        jiraTicket: normalizeJira(v.jiraTicket),
        reason: v.reason.trim(),
        items: picked.map((p) =>
          effectiveKind === 'restart'
            ? { kind: 'restart' as const, service: p.service, sequence: Number(p.sequence) }
            : effectiveKind === 'sync'
              ? { kind: 'sync' as const, service: p.service, sequence: Number(p.sequence), prune: v.prune, restart: v.restart }
              : { kind: 'image' as const, service: p.service, freight: p.freight, sequence: Number(p.sequence), withConfig: v.withConfig },
        ),
      })
      saveLastBatch(env, {
        at: new Date().toISOString(),
        kind: effectiveKind,
        project: effectiveProject,
        type: effectiveType,
        services: picked.map((p) => ({ service: p.service, sequence: p.sequence })),
      })
      setConfirming(r)
    } catch (e) {
      setFormError(applyServerError(form, e, { mapField: (f) => mapBatchField(getValues('rows'), f) }))
    }
  }, () => setFormError(null))

  const approvalRule = approvalFor(me.app, env, effectiveProject, effectiveType || undefined)
  const inFlight = services.data?.inFlight ?? {}
  const selectedCount = form.watch('rows').filter((r) => r.selected).length

  return (
    <>
      <Toolbar title={t('batch.title')} back={{ to: '/releases', label: t('detail.back') }} />
      <Page>
        {envs.length === 0 && <Banner tone="warn">{t('batch.noPermission')}</Banner>}
        {services.isPending && <Loading />}
        {services.error && <ErrorState error={services.error} onRetry={() => void services.refetch()} />}
        {services.data && envs.length > 0 && (
          <Form onSubmit={onSubmit} aria-label={t('batch.formLabel')}>
            <GroupHeader
              right={
                <span className="btnrow" style={{ margin: 0 }}>
                  {last && (
                    <Button size="small" variant="quiet" onClick={onReuse} title={last.services.map((x) => x.service).join('\n')}>
                      {t('batch.reuseLast', { project: last.project || '—', count: last.services.length, at: fmtTime(last.at) })}
                    </Button>
                  )}
                  <Button size="small" variant="quiet" onClick={() => setPasteOpen((v) => !v)}>
                    {pasteOpen ? t('batch.collapsePaste') : t('batch.openPaste')}
                  </Button>
                </span>
              }
            >
              {t('batch.scope')}
            </GroupHeader>
            {reused && (
              <div className="fhint" role="status">
                <div className="green">{t('batch.reused', { count: reused.count })}</div>
                {reused.missing.map((x) => (
                  <div key={x.service} className="red">
                    {x.msg}
                  </div>
                ))}
              </div>
            )}
            {pasteOpen && (
              <Group form>
                <FormField label={t('batch.pasteLabel')} hint={t('batch.pasteHint', { env })}>
                  {(p) => (
                    <Textarea
                      {...p}
                      value={pasteText}
                      onChange={(e) => setPasteText(e.target.value)}
                      onPaste={(e) => {
                        const raw = e.clipboardData.getData('text/plain')
                        const tidy = tidyPaste(raw)
                        if (tidy === raw) return
                        e.preventDefault()
                        // insertText keeps the browser's undo working; the fallback writes the value itself.
                        if (!document.execCommand('insertText', false, tidy)) {
                          const el = e.currentTarget
                          const at = el.selectionStart
                          setPasteText(el.value.slice(0, at) + tidy + el.value.slice(el.selectionEnd))
                        }
                      }}
                      mono
                      rows={5}
                      spellCheck={false}
                      placeholder={'order-api 20260917150452-938efb5c-0006\ntask-worker v1.4.0 2\nharbor.example.com/acme-qa/order-backend:20260917150455-6458e234-0007'}
                    />
                  )}
                </FormField>
                <div className="row">
                  <span className="flabel" />
                  <div className="fcontrol">
                    <span>
                      <Button size="small" loading={pasteBusy} loadingText={t('batch.recognising')} disabled={!pasteText.trim()} onClick={() => void onPaste()}>
                        {t('batch.recognise')}
                      </Button>
                    </span>
                    {pasteResult && (
                      <div className="fhint" role="status">
                        {pasteResult.applied > 0 &&
                          (pasteResult.filled === pasteResult.applied ? (
                            <div className="green">{t('batch.recognised', { count: pasteResult.applied })}</div>
                          ) : !pasteResult.tagged ? (
                            <div className="green">{t('batch.recognisedNames', { count: pasteResult.applied })}</div>
                          ) : (
                            <div className="green">{t('batch.recognisedPartly', { count: pasteResult.applied, filled: pasteResult.filled ?? 0, open: pasteResult.applied - (pasteResult.filled ?? 0) })}</div>
                          ))}
                        {(pasteResult.renamed ?? []).map((x) => (
                          <div key={x.from} className="muted">
                            {t('batch.readAs', { from: x.from, to: x.to })}
                          </div>
                        ))}
                        {pasteResult.problems.map((x, i) => (
                          <div key={i} className="red">
                            {x.line > 0 ? t('batch.lineNo', { line: x.line }) : ''}
                            {x.msg}
                          </div>
                        ))}
                      </div>
                    )}
                  </div>
                </div>
              </Group>
            )}
            <Group form>
              <FormField label={t('batch.env')} required>
                {(p) => <Select {...p} value={env} onChange={(e) => setEnv(e.target.value)} options={envs.map((e) => [e.name, e.displayName && e.displayName !== e.name ? `${e.displayName}（${e.name}）` : e.name])} />}
              </FormField>
              <FormField label={t('batch.action')} required plainLabel>
                {() => (kinds.length > 0 ? <Segmented label={t('batch.action')} value={effectiveKind} options={kinds.map(([k, key]) => [k, t(key)] as const)} onChange={setKind} /> : <span className="muted">{t('batch.noActionPermission')}</span>)}
              </FormField>
              <FormField label={t('batch.project')} required hint={t('batch.projectHint')}>
                {(p) =>
                  projects.length > 0 ? (
                    <Select {...p} value={effectiveProject} onChange={(e) => setProject(e.target.value)} options={projects.map((x) => [x, x])} />
                  ) : (
                    <span className="muted">{t('batch.noProjectServices')}</span>
                  )
                }
              </FormField>
              {dim && (
                <FormField label={dim.name} required plainLabel hint={t('batch.dimHint', { what: dim.name, order: (dim.values ?? []).map((v) => v.name || v.value).join(' → ') })}>
                  {() => (typeOptions.length > 0 ? <Segmented label={dim.name} value={effectiveType} options={typeOptions} onChange={setType} /> : <span className="muted">{t('batch.none')}</span>)}
                </FormField>
              )}
            </Group>

            <GroupHeader right={selectedCount > 0 ? <span className="muted">{effectiveKind === 'image' ? t('batch.targetAndOrder') : t('batch.orderOnly')}</span> : undefined}>{t('batch.servicesSelected', { count: selectedCount })}</GroupHeader>
            {turnedReadOnly.length > 0 && (
              <div className="fhint" role="status">
                <div className="orange">{t('batch.turnedReadOnly', { count: turnedReadOnly.length, list: turnedReadOnly.join(t('scope.listSeparator')) })}</div>
              </div>
            )}
            {list.length > 0 && (
              <div className="btnrow filters" role="search" aria-label={t('batch.filterLabel')} style={{ marginTop: 0, marginBottom: 4 }}>
                {domains.length > 1 && (
                  <Select
                    appearance="filled"
                    aria-label={t('services.domain')}
                    value={effectiveDomain}
                    options={[['', t('services.allDomains')], ...domains.map((x): [string, string] => [x, x])]}
                    onChange={(e) => setDomain(e.target.value)}
                  />
                )}
                <Input
                  className="filter-text"
                  type="search"
                  appearance="filled"
                  aria-label={t('services.searchLabel')}
                  placeholder={t('services.searchPlaceholder')}
                  value={query}
                  onChange={(e) => setQuery(e.target.value)}
                  autoComplete="off"
                />
                {imported && Object.keys(imported).length > 0 && (
                  <Checkbox id="batch-only-pasted" checked={onlyPasted} onChange={(e) => setOnlyPasted(e.target.checked)} label={t('batch.onlyPasted', { count: Object.keys(imported).length })} />
                )}
              </div>
            )}
            {list.length === 0 ? (
              <Group>
                <EmptyState>{t('batch.noMatchingServices')}</EmptyState>
              </Group>
            ) : (
              <Group>
                {rows.fields.map((f, i) => {
                  if (!shown(f.service)) return null
                  const svc = list.find((s) => s.name === f.service)
                  const dep = svc?.envs[env]
                  const busy = !!inFlight[`${f.service}/${env}`] || !!dep?.promoting
                  const conflict = !!svc?.conflicts?.length
                  const allowed = canService(me, KIND_PERMISSION[effectiveKind], env, svc?.project || undefined, dim ? svc?.dimensions?.[dim.key] : undefined)
                  return <BatchRowView key={f.id} form={form} index={i} env={env} kind={effectiveKind} current={dep} short={svc?.short} busy={busy} conflict={conflict} allowed={allowed} />
                })}
              </Group>
            )}
            {formState.errors.rows?.root?.message || formState.errors.rows?.message ? (
              <div className="ferr standalone" role="alert">
                {formState.errors.rows?.root?.message ?? formState.errors.rows?.message}
              </div>
            ) : null}
            <Note>{t('batch.orderNote')}</Note>
      {approvalRule && <Note>{t('batch.approvalNote', { env, rule: approvalRule.name, who: approvalText(approvalRule) })}</Note>}
            {effectiveKind === 'image' && enforcedThresholds(me.app, env).length > 0 && <Note>{t('batch.enforcedNote', { env, list: enforcedThresholds(me.app, env).join('; ') })}</Note>}

            {effectiveKind === 'image' && (
              <>
                <GroupHeader>{t('batch.driftHeader')}</GroupHeader>
                <Group form>
                  <FormField label={t('batch.config')} plainLabel hint={me.app.configDriftEnforced?.includes(env) ? t('batch.driftEnforcedHint', { env }) : t('batch.driftHint')}>
                    {(p) => <Checkbox id={p.id} {...register('withConfig')} label={t('batch.withConfigBox')} />}
                  </FormField>
                </Group>
              </>
            )}
            {effectiveKind === 'sync' && (
              <>
                <GroupHeader>{t('batch.syncOptions')}</GroupHeader>
                <Group form>
                  <FormField label={t('batch.restartAfterSync')} plainLabel hint={t('batch.restartAfterSyncHint')}>
                    {(p) => <Checkbox id={p.id} {...register('restart')} label={t('batch.restartAfterSyncBox')} />}
                  </FormField>
                  <FormField label={t('batch.allowPrune')} plainLabel error={formState.errors.prune?.message} hint={t('batch.allowPruneHint')}>
                    {(p) => <Checkbox id={p.id} {...register('prune')} label={t('batch.allowPruneBox')} />}
                  </FormField>
                </Group>
                <Note>{t('batch.syncNote')}</Note>
              </>
            )}

            <GroupHeader>{t('batch.releaseInfo')}</GroupHeader>
            <Group form>
              <FormField label={t('forms.title')} error={formState.errors.title?.message} hint={t('forms.titleHint')}>
                {(p) => <Input {...p} {...register('title')} placeholder={`${selectedCount > 0 ? t('batch.andMore', { service: form.watch('rows').find((r) => r.selected)?.service, count: selectedCount }) : t('batch.manyServices')} → ${env}`} autoComplete="off" />}
              </FormField>
              <FormField label={t('forms.jira')} error={formState.errors.jiraTicket?.message} required={req.jira} hint={req.jira ? undefined : t('forms.jiraOptional')}>
                {(p) => <Input {...p} {...register('jiraTicket')} mono className="uppercase" placeholder="OPS-1234" autoComplete="off" autoCapitalize="characters" spellCheck={false} />}
              </FormField>
              <FormField label={t('forms.reason')} error={formState.errors.reason?.message} required={req.reason} hint={req.reason ? t('forms.reasonHint') : t('forms.reasonHintOptional')}>
                {(p) => <Textarea {...p} {...register('reason')} placeholder={t('batch.placeholderReason', { env, verb: kindVerb(effectiveKind) })} />}
              </FormField>
            </Group>
            <FormErrorBanner error={formError} />
            {isApiError(formError, ErrCode.OrderBlocked) && <Note>{t('batch.orderBlocked')}</Note>}
            <ButtonRow>
              <Button type="submit" loading={formState.isSubmitting} loadingText={t('forms.submitting')} disabled={kinds.length === 0}>
                {t('forms.submit')}
              </Button>
            </ButtonRow>
          </Form>
        )}
      </Page>
      {confirming && (
        <ConfirmSheet
          release={confirming}
          onClose={() => {
            setConfirming(null)
            nav(`/releases/${encodeURIComponent(confirming.id)}`)
          }}
          onDone={(r) => nav(`/releases/${encodeURIComponent(r.id)}`)}
        />
      )}
    </>
  )
}

function BatchRowView({
  form,
  index: i,
  env,
  kind,
  current,
  short,
  busy,
  conflict,
  allowed,
}: {
  form: UseFormReturn<BatchValues>
  index: number
  env: string
  kind: BatchKind
  allowed: boolean
  current: { tag?: string; version?: string; kargoProject?: string; sync?: string; readOnly?: boolean } | undefined
  short?: string
  busy: boolean
  conflict: boolean
}) {
  const { t } = useTranslation()
  const { register, watch, formState } = form
  const row = watch(`rows.${i}`)
  const e = formState.errors.rows?.[i]
  // A read-only upstream has no Kargo to list candidates from, and nothing
  // on it can be released: the row is shown, never picked.
  const readOnly = !!current?.readOnly
  const needCandidates = kind === 'image' && !!row?.selected && !!current?.kargoProject && !readOnly
  const cands = useCandidates(row?.service ?? '', env, false, needCandidates)
  const options: [string, string][] = [
    ['', t('batch.pickFreight')],
    ...(cands.data?.items ?? []).filter((c) => c.available && !c.current).map((c): [string, string] => [c.freight, `${c.version ? c.version + ' ' : ''}${c.tag}`]),
  ]
  if (!row) return null
  return (
    <div className="row top batch-row">
      <label className="check grow" style={{ alignItems: 'flex-start' }}>
        <input type="checkbox" {...register(`rows.${i}.selected`)} disabled={busy || conflict || readOnly || !allowed} aria-label={t('batch.selectService', { service: row.service })} />
        <span>
          <ServiceName name={row.service} short={short} />
          <span className="d block">
            {t('batch.current')} <VersionLabel a={current} full />
            {busy && <span className="orange">{t('batch.busy')}</span>}
            {conflict && <span className="red">{t('batch.conflict')}</span>}
            {readOnly && <span className="muted">{t('batch.readOnly')}</span>}
            {!allowed && <span className="muted">{t('batch.notAllowed')}</span>}
            {kind === 'image' && !current?.kargoProject && !readOnly && <span className="muted">{t('batch.noKargo')}</span>}
            {kind === 'sync' && (current?.sync === 'OutOfSync' ? <span className="orange">{t('batch.outOfSync')}</span> : <span className="muted">{t('batch.inSync')}</span>)}
          </span>
        </span>
      </label>
      {row.selected && (
        <span className={`batch-ctl ${kind}`}>
          {kind === 'image' && (
            <span className="fcontrol">
              {cands.isPending && needCandidates ? (
                <span className="d">{t('batch.readingFreight')}</span>
              ) : cands.data && options.length === 1 ? (
                <span className="d" style={{ paddingTop: 5 }}>{t('batch.noPromotable')}</span>
              ) : (
                 <select className="field" {...register(`rows.${i}.freight`)} aria-label={t('batch.targetFor', { service: row.service })} aria-invalid={!!e?.freight}>
                  {options.map(([v, l]) => (
                    <option key={v} value={v}>
                      {l}
                    </option>
                  ))}
                </select>
              )}
              {e?.freight && <span className="ferr">{e.freight.message}</span>}
            </span>
          )}
          <span className="fcontrol">
            <input className="field mono seq" inputMode="numeric" placeholder={t('batch.order')} title={t('batch.orderTitle')} {...register(`rows.${i}.sequence`)} aria-label={t('batch.orderFor', { service: row.service })} aria-invalid={!!e?.sequence} />
            {e?.sequence && <span className="ferr">{e.sequence.message}</span>}
          </span>
        </span>
      )}
    </div>
  )
}
