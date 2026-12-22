import { describe, expect, it } from 'vitest'
import { ApiError } from '@/lib/api/client'
import { draftToInput, emptyDraft, type RuleDraft } from './draft'
import { errorsFromApi, eventErrorFromApi, placeIssues, splitAt } from './errors'
import { composeLabels, parseLabels, placeInLabels } from './labels-expr'

const rows = [
  { id: 'r1', key: 'source', expr: '"github"' },
  { id: 'r2', key: 'repo', expr: 'slug(payload.repo' },
]

describe('labels map literal', () => {
  it('composes rows and remembers where each went', () => {
    const c = composeLabels(rows)
    expect(c.text).toBe('{"source": "github", "repo": slug(payload.repo}')
    for (const s of c.spans) {
      const r = rows.find((x) => x.id === s.rowId)!
      expect(c.text.slice(s.exprFrom, s.exprTo)).toBe(r.expr)
      expect(c.text.slice(s.keyFrom, s.keyTo)).toBe(JSON.stringify(r.key))
    }
  })

  it('maps a position back to its row', () => {
    const c = composeLabels(rows)
    const at = (needle: string) => c.text.indexOf(needle)
    expect(placeInLabels(c, at('github'))).toEqual({ rowId: 'r1', part: 'expr', offset: 1 })
    expect(placeInLabels(c, at('"repo"') + 1)).toEqual({ rowId: 'r2', part: 'key' })
    expect(placeInLabels(c, at('payload'))).toEqual({ rowId: 'r2', part: 'expr', offset: 5 })
    // The closing brace (an expression cut short) belongs to the last row, at its end.
    expect(placeInLabels(c, c.text.length - 1)).toEqual({ rowId: 'r2', part: 'expr', offset: rows[1]!.expr.length })
    expect(placeInLabels(c, c.text.length)).toEqual({ rowId: 'r2', part: 'expr', offset: rows[1]!.expr.length })
    // A separator belongs to the row before it.
    expect(placeInLabels(c, at(', '))).toEqual({ rowId: 'r1', part: 'expr', offset: rows[0]!.expr.length })
    expect(placeInLabels(c, 0)).toEqual({ part: 'group' })
    expect(placeInLabels(composeLabels([]), 1)).toEqual({ part: 'group' })
  })

  it('parses map literals with fixed keys', () => {
    let n = 0
    const id = () => `x${++n}`
    expect(parseLabels(' { "a": 1, b: f(x, {"y": [1,2]}), \'c\': "}," , } ', id)).toEqual([
      { id: 'x1', key: 'a', expr: '1' },
      { id: 'x2', key: 'b', expr: 'f(x, {"y": [1,2]})' },
      { id: 'x3', key: 'c', expr: '"},"' },
    ])
    expect(parseLabels('{}')).toEqual([])
    expect(parseLabels('payload.labels')).toBeNull()
    expect(parseLabels('{"a": 1} + x')).toBeNull()
    expect(parseLabels('{(k): 1}')).toBeNull()
    expect(parseLabels('{"a": }')).toBeNull()
    expect(parseLabels('{"a": (1}')).toBeNull()
  })

  it('round-trips through compose', () => {
    const balanced = [rows[0]!, { ...rows[1]!, expr: 'slug(payload.repo)' }]
    expect(parseLabels(composeLabels(balanced).text)?.map((r) => [r.key, r.expr])).toEqual([
      ['source', '"github"'],
      ['repo', 'slug(payload.repo)'],
    ])
    // An unbalanced row cannot be read back as rows (it stays one expression).
    expect(parseLabels(composeLabels(rows).text)).toBeNull()
  })
})

function draftWithRows(): RuleDraft {
  return { ...emptyDraft(), name: 'R', subject: 'evt.a.b.c', when: 'payload.x ==', fields: { title: '"T" +' }, labels: { mode: 'rows', rows } }
}

describe('server error positions → fields', () => {
  it('puts invalid_expression issues on their editors, label rows included', () => {
    const d = draftWithRows()
    const { input, labels } = draftToInput(d)
    const pos = input.fields.labels!.indexOf('payload')
    const e = new ApiError(422, 'invalid_expression', 'some expressions are invalid', 'req1', {
      expressions: [
        { field: 'when', message: 'unexpected end', position: 12, line: 1, column: 12 },
        { field: 'fields.title', message: 'unexpected end', position: 5, line: 1, column: 5 },
        { field: 'fields.labels', message: 'unknown name payloadd', position: pos, line: 1, column: pos },
        { field: 'target.expr', message: 'bad target', position: 0, line: 1, column: 0 },
        { field: 'fields.nope', message: 'odd', position: 0, line: 1, column: 0 },
      ],
    })
    const out = errorsFromApi(e, labels)!
    expect(out.when).toEqual({ message: 'unexpected end', position: 12 })
    expect(out.fields.title).toEqual({ message: 'unexpected end', position: 5 })
    expect(out.labelRows.r2).toEqual({ expr: { message: 'unknown name payloadd', position: 5 } })
    expect(out.targetExpr).toEqual({ message: 'bad target', position: 0 })
    expect(out.form).toEqual(['fields.nope: odd'])
  })

  it('accepts "target" as the contract spells it', () => {
    expect(placeIssues([{ field: 'target', message: 'm', position: 3, line: 1, column: 3 }], undefined).targetExpr).toEqual({ message: 'm', position: 3 })
  })

  it('puts validation_failed messages on their inputs', () => {
    const e = new ApiError(422, 'validation_failed', 'invalid', undefined, {
      fields: [
        { field: 'subject', message: 'must not match evt.orbit.>: Orbit does not consume its own events' },
        { field: 'rule.name', message: 'expected length >= 1' },
        { field: 'fields.title', message: 'create_item needs a title expression' },
        { field: 'target.label_key', message: 'must be a label key' },
        { field: 'fields', message: '"x" is not a rule field' },
      ],
    })
    const out = errorsFromApi(e, undefined)!
    expect(out.subject).toBe('Must not match evt.orbit.>: Orbit does not consume its own events')
    expect(out.name).toBe('Expected length >= 1')
    expect(out.fields.title?.message).toBe('Create_item needs a title expression')
    expect(out.targetLabelKey).toBe('Must be a label key')
    expect(out.form).toEqual(['fields: "x" is not a rule field'])
  })

  it('separates event problems on a dry run from rule problems', () => {
    const e = new ApiError(422, 'validation_failed', 'invalid', undefined, { fields: [{ field: 'event.subject', message: 'is required' }] })
    expect(errorsFromApi(e, undefined)).toBeUndefined()
    expect(eventErrorFromApi(e)).toBe('event.subject: is required')
  })

  it('leaves other errors to the caller', () => {
    expect(errorsFromApi(new ApiError(412, 'precondition_failed', 'stale'), undefined)).toBeUndefined()
    expect(errorsFromApi(new Error('x'), undefined)).toBeUndefined()
  })

  it('splitAt marks whole surrogate pairs', () => {
    expect(splitAt('a😀b', 1)).toEqual({ before: 'a', at: '😀', after: 'b' })
    expect(splitAt('ab', 9)).toEqual({ before: 'ab', at: '', after: '' })
  })
})
