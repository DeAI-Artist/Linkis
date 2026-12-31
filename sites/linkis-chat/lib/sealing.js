// Seals texts so that only one seat of the network can read them: X25519, SHA-256
// and AES-GCM, as chain/challenge_texts.go has it.

const encoder = new TextEncoder()

export const hex = bytes => [...bytes].map(byte => byte.toString(16).padStart(2, '0')).join('')
export const base64 = bytes => { let text = ''; for (const byte of bytes) text += String.fromCharCode(byte); return btoa(text) }
export const unbase64 = text => Uint8Array.from(atob(text), one => one.charCodeAt(0))
export const digest = async bytes => new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))

const curves = () => import('@noble/curves/ed25519')
const ONCE = { name: 'AES-GCM', iv: new Uint8Array(12) } // each key is used for one message only

async function cipher(shared, from, to) {
  const label = encoder.encode('linkis challenge texts v1')
  const all = new Uint8Array(label.length + 96)
  all.set(label); all.set(shared, label.length); all.set(from, label.length + 32); all.set(to, label.length + 64)
  return crypto.subtle.importKey('raw', await digest(all), 'AES-GCM', false, ['encrypt', 'decrypt'])
}

export async function keyPair() {
  const secret = crypto.getRandomValues(new Uint8Array(32))
  return { secret, public: (await curves()).x25519.getPublicKey(secret) }
}

// Seals to a seat, once its key is seen to be signed by the seat itself
export async function seal(chain, texts, { seat, key, signature }) {
  const { ed25519, x25519 } = await curves(), to = unbase64(key), own = await keyPair()
  if (!ed25519.verify(signature.slice(2), encoder.encode(`linkis challenge text key\n${chain}\n${hex(to)}`), seat.slice(2))) throw new Error('this key is not signed by the seat')
  const box = await crypto.subtle.encrypt(ONCE, await cipher(x25519.getSharedSecret(own.secret, to), own.public, to), encoder.encode(JSON.stringify(texts)))
  return { seat, key: base64(own.public), box: base64(new Uint8Array(box)) }
}

export async function open({ key, box }, own) {
  const { x25519 } = await curves(), from = unbase64(key)
  return new Uint8Array(await crypto.subtle.decrypt(ONCE, await cipher(x25519.getSharedSecret(own.secret, from), from, own.public), unbase64(box)))
}
