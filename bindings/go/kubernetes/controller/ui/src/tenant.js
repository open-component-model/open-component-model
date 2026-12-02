/**
 * Tenants of usages.
 *
 * The service keeps one usage of an artefact per tenant that selects it, each with assessments
 * and rescorings of its own. What it answers about a usage says in `tenant` whose it
 * is; the empty string is the empty tenant (uploads and imports). A principal that sees several
 * tenants gets one entry per tenant for the same artefact.
 *
 * This module has no dependency so it runs under `node --test`.
 */


/**
 * The tenant an entry (or an ocm node) names, `null` if it names none.
 */
export const tenantOf = (entry) => {
  return typeof entry?.tenant === 'string' ? entry.tenant : null
}


/**
 * The distinct tenants entries name, sorted. Entries without a tenant do not count.
 */
export const distinctTenants = (entries) => {
  return [...new Set(entries.map(tenantOf).filter((tenant) => tenant !== null))].sort()
}


/**
 * Whether entries belong to more than one tenant: only then two of them can look identical, and
 * only then the tenant is worth showing.
 */
export const severalTenants = (entries) => {
  return distinctTenants(entries).length > 1
}


/**
 * The key of a usage: the identity of the artefact and the tenant. Without a tenant (`null` or
 * `undefined`) it is the identity alone; the empty tenant has a key of its own.
 */
export const usageKey = (identity, tenant) => {
  if (tenant === null || tenant === undefined) return identity
  return `${identity}_tenant:${tenant}`
}


export const tenantLabel = (tenant) => {
  return tenant === '' ? 'no tenant' : tenant
}


/**
 * The one tenant a pattern of a role binding names, `null` if the pattern is not the name of a
 * tenant (the patterns are regular expressions which have to match the whole name). A tenant is
 * empty, one DNS label, or two of them joined by `/`.
 */
export const literalTenant = (pattern) => {
  // escaped punctuation is the punctuation itself
  const name = pattern.replace(/\\([^A-Za-z0-9])/g, '$1')
  if (name === '') return name

  const labels = name.split('/')

  return labels.length <= 2 && labels.every((label) => /^[a-z0-9-]+$/.test(label)) ? name : null
}


/**
 * Whether one of the role bindings of a user (`bindings` of `auth/user`: `[{role, tenants}]`) is
 * for the tenant. A pattern this cannot evaluate counts as matching: the service decides.
 */
export const bindingsCover = (bindings, tenant) => {
  return bindings.some((binding) => (binding.tenants ?? []).some((pattern) => {
    try {
      return new RegExp(`^(?:${pattern})$`).test(tenant)
    } catch {
      return true
    }
  }))
}


/**
 * The tenants a user can choose between, sorted: those its role bindings name, and those seen in
 * what the service answered as far as a binding covers them. Without bindings (a service that
 * does not report them) everything seen counts.
 */
export const knownTenants = ({
  bindings,
  seen,
}) => {
  const named = (bindings ?? []).flatMap((binding) => binding.tenants ?? [])
    .map(literalTenant)
    .filter((tenant) => tenant !== null)
  const visible = bindings ? seen.filter((tenant) => bindingsCover(bindings, tenant)) : seen

  return [...new Set([...named, ...visible])].sort()
}
