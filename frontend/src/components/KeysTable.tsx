import type { KeysReport } from '../api'
import { fmtCost } from '../format'

interface Props {
  data: KeysReport | null
  loading: boolean
  onSelectKey: (name: string) => void
  currency: string
}

// usageCell shows today's usage against a daily ceiling, when there is one,
// turning yellow past 80% and red once the key is cut off.
function usageCell(used: string, limit: number, fmt: (n: number) => string, ratio: number) {
  if (limit <= 0) return <>{used} <span style={{ color: 'var(--muted)' }}>/ ∞</span></>
  const color = ratio >= 1 ? 'var(--red)' : ratio >= 0.8 ? 'var(--yellow)' : 'inherit'
  return <span style={{ color }}>{used} <span style={{ color: 'var(--muted)' }}>/ {fmt(limit)}</span></span>
}

export function KeysTable({ data, loading, onSelectKey, currency }: Props) {
  if (!loading && data && !data.enabled) {
    return (
      <div className="section">
        <div className="section-header"><h2>API keys</h2></div>
        <div className="empty">
          No API keys configured. Set <code>KEYS_PATH</code> to a keys file to issue keys with
          their own rate limits, daily budgets and model allowlists.
        </div>
      </div>
    )
  }

  const keys = data?.keys ?? []
  return (
    <div className="section">
      <div className="section-header">
        <h2>API keys</h2>
        <span style={{ fontSize: 12, color: 'var(--muted)' }}>
          {data?.require_key ? 'keys required' : 'keys optional'} · usage for {data?.day ?? '—'} (UTC) · click a row to filter requests
        </span>
      </div>
      <div className="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Key</th>
              <th>Requests/min</th>
              <th>Tokens today</th>
              <th>Cost today</th>
              <th>Models</th>
              <th>Manage</th>
              <th>Status</th>
            </tr>
          </thead>
          <tbody>
            {loading && !data ? (
              Array.from({ length: 3 }).map((_, i) => (
                <tr key={i}>
                  {Array.from({ length: 7 }).map((__, j) => (
                    <td key={j}><div className="skeleton" style={{ width: '80%' }} /></td>
                  ))}
                </tr>
              ))
            ) : keys.length === 0 ? (
              <tr><td colSpan={7} className="empty">The keys file defines no keys.</td></tr>
            ) : keys.map(k => (
              <tr key={k.name} onClick={() => onSelectKey(k.name)} style={{ cursor: 'pointer' }}>
                <td className="mono">{k.name}</td>
                <td className="mono">{k.rpm > 0 ? k.rpm : '∞'}</td>
                <td className="mono">
                  {usageCell(k.usage.tokens.toLocaleString(), k.tokens_per_day, n => n.toLocaleString(),
                    k.tokens_per_day > 0 ? k.usage.tokens / k.tokens_per_day : 0)}
                </td>
                <td className="mono">
                  {usageCell(fmtCost(k.usage.cost, currency), k.cost_per_day, n => fmtCost(n, currency),
                    k.cost_per_day > 0 ? k.usage.cost / k.cost_per_day : 0)}
                </td>
                <td className="mono" style={{ fontSize: 12 }}>{k.models.length ? k.models.join(', ') : 'all'}</td>
                <td>{k.manage ? 'yes' : '—'}</td>
                <td style={{ color: k.disabled ? 'var(--red)' : 'var(--green)' }}>{k.disabled ? 'disabled' : 'active'}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  )
}
