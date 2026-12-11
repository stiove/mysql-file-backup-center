// 统一处理同源接口与服务端返回的错误。
export async function request(path, method = 'GET', body) {
  const response = await fetch(`/api${path}`, {
    method,
    credentials: 'same-origin',
    cache: 'no-store',
    headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  const result = await response.json().catch(() => ({}))
  if (!response.ok) {
    throw new Error(result.error || (response.status === 401 ? '管理凭据验证失败' : `请求失败（${response.status}）`))
  }
  return result
}
