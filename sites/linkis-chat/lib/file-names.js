// ChatGPT is asked to put the name of a file behind the ``` of its code block. Sometimes it writes
// the name in the line above instead. This remark plugin brings it back, for otherwise an Excel
// file would be saved as answer.csv.
import { plan, titleOf } from './files/answer-files'

const NAME = String.raw`\.[A-Za-z][A-Za-z0-9]{0,8}(?![\p{L}\p{N}]|\.[\p{L}\p{N}])`
const AFTER = new RegExp(String.raw`[:：—–“"「『《]\s*([^:：—–“”"「」『』《》/\\\n]{1,80}?${NAME})`, 'gu') // may have spaces
const WORD = new RegExp(String.raw`[\p{L}\p{N}_()（）+&-][\p{L}\p{N}_()（）+&.-]{0,80}?${NAME}`, 'gu')
const WHOLE = new RegExp(String.raw`^[^/\\\n]{1,80}${NAME}$`, 'u')

const FITS = {
  table: /^(xlsx?|ods|numbers|csv|tsv)$/,
  words: /^(docx?|odt|rtf|pdf|pptx?|pages|md|markdown|txt)$/,
}
function fits(name, language) {
  const end = name.split('.').pop().toLowerCase(), lang = (language ?? '').toLowerCase()
  if (/^(csv|tsv)$/.test(lang)) return FITS.table.test(end)
  if (/^(markdown|md)$/.test(lang)) return FITS.words.test(end)
  if (/^(|text|plaintext|txt)$/.test(lang)) return FITS.table.test(end) || FITS.words.test(end)
  return end === lang || end === plan('', lang).name.split('.').pop()
}

function namesIn(node, within) {
  if (node.children) return node.children.flatMap(child => namesIn(child, node.type))
  const text = (node.value ?? '').trim()
  if (node.type === 'inlineCode' || /^(strong|emphasis|link)$/.test(within)) { if (WHOLE.test(text)) return [text] }
  if (node.type !== 'text' && node.type !== 'inlineCode') return []
  const long = [...text.matchAll(AFTER)].map(found => found[1].trim())
  const rest = long.reduce((left, name) => left.replace(name, ' '), text)
  return [...long, ...[...rest.matchAll(WORD)].map(found => found[0])]
}

export default function fileNames() {
  return tree => {
    const said = [] // the names in each line so far, without those that have their block
    const walk = node => {
      if (node.type === 'code') {
        const title = titleOf(node.meta)
        const line = said.findLast(names => names.some(name => title ? name === title : fits(name, node.lang)))
        if (!line) return
        const [name] = line.splice(line.findIndex(one => title ? one === title : fits(one, node.lang)), 1)
        if (!title) node.meta = `title="${name}"`
      } else if (/^(paragraph|heading|tableCell)$/.test(node.type)) said.push(namesIn(node))
      else node.children?.forEach(walk)
    }
    walk(tree)
  }
}
