'use client'

import { base64, unbase64 } from './sealing'
import { session } from './session'

// Pictures are asked for like questions, of a model that draws. Each takes a share of the
// account's day on the network: client.today = { limit, used, left, resets_at }.
const DRAWS = 'catgpt-image'
export const isPicture = model => model === DRAWS

// { id, times, on, left, today }. on: somebody makes them now, left: how many more today
// (null: not known yet). undefined where the network has none.
export function pictures({ market, client } = session.get()) {
  const term = market?.rules?.models?.find(one => one.id === DRAWS)
  if (!term) return undefined
  const { today } = client ?? {}
  return { id: DRAWS, times: term.times, on: (market.serving_models?.[DRAWS] ?? 0) > 0, left: today ? Math.floor(today.left / term.times) : null, today }
}
export const usePictures = () => pictures(session.use())

// Points as people read them, never more than there are
export const points = amount => (Math.floor(amount * 10) / 10).toLocaleString('en')

export function usedUp({ times, today } = pictures() ?? {}) {
  if (!today) return "Today's bandwidth is used up for pictures. Please come back tomorrow."
  const when = new Date(today.resets_at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
  return `A picture takes ${times} points, and you have ${points(today.left)} of today's ${points(today.limit)} left. You get new ones at ${when}. Questions go on as before.`
}

// ---- Kept in this browser, beside the chats. localStorage is too small for them.

const recent = new Map() // still there when the browser keeps nothing
let opened
const open = () => opened ??= new Promise((done, fail) => {
  const asked = indexedDB.open('linkis-pictures', 1)
  asked.onupgradeneeded = () => asked.result.createObjectStore('pictures')
  asked.onsuccess = () => done(asked.result)
  asked.onerror = () => fail(asked.error)
})

async function store(mode, work) {
  const change = (await open()).transaction('pictures', mode)
  const request = work(change.objectStore('pictures'))
  return new Promise((done, fail) => {
    change.oncomplete = () => done(request?.result)
    change.onerror = change.onabort = () => fail(change.error)
  })
}

function put(id, blob) {
  recent.set(id, blob)
  return store('readwrite', all => { all.put(blob, id) }).catch(() => {})
}

// Returns what a message remembers of them
export const keep = (messageId, blobs) => Promise.all(blobs.map(async (blob, place) => {
  const id = `${messageId}:${place}`
  const { width, height } = await createImageBitmap(blob)
  await put(id, blob)
  return { id, width, height }
}))

// The picture that a visitor added to a question, { blob, name, width, height }, to have it changed
export function keepAdded(messageId, { blob, name, width, height }) {
  const id = `${messageId}:0`
  if (blob) void put(id, blob)
  return { id, name, width, height }
}
export const addedTo = async question => question.images && { ...question.images[0], blob: await load(question.images[0].id) }

export const load = async id => recent.get(id) ?? await store('readonly', all => all.get(id)).catch(() => undefined)

export function forget(messages) {
  const ids = messages.flatMap(message => message.images ?? []).map(({ id }) => id)
  if (!ids.length) return
  for (const id of ids) recent.delete(id)
  void store('readwrite', all => { for (const id of ids) all.delete(id) }).catch(() => {})
}

// Pictures travel as data: addresses, both ways
export function fromUrl(url) {
  const comma = url.indexOf(',')
  const type = /^data:(image\/(?:png|jpeg|webp|gif));base64$/.exec(url.slice(0, comma))[1]
  return new Blob([unbase64(url.slice(comma + 1))], { type })
}
export const toUrl = async blob => `data:${blob.type};base64,${base64(new Uint8Array(await blob.arrayBuffer()))}`

// The pictures in a provider's answer
export function drawn(raw) {
  try { return (JSON.parse(raw).choices[0].message.images ?? []).map(one => fromUrl(one.image_url.url)) } catch { return [] }
}
