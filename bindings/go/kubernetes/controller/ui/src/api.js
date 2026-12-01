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


const refreshToken = async () => {
  await navigator.locks.request('token-refresh-request', async () => {
    const token = JSON.parse(localStorage.getItem(TOKEN_KEY))

    if (!token) {
      // this is the case if another request has also triggered a token refresh but the request token
      // has expired and thus the token was removed and the user was logged-out -> nothing to do here
      return
    }

    if (ACCEPTED_JWT_VERSIONS.includes(token.version) && !isTokenExpired(token)) {
      // this is the case if another request has also triggered a token refresh and the token has
      // already been updated -> nothing to do here
      return
    }

    const resp = await fetch(routes.auth.refresh(), {
      method: 'POST',
      credentials: 'include',
    })

    // if the token refresh fails with 401, it means the refresh token is not valid anymore and the
    // user has to re-authenticate
    if (resp.status === 401) {
      enqueueSnackbar('Session expired, please login again', copyNotificationCfg)
      localStorage.removeItem(TOKEN_KEY)
      dispatchEvent(new Event('token'))
      return
    }

    // Re-check after the async fetch: logout may have cleared the token while the
    // refresh request was in flight. Writing here would re-persist a session the
    // user explicitly ended
    if (!localStorage.getItem(TOKEN_KEY)) return

    const session_meta = await _toJson(resp)
    localStorage.setItem(TOKEN_KEY, JSON.stringify(session_meta))
  })
}


const withAuth = async (url, config) => {
  const cfg = {
    ...config,
    credentials: 'include',
  }
  const resp = await fetch(url, cfg)

  // if the user is logged in but the server responds 401, it means the credentials are not valid
  // anymore -> try to refresh (login does not use `withAuth`, so it is never re-sent)
  if (resp.status === 401) {
    await refreshToken()
    return await fetch(url, cfg)
  }

  return resp
}


const raiseIfNotOk = async (resp) => {
  if (resp.ok) return resp

  const statusText = resp.statusText
  const statusBody = await resp.text()

  const error = Error(`${statusText} - ${statusBody}`)
  error.status = resp.status
  throw error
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
    metadata: api('artefacts/metadata'),
    queryMetadata: api('artefacts/metadata/query'),
  },
  ocm: {
    component: {
      base: api('ocm/component'),
      dependencies: () => `${routes.ocm.component.base}/dependencies`,
      versions: () => `${routes.ocm.component.base}/versions`,
      responsibles: () => `${routes.ocm.component.base}/responsibles`,
    },
    artefactsBlob: api('/ocm/artefacts/blob'),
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
  rescorings: {
    base: api('api/v2/rescorings'),
    rescoring: (id) => `${routes.rescorings.base}/${encodeURIComponent(id)}`,
  },
  dora: {
    base: api('dora'),
    doraMetrics: () => `${routes.dora.base}/dora-metrics`,
  },
}

const features = async ({profile}) => {
  const url = new URL(routes.features)
  appendPresentParams(url, {profile})

  return (await _toJson(withAuth(url))).features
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

  return await _toJson(withAuth(url), absentOk)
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

  return await _toJson(withAuth(url))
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
  headers,
}) => {
  const url = new URL(routes.components.complianceSummary())
  appendPresentParams(url, {
    component_name: componentName,
    version: componentVersion,
    ocm_repo_url: ocmRepo,
    recursion_depth: recursionDepth,
    profile: profile,
  })

  return await _toJson(withAuth(url, {
    headers,
  }))
}


const artefactsMetadata = {
  put: async ({
    metadata,
  }) => {
    const url = new URL(routes.artefacts.metadata)

    const entries = {
      entries: metadata,
    }

    const resp = await withAuth(url, {
      method: 'PUT',
      headers: {
        'Content-Type': 'application/json',
      },
      body: JSON.stringify(entries),
    })
    await raiseIfNotOk(resp)

    return true
  },
}


const artefactsQueryMetadata = async ({
  artefacts,
  types,
  referenced_types,
}) => {
  const url = new URL(routes.artefacts.queryMetadata)
  types?.map((type) => appendPresentParams(url, {type}))
  referenced_types?.map((referenced_type) => appendPresentParams(url, {referenced_type}))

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
    })
    types?.map((type) => appendPresentParams(url, {type}))

    return await _toJson(withAuth(url))
  },
  create: async ({rescorings}) => {
    const url = new URL(routes.rescore)

    const resp = await withAuth(url, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
      },
      body: JSON.stringify(rescorings),
    })

    await raiseIfNotOk(resp)

    return true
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
  refresh: async () => {
    // no `withAuth`: it would answer a 401 with another refresh
    const resp = await fetch(routes.auth.refresh(), {
      method: 'POST',
      credentials: 'include',
    })

    if (!resp.ok) return null

    return await resp.json()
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

    return (await _toJson(withAuth(url))).sort()
  },
  backlogItems: {
    create: async ({service, priority, artefacts}) => {
      const url = new URL(routes.serviceExtensions.backlogItems())
      appendPresentParams(url, {
        service: service,
        priority: priority,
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
 * Converts a legacy component artefact id to the `Resource` of api/v2.
 */
const toApiV2Resource = (legacyArtefactId) => {
  const artefact = legacyArtefactId.artefact
  const kind = legacyArtefactId.artefact_kind

  return {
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
  trigger: async ({resources, scanners, priority}) => {
    const resp = await withAuth(
      routes.scanTasks.base,
      jsonRequest('POST', {resources, scanners, priority}),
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

const scanners = {
  list: async () => {
    return (await _toJson(withAuth(routes.scanners)))?.scanners ?? []
  },
}

const rescorings = {
  revoke: async (id) => {
    const resp = await withAuth(routes.rescorings.rescoring(id), {method: 'DELETE'})

    await raiseIfNotOk(resp)

    return (await resp.json()).rescoring
  },
}

export {
  artefactsMetadata,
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
  scanners,
  scanTasks,
  serviceExtensions,
  toApiV2Resource,
  dora,
}
