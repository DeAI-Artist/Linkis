// Markdown to PowerPoint. A slide begins at each --- and at each of the topmost headings; its first
// heading is the title. Text gets as large as fits, and what does not fit goes on on another slide.
import { xml, zip } from './answer-files'
import { outline, plainOf, RIGHT_TO_LEFT } from './outline'

const LINKS = 'http://schemas.openxmlformats.org'
const SPACES = `xmlns:a="${LINKS}/drawingml/2006/main" xmlns:r="${LINKS}/officeDocument/2006/relationships" xmlns:p="${LINKS}/presentationml/2006/main"`
const POINT = 12700 // in the unit of these files
const PAGE = { width: 960, height: 540 }, LEFT = 54, WIDE = PAGE.width - 2 * LEFT, TOP = 122, BOTTOM = 500 // in points
const SIZES = [28, 26, 24, 22, 20, 18, 16]
const ROWS = 9, LINES = 16 // of a table and of code, on one slide

// ── What goes on which slide ─────────────────────────────────

const NUMBER = /^(第\s*[\d一二三四五六七八九十]+\s*[页頁张張]|(slide|page|幻灯片|幻燈片)\s*\d+)\s*[:：.、\-–—]\s*/i

export function deck(text, language, name) {
  const all = outline(text, language), levels = all.filter(block => block.type === 'heading').map(block => block.level)
  const parts = all.reduce((made, block) => { block.type === 'rule' ? made.push([]) : made.at(-1).push(block); return made }, [[]])
  // The topmost level that is there more than once; one heading alone is the title of it all
  const top = [1, 2, 3, 4, 5, 6].find(level => levels.filter(one => one === level).length > 1)
  const slides = parts.flatMap(part => {
    const made = [[]]
    for (const block of part) {
      if (block.type === 'heading' && block.level <= top && made.at(-1).length) made.push([])
      made.at(-1).push(block)
    }
    return made
  }).filter(part => part.length)
  return slides.flatMap((part, n) => {
    const at = part.findIndex(block => block.type === 'heading')
    const title = at === 0 ? part[0].runs.map((run, i) => i ? run : { ...run, text: run.text.replace(NUMBER, '') }) : n ? [] : [{ text: name }]
    const rest = at === 0 ? part.slice(1) : part
    const words = rest.reduce((sum, block) => sum + (block.runs ? plainOf(block.runs).length : 1000), 0)
    const points = rest.filter(block => block.type === 'item') // a few short ones are still a cover
    if (!n && rest.length <= 3 && words <= 160 && (points.length ? slides.length > 2 && points.every(block => wide(plainOf(block.runs)) <= 24) : slides.length > 1)) return [{ cover: true, title, rest }]
    return fitted(rest).map(body => ({ title, ...body }))
  })
}

const wide = text => [...text].reduce((sum, c) => sum + (/[\u1100-\u11ff\u2e80-\ud7ff\uf900-\ufaff\uff00-\uff60]|\p{Extended_Pictographic}/u.test(c) ? 1 : 0.53), 0)
const linesOf = (text, room) => text.split('\n').reduce((sum, line) => sum + Math.max(1, Math.ceil(wide(line) / room)), 0)
const indentOf = block => (block.depth ?? 0) * 24 + (block.type === 'item' ? 22 : 0)

function heightOf(block, size) {
  if (block.type === 'code') return linesOf(block.text, (WIDE - 24) / codeSize(size)) * codeSize(size) * 1.25 + 20
  if (block.type === 'table') return 10 + block.rows.reduce((sum, row) => sum + rowHeight(row, tableSize(size)), 0)
  return linesOf(plainOf(block.runs), (WIDE - 8 - indentOf(block)) / size) * size * 1.2 + size * 0.45
}
const codeSize = size => Math.max(10, size - 6), tableSize = size => Math.max(11, size - 4)
const rowHeight = (row, size) => Math.max(1, ...row.map(cell => linesOf(plainOf(cell), (WIDE / row.length - 16) / size))) * size * 1.2 + 10

function fitted(blocks) {
  const pieces = blocks.flatMap(block => {
    if (block.type === 'table') {
      const [head, ...rows] = block.rows
      return Array.from({ length: Math.max(1, Math.ceil(rows.length / ROWS)) }, (_, n) => ({ ...block, rows: [head, ...rows.slice(n * ROWS, (n + 1) * ROWS)] }))
    }
    if (block.type !== 'code') return [block]
    const lines = block.text.split('\n')
    return Array.from({ length: Math.ceil(lines.length / LINES) }, (_, n) => ({ ...block, text: lines.slice(n * LINES, (n + 1) * LINES).join('\n') }))
  })
  const room = BOTTOM - TOP, tall = (some, size) => some.reduce((sum, block) => sum + heightOf(block, size), 0)
  const made = [[]]
  for (const piece of pieces) {
    if (made.at(-1).length && tall([...made.at(-1), piece], SIZES.at(-1)) > room) made.push([])
    made.at(-1).push(piece)
  }
  const size = Math.min(...made.map(body => SIZES.find(one => tall(body, one) <= room) ?? SIZES.at(-1)))
  return made.map(body => ({ body, size }))
}

// ── How it is written ────────────────────────────────────────

const colour = name => `<a:solidFill><a:schemeClr val="${name}"/></a:solidFill>`
const box = (x, y, w, h) => `<a:off x="${Math.round(x * POINT)}" y="${Math.round(y * POINT)}"/><a:ext cx="${Math.round(w * POINT)}" cy="${Math.round(h * POINT)}"/>`

function run({ text, bold, italic, code, gone }, { size, fill }) {
  const look = `lang="${/[\u3400-\u9fff]/.test(text) ? 'zh-CN' : 'en-US'}"${size ? ` sz="${size * 100}"` : ''}${bold ? ' b="1"' : ''}${italic ? ' i="1"' : ''}${gone ? ' strike="sngStrike"' : ''}`
  const inside = (fill ? colour(fill) : '') + (code ? '<a:latin typeface="Consolas"/>' : '')
  return text.split('\n').map((line, n) => (n ? '<a:br/>' : '') + (line && `<a:r><a:rPr ${look}>${inside}</a:rPr><a:t>${xml(line)}</a:t></a:r>`)).join('')
}

const line = (runs, look, set = '', inside = '') =>
  `<a:p><a:pPr${RIGHT_TO_LEFT.test(plainOf(runs)) ? ' algn="r" rtl="1"' : ''}${set}>${inside}</a:pPr>${runs.map(one => run(one, look)).join('')}</a:p>`

function paragraph(block, size) {
  const left = Math.round(indentOf(block) * POINT), after = `<a:spcBef><a:spcPts val="${Math.round(size * 45)}"/></a:spcBef>`
  if (block.type === 'item') {
    const number = parseInt(block.mark, 10)
    return line(block.runs, { size }, ` marL="${left}" indent="${-22 * POINT}"`, `${after}<a:buClr><a:schemeClr val="accent1"/></a:buClr>` +
      (number >= 1 ? `<a:buFont typeface="+mj-lt"/><a:buAutoNum type="arabicPeriod" startAt="${Math.min(number, 32767)}"/>` : '<a:buFont typeface="Arial"/><a:buChar char="•"/>'))
  }
  const heading = block.type === 'heading'
  const runs = heading ? block.runs.map(one => ({ ...one, bold: true })) : block.type === 'quote' ? block.runs.map(one => ({ ...one, italic: true })) : block.runs
  return line(runs, { size, fill: heading ? 'accent1' : undefined }, ` marL="${left}" indent="0"`, `${after}<a:buNone/>`)
}

function shape(id, name, { place = '', at, fill = '', inset = '' }, paragraphs) {
  return `<p:sp><p:nvSpPr><p:cNvPr id="${id}" name="${name}"/><p:cNvSpPr${place ? '><a:spLocks noGrp="1"/></p:cNvSpPr>' : ' txBox="1"/>'}<p:nvPr>${place}</p:nvPr></p:nvSpPr>` +
    `<p:spPr>${at ? `<a:xfrm>${box(...at)}</a:xfrm>${place ? '' : '<a:prstGeom prst="rect"><a:avLst/></a:prstGeom>'}` : ''}${fill}</p:spPr>` +
    `<p:txBody><a:bodyPr wrap="square"${inset}><a:normAutofit/></a:bodyPr><a:lstStyle/>${paragraphs || '<a:p><a:endParaRPr lang="en-US"/></a:p>'}</p:txBody></p:sp>`
}

function table(id, { rows }, size, top) {
  const columns = Math.max(...rows.map(row => row.length)), width = Math.floor(WIDE * POINT / columns), high = rows.reduce((sum, row) => sum + rowHeight(row, size), 0)
  const edge = ['L', 'R', 'T', 'B'].map(side => `<a:ln${side} w="6350"><a:solidFill><a:srgbClr val="CBD5E1"/></a:solidFill></a:ln${side}>`).join('')
  return `<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="${id}" name="Table ${id}"/><p:cNvGraphicFramePr><a:graphicFrameLocks noGrp="1"/></p:cNvGraphicFramePr><p:nvPr/></p:nvGraphicFramePr><p:xfrm>${box(LEFT, top, WIDE, high)}</p:xfrm>` +
    `<a:graphic><a:graphicData uri="${LINKS}/drawingml/2006/table"><a:tbl><a:tblPr firstRow="1"/><a:tblGrid>${`<a:gridCol w="${width}"/>`.repeat(columns)}</a:tblGrid>` +
    rows.map((row, y) => `<a:tr h="${Math.round(rowHeight(row, size) * POINT)}">${Array.from({ length: columns }, (_, x) =>
      `<a:tc><a:txBody><a:bodyPr/><a:lstStyle/>${line(row[x] ?? [], { size, fill: y ? 'tx1' : 'bg1' })}</a:txBody><a:tcPr marL="101600" marR="101600" marT="50800" marB="50800" anchor="ctr">${edge}${y ? '<a:noFill/>' : colour('accent1')}</a:tcPr></a:tc>`).join('')}</a:tr>`).join('') +
    '</a:tbl></a:graphicData></a:graphic></p:graphicFrame>'
}

const tree = inside => `<p:spTree><p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>${inside}</p:spTree>`

function slide({ cover, title, rest, body, size }) {
  if (cover) return tree(shape(2, 'Title', { place: '<p:ph type="ctrTitle"/>' }, line(title, {})) +
    shape(3, 'Subtitle', { place: '<p:ph type="subTitle" idx="1"/>' }, rest.map(block => line(block.runs, {})).join('')))
  const shapes = [shape(2, 'Title', { place: '<p:ph type="title"/>' }, line(title, {}))]
  let top = TOP, texts = []
  const write = () => {
    if (!texts.length) return
    const high = texts.reduce((sum, block) => sum + heightOf(block, size), 0), id = shapes.length + 2, first = !shapes.some(one => one.includes('<p:ph idx="1"/>'))
    const last = top + high > BOTTOM - 60 || texts.at(-1) === body.at(-1)
    shapes.push(shape(id, first ? 'Content' : `Text ${id}`, { place: first ? '<p:ph idx="1"/>' : '', at: [LEFT, top, WIDE, last ? Math.max(high, BOTTOM - top) : high], inset: ' lIns="50800" rIns="50800" tIns="0" bIns="0"' }, texts.map(block => paragraph(block, size)).join('')))
    top += high
    texts = []
  }
  for (const block of body) {
    if (block.type !== 'table' && block.type !== 'code') { texts.push(block); continue }
    write()
    const id = shapes.length + 2, high = heightOf(block, size)
    if (block.type === 'table') shapes.push(table(id, block, tableSize(size), top + 4))
    else shapes.push(shape(id, `Code ${id}`, { at: [LEFT, top + 4, WIDE, high - 8], fill: '<a:solidFill><a:srgbClr val="F1F5F9"/></a:solidFill>', inset: ' lIns="127000" rIns="127000" tIns="63500" bIns="63500"' },
      block.text.split('\n').map(text => `<a:p>${run({ text, code: true }, { size: codeSize(size), fill: 'tx1' }) || `<a:endParaRPr lang="en-US" sz="${codeSize(size) * 100}"/>`}</a:p>`).join('')))
    top += high
  }
  write()
  return tree(shapes.join(''))
}

const relations = all => `<Relationships xmlns="${LINKS}/package/2006/relationships">${all.map(([kind, target], n) => `<Relationship Id="rId${n + 1}" Type="${LINKS}/officeDocument/2006/relationships/${kind}" Target="${target}"/>`).join('')}</Relationships>`

function theme() {
  const colours = { dk1: '1E293B', lt1: 'FFFFFF', dk2: '0F172A', lt2: 'F1F5F9', accent1: '0E7490', accent2: 'B45309', accent3: '4D7C0F', accent4: '6D28D9', accent5: 'BE123C', accent6: '475569', hlink: '0E7490', folHlink: '6D28D9' }
  const font = kind => `<a:${kind}><a:latin typeface="Calibri"/><a:ea typeface="Microsoft YaHei"/><a:cs typeface="Arial"/></a:${kind}>`
  const fill = '<a:solidFill><a:schemeClr val="phClr"/></a:solidFill>', effect = '<a:effectStyle><a:effectLst/></a:effectStyle>'
  return `<a:theme xmlns:a="${LINKS}/drawingml/2006/main" name="Linkis"><a:themeElements><a:clrScheme name="Linkis">${Object.entries(colours).map(([name, value]) => `<a:${name}><a:srgbClr val="${value}"/></a:${name}>`).join('')}</a:clrScheme>` +
    `<a:fontScheme name="Linkis">${font('majorFont')}${font('minorFont')}</a:fontScheme><a:fmtScheme name="Linkis"><a:fillStyleLst>${fill.repeat(3)}</a:fillStyleLst>` +
    `<a:lnStyleLst>${[6350, 12700, 19050].map(w => `<a:ln w="${w}">${fill}</a:ln>`).join('')}</a:lnStyleLst><a:effectStyleLst>${effect.repeat(3)}</a:effectStyleLst><a:bgFillStyleLst>${fill.repeat(3)}</a:bgFillStyleLst></a:fmtScheme></a:themeElements></a:theme>`
}

const bar = (id, x, y, w, h) => `<p:sp><p:nvSpPr><p:cNvPr id="${id}" name="Bar"/><p:cNvSpPr/><p:nvPr userDrawn="1"/></p:nvSpPr><p:spPr><a:xfrm>${box(x, y, w, h)}</a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom>${colour('accent1')}<a:ln><a:noFill/></a:ln></p:spPr></p:sp>`
const holder = (id, name, place, at, { body = '', style = '' } = {}) =>
  `<p:sp><p:nvSpPr><p:cNvPr id="${id}" name="${name}"/><p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr><p:nvPr>${place}</p:nvPr></p:nvSpPr><p:spPr><a:xfrm>${box(...at)}</a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>` +
  `<p:txBody><a:bodyPr ${body}><a:normAutofit/></a:bodyPr><a:lstStyle>${style}</a:lstStyle>${place.includes('sldNum') ? '<a:p><a:fld id="{B6F15528-21DE-4FAA-801E-634DDDAF4B2B}" type="slidenum"><a:rPr lang="en-US"/><a:t>‹#›</a:t></a:fld></a:p>' : '<a:p><a:r><a:rPr lang="en-US"/><a:t>…</a:t></a:r></a:p>'}</p:txBody></p:sp>`
const background = name => `<p:bg><p:bgPr>${colour(name)}<a:effectLst/></p:bgPr></p:bg>`
const level = (n, size, more = '') => `<a:lvl${n}pPr marL="${(n - 1) * 304800}" indent="0" algn="l">${more}<a:buNone/><a:defRPr sz="${size}">${colour('tx1')}<a:latin typeface="+mn-lt"/><a:ea typeface="+mn-ea"/><a:cs typeface="+mn-cs"/></a:defRPr></a:lvl${n}pPr>`

const HEAD = [LEFT, 34, WIDE, 70], BODY = [LEFT, TOP, WIDE, BOTTOM - TOP], FOOT = [PAGE.width - LEFT - 80, 506, 80, 22]
const NUMBERED = holder(9, 'Number', '<p:ph type="sldNum" sz="quarter" idx="12"/>', FOOT, { body: 'anchor="ctr"', style: `<a:lvl1pPr algn="r"><a:defRPr sz="1100"><a:solidFill><a:srgbClr val="94A3B8"/></a:solidFill></a:defRPr></a:lvl1pPr>` })

export function slides(text, language, name) {
  const all = deck(text, language, name)
  if (!all.length) throw new Error('There is nothing in this file.')
  const layout = (kind, title, inside) => `<p:sldLayout ${SPACES} type="${kind}" preserve="1"><p:cSld name="${title}">${inside}</p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sldLayout>`
  const white = (size, bold) => `<a:lvl1pPr marL="0" indent="0" algn="l"><a:buNone/><a:defRPr sz="${size}"${bold ? ' b="1"' : ''}>${colour('bg1')}</a:defRPr></a:lvl1pPr>`
  const number = n => `<p:sp><p:nvSpPr><p:cNvPr id="90" name="Number"/><p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr><p:nvPr><p:ph type="sldNum" sz="quarter" idx="12"/></p:nvPr></p:nvSpPr><p:spPr/><p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:fld id="{B6F15528-21DE-4FAA-801E-634DDDAF4B2B}" type="slidenum"><a:rPr lang="en-US"/><a:t>${n}</a:t></a:fld></a:p></p:txBody></p:sp>`
  const parts = {
    'ppt/presentation.xml': `<p:presentation ${SPACES}><p:sldMasterIdLst><p:sldMasterId id="2147483648" r:id="rId1"/></p:sldMasterIdLst><p:sldIdLst>${all.map((_, n) => `<p:sldId id="${256 + n}" r:id="rId${n + 3}"/>`).join('')}</p:sldIdLst><p:sldSz cx="${PAGE.width * POINT}" cy="${PAGE.height * POINT}"/><p:notesSz cx="6858000" cy="9144000"/></p:presentation>`,
    'ppt/slideMasters/slideMaster1.xml': `<p:sldMaster ${SPACES}><p:cSld>${background('bg1')}${tree(bar(7, 0, 0, 10, PAGE.height) + holder(2, 'Title', '<p:ph type="title"/>', HEAD, { body: 'lIns="50800" anchor="ctr"' }) + holder(3, 'Content', '<p:ph type="body" idx="1"/>', BODY) + NUMBERED)}</p:cSld>` +
      '<p:clrMap bg1="lt1" tx1="dk1" bg2="lt2" tx2="dk2" accent1="accent1" accent2="accent2" accent3="accent3" accent4="accent4" accent5="accent5" accent6="accent6" hlink="hlink" folHlink="folHlink"/><p:sldLayoutIdLst><p:sldLayoutId id="2147483649" r:id="rId1"/><p:sldLayoutId id="2147483650" r:id="rId2"/></p:sldLayoutIdLst>' +
      `<p:txStyles><p:titleStyle><a:lvl1pPr algn="l"><a:lnSpc><a:spcPct val="95000"/></a:lnSpc><a:buNone/><a:defRPr sz="3200" b="1">${colour('tx2')}<a:latin typeface="+mj-lt"/><a:ea typeface="+mj-ea"/><a:cs typeface="+mj-cs"/></a:defRPr></a:lvl1pPr></p:titleStyle><p:bodyStyle>${[1, 2, 3, 4, 5].map(n => level(n, 2000)).join('')}</p:bodyStyle><p:otherStyle>${level(1, 1800)}</p:otherStyle></p:txStyles></p:sldMaster>`,
    'ppt/slideLayouts/slideLayout1.xml': layout('title', 'Title', background('tx2') + tree(bar(7, LEFT, 306, 90, 5) + holder(2, 'Title', '<p:ph type="ctrTitle"/>', [LEFT, 120, WIDE, 172], { body: 'lIns="50800" anchor="b"', style: white(4800, true) }) + holder(3, 'Subtitle', '<p:ph type="subTitle" idx="1"/>', [LEFT, 330, WIDE, 120], { body: 'lIns="50800"', style: white(2200) }))),
    'ppt/slideLayouts/slideLayout2.xml': layout('obj', 'Title and content', tree(holder(2, 'Title', '<p:ph type="title"/>', HEAD, { body: 'lIns="50800" anchor="ctr"' }) + holder(3, 'Content', '<p:ph idx="1"/>', BODY) + NUMBERED)),
    'ppt/theme/theme1.xml': theme(),
    ...Object.fromEntries(all.map((one, n) => [`ppt/slides/slide${n + 1}.xml`, `<p:sld ${SPACES}><p:cSld>${one.cover ? slide(one) : slide(one).replace('</p:spTree>', `${number(n + 1)}</p:spTree>`)}</p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>`])),
  }
  const kinds = { presentation: 'presentation.main', slideMaster: 'slideMaster', slideLayout: 'slideLayout', slide: 'slide' }
  const typeOf = path => { const kind = /(\w+?)\d*\.xml$/.exec(path)[1]; return kind === 'theme' ? 'officedocument.theme' : `officedocument.presentationml.${kinds[kind]}` }
  return zip({
    '[Content_Types].xml': `<Types xmlns="${LINKS}/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>${Object.keys(parts).map(path => `<Override PartName="/${path}" ContentType="application/vnd.openxmlformats-${typeOf(path)}+xml"/>`).join('')}</Types>`,
    '_rels/.rels': relations([['officeDocument', 'ppt/presentation.xml']]),
    ...parts,
    'ppt/_rels/presentation.xml.rels': relations([['slideMaster', 'slideMasters/slideMaster1.xml'], ['theme', 'theme/theme1.xml'], ...all.map((_, n) => ['slide', `slides/slide${n + 1}.xml`])]),
    'ppt/slideMasters/_rels/slideMaster1.xml.rels': relations([['slideLayout', '../slideLayouts/slideLayout1.xml'], ['slideLayout', '../slideLayouts/slideLayout2.xml'], ['theme', '../theme/theme1.xml']]),
    'ppt/slideLayouts/_rels/slideLayout1.xml.rels': relations([['slideMaster', '../slideMasters/slideMaster1.xml']]),
    'ppt/slideLayouts/_rels/slideLayout2.xml.rels': relations([['slideMaster', '../slideMasters/slideMaster1.xml']]),
    ...Object.fromEntries(all.map((one, n) => [`ppt/slides/_rels/slide${n + 1}.xml.rels`, relations([['slideLayout', `../slideLayouts/slideLayout${one.cover ? 1 : 2}.xml`]])])),
  })
}
