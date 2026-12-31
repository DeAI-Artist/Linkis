'use client'

import { useCallback, useEffect, useRef, useState } from 'react'
import { ask, ATTACHMENTS, pickUp, stop } from '@/lib/ask'
import { chatOf, chats, follow, show } from '@/lib/chats'
import { addedTo, usePictures } from '@/lib/pictures'
import { refresh, resume, session, watchMarket } from '@/lib/session'
import { lookForUpdate, reload, unsentQuestion, update } from '@/lib/update'
import Brands from './Brands'
import Composer from './Composer'
import Help from './Help'
import Icon from './Icons'
import { Answer, Question } from './Message'
import Setup from './Setup'
import Sidebar from './Sidebar'
import SignIn from './SignIn'
import Staking from './Staking'

const IDEAS = [
  ['Explain something', 'Explain how a rainbow forms, in simple words'],
  ['Write for me', 'Write a short, friendly email asking to move a meeting to Friday'],
  ['Learn a language', 'Teach me five useful phrases in Spanish'],
  ['Plan', 'Plan a relaxed weekend in a new city'],
]

const wide = () => matchMedia('(min-width: 860px)').matches

export default function Chat() {
  const { list, current, full } = chats.use()
  const { status, setup, market } = session.use()
  const [text, setText] = useState('')
  const [files, setFiles] = useState([])
  const [drawing, setDrawing] = useState(false)
  const [picture, setPicture] = useState(null) // to be changed
  const [side, setSide] = useState(false)
  const [note, setNote] = useState('')
  const [away, setAway] = useState(false)
  const scroller = useRef(null)
  const chat = list.find(one => one.id === current)
  const messages = chat?.messages ?? []
  const last = messages.at(-1)
  const waiting = last?.state === 'waiting' ? last : null

  const say = useCallback(words => setNote(words), [])
  useEffect(() => {
    if (!note) return
    const timer = setTimeout(() => setNote(''), 6000)
    return () => clearTimeout(timer)
  }, [note])

  useEffect(() => {
    setSide(wide() && localStorage.getItem('linkis:side') !== 'closed')
    void resume()
    const look = () => { void lookForUpdate(); if (!document.hidden) { void watchMarket(); if (session.get().status === 'in' && !session.get().setup) void refresh().catch(() => {}) } }
    void watchMarket()
    const timer = setInterval(look, 30000)
    document.addEventListener('visibilitychange', look)
    const leave = follow()
    return () => { clearInterval(timer); document.removeEventListener('visibilitychange', look); leave() }
  }, [])

  useEffect(() => {
    if (status !== 'in') return
    pickUp()
    const unsent = unsentQuestion()
    if (unsent) ask(chatOf(unsent.chat) ? unsent.chat : null, unsent.text, unsent.kind)
  }, [status])

  // A new version of this page: taken while nobody looks, or with the next question
  const newer = update.use(state => state.ready)
  const free = !text && !files.length && !picture && !waiting && !setup && status !== 'loading'
  useEffect(() => {
    if (!newer || !free) return
    const change = () => { if (document.hidden && !document.querySelector('dialog[open], .edit')) reload() }
    change()
    document.addEventListener('visibilitychange', change)
    return () => document.removeEventListener('visibilitychange', change)
  }, [newer, free])
  useEffect(() => { document.title = chat ? `${chat.title} · linkis.chat` : 'linkis.chat' }, [chat])

  const bottom = useCallback((behavior = 'smooth') => scroller.current?.scrollTo({ top: scroller.current.scrollHeight, behavior }), [])
  useEffect(() => { bottom('instant') }, [current, bottom])
  useEffect(() => { bottom() }, [messages.length, last?.state, bottom])

  const toggle = open => { setSide(open); if (wide()) localStorage.setItem('linkis:side', open ? 'open' : 'closed') }
  const picked = () => { if (!wide()) setSide(false) }

  function send(whole, kind, picture) {
    if (status !== 'in') {
      session.set({ asking: true, held: { text: whole, kind, picture } })
      return
    }
    if (newer && !picture && reload({ chat: current, text: whole, kind })) return
    ask(current, whole, kind, picture)
    clear()
  }

  async function signedIn() {
    const { held } = session.get() // a question written before signing in, or a message of the account before
    if (!held) return
    session.set({ held: null })
    ask(null, held.text, held.kind, held.picture ?? await addedTo(held))
    clear()
  }

  function clear() {
    setText('')
    setFiles([])
    setPicture(null)
    setDrawing(false) // pictures are dear: each is asked for on purpose
  }

  const online = market?.serving?.chat ?? 0
  const pictures = usePictures()
  return (
    <div className={`app ${side ? 'has-side' : ''}`}>
      {side && <Sidebar onClose={() => toggle(false)} onPick={picked} />}
      {side && <button type="button" className="shade" aria-label="Close sidebar" onClick={() => setSide(false)} />}
      <main className="main">
        <header className="top">
          {!side && <button type="button" className="icon-btn" aria-label="Open sidebar" title="Open sidebar" onClick={() => toggle(true)}><Icon name="panel" /></button>}
          {!side && <button type="button" className="icon-btn" aria-label="New chat" title="New chat" onClick={() => show(null)}><Icon name="plus" /></button>}
          <Brands />
          <span className="top__space" />
          {status !== 'in' && <button type="button" className="btn btn--primary btn--small" disabled={status === 'loading'} onClick={() => session.set({ asking: true })}>Sign in</button>}
        </header>

        <div className="scroll" ref={scroller} onScroll={event => { const box = event.currentTarget; setAway(box.scrollHeight - box.scrollTop - box.clientHeight > 160) }}>
          {messages.length ? (
            <div className="thread">
              {messages.map((message, place) => message.role === 'user'
                ? <Question key={message.id} chatId={chat.id} message={message} answerId={messages[place + 1]?.id} busy={Boolean(waiting)} say={say} />
                : <Answer key={message.id} chatId={chat.id} message={message} about={messages[place - 1]?.text} last={place === messages.length - 1} say={say} />)}
            </div>
          ) : setup ? <div className="hello"><Setup /></div> : (
            <div className="hello">
              <h1>What can I help with?</h1>
              <div className="ideas">
                {IDEAS.map(([title, idea]) => <button key={title} type="button" onClick={() => send(idea)}><b>{title}</b><span>{idea}</span></button>)}
              </div>
            </div>
          )}
        </div>

        <footer className="bottom">
          {note && <div className="toast" role="status">{note}</div>}
          {away && <button type="button" className="jump" aria-label="Go to the latest message" onClick={() => bottom()}><Icon name="low" /></button>}
          {full && <p className="note">This browser has no room left for chats. New messages are not saved until you delete some old chats.</p>}
          {market === false && <p className="note">Linkis can&apos;t be reached right now. Check your connection.</p>}
          {market && !online && <p className="note">No provider is online right now, so questions can&apos;t be answered. Please try again in a few minutes.</p>}
          <Composer text={text} setText={setText} files={files} setFiles={setFiles} drawing={drawing} setDrawing={setDrawing} picture={picture} setPicture={setPicture} onSend={send} waiting={waiting} onStop={() => stop(waiting.id)} say={say} />
          <div className="fine">
            Answers can be wrong. The provider can read what you ask.
            <Help label="Who sees my questions?">
              <p>The provider that answers sees your question and what was said before it in the same chat. The network itself only stores a fingerprint, never the text. The node you ask also notes your network address, to count where Linkis is used; only cities and totals are shown.</p>
              <p>Files you add stay in your browser: only the text in them is sent, as part of your question.{ATTACHMENTS && ' A picture you add is first redrawn smaller, without the place where it was taken.'}</p>
              {pictures?.on && <p>Pictures you have made stay on the provider&apos;s computer for up to 7 days.</p>}
              <p>Do not send passwords or private data. Questions that break the content rules are refused, and three in 24 hours pause the account for 3 days.</p>
            </Help>
          </div>
        </footer>
      </main>
      <Staking />
      <SignIn onDone={signedIn} onCancel={() => session.set({ held: null })} />
    </div>
  )
}
