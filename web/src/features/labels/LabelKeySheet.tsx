import * as React from 'react'
import { createPortal } from 'react-dom'
import { useQuery } from '@tanstack/react-query'
import { Tag, Trash2, X } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { ConfirmDialog } from '@/components/ui/confirm-dialog'
import { ErrorState, Skeleton } from '@/components/ui/feedback'
import { Field } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Sheet, SheetContent } from '@/components/ui/sheet'
import { IconPicker } from '@/features/views/editor/sections'
import { ApiError } from '@/lib/api/client'
import type { LabelKey, LabelKeyType } from '@/lib/api/types'
import type { IconStyle } from '@/lib/icon-style'
import { resolveStyledIcon } from '@/lib/styled-icon'
import { can, useSession } from '@/lib/session'
import { labelKeysWithValuesQuery } from './api'
import { closeLabelKeyEditor, useLabelEditor } from './editor-store'
import { draftFrom, emptyDraft, hasErrors, suggestKey, toInput, TYPES, undefinedValues, usage, validateDraft, type DraftErrors, type KeyDraft } from './model'
import { useLabelKeyWriter } from './mutations'
import { ValuesEditor } from './ValuesEditor'

const plural = (n: number) => `${n} ${n === 1 ? 'item' : 'items'}`

/**
 * LabelKeyEditorHost is the one label key sheet (see editor-store); the app
 * layout mounts it so "Edit field…" works from any screen.
 */
export function LabelKeyEditorHost() {
  const st = useLabelEditor()
  // Fetched fresh on every open: counts and values in use move with items, and a restored offline copy may be old.
  const keys = useQuery({ ...labelKeysWithValuesQuery, enabled: st.open, staleTime: 0, refetchOnMount: 'always' })
  const [openedAt, setOpenedAt] = React.useState(0)
  React.useEffect(() => {
    if (st.open) setOpenedAt(Date.now())
  }, [st.open, st.key])
  // Until the copy fetched for this opening arrives, a key missing from an older copy is "loading", not "gone".
  const settled = keys.dataUpdatedAt >= openedAt && !keys.isFetching
  const base = st.key ? keys.data?.find((k) => k.key === st.key) : undefined
  const title = st.key ? (base?.name ?? 'Field') : 'New field'
  const { data: s } = useSession()
  const showForm = st.open && (!st.key || !!base)
  // The form's buttons render into the sheet footer (always visible, safe-area aware) through this node.
  const [footerEl, setFooterEl] = React.useState<HTMLDivElement | null>(null)
  return (
    <Sheet open={st.open} onOpenChange={(o) => !o && closeLabelKeyEditor()}>
      <SheetContent
        title={title}
        description={st.key ? <span className="font-mono">{st.key}</span> : 'A custom field items can carry, like urgency, store or budget.'}
        leading={<FieldIcon icon={base?.icon} iconStyle={base?.icon_style} />}
        width={480}
        footer={showForm && can(s, 'items.write') ? <div ref={setFooterEl} className="contents" /> : undefined}
      >
        {st.key && !base && !keys.isError && (keys.isPending || !settled) && (
          <div className="flex flex-col gap-3" aria-busy="true">
            <Skeleton className="h-10" />
            <Skeleton className="h-10" />
            <Skeleton className="h-32" />
          </div>
        )}
        {st.key && keys.isError && <ErrorState title="Could not load the field" error={keys.error} onRetry={() => void keys.refetch()} />}
        {st.key && keys.data && !base && settled && <p className="text-[13px] text-muted">This field no longer exists. Labels using “{st.key}” on items stay as plain text.</p>}
        {showForm && <LabelKeyForm key={base ? base.id : 'new'} base={base} all={keys.data ?? []} footer={footerEl} />}
      </SheetContent>
    </Sheet>
  )
}

function FieldIcon({ icon, iconStyle }: { icon?: string; iconStyle?: IconStyle | null }) {
  const I = icon ? resolveStyledIcon(icon, iconStyle) : Tag
  return (
    <span className="flex size-8 items-center justify-center rounded-md bg-accent-soft text-accent-fg">
      <I className="size-4" strokeWidth={1.75} aria-hidden="true" />
    </span>
  )
}

function LabelKeyForm({ base, all, footer }: { base?: LabelKey; all: LabelKey[]; footer: HTMLElement | null }) {
  const formId = React.useId()
  const { data: s } = useSession()
  const canWrite = can(s, 'items.write')
  const writer = useLabelKeyWriter()
  const creating = !base
  const [d, setD] = React.useState<KeyDraft>(() => (base ? draftFrom(base) : emptyDraft()))
  const [keyTouched, setKeyTouched] = React.useState(false)
  const [submitted, setSubmitted] = React.useState(false)
  const [server, setServer] = React.useState<DraftErrors>({})
  const [busy, setBusy] = React.useState(false)
  const [deleting, setDeleting] = React.useState(false)
  const saved = React.useMemo(() => new Set(base?.values.map((v) => v.value) ?? []), [base])
  const counts = React.useMemo(() => usage(base), [base])
  const discovered = undefinedValues(base, d.values)
  const local = validateDraft(
    d,
    all.map((k) => k.key),
    creating,
  )
  const errors: DraftErrors = submitted ? { ...server, ...local, value: { ...server.value, ...local.value } } : { ...server }
  const set = (p: Partial<KeyDraft>) => {
    setD((x) => ({ ...x, ...p }))
    setServer({})
  }
  const typeHint = TYPES.find((t) => t.type === d.type)?.hint

  const save = async (e: React.FormEvent) => {
    e.preventDefault()
    setSubmitted(true)
    if (hasErrors(local) || busy) return
    setBusy(true)
    const input = toInput(d)
    const r = base ? await writer.update(base, input) : await writer.create(input)
    setBusy(false)
    if (r.ok) {
      closeLabelKeyEditor()
      return
    }
    if (r.error instanceof ApiError && r.error.status === 422) {
      const se: DraftErrors = {}
      for (const f of r.error.fields) {
        const k = f.field ?? ''
        if (k.startsWith('values')) se.values = f.message
        else if (k === 'key' || k === 'name') se[k] = f.message
      }
      setServer(se)
    }
  }

  return (
    <form id={formId} onSubmit={save} noValidate className="flex flex-col gap-5" aria-label={creating ? 'New field' : `Edit ${base.name}`}>
      <div className="flex items-end gap-3">
        <div className="flex flex-col gap-1.5">
          <span className="text-[13px] font-medium text-secondary">Icon</span>
          <div className="flex items-center gap-1">
            {canWrite ? <IconPicker value={d.icon} onChange={(icon) => set({ icon })} iconStyle={d.icon_style} onStyleChange={(icon_style) => set({ icon_style })} /> : <FieldIcon icon={d.icon} iconStyle={d.icon_style} />}
            {canWrite && d.icon && (
              <button type="button" onClick={() => set({ icon: '', icon_style: {} })} aria-label="Remove icon" className="flex size-8 items-center justify-center rounded-sm text-muted hover:bg-surface-hover hover:text-primary pointer-coarse:size-11">
                <X className="size-4" strokeWidth={1.75} aria-hidden="true" />
              </button>
            )}
          </div>
        </div>
        <Field label="Display name" error={errors.name} className="min-w-0 flex-1">
          {(p) => (
            <Input
              {...p}
              value={d.name}
              autoFocus={creating}
              disabled={!canWrite}
              maxLength={80}
              placeholder={creating ? 'Urgency' : base.key}
              onChange={(e) => {
                const name = e.target.value
                set(creating && !keyTouched ? { name, key: suggestKey(name) } : { name })
              }}
            />
          )}
        </Field>
      </div>

      <Field
        label="Key"
        error={errors.key}
        hint={creating ? 'What you type in capture and filters: urgency=high, labels.urgency. It cannot change later.' : 'Keys cannot change: items and saved filters refer to them.'}
      >
        {(p) => (
          <Input
            {...p}
            value={d.key}
            readOnly={!creating}
            disabled={!canWrite && creating}
            maxLength={32}
            autoCapitalize="off"
            autoCorrect="off"
            spellCheck={false}
            placeholder="urgency"
            className="font-mono"
            onChange={(e) => {
              setKeyTouched(true)
              set({ key: e.target.value.toLowerCase() })
            }}
          />
        )}
      </Field>

      <Field label="Type" hint={typeHint}>
        {(p) => (
          <Select value={d.type} onValueChange={(t) => set({ type: t as LabelKeyType })} disabled={!canWrite}>
            <SelectTrigger id={p.id} aria-describedby={p['aria-describedby']} className="w-full sm:w-56">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {TYPES.map((t) => (
                <SelectItem key={t.type} value={t.type}>
                  {t.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      </Field>

      {d.type === 'enum' && (
        <section aria-labelledby="choices-h" className="flex flex-col gap-2">
          <div>
            <h3 id="choices-h" className="text-[13px] font-medium text-secondary">
              Choices
            </h3>
            {errors.values && <p className="mt-0.5 text-meta font-normal text-urgent-fg">{errors.values}</p>}
          </div>
          <ValuesEditor values={d.values} onChange={(values) => set({ values })} saved={saved} counts={counts} discovered={discovered} errors={errors.value} disabled={!canWrite} />
        </section>
      )}
      {d.type !== 'enum' && base && base.values.length > 0 && (
        <p className="text-[13px] text-muted">The {base.values.length} choices stay saved with the field and come back if you switch it to Choice again.</p>
      )}

      {!creating && (
        <p className="text-[13px] text-muted">
          {base.item_count > 0 ? `${plural(base.item_count)} you can see carry this field.` : 'No items you can see carry this field yet.'}
        </p>
      )}

      {canWrite &&
        footer &&
        createPortal(
          <>
            {!creating && (
              <Button type="button" variant="ghost" onClick={() => setDeleting(true)} className="text-urgent-fg sm:mr-auto">
                <Trash2 aria-hidden="true" strokeWidth={1.75} /> Delete field
              </Button>
            )}
            <Button type="button" onClick={closeLabelKeyEditor}>
              Cancel
            </Button>
            <Button type="submit" form={formId} variant="primary" aria-disabled={busy || undefined}>
              {busy ? 'Saving…' : creating ? 'Create field' : 'Save'}
            </Button>
          </>,
          footer,
        )}

      {base && (
        <ConfirmDialog
          open={deleting}
          onOpenChange={setDeleting}
          title={`Delete the “${base.name}” field?`}
          description={
            base.item_count > 0
              ? `${plural(base.item_count)} you can see carry it. They keep their ${base.key} values as plain text; the name, type, icon and choices are removed.`
              : 'No items you can see carry it. The name, type, icon and choices are removed.'
          }
          confirmLabel="Delete field"
          tone="danger"
          onConfirm={() => {
            // Optimistic: the field leaves the list at once and comes back if the server refuses.
            closeLabelKeyEditor()
            void writer.remove(base)
          }}
        />
      )}
    </form>
  )
}
