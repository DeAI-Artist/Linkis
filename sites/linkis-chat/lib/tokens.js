// Counts the tokens of a text exactly as the network's seats and providers do
// (internal/tokens/tokens.go): OpenAI's o200k_base. The table is 1 MB and is
// only fetched once something is counted.

const SPACE = '\\t-\\r \\x85\\xA0\\u1680\\u2000-\\u200A\\u2028\\u2029\\u202F\\u205F\\u3000'
const ENDING = "(?:'[sS\\u017F]|'[tT]|'[rR][eE]|'[vV][eE]|'[mM]|'[lL][lL]|'[dD])?"
const PIECES = new RegExp(
  `[^\\r\\n\\p{L}\\p{N}]?[\\p{Lu}\\p{Lt}\\p{Lm}\\p{Lo}\\p{M}]*[\\p{Ll}\\p{Lm}\\p{Lo}\\p{M}]+${ENDING}` +
  `|[^\\r\\n\\p{L}\\p{N}]?[\\p{Lu}\\p{Lt}\\p{Lm}\\p{Lo}\\p{M}]+[\\p{Ll}\\p{Lm}\\p{Lo}\\p{M}]*${ENDING}` +
  `|\\p{N}{1,3}` +
  `| ?[^${SPACE}\\p{L}\\p{N}]+[\\r\\n/]*` +
  `|[${SPACE}]*[\\r\\n]+` +
  `|([${SPACE}]+)`, 'uy')

const encoder = new TextEncoder()

// A text as its UTF-8 bytes, one character each, which is how the table is kept
function bytesOf(text) {
  if (!/[^\0-\x7f]/.test(text)) return text
  let out = ''
  for (const byte of encoder.encode(text)) out += String.fromCharCode(byte)
  return out
}

let table
export const load = () => table ??= read().catch(error => { table = undefined; throw error })

async function read() {
  const response = await fetch('/o200k_base.table')
  if (!response.ok) throw new Error('the table of tokens is not there')
  const unpacked = response.body.pipeThrough(new DecompressionStream('gzip'))
  return parse(new Uint8Array(await new Response(unpacked).arrayBuffer()))
}

export function parse(raw) {
  const ranks = new Map()
  for (let at = 0; at < raw.length;) {
    let size = 0, shift = 0, byte
    do { byte = raw[at++]; size |= (byte & 127) << shift; shift += 7 } while (byte & 128)
    let piece = ''
    for (const end = at + size; at < end; at++) piece += String.fromCharCode(raw[at])
    ranks.set(piece, ranks.size)
  }
  return ranks
}

export function count(ranks, text) {
  let total = 0
  for (let at = 0; at < text.length;) {
    PIECES.lastIndex = at
    const found = PIECES.exec(text)
    if (!found) break
    let end = at + found[0].length
    // The last space of several before a word belongs to the word.
    if (found[1] && end < text.length && found[0].length > 1) end--
    total += merged(ranks, bytesOf(text.slice(at, end)))
    at = end
  }
  return total
}

// How many tokens one piece becomes: the two neighbours that come first in the
// table are joined, until no two can be.
function merged(ranks, piece) {
  const size = piece.length
  if (size === 1 || ranks.has(piece)) return 1
  const next = new Int32Array(size + 1), before = new Int32Array(size + 1)
  for (let at = 0; at <= size; at++) { next[at] = at + 1; before[at] = at - 1 }
  const heap = []
  const less = (a, b) => a[0] < b[0] || a[0] === b[0] && a[1] < b[1]
  const push = pair => {
    let at = heap.push(pair) - 1
    for (; at; ) {
      const up = (at - 1) >> 1
      if (!less(pair, heap[up])) break
      heap[at] = heap[up]; at = up
    }
    heap[at] = pair
  }
  const pop = () => {
    const best = heap[0], last = heap.pop()
    if (heap.length) {
      let at = 0
      for (;;) {
        let down = at * 2 + 1
        if (down >= heap.length) break
        if (down + 1 < heap.length && less(heap[down + 1], heap[down])) down++
        if (!less(heap[down], last)) break
        heap[at] = heap[down]; at = down
      }
      heap[at] = last
    }
    return best
  }
  const look = left => {
    if (left < 0 || next[left] >= size) return
    const right = next[left], rank = ranks.get(piece.slice(left, next[right]))
    if (rank !== undefined) push([rank, left, right, next[right]])
  }
  for (let at = 0; at < size - 1; at++) look(at)
  let parts = size
  while (heap.length) {
    const [, left, right, end] = pop()
    // One of the two has been joined to something else since.
    if (next[left] !== right || next[right] !== end) continue
    next[left] = end
    before[end] = left
    next[right] = -1
    parts--
    look(before[left])
    look(left)
  }
  return parts
}
