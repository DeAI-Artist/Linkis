'use client'

import { api, patient, problem, sendTx, sleep } from './api'
import { clean } from './clean'
import { chosen, learnName, levelOf } from './models'
import { addQuestion, chatOf, chats, messageOf, patchMessage, restart } from './chats'
import { check, pin, receiptOf, resume, terms } from './dispute'
import { addedTo, drawn, isPicture, keep, keepAdded, pictures, toUrl, usedUp } from './pictures'
import { nameOf, ready, refresh, session, signer } from './session'
import { createStore } from './store'

// Where each unanswered question is: { [messageId]: { stage, since, started, ahead } }
// stage: setup → sending → (queued) → answering
export const live = createStore({})
const stopped = new Set()

// The question that is waiting for the setup, so that it can move to another account
export function unsent() {
  const id = Object.keys(live.get()).find(one => live.get()[one]?.stage === 'setup')
  for (const { messages } of chats.get().list) {
    const place = messages.findIndex(message => message.id === id)
    if (place > 0) return messages[place - 1]
  }
  return null
}

// How long an answer usually takes here, learned from the last ones
const usual = model => isPicture(model) ? 90000 : levelOf(model)?.ms ?? 28000
const pace = model => { try { return Number(localStorage.getItem('linkis:pace:' + model)) || usual(model) } catch { return usual(model) } }
const learn = (model, ms) => { try { localStorage.setItem('linkis:pace:' + model, String(Math.round(pace(model) * 0.6 + Math.min(ms, 600000) * 0.4))) } catch { /* no storage */ } }

export function plan({ stage, ahead = 0, model = '' }) {
  const serving = Math.max(session.get().market?.serving?.chat ?? 1, 1)
  const steps = [{ key: 'sending', ms: 4000 }, { key: 'answering', ms: pace(model) }]
  if (stage === 'queued') steps.splice(1, 0, { key: 'queued', ms: Math.ceil((ahead + 1) / serving) * usual('-medium') })
  return { steps, index: Math.max(steps.findIndex(step => step.key === stage), 0) }
}

// picture: the one to change, { blob, name, width, height }, with kind 'image'
export function ask(chatId, text, kind, picture) {
  const { questionId, ...place } = addQuestion(chatId, text, kind)
  if (picture) patchMessage(place.chatId, questionId, { images: [keepAdded(questionId, picture)] })
  void run(place)
}
// The rest of an answer that ended early
export const goOn = chatId => ask(chatId, 'Go on exactly where your last answer stopped, in the same language.')

// A picture that is there stays: the next one comes under it.
export async function again(chatId, messageId, text) {
  const { messages } = chatOf(chatId), place = messages.findIndex(message => message.id === messageId)
  if (messages[place].images) ask(chatId, text ?? messages[place - 1].text, 'image', await addedTo(messages[place - 1]))
  else void run(restart(chatId, messageId, text))
}
export const stop = messageId => { stopped.add(messageId); live.set({ [messageId]: undefined }) }

// The chain has no memory of a conversation: each question carries what was said before it.
// Characters in all of that. The gateway of the provider takes 100,000 and adds words of its own.
const WHOLE = 95000
// In one question with its files, which leaves place for the notes below, and in one file
export const ROOM = WHOLE - 1000
export const FILE = 90000
// Documents, and pictures to change. While this is false only text files can be added.
export const ATTACHMENTS = true
export const tooLong = text => text.length > ROOM && `This is too long by ${(text.length - ROOM).toLocaleString('en')} characters.`
// ChatGPT answers some questions with maps and cards of its own page, which never reach us.
const PLAIN = '\n\n(Write names, addresses and other facts out as text in Markdown. Maps, cards and other widgets cannot be shown here.'
  // Without this it leaves out the name of a file, or gives the file and says that it cannot give files.
  + ' If I ask for a file, begin its code block with the file name, as in ```csv title="name.xlsx", ```markdown title="name.docx", ```markdown title="name.pdf", ```markdown title="name.pptx" or ```python title="name.py".'
  + ' This page makes a real Excel, Word, PDF or PowerPoint file of it, whatever else you were told, and shows a Download button, so give the kind I ask for and do not say that you cannot provide files.'
  + ' In a PowerPoint file, put --- between slides, begin each with # and its title, and write short points.'
  // public/lab/index.html runs it
  + ' For a file that is not text, or needs charts, pictures or sound (png, gif, zip, wav, epub, xlsx with charts and so on), write a complete Python script that saves it under exactly that name in the current folder, in a block that begins with ```python title="name.png": this page runs it when I press Download and gives me the file, so speak of the file, not of a script.'
  + ' It has numpy, pandas, matplotlib, pillow, scipy, openpyxl, python-docx, python-pptx and reportlab, but no internet and no other files.)'
const NO_PICTURES = '\n\n(If I ask you to draw, make or change a picture that is not a chart, do not try. Tell me in my language to press the Image button next to the message box, and to describe the picture there.' + (ATTACHMENTS ? ' A photo to change can be added there too.)' : ')')
function compose(chat, messageId) {
  const place = chat.messages.findIndex(message => message.id === messageId)
  const note = pictures()?.on ? PLAIN + NO_PICTURES : PLAIN
  const question = chat.messages[place - 1].text
  const said = []
  let room = WHOLE - question.length - note.length - 100
  for (const message of chat.messages.slice(0, place - 1).reverse()) {
    const text = !message.images ? message.text : message.role === 'user' ? `(about a picture I added) ${message.text}` : '(a picture, made as asked)'
    if (!text || (message.role === 'assistant' && message.state !== 'done')) continue
    const line = `${message.role === 'user' ? 'User' : 'Assistant'}: ${text}`
    if ((room -= line.length + 2) < 0) break
    said.unshift(line)
  }
  return said.length ? `Our conversation so far:\n\n${said.join('\n\n')}\n\nReply to my next message, in its language:\n\n${question}${note}` : question + note
}

// What a picture is made from: its own description and nothing else, or the picture to change and how
async function described(question) {
  const picture = await addedTo(question)
  if (!picture) return question.text
  if (!picture.blob) throw problem('gone', '')
  const { asChange } = await import('./files/read-picture')
  return asChange({ name: picture.name, url: await toUrl(picture.blob) }, question.text)
}

async function run({ chatId, messageId }) {
  const alone = navigator.locks
    ? work => navigator.locks.request('linkis-ask-' + messageId, { ifAvailable: true }, lock => lock && work())
    : work => work()
  await alone(() => follow(chatId, messageId))
}

async function follow(chatId, messageId) {
  const { address } = session.get()
  const started = Date.now()
  const here = () => session.get().address === address && Boolean(messageOf(chatId, messageId))
  const stage = (name, more) => live.set(now => ({
    [messageId]: { ...now[messageId], started, stage: name, ...more, ...(now[messageId]?.stage !== name && { since: Date.now() }) },
  }))
  const checkStop = () => {
    if (stopped.has(messageId)) throw problem('stopped', '')
    if (!here()) throw problem('left', '')
  }
  try {
    let { job, input, salt, model, kind } = messageOf(chatId, messageId)
    const { messages } = chatOf(chatId), question = messages[messages.findIndex(message => message.id === messageId) - 1]
    if (job) input ??= await described(question)
    if (!job) {
      stage(session.get().client?.units && !session.get().setup ? 'sending' : 'setup')
      await ready()
      checkStop()
      stage('sending')
      const client = await patient(refresh)
      if (client.suspended_until) throw problem('paused', '', { until: client.suspended_until })
      input = kind === 'image' ? await described(question) : compose(chatOf(chatId), messageId)
      model = kind === 'image' ? pictures()?.id : chosen()?.id ?? ''
      if (model === undefined) throw problem('refused', 'no provider can take this')
      stage('sending', { model })
      const pinned = await pin(input)
      salt = pinned.salt
      job = await place({ service: 'chat', input_hash: pinned.input_hash, input_bytes: pinned.input_bytes, model }, checkStop)
      // A picture is too large to be noted here a second time, see `described`.
      patchMessage(chatId, messageId, { job, input: question.images ? undefined : input, salt, model })
    }
    stage('sending', { model })
    const { text, cut, raw, bytes, receipt, provider, answering, by } = await collect(job, { input, salt }, stage, checkStop)
    checkStop()
    if (answering > 3000) learn(model, answering)
    learnName(model, by)
    void charged(chatId, messageId, job, kind !== 'image' && { input, salt, bytes, receipt })
    const blobs = kind === 'image' ? drawn(raw) : []
    if (kind === 'image' && !blobs.length) throw problem('unanswered', '')
    const images = blobs.length ? await keep(messageId, blobs) : undefined
    patchMessage(chatId, messageId, { state: 'done', text: images ? '' : text, cut: !images && cut, images, by, provider, took: Date.now() - started, input: undefined, salt: undefined })
  } catch (error) {
    if (!here()) return // signed out or deleted: nothing left to write to
    if (error.code === 'stopped') patchMessage(chatId, messageId, { state: 'stopped' })
    else {
      await refresh().catch(() => {}) // the words below say how the account stands now
      patchMessage(chatId, messageId, { state: 'failed', error: explain(error, messageOf(chatId, messageId).model), input: undefined, salt: undefined,
        ...(error.code === 'missing' ? { provider: error.provider, dispute: { ground: 'delivery', state: 'found', until: error.until } } : { job: undefined }) })
    }
  } finally {
    stopped.delete(messageId)
    live.set({ [messageId]: undefined })
  }
}

// What an answer took of the day. The provider reports its tokens to the network just after it.
async function charged(chatId, messageId, id, texts) {
  try {
    for (let tries = 15; tries--; await sleep(1000)) {
      const { job, points } = await api('/job?id=' + id)
      if (job.status !== 'COMPLETED') continue
      if (points && messageOf(chatId, messageId)) patchMessage(chatId, messageId, { points, usage: job.usage })
      if (texts && messageOf(chatId, messageId)) await check(chatId, messageId, job, texts)
      break
    }
    await refresh()
  } catch { /* the answer is there all the same */ }
}

// Puts the request on the chain. A provider that starts again is away for some seconds, and the
// chain takes no request that nobody could answer: then this waits for one and sends it again.
async function place(body, checkStop) {
  for (let tries = 3, until = Date.now() + 90000; ;) {
    try {
      return await sendTx(signer(), 'REQUEST_SERVICE', body)
    } catch (error) {
      if (error.code !== 'rejected' || !--tries) throw error
      for (let there = 0; !there;) {
        if (Date.now() > until) throw error
        await sleep(3000)
        checkStop()
        const { serving, serving_models: models } = await patient(() => api('/market'))
        there = models?.[body.model] ?? serving.chat
      }
    }
  }
}

// Waits for a provider, hands it the question and brings back the answer
async function collect(id, { input, salt }, stage, checkStop) {
  let waiting = 0, missing = 0
  for (;;) {
    checkStop()
    const { job, endpoint, ahead } = await patient(() => api('/job?id=' + id))
    if (job.blocked) throw problem('content', '')
    if (job.status === 'FAILED') throw problem(job.tried?.length ? 'unanswered' : 'full', '')
    if (job.status === 'QUEUED') {
      // Every question waits one block while the network draws its provider; only longer is a line.
      waiting ||= Date.now()
      const inLine = ahead > 0 || Date.now() - waiting > 5000
      if (inLine) stage('queued', { ahead })
      await sleep(inLine ? 1000 : 400)
      continue
    }
    waiting = 0
    stage('answering', { provider: nameOf(job.provider) })
    const since = Date.now()
    const response = await fetch(endpoint, {
      // Without a content type: with one, the browser first asks whether it may, all the way to the provider.
      method: 'POST', body: JSON.stringify({ request: id, salt, input }), signal: AbortSignal.timeout(150000),
    }).catch(() => null)
    if (response?.ok) {
      // Read as bytes: they are what the chain has the hash of.
      const bytes = await response.arrayBuffer().then(all => new Uint8Array(all)).catch(() => null)
      const raw = bytes && new TextDecoder().decode(bytes)
      if (bytes) return { ...spoken(raw), raw, bytes, receipt: receiptOf(response), provider: nameOf(job.provider), answering: Date.now() - since }
    }
    if (response?.status === 403) {
      const said = await response.json().catch(() => ({}))
      if (said.code === 'network_suspended') throw problem('paused', '', { until: said.suspended_until })
    }
    if (job.status === 'COMPLETED') {
      // Done as far as the chain knows, and not here. A provider that takes salts keeps its answers.
      const now = terms(), until = job.finished_at + now?.window_millis
      if (!now?.receipts || !salt || !job.service_key || !job.usage || Date.now() > until) throw problem('expired', '')
      missing ||= Date.now()
      if (Date.now() - missing > 60000) throw problem('missing', '', { until, provider: nameOf(job.provider) })
    }
    await sleep(2000)
  }
}

function spoken(raw) {
  try {
    const { choices, system_fingerprint: by } = JSON.parse(raw)
    const { finish_reason: end, message: { content } } = choices[0]
    // "length": it ran out of time or room, so this is only the beginning of the answer
    return { text: clean(typeof content === 'string' ? content : content.map(part => part.text ?? '').join('')), cut: end === 'length' || undefined, by: by ?? undefined }
  } catch { return { text: clean(raw) } }
}

function explain(error, model) {
  const said = error.message ?? ''
  const blocked = session.get().client?.blocked ?? 1
  switch (error.code) {
    case 'content': return `This ${isPicture(model) ? 'description' : 'question'} did not pass the content check (${blocked} of 3 in 24 hours). At 3, the account is paused for 3 days.`
    case 'paused': return `Too many questions did not pass the content check. You can ask again on ${new Date(error.until).toLocaleString()}.`
    case 'unanswered': if (isPicture(model)) return 'No picture came back. It took nothing from your day. Please try again, or describe it in other words.'
      return levelOf(model)?.level === 'high'
      ? 'The provider could not finish this answer. ChatGPT limits how often High can be used, so please try again with Medium.'
      : 'The provider could not finish this answer. Please try again.'
    case 'full': return 'The line was too long: 10 minutes passed without a free provider. Please try again later.'
    case 'gone': return 'The picture you added is no longer kept in this browser. Please add it again.'
    case 'expired': return 'This answer is no longer available. Please ask again.'
    case 'missing': return 'The provider reported this answer to the network, but it never arrived here.'
    case 'unreachable': case 'slow': case 'rejected': return said
  }
  if (/is suspended until/.test(said)) return 'This account is paused after too many questions that did not pass the content check.'
  if (/finish first/.test(said)) return 'You already have 5 questions in progress. Wait for one to finish, then try again.'
  if (/of the day's \S+ left/.test(said)) return usedUp()
  const needs = /units of bandwidth, and \S+ needs (\d+)/.exec(said)?.[1]
  if (needs) return `This model needs ${needs * 10} LINKIS staked. Please ask again with Medium, or stake more on linkis.site.`
  const quota = /has used \d+ of the (\d+) requests/.exec(said)?.[1]
  if (quota) return `You have used all ${quota} High questions your stake gives you today. Please ask again with Medium. With more LINKIS staked you have more.`
  if (/no provider can take/.test(said)) return 'No provider is online right now. Please try again in a few minutes.'
  if (/has no bandwidth/.test(said)) return 'This account has no LINKIS staked, so it cannot ask questions.'
  return 'This question could not be sent. Please try again.'
}

// After a reload: pick up what was on its way. Another tab that still works on it keeps it.
export function pickUp() {
  resume()
  for (const chat of chats.get().list)
    for (const message of chat.messages) {
      if (message.state !== 'waiting' || live.get()[message.id]) continue
      if (Date.now() - message.at < 20 * 60000) void run({ chatId: chat.id, messageId: message.id })
      else patchMessage(chat.id, message.id, { state: 'failed', error: 'The page was closed before the answer arrived. Please ask again.', job: undefined, input: undefined })
    }
}

// A score from 1 to 5, once per answer, recorded on the network
export async function rate(chatId, messageId, score) {
  const { job } = messageOf(chatId, messageId)
  for (const until = Date.now() + 60000; ;) {
    const { job: now } = await patient(() => api('/job?id=' + job))
    if (now.status === 'COMPLETED') break
    if (Date.now() > until) throw problem('slow', 'The network has not confirmed this answer yet. Please try again in a minute.')
    await sleep(1000)
  }
  await sendTx(signer(), 'REVIEW_SERVICE', { request: job, score }).catch(error => {
    if (!/has been reviewed/.test(error.message)) throw problem('rate', 'Your rating could not be saved. Please try again.')
  })
  patchMessage(chatId, messageId, { score })
}
