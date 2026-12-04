/**
 * Values without what says nothing, for showing them.
 *
 * This module has no dependencies so it runs under `node --test`.
 */


const isContainer = (value) => typeof value === 'object' && value !== null

const withoutNulls = (value) => isContainer(value) ? removeNullValues(value) : value

// an object or a list is kept while it holds something, anything else unless it is null
const saysSomething = (value) => isContainer(value) ? Object.keys(value).length > 0 : value !== null


/**
 * `value` (an object or a list) without the members and elements that are `null`, and without
 * those that are objects or lists with nothing left in them, at every depth.
 *
 * A list stays a list: its elements are not turned into the members `0`, `1`, … of an object.
 */
export const removeNullValues = (value) => {
  if (Array.isArray(value)) return value.map(withoutNulls).filter(saysSomething)

  return Object.fromEntries(
    Object.entries(value)
      .map(([key, member]) => [key, withoutNulls(member)])
      .filter(([, member]) => saysSomething(member)),
  )
}
