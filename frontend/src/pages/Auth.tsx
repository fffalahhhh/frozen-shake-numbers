import { useRef, useState, type FormEvent, type ReactNode } from 'react'
import type { ConfirmationResult, RecaptchaVerifier } from 'firebase/auth'
import { api, ApiError, type User } from '../api'
import { useSession } from '../session'

function AuthCard({ eyebrow, title, sub, children }: { eyebrow: string; title: string; sub: string; children: ReactNode }) {
  return (
    <div className="authWrap">
      <div className="authCard">
        <img className="logo" src="/icons/icon-192.png" alt="Shaky" />
        <span className="brandChip">{eyebrow}</span>
        <h1>{title}</h1>
        <p className="sub">{sub}</p>
        {children}
      </div>
    </div>
  )
}

/** Shared submit handling: busy state + API error message. */
function useSubmit(fn: () => Promise<void>) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const onSubmit = async (e: FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError('')
    try {
      await fn()
    } catch (err) {
      setError(err instanceof ApiError ? err.message : 'Something went wrong')
    } finally {
      setBusy(false)
    }
  }
  return { busy, error, onSubmit }
}

const firebaseMessages: Record<string, string> = {
  'auth/invalid-verification-code': 'That code is wrong. Check the SMS and try again.',
  'auth/code-expired': 'That code has expired. Request a new one.',
  'auth/too-many-requests': 'Too many attempts. Please try again later.',
  'auth/invalid-phone-number': 'Enter a valid 10-digit mobile number.',
  'auth/network-request-failed': 'You’re offline. Connect and try again.',
}
const firebaseError = (e: unknown) =>
  new ApiError(400, 'firebase', firebaseMessages[(e as { code?: string }).code ?? ''] ?? 'Couldn’t send or check the code. Please try again.')

/** Phone + SMS code. Firebase sends and checks the code; our API checks the number is allowed and starts the session. */
export function Login() {
  const { signIn } = useSession()
  const [phone, setPhone] = useState('')
  const [code, setCode] = useState('')
  const [confirm, setConfirm] = useState<ConfirmationResult | null>(null)
  const verifier = useRef<RecaptchaVerifier | null>(null)
  const e164 = '+91' + phone

  const send = useSubmit(async () => {
    await api('/auth/phone/check', 'POST', { phone: e164 })
    const fb = await import('../firebase')
    verifier.current ??= new fb.RecaptchaVerifier(fb.auth, 'recaptcha', { size: 'invisible' })
    try {
      setConfirm(await fb.signInWithPhoneNumber(fb.auth, e164, verifier.current))
      setCode('')
    } catch (e) {
      verifier.current.clear()
      verifier.current = null
      throw firebaseError(e)
    }
  })

  const verify = useSubmit(async () => {
    const fb = await import('../firebase')
    const cred = await confirm!.confirm(code).catch((e) => { throw firebaseError(e) })
    const { user } = await api<{ user: User }>('/auth/firebase', 'POST', { idToken: await cred.user.getIdToken() })
    await fb.signOut(fb.auth) // our session cookie is the only session
    await signIn(user)
  })

  return (
    <AuthCard eyebrow="Shaky" title={confirm ? 'Check your SMS' : 'Welcome back'} sub={confirm ? `Enter the 6-digit code sent to ${e164}.` : 'Sign in with your mobile number.'}>
      {!confirm ? (<>
        <form onSubmit={send.onSubmit}>
          <label className="field">
            <span>Mobile number</span>
            <div className="phoneInput">
              <span>🇮🇳 +91</span>
              <input type="tel" inputMode="numeric" autoComplete="tel-national" pattern="[6-9][0-9]{9}" maxLength={10} placeholder="98765 43210"
                title="10-digit Indian mobile number" value={phone} onChange={(e) => setPhone(e.target.value.replace(/\D/g, ''))} required />
            </div>
          </label>
          {send.error && <p className="formError">{send.error}</p>}
          <button className="btn block big" disabled={send.busy}>{send.busy ? 'Sending code…' : 'Send code'}</button>
        </form>
        <p className="alt">We’ll text you a 6-digit code. Only numbers added by your admin can sign in.</p>
      </>) : (<>
        <form onSubmit={verify.onSubmit}>
          <label className="field">
            <span>Code</span>
            <input className="codeInput" inputMode="numeric" autoComplete="one-time-code" pattern="[0-9]{6}" maxLength={6} title="6-digit code"
              value={code} onChange={(e) => setCode(e.target.value.replace(/\D/g, ''))} required autoFocus />
          </label>
          {verify.error && <p className="formError">{verify.error}</p>}
          <button className="btn block big" disabled={verify.busy}>{verify.busy ? 'Checking…' : 'Verify and sign in'}</button>
        </form>
        <p className="alt"><button type="button" className="link" onClick={() => setConfirm(null)}>Change number or resend code</button></p>
      </>)}
      <div id="recaptcha" />
    </AuthCard>
  )
}

/** Shown to a signed-in user who isn't a member of any shop yet. */
export function NoShop() {
  const { logout } = useSession()
  return (
    <AuthCard eyebrow="Almost there" title="No shop assigned yet" sub="Ask the admin to add you to a shop, then sign in again.">
      <p className="alt"><button className="link" onClick={logout}>Sign out</button></p>
    </AuthCard>
  )
}
