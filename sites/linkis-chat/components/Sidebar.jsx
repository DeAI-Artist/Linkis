'use client'

import { useState } from 'react'
import { asMarkdown, chats, remove, rename, show } from '@/lib/chats'
import { session } from '@/lib/session'
import Account from './Account'
import Icon from './Icons'
import Menu from './Menu'

const DAY = 86400000
function groups(list) {
  const today = new Date().setHours(0, 0, 0, 0)
  const names = [['Today', today], ['Yesterday', today - DAY], ['Previous 7 days', today - 7 * DAY], ['Older', -Infinity]]
  const found = new Map()
  for (const chat of list) {
    const [name] = names.find(([, from]) => chat.updatedAt >= from)
    found.set(name, [...(found.get(name) ?? []), chat])
  }
  return [...found]
}

function download(chat) {
  const link = document.createElement('a')
  link.href = URL.createObjectURL(new Blob([asMarkdown(chat)], { type: 'text/markdown' }))
  link.download = chat.title.replace(/[^\p{L}\p{N} _-]/gu, '').trim().slice(0, 60) + '.md'
  link.click()
  setTimeout(() => URL.revokeObjectURL(link.href), 10000)
}

export default function Sidebar({ onClose, onPick }) {
  const { list, current } = chats.use()
  const status = session.use(now => now.status)
  const [search, setSearch] = useState('')
  const [editing, setEditing] = useState(null)
  const wanted = search.trim().toLowerCase()
  const found = wanted ? list.filter(chat => chat.title.toLowerCase().includes(wanted) || chat.messages.some(message => message.text.toLowerCase().includes(wanted))) : list

  return (
    <aside className="sidebar" aria-label="Chats">
      <div className="sidebar__top">
        <span className="brand"><img src="/mark.svg" alt="" width={26} height={26} />linkis<b>.chat</b></span>
        <button type="button" className="icon-btn" onClick={onClose} aria-label="Close sidebar" title="Close sidebar"><Icon name="panel" /></button>
      </div>
      <button type="button" className="side-btn" onClick={() => { show(null); onPick() }}><Icon name="plus" />New chat</button>
      {list.length > 0 && (
        <label className="side-search">
          <Icon name="search" size={16} />
          <input type="search" placeholder="Search chats" aria-label="Search chats" value={search} onChange={event => setSearch(event.target.value)} />
        </label>
      )}
      <nav className="sidebar__list">
        {groups(found).map(([name, some]) => (
          <section key={name}>
            <h3>{name}</h3>
            {some.map(chat => editing === chat.id ? (
              <input
                key={chat.id} className="side-rename" aria-label="Chat name" defaultValue={chat.title} autoFocus onFocus={event => event.target.select()}
                onBlur={event => { rename(chat.id, event.target.value); setEditing(null) }}
                onKeyDown={event => {
                  if (event.nativeEvent.isComposing) return
                  if (event.key === 'Enter') event.target.blur()
                  if (event.key === 'Escape') { event.target.value = chat.title; event.target.blur() }
                }}
              />
            ) : (
              <div key={chat.id} className={`side-chat ${chat.id === current ? 'is-on' : ''}`}>
                <button type="button" className="side-chat__open" aria-current={chat.id === current ? 'page' : undefined} onClick={() => { show(chat.id); onPick() }}>
                  {chat.messages.at(-1)?.state === 'waiting' && <i className="spin" />}<span>{chat.title}</span>
                </button>
                <Menu label={`Options for ${chat.title}`} button={<Icon name="more" size={17} />}>
                  <button type="button" onClick={() => setEditing(chat.id)}><Icon name="edit" size={16} />Rename</button>
                  <button type="button" onClick={() => download(chat)}><Icon name="down" size={16} />Download</button>
                  <button type="button" className="is-danger" onClick={() => confirm(`Delete “${chat.title}”? This cannot be undone.`) && remove(chat.id)}><Icon name="trash" size={16} />Delete</button>
                </Menu>
              </div>
            ))}
          </section>
        ))}
        {status === 'in' && !found.length && <p className="muted small">{wanted ? 'No chat matches.' : 'Your chats will appear here.'}</p>}
        {status === 'out' && <p className="muted small">Sign in to see the chats saved in this browser.</p>}
      </nav>
      <Account />
    </aside>
  )
}
