// node --test test.mjs — OpenAI's own library against this program, with a chain and a provider made up here.
import test from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'node:http'
import { createServer as createSecure } from 'node:https'
import { createHash } from 'node:crypto'
import { execFileSync, spawn } from 'node:child_process'
import { mkdtempSync, readFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import OpenAI from 'openai'
import { Wallet, verifyMessage } from 'ethers'

const wallet = Wallet.createRandom(), me = wallet.address.toLowerCase(), sleep = ms => new Promise(done => setTimeout(done, ms))
const canonical = v => v && typeof v === 'object' ? '{' + Object.keys(v).sort().map(k => JSON.stringify(k) + ':' + canonical(v[k])).join(',') + '}' : JSON.stringify(v)
const sha = text => '0x' + createHash('sha256').update(text).digest('hex')
const listen = server => new Promise(done => server.listen(0, '127.0.0.1', () => done(server.address().port)))

const dir = mkdtempSync(join(tmpdir(), 'linkis-api-')), pem = name => join(dir, name)
execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2', '-subj', '/CN=localhost', '-addext', 'subjectAltName=DNS:localhost', '-keyout', pem('key'), '-out', pem('crt')], { stdio: 'ignore' })

const chain = { nonce: 7, units: 1, jobs: new Map(), most: 0, loseNext: false, stealNext: false, delay: 150, suspended: 0 }
const model = (id, more) => ({ id, service: 'chat', tokens: {}, ...more })
const market = { rules: { models: [model('catgpt-browser-instant'), model('catgpt-browser-medium'), model('catgpt-browser-high', { min_units: 10, quota: { id: 'many', per_unit: 5 } }), model('away'), { id: 'catgpt-image', service: 'chat' }] },
  serving_models: { 'catgpt-browser-instant': 1, 'catgpt-browser-medium': 1, 'catgpt-browser-high': 1, 'catgpt-image': 1, away: 0 } }
const isOpen = job => ['QUEUED', 'ASSIGNED'].includes(job.status)

const provider = createSecure({ key: readFileSync(pem('key')), cert: readFileSync(pem('crt')) }, async (request, response) => {
  let text = ''; for await (const part of request) text += part
  const { request: id, salt, input } = JSON.parse(text), job = chain.jobs.get(id)
  assert.equal(sha(salt + '\n' + input), job.input_hash); assert.equal(Buffer.byteLength(input), job.input_bytes)
  job.input = input
  await sleep(chain.delay)
  if (input.includes('FORBIDDEN')) { job.blocked = true; job.status = 'FAILED'; return response.writeHead(403).end('{"code":"content_policy_violation"}') }
  if (input.includes('BROKEN')) { job.status = 'FAILED'; job.tried = ['p']; return response.writeHead(502).end('{}') }
  setTimeout(() => { job.status = 'COMPLETED'; job.usage = { input_tokens: 11, output_tokens: 22 } }, 300)
  response.end(JSON.stringify({ system_fingerprint: 'gpt-x', usage: { total_tokens: 1 }, choices: [{ finish_reason: 'stop', message: { role: 'assistant', content: 'Echo: ' + input } }] }))
})
const providerPort = await listen(provider)

const node = createServer(async (request, response) => {
  let text = ''; for await (const part of request) text += part
  const url = new URL(request.url, 'http://x'), say = (status, value) => response.writeHead(status).end(JSON.stringify(value))
  const open = [...chain.jobs.values()].filter(isOpen).length
  if (url.pathname === '/market') return say(200, market)
  if (url.pathname === '/client') return say(200, { nonce: chain.nonce, units: chain.units, suspended_until: chain.suspended, line: { open, max_open: 5 }, quotas: [{ id: 'many', limit: chain.units * 5, left: chain.spent ? 0 : 1, resets_at: 1798761600000 }] })
  if (url.pathname === '/result') return chain.jobs.has(url.searchParams.get('hash')) ? say(200, { ok: true }) : say(404, { error: 'unknown' })
  if (url.pathname === '/job') { const job = chain.jobs.get(url.searchParams.get('id')); return say(200, { job, endpoint: `https://localhost:${providerPort}/serve` }) }
  const { kind, from, nonce, body, signature } = JSON.parse(text)
  assert.equal(verifyMessage(canonical({ body, chain_id: 'linkis-3', from, kind, nonce }), signature).toLowerCase(), me); assert.equal(from, 'evm:' + me)
  if (chain.stealNext) { chain.stealNext = false; chain.nonce++ }
  if (nonce !== chain.nonce) return say(400, { error: `nonce ${nonce} is spent: x is at ${chain.nonce}` })
  if (!chain.units) return say(400, { error: 'x holds no bandwidth' })
  if (body.model === 'catgpt-browser-high' && chain.units < 10) return say(400, { error: 'too little' })
  if (body.model === 'catgpt-browser-high' && chain.spent) return say(400, { error: 'too often' })
  if (open >= 5) return say(400, { error: 'x has 5 requests open' })
  chain.nonce++
  const id = sha(canonical({ kind, from, nonce, body, signature })), job = { ...body, status: 'QUEUED' }
  chain.jobs.set(id, job); chain.most = Math.max(chain.most, open + 1)
  setTimeout(() => { job.status = 'ASSIGNED' }, 100)
  if (chain.loseNext) { chain.loseNext = false; return request.socket.destroy() }
  say(200, { hash: id })
})
const nodePort = await listen(node), port = 18377
const program = spawn(process.execPath, [new URL('linkis-api.mjs', import.meta.url).pathname], { env: { ...process.env, LINKIS_KEY: wallet.privateKey, LINKIS_PORT: port,
  LINKIS_NODES: `http://127.0.0.1:9,http://127.0.0.1:${nodePort}`, NODE_EXTRA_CA_CERTS: pem('crt') } })
let printed = ''; program.stdout.on('data', part => { printed += part }); program.stderr.on('data', part => { printed += part })
while (!/Bandwidth/.test(printed)) await sleep(50)
const apiKey = /sk-linkis-\w{40}/.exec(printed)[0], openai = new OpenAI({ apiKey, baseURL: `http://127.0.0.1:${port}/v1` })
test.after(() => { program.kill(); node.close(); provider.close(); node.closeAllConnections(); provider.closeAllConnections() })
const ask = (content, more = {}, options) => openai.chat.completions.create({ model: 'catgpt-browser-instant', messages: [{ role: 'user', content }], ...more }, options)
const placed = async work => { const before = chain.jobs.size; await work(); return chain.jobs.size - before }

test('an answer, with what the chain counted, and nothing added to the question', async () => {
  const answer = await ask('Hello 你好')
  assert.equal(answer.choices[0].message.content, 'Echo: Hello 你好')
  assert.equal(answer.choices[0].finish_reason, 'stop'); assert.equal(answer.usage.total_tokens, 33); assert.match(answer.id, /^chatcmpl-[0-9a-f]{64}$/)
})
test('a conversation with instructions and parts, and the usual model', async () => {
  const { choices, model } = await openai.chat.completions.create({ messages: [{ role: 'system', content: 'Be brief.' }, { role: 'user', content: 'One' }, { role: 'assistant', content: 'Two' }, { role: 'user', content: [{ type: 'text', text: 'Three' }] }] })
  assert.equal(model, 'catgpt-browser-medium')
  assert.equal(choices[0].message.content, 'Echo: Follow these instructions:\n\nBe brief.\n\nOur conversation so far:\n\nUser: One\n\nAssistant: Two\n\nReply to my next message, in its language:\n\nThree')
})
test('a stream', async () => {
  let text = '', usage, end
  for await (const part of await ask('Flow', { stream: true, stream_options: { include_usage: true } })) { text += part.choices[0]?.delta.content ?? ''; end = part.choices[0]?.finish_reason ?? end; usage = part.usage ?? usage }
  assert.equal(text, 'Echo: Flow'); assert.equal(end, 'stop'); assert.equal(usage.total_tokens, 33)
})
test('twelve at once: every one answered, never more than five open', async () => {
  const answers = await Promise.all([...Array(12)].map((_, i) => ask('Number ' + i)))
  answers.forEach((answer, i) => assert.equal(answer.choices[0].message.content, 'Echo: Number ' + i)); assert.ok(chain.most <= 5, String(chain.most))
})
test('the library loses patience and asks again: one question is paid for', async () => {
  chain.delay = 2500
  assert.equal(await placed(async () => assert.equal((await ask('Slow', {}, { timeout: 2000, maxRetries: 2 })).choices[0].message.content, 'Echo: Slow')), 1)
  chain.delay = 150
})
test('a lost connection and a nonce used elsewhere', async () => {
  chain.loseNext = true; assert.equal(await placed(() => ask('Lost')), 1)
  chain.stealNext = true; assert.equal(await placed(() => ask('Stolen')), 1)
})
test('models', async () => {
  const ids = []; for await (const one of openai.models.list()) ids.push(one.id)
  assert.deepEqual(ids, ['catgpt-browser-instant', 'catgpt-browser-medium', 'catgpt-browser-high']); assert.equal((await openai.models.retrieve(ids[0])).id, ids[0])
})
test('refusals say why, and are not asked again', async () => {
  const fails = async (status, code, work, count = 0) => assert.equal(await placed(() => assert.rejects(work, error => { assert.equal(error.status, status, error.message); assert.equal(error.code, code); return true })), count, code)
  await fails(400, 'content_policy_violation', () => ask('FORBIDDEN'), 1)
  await fails(502, 'unanswered', () => ask('BROKEN'), 1)
  await fails(404, 'model_not_found', () => ask('x', { model: 'gpt-4o' }))
  await fails(503, 'no_provider', () => ask('x', { model: 'away' }))
  await fails(403, 'more_stake_needed', () => ask('x', { model: 'catgpt-browser-high' }))
  chain.units = 10; chain.spent = true; await fails(403, 'daily_limit', () => ask('x', { model: 'catgpt-browser-high' }))
  // The seats vote the quota away: the same program goes by the new rules at once.
  const { quota } = market.rules.models[2]; delete market.rules.models[2].quota; await fails(400, 'refused', () => ask('x', { model: 'catgpt-browser-high' }))
  market.rules.models[2].quota = quota; chain.units = 1; chain.spent = false
  await fails(400, 'unsupported', () => ask('x', { tools: [{ type: 'function', function: { name: 'f' } }] }))
  await fails(400, 'unsupported', () => ask([{ type: 'image_url', image_url: { url: 'data:' } }]))
  await fails(400, 'context_length_exceeded', () => ask('x'.repeat(95001)))
  await fails(400, 'invalid_request', () => openai.chat.completions.create({ messages: [] }))
  chain.units = 0; await fails(403, 'no_stake', () => ask('x')); chain.units = 1
  await fails(401, 'invalid_api_key', () => new OpenAI({ apiKey: 'sk-other', baseURL: openai.baseURL }).chat.completions.create({ messages: [] }))
  await assert.rejects(async () => { for await (const _ of await ask('BROKEN', { stream: true })); }, /No provider finished/)
})
test('the key is shown nowhere', () => assert.ok(!printed.includes(wallet.privateKey.slice(2))))
