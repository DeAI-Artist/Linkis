// linkis-login.js
// 谷歌 / 苹果账户 → 钱包。同一个账户在任何站点、任何设备上永远是同一个地址。
// 只依赖 ethers v6。两个站点用同一份文件，不要改里面的常量：改了，所有人的地址都会变。
//
// 钱包的密钥不在任何一台服务器上。它背后的秘密分成 4 份，在 4 台机器上各一份，3 份才能算出一个钱包。
// 每台机器自己核对谷歌/苹果签发的登录凭证，把自己那份结果加密给当前这个浏览器标签页，附上证明；
// 只有浏览器能解开、拼出密钥。中途任何一方（包括转发请求的入口）都拿不到密钥，给错了也会被证明查出来。
import { SigningKey, Wallet, concat, hexlify, keccak256, randomBytes, toBeHex, toUtf8Bytes } from 'ethers'

export const SERVICE = 'https://chat.linkis.world/login/'
const NEED = 3
const KEYS = [
  '0x03d8d8381b267dbdb5d1514a0cdc92de924c26179a922f6fe0207d28a358003470',
  '0x02e2cda524d590b894d26915cb053fc1c038f002518f4943d049bd0ca88be88f77',
  '0x02198a7f54fdca517d3426ceefa1a851e3b547b2c75fdd015f6daac884414ca992',
  '0x02758fef8cd754a343eac6480da97bedb92d9f76122d698321923ed4303408b210',
]

const DOMAIN = 'linkis-login/v1|'
const N = 0xfffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141n
const mod = value => ((value % N) + N) % N
const hex32 = value => toBeHex(value, 32)
const times = (scalar, point) => SigningKey.computePublicKey(new SigningKey(hex32(scalar)).computeSharedSecret(point), true)
const onBase = scalar => SigningKey.computePublicKey(hex32(scalar), true)
const plus = (a, b) => SigningKey.addPoints(a, b, true)
const hash = (label, ...parts) => keccak256(concat([toUtf8Bytes(DOMAIN + label), ...parts]))
const inverse = value => {
  let [a, b, x, y] = [mod(value), N, 1n, 0n]
  while (a > 1n) [a, b, x, y] = [b % a, a, y - (b / a) * x, x]
  return mod(x)
}

function accountPoint(account) {
  for (let count = 0; ; count++) {
    const x = keccak256(toUtf8Bytes(`${DOMAIN}point|${account}|${count}`))
    try { return SigningKey.computePublicKey('0x02' + x.slice(2), true) } catch { /* 不是曲线上的点，换下一个 */ }
  }
}

function openPart(part, node, point, secret) {
  if (part.node !== node) throw new Error('answered for another node')
  const key = KEYS[node - 1]
  const opened = plus(part.c2, times(N - secret, part.c1))
  const minus = N - BigInt(part.c)
  const proof = hash('proof|', key, point, opened,
    plus(onBase(BigInt(part.z)), times(minus, key)), plus(times(BigInt(part.z), point), times(minus, opened)))
  if (mod(BigInt(proof)) !== BigInt(part.c)) throw new Error('its answer is wrong')
  return opened
}

// 每次登录用一把一次性的钥匙：登录凭证里的 nonce 是它的哈希，所以凭证被别人截走也没用。
export function newAttempt() {
  const secret = BigInt(hexlify(randomBytes(32))) % (N - 1n) + 1n
  const key = onBase(secret)
  return { secret, key, nonce: hash('nonce|', key) }
}

// 用登录凭证（ID token）换钱包。provider 是 'google' 或 'apple'。返回 ethers.Wallet。
export async function openWallet(provider, idToken, attempt, service = SERVICE) {
  const payload = idToken.split('.')[1].replace(/-/g, '+').replace(/_/g, '/')
  const account = `${provider}|${JSON.parse(atob(payload)).sub}`
  const point = accountPoint(account)
  const parts = new Map(), problems = []
  await new Promise(done => {
    let left = KEYS.length
    KEYS.forEach(async (_, at) => {
      const node = at + 1
      try {
        const answer = await fetch(service + node, {
          method: 'POST', headers: { 'content-type': 'application/json' },
          body: JSON.stringify({ token: idToken, key: attempt.key }), signal: AbortSignal.timeout(15000),
        })
        const said = await answer.json()
        if (!answer.ok) throw new Error(said.error)
        const opened = openPart(said, node, point, attempt.secret)
        if (parts.size < NEED) parts.set(node, opened)
      } catch (error) { problems.push(`${node}: ${error.message}`) }
      if (--left === 0 || parts.size === NEED) done()
    })
  })
  if (parts.size < NEED) throw new Error('登录没有成功：' + problems.join('；'))
  const nodes = [...parts.keys()].map(BigInt)
  const total = nodes.map(node => {
    const weight = nodes.filter(other => other !== node)
      .reduce((all, other) => mod(all * other * inverse(other - node)), 1n)
    return times(weight, parts.get(Number(node)))
  }).reduce(plus)
  return new Wallet(hash('key|', total))
}

// ---- 页面部分 ----

const script = src => new Promise((ok, bad) => {
  if (document.querySelector(`script[src="${src}"]`)?.dataset.ready) return ok()
  const tag = Object.assign(document.createElement('script'), { src, async: true })
  tag.onload = () => { tag.dataset.ready = '1'; ok() }
  tag.onerror = () => bad(new Error('打不开 ' + new URL(src).host))
  document.head.append(tag)
})

// 哪些登录方式开通了，以及它们的客户端 ID。
export async function loginClients(service = SERVICE) {
  return Promise.any(KEYS.map(async (_, at) => {
    const answer = await fetch(service + (at + 1), { signal: AbortSignal.timeout(10000) })
    if (!answer.ok) throw new Error('away')
    const { clients } = await answer.json()
    return { google: clients.google?.[0], apple: clients.apple?.[0] }
  }))
}

// 把谷歌按钮放进 element。登录过的用户刷新页面会自动登录，不用再点。
export async function googleButton(element, clientId, onWallet, onError = console.error) {
  await script('https://accounts.google.com/gsi/client')
  const attempt = newAttempt()
  google.accounts.id.initialize({
    client_id: clientId, nonce: attempt.nonce, auto_select: true,
    callback: ({ credential }) => openWallet('google', credential, attempt).then(onWallet, onError),
  })
  google.accounts.id.renderButton(element, { theme: 'outline', size: 'large', text: 'signin_with', locale: document.documentElement.lang || 'zh_CN' })
  google.accounts.id.prompt()
}

// 苹果登录，在按钮的点击事件里调用。returnURL 要和苹果后台登记的一字不差，并且和页面同域名。
// 先在页面加载时调用一次 prepareApple()，否则浏览器可能拦截弹窗。
export const prepareApple = () => script('https://appleid.cdn-apple.com/appleauth/static/jsapi/appleid/1/en_US/appleid.auth.js')
export async function appleSignIn(clientId, returnURL) {
  const attempt = newAttempt()
  AppleID.auth.init({ clientId, redirectURI: returnURL, nonce: attempt.nonce, scope: '', usePopup: true })
  const { authorization } = await AppleID.auth.signIn()
  return openWallet('apple', authorization.id_token, attempt)
}

// 退出：丢掉钱包变量，并让谷歌不再自动登录。
export const signOut = () => window.google?.accounts?.id.disableAutoSelect()
