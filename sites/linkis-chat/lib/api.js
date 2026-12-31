// linkis-3 (the chain), the faucet and Sepolia, as this page uses them.

export const NODE = 'https://chat.linkis.world/node'
export const FAUCET = 'https://chat.linkis.world/faucet'
const RPC = 'https://ethereum-sepolia-rpc.publicnode.com'

export const sleep = ms => new Promise(done => setTimeout(done, ms))

// A problem with a code the page can act on; message is ready to show.
export const problem = (code, message, more = {}) => Object.assign(new Error(message), { code, ...more })

async function json(url, init) {
  let response, value
  try {
    response = await fetch(url, { signal: AbortSignal.timeout(20000), ...init })
    value = await response.json()
  } catch {
    throw problem('unreachable', "Linkis can't be reached right now. Check your connection.")
  }
  if (!response.ok) throw problem('refused', value.error ?? response.statusText, { status: response.status, boundTo: value.bound_to })
  return value
}

export const api = (path, init) => json(NODE + path, init)
export const client = address => api('/client?address=' + address)

export const faucetState = address => json(FAUCET + '?address=' + address)
export const claim = address => json(FAUCET, {
  method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ address }), signal: AbortSignal.timeout(60000),
})

// Whether a Sepolia transaction is in a block
export async function mined(tx) {
  const { result } = await json(RPC, {
    method: 'POST', headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'eth_getTransactionReceipt', params: [tx] }),
  })
  return Boolean(result)
}

// Repeats a read through short connection losses, for up to a minute
export async function patient(read) {
  for (const until = Date.now() + 60000; ;) {
    try {
      return await read()
    } catch (error) {
      const passing = error.code === 'unreachable' || error.status >= 500 || error.status === 429
      if (!passing || Date.now() > until) throw error
      await sleep(2000)
    }
  }
}

// What the chain signs and hashes: JSON with sorted keys and no spaces
const canonical = value =>
  Array.isArray(value) ? '[' + value.map(canonical).join(',') + ']'
  : value && typeof value === 'object' ? '{' + Object.keys(value).sort().map(key => JSON.stringify(key) + ':' + canonical(value[key])).join(',') + '}'
  : JSON.stringify(value)

export async function sha256(text) {
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(text))
  return '0x' + [...new Uint8Array(digest)].map(byte => byte.toString(16).padStart(2, '0')).join('')
}

// One transaction at a time for this account, in all tabs: each needs the nonce after the last
const inTurn = work => navigator.locks ? navigator.locks.request('linkis-tx', work) : work()

// Signs a transaction, sends it to linkis-3 and waits until it is in a block. Returns its hash.
export const sendTx = (wallet, kind, body) => inTurn(async () => {
  const address = wallet.address.toLowerCase(), from = 'evm:' + address
  const { nonce } = await patient(() => client(address))
  const signature = await wallet.signMessage(canonical({ body, chain_id: 'linkis-3', from, kind, nonce }))
  const tx = { kind, from, nonce, body, signature }
  let hash = await sha256(canonical(tx)), sent = false, lost = false
  for (const until = Date.now() + 60000; Date.now() < until; await sleep(500)) {
    if (!sent) {
      try {
        ({ hash } = await api('/tx', { method: 'POST', body: JSON.stringify(tx) }))
        sent = true
      } catch (error) {
        // The connection broke, so nobody knows whether it arrived. The chain takes the same one
        // only once, and says that its nonce is spent if it already has.
        if (error.code !== 'unreachable' && !(lost && /is spent/.test(error.message))) throw error
        lost = true
      }
    }
    const done = await patient(() => api('/result?hash=' + hash)).catch(error => { if (error.status !== 404) throw error })
    if (done?.ok) return hash
    if (done) throw problem('rejected', 'The network could not take this. Please try again.')
  }
  throw problem('slow', 'The network did not confirm this within a minute. Please try again.')
})
