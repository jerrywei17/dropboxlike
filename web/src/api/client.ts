// Transport for the REST gateway (design.md §7.9): every RPC is
// POST /api/dbx.v1.<Service>/<Method> with a protojson body.
import { accessToken, refresh } from './session'

/** gRPC status codes the UI distinguishes. */
export const Code = {
  Cancelled: 1,
  InvalidArgument: 3,
  NotFound: 5,
  AlreadyExists: 6,
  PermissionDenied: 7,
  ResourceExhausted: 8,
  FailedPrecondition: 9,
  Aborted: 10,
  Unavailable: 14,
  Unauthenticated: 16,
} as const

export class ApiError extends Error {
  constructor(
    message: string,
    /** gRPC status code; 0 when the failure was not a gRPC status. */
    readonly code: number,
    readonly httpStatus: number,
  ) {
    super(message)
    this.name = 'ApiError'
  }
}

async function toError(res: Response): Promise<ApiError> {
  const body = (await res.json().catch(() => null)) as { code?: number; message?: string } | null
  return new ApiError(body?.message || res.statusText || `HTTP ${res.status}`, body?.code ?? 0, res.status)
}

interface CallOptions {
  /** AuthService.Register and friends need no token. */
  anonymous?: boolean
  signal?: AbortSignal
}

/** Commit RPCs may hit a serialization retry on the server (Aborted). */
const ABORTED_RETRIES = 3

async function post(method: string, body: unknown, opts: CallOptions): Promise<Response> {
  for (let attempt = 0; ; attempt++) {
    const headers: Record<string, string> = { 'Content-Type': 'application/json' }
    if (!opts.anonymous) {
      const token = await accessToken()
      if (!token) throw new ApiError('not logged in', Code.Unauthenticated, 401)
      headers.Authorization = `Bearer ${token}`
    }
    const res = await fetch(`/api/dbx.v1.${method}`, {
      method: 'POST',
      headers,
      body: JSON.stringify(body ?? {}),
      signal: opts.signal,
    })
    if (res.ok) return res
    const err = await toError(res)
    // A token can expire between the check and the server; refresh once.
    if (err.code === Code.Unauthenticated && !opts.anonymous && attempt === 0) {
      if (await refresh()) continue
    }
    if (err.code === Code.Aborted && attempt < ABORTED_RETRIES) continue
    throw err
  }
}

/** Unary RPC. */
export async function rpc<Res>(method: string, req: unknown = {}, opts: CallOptions = {}): Promise<Res> {
  const res = await post(method, req, opts)
  return (await res.json()) as Res
}

/**
 * Server-streaming RPC: the gateway answers with NDJSON, one
 * {"result": …} or {"error": …} per line. Collects every result.
 */
export async function rpcStream<Res>(method: string, req: unknown = {}, opts: CallOptions = {}): Promise<Res[]> {
  const res = await post(method, req, opts)
  if (!res.body) return []
  const out: Res[] = []
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader()
  let buf = ''
  const take = (line: string) => {
    if (!line.trim()) return
    const msg = JSON.parse(line) as { result?: Res; error?: { code: number; message: string } }
    if (msg.error) throw new ApiError(msg.error.message, msg.error.code, 200)
    if (msg.result) out.push(msg.result)
  }
  for (;;) {
    const { value, done } = await reader.read()
    if (done) break
    buf += value
    let nl: number
    while ((nl = buf.indexOf('\n')) >= 0) {
      take(buf.slice(0, nl))
      buf = buf.slice(nl + 1)
    }
  }
  take(buf)
  return out
}
