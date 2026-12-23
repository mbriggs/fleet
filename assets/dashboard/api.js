const API_TIMEOUT_MS = 15000;
export async function api(path, opts = {}) {
  let res;
  try {
    res = await fetch(path, { ...opts, signal: opts.signal || AbortSignal.timeout(API_TIMEOUT_MS) });
  } catch (err) {
    if (err && (err.name === 'TimeoutError' || err.name === 'AbortError')) {
      throw new Error(`The daemon did not answer ${path} within ${API_TIMEOUT_MS / 1000}s`);
    }
    throw err;
  }
  if (!res.ok) {
    const err = await res.json().catch(() => ({ error: res.statusText }));
    throw Object.assign(new Error(err.error || res.statusText), { status: res.status });
  }
  return res.json();
}
export const postJson = (path, body, method = 'POST') => api(path, {
  method,
  headers: { 'content-type': 'application/json' },
  body: JSON.stringify(body ?? {}),
});
