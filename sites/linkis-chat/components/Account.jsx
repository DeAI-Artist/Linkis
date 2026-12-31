'use client'

import { useRef, useState } from 'react'
import { levelOf } from '@/lib/models'
import { pictures, points } from '@/lib/pictures'
import { session, signer, signOut } from '@/lib/session'
import { stakes } from '@/lib/stake'
import Help from './Help'
import Icon from './Icons'
import SiteLink from './SiteLink'
import { Logos } from './Staking'

const short = address => `${address.slice(0, 6)}…${address.slice(-4)}`

// What the network charges, from its own rules
function Prices() {
  const { market } = session.use()
  const unit = market?.point ?? 1
  const models = (market?.rules?.models ?? []).filter(one => one.tokens && one.id.startsWith('catgpt-')).sort((a, b) => a.tokens.base - b.tokens.base)
  const picture = pictures()
  if (!models.length) return null
  const { input, output } = models[0].tokens
  const per = price => (price / unit / 1000).toLocaleString('en')
  return (
    <p>A question takes points by its tokens, which are pieces of words: {per(input)} for every 1,000 it reads, earlier messages of the chat included, and {per(output)} for every 1,000 it writes. On top of that come {models.map(({ id, tokens }) => `${(tokens.base / unit).toLocaleString('en')} for ${levelOf(id)?.name}`).join(', ')}.{picture && ` A picture takes ${picture.times}.`}</p>
  )
}

export default function Account() {
  const { status, address, client, setup } = session.use()
  const dialog = useRef(null)
  const [key, setKey] = useState('')
  const [copied, setCopied] = useState('')
  const copy = (what, text) => navigator.clipboard.writeText(text).then(() => setCopied(what), () => {})

  if (status !== 'in') return (
    <div className="account">
      <button type="button" className="btn btn--primary btn--wide" disabled={status === 'loading'} onClick={() => session.set({ asking: true })}>Sign in</button>
    </div>
  )
  const units = client?.units ?? 0
  const state = setup && !setup.error ? 'Setting up…' : client?.suspended_until ? 'Paused' : units ? 'Ready' : client ? 'No stake' : 'Connecting…'
  return (
    <div className="account">
      <button type="button" className="account__btn" onClick={() => dialog.current.showModal()}>
        <span className="account__face" style={{ '--hue': parseInt(address.slice(2, 6), 16) % 360 }} />
        <span><b className="mono">{short(address)}</b><small>{state}</small></span>
        <Icon name="more" />
      </button>
      <dialog ref={dialog} className="dialog" aria-labelledby="account-title" onClose={() => { setKey(''); setCopied('') }}
        onClick={event => event.target === dialog.current && dialog.current.close()}>
        <div className="form">
          <div className="dialog__head">
            <h2 id="account-title">Your account</h2>
            <button type="button" className="icon-btn" aria-label="Close" onClick={() => dialog.current.close()}><Icon name="close" /></button>
          </div>
          <dl className="facts">
            <div>
              <dt>Address <Help label="Address"><p>The public name of your account on the network. You can share it. It does not let anyone in.</p></Help></dt>
              <dd><button type="button" className="text-btn mono" onClick={() => copy('address', address)}>{copied === 'address' ? 'Copied' : short(address)}</button></dd>
            </div>
            <div>
              <dt>Staked <Help label="Staked LINKIS"><p>Test LINKIS locked as your deposit. It is yours and has no money value. It can be unlocked after 7 days, but then this account can no longer ask questions.</p></Help></dt>
              <dd>{units ? `${Math.round(Number(client.settled?.staked ?? units * 1e19) / 1e18).toLocaleString('en')} LINKIS` : '–'}</dd>
            </div>
            <div>
              <dt>Priority <Help label="Priority"><p>Instant and Medium have no limit. Priority only counts when all providers are busy: accounts with more staked are answered first. XLM, BTC, ETH and USDC count beside LINKIS.</p></Help></dt>
              <dd>{units ? `${(units + (client.pledged ?? 0)).toLocaleString('en')} unit${units + (client.pledged ?? 0) === 1 ? '' : 's'}` : '–'}</dd>
            </div>
            {client?.today && (
              <div>
                <dt>Today <Help label="Today"><p>Every 10 LINKIS staked give 100 points a day, and other coins add to that.</p><Prices /><p>Questions go on at zero. A picture needs enough points left. High has its own count, which the model menu shows.</p></Help></dt>
                <dd>{points(client.today.left)} of {points(client.today.limit)} points left</dd>
              </div>
            )}
          </dl>
          <button type="button" className="btn btn--wide" onClick={() => { dialog.current.close(); stakes.set({ open: true }) }}><Logos size={22} />Stake other coins</button>
          {key ? (
            <div className="secret secret--key">
              <span className="mono">{key}</span>
              <button type="button" className="text-btn" onClick={() => copy('key', key)}>{copied === 'key' ? 'Copied' : 'Copy'}</button>
            </div>
          ) : (
            <button type="button" className="btn btn--wide" onClick={() => setKey(signer().privateKey)}><Icon name="key" size={16} />Show private key</button>
          )}
          {key && <p className="note">Whoever has this key owns the account. Use it to open the account in a wallet app, and never send it to anyone.</p>}
          <SiteLink className="btn btn--wide">Manage stake on linkis.site <Icon name="link" size={15} /></SiteLink>
          <button type="button" className="btn btn--wide" onClick={() => { dialog.current.close(); void signOut() }}><Icon name="out" size={16} />Sign out</button>
          <p className="muted small">Your chats are saved in this browser only. They stay here when you sign out, and come back when you sign in again.</p>
        </div>
      </dialog>
    </div>
  )
}
