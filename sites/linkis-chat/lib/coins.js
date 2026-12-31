// The coins that can be staked beside LINKIS. Which contract each goes to, and how
// much of it makes one unit of bandwidth, is in the network's own rules.

import { session } from './session'

export const COINS = [
  { id: 'xlm', name: 'Stellar', symbol: 'XLM', decimals: 7, network: 'Stellar testnet' },
  { id: 'btc', name: 'Bitcoin', symbol: 'WBTC', decimals: 8, network: 'wrapped, on Sepolia', token: '0x29f2D40B0605204364af54EC677bD022dA425d03' },
  { id: 'eth', name: 'Ethereum', symbol: 'ETH', decimals: 18, network: 'Sepolia testnet' },
  { id: 'usdc', name: 'USD Coin', symbol: 'USDC', decimals: 6, network: 'Sepolia testnet', token: '0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238' },
]

// An amount in smallest parts, for people: whole digits, and as many others as matter
export function shown(amount, { decimals }, places = 4) {
  const text = BigInt(amount).toString().padStart(decimals + 1, '0')
  const whole = text.slice(0, -decimals), rest = text.slice(-decimals).slice(0, places).replace(/0+$/, '')
  return Number(whole).toLocaleString('en') + (rest && '.' + rest)
}

// What someone typed, in smallest parts, or null
export function parsed(text, { decimals }) {
  const [, whole, rest = ''] = /^\s*(\d{1,15})(?:[.,](\d*))?\s*$/.exec(text) ?? []
  return whole === undefined || rest.length > decimals ? null : BigInt(whole + rest.padEnd(decimals, '0'))
}

// The coins the network counts now, with their terms
export function staking(market) {
  const terms = market?.rules?.pledges
  if (!terms) return []
  return COINS.flatMap(coin => {
    const asset = terms.assets.find(one => one.id === coin.id)
    return asset ? [{ ...coin, contract: asset.contract, unit: BigInt(asset.unit) }] : []
  })
}

export const useCoins = () => staking(session.use(now => now.market))
