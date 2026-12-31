'use client'

import { useState } from 'react'
import { session } from '@/lib/session'
import Help from './Help'

const number = value => (value ?? 0).toLocaleString('en')
const tokens = ({ input, output }) => `${number(input)} tokens in and ${number(output)} out`

const DECIDED = {
  UPHELD: ({ provider, real, reward }) => `You were right. The network ${real ? `counted ${tokens(real)}` : 'found two different signed reports'}. This question costs you nothing${reward ? `, and ${number(reward)} LINKIS from ${provider}'s bond are on their way to your account` : ''}.`,
  CORRECTED: ({ real }) => `The count was slightly too high. It is now ${tokens(real)}, and you only pay for that.`,
  REJECTED: () => 'The network counted again and the provider was right. Your deposit is gone.',
  DELIVERED: () => 'The provider showed the answer to the network, so here it is. Nobody lost anything.',
  UNDELIVERED: () => 'The provider could not show this answer within a day. It is not paid for it, and it costs you nothing.',
  UNDECIDED: () => 'The network did not decide in time. You keep your deposit.',
}

// What this page found wrong with what a provider reported, and what became of it
export default function Dispute({ ground, state, said, real, until, reward, error, provider = 'The provider', onChallenge }) {
  const [sure, setSure] = useState(false)
  const staked = session.use(now => now.client?.units ?? 0)
  const deposit = session.use(now => Number(BigInt(now.market?.rules?.challenges?.deposit ?? 10n ** 18n) / 10n ** 15n) / 1000)
  if (DECIDED[state]) return <p className="dispute" role="status">{DECIDED[state]({ provider, real, reward })}</p>
  if (state !== 'found') return (
    <p className="dispute" role="status"><i className="spin" />{ground === 'delivery' ? `Waiting for ${provider} to show this answer. It has a day to do so; this page can be closed.` : 'The network is counting again. This takes about half a minute.'}</p>
  )
  if (Date.now() > until) return null
  return (
    <div className="dispute">
      <p>
        {ground === 'count' && `${provider} reported ${tokens(said)}. This page counts ${number(real.input)} in and ${number(real.output)} out.`}
        {ground === 'receipt' && `${provider} told the network something else than it signed for here.`}
        {ground === 'delivery' && 'You can ask the network for it.'}
        {' '}
        <Help label={ground === 'delivery' ? 'Asking the network' : 'Challenging a count'}>
          {ground === 'delivery'
            ? <p>The provider then has a day to show the answer to the network&apos;s coordinator nodes, and you get it from them. If it cannot, it is not paid and you pay nothing. Asking costs nothing.</p>
            : <><p>{ground === 'count' ? 'The coordinator nodes each count the tokens again and vote. They get your question and the answer encrypted, keep them in memory only and then forget them; neither is ever written to the chain.' : 'Both reports are signed by the provider, so the network can see for itself.'}</p>
              <p>If you are right, the question is free, the provider is fined out of its bond, and a tenth of the fine is yours. If you are wrong, you lose a deposit of {deposit} LINKIS.</p></>}
        </Help>
      </p>
      {error && <p role="alert">{error}</p>}
      {sure ? (
        <div className="row">
          <span className="small">{ground === 'count' ? `If you are wrong, you lose ${deposit} LINKIS${staked === 1 ? ', and this account then has too little staked to ask questions' : ''}.` : ''}</span>
          <button type="button" className="btn btn--small" onClick={() => setSure(false)}>Cancel</button>
          <button type="button" className="btn btn--small btn--primary" onClick={() => { setSure(false); void onChallenge() }}>{ground === 'delivery' ? 'Ask the network' : 'Challenge'}</button>
        </div>
      ) : <button type="button" className="btn btn--small" onClick={() => setSure(true)}>{ground === 'delivery' ? 'Get this answer' : 'Challenge this count'}</button>}
    </div>
  )
}
