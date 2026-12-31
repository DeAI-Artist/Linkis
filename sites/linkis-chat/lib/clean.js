// ChatGPT draws maps, places and sources with parts of its own page. Outside of it only their
// source is left: <MapWidgetV3 points={…}/>, <Entity ref="turn1business0" value={turn1business0.name}/>,
// {turn1business0.address}. This takes them out, and with them the lines that say nothing without them.

const REF = /turn\d+[a-z]+\d+/
const GAP = '\u0000'

// Where the tag that opens at `from` ends: past its last >, minding quotes and braces
function tagEnd(text, from) {
  let depth = 0, quote = ''
  for (let at = from; at < text.length; at++) {
    const char = text[at]
    if (quote) { if (char === '\\') at++; else if (char === quote) quote = '' }
    else if (char === '"' || (char === "'" && depth)) quote = char
    else if (char === '{') depth++
    else if (char === '}') depth--
    else if (char === '>' && depth <= 0) return at + 1
  }
  return -1
}

function withoutTags(text) {
  let out = '', from = 0
  for (const { index, 1: name } of text.matchAll(/<([A-Z]\w*)(?=[\s/>])/g)) {
    if (index < from) continue
    let end = tagEnd(text, index)
    if (end < 0) continue
    const tag = text.slice(index, end)
    if (!REF.test(tag) && !/WidgetV\d+$/.test(name)) continue
    let said = /\s(?:value|name|label)=(?:"([^"]*)"|\{\s*"([^"]*)"\s*\})/.exec(tag)?.slice(1).find(Boolean) ?? ''
    if (!tag.endsWith('/>')) {
      const close = text.indexOf(`</${name}>`, end)
      if (close >= 0) {
        said = withoutTags(text.slice(end, close)).trim() || said
        end = close + name.length + 3
      }
    }
    out += text.slice(from, index) + (REF.test(said) || !said ? GAP : said)
    from = end
  }
  return out + text.slice(from)
}

function tidy(line) {
  if (!line.includes(GAP)) return line
  if (/^\s*\|/.test(line)) return line.replaceAll(GAP, '')
  const rest = line.replace(/\s*\u0000(?:\s*[,;]?\s*\u0000)*/g, GAP)
    .replace(/\u0000\s*,/g, GAP).replaceAll(GAP, '')
    .replace(/\(\s*[,;]?\s*\)/g, '').replace(/[ \t]+([,.;:!?)])/g, '$1')
    .replace(/^(\s*(?:[-*+]|\d+[.)]))(?:\s*[–—:,-])?\s+/, '$1 ')
  // Only a label, a bullet or punctuation is left
  const words = rest.replace(/^\s*(?:[-*+>]|\d+[.)]|#+)(?:\s+|$)/, '').replace(/^[^\p{L}\p{N}]*[^:：]{1,40}[:：][*_\s]*/u, '')
  return /[\p{L}\p{N}]/u.test(words) ? rest.trimEnd() : null
}

export function clean(text) {
  if (!REF.test(text) && !/WidgetV\d|\ue200/.test(text)) return text
  const out = text.split(/(```[\s\S]*?(?:```|$)|`[^`\n]*`)/).map((part, place) => place % 2 ? part
    : withoutTags(part)
      .replace(/\ue200[^\ue201]*\ue201/g, '')
      .replace(/\[([^\]\n]+)\]\([{<]*turn\d+[a-z]+\d+[^)\n]*\)/g, '$1')
      .replace(/\$?\{\s*turn\d+[a-z]+\d+[^{}\n]*\}/g, GAP)
      .replace(/ ?【[^】\n]*turn\d+[a-z]+\d+[^】\n]*】/g, '')).join('')
    .split('\n').map(tidy).filter(line => line !== null).join('\n')
    .replace(/\n{3,}/g, '\n\n').trim()
  return out || 'This answer was a map or a card that only ChatGPT can show. Ask for it in words.'
}
