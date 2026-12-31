'use client'

import { client as readClient, problem, sleep } from './api'
import { refresh, session, signer } from './session'
import { createStore } from './store'

// open: whether the window is open
// held: what the account has of each coin, by its id
// work: what is under way: { coin, kind, step, error }. It goes on when the window is closed.
export const stakes = createStore({ open: false, held: {}, work: null, done: null })

const stellar = () => import('./stellar')
const sepolia = () => import('./sepolia')

export async function look(coin) {
  const wallet = signer()
  if (!wallet) return
  const held = await (coin.id === 'xlm' ? (await stellar()).stellarPosition(wallet, coin.contract) : (await sepolia()).sepoliaPosition(wallet.address, coin)).catch(error => ({ error: error.message }))
  if (signer() === wallet) stakes.set(now => ({ held: { ...now.held, [coin.id]: held } }))
  return held
}

const counted = (client, coin) => BigInt(client?.pledges?.find(one => one.asset === coin.id)?.total ?? 0)

// Does one thing at a time, and shows how far it has got
async function work(coin, kind, does) {
  const wallet = signer()
  if (!wallet || (stakes.get().work && !stakes.get().work.error)) return
  const step = text => stakes.set(now => ({ work: { ...now.work, step: text } }))
  stakes.set({ work: { coin: coin.id, kind, step: 'Preparing' }, done: null })
  let failed = null
  try {
    await does(wallet, step)
  } catch (error) {
    failed = { coin: coin.id, kind, error: error.code ? error.message : 'This did not go through. Please try again.' }
  }
  await Promise.all([look(coin), refresh().catch(() => {})])
  if (signer() === wallet) stakes.set({ work: failed, done: failed ? null : { coin: coin.id, kind } })
}

// Until the network counts what has changed
async function untilCounted(wallet, coin, before, step) {
  step(coin.id === 'xlm' ? 'Waiting for Linkis to count it' : 'Waiting for Linkis to count it, about a minute')
  for (const until = Date.now() + 240000; Date.now() < until; await sleep(1500)) {
    const now = await readClient(wallet.address.toLowerCase()).catch(() => null)
    if (now && counted(now, coin) !== before) return
  }
  throw problem('slow', 'Your coins are staked, but the network has not counted them yet. It will do so by itself.')
}

export const stake = (coin, amount) => work(coin, 'stake', async (wallet, step) => {
  const before = counted(session.get().client, coin)
  if (coin.id === 'xlm') {
    const { openStellar, stakeXlm } = await stellar()
    if ((stakes.get().held.xlm ?? await look(coin)).isNew) {
      step('Opening your Stellar account with free test XLM')
      await openStellar(wallet)
    }
    step('Staking on Stellar')
    await stakeXlm(wallet, coin.contract, amount)
  } else {
    step('Staking on Sepolia')
    await (await sepolia()).stakeOnSepolia(wallet, coin, amount)
  }
  await untilCounted(wallet, coin, before, step)
})

export const withdraw = coin => work(coin, 'withdraw', async (wallet, step) => {
  const before = counted(session.get().client, coin)
  step(coin.id === 'xlm' ? 'Withdrawing on Stellar' : 'Withdrawing on Sepolia')
  await (coin.id === 'xlm' ? (await stellar()).withdrawXlm(wallet, coin.contract) : (await sepolia()).withdrawOnSepolia(wallet, coin))
  await untilCounted(wallet, coin, before, step)
})

export const getTestBtc = coin => work(coin, 'get', async (wallet, step) => {
  step('Getting test WBTC')
  await (await sepolia()).testBtc(wallet, coin)
})

// Another account, another set of coins
let owner = ''
session.subscribe(() => {
  const { address } = session.get()
  if (address !== owner) { owner = address; stakes.set({ held: {}, work: null, done: null }) }
})
