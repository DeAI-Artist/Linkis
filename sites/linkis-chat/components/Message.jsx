'use client'

import dynamic from 'next/dynamic'
import { memo, useState } from 'react'
import { again, goOn, live, plan, rate, tooLong } from '@/lib/ask'
import { challenge } from '@/lib/dispute'
import { levelOf, modelName } from '@/lib/models'
import { pictures, usedUp } from '@/lib/pictures'
import { session } from '@/lib/session'
import Dispute from './Dispute'
import Help from './Help'
import Icon from './Icons'
import Picture from './Picture'
import Progress from './Progress'
import Setup from './Setup'

const Markdown = dynamic(() => import('./Markdown'), { loading: () => <p className="muted">…</p> })

// Whether the day still has room for another picture. Asking again without it would lose the place of this one.
function enough({ kind }, say) {
  const now = kind === 'image' && pictures()
  if (now && now.left === 0) say(usedUp(now))
  return !now || now.left !== 0
}

// 1.84 points (412 tokens in, 320 out). A picture has one price, whatever its tokens.
const spent = ({ points, usage, images }) => `${points.toLocaleString('en', { maximumFractionDigits: 2 })} points${usage && !images ? ` (${(usage.input_tokens ?? 0).toLocaleString('en')} tokens in, ${(usage.output_tokens ?? 0).toLocaleString('en')} out)` : ''}`

export const Question = memo(function Question({ chatId, message, answerId, busy, say }) {
  const [draft, setDraft] = useState(null)
  if (draft !== null) return (
    <form className="edit" onSubmit={event => { event.preventDefault(); if (tooLong(draft.trim())) return say(tooLong(draft.trim())); if (draft.trim() && enough(message, say)) { again(chatId, answerId, draft.trim()); setDraft(null) } }}>
      <textarea value={draft} autoFocus aria-label="Edit your message" rows={Math.min(draft.split('\n').length + 1, 10)} onChange={event => setDraft(event.target.value)} />
      <div className="row">
        <button type="button" className="btn btn--small" onClick={() => setDraft(null)}>Cancel</button>
        <button type="submit" className="btn btn--small btn--primary">Send</button>
      </div>
    </form>
  )
  return (
    <article className="question">
      {message.kind === 'image' && <span className="tag">Image</span>}
      {message.images?.map(image => <Picture key={image.id} {...image} about={message.text} />)}
      <div className="question__text">{message.text}</div>
      <div className="tools">
        <Copy text={message.text} />
        {answerId && !busy && <button type="button" className="icon-btn" aria-label="Edit" title="Edit and ask again" onClick={() => setDraft(message.text)}><Icon name="edit" size={16} /></button>}
      </div>
    </article>
  )
})

export const Answer = memo(function Answer({ chatId, message, about, last, say }) {
  if (message.state === 'waiting') return <article className="answer"><Waiting id={message.id} picture={message.kind === 'image'} /></article>
  return (
    <article className="answer">
      {message.text && <Markdown text={message.text} />}
      {message.images?.map(image => <Picture key={image.id} {...image} about={about} />)}
      {message.cut && <p className="note">This answer ended early, so the rest of it is missing.{last && <> <button type="button" className="text-btn" onClick={() => goOn(chatId)}>Continue</button></>}</p>}
      {message.state === 'failed' && <p className="note" role="alert">{message.error}</p>}
      {message.state === 'stopped' && <p className="muted">{message.kind === 'image' ? 'You stopped waiting for this picture. If it is made, it still counts for today.' : 'You stopped waiting for this answer.'}</p>}
      {message.dispute && <Dispute {...message.dispute} provider={message.provider} onChallenge={() => challenge(chatId, message.id)} />}
      <div className="tools">
        {message.text && <Copy text={message.text} />}
        {(last || message.state !== 'done') && <button type="button" className="icon-btn" aria-label={message.images ? 'Make another one' : 'Ask again'} title={message.images ? 'Make another one' : 'Ask again'} onClick={() => enough(message, say) && again(chatId, message.id)}><Icon name="redo" size={16} /></button>}
        {message.state === 'done' && message.job && <Rating chatId={chatId} message={message} say={say} />}
        {message.provider && <span className="muted small">{[message.provider, message.images ? 'Image' : [modelName(message.by), levelOf(message.model)?.name].filter(Boolean).join(' ')].filter(Boolean).join(' · ')}{message.took ? ` · ${Math.round(message.took / 1000)} s` : ''}{message.points ? ` · ${spent(message)}` : ''}</span>}
      </div>
    </article>
  )
})

function Copy({ text }) {
  const [copied, setCopied] = useState(false)
  const copy = () => navigator.clipboard.writeText(text).then(() => { setCopied(true); setTimeout(() => setCopied(false), 1500) }, () => {})
  return <button type="button" className="icon-btn" aria-label="Copy" title="Copy" onClick={copy}><Icon name={copied ? 'check' : 'copy'} size={16} /></button>
}

function Rating({ chatId, message, say }) {
  const [open, setOpen] = useState(false)
  const [saving, setSaving] = useState(0)
  const score = message.score ?? saving
  if (!open && !score) return <button type="button" className="icon-btn" aria-label="Rate this answer" title="Rate this answer" onClick={() => setOpen(true)}><Icon name="star" size={16} /></button>
  async function choose(stars) {
    setSaving(stars)
    try { await rate(chatId, message.id, stars) } catch (problem) { say(problem.message) }
    setSaving(0)
  }
  return (
    <span className={`stars ${saving ? 'is-saving' : ''}`} role="group" aria-label={score ? `Rated ${score} of 5` : 'Rate this answer'}>
      {[1, 2, 3, 4, 5].map(stars => (
        <button key={stars} type="button" className={stars <= score ? 'is-on' : ''} disabled={Boolean(score)} aria-label={`${stars} of 5`} onClick={() => void choose(stars)}><Icon name="star" size={16} /></button>
      ))}
    </span>
  )
}

const STAGES = {
  sending: {
    title: () => 'Sending your question',
    help: () => <p>Your browser signs the question with your key, and the network notes that it was asked. Only a fingerprint of it is written down, never the text. This takes a few seconds and costs nothing.</p>,
  },
  queued: {
    title: ahead => ahead ? `Waiting in line · ${ahead} ahead of you` : 'Waiting in line · you are next',
    help: () => <p>Each provider answers a few questions at a time, and all of them are busy now. Accounts with more staked LINKIS go first, and stronger models take longer to come up. Keep this page open and yours is sent automatically.</p>,
  },
  answering: {
    title: (_, provider, picture) => picture ? `${provider} is making your picture` : `${provider} is writing the answer`,
    help: provider => <p>Your question went from your browser straight to {provider}, an independent provider that the network drew at random. The answer comes back in one piece, so nothing shows until it is complete.</p>,
  },
}

function Waiting({ id, picture }) {
  const now = live.use(all => all[id])
  const setup = session.use(state => state.setup)
  if (now?.stage === 'setup' && setup) return <Setup queued />
  const stage = STAGES[now?.stage] ? now.stage : 'sending'
  if (!now) return <p className="muted">Waiting for the answer…</p>
  const { steps, index } = plan({ ...now, stage })
  return (
    <div className="waiting" aria-live="polite">
      <div className="waiting__head">
        <i className="spin" /><span>{STAGES[stage].title(now.ahead, now.provider, picture)}</span>
        <Help label="What is happening?">{STAGES[stage].help(now.provider)}</Help>
      </div>
      <Progress steps={steps} index={index} since={now.since} started={now.started} label="Answer" />
    </div>
  )
}
