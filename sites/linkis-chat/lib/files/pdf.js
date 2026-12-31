// Text to PDF, in the browser. The browser lays the pages out in a hidden box with the fonts of the
// computer it runs on, which have every script and emoji: no font has to be loaded. Each page is then
// drawn as a picture, with the same words on top of it unseen, so that they can be selected and searched.
import { outline } from './outline'

const DOT = 2.5 // picture dots for one CSS pixel, which makes 240 in an inch
const PAGE = { width: 1985, height: 2807 }, EDGE = 76 * DOT, FOOT = 40 * DOT // A4
const ROOM = { width: PAGE.width - 2 * EDGE, height: PAGE.height - 2 * EDGE }
const POINT = 72 / 96 / DOT // one dot in the unit of a PDF
const MOST = 200 // pages

const STYLE = `
  * { box-sizing: border-box; margin: 0; padding: 0; }
  .page { width: ${ROOM.width}px; font: 400 ${15 * DOT}px/1.65 "Helvetica Neue", Arial, "PingFang SC", "Microsoft YaHei", "Noto Sans CJK SC", "Noto Sans SC", sans-serif;
    color: #111827; white-space: pre-wrap; overflow-wrap: anywhere; text-align: start; -webkit-text-size-adjust: none; text-size-adjust: none; font-kerning: normal; }
  .page > * + * { margin-top: .6em; }
  .h1 { font-size: 1.75em; font-weight: 700; line-height: 1.3; } .h2 { font-size: 1.35em; font-weight: 700; line-height: 1.4; }
  .h3, .h4, .h5, .h6 { font-size: 1.12em; font-weight: 700; line-height: 1.5; }
  .page > .h2:not(:first-child), .page > .h3:not(:first-child) { margin-top: .95em; }
  .page > .item + .item { margin-top: .25em; }
  .item { position: relative; } .mark { position: absolute; top: 0; inset-inline-end: 100%; margin-inline-end: .5em; white-space: nowrap; }
  .quote { color: #4b5563; font-style: italic; }
  .code, code { font-family: Menlo, Consolas, "DejaVu Sans Mono", "PingFang SC", "Microsoft YaHei", monospace; font-size: .86em; }
  .code { background: #f3f4f6; padding: .9em 1em; line-height: 1.5; tab-size: 4; direction: ltr; }
  .rule { height: ${DOT}px; background: #9ca3af; } .page > .rule { margin-block: 1.1em; }
  table { width: 100%; border-collapse: collapse; font-size: .92em; line-height: 1.45; } td { border: ${DOT}px solid #9ca3af; padding: .4em .6em; vertical-align: top; }
  tr:first-child td { background: #edeef1; }
  b { font-weight: 700; } i { font-style: italic; } s { text-decoration: line-through; }
`

function filled(element, runs) {
  for (const { text, bold, italic, code, gone } of runs) {
    let inside = document.createTextNode(text)
    for (const tag of [code && 'code', bold && 'b', italic && 'i', gone && 's']) {
      if (!tag) continue
      const around = document.createElement(tag)
      around.append(inside)
      inside = around
    }
    element.append(inside)
  }
  return element
}

function elementOf(block) {
  const make = (name, tag = 'div') => Object.assign(document.createElement(tag), { className: name, dir: 'auto' })
  if (block.type === 'rule') return make('rule')
  if (block.type === 'code') return filled(make('code'), [{ text: block.text }])
  if (block.type === 'table') {
    const table = make('', 'table'), columns = Math.max(...block.rows.map(row => row.length))
    for (const row of block.rows) {
      const line = table.insertRow()
      for (let x = 0; x < columns; x++) filled(Object.assign(line.insertCell(), { dir: 'auto' }), row[x] ?? [])
    }
    return table
  }
  const element = filled(make(block.type === 'heading' ? 'h' + block.level : block.type), block.runs)
  element.style.paddingInlineStart = (block.depth ?? 0) * 1.6 + (block.type === 'item' ? 1.6 : 0) + 'em'
  if (block.type === 'item') {
    // Inside of a box of its own, for it to hang before the words
    const words = document.createElement('div'), mark = Object.assign(document.createElement('span'), { className: 'mark', textContent: block.mark })
    words.style.position = 'relative'
    words.append(mark, ...element.childNodes)
    element.append(words)
  }
  return element
}

// Every stretch of text that is in one line and one style: { text, seen, left, right, top, bottom, look }.
// `seen` has its letters from left to right, as a PDF wants them, also where they are read the other way.
function linesOf(root) {
  const found = [], range = document.createRange(), walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT)
  for (let node; (node = walker.nextNode());) {
    const { fontStyle, fontWeight, fontSize, fontFamily, color, direction, textDecorationLine } = getComputedStyle(node.parentElement), text = node.data
    const look = { fontStyle, fontWeight, fontSize, fontFamily, color, direction, textDecorationLine }
    let line = null
    for (let at = 0; at < text.length;) {
      const letter = String.fromCodePoint(text.codePointAt(at)), next = at + letter.length
      range.setStart(node, at)
      range.setEnd(node, next)
      at = next
      const places = [...range.getClientRects()], box = places.find(place => place.width) ?? places[0] // Safari also names the end of the line before
      if (!box || letter === '\n' || (!box.width && /\s/.test(letter))) continue
      if (!line || Math.abs(box.top - line.top) > box.height / 2) found.push(line = { letters: [], left: Infinity, right: -Infinity, top: box.top, bottom: box.bottom, look })
      line.letters.push([letter, box.left])
      line.left = Math.min(line.left, box.left)
      line.right = Math.max(line.right, box.right)
    }
  }
  for (const line of found) {
    line.text = line.letters.map(([letter]) => letter).join('')
    const turned = /[\u0590-\u08ff\ufb1d-\ufefc]/.test(line.text)
    line.seen = (turned ? line.letters.toSorted((a, b) => a[1] - b[1]) : line.letters).map(([letter]) => letter)
  }
  return found.filter(line => line.text.trim())
}

// Where the pages end, so that no line and no table row is cut in two and no heading stays behind alone
function pagesOf(whole, height) {
  const pages = []
  for (let top = 0; top < height && pages.length < MOST;) {
    let end = top + ROOM.height
    if (end >= height) end = height
    else for (let moved = true; moved;) {
      moved = false
      for (const [from, to] of whole) if (from > top + 1 && from < end - 0.5 && to > end + 0.5) { end = from; moved = true }
    }
    pages.push([top, end])
    top = end
  }
  return pages
}

export async function pdf(text, language, name) {
  const host = document.createElement('div')
  host.style.cssText = 'all:initial;position:fixed;top:0;left:0;width:0;height:0;overflow:hidden;visibility:hidden'
  host.setAttribute('aria-hidden', 'true')
  const page = Object.assign(document.createElement('div'), { className: 'page' })
  const root = host.attachShadow({ mode: 'closed' })
  root.append(Object.assign(document.createElement('style'), { textContent: STYLE }), page)
  page.append(...outline(text, language).map(elementOf))
  document.body.append(host)
  try {
    let best = null // smaller letters if that saves a page, and the smallest only to get it all on one
    for (const size of [15, 14, 13, 12]) {
      page.style.fontSize = size * DOT + 'px'
      const made = laidOut(page)
      if (!best || (made.pages.length < best.pages.length && (size > 12 || made.pages.length === 1))) best = made
      if (made.pages.length < 2 || made.pages.length > 4) break
    }
    return await written(best.pages, best.lines, best.boxes, name)
  } finally { host.remove() }
}

function laidOut(page) {
  const { left, top, height } = page.getBoundingClientRect(), placed = element => { const box = element.getBoundingClientRect(); return { left: box.left - left, top: box.top - top, right: box.right - left, bottom: box.bottom - top } }
  const lines = linesOf(page).map(line => ({ ...line, left: line.left - left, right: line.right - left, top: line.top - top, bottom: line.bottom - top }))
  const boxes = [...page.querySelectorAll('.code, .rule, td')].map(element => ({ ...placed(element), fill: getComputedStyle(element).backgroundColor, edge: element.tagName === 'TD' }))
  const whole = lines.map(line => [line.top, line.bottom])
  for (const row of page.querySelectorAll('tr')) { const box = placed(row); if (box.bottom - box.top < ROOM.height) whole.push([box.top, box.bottom]) }
  for (const head of page.querySelectorAll('.h1, .h2, .h3, .h4, .h5, .h6')) {
    const box = placed(head), next = head.nextElementSibling && placed(head.nextElementSibling)
    if (next) whole.push([box.top, Math.min(next.bottom, next.top + 60 * DOT)])
  }
  return { pages: pagesOf(whole, height), lines, boxes }
}

async function written(pages, lines, boxes, name) {
  const canvas = Object.assign(document.createElement('canvas'), { width: PAGE.width, height: PAGE.height })
  const ink = canvas.getContext('2d', { alpha: false, willReadFrequently: true }), made = []
  for (const [n, [from, to]] of pages.entries()) {
    const here = part => part.bottom > from + 0.5 && part.top < to - 0.5, down = EDGE - from
    ink.fillStyle = '#fff'
    ink.fillRect(0, 0, PAGE.width, PAGE.height)
    for (const box of boxes.filter(here)) {
      const y = Math.max(box.top, from) + down, high = Math.min(box.bottom, to) + down - y
      ink.fillStyle = box.fill
      ink.fillRect(EDGE + box.left, y, box.right - box.left, high)
      if (!box.edge) continue
      ink.strokeStyle = '#9ca3af'
      ink.lineWidth = DOT
      ink.strokeRect(EDGE + box.left, y, box.right - box.left, high)
    }
    const shown = lines.filter(here)
    ink.textBaseline = 'alphabetic'
    ink.textAlign = 'left'
    for (const line of shown) {
      const { look } = line, x = EDGE + line.left
      ink.font = `${look.fontStyle} ${look.fontWeight} ${look.fontSize} ${look.fontFamily}`
      ink.fillStyle = look.color
      ink.direction = look.direction
      const { fontBoundingBoxAscent: up, fontBoundingBoxDescent: below } = ink.measureText('x')
      line.base = line.top + down + (line.bottom - line.top - up - below) / 2 + up
      ink.fillText(line.text, x, line.base)
      if (look.textDecorationLine.includes('line-through')) ink.fillRect(x, line.base - up * 0.3, line.right - line.left, DOT)
    }
    const words = shown.map(line => ({ seen: line.seen, x: EDGE + line.left, y: line.base, wide: line.right - line.left, size: parseFloat(line.look.fontSize) }))
    if (pages.length > 1) {
      const label = `${n + 1} / ${pages.length}`
      ink.font = `400 ${11 * DOT}px Arial, sans-serif`
      ink.fillStyle = '#6b7280'
      ink.direction = 'ltr'
      ink.textAlign = 'center'
      ink.fillText(label, PAGE.width / 2, PAGE.height - FOOT)
    }
    made.push({ words, ...await picture(ink) })
  }
  return bound(made, name)
}

const squeezed = async bytes => new Uint8Array(await new Response(new Blob([bytes]).stream().pipeThrough(new CompressionStream('deflate'))).arrayBuffer())

// The dots of the page without loss: grey if it has no colours, each line as its difference from the one above
async function picture(ink) {
  const { data } = ink.getImageData(0, 0, PAGE.width, PAGE.height), { width, height } = PAGE
  let grey = true
  for (let i = 0; grey && i < data.length; i += 4) grey = Math.abs(data[i] - data[i + 1]) < 16 && Math.abs(data[i + 1] - data[i + 2]) < 16
  const parts = grey ? 1 : 3, row = width * parts + 1, out = new Uint8Array(row * height)
  for (let y = 0, i = 0; y < height; y++) {
    let to = y * row
    out[to++] = 2
    for (let x = 0; x < width; x++, i += 4) for (let part = 0; part < parts; part++) out[to++] = data[i + part] - (y ? data[i + part - width * 4] : 0)
  }
  return { parts, dots: await squeezed(out) }
}

// ── The file itself ──────────────────────────────────────────

// A TrueType font whose letters have no shape, as text recognition puts it over scanned pages
const FONT = 'AAEAAAAGAEAAAgAgZ2x5ZgAAAAAAAABsAAAADGhlYWRi/0NvAAAAeAAAADZoaGVhB24C8QAAALAAAAAkaG10eAPoAAAAAADUAAAACGxvY2EABgAAAAAA3AAAAAZtYXhwAAMAAQAAAOQAAAAgAAAAAAAAAAAAAAAAAAEAAAABAABaco1oXw889QADA+gAAAAAAAAAAAAAAAAAAAAAAAD/BgPoA4QAAAAIAAIAAAAAAAAAAQAAA4T/BgAAA+gAAAAAA+gAAQAAAAAAAAAAAAAAAAAAAAIB9AAAAfQAAAAAAAAABgAAAAEAAAACAAAAAAAAAAAAAQAAAAAAAAAAAAAAAAAAAAA='

const hex = (value, long) => value.toString(16).padStart(long, '0').toUpperCase()
const utf16 = text => [...Array(text.length).keys()].map(n => hex(text.charCodeAt(n), 4)).join('')
const short = number => String(Math.round(number * 100) / 100)

async function bound(pages, name) {
  const encode = text => new TextEncoder().encode(text), objects = []
  const add = (dictionary, stream) => objects.push(stream ? [encode(`<<${dictionary}/Length ${stream.length}>>stream\n`), stream, encode('\nendstream\n')] : [encode(`<<${dictionary}>>`)])
  // The unseen words: every letter that is there gets a number, the wide ones last
  const wide = letter => /[\u1100-\u11ff\u2e80-\ud7ff\uf900-\ufaff\uff00-\uff60]|[\u{10000}-\u{10ffff}]/u.test(letter)
  const all = [...new Set(pages.flatMap(page => page.words.flatMap(line => line.seen)))], letters = [...all.filter(letter => !wide(letter)), ...all.filter(wide)]
  const codes = new Map(letters.map((letter, n) => [letter, hex(n + 1, 4)])), narrow = all.length - all.filter(wide).length
  const pageAt = n => 9 + n * 3 // after the catalog, the list of pages, the title and the five parts of the font
  add(`/Type/Catalog/Pages 2 0 R`)
  add(`/Type/Pages/Count ${pages.length}/Kids[${pages.map((_, n) => pageAt(n) + ' 0 R').join(' ')}]`)
  add(`/Title<FEFF${utf16(name)}>/Producer(linkis.chat)`)
  add('/Type/Font/Subtype/Type0/BaseFont/Unseen/Encoding/Identity-H/DescendantFonts[5 0 R]/ToUnicode 8 0 R')
  add(`/Type/Font/Subtype/CIDFontType2/BaseFont/Unseen/CIDSystemInfo<</Registry(Adobe)/Ordering(Identity)/Supplement 0>>/FontDescriptor 6 0 R/DW 500${narrow < all.length ? `/W[${narrow + 1} ${all.length} 1000]` : ''}/CIDToGIDMap ${pageAt(pages.length)} 0 R`)
  add('/Type/FontDescriptor/FontName/Unseen/Flags 4/FontBBox[0 -250 1000 900]/ItalicAngle 0/Ascent 900/Descent -250/CapHeight 700/StemV 80/FontFile2 7 0 R')
  const font = Uint8Array.from(atob(FONT), letter => letter.charCodeAt(0))
  add(`/Length1 ${font.length}`, font)
  const maps = Array.from({ length: Math.ceil(letters.length / 100) }, (_, k) => letters.slice(k * 100, (k + 1) * 100).map(letter => `<${codes.get(letter)}><${utf16(letter)}>`))
  add('/Filter/FlateDecode', await squeezed(encode(`/CIDInit/ProcSet findresource begin 12 dict begin begincmap/CMapType 2 def/CMapName/U def 1 begincodespacerange<0000><FFFF>endcodespacerange\n${maps.map(map => `${map.length} beginbfchar\n${map.join('\n')}\nendbfchar\n`).join('')}endcmap CMapName currentdict/CMap defineresource pop end end`)))
  for (const [n, { words, parts, dots }] of pages.entries()) {
    const at = pageAt(n), size = [PAGE.width * POINT, PAGE.height * POINT].map(short)
    const text = words.map(line => {
      const long = line.seen.reduce((sum, letter) => sum + (wide(letter) ? 1 : 0.5), 0) * line.size
      return `1 0 0 1 ${short(line.x * POINT)} ${short((PAGE.height - line.y) * POINT)} Tm ${short(Math.max(line.wide / long * 100, 1))} Tz /F ${short(line.size * POINT)} Tf<${line.seen.map(letter => codes.get(letter)).join('')}>Tj`
    }).join('\n')
    add(`/Type/Page/Parent 2 0 R/MediaBox[0 0 ${size.join(' ')}]/Contents ${at + 1} 0 R/Resources<</XObject<</P ${at + 2} 0 R>>/Font<</F 4 0 R>>>>`)
    add('/Filter/FlateDecode', await squeezed(encode(`q ${size[0]} 0 0 ${size[1]} 0 0 cm /P Do Q\nBT 3 Tr\n${text}\nET`)))
    add(`/Type/XObject/Subtype/Image/Width ${PAGE.width}/Height ${PAGE.height}/BitsPerComponent 8/ColorSpace/Device${parts === 1 ? 'Gray' : 'RGB'}/Filter/FlateDecode/DecodeParms<</Predictor 15/Colors ${parts}/Columns ${PAGE.width}>>`, dots)
  }
  add('/Filter/FlateDecode', await squeezed(Uint8Array.from({ length: (all.length + 1) * 2 }, (_, n) => n % 2))) // all are the same empty shape
  const out = [encode('%PDF-1.5\n%\u00e2\u00e3\n')], starts = []
  let at = out[0].length
  const put = part => { out.push(part); at += part.length }
  objects.forEach((object, n) => { starts.push(at); put(encode(`${n + 1} 0 obj`)); object.forEach(put); put(encode('endobj\n')) })
  const end = at
  put(encode(`xref\n0 ${objects.length + 1}\n0000000000 65535 f \n${starts.map(start => String(start).padStart(10, '0') + ' 00000 n \n').join('')}trailer<</Size ${objects.length + 1}/Root 1 0 R/Info 3 0 R>>\nstartxref\n${end}\n%%EOF\n`))
  const bytes = new Uint8Array(at)
  out.reduce((to, part) => { bytes.set(part, to); return to + part.length }, 0)
  return bytes
}
