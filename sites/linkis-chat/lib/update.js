'use client'

import { createStore } from './store'

// A page left open keeps running the version it was opened with. This notices a newer one:
// ready is true once the site's scripts are no longer the ones this page runs.
export const update = createStore({ ready: false })

const TRIED = 'linkis:updated', UNSENT = 'linkis:unsent'
const scripts = page => [...page.querySelectorAll('script[src]')].map(one => one.getAttribute('src')).filter(src => src.startsWith('/_next/static/'))
let looked = Date.now()

export async function lookForUpdate() {
  if (update.get().ready || Date.now() - looked < 60000) return
  looked = Date.now()
  try {
    const answer = await fetch('/', { cache: 'no-cache' })
    if (!answer.ok) return
    const theirs = scripts(new DOMParser().parseFromString(await answer.text(), 'text/html')), ours = new Set(scripts(document))
    // A version this tab has already reloaded for is not new, whatever its scripts look like
    if (theirs.some(src => !ours.has(src)) && sessionStorage.getItem(TRIED) !== theirs.join()) update.set({ ready: theirs.join() })
  } catch { /* offline: look again later */ }
}

// Reloads into the new version. A question given here, { chat, text, kind }, is asked there; see unsentQuestion.
export function reload(question) {
  try {
    sessionStorage.setItem(TRIED, update.get().ready)
    if (question) sessionStorage.setItem(UNSENT, JSON.stringify(question))
  } catch { return false } // no storage: stay, rather than lose the question or reload for ever
  location.reload()
  return true
}

export function unsentQuestion() {
  try {
    const question = JSON.parse(sessionStorage.getItem(UNSENT))
    sessionStorage.removeItem(UNSENT)
    return question
  } catch { return null }
}
