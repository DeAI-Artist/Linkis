'use client'

import { session } from './session'
import { createStore } from './store'

// Which models there are, and how much bandwidth each takes, are rules of the network
// (market.rules.models). Here are only the words for them. A model that has none is not shown.
// catgpt-browser is whatever ChatGPT offers as its newest; what that is called shows in its answers.
const FAMILIES = [['catgpt-browser'], ['gpt-6', 'GPT-6']]
const LEVELS = [
  { level: 'instant', name: 'Instant', what: 'Quick answers', ms: 28000 },
  { level: 'medium', name: 'Medium', what: 'Thinks first. Right for most questions', ms: 45000, recommended: true },
  { level: 'high', name: 'High', what: 'For hard problems. Can take minutes', ms: 150000 },
]
const DEFAULT = 'catgpt-browser-medium'

// The large models people know, in the order of the menu. One is on its way until it has `on`:
// its models then also go into FAMILIES above.
export const BRANDS = [
  { name: 'GPT', maker: 'OpenAI', on: true },
  { name: 'Claude', maker: 'Anthropic' },
  { name: 'Gemini', maker: 'Google' },
]

const kept = key => { try { return localStorage.getItem(key) } catch { return null } }
const keep = (key, value) => { try { localStorage.setItem(key, value) } catch { /* no storage */ } }
const picked = createStore({ id: DEFAULT, newest: 'GPT-6.2' })
if (typeof window !== 'undefined') picked.set(({ id, newest }) => ({ id: kept('linkis:model') ?? id, newest: kept('linkis:newest') ?? newest }))

const UNIT = 10 // LINKIS staked for one unit of bandwidth

// [{ family, models: [{ id, name, what, times, ms, on, stake, quota, locked, recommended }] }]
// on: somebody serves it now, stake: LINKIS it takes, locked: this account may not ask for it now
// quota: { each, limit, left, resetsAt }, for a model that every 10 LINKIS staked are good for only
// so many times a day. The last three are there once somebody is signed in.
export function modelList({ market, client }) {
  const rules = Object.fromEntries((market?.rules?.models ?? []).map(one => [one.id, one]))
  return FAMILIES.map(([prefix, family = `${picked.get().newest} · newest`]) => ({
    family,
    models: LEVELS.filter(({ level }) => rules[`${prefix}-${level}`]).map(({ recommended, ...one }) => {
      const id = `${prefix}-${one.level}`, { times, min_units: least = 0, quota: held } = rules[id]
      const today = held && client?.quotas?.find(({ id }) => id === held.id)
      const quota = held && { each: held.per_unit, ...(today && { limit: today.limit, left: today.left, resetsAt: today.resets_at }) }
      return { ...one, id, family, times, on: (market.serving_models?.[id] ?? 0) > 0, stake: least * UNIT, quota, locked: Boolean(client) && (client.units < least || quota?.left === 0), recommended: recommended && id === DEFAULT }
    }),
  })).filter(({ models }) => models.length)
}

const find = (now, id) => modelList(now).flatMap(({ models }) => models).find(one => one.id === id)
// The one picked, or the default when nobody serves that or the account may not use it; undefined where the network has no models to pick from
export function chosen(now = session.get(), id = picked.get().id) {
  const wanted = find(now, id)
  return wanted?.on && !wanted.locked ? wanted : find(now, DEFAULT) ?? wanted
}
export const useChosen = () => { const { id } = picked.use(), now = session.use(); return chosen(now, id) }

export function choose(id) {
  picked.set({ id })
  keep('linkis:model', id)
}

export const levelOf = id => LEVELS.find(({ level }) => id?.endsWith('-' + level))

// ChatGPT's own name for what answered, such as gpt-6-2-thinking, as people know it
export function modelName(slug) {
  const [, major, minor] = /^gpt-(\d+)(?:[-.](\d+))?(?![\d])/.exec(slug ?? '') ?? []
  return major ? `GPT-${major}${minor ? '.' + minor : ''}` : ''
}

// An answer from the newest model says what that is called now
export function learnName(id, slug) {
  const newest = modelName(slug)
  if (!newest || !id?.startsWith('catgpt-browser')) return
  picked.set({ newest })
  keep('linkis:newest', newest)
}
