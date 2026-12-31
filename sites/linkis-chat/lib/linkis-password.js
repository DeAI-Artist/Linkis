// linkis-password.js
// 密码 → 钱包。只在浏览器里计算，密码和私钥不发给任何服务器。只依赖 ethers v6。
// 密码和私钥严格绑定：同一个密码在任何站点、任何设备上永远是同一个地址。
// 两个站点用同一份文件，不要改里面的常量：改了，所有人的地址都会变。
import { Wallet, getBytes, hexlify, randomBytes, scrypt, toUtf8Bytes } from 'ethers'

const SALT = toUtf8Bytes('linkis-password/v1')
const clean = password => password.normalize('NFKC').trim()

// 用密码打开钱包，返回 ethers.Wallet。故意算得慢（约 1 秒），让别人猜密码也慢。
// onProgress 收到 0 到 1 的进度。
export async function passwordWallet(password, onProgress = () => {}) {
  const text = clean(password)
  if (!text) throw new Error('请输入密码')
  return new Wallet(await scrypt(toUtf8Bytes(text), SALT, 2 ** 17, 8, 1, 32, onProgress))
}

// 密码够强就返回空字符串，否则返回要显示的警告。只是警告，不拦用户。
export function passwordWarning(password) {
  const text = clean(password), different = new Set(text).size
  const kinds = [/[a-z]/, /[A-Z]/, /[0-9]/, /[^a-zA-Z0-9]/].filter(kind => kind.test(text)).length
  if (text.length >= 16 && kinds >= 2 && different >= 10) return ''
  if (text.length >= 12 && kinds >= 3 && different >= 8) return ''
  return '⚠️ 这个密码太容易猜。密码就是你的私钥：猜中的人能拿走全部资产，用了相同密码的人会进入同一个账户。'
    + '请用 12 位以上、同时有大小写字母和数字的密码。'
}

// 生成一个猜不出来的密码，形如 k7rmq-2xw9d-…
export function suggestPassword() {
  const letters = 'abcdefghijkmnpqrstuvwxyz23456789'
  for (;;) {
    const text = [...randomBytes(20)].map(byte => letters[byte % 32]).join('').replace(/(.{5})(?=.)/g, '$1-')
    if (!passwordWarning(text)) return text
  }
}

// ---- 保持登录 ----
// 私钥加密后存在这个浏览器里，解密用的钥匙由浏览器保管，读不出来。7 天后失效。

const STAYS = 7 * 24 * 3600 * 1000
const kept = (mode, work) => new Promise((ok, bad) => {
  const opening = indexedDB.open('linkis-login', 1)
  opening.onupgradeneeded = () => opening.result.createObjectStore('wallet')
  opening.onerror = () => bad(opening.error)
  opening.onsuccess = () => {
    const change = opening.result.transaction('wallet', mode), asked = work(change.objectStore('wallet'))
    change.oncomplete = () => { opening.result.close(); ok(asked.result) }
    change.onerror = change.onabort = () => { opening.result.close(); bad(change.error) }
  }
})

// 登录后调用一次，刷新页面就不用再输密码。
export async function remember(wallet) {
  const key = await crypto.subtle.generateKey({ name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'])
  const iv = randomBytes(12)
  const sealed = await crypto.subtle.encrypt({ name: 'AES-GCM', iv }, key, getBytes(wallet.privateKey))
  await kept('readwrite', store => store.put({ key, iv, sealed, until: Date.now() + STAYS }, 'one'))
}

// 打开页面时调用：还在登录就返回钱包，否则返回 null。
export async function remembered() {
  const one = await kept('readonly', store => store.get('one'))
  if (!one || one.until < Date.now()) return null
  const opened = await crypto.subtle.decrypt({ name: 'AES-GCM', iv: one.iv }, one.key, one.sealed)
  return new Wallet(hexlify(new Uint8Array(opened)))
}

// 退出登录。
export const signOut = () => kept('readwrite', store => store.delete('one'))
