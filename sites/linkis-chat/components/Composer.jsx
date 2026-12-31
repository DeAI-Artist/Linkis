'use client'

import { useEffect, useRef, useState } from 'react'
import { ATTACHMENTS, FILE, tooLong } from '@/lib/ask'
import { fromUrl, usedUp, usePictures } from '@/lib/pictures'
import { session } from '@/lib/session'
import Icon from './Icons'
import Models from './Models'

// Files are read here, in the browser; see lib/files. What they refuse says why.
const why = (file, error) => `${file.name}: ${error.name === 'AttachmentError' ? error.message : 'The file could not be read.'}`

export default function Composer({ text, setText, files, setFiles, drawing, setDrawing, picture, setPicture, onSend, waiting, onStop, say }) {
  const box = useRef(null)
  const picker = useRef(null)
  const [over, setOver] = useState(false)
  const [reading, setReading] = useState(0)
  const paused = session.use(now => now.client?.suspended_until || 0)
  const setup = session.use(now => Boolean(now.setup && !now.setup.error))
  const pictures = usePictures()
  const draws = Boolean(drawing && pictures?.on && pictures.left !== 0)

  useEffect(() => {
    box.current.style.height = 'auto'
    box.current.style.height = `${Math.min(box.current.scrollHeight, 220)}px`
  }, [text])

  const whole = [...files.map(file => file.part), text.trim()].filter(Boolean).join('\n\n')
  const canSend = Boolean(text.trim()) && !waiting && !paused && !reading

  async function add(list) {
    const chosen = [...list]
    if (!chosen.length) return
    if (draws && !ATTACHMENTS) return say('A picture is made from a description in words, so files cannot be added.')
    if (draws && chosen.length > 1) say('One picture can be changed at a time.')
    setReading(now => now + 1)
    for (const file of draws ? chosen.slice(0, 1) : chosen) await (draws ? addPicture : addFile)(file)
    setReading(now => now - 1)
    box.current?.focus()
  }

  async function addFile(file) {
    try {
      const [{ kindOf }, { asPartOfQuestion, readAttachment }] = await Promise.all([import('@/lib/files/attachment-core'), import('@/lib/files/read-attachment')])
      if (!ATTACHMENTS && kindOf(file.name) !== 'text') return say(`${file.name}: only text files can be added for now.`)
      const read = await readAttachment(file, { limit: FILE, pdfjs: () => import('pdfjs-dist/legacy/build/pdf.mjs') })
      setFiles(now => [...now.filter(one => one.name !== read.name), { name: read.name, part: asPartOfQuestion(read), notes: read.notes }])
    } catch (error) {
      say(ATTACHMENTS && error.code === 'picture' && pictures?.on ? 'To change a picture, press Image first and add it there.' : why(file, error))
    }
  }

  async function addPicture(file) {
    try {
      const { readPicture } = await import('@/lib/files/read-picture')
      const { name, url, width, height } = await readPicture(file)
      setPicture({ name, url, width, height, blob: fromUrl(url) })
    } catch (error) { say(why(file, error)) }
  }

  function send(event) {
    event?.preventDefault()
    if (!canSend) return
    if (tooLong(whole)) return say(tooLong(whole))
    onSend(whole, ...(draws ? ['image', picture] : []))
  }

  function draw() {
    if (pictures.left === 0) return say(usedUp(pictures))
    if (files.length) return say('Files cannot go with a picture. Please remove them first.')
    setPicture(null)
    setDrawing(!draws)
    box.current.focus()
  }

  return (
    <form className={`composer ${over ? 'is-over' : ''}`} onSubmit={send}
      onDragOver={event => { event.preventDefault(); setOver(true) }} onDragLeave={() => setOver(false)}
      onDrop={event => { event.preventDefault(); setOver(false); void add(event.dataTransfer.files) }}>
      {(files.length > 0 || reading > 0 || (draws && picture)) && (
        <ul className="files">
          {draws && picture && (
            <li className="files__picture"><img src={picture.url} alt="" /><span>{picture.name}</span>
              <button type="button" aria-label={`Remove ${picture.name}`} onClick={() => setPicture(null)}><Icon name="close" size={13} /></button>
            </li>
          )}
          {files.map(file => (
            <li key={file.name}><Icon name="file" size={15} /><span>{file.name}</span>
              <button type="button" aria-label={`Remove ${file.name}`} onClick={() => setFiles(now => now.filter(one => one !== file))}><Icon name="close" size={13} /></button>
            </li>
          ))}
          {reading > 0 && <li><i className="spin" /><span>Reading…</span></li>}
        </ul>
      )}
      {files.length > 0 && (
        <div className="files__notes">
          {files.filter(file => file.notes.length).map(file => <p key={file.name}><b>{file.name}</b> {file.notes.join(' ')}</p>)}
          <p>Each further question in this chat sends the {files.length > 1 ? 'files' : 'file'} again and takes points for it.</p>
        </div>
      )}
      <textarea
        ref={box} rows={1} value={text} disabled={paused > 0} aria-label="Your message" autoFocus
        placeholder={paused ? `You can ask again on ${new Date(paused).toLocaleString()}` : setup && !waiting ? 'Write your first question. It is sent as soon as setup is done.' : draws ? picture ? 'Say what to change' : ATTACHMENTS ? 'Describe a picture, or add one to change' : 'Describe the picture' : 'Ask anything'}
        onChange={event => setText(event.target.value)}
        onKeyDown={event => {
          if (event.key !== 'Enter' || event.shiftKey || event.nativeEvent.isComposing || matchMedia('(pointer: coarse)').matches) return
          event.preventDefault()
          send()
        }}
        onPaste={event => { if (event.clipboardData.files.length) { event.preventDefault(); void add(event.clipboardData.files) } }}
      />
      <div className="composer__row">
        <input ref={picker} type="file" multiple={!draws} accept={draws ? 'image/png,image/jpeg,image/webp' : undefined} hidden onChange={event => { void add([...event.target.files]); event.target.value = '' }} />
        {(ATTACHMENTS || !draws) && <button type="button" className="icon-btn" aria-label={draws ? 'Add a picture to change' : 'Add files'} title={draws ? 'Add a picture to change (up to 15 MB)' : ATTACHMENTS ? 'Add PDF, Word, Excel, PowerPoint or text files (up to 10 MB)' : 'Add a text file'} onClick={() => picker.current.click()}><Icon name="clip" /></button>}
        {pictures?.on && <button type="button" className={`draw ${draws ? 'is-on' : ''}`} aria-pressed={draws} title={draws ? 'Back to questions' : ATTACHMENTS ? 'Make or change a picture' : 'Make a picture'} onClick={draw}><Icon name="image" />Image{draws && <Icon name="close" size={13} />}</button>}
        <span className="top__space" />
        {draws ? <span className="draw__cost"><b>{pictures.times}<span> points</span></b>{pictures.left !== null && ` · ${pictures.left} left today`}</span> : <Models />}
        {waiting
          ? <button type="button" className="send" aria-label="Stop waiting" title="Stop waiting" onClick={onStop}><Icon name="stop" /></button>
          : <button type="submit" className="send" aria-label="Send" title="Send" disabled={!canSend}><Icon name="send" /></button>}
      </div>
    </form>
  )
}
