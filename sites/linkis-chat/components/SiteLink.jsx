'use client'

import { signer } from '@/lib/session'

// Every link to linkis.site is one of these, because it also signs in there. The new page asks for
// the account, and it is given only to linkis.site and only in the window opened here: from page to
// page inside this browser, in no address and over no server. When no window can be opened, or
// nobody is signed in, it is an ordinary link.
export default function SiteLink({ className, children }) {
  return <a className={className} href="https://linkis.site/app#stake" target="_blank" rel="noreferrer" onClick={open}>{children}</a>
}

function open(event) {
  const wallet = signer(), site = location.hostname === 'localhost' ? 'http://localhost:3056' : 'https://linkis.site'
  const page = wallet && window.open(site + '/from-chat', '_blank')
  if (!page) return
  event.preventDefault()
  const answer = ({ source, origin, data }) => {
    if (source !== page || origin !== site || data?.type !== 'linkis:ready') return
    stop()
    if (signer() === wallet) page.postMessage({ type: 'linkis:account', key: wallet.privateKey }, site)
  }
  const stop = () => { clearTimeout(timer); removeEventListener('message', answer) }
  const timer = setTimeout(stop, 60000)
  addEventListener('message', answer)
}
