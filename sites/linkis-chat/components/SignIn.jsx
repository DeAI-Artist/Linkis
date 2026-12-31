'use client'

import { useEffect, useRef, useState } from 'react'
import { openPassword, session, signIn } from '@/lib/session'
import Help from './Help'

// Password sign-in. Opens when session.asking is true.
export default function SignIn({ onDone, onCancel }) {
  const asking = session.use(now => Boolean(now.asking))
  const dialog = useRef(null)
  const [password, setPassword] = useState('')
  const [shown, setShown] = useState(false)
  const [weak, setWeak] = useState(false)
  const [busy, setBusy] = useState(0)
  const [error, setError] = useState('')
  const [fresh, setFresh] = useState(null)
  const [copied, setCopied] = useState(false)

  useEffect(() => {
    if (asking && !dialog.current.open) {
      dialog.current.showModal()
      import('@/lib/linkis-password')
    }
  }, [asking])

  function closed() {
    const signedIn = session.get().status === 'in'
    setPassword(''); setShown(false); setWeak(false); setBusy(0); setError(''); setFresh(null); setCopied(false)
    session.set({ asking: false })
    signedIn ? onDone() : onCancel()
  }

  async function type(text) {
    setPassword(text)
    setError('')
    setCopied(false)
    const { passwordWarning } = await import('@/lib/linkis-password')
    setWeak(text !== '' && passwordWarning(text) !== '')
  }

  async function generate() {
    const { suggestPassword } = await import('@/lib/linkis-password')
    setShown(true)
    await type(suggestPassword())
  }

  async function finish(wallet) {
    await signIn(wallet)
    dialog.current.close()
  }

  async function submit(event) {
    event.preventDefault()
    if (busy) return
    setBusy(0.02)
    setError('')
    try {
      const { wallet, isNew } = await openPassword(password, done => setBusy(Math.max(0.02, done)))
      if (isNew) setFresh(wallet)
      else await finish(wallet)
    } catch (problem) {
      setError(problem.code === 'unreachable' ? problem.message : 'Sign-in did not go through. Please try again.')
    }
    setBusy(0)
  }

  const copy = () => navigator.clipboard.writeText(password.normalize('NFKC').trim()).then(() => setCopied(true), () => setShown(true))

  return (
    <dialog ref={dialog} className="dialog" aria-labelledby="signin-title" onClose={closed}>
      {fresh ? (
        <div className="form">
          <h2 id="signin-title">Create a new account?</h2>
          <p className="muted">This password has not been used before. If you already have an account, you mistyped it: go back and try again.</p>
          <div className="secret">
            <span className="mono">{shown ? password.trim() : '•'.repeat(12)}</span>
            <button type="button" className="text-btn" onClick={() => setShown(!shown)}>{shown ? 'Hide' : 'Show'}</button>
            <button type="button" className="text-btn" onClick={copy}>{copied ? 'Copied' : 'Copy'}</button>
          </div>
          <p className="note">Save this password now. It cannot be reset or changed, and without it the account is lost.</p>
          <button type="button" className="btn btn--primary btn--wide" onClick={() => void finish(fresh)}>I saved it, create my account</button>
          <button type="button" className="btn btn--wide" onClick={() => setFresh(null)}>Go back</button>
        </div>
      ) : (
        <form className="form" onSubmit={submit}>
          <div className="setup__head">
            <h2 id="signin-title">Sign in with a password</h2>
            <Help label="How can a password be enough?">
              <p>There is no email and no user name. Your password itself opens your account: your browser turns it into the key of your account and sends it to nobody.</p>
              <p>The same password opens the same account on every device.</p>
            </Help>
          </div>
          <p className="muted">New here? Choose any password and your account is made for you. Coming back? Enter the same one.</p>
          <input type="text" name="username" autoComplete="username" value="Linkis" readOnly hidden />
          <div className="field">
            <div className="field__top">
              <label htmlFor="signin-password">Password</label>
              <button type="button" className="text-btn" onClick={() => setShown(!shown)}>{shown ? 'Hide' : 'Show'}</button>
            </div>
            <input
              id="signin-password" name="password" type={shown ? 'text' : 'password'} autoComplete="current-password" autoFocus
              autoCapitalize="none" spellCheck={false} disabled={busy > 0} value={password} onChange={event => void type(event.target.value)}
            />
            <button type="button" className="text-btn" disabled={busy > 0} onClick={() => void generate()}>Generate a strong password</button>
          </div>
          {weak && (
            <p className="note">
              ⚠️ This password is easy to guess. Whoever guesses it owns the account, and anyone who picks the same one shares it with you.
              Better: 12 or more characters with upper case, lower case and digits.
            </p>
          )}
          {error && <p className="note" role="alert">{error}</p>}
          <button type="submit" className="btn btn--primary btn--wide" disabled={busy > 0 || !password.trim()}>
            {busy > 0 && <span className="btn__fill" style={{ transform: `scaleX(${busy})` }} />}
            <span>{busy > 0 ? 'Opening your account…' : 'Continue'}</span>
          </button>
          <button type="button" className="btn btn--wide" onClick={() => dialog.current.close()}>Cancel</button>
        </form>
      )}
    </dialog>
  )
}
