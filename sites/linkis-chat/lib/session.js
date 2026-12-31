'use client'

import { api, claim, client as readClient, faucetState, mined, patient, problem, sleep } from './api'
import { closeChats, openChats } from './chats'
import { createStore } from './store'

// status: loading → out ⇄ in
// client: the account as linkis-3 sees it; units > 0 means it may ask
// setup:  the one-time setup while it runs: { step, since, started, error }
export const session = createStore({ status: 'loading', address: '', client: null, setup: null, market: null, provider: 'Linkis', names: {}, endpoints: [] })

let wallet = null
export const signer = () => wallet

// What the one-time setup does, and how long each part usually takes
export const SETUP = [
  { key: 'account', ms: 1000 },
  { key: 'tokens', ms: 5000 },
  { key: 'stake', ms: 14000 },
  { key: 'confirm', ms: 32000 },
]

const passwords = () => import('./linkis-password')
const startKey = address => 'linkis:setup:' + address
const kept = key => { try { return localStorage.getItem(key) } catch { return null } }
const keep = (key, value) => { try { value === null ? localStorage.removeItem(key) : localStorage.setItem(key, value) } catch { /* private window */ } }

// Page load: signed in before, in this browser?
export async function resume() {
  const found = await passwords().then(p => p.remembered()).catch(() => null)
  if (session.get().status !== 'loading') return
  if (found) enter(found)
  else session.set({ status: 'out' })
}

// Password → wallet. isNew: nobody has used this password yet (also what a typo looks like).
export async function openPassword(password, onProgress) {
  const { passwordWallet } = await passwords()
  const opened = await passwordWallet(password, onProgress)
  const { units, nonce } = await readClient(opened.address)
  if (units || nonce) return { wallet: opened, isNew: false }
  const { granted, pending, staked } = await faucetState(opened.address)
  return { wallet: opened, isNew: !granted && !pending && (!staked || staked === '0') }
}

export async function signIn(opened) {
  const { remember } = await passwords()
  await remember(opened).catch(() => {}) // without it, a reload asks for the password again
  enter(opened)
}

function enter(opened) {
  wallet = opened
  const address = opened.address.toLowerCase()
  openChats(address)
  session.set({ status: 'in', address, client: null, setup: null })
  void begin()
}

export async function signOut() {
  await passwords().then(p => p.signOut()).catch(() => {})
  wallet = null
  closeChats()
  session.set({ status: 'out', address: '', client: null, setup: null })
}

export async function refresh() {
  const { address } = session.get()
  if (!address) return null
  const client = await readClient(address)
  if (session.get().address === address) session.set({ client })
  return client
}

// Brings the signed-in account to where it can ask: nothing to do for a known one, the setup for a new one
export async function begin() {
  const { address } = session.get()
  const mine = () => session.get().address === address
  const setup = patch => { if (mine()) session.set(now => ({ setup: patch && { ...now.setup, ...patch } })) }
  try {
    if ((await patient(refresh))?.units || !mine()) return setup(null)

    const started = Number(kept(startKey(address))) || Date.now()
    keep(startKey(address), String(started))
    setup({ step: 1, since: Date.now(), started, error: null })

    let grant = await patient(() => faucetState(address))
    if (!grant.granted && !grant.pending) {
      grant = await claim(address).catch(async error => {
        if (error.status !== 409) throw error
        const now = await faucetState(address) // another tab has just asked for it
        if (now.pending) return now
        throw error
      })
    }
    setup({ step: 2, since: Date.now() })
    for (let units = 0; mine() && !units;) {
      const { step } = session.get().setup
      if (step === 2 && (!grant.tx || await mined(grant.tx).catch(() => false))) setup({ step: 3, since: Date.now() })
      units = (await readClient(address).catch(() => null))?.units
      if (!units) await sleep(1500)
    }
    if (!mine()) return
    setup({ step: 4, since: Date.now(), took: Date.now() - started })
    keep(startKey(address), null)
    await sleep(900) // long enough to see it finish
    await patient(refresh)
    setup(null)
  } catch (error) {
    keep(startKey(address), null)
    setup({ step: session.get().setup?.step ?? 1, error: explainClaim(error) })
  }
}

function explainClaim(error) {
  switch (error.status) {
    case 403: return { code: 'network', boundTo: error.boundTo }
    case 409: return { code: 'used' }
    case 429: return { code: 'later', text: "Today's free accounts have all been given out. Please come back tomorrow." }
    case 503: return { code: 'retry', text: 'Test LINKIS cannot be sent right now. Please try again in a few minutes.' }
    default: return { code: 'retry', text: error.code === 'unreachable' ? error.message : 'The setup did not go through. Please try again.' }
  }
}

// Waits until the account may ask
export const ready = () => new Promise((done, fail) => {
  const { address } = session.get()
  const check = () => {
    const now = session.get()
    if (now.address !== address) fail(problem('left', 'You signed out before this was sent.'))
    else if (now.client?.units && !now.setup) done()
    else return
    leave()
  }
  const leave = session.subscribe(check)
  check()
})

// Who is serving, for the header
export async function watchMarket() {
  const [market, listed] = await Promise.all([api('/market'), api('/providers?service=chat')]).catch(() => [])
  if (!market) return session.set({ market: false })
  const list = Array.isArray(listed) ? listed : listed.providers ?? []
  const names = Object.fromEntries(list.filter(one => one.profile?.name).map(one => [one.id, one.profile.name]))
  const serving = list.filter(one => one.status === 'SERVING')
  session.set({ market, names, endpoints: serving.map(one => one.profile?.endpoint).filter(Boolean), provider: serving.length > 1 ? `${serving.length} providers` : names[serving[0]?.id] ?? 'Linkis' })
}

// What a provider calls itself. The network draws one at random for each question.
export const nameOf = id => session.get().names[id] ?? id
