/**
 * 对外门户 API 客户端。
 *
 * 它刻意不复用 apiFetch：后者会自动添加管理员 token 和 /api 前缀；
 * 门户只能访问 /v1/status 与 /v1/portal/*（包括模型目录测试），并让浏览器携带 HttpOnly 门户会话 Cookie。
 */
export interface PublicApiError extends Error {
  status: number
  body?: unknown
}

export async function publicFetch<T = unknown>(
  path: string,
  options: RequestInit = {},
): Promise<T> {
  const headers = new Headers(options.headers)
  headers.set("Accept", "application/json")
  const response = await fetch(path, {
    ...options,
    headers,
    credentials: "include",
  })
  const raw = await response.text()
  let body: unknown = undefined
  if (raw) {
    try {
      body = JSON.parse(raw)
    } catch {
      body = raw
    }
  }
  if (!response.ok) {
    throw Object.assign(
      new Error(
        (body as { error?: string })?.error ??
          (typeof body === "string" ? body : `HTTP ${response.status}`),
      ),
      { status: response.status, body },
    ) as PublicApiError
  }
  return body as T
}
