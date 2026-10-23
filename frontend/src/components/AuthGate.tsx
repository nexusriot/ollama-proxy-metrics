import { type FormEvent, type ReactNode, useCallback, useEffect, useState } from 'react'
import { api, UNAUTHORIZED } from '../api'

interface Props {
  // children receives whether auth is on (to show a sign-out button) and the
  // sign-out action itself.
  children: (authRequired: boolean, logout: () => void) => ReactNode
}

type State = 'checking' | 'login' | 'ready'

// AuthGate shows a sign-in form when the admin API requires a token, and the
// dashboard otherwise. It also takes over whenever any call reports 401, e.g.
// after the session cookie expires or the token is rotated.
export function AuthGate({ children }: Props) {
  const [state, setState] = useState<State>('checking')
  const [authRequired, setAuthRequired] = useState(false)
  const [token, setToken] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  const check = useCallback(async () => {
    try {
      const s = await api.session()
      setAuthRequired(s.auth_required)
      setState(!s.auth_required || s.authenticated ? 'ready' : 'login')
    } catch (e) {
      setError(String(e))
      setState('login')
    }
  }, [])

  useEffect(() => { void check() }, [check])

  useEffect(() => {
    const onUnauthorized = () => setState('login')
    window.addEventListener(UNAUTHORIZED, onUnauthorized)
    return () => window.removeEventListener(UNAUTHORIZED, onUnauthorized)
  }, [])

  async function submit(e: FormEvent) {
    e.preventDefault()
    setBusy(true)
    setError(null)
    try {
      if (await api.login(token)) {
        setToken('')
        setState('ready')
      } else {
        setError('Invalid token')
      }
    } catch (err) {
      setError(String(err))
    } finally {
      setBusy(false)
    }
  }

  const logout = useCallback(() => {
    void api.logout().catch(() => undefined).finally(() => setState('login'))
  }, [])

  if (state === 'checking') return null
  if (state === 'ready') return <>{children(authRequired, logout)}</>

  return (
    <div className="login-wrap">
      <form className="login-card" onSubmit={submit}>
        <h1><span style={{ fontSize: 22 }}>🦙</span> Ollama Proxy</h1>
        <p>Enter the admin token (<code>ADMIN_TOKEN</code>) to open the dashboard.</p>
        <input
          type="password"
          autoFocus
          autoComplete="current-password"
          placeholder="Admin token"
          value={token}
          onChange={e => setToken(e.target.value)}
        />
        {error && <div className="login-error">{error}</div>}
        <button type="submit" disabled={busy || !token}>{busy ? 'Signing in…' : 'Sign in'}</button>
      </form>
    </div>
  )
}
