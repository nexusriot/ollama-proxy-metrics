const BASE = '/admin/api'

export interface Summary {
  total_requests: number
  prompt_tokens: number
  completion_tokens: number
  total_tokens: number
  avg_duration_ms: number
  cost: number
  unique_sessions: number
  unique_models: string[]
  error_count: number
}

export interface RequestRow {
  id: number
  request_id: string
  session_id: string
  timestamp: string
  endpoint: string
  method: string
  model: string
  stream: boolean
  status_code: number
  duration_ms: number
  ttft_ms: number
  request_bytes: number
  response_bytes: number
  prompt_tokens: number
  completion_tokens: number
  total_tokens: number
  cost: number
  error_message: string
  client_ip: string
  user_agent: string
  prompt_text: string
  response_text: string
  tokens_estimated: boolean
  cached: boolean
  api_key: string
}

export interface RequestsResponse {
  data: RequestRow[]
  total: number
  limit: number
  offset: number
}

export interface DailyStat {
  date: string
  total_requests: number
  prompt_tokens: number
  completion_tokens: number
  total_tokens: number
  avg_duration_ms: number
  cost: number
  error_count: number
}

export interface SessionStat {
  session_id: string
  total_requests: number
  prompt_tokens: number
  completion_tokens: number
  total_tokens: number
  avg_duration_ms: number
  cost: number
  first_seen: string
  last_seen: string
}

export interface ModelStat {
  model: string
  total_requests: number
  prompt_tokens: number
  completion_tokens: number
  total_tokens: number
  avg_duration_ms: number
  avg_ttft_ms: number
  tokens_per_sec: number
  cost: number
  error_count: number
  first_seen: string
  last_seen: string
}

export interface StatusCount {
  status_code: number
  count: number
}

export interface ModelRate {
  prompt_per_1k: number
  completion_per_1k: number
}

export interface Pricing {
  currency: string
  default: ModelRate
  models: Record<string, ModelRate>
}

export interface SessionState {
  auth_required: boolean
  authenticated: boolean
}

export interface KeyUsage {
  tokens: number
  cost: number
}

export interface KeyReport {
  name: string
  rpm: number
  tokens_per_day: number
  cost_per_day: number
  models: string[]
  manage: boolean
  disabled: boolean
  usage: KeyUsage
}

export interface KeysReport {
  enabled: boolean
  require_key: boolean
  day: string
  keys: KeyReport[]
}

// UNAUTHORIZED is dispatched on window whenever the API answers 401, so the
// login gate can take over no matter which call noticed the expired session.
export const UNAUTHORIZED = 'opm:unauthorized'

export class AuthError extends Error {}

async function check(path: string, res: Response): Promise<Response> {
  if (res.status === 401) {
    window.dispatchEvent(new Event(UNAUTHORIZED))
    throw new AuthError('Not signed in')
  }
  if (!res.ok) throw new Error(`API ${path}: ${res.status} ${res.statusText}`)
  return res
}

async function get<T>(path: string): Promise<T> {
  const res = await check(path, await fetch(BASE + path))
  return res.json() as Promise<T>
}

async function post<T>(path: string): Promise<T> {
  const res = await check(path, await fetch(BASE + path, { method: 'POST' }))
  return res.json() as Promise<T>
}

export interface RequestParams {
  limit?: number
  offset?: number
  model?: string
  session?: string
  key?: string
  q?: string
  since?: string
  until?: string
  status?: number
  errors?: boolean
}

function requestsQuery(params: RequestParams): URLSearchParams {
  const q = new URLSearchParams()
  if (params.limit)   q.set('limit',   String(params.limit))
  if (params.offset)  q.set('offset',  String(params.offset))
  if (params.model)   q.set('model',   params.model)
  if (params.session) q.set('session', params.session)
  if (params.key)     q.set('key',     params.key)
  if (params.q)       q.set('q',       params.q)
  if (params.since)   q.set('since',   params.since)
  if (params.until)   q.set('until',   params.until)
  if (params.status)  q.set('status',  String(params.status))
  if (params.errors)  q.set('errors',  'true')
  return q
}

export const api = {
  // Login state is fetched directly: a 401 here is an answer, not an error.
  session: async (): Promise<SessionState> => {
    const res = await fetch(BASE + '/session')
    if (!res.ok) throw new Error(`API /session: ${res.status} ${res.statusText}`)
    return res.json() as Promise<SessionState>
  },
  login: async (token: string): Promise<boolean> => {
    const res = await fetch(BASE + '/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token }),
    })
    if (res.status === 401) return false
    if (!res.ok) throw new Error(`API /login: ${res.status} ${res.statusText}`)
    return true
  },
  logout:     ()           => post<{ status: string }>('/logout'),
  keys:       ()           => get<KeysReport>('/keys'),

  summary:    ()           => get<Summary>('/summary'),
  cleanup:    ()           => post<{ status: string }>('/cleanup'),
  daily:      (days = 30)  => get<DailyStat[]>(`/daily?days=${days}`),
  sessions:   (limit = 50) => get<SessionStat[]>(`/sessions?limit=${limit}`),
  models:     ()           => get<string[]>('/models'),
  modelStats: ()           => get<ModelStat[]>('/model-stats'),
  pricing:    ()           => get<Pricing>('/pricing'),

  // Status-code facet for the current filters. The status/errors selection is
  // dropped server-side so the chips keep showing the codes you filtered out.
  statusCounts: (params: RequestParams) =>
    get<StatusCount[]>(`/status-counts?${requestsQuery({ ...params, status: undefined, errors: false })}`),

  requests:   (params: RequestParams) =>
    get<RequestsResponse>(`/requests?${requestsQuery(params)}`),

  // URL for the export download (CSV by default, or JSON), honoring all filters.
  exportUrl: (params: RequestParams & { format?: 'csv' | 'json' }) => {
    const q = requestsQuery(params)
    if (params.format) q.set('format', params.format)
    return `${BASE}/export?${q}`
  },

  // Open a Server-Sent Events stream of newly recorded requests.
  streamUrl: () => `${BASE}/stream`,
}
