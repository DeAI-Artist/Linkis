#!/usr/bin/env node
// An OpenAI-compatible API on this computer that asks the Linkis network.
//
// Each question is signed here with your own key, put on the chain as a hash, given by the
// chain to a provider drawn at random, and sent to that provider directly. No website takes
// part, and the key never leaves this program: it is not written down anywhere either.
//
//   node linkis-api.mjs            asks for the private key or the password
//   LINKIS_KEY=… or LINKIS_PASSWORD=… node linkis-api.mjs
//   LINKIS_PORT=8377               where it listens, on this computer only
//   LINKIS_NODES=url,url           other nodes of the chain to ask

import { createServer } from 'node:http'
import { createHash, createHmac, randomBytes, scryptSync, timingSafeEqual } from 'node:crypto'
import { Wallet } from 'ethers'
import { clean } from './clean.mjs'

const NODES = (process.env.LINKIS_NODES
  ?? 'https://chat.linkis.world/node,http://54.252.221.115:26701,http://16.176.72.41:26701,http://15.134.54.17:26701').split(',')
const CHAIN = 'linkis-3'
const PORT = Number(process.env.LINKIS_PORT ?? 8377)
const USUAL = 'catgpt-browser-medium'
const LONGEST = 95000 // characters a provider takes in one question
const AT_ONCE = 5 // requests the chain lets one account have open

const sleep = ms => new Promise(done => setTimeout(done, ms))
const sha256 = data => createHash('sha256').update(data).digest('hex')
const problem = (status, code, message) => Object.assign(new Error(message), { status, code })

// ---- The chain ----

// Asks one node after the other until one answers.
async function api(path, init) {
  for (const node of NODES) {
    let response, value
    try {
      response = await fetch(node + path, { ...init, signal: AbortSignal.timeout(15000) })
      value = await response.json()
    } catch { continue }
    if (response.ok) return value
    if (response.status < 500 && response.status !== 429) throw Object.assign(new Error(value.error), { refused: response.status })
  }
  throw problem(503, 'network_unreachable', 'No Linkis node can be reached right now.')
}

// Repeats a read through short connection losses, for up to a minute.
async function patient(path) {
  for (const until = Date.now() + 60000; ; await sleep(2000)) {
    try { return await api(path) } catch (error) { if (error.refused || Date.now() > until) throw error }
  }
}

// What the chain signs and hashes: JSON with sorted keys and no spaces.
const canonical = value => value && typeof value === 'object'
  ? '{' + Object.keys(value).sort().map(key => JSON.stringify(key) + ':' + canonical(value[key])).join(',') + '}'
  : JSON.stringify(value)

// One transaction at a time: each needs the nonce after the last.
let last = Promise.resolve()
const send = (wallet, kind, body) => {
  const mine = last.then(() => sendNow(wallet, kind, body))
  last = mine.catch(() => {})
  return mine
}

// Signs, sends, and waits until it is in a block. Returns its hash and whether the chain took it.
async function sendNow(wallet, kind, body) {
  const address = wallet.address.toLowerCase(), from = 'evm:' + address
  for (let tries = 3; tries--;) {
    const { nonce } = await patient('/client?address=' + address)
    const signature = await wallet.signMessage(canonical({ body, chain_id: CHAIN, from, kind, nonce }))
    const tx = { kind, from, nonce, body, signature }, hash = '0x' + sha256(canonical(tx))
    let sent = false, spent = 0
    for (const until = Date.now() + 60000; Date.now() < until; await sleep(500)) {
      if (!sent) {
        try {
          await api('/tx', { method: 'POST', body: JSON.stringify(tx) })
          sent = true
        } catch (error) {
          // It arrived although the answer was lost, or linkis.chat sent something at the same
          // moment. Which of the two, the result says.
          if (error.refused && !/is spent/.test(error.message)) throw error
          if (error.refused) spent ||= Date.now()
        }
      }
      const done = await patient('/result?hash=' + hash).catch(error => { if (error.refused !== 404) throw error })
      if (done) return { hash, ok: Boolean(done.ok) }
      if (spent && Date.now() - spent > 8000) break
    }
    if (!spent) break
  }
  throw problem(504, 'not_confirmed', 'The network did not confirm this within a minute.')
}

const market = () => patient('/market')
const chatModels = ({ rules, serving_models: serving }) => rules.models.filter(model => model.service === 'chat' && model.tokens && serving[model.id])

// What keeps an account from a model, by the network's rules and the account's day as the chain
// has them now. No limit is written down here, so when the seats vote others nothing changes here;
// one this does not know yet is told in the network's own words.
function limitOf({ id, quota, min_units: least = 0 } = {}, client) {
  const today = quota && client.quotas?.find(one => one.id === quota.id)
  if (today && !today.left) return problem(403, 'daily_limit', `This account has used all of its ${today.limit} questions for ${id} today. It can ask again from ${new Date(today.resets_at).toISOString()}; more stake gives more a day.`)
  if (client.units < least) return problem(403, 'more_stake_needed', `${id} needs ${least} units of bandwidth staked, and this account has ${client.units}.`)
}

// Puts the question on the chain: its hash and its length, never its text.
async function place(wallet, input, model) {
  const salt = randomBytes(32).toString('hex')
  const body = { service: 'chat', input_hash: '0x' + sha256(salt + '\n' + input), input_bytes: Buffer.byteLength(input), model }
  for (const until = Date.now() + 90000; ;) {
    let taken
    try {
      taken = await send(wallet, 'REQUEST_SERVICE', body)
    } catch (error) {
      if (!error.refused) throw error
      const client = await patient('/client?address=' + wallet.address.toLowerCase())
      if (client.suspended_until > Date.now()) throw problem(403, 'account_suspended', `Too many questions did not pass the content check. This account is paused until ${new Date(client.suspended_until).toISOString()}.`)
      if (!client.units) throw problem(403, 'no_stake', 'This account has no LINKIS staked. Stake at least 10 on linkis.site, or get 10 for free on linkis.chat.')
      if (client.line && client.line.open >= client.line.max_open && Date.now() < until + 300000) { await sleep(3000); continue }
      const limit = limitOf((await market()).rules.models.find(one => one.id === model), client)
      if (limit) throw limit
      if (!/no provider can take/.test(error.message)) throw problem(400, 'refused', error.message)
    }
    if (taken?.ok) return { id: taken.hash, salt }
    // A provider that starts again is away for some seconds, and nobody could answer meanwhile.
    if (Date.now() > until) throw problem(503, 'no_provider', 'No provider is online for this model right now.')
    await sleep(3000)
  }
}

// Waits for the provider the chain draws, hands it the text and brings back its answer.
async function collect(id, salt, input) {
  for (let missing = 0; ; await sleep(1000)) {
    const { job, endpoint } = await patient('/job?id=' + id)
    if (job.blocked) throw problem(400, 'content_policy_violation', 'This question did not pass the content check. After 3 within 24 hours the account is paused for 3 days.')
    if (job.status === 'FAILED') throw problem(502, 'unanswered', job.tried?.length ? 'No provider finished this question. It cost nothing.' : 'The line was too long.')
    if (job.status === 'QUEUED') continue
    if (!endpoint?.startsWith('https://')) throw problem(502, 'unsafe_provider', 'The provider has no https address.')
    const response = await fetch(endpoint, { method: 'POST', body: JSON.stringify({ request: id, salt, input }), signal: AbortSignal.timeout(280000) }).catch(() => null)
    if (response?.ok) {
      const answer = await response.json().catch(() => null)
      if (answer?.choices?.length) return answer
    }
    if (response?.status === 403) {
      const said = await response.json().catch(() => ({}))
      if (said.code === 'network_suspended') throw problem(403, said.code, 'Too many questions from this network did not pass the content check. It is paused for up to 3 days.')
    }
    if (job.status === 'COMPLETED') {
      missing ||= Date.now()
      if (Date.now() - missing > 30000) throw problem(502, 'answer_lost', 'The provider says it answered, but the answer did not arrive.')
    }
  }
}

// What the chain counted, which is what was charged. It is there a moment after the answer.
async function charged(id) {
  for (let tries = 8; tries--; await sleep(500)) {
    const { job } = await api('/job?id=' + id).catch(() => ({ job: {} }))
    if (job.usage) return { prompt_tokens: job.usage.input_tokens, completion_tokens: job.usage.output_tokens, total_tokens: job.usage.input_tokens + job.usage.output_tokens }
  }
}

// ---- OpenAI's side ----

const wrong = (message, code = 'invalid_request') => problem(400, code, message)

function textOf(content) {
  if (content == null) return ''
  if (typeof content === 'string') return content
  if (!Array.isArray(content)) throw wrong('content has to be a string or a list of parts')
  return content.map(part => {
    if (part?.type !== 'text' || typeof part.text !== 'string') throw wrong(`Only text can be sent, not ${part?.type}.`, 'unsupported')
    return part.text
  }).join('\n')
}

// A provider takes one text, so a conversation becomes one, the way linkis.chat does it.
function compose(messages) {
  if (!Array.isArray(messages) || !messages.length) throw wrong('messages is missing')
  const rules = [], said = []
  for (const { role, content, tool_calls: calls } of messages) {
    if (role === 'system' || role === 'developer') rules.push(textOf(content))
    else if ((role === 'user' || role === 'assistant') && !calls?.length) said.push({ role, text: textOf(content) })
    else throw wrong('Tools and functions are not supported.', 'unsupported')
  }
  const question = said.pop()
  if (question?.role !== 'user' || !question.text.trim()) throw wrong('The last message has to be from the user.')
  const parts = []
  if (rules.length) parts.push('Follow these instructions:\n\n' + rules.join('\n\n'))
  if (said.length) parts.push('Our conversation so far:\n\n' + said.map(one => `${one.role === 'user' ? 'User' : 'Assistant'}: ${one.text}`).join('\n\n'))
  const input = parts.length ? [...parts, 'Reply to my next message, in its language:', question.text].join('\n\n') : question.text
  if (input.length > LONGEST) throw wrong(`This is ${input.length} characters long; ${LONGEST} is the most.`, 'context_length_exceeded')
  return input
}

async function check(asked) {
  const input = compose(asked.messages)
  if (asked.tools?.length || asked.functions?.length) throw wrong('Tools and functions are not supported.', 'unsupported')
  if ((asked.n ?? 1) !== 1) throw wrong('Only n = 1 is supported.', 'unsupported')
  if (asked.response_format && asked.response_format.type !== 'text') throw wrong('response_format is not supported. Ask for JSON in the question.', 'unsupported')
  const offered = await market(), model = asked.model || USUAL
  if (!chatModels(offered).some(one => one.id === model)) {
    if (offered.rules.models.some(one => one.id === model && one.tokens)) throw problem(503, 'no_provider', `No provider is online for ${model} right now.`)
    throw problem(404, 'model_not_found', `There is no model ${model}. Models: ${chatModels(offered).map(one => one.id).join(', ') || 'none online'}`)
  }
  return { input, model }
}

function start(wallet, key) {
  const accept = Buffer.from('Bearer ' + key)
  const known = given => { const bytes = Buffer.from(given ?? ''); return bytes.length === accept.length && timingSafeEqual(bytes, accept) }
  let open = 0
  const waiting = [], turns = new Map()
  const enter = async () => { if (open < AT_ONCE) open++; else await new Promise(go => waiting.push(go)) }
  const leave = () => { const next = waiting.shift(); if (next) next(); else open-- }

  // One question from its place on the chain to its answer. `placed` settles first.
  function ask(input, model) {
    const placed = enter().then(() => place(wallet, input, model))
    const answered = placed.then(({ id, salt }) => collect(id, salt, input))
    answered.then(leave, leave)
    return { placed, answered, created: Math.floor(Date.now() / 1000), model }
  }

  async function complete(request, response) {
    const raw = await bodyOf(request)
    let asked
    try { asked = JSON.parse(raw) } catch { throw wrong('The body is not JSON.') }
    if (!asked || typeof asked !== 'object') throw wrong('The body is not a JSON object.')
    // OpenAI's libraries send a question again when they lose patience. Then they get the answer
    // to the first one, not a second question to pay for.
    const same = sha256(raw), again = Number(request.headers['x-stainless-retry-count']) > 0
    let turn = again && turns.get(same)
    if (!turn) {
      const { input, model } = await check(asked)
      turn = ask(input, model)
      turns.set(same, turn)
      const forget = () => { if (turns.get(same) === turn) turns.delete(same) }
      turn.answered.then(() => setTimeout(forget, 600000).unref(), forget)
    }
    const { id } = await turn.placed
    const base = { id: 'chatcmpl-' + id.slice(2), created: turn.created, model: turn.model }
    const began = Date.now(), note = text => console.log(`${new Date().toLocaleTimeString()}  ${turn.model}  ${text}`)
    if (!asked.stream) {
      const { answer, text, end } = await finished(turn)
      const usage = await charged(id) ?? answer.usage
      note(`answered in ${Math.round((Date.now() - began) / 1000)} s, ${usage?.total_tokens ?? '?'} tokens`)
      return reply(response, 200, { ...base, object: 'chat.completion', system_fingerprint: answer.system_fingerprint ?? null, usage,
        choices: [{ index: 0, message: { role: 'assistant', content: text, refusal: null }, logprobs: null, finish_reason: end }] })
    }
    // The network gives an answer whole, so the stream is quiet until it is there.
    response.writeHead(200, { 'content-type': 'text/event-stream; charset=utf-8', 'cache-control': 'no-cache' })
    const say = value => response.write(`data: ${typeof value === 'string' ? value : JSON.stringify(value)}\n\n`)
    const chunk = (delta, end = null, more = {}) => say({ ...base, object: 'chat.completion.chunk', choices: [{ index: 0, delta, logprobs: null, finish_reason: end }], ...more })
    chunk({ role: 'assistant', content: '' })
    const alive = setInterval(() => response.write(': waiting\n\n'), 10000)
    try {
      const { answer, text, end } = await finished(turn)
      chunk({ content: text })
      chunk({}, end)
      if (asked.stream_options?.include_usage) chunk({}, null, { choices: [], usage: await charged(id) ?? answer.usage ?? null })
      note(`answered in ${Math.round((Date.now() - began) / 1000)} s`)
      say('[DONE]')
    } catch (error) {
      note(error.message)
      say(errorBody(error))
    } finally {
      clearInterval(alive)
      response.end()
    }
  }

  async function finished(turn) {
    const answer = await turn.answered, { message, finish_reason: end } = answer.choices[0]
    const content = message?.content ?? ''
    return { answer, text: clean(typeof content === 'string' ? content : content.map(part => part.text ?? '').join('')), end: end ?? 'stop' }
  }

  const listed = model => ({ id: model.id, object: 'model', created: 1798156800, owned_by: 'linkis' })
  return createServer(async (request, response) => {
    // Any page may ask, as long as it has the key; without it nobody is let in.
    response.setHeader('access-control-allow-origin', '*')
    response.setHeader('access-control-allow-headers', request.headers['access-control-request-headers'] ?? 'authorization, content-type')
    response.setHeader('access-control-allow-methods', 'GET, POST, OPTIONS')
    if (request.method === 'OPTIONS') return response.writeHead(204).end()
    try {
      if (!known(request.headers.authorization)) throw problem(401, 'invalid_api_key', 'Use the API key this program showed when it started.')
      const path = new URL(request.url, 'http://localhost').pathname.replace(/\/+$/, '').replace(/^\/v1/, '')
      if (request.method === 'POST' && path === '/chat/completions') return await complete(request, response)
      if (request.method === 'GET' && path === '/models') return reply(response, 200, { object: 'list', data: chatModels(await market()).map(listed) })
      const one = request.method === 'GET' && path.startsWith('/models/') && chatModels(await market()).find(model => model.id === decodeURIComponent(path.slice(8)))
      if (one) return reply(response, 200, listed(one))
      throw problem(404, 'not_found', `${request.method} ${request.url} is not supported. Chat completions and models are.`)
    } catch (error) {
      if (!error.status) console.error(error)
      if (error.status !== 401) console.log(`${new Date().toLocaleTimeString()}  ${error.message}`)
      if (response.headersSent) return response.end()
      // Without this OpenAI's libraries would ask, and pay, again by themselves.
      response.setHeader('x-should-retry', 'false')
      reply(response, error.status ?? 500, errorBody(error))
    }
  })
}

const errorBody = error => ({ error: { message: error.message, type: error.status < 500 ? 'invalid_request_error' : 'server_error', param: null, code: error.code ?? null } })
const reply = (response, status, value) => response.writeHead(status, { 'content-type': 'application/json; charset=utf-8' }).end(JSON.stringify(value))

async function bodyOf(request) {
  const parts = []
  let size = 0
  for await (const part of request) {
    if ((size += part.length) > 4 << 20) throw problem(413, 'too_large', 'The request is too large.')
    parts.push(part)
  }
  return Buffer.concat(parts).toString('utf8')
}

// ---- The key ----

// Reads a line without showing it, so that it is in no history and on no screenshot.
function hidden(question) {
  const { stdin, stdout } = process
  if (!stdin.isTTY) throw new Error('Set LINKIS_KEY or LINKIS_PASSWORD, or start this in a terminal.')
  stdin.setRawMode(true).setEncoding('utf8').resume() // before the question: nothing typed after it may show
  stdout.write(question)
  return new Promise(done => {
    let text = ''
    const heard = typed => {
      for (const char of typed.replace(/\x1b\[20[01]~/g, '')) {
        if (char === '\x03') { stdout.write('\n'); process.exit(130) }
        if (char === '\r' || char === '\n') {
          stdin.off('data', heard).setRawMode(false).pause()
          stdout.write('\n')
          return done(text)
        }
        text = char === '\x7f' || char === '\b' ? [...text].slice(0, -1).join('') : text + char
      }
    }
    stdin.on('data', heard)
  })
}

// The same as on linkis.chat: a password is its private key, worked out slowly on purpose.
const fromPassword = password => new Wallet('0x' + scryptSync(password.normalize('NFKC').trim(), 'linkis-password/v1', 32, { N: 2 ** 17, r: 8, p: 1, maxmem: 2 ** 28 }).toString('hex'))

async function main() {
  let secret = process.env.LINKIS_KEY ?? process.env.LINKIS_PASSWORD
  while (!secret?.trim()) secret = await hidden('Private key or linkis.chat password (not shown): ')
  const isKey = process.env.LINKIS_KEY !== undefined || /^(0x)?[0-9a-fA-F]{64}$/.test(secret.trim())
  let wallet
  try { wallet = isKey ? new Wallet(secret.trim()) : fromPassword(secret) } catch { throw new Error('This is not a private key: it has 64 digits from 0 to f.') }
  delete process.env.LINKIS_KEY
  delete process.env.LINKIS_PASSWORD
  const key = 'sk-linkis-' + createHmac('sha256', wallet.privateKey).update('linkis-api/v1').digest('hex').slice(0, 40)
  const server = start(wallet, key)
  server.requestTimeout = 0
  await new Promise((ready, failed) => server.once('error', failed).listen(PORT, '127.0.0.1', ready))
  console.log(`\nLinkis answers on this computer. Put these into your program:\n\n  Base URL   http://127.0.0.1:${PORT}/v1\n  API key    ${key}\n  Model      ${USUAL}\n\nAccount      ${wallet.address}`)
  const client = await patient('/client?address=' + wallet.address.toLowerCase()).catch(error => console.log(error.message))
  if (client) console.log(client.units ? `Bandwidth    ${client.units} (${client.units * 10} LINKIS)` : 'Bandwidth    none. A mistyped password opens another, empty account. Otherwise stake on linkis.site.')
  console.log('\nLeave this window open. Ctrl+C ends it.\n')
}

main().catch(error => {
  console.error(error.code === 'EADDRINUSE' ? `Port ${PORT} is taken: this already runs, or set LINKIS_PORT to another number.` : error.message)
  process.exit(1)
})
