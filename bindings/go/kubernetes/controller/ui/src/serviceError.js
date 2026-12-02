/**
 * What the service says in an answer that is an error.
 *
 * This module has no dependency so it runs under `node --test`.
 */


/**
 * The message of an error answer: `api/v2` answers `{"error": {"code": ..., "message": ...}}`, the
 * routes of odg-core answer plain text. `null` if the answer has no body.
 */
export const serviceMessage = (body) => {
  const text = (body ?? '').trim()
  if (!text) return null

  try {
    const message = JSON.parse(text)?.error?.message
    if (typeof message === 'string' && message) return message
  } catch {
    // plain text
  }

  return text
}


/**
 * The seconds a `Retry-After` header asks to wait (it holds seconds or an HTTP date), `null` if it
 * is absent or cannot be read.
 */
export const retryAfterSeconds = (header, now = Date.now()) => {
  const value = (header ?? '').trim()

  if (/^\d+$/.test(value)) return parseInt(value, 10)

  // an HTTP date starts with the name of the day
  const date = /^[A-Za-z]/.test(value) ? Date.parse(value) : NaN
  if (Number.isNaN(date)) return null

  return Math.max(0, Math.ceil((date - now) / 1000))
}


export const retryHint = (seconds) => {
  if (seconds === null || seconds === undefined) return 'try again later'
  if (seconds === 0) return 'try again now'
  return `try again in ${seconds} ${seconds === 1 ? 'second' : 'seconds'}`
}
