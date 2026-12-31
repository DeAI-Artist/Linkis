// The text of a file as a flat list of blocks, which slides.js and pdf.js lay out:
//   { type: 'heading', level, runs }   { type: 'text' | 'quote', depth, runs }   { type: 'item', depth, mark, runs }
//   { type: 'code', text }             { type: 'table', rows: [[runs]] }         { type: 'rule' }
// runs: [{ text, bold, italic, code, gone }]
import remarkGfm from 'remark-gfm'
import remarkParse from 'remark-parse'
import { unified } from 'unified'
import { rowsOf } from './answer-files'

export const RIGHT_TO_LEFT = /^[^\p{L}]*[\u0590-\u08ff\ufb1d-\ufefc]/u
export const plainOf = runs => runs.map(run => run.text).join('')

export function outline(text, language = '') {
  const lang = language.toLowerCase()
  if (/^(csv|tsv)$/.test(lang)) return [{ type: 'table', rows: rowsOf(text).map((row, y) => row.map(cell => [{ text: String(cell ?? ''), bold: !y }])) }]
  if (!/^(|text|plaintext|txt|markdown|md)$/.test(lang)) return [{ type: 'code', text: text.trimEnd() }]
  return blocks(unified().use(remarkParse).use(remarkGfm).parse(withLists(text)).children, 0)
}

// Bullets that were typed as "•", outside of code
function withLists(text) {
  let fence = ''
  return text.split('\n').map(line => {
    const mark = /^\s*(`{3,}|~{3,})/.exec(line)?.[1]
    if (mark && (!fence || mark.startsWith(fence))) fence = fence ? '' : mark
    return fence ? line : line.replace(/^( {0,40})[•●◦▪‣] */, '$1- ')
  }).join('\n')
}

function blocks(nodes, depth) {
  return nodes.flatMap(node => {
    switch (node.type) {
      case 'heading': return [{ type: 'heading', level: node.depth, runs: runsOf(node) }]
      case 'paragraph': return [{ type: 'text', depth, runs: runsOf(node) }]
      case 'blockquote': return blocks(node.children, depth).map(block => block.type === 'text' ? { ...block, type: 'quote' } : block)
      case 'code': return [{ type: 'code', text: node.value }]
      case 'thematicBreak': return [{ type: 'rule' }]
      case 'table': return [{ type: 'table', rows: node.children.map((row, y) => row.children.map(cell => runsOf(cell, { bold: !y }))) }]
      case 'list': return node.children.flatMap((item, n) => {
        const mark = node.ordered ? `${(node.start ?? 1) + n}.` : '•', done = item.checked === null || item.checked === undefined ? '' : item.checked ? '☑ ' : '☐ '
        const [first, ...rest] = item.children, own = first?.type === 'paragraph'
        return [{ type: 'item', depth, mark, runs: [...(done ? [{ text: done }] : []), ...(own ? runsOf(first) : [])] }, ...blocks(own ? rest : item.children, depth + 1)]
      })
      case 'definition': return []
      case 'html': return [{ type: 'text', depth, runs: [{ text: node.value }] }]
      default: return node.children ? blocks(node.children, depth) : []
    }
  }).filter(block => !block.runs || block.type === 'item' || plainOf(block.runs).trim())
}

// New lines stay new lines, as in the chat
const lines = text => text.replace(/[ \t]*\n[ \t]*/g, '\n')

function runsOf(node, look = {}) {
  return (node.children ?? []).flatMap(child => {
    switch (child.type) {
      case 'text': return [{ ...look, text: lines(child.value) }]
      case 'inlineCode': return [{ ...look, code: true, text: child.value }]
      case 'break': return [{ text: '\n' }]
      case 'html': return [{ ...look, text: /^<br/i.test(child.value) ? '\n' : child.value }]
      case 'strong': return runsOf(child, { ...look, bold: true })
      case 'emphasis': return runsOf(child, { ...look, italic: true })
      case 'delete': return runsOf(child, { ...look, gone: true })
      // Addresses are written out: nothing in the file can be clicked
      case 'link': {
        const label = runsOf(child, look), words = plainOf(label)
        return words && !child.url.endsWith(words) ? [...label, { ...look, text: ` (${child.url})` }] : [{ ...look, text: child.url }]
      }
      case 'image': return [{ ...look, text: child.alt ? `${child.alt} (${child.url})` : child.url }]
      default: return child.children ? runsOf(child, look) : child.value ? [{ ...look, text: child.value }] : []
    }
  })
}
