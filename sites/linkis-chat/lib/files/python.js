// The file that a Python script of an answer makes, whatever kind it is. The script runs in
// public/lab/index.html, a page without access to this site, which is gone once the file is here.

const PATIENCE = 180000 // Python and its packages are 10 to 40 MB when they are not in the browser yet
const MOST = 100_000_000

// All that the sandbox may have fetched by this page: Python itself and a font with Chinese letters
const PARTS = ['https://cdn.jsdelivr.net/pyodide/', 'https://cdn.jsdelivr.net/npm/@expo-google-fonts/noto-sans-sc@']

async function part({ id, url, integrity }) {
  try {
    const { href } = new URL(url)
    if (!PARTS.some(start => href.startsWith(start))) throw new Error('not a part')
    const answer = await fetch(href, { credentials: 'omit', cache: 'force-cache', ...(integrity ? { integrity: String(integrity) } : {}) })
    if (!answer.ok) throw new Error(String(answer.status))
    return { kind: 'have', id, bytes: await answer.arrayBuffer(), type: answer.headers.get('content-type') ?? '' }
  } catch { return { kind: 'have', id } }
}

export function run(code, name) {
  return new Promise((ok, no) => {
    const frame = Object.assign(document.createElement('iframe'), { src: '/lab/index.html', title: 'File maker', tabIndex: -1 })
    frame.sandbox = 'allow-scripts' // and not allow-same-origin
    frame.setAttribute('aria-hidden', 'true')
    frame.style.cssText = 'position:fixed;width:0;height:0;border:0;visibility:hidden'
    const done = (end, value) => { clearTimeout(timer); removeEventListener('message', hear); frame.remove(); end(value) }
    const fail = message => done(no, new Error(`This file could not be made: ${String(message).slice(0, 300).replace(/\.$/, '')}. Please ask for it again and mention this.`))
    const hear = ({ source, data }) => {
      if (source !== frame.contentWindow) return
      if (data.kind === 'ready') frame.contentWindow.postMessage({ code, name }, '*')
      else if (data.kind === 'need') part(data).then(said => frame.contentWindow?.postMessage(said, '*', said.bytes ? [said.bytes] : []))
      else if (data.kind === 'failed') fail(data.message)
      else if (data.kind === 'made') {
        if (!(data.bytes instanceof ArrayBuffer) || !data.bytes.byteLength) fail('it is empty')
        else if (data.bytes.byteLength > MOST) fail('it is too large')
        else done(ok, new Uint8Array(data.bytes))
      }
    }
    const timer = setTimeout(() => fail('it took too long'), PATIENCE)
    addEventListener('message', hear)
    document.body.append(frame)
  })
}
