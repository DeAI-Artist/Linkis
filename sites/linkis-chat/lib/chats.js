'use client'

import { clean } from './clean'
import { forget } from './pictures'
import { createStore } from './store'

// Conversations live in this browser only, one localStorage entry each, per account:
//   linkis:chat:<address>:<id> = { id, title, createdAt, updatedAt, messages }
//   message = { id, role: 'user' | 'assistant', text, at }, and for answers
//             { state: 'waiting' | 'done' | 'failed' | 'stopped', job, input, provider, took, score, error }
//             kind: 'image' marks both where a picture was asked for, and images = [{ id, width, height }] the
//             answer, or in the question the one to change; the pictures themselves are in lib/pictures.js
export const chats = createStore({ list: [], current: null, full: false })

let owner = ''
const prefix = () => `linkis:chat:${owner}:`
const newId = () => crypto.randomUUID()

function read(key) {
  try {
    const chat = JSON.parse(localStorage.getItem(key))
    if (!Array.isArray(chat?.messages)) return null
    return { ...chat, messages: chat.messages.map(message => message.role === 'assistant' && message.text ? { ...message, text: clean(message.text) } : message) }
  } catch { return null }
}

function write(chat) {
  try {
    localStorage.setItem(prefix() + chat.id, JSON.stringify(chat))
    chats.set({ full: false })
  } catch {
    chats.set({ full: true }) // nothing is deleted to make room; the page says so
  }
}

const sorted = list => list.toSorted((a, b) => b.updatedAt - a.updatedAt)

export function openChats(address) {
  owner = address
  bringOldChats()
  let keys = []
  try { keys = Object.keys(localStorage).filter(key => key.startsWith(prefix())) } catch { /* no storage */ }
  const list = sorted(keys.map(read).filter(Boolean))
  const wanted = location.hash.slice(1)
  chats.set({ list, current: list.some(chat => chat.id === wanted) ? wanted : null })
}

export function closeChats() {
  owner = ''
  chats.set({ list: [], current: null })
  history.replaceState(null, '', location.pathname)
}

// The site before this one kept its chats in this browser too. The first account that
// signs in gets a copy of them; the originals stay where they are.
function bringOldChats() {
  try {
    if (localStorage.getItem('linkis:old-chats')) return
    for (const { id, title, createdAt, updatedAt } of JSON.parse(localStorage.getItem('catgpt:chats:v1') ?? '[]')) {
      const old = JSON.parse(localStorage.getItem('catgpt:chat:v1:' + id) ?? '[]')
      const messages = old.map(({ id: messageId, role, parts }) => ({
        id: messageId ?? newId(), role, at: Date.parse(updatedAt) || Date.now(),
        text: (parts ?? []).filter(part => part.type === 'text').map(part => part.text).join('\n'),
        ...(role === 'assistant' && { state: 'done' }),
      })).filter(message => message.text && (message.role === 'user' || message.role === 'assistant'))
      if (messages.length) write({ id, title, createdAt: Date.parse(createdAt) || Date.now(), updatedAt: Date.parse(updatedAt) || Date.now(), messages })
    }
    localStorage.setItem('linkis:old-chats', '1')
  } catch { /* nothing to bring */ }
}

// Another tab changed a chat
export function follow() {
  const changed = event => {
    if (!owner || !event.key?.startsWith(prefix())) return
    const id = event.key.slice(prefix().length), chat = event.newValue && read(event.key)
    chats.set(({ list, current }) => ({
      list: sorted([...list.filter(one => one.id !== id), ...(chat ? [chat] : [])]),
      current: !chat && current === id ? null : current,
    }))
  }
  const moved = () => {
    const id = location.hash.slice(1)
    chats.set(({ list }) => ({ current: list.some(chat => chat.id === id) ? id : null }))
  }
  addEventListener('storage', changed)
  addEventListener('hashchange', moved)
  return () => { removeEventListener('storage', changed); removeEventListener('hashchange', moved) }
}

export function show(id) {
  chats.set({ current: id })
  history.replaceState(null, '', id ? '#' + id : location.pathname)
}

export const chatOf = id => chats.get().list.find(chat => chat.id === id)
export const messageOf = (chatId, messageId) => chatOf(chatId)?.messages.find(message => message.id === messageId)

function change(id, edit, moves = false) {
  const chat = chatOf(id)
  if (!chat) return
  const next = { ...chat, ...edit(chat), ...(moves && { updatedAt: Date.now() }) }
  chats.set(({ list }) => ({ list: sorted(list.map(one => one.id === id ? next : one)) }))
  write(next)
}

export const rename = (id, title) => change(id, () => ({ title: title.trim().slice(0, 80) || 'New chat' }))

export function remove(id) {
  try { localStorage.removeItem(prefix() + id) } catch { /* no storage */ }
  forget(chatOf(id)?.messages ?? [])
  chats.set(({ list }) => ({ list: list.filter(chat => chat.id !== id) }))
  if (chats.get().current === id) show(null)
}

export const patchMessage = (chatId, messageId, patch) => change(chatId, chat => ({
  messages: chat.messages.map(message => message.id === messageId ? { ...message, ...patch } : message),
}))

// Adds a question and the place for its answer. Returns where both are.
export function addQuestion(chatId, text, kind) {
  const at = Date.now()
  const question = { id: newId(), role: 'user', text, at, kind }
  const answer = { id: newId(), role: 'assistant', text: '', at, state: 'waiting', kind }
  if (!chatOf(chatId)) {
    chatId = newId()
    // Named after the visitor's own words, not after the files before them
    const title = text.replace(/^File: .*\n(?:\(.*\)\n)?(`{3,})\n[\s\S]*?\n\1(?=\n|$)/gm, '').replace(/\s+/g, ' ').trim()
    const chat = { id: chatId, title: title.length > 48 ? title.slice(0, 47) + '…' : title, createdAt: at, updatedAt: at, messages: [question, answer] }
    chats.set(({ list }) => ({ list: [chat, ...list] }))
    write(chat)
    show(chatId)
  } else change(chatId, chat => ({ messages: [...chat.messages, question, answer] }), true)
  return { chatId, questionId: question.id, messageId: answer.id }
}

// Asks the question before this answer again; what came after it goes
export function restart(chatId, messageId, text) {
  const id = newId()
  change(chatId, chat => {
    const place = chat.messages.findIndex(message => message.id === messageId)
    const before = chat.messages.slice(0, place), { kind } = chat.messages[place]
    forget(chat.messages.slice(place))
    if (text !== undefined) before[before.length - 1] = { ...before.at(-1), text }
    return { messages: [...before, { id, role: 'assistant', text: '', at: Date.now(), state: 'waiting', kind }] }
  }, true)
  return { chatId, messageId: id }
}

export function asMarkdown(chat) {
  const said = chat.messages.filter(message => message.text || message.images)
    .map(message => `**${message.role === 'user' ? 'You' : message.provider ?? 'Answer'}**\n\n${message.text || '*A picture*'}`)
  return `# ${chat.title}\n\n${said.join('\n\n---\n\n')}\n`
}
