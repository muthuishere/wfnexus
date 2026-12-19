// Easy workflow creation, in the browser: the same rules the CLI uses
// (apps/api/cmd/wfx/easy.go), so a sentence picks the same template in both
// places and a schedule phrase becomes the same cron line.
import type { Template } from '../api'

const STOP = new Set(['the', 'and', 'for', 'that', 'with', 'from', 'every', 'each', 'into', 'this', 'when', 'have',
  'make', 'want', 'need', 'them', 'then', 'than', 'are', 'can', 'all', 'any', 'our', 'out'])

/** Words compared by their first four letters, so "pricing" meets "price" without a stemmer. */
export function words(s: string): Set<string> {
  const out = new Set<string>()
  for (const w of (s || '').toLowerCase().match(/[a-z0-9]+/g) || []) {
    if (w.length >= 3 && !STOP.has(w)) out.add(w.length > 4 ? w.slice(0, 4) : w)
  }
  return out
}

export type TemplateMatch = { name: string; title: string; score: number }

/** A best score under this is not a match: show the nearest and let the person pick. */
export const MATCH_MIN = 3

/** Ranks the gallery: a word in the name or title scores 2, in the summary, category or fill 1. */
export function closestTemplates(sentence: string, list: Pick<Template, 'name' | 'title' | 'summary' | 'category' | 'fill'>[]): TemplateMatch[] {
  const want = words(sentence)
  const out: TemplateMatch[] = []
  for (const t of list) {
    const head = words(t.name.replace(/-/g, ' ') + ' ' + (t.title || ''))
    const body = words((t.category || '') + ' ' + (t.summary || '') + ' ' + (t.fill || []).join(' '))
    let score = 0
    for (const w of want) score += head.has(w) ? 2 : body.has(w) ? 1 : 0
    if (score > 0) out.push({ name: t.name, title: t.title, score })
  }
  return out.sort((a, b) => b.score - a.score || (a.name < b.name ? -1 : a.name > b.name ? 1 : 0))
}

export function slugName(s: string): string {
  let out = (s || '').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '')
  if (out.length > 40) out = out.slice(0, 40).replace(/^-+|-+$/g, '')
  return out
}

const DAYS: Record<string, string> = { sunday: '0', sun: '0', monday: '1', mon: '1', tuesday: '2', tue: '2', tues: '2',
  wednesday: '3', wed: '3', thursday: '4', thu: '4', thur: '4', thurs: '4', friday: '5', fri: '5', saturday: '6', sat: '6' }

const hasDay = (w: string, s: string) => new RegExp('\\b' + w + '\\b').test(s)

/** "every weekday 9am" → "0 9 * * 1-5". Times are UTC: that is the clock the server fires on. Throws on a phrase it cannot read. */
export function parseSchedule(phrase: string): string {
  const s = (phrase || '').trim().toLowerCase()
  if (!s) throw new Error('empty schedule')
  if (s.split(/\s+/).length === 5 && /^[\d*/,\- ]+$/.test(s)) return s.replace(/\s+/g, ' ')
  const m15 = s.match(/every\s+(\d{1,2})\s*min/)
  if (m15) return `*/${m15[1]} * * * *`
  if (s.includes('hour')) return '0 * * * *'
  let mi = '0', h = '9' // a schedule with no time means 9:00
  const c = s.replace(/every|minutes|minute/g, '').match(/\b(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\b/)
  if (c) {
    let hh = Number(c[1]); const mm = c[2] ? Number(c[2]) : 0
    if (c[3] === 'pm' && hh < 12) hh += 12
    if (c[3] === 'am' && hh === 12) hh = 0
    if (hh > 23 || mm > 59) throw new Error(`"${phrase}": that is not a time of day`)
    mi = String(mm); h = String(hh)
  }
  const named = Object.keys(DAYS).some(w => hasDay(w, s))
  if (s.includes('weekday')) return `${mi} ${h} * * 1-5`
  if (s.includes('month')) {
    const d = s.match(/\b(\d{1,2})(?:st|nd|rd|th)\b/)
    return `${mi} ${h} ${d ? d[1] : '1'} * *`
  }
  if ((s.includes('day') && !named) || s.includes('daily')) return `${mi} ${h} * * *`
  for (const [w, n] of Object.entries(DAYS)) if (hasDay(w, s)) return `${mi} ${h} * * ${n}`
  throw new Error(`"${phrase}": say it like "every weekday 9am", "daily at 18:30", "every monday 9:30", "every hour", "every 15 minutes", or "monthly on the 1st"`)
}

function field(f: string, lo: number, hi: number): Set<number> {
  const out = new Set<number>()
  for (const part of f.split(',')) {
    const [range, stepS] = part.split('/')
    const step = stepS ? Number(stepS) : 1
    let a = lo, b = hi
    if (range !== '*') { const [x, y] = range.split('-'); a = Number(x); b = y !== undefined ? Number(y) : (stepS ? hi : a) }
    for (let i = a; i <= b; i += step) out.add(i)
  }
  return out
}

/** The next time (UTC) a 5-field cron fires after `from`; undefined when it cannot tell. */
export function nextRun(cron: string, from: Date = new Date()): Date | undefined {
  const f = cron.trim().split(/\s+/)
  if (f.length !== 5) return undefined
  try {
    const [mi, h, dom, mon, dow] = [field(f[0], 0, 59), field(f[1], 0, 23), field(f[2], 1, 31), field(f[3], 1, 12), field(f[4], 0, 7)]
    if (dow.has(7)) dow.add(0)
    const t = new Date(from.getTime()); t.setUTCSeconds(0, 0); t.setUTCMinutes(t.getUTCMinutes() + 1)
    for (let i = 0; i < 366 * 24 * 60; i++) {
      const domOk = dom.has(t.getUTCDate()), dowOk = dow.has(t.getUTCDay())
      const dayOk = f[2] === '*' || f[4] === '*' ? domOk && dowOk : domOk || dowOk
      if (mi.has(t.getUTCMinutes()) && h.has(t.getUTCHours()) && mon.has(t.getUTCMonth() + 1) && dayOk) return t
      t.setUTCMinutes(t.getUTCMinutes() + 1)
    }
  } catch { /* unreadable */ }
  return undefined
}

/** The "Run it every…" presets. */
export const SCHEDULE_PRESETS: Array<[label: string, phrase: string]> = [
  ['Every weekday at 9am', 'every weekday 9am'],
  ['Every day at 9am', 'daily 9am'],
  ['Every Monday at 9am', 'every monday 9am'],
  ['Every hour', 'every hour'],
]

/** A slug of the first three meaningful words, for a weak-match draft's name. */
export function shortSlug(sentence: string): string {
  return slugName(Array.from(words(sentence)).length ? (sentence.toLowerCase().match(/[a-z0-9]+/g) || [])
    .filter(w => words(w).size).slice(0, 3).join(' ') : sentence)
}
