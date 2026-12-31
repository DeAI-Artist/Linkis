'use client'

import { memo, useRef, useState } from 'react'
import ReactMarkdown from 'react-markdown'
import rehypeHighlight from 'rehype-highlight'
import rehypeKatex from 'rehype-katex'
import remarkBreaks from 'remark-breaks'
import remarkGfm from 'remark-gfm'
import remarkMath from 'remark-math'
import 'katex/dist/katex.min.css'
import { blockOf, build, isCut, plan, save } from '@/lib/files/answer-files'
import fileNames from '@/lib/file-names'
import Icon from './Icons'

// ChatGPT writes maths as \( \) and \[ \], and new lines in tables as <br>. Outside of code, which is
// matched first and left alone, the first two become $$ and the last a line break.
const PARTS = /(?:^|\n)[ \t>]*(?:(`{3,})[^`\n]*(?=\n|$)|(~{3,})[^\n]*)[\s\S]*?(?:\n[ \t>]*(?:\1\2)[`~]*[ \t]*(?=\n|$)|$)|(`+)(?!`)[^\n]*?[^`\n]\3(?!`)|\\\[([\s\S]+?)\\\]|\\\(([\s\S]+?)\\\)|<br\s*\/?>/gi
const prepared = text => text.replace(PARTS, (all, _1, _2, _3, block, inline) =>
  block ? `\n$$\n${block.trim()}\n$$\n` : inline ? `$$${inline.trim()}$$` : /^<br/i.test(all) ? '&#10;' : all)

// Every block can be saved. One with a name is a file the visitor asked for: lib/files makes the
// Excel, Word, PDF or PowerPoint file out of its text, here in the browser.
function Code({ children, node }) {
  const block = useRef(null)
  const made = useRef(null) // so that the same file is made only once
  const [copied, setCopied] = useState(false)
  const [notes, setNotes] = useState([])
  const [busy, setBusy] = useState(false)
  const [open, setOpen] = useState(false)
  const { title, language } = blockOf(node)
  function copy() {
    navigator.clipboard.writeText(block.current.textContent).then(() => { setCopied(true); setTimeout(() => setCopied(false), 1500) }, () => {})
  }
  const { name, make } = plan(title, language)
  async function download() {
    setBusy(true)
    try {
      const now = blockOf(node)
      if (make === 'python' && made.current?.text !== now.text) setNotes(['Making the file here in your browser. The first one can take a minute.'])
      if (made.current?.text !== now.text) made.current = { text: now.text, file: await build(now) }
      save(made.current.file)
      setNotes(made.current.file.notes)
    } catch (problem) { setNotes([problem.message]) }
    setBusy(false)
  }
  return (
    <div className="code">
      <div className="code__head">
        <span className={title ? 'code__name' : ''}>{title ? name : language || 'text'}</span>
        {make === 'python' && <button type="button" className="text-btn" aria-expanded={open} onClick={() => setOpen(!open)}>{open ? 'Hide script' : 'Show script'}</button>}
        <button type="button" className="text-btn" onClick={copy}><Icon name={copied ? 'check' : 'copy'} size={14} />{copied ? 'Copied' : 'Copy'}</button>
        <button type="button" className="text-btn" disabled={busy} onClick={download}><Icon name="down" size={14} />{busy ? 'Making…' : 'Download'}</button>
      </div>
      {notes.length > 0 && <p className="code__note" role="status">{notes.join(' ')}</p>}
      <pre ref={block} hidden={make === 'python' && !open}>{children}</pre>
    </div>
  )
}

// What providers send is not trusted: no HTML is let through, and pictures are links until opened
const parts = {
  pre: Code,
  a: ({ href, children }) => <a href={href} target="_blank" rel="noopener noreferrer nofollow">{children}</a>,
  img: ({ src, alt }) => <a href={src} target="_blank" rel="noopener noreferrer nofollow">{alt || 'Open picture'}</a>,
  table: ({ children }) => <div className="table"><table>{children}</table></div>,
}

export default memo(function Markdown({ text }) {
  return (
    <div className="md">
      <ReactMarkdown
        components={parts}
        remarkPlugins={[[remarkGfm, { singleTilde: false }], remarkBreaks, [remarkMath, { singleDollarTextMath: false }], fileNames]}
        rehypePlugins={[[rehypeHighlight, { detect: false }], [rehypeKatex, { throwOnError: false }]]}
      >
        {prepared(text)}
      </ReactMarkdown>
      {isCut(text) && /```|~~~/.test(text) && <p className="note">The answer ended early, so its last file is not complete.</p>}
    </div>
  )
})
