import PropTypes from 'prop-types'

import urljoin from 'url-join'
import { enqueueSnackbar } from 'notistack'

import {
  appendPresentParams,
  isTokenExpired,
} from './util'
import {
  ACCEPTED_JWT_VERSIONS,
  copyNotificationCfg,
  TOKEN_KEY,
} from './consts'
import { withDueDate } from './dueDate'
import {
  exportFileName,
  fileNameOf,
  omittedFindings,
} from './exchange'
import { withDescriptorDefaults } from './ocm/descriptor'
import {
  retryAfterSeconds,
  serviceMessage,
} from './serviceError'
import {
  isSessionEnded,
  mayForceRefresh,
} from './session'
import { distinctTenants } from './tenant'


export const API_RESPONSES = {
  RETRY: 'retry',
}
Object.freeze(API_RESPONSES)

const API_PREFIX =
  window.REACT_APP_DELIVERY_SERVICE_API_URL
  || import.meta.env.VITE_DELIVERY_SERVICE_API_URL

const api = (path) => {
  return urljoin(API_PREFIX, path)
}


// taken for every refresh, in whichever tab of this browser
const REFRESH_LOCK = 'token-refresh-request'

// how long the service forgives a second presentation of a refresh token that was just spent
const REFRESH_RACE_GRACE_MS = 30 * 1000

let lastRefreshRace = 0

// when a refresh was last attempted although the session metadata said it was not due
let lastForcedRefresh = 0


// the session cannot be renewed (anymore): the user logs in again
const endSession = () => {
  if (!localStorage.getItem(TOKEN_KEY)) return

  enqueueSnackbar('Session expired, please login again', copyNotificationCfg)
  localStorage.removeItem(TOKEN_KEY)
  dispatchEvent(new Event('token'))
}


/**
 * Renews the session. Resolves to `true` if the refresh lost a race against another one (409):
 * that is no logout, the caller sends its request again with the cookies the browser holds now.
 *
 * `refusedWith` is the session metadata a request was sent with that the service answered 401. If
 * that metadata is still the stored one and says the session token has not expired, the browser
 * and the service disagree (stale cookies, or clocks that differ): one refresh is attempted all
 * the same, see `mayForceRefresh`.
 */
const refreshToken = async (refusedWith) => {
  let raced = false

  await navigator.locks.request(REFRESH_LOCK, async () => {
    const stored = localStorage.getItem(TOKEN_KEY)
    const token = JSON.parse(stored)

    if (!token) {
      // this is the case if another request has also triggered a token refresh but the request token
      // has expired and thus the token was removed and the user was logged-out -> nothing to do here
      return
    }

    if (ACCEPTED_JWT_VERSIONS.includes(token.version) && !isTokenExpired(token)) {
      // this is the case if another request has also triggered a token refresh and the token has
      // already been updated -> nothing to do here, unless the service refused a request that was
      // sent with exactly this session
      if (!mayForceRefresh({
        refusedWith,
        stored,
        lastForcedAt: lastForcedRefresh,
      })) return

      lastForcedRefresh = Date.now()
    }

    // a session that has reached its end is not renewed: asking would only be refused
    if (isSessionEnded(token)) {
      endSession()
      return
    }

    // the refresh token this browser held when it lost a race is spent: presenting it once more
    // would end every session of the user. Either the browser has the cookies of the request that
    // won by now, or the session is lost; the request that is sent again tells
    if (Date.now() - lastRefreshRace < REFRESH_RACE_GRACE_MS) {
      raced = true
      return
    }

    const resp = await fetch(routes.auth.refresh(), {
      method: 'POST',
      credentials: 'include',
    })

    // if the token refresh fails with 401, it means the refresh token is not valid anymore and the
    // user has to re-authenticate
    if (resp.status === 401) {
      endSession()
      return
    }

    // another request renewed the session at the same moment and this one came second: the
    // service sets no cookies and ends nothing
    if (resp.status === 409) {
      lastRefreshRace = Date.now()
      raced = true
      return
    }

    // Re-check after the async fetch: logout may have cleared the token while the
    // refresh request was in flight. Writing here would re-persist a session the
    // user explicitly ended
    if (!localStorage.getItem(TOKEN_KEY)) return

    const session_meta = await _toJson(resp)
    localStorage.setItem(TOKEN_KEY, JSON.stringify(session_meta))
  })

  return raced
}


const withAuth = async (url, config) => {
  const cfg = {
    ...config,
    credentials: 'include',
  }
  const sentWith = localStorage.getItem(TOKEN_KEY)
  const resp = await fetch(url, cfg)

  // if the user is logged in but the server responds 401, it means the credentials are not valid
  // anymore -> try to refresh (login does not use `withAuth`, so it is never re-sent)
  if (resp.status === 401) {
    const raced = await refreshToken(sentWith)
    const retried = await fetch(url, cfg)

    // the answer to the refresh that won the race never reached this browser: nothing it holds
    // renews the session
    if (raced && retried.status === 401) endSession()

    return retried
  }

  return resp
}


const raiseIfNotOk = async (resp) => {
  if (resp.ok) return resp

  const statusText = resp.statusText
  const statusBody = await resp.text()

  const error = Error(`${statusText} - ${statusBody}`)
  error.status = resp.status
  // what the service says went wrong, and when to try again if it says so
  error.serviceMessage = serviceMessage(statusBody)
  error.retryAfter = retryAfterSeconds(resp.headers.get('Retry-After'))
  throw error
}


// the tenants of the usages the service has answered about so far
const seenTenants = new Set()

export const TENANTS_SEEN_EVENT = 'tenants'

export const tenantsSeen = () => [...seenTenants]

const noteTenants = (entries) => {
  const unseen = distinctTenants(entries ?? []).filter((tenant) => !seenTenants.has(tenant))
  if (unseen.length === 0) return

  unseen.forEach((tenant) => seenTenants.add(tenant))
  dispatchEvent(new Event(TENANTS_SEEN_EVENT))
}


const _toJson = async (
  responsePromise,
  absentOk=false,
) => {
  const resp = await responsePromise

  if (resp.status === 404 && absentOk) return null
  if (resp.status === 401) return null // if a 401 is returned, login is re-opened anyways

  await raiseIfNotOk(resp)

  return await resp.json()
}

export const routes = {
  auth: {
    base: api('auth'),
    configs: () => `${routes.auth.base}/configs`,
    refresh: () => `${routes.auth.base}/refresh`,
    logout: () => `${routes.auth.base}/logout`,
    rbac: () => `${routes.auth.base}/rbac`,
    user: () => `${routes.auth.base}/user`,
  },
  features: api('features'),
  profiles: api('profiles'),
  artefacts: {
    queryMetadata: api('artefacts/metadata/query'),
  },
  ocm: {
    component: {
      base: api('ocm/component'),
      dependencies: () => `${routes.ocm.component.base}/dependencies`,
      versions: () => `${routes.ocm.component.base}/versions`,
      responsibles: () => `${routes.ocm.component.base}/responsibles`,
    },
  },
  components: {
    base: api('components'),
    complianceSummary: () => `${routes.components.base}/compliance-summary`,
    diff: () => `${routes.components.base}/diff`,
    sbom: () => `${routes.components.base}/sbom`,
  },
  component: (name) => `${routes.components.base}/${name}`,
  upgradePullRequests: () =>
    `${routes.components.base}/upgrade-prs`,
  downloadTestResults: () =>
    `${routes.components.base}/tests`,
  delivery: {
    sprintInfos: {
      current: api('delivery/sprint-infos/current')
    }
  },
  rescore: api('rescore'),
  specialComponent: {
    currentDependencies: api('/special-component/current-dependencies')
  },
  serviceExtensions: {
    base: api('service-extensions'),
    backlogItems: () => `${routes.serviceExtensions.base}/backlog-items`,
  },
  scanTasks: {
    base: api('api/v2/scan-tasks'),
    task: (id) => `${routes.scanTasks.base}/${encodeURIComponent(id)}`,
    retry: (id) => `${routes.scanTasks.task(id)}/retry`,
  },
  scanners: api('api/v2/scanners'),
  scanPolicies: {
    base: api('api/v2/scan-policies'),
    policy: (id) => `${routes.scanPolicies.base}/${encodeURIComponent(id)}`,
    export: (id) => `${routes.scanPolicies.policy(id)}/export`,
    vex: (id) => `${routes.scanPolicies.policy(id)}/vex`,
  },
  resources: api('api/v2/resources'),
  rescorings: {
    base: api('api/v2/rescorings'),
    rescoring: (id) => `${routes.rescorings.base}/${encodeURIComponent(id)}`,
    proposals: () => `${routes.rescorings.base}/proposals`,
  },
  dora: {
    base: api('dora'),
    doraMetrics: () => `${routes.dora.base}/dora-metrics`,
  },
}

const features = async ({profile}) => {
  const url = new URL(routes.features)
  appendPresentParams(url, {profile})

  // `null` if the service did not answer: the session is over (see `_toJson`)
  return (await _toJson(withAuth(url)))?.features ?? null
}

const profiles = async () => {
  const url = new URL(routes.profiles)

  return (await _toJson(await fetch(url))).profiles
}

const ocmComponent = async ({
  componentName,
  ocmRepoUrl,
  version,
  raw=false,
  absentOk=false,
}) => {
  const url = new URL(routes.ocm.component.base)
  appendPresentParams(url, {
    component_name: componentName,
    ocm_repo_url: ocmRepoUrl,
    version: version,
    raw: raw,
  })

  const descriptor = await _toJson(withAuth(url), absentOk)
  if (!descriptor) return descriptor

  if (raw) {
    // the document as text: odg-core answered with the text itself, the service answers with
    // the same descriptor it answers without `raw`
    return typeof descriptor === 'string' ? descriptor : JSON.stringify(descriptor, null, 2)
  }

  return {
    ...descriptor,
    component: withDescriptorDefaults(descriptor.component),
  }
}


const ocmComponentDependencies = async ({
  componentName,
  componentVersion,
  ocmRepoUrl,
  populate,
  ignoreMissing,
}) => {
  const url = new URL(routes.ocm.component.dependencies())
  appendPresentParams(url, {
    component_name: componentName,
    version: componentVersion,
    ocm_repo_url: ocmRepoUrl,
    populate: populate,
    ignore_missing: ignoreMissing,
  })

  const dependencies = await _toJson(withAuth(url))
  if (!dependencies) return dependencies

  return {
    ...dependencies,
    componentDependencies: dependencies.componentDependencies.map(withDescriptorDefaults),
  }
}
ocmComponentDependencies.propTypes = {
  componentName: PropTypes.string.isRequired,
  version: PropTypes.string.isRequired,
  ocmRepoUrl: PropTypes.string,
  populate: PropTypes.string.isRequired,
}

const ocmComponentResponsibles = async ({
  componentName,
  componentVersion,
  artefactName,
  ocmRepo,
}) => {
  const url = new URL(routes.ocm.component.responsibles())
  appendPresentParams(url, {
    component_name: componentName,
    version: componentVersion,
    artifact_name: artefactName,
    ocm_repo_url: ocmRepo,
  })

  const result = await withAuth(url)
  if (result.status === 202) return API_RESPONSES.RETRY // caller is supposed to retry
  if (result.status === 404) return {responsibles: []}

  return _toJson(result)
}

const ocmComponentVersions = async ({
  componentName,
  ocmRepoUrl,
  max = 5,
  version,
  versionFilter,
}) => {
  const url = new URL(routes.ocm.component.versions())
  appendPresentParams(url, {
    component_name: componentName,
    ocm_repo_url: ocmRepoUrl,
    max: max,
    version: version,
    version_filter: versionFilter,
  })

  return await _toJson(withAuth(url))
}


const componentUpgradePRs = async ({
  componentName,
  state,
  ocmRepo,
}) => {
  const url = new URL(routes.upgradePullRequests())
  appendPresentParams(url, {
    componentName,
    state,
    ocmRepo,
  })

  return await _toJson(withAuth(url))
}

const fetchJoke = async () => {
  const url = new URL(
    'https://sv443.net/jokeapi/v2/joke/Programming?blacklistFlags=nsfw,religious,political,racist,sexist'
  )
  return await _toJson(withAuth(url))
}

/**
 * @param leftComponent: {name: componentName, version: version}
 * @param rightComponent: {name: componentName, version: version}
 */
const componentsDiff = async ({
  leftComponent,
  rightComponent,
}) => {
  const route = routes.components.diff()
  if (!leftComponent) throw new Error('leftComponent must be passed')
  if (!rightComponent) throw new Error('rightComponent must be passed')

  return await _toJson(
    withAuth(route, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
      },
      body: JSON.stringify({
        left_component: leftComponent,
        right_component: rightComponent,
      }),
    })
  )
}

const componentsComplianceSummary = async ({
  componentName,
  componentVersion,
  ocmRepo,
  recursionDepth,
  profile,
  tenant,
  headers,
}) => {
  const url = new URL(routes.components.complianceSummary())
  appendPresentParams(url, {
    component_name: componentName,
    version: componentVersion,
    ocm_repo_url: ocmRepo,
    recursion_depth: recursionDepth,
    profile: profile,
    tenant: tenant,
  })

  const summary = await _toJson(withAuth(url, {
    headers,
  }))
  noteTenants(summary?.complianceSummary.flatMap((componentSummary) => componentSummary.artefacts))

  return summary
}


const artefactsQueryMetadata = async ({
  artefacts,
  types,
  referenced_types,
  tenant,
}) => {
  const url = new URL(routes.artefacts.queryMetadata)
  types?.map((type) => appendPresentParams(url, {type}))
  referenced_types?.map((referenced_type) => appendPresentParams(url, {referenced_type}))
  appendPresentParams(url, {tenant})

  const entries = {
    entries: artefacts,
  }

  const artefactMetadata = await _toJson(
    withAuth(url, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
      },
      body: JSON.stringify(entries),
    })
  )
  // the tenant of a rescoring is not that of a usage: an empty one applies to every tenant
  noteTenants(artefactMetadata?.filter((metadata) => metadata.meta.type !== 'rescorings'))

  return artefactMetadata
}


const specialComponentCurrentDependencies = async ({id}) => {
  const url = new URL(routes.specialComponent.currentDependencies)
  appendPresentParams(url, {id})

  return await _toJson(await withAuth(url))
}

const deliverySprintInfosCurrent = async () => {
  const url = new URL(routes.delivery.sprintInfos.current)

  return await _toJson(withAuth(url))
}


const rescore = {
  get: async ({
    componentName,
    componentVersion,
    artefactKind,
    artefactName,
    artefactVersion,
    artefactType,
    artefactExtraId,
    types,
    tenant,
  }) => {
    const url = new URL(routes.rescore)
    appendPresentParams(url, {
      componentName,
      componentVersion,
      artefactKind,
      artefactName,
      artefactVersion,
      artefactType,
      artefactExtraId: JSON.stringify(artefactExtraId),
      tenant,
    })
    types?.map((type) => appendPresentParams(url, {type}))

    const proposals = await _toJson(withAuth(url))
    noteTenants(proposals)

    return Array.isArray(proposals) ? proposals.map(withDueDate) : proposals
  },
}


const components = {
  diff: componentsDiff,
  complianceSummary: componentsComplianceSummary,
  upgradePullRequests: componentUpgradePRs,
  ocmComponent: ocmComponent,
  componentDependencies: ocmComponentDependencies,
  componentResponsibles: ocmComponentResponsibles,
  lastVersions: ocmComponentVersions,
}

const auth = {
  authConfigs: async () => {
    return await _toJson(fetch(routes.auth.configs()))
  },
  /**
   * Restores the session from its cookies, which a page cannot read: the session metadata is
   * fetched and stored. Resolves to whether there is a session.
   *
   * One tab at a time (the lock spans the tabs of this browser): two tabs asking at once would
   * present the same refresh token, and the second finds what the first one stored instead.
   */
  restoreSession: async () => {
    return await navigator.locks.request(REFRESH_LOCK, async () => {
      if (localStorage.getItem(TOKEN_KEY)) return true

      // no `withAuth`: it would answer a 401 with another refresh
      const resp = await fetch(routes.auth.refresh(), {
        method: 'POST',
        credentials: 'include',
      })

      // 401: there is no session. 409: something else presented this refresh token a moment ago,
      // it is spent and must not be presented again
      if (!resp.ok) return false

      localStorage.setItem(TOKEN_KEY, JSON.stringify(await resp.json()))
      return true
    })
  },
  logout: async () => {
    const resp = await withAuth(routes.auth.logout())

    await raiseIfNotOk(resp)
  },
  rbac: async () => await _toJson(withAuth(routes.auth.rbac())),
  user: async () => await _toJson(withAuth(routes.auth.user())),
}

const serviceExtensions = {
  services: async () => {
    const url = new URL(routes.serviceExtensions.base)

    // `null` if the service did not answer: the session is over (see `_toJson`)
    return (await _toJson(withAuth(url)))?.sort() ?? null
  },
  backlogItems: {
    // `tenant` says whose usage of the artefacts is meant, absent: that of every tenant
    create: async ({service, priority, artefacts, tenant}) => {
      const url = new URL(routes.serviceExtensions.backlogItems())
      appendPresentParams(url, {
        service: service,
        priority: priority,
        tenant: tenant,
      })

      const resp = await withAuth(url, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
        },
        body: JSON.stringify({artefacts}),
      })

      await raiseIfNotOk(resp)

      return true
    },
  },
}


const dora = {
  doraMetrics: async ({
    targetComponentName,
    filterComponentNames,
    timeSpanDays,
  }) => {
    const url = new URL(routes.dora.doraMetrics())
    appendPresentParams(url, {
      target_component_name: targetComponentName,
      time_span_days: timeSpanDays,
    })
    filterComponentNames?.map((name) => appendPresentParams(url, {
      filter_component_names: name,
    }))

    const resp = await withAuth(url)
    if (resp.status === 202) return API_RESPONSES.RETRY // caller is supposed to retry

    return await _toJson(resp)
  },
}

/**
 * Converts a legacy component artefact id to the `UsageSelector` of api/v2. A `tenant` beside
 * the members of the id says whose usage is meant; without it the selector matches the usages of
 * every tenant, which the service refuses (400) when they are not one artifact.
 */
const toApiV2Resource = (legacyArtefactId) => {
  const artefact = legacyArtefactId.artefact
  const kind = legacyArtefactId.artefact_kind

  return {
    ...(typeof legacyArtefactId.tenant === 'string' && {tenant: legacyArtefactId.tenant}),
    component_name: legacyArtefactId.component_name,
    component_version: legacyArtefactId.component_version,
    name: artefact.artefact_name,
    version: artefact.artefact_version,
    type: artefact.artefact_type,
    extra_identity: artefact.artefact_extra_id ?? {},
    // absent means `resource`
    ...(['source', 'runtime'].includes(kind) && {kind: kind}),
  }
}

const jsonRequest = (method, body) => {
  return {
    method: method,
    headers: {
      'Content-Type': 'application/json',
    },
    body: JSON.stringify(body),
  }
}

const scanTasks = {
  list: async ({scanner, states}) => {
    const tasks = []
    let pageToken = null

    do {
      const url = new URL(routes.scanTasks.base)
      appendPresentParams(url, {
        scanner: scanner,
        page_size: 500,
        page_token: pageToken,
      })
      states?.map((state) => appendPresentParams(url, {state}))

      const page = await _toJson(withAuth(url))
      if (!page) return tasks

      tasks.push(...page.tasks)
      pageToken = page.next_page_token
    } while (pageToken)

    return tasks
  },
  // usages are named by id (`resourceIds`) where the caller knows it, else by selector
  trigger: async ({resources, resourceIds, scanners, priority}) => {
    const resp = await withAuth(
      routes.scanTasks.base,
      jsonRequest('POST', {
        ...(resources?.length > 0 && {resources}),
        ...(resourceIds?.length > 0 && {resource_ids: resourceIds}),
        scanners,
        priority,
      }),
    )

    await raiseIfNotOk(resp)

    return (await resp.json()).tasks
  },
  update: async (id, {priority}) => {
    const resp = await withAuth(routes.scanTasks.task(id), jsonRequest('PATCH', {priority}))

    await raiseIfNotOk(resp)

    return (await resp.json()).task
  },
  retry: async (id) => {
    const resp = await withAuth(routes.scanTasks.retry(id), {method: 'POST'})

    await raiseIfNotOk(resp)

    return (await resp.json()).task
  },
  delete: async (id) => {
    const resp = await withAuth(routes.scanTasks.task(id), {method: 'DELETE'})

    await raiseIfNotOk(resp)

    return true
  },
}

// `null` if the service did not answer: the session is over (see `_toJson`), which is not the
// same as a service without scanners
const scanners = {
  list: async () => {
    return (await _toJson(withAuth(routes.scanners)))?.scanners ?? null
  },
}

// the scan policies the user sees, those of every tenant: they say which components are tracked
const scanPolicies = {
  list: async () => {
    const policies = []
    let pageToken = null

    do {
      const url = new URL(routes.scanPolicies.base)
      appendPresentParams(url, {
        page_size: 500,
        page_token: pageToken,
      })

      const page = await _toJson(withAuth(url))
      if (!page) return null

      policies.push(...page.policies)
      pageToken = page.next_page_token
    } while (pageToken)

    return policies
  },
  // `null` if the user sees no such policy (or the service did not answer)
  get: async ({id}) => {
    return await _toJson(withAuth(routes.scanPolicies.policy(id)), true)
  },
  /**
   * The open findings of a scan policy and their triage as a document of a standard format
   * (`cyclonedx`, `openvex`, `sarif`), with `resourceId` those of one resource of the policy.
   * The request is authenticated as every other one (the cookies of the session); the document
   * is handed over as a blob, with the file name the service gives it and the number of findings
   * the format could not carry.
   */
  export: async ({id, format, resourceId}) => {
    const url = new URL(routes.scanPolicies.export(id))
    appendPresentParams(url, {
      format: format,
      resource_id: resourceId,
    })

    const resp = await withAuth(url)

    await raiseIfNotOk(resp)

    return {
      blob: await resp.blob(),
      fileName: fileNameOf(resp.headers.get('Content-Disposition'))
        ?? exportFileName({policyId: id, resourceId, format}),
      omitted: omittedFindings(resp.headers.get('ODG-Omitted-Findings')),
    }
  },
  /**
   * Imports a VEX document (OpenVEX or CycloneDX, a `Blob`; the service tells the format from
   * the content) as rescorings of the findings of a scan policy, with `resourceId` of those of
   * one resource of it. `scope` says how far the rescorings reach. Resolves to what became of
   * every statement (`VEXImportResult`).
   */
  importVex: async ({id, scope, resourceId, document}) => {
    const url = new URL(routes.scanPolicies.vex(id))
    appendPresentParams(url, {
      scope: scope,
      resource_id: resourceId,
    })

    const resp = await withAuth(url, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
      },
      body: document,
    })

    await raiseIfNotOk(resp)

    return await resp.json()
  },
}

// the resources the service tracks, with their id, scan state and a summary of their findings
const resources = {
  // those a scan policy selects at present; `null` if the service did not answer
  list: async ({policyId}) => {
    const tracked = []
    let pageToken = null

    do {
      const url = new URL(routes.resources)
      appendPresentParams(url, {
        policy_id: policyId,
        page_size: 500,
        page_token: pageToken,
      })

      const page = await _toJson(withAuth(url))
      if (!page) return null

      tracked.push(...page.resources)
      pageToken = page.next_page_token
    } while (pageToken)

    return tracked
  },
}

const rescorings = {
  // creates the rescorings (`NewRescoring` of api/v2), all or none
  create: async (newRescorings) => {
    const resp = await withAuth(routes.rescorings.base, jsonRequest('POST', {rescorings: newRescorings}))

    await raiseIfNotOk(resp)

    return (await resp.json()).rescorings
  },
  /**
   * The proposals of api/v2 for the resources the selectors name (`UsageSelector`), each with
   * the rescorings that apply as api/v2 has them: with `justification` and `origin`, which the
   * proposals of `rescore.get` lack. Empty if the service did not answer.
   */
  propose: async ({selectors, types}) => {
    const answer = await _toJson(withAuth(
      routes.rescorings.proposals(),
      jsonRequest('POST', {
        resources: selectors,
        ...(types?.length > 0 && {types}),
      }),
    ))

    return answer?.proposals ?? []
  },
  revoke: async (id) => {
    const resp = await withAuth(routes.rescorings.rescoring(id), {method: 'DELETE'})

    await raiseIfNotOk(resp)

    return (await resp.json()).rescoring
  },
}

export {
  auth,
  features,
  profiles,
  components,
  specialComponentCurrentDependencies,
  fetchJoke,
  artefactsQueryMetadata,
  deliverySprintInfosCurrent,
  rescore,
  rescorings,
  resources,
  scanners,
  scanPolicies,
  scanTasks,
  serviceExtensions,
  toApiV2Resource,
  dora,
}
