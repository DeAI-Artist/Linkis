// XLM staked on Stellar's test network. Loaded only when somebody stakes: the SDK is large.

import { Address, BASE_FEE, Contract, Keypair, nativeToScVal, Networks, rpc, scValToNative, TransactionBuilder } from '@stellar/stellar-sdk'
import { problem, sleep } from './api'

const servers = ['https://soroban-testnet.stellar.org', 'https://rpc.ankr.com/stellar_testnet_soroban'].map(url => new rpc.Server(url))
const FRIENDBOT = 'https://friendbot.stellar.org/?addr='
const XLM = 'CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC'

// The account on Stellar that belongs to an account here. It comes from the same
// key, so the password opens both.
export async function stellarKey(wallet) {
  const seed = new TextEncoder().encode('linkis stellar account v1\n' + wallet.privateKey.toLowerCase())
  return Keypair.fromRawEd25519Seed(new Uint8Array(await crypto.subtle.digest('SHA-256', seed)))
}

const missing = error => /not found/i.test(error?.message ?? '')

// asks the first server, and the second one too when the first is slow or fails
function anywhere(read) {
  const [first, second] = servers, main = read(first)
  const backup = new Promise((resolve, reject) => {
    let asked = false
    const ask = () => { if (!asked) read(second).then(resolve, reject); asked = true }
    const timer = setTimeout(ask, 2500)
    main.then(() => clearTimeout(timer), error => missing(error) ? reject(error) : ask())
  })
  return Promise.any([main, backup]).catch(({ errors }) => { throw errors.find(missing) ?? errors[0] })
}

const bytes = address => nativeToScVal(Uint8Array.from(address.slice(2).match(/../g), one => parseInt(one, 16)), { type: 'bytes' })
const number = amount => nativeToScVal(amount, { type: 'i128' })
const build = (account, contract, name, args) =>
  new TransactionBuilder(account, { fee: String(100 * Number(BASE_FEE)), networkPassphrase: Networks.TESTNET })
    .addOperation(new Contract(contract).call(name, ...args)).setTimeout(120).build()

async function read(address, contract, name, args) {
  return anywhere(async server => {
    const answer = await server.simulateTransaction(build(await server.getAccount(address), contract, name, args))
    if (rpc.Api.isSimulationError(answer)) throw new Error(answer.error)
    return scValToNative(answer.result.retval)
  })
}

const REFUSED = { 2: 'This is less than the smallest stake.', 3: 'This Stellar account already stakes for another Linkis account.', 4: 'Nothing is staked.', 5: 'This stake is still locked.' }

async function invoke(key, contract, name, args) {
  const [server] = servers
  let sent
  try {
    const ready = await server.prepareTransaction(build(await server.getAccount(key.publicKey()), contract, name, args))
    ready.sign(key)
    sent = await server.sendTransaction(ready)
  } catch (error) {
    const [, code] = /Error\(Contract, #(\d+)\)/.exec(error.message) ?? []
    throw problem('refused', REFUSED[code] ?? 'Stellar did not take this. Please try again in a moment.')
  }
  if (sent.status !== 'PENDING' && sent.status !== 'DUPLICATE') throw problem('refused', 'Stellar did not take this. Please try again in a moment.')
  for (const until = Date.now() + 60000; Date.now() < until; await sleep(1000)) {
    const { status } = await anywhere(one => one.getTransaction(sent.hash)).catch(() => ({}))
    if (status === 'SUCCESS') return sent.hash
    if (status === 'FAILED') throw problem('refused', 'Stellar did not accept this. Please try again.')
  }
  throw problem('slow', 'Stellar did not confirm this within a minute. Look again in a moment.')
}

// { balance, staked, until } of the account, all zero before it exists
export async function stellarPosition(wallet, contract) {
  const address = (await stellarKey(wallet)).publicKey(), own = [new Address(address).toScVal()]
  try {
    const [balance, position] = await Promise.all([read(address, XLM, 'balance', own), read(address, contract, 'position', own)])
    return { address, balance, staked: position?.amount ?? 0n, until: Number(position?.until ?? 0) * 1000 }
  } catch (error) {
    if (missing(error)) return { address, balance: 0n, staked: 0n, until: 0, isNew: true }
    throw problem('unreachable', "Stellar's test network can't be reached right now.")
  }
}

// Opens the account with free test XLM, 10,000 of them
export async function openStellar(wallet) {
  const address = (await stellarKey(wallet)).publicKey()
  await fetch(FRIENDBOT + address, { signal: AbortSignal.timeout(40000) }).catch(() => {})
  for (const until = Date.now() + 30000; Date.now() < until; await sleep(1500)) {
    if (await servers[0].getAccount(address).then(() => true, () => false)) return
  }
  throw problem('retry', 'Stellar did not send free test XLM. Please try again in a few minutes.')
}

export async function stakeXlm(wallet, contract, amount) {
  const key = await stellarKey(wallet)
  return invoke(key, contract, 'stake', [new Address(key.publicKey()).toScVal(), bytes(wallet.address.toLowerCase()), number(amount)])
}

export async function withdrawXlm(wallet, contract) {
  const key = await stellarKey(wallet)
  return invoke(key, contract, 'withdraw', [new Address(key.publicKey()).toScVal()])
}
