'use client'

import { api, patient, problem, sendTx, sha256, sleep } from './api'
import { chats, messageOf, patchMessage } from './chats'
import { clean } from './clean'
import { base64, digest, hex, keyPair, open, seal, unbase64 } from './sealing'
import { session, signer } from './session'

// Holding a provider to what it reports. The text of a question and its answer
// are pinned by hashes on the chain, so this page counts their tokens itself and
// only says something when the provider reported more than there are. Then the
// owner of the question can challenge it: the seats of the network are sent both
// texts, sealed so that only they can read them, count for themselves and vote.
//
// message.dispute = { ground, state, said, real, until, reward }
//   ground: 'count' | 'receipt' | 'delivery'
//   state:  'found' → 'sending' → 'open' → what the network decided
// message.proof = { salt, input, raw, receipt }, kept only while it is needed

const CHAIN = 'linkis-3'
const encoder = new TextEncoder(), decoder = new TextDecoder()

export const terms = () => session.get().market?.rules?.challenges ?? null

// Whether a provider's program knows salts. One from before them, which would
// refuse a salted question, does not see what is wrong with this one.
const known = new Map() // endpoint → { until, salts }
async function knowsSalts(endpoint) {
  const now = known.get(endpoint)
  if (now?.until > Date.now()) return now.salts
  const said = await fetch(endpoint, {
    method: 'POST', // without a content type, see `collect`
    body: JSON.stringify({ request: '0x' + '0'.repeat(64), salt: '?', input: '' }), signal: AbortSignal.timeout(5000),
  }).then(response => response.json()).catch(() => null)
  const salts = /\bsalt\b/.test(said?.error)
  if (said) known.set(endpoint, { until: Date.now() + 300000, salts })
  return salts
}

// What a question is signed with. A salt keeps others from finding out a short
// question by trying. Who will answer is drawn later, so all have to know them.
export async function pin(input) {
  const { endpoints } = session.get()
  const salted = terms()?.receipts && endpoints.length > 0 && (await Promise.all(endpoints.map(knowsSalts))).every(Boolean)
  const salt = salted ? hex(crypto.getRandomValues(new Uint8Array(32))) : undefined
  return { salt, input_hash: await sha256(salt ? salt + '\n' + input : input), input_bytes: encoder.encode(input).length }
}

export function receiptOf(response) {
  try { return JSON.parse(decoder.decode(unbase64(response.headers.get('x-linkis-receipt')))) } catch { return undefined }
}

const amounts = usage => ({ input: usage?.input_tokens ?? 0, output: usage?.output_tokens ?? 0 })

// Compares what a provider told the chain with what arrived here
export async function check(chatId, messageId, job, { input, salt, bytes, receipt }) {
  const rules = session.get().market?.rules, now = terms()
  const priced = (rules?.models?.find(model => model.id === job.model) ?? rules?.services?.find(one => one.id === 'chat'))?.tokens
  if (!now || !priced || !job.service_key || !job.usage) return
  const price = ({ input: read, output: written }) => Math.min(read, priced.max_input ?? 0) * (priced.input ?? 0) + Math.min(written, priced.max_output ?? 0) * (priced.output ?? 0)
  const said = amounts(job.usage), until = job.finished_at + now.window_millis
  const found = (ground, real) => patchMessage(chatId, messageId, {
    dispute: { ground, state: 'found', said, real, until }, proof: { salt, input, raw: base64(bytes), receipt },
  })
  const arrived = '0x' + hex(await digest(bytes))
  if (receipt && now.receipts) {
    if (receipt.result_hash !== job.result_hash) return found(receipt.result_hash === arrived ? 'receipt' : 'delivery')
    if (price(said) > price({ ...amounts(receipt.usage), input: Math.min(amounts(receipt.usage).input, job.input_bytes || Infinity) })) return found('receipt', amounts(receipt.usage))
  }
  if (arrived !== job.result_hash) return salt ? found('delivery') : undefined // who takes salts keeps answers too

  const { count, load } = await import('./tokens')
  const ranks = await load()
  const content = JSON.parse(decoder.decode(bytes))?.choices?.[0]?.message?.content ?? ''
  if (typeof content !== 'string') return
  const real = { input: count(ranks, input), output: count(ranks, content) }
  const over = (reported, counted) => reported > counted + Math.max(now.tolerance_tokens ?? 0, Math.floor(counted * (now.tolerance_percent ?? 0) / 100))
  if (price(said) > price(real) && (over(said.input, real.input) || over(said.output, real.output))) found('count', real)
}

const change = (chatId, messageId, patch) => {
  const message = messageOf(chatId, messageId)
  if (message?.dispute) patchMessage(chatId, messageId, { dispute: { ...message.dispute, ...patch } })
}

export async function challenge(chatId, messageId) {
  const { job, dispute, proof } = messageOf(chatId, messageId)
  change(chatId, messageId, { state: 'sending', error: undefined })
  try {
    await sendTx(signer(), 'CHALLENGE_SERVICE', { request: job, ground: dispute.ground, ...(dispute.ground === 'receipt' && { receipt: proof.receipt }) })
  } catch (error) {
    if (!/has been challenged/.test(error.message)) return change(chatId, messageId, { state: 'found', error: refusal(error) })
  }
  change(chatId, messageId, { state: 'open' })
  await follow(chatId, messageId)
}

function refusal(error) {
  if (/too long ago/.test(error.message)) return 'The time to challenge this answer is over.'
  if (/has to be decided first/.test(error.message)) return 'You have another challenge open. It has to be decided first.'
  if (/nothing staked/.test(error.message)) return 'This account has nothing staked to put down as a deposit.'
  if (error.code === 'refused' || error.code === 'rejected') return 'The network did not take this challenge.'
  return error.message
}

// Sees an open challenge through to what the network decides. A page that is
// closed in the meantime goes on when it is opened again.
const followed = new Set()
export async function follow(chatId, messageId) {
  if (followed.has(messageId)) return
  followed.add(messageId)
  try {
    for (let shown = 0; ; await sleep(messageOf(chatId, messageId)?.dispute?.ground === 'delivery' ? 10000 : 2000)) {
      const message = messageOf(chatId, messageId)
      if (message?.dispute?.state !== 'open') return
      const { challenge: now, penalty, points, job } = await patient(() => api('/job?id=' + message.job))
      if (!now) continue
      if (now.status !== 'OPEN') {
        patchMessage(chatId, messageId, { points: points ?? 0, usage: job.usage }) // put right by the network
        return await decided(chatId, messageId, now, penalty)
      }
      if (message.dispute.ground === 'count' && Date.now() - shown > 30000) {
        if (await show(message).catch(() => 0)) shown = Date.now()
      }
    }
  } finally { followed.delete(messageId) }
}

async function decided(chatId, messageId, now, penalty) {
  const whole = penalty && BigInt(penalty.amount)
  const reward = whole && penalty.kind === 'bond' && whole < 10n ** 30n ? Number(whole * BigInt(penalty.reward_percent) / 100n / 10n ** 15n) / 1000 : undefined
  change(chatId, messageId, { state: now.status, reward, ...(now.counted && { real: amounts(now.counted) }) })
  if (now.ground === 'delivery' && now.counted) {
    const { text, by } = await fetchAnswer(messageOf(chatId, messageId).job)
    patchMessage(chatId, messageId, { state: 'done', text, by, error: undefined })
  }
  patchMessage(chatId, messageId, { proof: undefined })
}

// Sends both texts to every seat that answers. Returns how many took them; one
// is enough, as they pass them on among themselves.
async function show({ job, proof }) {
  const { keys } = await api('/challenge/keys')
  const texts = { request: job, input: proof.input, result: proof.raw, ...(proof.salt && { salt: proof.salt }) }
  const took = await Promise.all(keys.map(async key => {
    try {
      await api('/challenge/sealed', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(await seal(CHAIN, texts, key)) })
      return 1
    } catch { return 0 }
  }))
  return took.reduce((sum, one) => sum + one, 0)
}

// An answer that never arrived, from the seats it was shown to
async function fetchAnswer(request) {
  const own = await keyPair()
  const signature = await signer().signMessage(`linkis challenged answer\n${CHAIN}\n${request}\n${hex(own.public)}`)
  const sealed = await patient(() => api('/challenge/answer', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ request, key: base64(own.public), signature }) }))
  const { choices, system_fingerprint: by } = JSON.parse(decoder.decode(await open(sealed, own)))
  return { text: clean(choices[0].message.content ?? ''), by: by ?? undefined }
}

// After a reload: goes on with the challenges that were open
export function resume() {
  for (const chat of chats.get().list)
    for (const { id, dispute } of chat.messages)
      if (dispute?.state === 'open') void follow(chat.id, id).catch(() => {})
      else if (dispute?.state === 'sending') change(chat.id, id, { state: 'found' })
}
