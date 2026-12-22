import { ApiError } from '@/lib/api/client'
import type { ExprIssue } from './api'
import { FIELD_NAMES, noErrors, type DraftErrors, type FieldName } from './draft'
import { placeInLabels, type ComposedLabels } from './labels-expr'

/**
 * Server problems → editor fields. Expression problems arrive as
 * `details.expressions: [{field, message, position}]` with `field` one of
 * `when`, `target.expr` (the contract also says `target`) or `fields.<name>`;
 * the label rows were sent as one map literal, so a `fields.labels` position
 * is traced back to its row. Other 422s carry `details.fields: [{field,
 * message}]` (ApiError builds details from the problem document).
 */

const isField = (n: string): n is FieldName => (FIELD_NAMES as readonly string[]).includes(n)

/** placeIssues puts expression issues on their editors. */
export function placeIssues(issues: readonly ExprIssue[], labels: ComposedLabels | undefined, into: DraftErrors = noErrors()): DraftErrors {
  for (const is of issues) {
    const p = { message: is.message, position: is.position }
    if (is.field === 'when') into.when ??= p
    else if (is.field === 'target' || is.field === 'target.expr') into.targetExpr ??= p
    else if (is.field.startsWith('fields.')) {
      const name = is.field.slice(7)
      if (name === 'labels' && labels) {
        const at = placeInLabels(labels, is.position)
        if (at.part === 'group') into.fields.labels ??= { message: is.message }
        else {
          const row = (into.labelRows[at.rowId] ??= {})
          if (at.part === 'key') row.key ??= is.message
          else row.expr ??= { message: is.message, position: at.offset }
        }
      } else if (isField(name)) into.fields[name] ??= p
      else into.form.push(`${is.field}: ${is.message}`)
    } else into.form.push(`${is.field}: ${is.message}`)
  }
  return into
}

interface FieldDetail {
  field?: string
  message: string
}

/** placeFieldErrors puts validation_failed messages on their inputs. */
export function placeFieldErrors(list: readonly FieldDetail[], into: DraftErrors = noErrors()): DraftErrors {
  for (const f of list) {
    const key = (f.field ?? '').replace(/^rule\./, '')
    const msg = f.message
    if (key === 'name') into.name ??= sentence(msg)
    else if (key === 'subject') into.subject ??= sentence(msg)
    else if (key === 'when') into.when ??= { message: sentence(msg) }
    else if (key === 'target' || key === 'target.expr' || key === 'target.by') into.targetExpr ??= { message: sentence(msg) }
    else if (key === 'target.label_key') into.targetLabelKey ??= sentence(msg)
    else if (key.startsWith('fields.') && isField(key.slice(7))) into.fields[key.slice(7) as FieldName] ??= { message: sentence(msg) }
    else into.form.push(key ? `${key}: ${msg}` : sentence(msg))
  }
  return into
}

/**
 * errorsFromApi maps a failed save or dry run onto the editor. It returns
 * undefined for errors that are not about the rule's content (network,
 * permission, conflict), which the caller reports as a whole.
 */
export function errorsFromApi(e: unknown, labels: ComposedLabels | undefined): DraftErrors | undefined {
  if (!(e instanceof ApiError) || (e.status !== 422 && e.status !== 400)) return undefined
  const d = (e.details ?? {}) as { expressions?: ExprIssue[]; fields?: FieldDetail[] }
  if (e.code === 'invalid_expression' && Array.isArray(d.expressions)) return placeIssues(d.expressions, labels)
  // Event problems on a dry run belong to the event, not the rule.
  const ruleFields = (d.fields ?? e.fields).filter((f) => !/^(?:event|event_log_id)(?:\.|$)/.test(f.field ?? ''))
  if (ruleFields.length) return placeFieldErrors(ruleFields)
  return undefined
}

/** eventErrorFromApi pulls a dry-run complaint about the event (pasted or logged) out of an error. */
export function eventErrorFromApi(e: unknown): string | undefined {
  if (!(e instanceof ApiError) || (e.status !== 422 && e.status !== 400)) return undefined
  const f = ((e.details as { fields?: FieldDetail[] } | undefined)?.fields ?? e.fields).find((x) => /^(?:event|event_log_id)(?:\.|$)/.test(x.field ?? ''))
  if (!f) return undefined
  const key = f.field ?? ''
  return `${key}: ${f.message}`
}

function sentence(s: string): string {
  return s ? s[0]!.toUpperCase() + s.slice(1) : s
}

/** splitAt cuts an expression at a UTF-16 offset so the offending character can be marked. */
export function splitAt(expr: string, position: number): { before: string; at: string; after: string } {
  const p = Math.max(0, Math.min(position, expr.length))
  const cp = expr.codePointAt(p)
  const len = cp !== undefined && cp > 0xffff ? 2 : 1
  return { before: expr.slice(0, p), at: expr.slice(p, p + len), after: expr.slice(p + len) }
}
