'use client'

import { useEffect, useRef, useState } from 'react'
import { COINS, parsed, shown, useCoins } from '@/lib/coins'
import { GAS } from '@/lib/gas'
import { session } from '@/lib/session'
import { getTestBtc, look, stake, stakes, withdraw } from '@/lib/stake'
import Help from './Help'
import Icon from './Icons'

const Logo = ({ coin, size = 44 }) => <img className="coin" src={`/coins/${coin.id}.svg`} alt={coin.name} width={size} height={size} />
export const Logos = ({ size = 28 }) => <span className="coins">{COINS.map(coin => <Logo key={coin.id} coin={coin} size={size} />)}</span>
const day = time => new Date(time).toLocaleString('en', { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })

// The window with all coins
export default function Staking() {
  const isOpen = stakes.use(now => now.open)
  const { status, client, market } = session.use()
  const coins = useCoins()
  const dialog = useRef(null)
  const [chosen, setChosen] = useState('xlm')
  const list = coins.map(coin => coin.id).join()
  useEffect(() => {
    if (isOpen && !dialog.current.open) dialog.current.showModal()
    if (isOpen && status === 'in') for (const coin of coins) void look(coin)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isOpen, status, list])
  const units = client?.units ?? 0, most = units * (market?.rules?.pledges?.per_unit ?? 0), pledged = client?.pledged ?? 0
  const point = units => (units * 100).toLocaleString('en')
  return (
    <dialog ref={dialog} className="dialog dialog--stake" aria-labelledby="stake-title" onClose={() => stakes.set({ open: false })} onClick={event => event.target === dialog.current && dialog.current.close()}>
      <div className="form">
        <div className="dialog__head">
          <div className="setup__head">
            <h2 id="stake-title">Stake your coins</h2>
            <Help label="What does staking do?">
              <p>Staking locks coins in a public contract. They stay yours, and you can take all of them back after 7 days.</p>
              <p>While they are there you have more points a day for pictures, and your questions go first when all providers are busy.</p>
              <p>These are <b>test coins</b>. They are free and have no money value. Other coins count for up to {market?.rules?.pledges?.per_unit ?? 4} times what you have staked in LINKIS. Models that need a stake look at LINKIS alone.</p>
            </Help>
          </div>
          <button type="button" className="icon-btn" aria-label="Close" onClick={() => dialog.current.close()}><Icon name="close" /></button>
        </div>
        {status === 'in' && client && (
          <div className="stake-sum">
            <p><b>{point(units + pledged)}</b> points a day</p>
            <div className="stake-sum__bar" role="img" aria-label={`${point(units)} from LINKIS, ${point(pledged)} from other coins, up to ${point(units + most)}`}>
              <i style={{ flex: units }} /><i style={{ flex: pledged }} /><i style={{ flex: Math.max(0, most - pledged) }} />
            </div>
            <small><span>{point(units)} from LINKIS</span><span>{point(pledged)} of {point(most)} from other coins</span></small>
          </div>
        )}
        <ul className="coin-list">
          {coins.map(coin => <Coin key={coin.id} coin={coin} open={status === 'in' && chosen === coin.id} onOpen={() => setChosen(coin.id)} />)}
        </ul>
        {status !== 'in' && <button type="button" className="btn btn--primary btn--wide" disabled={status === 'loading'} onClick={() => { dialog.current.close(); session.set({ asking: true }) }}>Sign in to stake</button>}
      </div>
    </dialog>
  )
}

function Coin({ coin, open, onOpen }) {
  const client = session.use(now => now.client)
  const { held, work, done } = stakes.use()
  const counted = BigInt(client?.pledges?.find(one => one.asset === coin.id)?.total ?? 0)
  const busy = work && !work.error
  return (
    <li className={open ? 'is-open' : ''}>
      <button type="button" className="coin-list__head" aria-expanded={open} onClick={onOpen}>
        <Logo coin={coin} />
        <span><b>{coin.name}</b><small>{coin.network}</small></span>
        <span className="coin-list__end"><b>{counted ? `${shown(counted, coin)} ${coin.symbol}` : `${shown(coin.unit, coin)} ${coin.symbol}`}</b><small>{counted ? 'staked' : '= 100 points a day'}</small></span>
      </button>
      {open && <Actions coin={coin} held={held[coin.id]} work={work?.coin === coin.id ? work : null} done={done?.coin === coin.id ? done : null} busy={busy} ready={Boolean(client?.units)} />}
    </li>
  )
}

const DONE = { stake: 'Staked. It counts from now on.', withdraw: 'Withdrawn. The coins are back in your account.', get: 'Test WBTC has arrived.' }

function Actions({ coin, held, work, done, busy, ready }) {
  const [text, setText] = useState(shown(coin.unit, coin).replace(/,/g, ''))
  if (work && !work.error) return <p className="stake-step" role="status"><i className="spin" />{work.step}…</p>
  if (!held) return <p className="stake-step"><i className="spin" />Looking up your {coin.symbol}…</p>
  if (held.error) return <div className="coin-form"><p className="note">{held.error}</p><button type="button" className="btn btn--small" onClick={() => void look(coin)}>Try again</button></div>
  if (!ready) return <p className="stake-step">Your account needs a stake in LINKIS first.</p>

  const amount = parsed(text, coin), locked = held.until > Date.now()
  const fresh = Boolean(held.isNew), have = fresh ? 10000n * 10n ** 7n : held.balance
  const small = amount !== null && amount < coin.unit, much = amount !== null && amount > have
  const step = by => setText(shown((amount ?? 0n) + by > coin.unit ? (amount ?? 0n) + by : coin.unit, coin, 8).replace(/,/g, ''))
  const poor = coin.id !== 'xlm' && held.ether < GAS
  return (
    <div className="coin-form">
      {work?.error && <p className="note" role="alert">{work.error}</p>}
      {done && <p className="stake-ok" role="status"><Icon name="check" size={16} />{DONE[done.kind]}</p>}
      {poor ? <Fund coin={coin} held={held} /> : (
        <>
          <div className="amount">
            <button type="button" className="icon-btn" aria-label="Less" disabled={busy} onClick={() => step(-coin.unit)}>−</button>
            <label><input inputMode="decimal" aria-label={`Amount in ${coin.symbol}`} value={text} disabled={busy} onChange={event => setText(event.target.value)} /><span>{coin.symbol}</span></label>
            <button type="button" className="icon-btn" aria-label="More" disabled={busy} onClick={() => step(coin.unit)}>+</button>
          </div>
          <small className="muted">
            {fresh ? 'Your Stellar account opens with 10,000 free test XLM.' : `You have ${shown(have, coin)} ${coin.symbol}.`}
            {small && ` The least is ${shown(coin.unit, coin)}.`}
          </small>
          {coin.id === 'usdc' && held.balance < coin.unit && <Fund coin={coin} held={held} />}
          {coin.id === 'btc' && held.balance < coin.unit
            ? <button type="button" className="btn btn--primary btn--wide" disabled={busy} onClick={() => void getTestBtc(coin)}>Get free test WBTC</button>
            : <button type="button" className="btn btn--primary btn--wide" disabled={busy || amount === null || small || much} onClick={() => void stake(coin, amount)}>Stake {amount !== null && !small ? shown(amount, coin, 8) : ''} {coin.symbol}</button>}
          <small className="muted">Locked for 7 days, counted from the last time you add.</small>
        </>
      )}
      {held.staked > 0n && (
        <button type="button" className="btn btn--wide" disabled={busy || locked} onClick={() => void withdraw(coin)}>
          {locked ? `${shown(held.staked, coin)} ${coin.symbol} locked until ${day(held.until)}` : `Withdraw ${shown(held.staked, coin)} ${coin.symbol}`}
        </button>
      )}
    </div>
  )
}

const FREE = {
  gas: ['Sepolia ETH', 'https://cloud.google.com/application/web3/faucet/ethereum/sepolia'],
  usdc: ['test USDC', 'https://faucet.circle.com'],
}

// Where the coins come from when the account has none
function Fund({ coin, held }) {
  const [copied, setCopied] = useState(false)
  const [what, link] = FREE[held.ether < GAS ? 'gas' : coin.id]
  const copy = () => navigator.clipboard.writeText(held.address).then(() => setCopied(true), () => {})
  return (
    <div className="fund">
      <p>Send {what} to your address{held.ether < GAS && coin.id !== 'eth' ? ' first. It pays the network fee' : ''}. Free from <a href={link} target="_blank" rel="noreferrer">this faucet</a>.</p>
      <button type="button" className="text-btn mono" onClick={copy}>{held.address}<Icon name={copied ? 'check' : 'copy'} size={15} /></button>
      <button type="button" className="btn btn--small" onClick={() => void look(coin)}>Check again</button>
    </div>
  )
}
