export const DASHBOARD_TITLE = 'Open Delivery Gear'

export const ACCEPTED_JWT_VERSIONS = ['v2']
Object.freeze(ACCEPTED_JWT_VERSIONS)

export const tabConfig = {
  BOM: {
    id: 'bom',
    caption: 'Dependencies (BOM)',
  },
  COMPONENT_DESCRIPTOR: {
    id: 'cd',
    caption: 'Component Descriptor',
  },
  COMPONENT_DIFF: {
    id: 'diff',
    caption: 'Component Diff',
  },
  TESTS: {
    id: 'tests',
    caption: 'Tests',
  },
  COMPLIANCE: {
    id: 'compliance',
    caption: 'Compliance',
  },
  DORA: {
    id: 'dora',
    caption: 'Dora',
  },
}
Object.freeze(tabConfig)

export const scanTaskStates = {
  FAILED: 'failed',
  PENDING: 'pending',
  RUNNING: 'running',
  WAITING: 'waiting',
}
Object.freeze(scanTaskStates)

export const fetchBomPopulate = {
  ALL: 'all',
  COMPONENT_REFS: 'componentReferences',
}
Object.freeze(fetchBomPopulate)

export const LOGIN_PATH = '/login'
export const COMPONENT_PATH = '/component'
export const SERVICES_PATH = '/services'
export const MONITORING_PATH = '/monitoring'

export const snackBarConfig = {
  variant: 'error',
  anchorOrigin: {
    vertical: 'top',
    horizontal: 'center',
  },
  autoHideDuration: null,
}

export const noMetadataInfoCfg = {
  variant: 'info',
  anchorOrigin: {
    vertical: 'top',
    horizontal: 'center',
  },
  autoHideDuration: 3000,
}

export const copyNotificationCfg = {
  variant: 'info',
  anchorOrigin: {
    vertical: 'bottom',
    horizontal: 'right',
  },
  autoHideDuration: 3000,
}

export const errorSnackbarProps =   {
  variant: 'snackbarWithDetails',
  persist: true,
  anchorOrigin: {
    vertical: 'top',
    horizontal: 'center',
  }
}

export const labelMissingCfg = {
  variant: 'warning',
  anchorOrigin: {
    vertical: 'bottom',
    horizontal: 'right',
  },
  autoHideDuration: 3000,
}

export const features = {
  DELIVERY_DB: 'delivery-db',
  CLUSTER_ACCESS: 'cluster-access',
  DORA: 'dora',
  PROFILES: 'profiles',
  TESTS: 'tests',
  OCM_REPOSITORY_CFGS: 'ocm-repository-cfgs',
  SPECIAL_COMPONENTS: 'special-components',
  SPRINTS: 'sprints',
  UPGRADE_PRS: 'upgrade-prs',
  JOKES_API: 'jokes-api',
  DASHBOARD_CREATE_ISSUE_URL: 'dashboard-create-issue-url',
  EXTENSIONS_CONFIGURATION: 'extensions-configuration',
  FINDING_CONFIGURATIONS: 'finding-configurations',
  LICENSES: 'licenses',
}

export const featureStates = {
  AVAILABLE: 'available',
  UNAVAILABLE: 'unavailable',
}

export const pullRequestsStates = {
  OPEN: 'open',
  CLOSED: 'closed',
  ALL: 'all',
}
Object.freeze(pullRequestsStates)

export const TOKEN_KEY = 'delivery_dashboard_jwt'

export const FEATURES_CFG_KEY = 'features'
export const PATH_KEY = 'path'
export const PATH_POS_KEY = 'path_pos'
export const SHOW_SNOWFLAKES = 'show_snowflakes'
export const PROFILE_KEY = 'profile'
export const TENANT_KEY = 'tenant'

export const OCM_REPO_AUTO_OPTION = '<auto>'
export const OCM_REPOSITORY_CFG_TYPES = {
  OCI: 'oci',
  VIRTUAL: 'virtual',
}
Object.freeze(OCM_REPOSITORY_CFG_TYPES)

export const healthStatuses = {
  HEALTHY: {
    name: 'healthy',
    color: 'levelInfo',
    severity: 1,
  },
  NOT_FOUND: {
    name: 'notFound',
    color: 'levelInfo',
    severity: 2,
  },
  CHECKING: {
    name: 'checking',
    color: 'levelDebug',
    severity: 4,
  },
  RETRIEVAL_ERROR: {
    name: 'retrievalError',
    color: 'levelWarning',
    severity: 8,
  },
  UNHEALTHY: {
    name: 'unhealthy',
    color: 'levelError',
    severity: 16,
  },
}

export const VERSION_FILTER = {
  ANY: {
    id: 'any',
    name: 'Any',
  },
  SEMVER_ANY: {
    id: 'semver_any',
    name: 'SemVer',
  },
  SEMVER_NON_RELEASES: {
    id: 'semver_non_releases',
    name: 'Build/PreReleases',
  },
  SEMVER_RELEASES: {
    id: 'semver_releases',
    name: 'Releases',
  },
}

// these services work with backlog items
export const COMPLIANCE_TOOLS = {
  BDBA: 'bdba',
  BLACKDUCK: 'blackduck',
  CLAMAV: 'clamav',
  CODEQL: 'codeql',
  CRYPTO: 'crypto',
  ISSUE_REPLICATOR: 'issueReplicator',
  OSID: 'osid',
  RESPONSIBLES: 'responsibles',
  SAST: 'sast',
  SBOM_GENERATOR: 'sbomGenerator',
  TRIVY: 'trivy',
}

export const PRIORITIES = {
  NONE: {
    name: 'None',
    value: 0,
    color: 'levelDebug',
  },
  LOW: {
    name: 'Low',
    value: 1,
    color: 'levelInfo',
  },
  MEDIUM: {
    name: 'Medium',
    value: 2,
    color: 'levelWarning',
  },
  HIGH: {
    name: 'High',
    value: 4,
    color: 'high',
  },
  CRITICAL: {
    name: 'Critical',
    value: 8,
    color: 'levelError',
  },
}

export const ARTEFACT_KIND = {
  ARTEFACT: 'artefact',
  RESOURCE: 'resource',
  RUNTIME: 'runtime',
  SOURCE: 'source',
}
Object.freeze(ARTEFACT_KIND)

export const META_RESCORING_RULES = {
  BDBA_TRIAGE: 'bdba-triage',
  CUSTOM_RESCORING: 'custom-rescoring',
  ORIGINAL_SEVERITY: 'original-severity',
}
Object.freeze(META_RESCORING_RULES)

export const META_SPRINT_NAMES = {
  OVERDUE: 'Overdue',
  RESOLVED: 'Resolved',
}
Object.freeze(META_SPRINT_NAMES)


export const META_ALLOWED_PROCESSING_TIME = {
  INPUT: 'input',
}
Object.freeze(META_ALLOWED_PROCESSING_TIME)


export const USER_IDENTITIES = {
  EMAIL_ADDRESS: 'emailAddress',
  GITHUB_USER: 'githubUser',
  PERSONAL_NAME: 'personalName',
}
Object.freeze(USER_IDENTITIES)


export const FILTER_SEMANTICS = {
  INCLUDE: 'include',
  EXCLUDE: 'exclude',
}
Object.freeze(FILTER_SEMANTICS)


export const SUMMARY_CATEGORISATIONS = {
  CLEAN: 'CLEAN',
  UNKNOWN: 'UNKNOWN',
}


export const RESCORING_MODES = {
  'AUTOMATIC': 'automatic',
  'MANUAL': 'manual',
}


export const SCANNER_WRITEBACK_TYPES = {
  LICENSE: 'license',
  PACKAGE_VERSION: 'package-version',
}


export const SCANNERS_FOR_WRITEBACK_TYPE = {
  [SCANNER_WRITEBACK_TYPES.LICENSE]: [
    COMPLIANCE_TOOLS.BLACKDUCK,
  ],
  [SCANNER_WRITEBACK_TYPES.PACKAGE_VERSION]: [
    COMPLIANCE_TOOLS.BDBA,
    COMPLIANCE_TOOLS.BLACKDUCK,
  ],
}
