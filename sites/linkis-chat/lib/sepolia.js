// ETH, USDC and wrapped BTC staked on Sepolia, from the account's own address there.

import { Contract, JsonRpcProvider, MaxUint256 } from 'ethers'
import { problem, sleep } from './api'
import { GAS } from './gas'

const RPCS = ['https://ethereum-sepolia-rpc.publicnode.com', 'https://sepolia.gateway.tenderly.co']
const TEST_BTC = '0xC959483DBa39aa9E78757139af0e9a2EDEb3f42D' // hands out test WBTC to anyone
const VAULT = ['function stake(address account, uint256 amount) payable', 'function withdraw()', 'function positions(address) view returns (address account, uint96 amount, uint64 until)']
const TOKEN = ['function balanceOf(address) view returns (uint256)', 'function allowance(address, address) view returns (uint256)', 'function approve(address, uint256) returns (bool)']
const FAUCET = ['function mint(address token, address to, uint256 amount) returns (uint256)']

const providers = RPCS.map(url => new JsonRpcProvider(url, 11155111, { staticNetwork: true, batchMaxCount: 1, pollingInterval: 2000 }))
// Asks all at once: any of them can be slow for a while
const anywhere = read => Promise.any(providers.map(read)).catch(({ errors }) => { throw problem('unreachable', "Sepolia can't be reached right now.", { cause: errors[0] }) })
const quickest = () => anywhere(async provider => { await provider.getBlockNumber(); return provider })

export const sepoliaPosition = (address, coin) => anywhere(async provider => {
  const [ether, balance, position] = await Promise.all([
    provider.getBalance(address),
    coin.token ? new Contract(coin.token, TOKEN, provider).balanceOf(address) : null,
    new Contract(coin.contract, VAULT, provider).positions(address),
  ])
  return { address, ether, balance: balance ?? (ether > GAS ? ether - GAS : 0n), staked: position.amount, until: Number(position.until) * 1000 }
})

async function sent(call) {
  let tx
  for (let tries = 1; !tx; tries++) {
    try {
      tx = await call()
    } catch (error) {
      if (error.code === 'INSUFFICIENT_FUNDS') throw problem('gas', 'This account needs a little more Sepolia ETH for the network fee.')
      // One node may not have seen yet what another has: the approval before this, for one
      if (tries === 4 || error.code === 'ACTION_REJECTED') throw problem('refused', 'Sepolia did not take this. Please try again in a moment.')
      await sleep(3000)
    }
  }
  for (const until = Date.now() + 180000; Date.now() < until; await sleep(2000)) {
    const receipt = await anywhere(provider => provider.getTransactionReceipt(tx.hash)).catch(() => null)
    if (receipt?.status === 1) return tx.hash
    if (receipt) throw problem('refused', 'Sepolia did not accept this. Please try again.')
  }
  throw problem('slow', 'Sepolia is slow right now. Look again in a few minutes.')
}

export async function stakeOnSepolia(wallet, coin, amount) {
  const signer = wallet.connect(await quickest())
  if (coin.token) {
    const token = new Contract(coin.token, TOKEN, signer)
    if (await anywhere(provider => token.connect(provider).allowance(wallet.address, coin.contract)) < amount) await sent(() => token.approve(coin.contract, MaxUint256))
  }
  return sent(() => new Contract(coin.contract, VAULT, signer).stake(wallet.address, amount, { value: coin.token ? 0n : amount }))
}

export async function withdrawOnSepolia(wallet, coin) {
  const signer = wallet.connect(await quickest())
  return sent(() => new Contract(coin.contract, VAULT, signer).withdraw())
}

export async function testBtc(wallet, coin) {
  const signer = wallet.connect(await quickest())
  return sent(() => new Contract(TEST_BTC, FAUCET, signer).mint(coin.token, wallet.address, coin.unit * 20n))
}
