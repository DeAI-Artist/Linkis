'use client'

import { useState } from 'react'
import { unsent } from '@/lib/ask'
import { begin, SETUP, session, signOut } from '@/lib/session'
import Help from './Help'
import Icon from './Icons'
import Progress from './Progress'
import SiteLink from './SiteLink'

const STEPS = {
  account: {
    title: 'Create your account',
    help: 'Your password was turned into a private key, here in your browser. That key is your account. It was not sent to anyone, which is also why nobody can reset your password.',
  },
  tokens: {
    title: 'Receive 10 test LINKIS',
    help: 'LINKIS is the token that opens this network. These are test tokens: they are a gift, they cost you nothing, and they have no money value.',
  },
  stake: {
    title: 'Stake them for you',
    help: 'Staking means locking tokens as a deposit in a public contract. The deposit is in your name and stays yours. While it is there you can ask as many questions as you like. Nothing is spent when you ask.',
  },
  confirm: {
    title: 'Wait for the network to confirm',
    help: 'Several independent computers check the deposit before they accept it, so nobody can fake one. This check takes most of the time here. After it, your account is ready for good.',
  },
}

export default function Setup({ queued = false }) {
  const setup = session.use(now => now.setup)
  if (!setup) return null
  if (setup.error) return <SetupProblem error={setup.error} />
  const current = SETUP[setup.step]
  return (
    <section className="setup" aria-live="polite">
      <header className="setup__head">
        <h2>{current ? 'Setting up your account' : 'Your account is ready'}</h2>
        <Help label="Why does this take a minute?">
          <p>This is a <b>one-time setup</b>. You will not see it again when you come back.</p>
          <p>Linkis is not run by one company, so there is no central list of accounts. Yours is written to a public blockchain instead: a shared record that many computers keep and check together. Writing to it takes about a minute.</p>
          <p>It is free, and you do not have to do anything.</p>
        </Help>
      </header>
      <p className="muted">One-time setup, free. {queued ? 'Your question is sent as soon as it is done.' : 'You can write your first question while you wait.'}</p>
      <Progress steps={SETUP} index={setup.step} since={setup.since} started={setup.started} label="Account setup" />
      <ol className="steps">
        {SETUP.map(({ key }, place) => {
          const state = place < setup.step ? 'done' : place === setup.step ? 'now' : 'next'
          return (
            <li key={key} className={`steps__${state}`} aria-current={state === 'now' ? 'step' : undefined}>
              <span className="steps__mark">{state === 'done' ? <Icon name="check" size={13} /> : state === 'now' ? <i className="spin" /> : null}</span>
              <span>{STEPS[key].title}</span>
              <Help label={STEPS[key].title}><p>{STEPS[key].help}</p></Help>
            </li>
          )
        })}
      </ol>
    </section>
  )
}

function SetupProblem({ error }) {
  const address = session.use(now => now.address)
  const [copied, setCopied] = useState(false)
  const copy = () => navigator.clipboard.writeText(address).then(() => setCopied(true), () => {})
  async function other() {
    const held = unsent()
    await signOut()
    session.set({ asking: true, held })
  }
  if (error.code === 'network' || error.code === 'used') return (
    <section className="setup" role="alert">
      <header className="setup__head">
        <h2>{error.code === 'network' ? 'This network already has an account' : 'This account has no stake'}</h2>
        <Help label="Why is there only one?">
          <p>The free test tokens are limited to <b>one account for each internet connection</b>, so that nobody can collect them with many accounts.</p>
          <p>People who share your Wi-Fi share this limit with you.</p>
        </Help>
      </header>
      {error.code === 'network' ? (
        <p className="muted">
          The free tokens for your internet connection went to account <span className="mono">{error.boundTo}</span>. If that is yours, sign in with its password.
        </p>
      ) : (
        <p className="muted">It has had its free tokens before, and they are no longer staked. Stake LINKIS again to ask questions.</p>
      )}
      <div className="row">
        {error.code === 'network' && <button type="button" className="btn btn--primary" onClick={other}>Use another password</button>}
        <SiteLink className="btn">Stake your own LINKIS <Icon name="link" size={15} /></SiteLink>
        <button type="button" className="btn" onClick={() => void begin()}>Check again</button>
      </div>
      <p className="muted small">Your address: <button type="button" className="text-btn mono" onClick={copy}>{copied ? 'Copied' : `${address.slice(0, 8)}…${address.slice(-6)}`}</button></p>
    </section>
  )
  return (
    <section className="setup" role="alert">
      <header className="setup__head"><h2>Setup is not finished yet</h2></header>
      <p className="muted">{error.text}</p>
      <div className="row"><button type="button" className="btn btn--primary" onClick={() => void begin()}>Try again</button></div>
    </section>
  )
}
