/**
 * The components the service tracks.
 *
 * What is scanned is said by scan policies (`GET api/v2/scan-policies`): each covers versions of
 * one component, for one tenant, and carries a summary of what was found. They are the only
 * place where the service names the components it knows, and the components the other pages can
 * show: a component is read from the repository of a policy.
 *
 * This module has no dependency so it runs under `node --test`.
 */


/**
 * Orders versions part by part, numbers as numbers: `1.10.0` comes after `1.9.0`, a leading `v`
 * does not count, and a version with a suffix (`1.2.0-rc.1`) comes before the one without.
 */
export const compareVersions = (left, right) => {
  const split = (version) => {
    const [core, ...suffix] = version.replace(/^v/, '').split(/[-+]/)
    return {
      parts: core.split('.'),
      suffix: suffix.join('-'),
    }
  }
  const comparePart = (l, r) => {
    const bothNumbers = /^\d+$/.test(l) && /^\d+$/.test(r)
    if (bothNumbers) return Number(l) - Number(r)
    return l.localeCompare(r)
  }

  const l = split(left)
  const r = split(right)

  for (let idx = 0; idx < Math.max(l.parts.length, r.parts.length); idx++) {
    if (idx >= l.parts.length) return -1
    if (idx >= r.parts.length) return 1

    const order = comparePart(l.parts.at(idx), r.parts.at(idx))
    if (order !== 0) return order
  }

  if (l.suffix === r.suffix) return 0
  if (l.suffix === '') return 1
  if (r.suffix === '') return -1
  return l.suffix.localeCompare(r.suffix)
}


/**
 * The versions of its component a policy covers, newest first. They are those its summary lists;
 * before the first summary, those the policy names itself, if it names any.
 */
const coveredVersions = (policy) => {
  const versions = policy.summary
    ? (policy.summary.versions ?? []).filter((v) => v.component === policy.spec.component).map((v) => v.version)
    : policy.spec.versions?.exact ?? []

  return [...new Set(versions)].sort(compareVersions).reverse()
}


/**
 * One entry per scan policy, sorted by component, tenant and id:
 *
 *   {id, name, tenant, versions, resources, scanned, pending, failed, findings, lastScanAt, error, isSuspended}
 *
 * - `versions`: the versions of the component the policy covers, newest first; empty while that
 *   is not known (the policy was not expanded yet, or covers more component versions than its
 *   summary lists).
 * - `resources`, `scanned`, `pending`, `failed`: counts of resources as the summary of the
 *   policy counts them, `null` before the first summary.
 * - `findings`: `[{type, severity, open}]`, the finding types with open findings.
 * - `error`: why the service could not expand the policy, `null` if it could.
 */
export const trackedComponents = (policies) => {
  return policies.filter((policy) => !policy.deleted_at).map((policy) => {
    const summary = policy.summary ?? null

    return {
      id: policy.id,
      name: policy.spec.component,
      tenant: policy.tenant,
      versions: coveredVersions(policy),
      resources: summary ? summary.resources : null,
      scanned: summary ? summary.scanned : null,
      pending: summary ? summary.pending : null,
      failed: summary ? summary.failed : null,
      findings: (summary?.findings ?? []).filter((finding) => finding.open > 0),
      lastScanAt: summary?.last_scan_at ?? null,
      error: policy.last_error || null,
      isSuspended: Boolean(policy.spec.suspend),
    }
  }).sort((left, right) => {
    return left.name.localeCompare(right.name)
      || left.tenant.localeCompare(right.tenant)
      || left.id.localeCompare(right.id)
  })
}
