import React from 'react'

import {
  Alert,
  Chip,
  Link,
  Paper,
  Skeleton,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TablePagination,
  TableRow,
  Tooltip,
  Typography,
} from '@mui/material'

import PropTypes from 'prop-types'

import { FeatureRegistrationContext } from '../App'
import { features } from '../consts'
import { registerCallbackHandler } from '../feature'
import { useFetchScanPolicies } from '../fetch'
import {
  categorisationValueToColor,
  findCategorisationById,
  findingCfgForType,
  findingTypeToDisplayName,
} from '../findings'
import { severalTenants } from '../tenant'
import { trackedComponents } from '../trackedComponents'
import {
  componentPathQuery,
  pluralise,
  scanPolicyPathQuery,
} from '../util'
import { TenantChip } from './tenantFilter'


// how many of the versions a policy covers are listed in a row
const MAX_VERSIONS = 5

const ROWS_PER_PAGE_OPTIONS = [25, 50, 100]


const NotKnown = ({
  reason,
}) => {
  return <Tooltip title={reason}>
    <Typography variant='body2' sx={{ color: 'text.secondary' }}>–</Typography>
  </Tooltip>
}
NotKnown.displayName = 'NotKnown'
NotKnown.propTypes = {
  reason: PropTypes.string.isRequired,
}


const Versions = ({
  component,
}) => {
  if (component.versions.length === 0) return <NotKnown reason='The versions the scan policy covers are not known yet'/>

  return <Stack direction='row' spacing={1} useFlexGap sx={{ flexWrap: 'wrap', alignItems: 'center' }}>
    {
      component.versions.slice(0, MAX_VERSIONS).map((version) => <Chip
        key={version}
        label={version}
        variant='outlined'
        size='small'
        component='a'
        // href rather than router to enable "open in new tab"
        href={`#${componentPathQuery({name: component.name, version: version})}`}
        clickable
      />)
    }
    {
      component.versions.length > MAX_VERSIONS && <Tooltip
        title={component.versions.slice(MAX_VERSIONS).join(', ')}
      >
        <Typography variant='caption'>
          {
            `+${component.versions.length - MAX_VERSIONS} more`
          }
        </Typography>
      </Tooltip>
    }
  </Stack>
}
Versions.displayName = 'Versions'
Versions.propTypes = {
  component: PropTypes.object.isRequired,
}


const Scans = ({
  component,
}) => {
  if (component.resources === null) return <NotKnown reason='The scan policy has no summary yet'/>

  return <Stack direction='row' spacing={1} useFlexGap sx={{ flexWrap: 'wrap', alignItems: 'center' }}>
    <Typography variant='body2'>
      {
        `${component.scanned} of ${component.resources} ${pluralise('resource', component.resources)} scanned`
      }
    </Typography>
    {
      component.pending > 0 && <Chip
        label={`${component.pending} pending`}
        variant='outlined'
        size='small'
      />
    }
    {
      component.failed > 0 && <Chip
        label={`${component.failed} failed`}
        color='warning'
        variant='outlined'
        size='small'
      />
    }
  </Stack>
}
Scans.displayName = 'Scans'
Scans.propTypes = {
  component: PropTypes.object.isRequired,
}


const Findings = ({
  component,
  findingCfgs,
}) => {
  if (!component.scanned) return <NotKnown reason='No resource of the scan policy was scanned yet'/>

  if (component.findings.length === 0) return <Chip
    label='No Open Findings'
    color={categorisationValueToColor(0)}
    variant='outlined'
    size='small'
  />

  return <Stack direction='row' spacing={1} useFlexGap sx={{ flexWrap: 'wrap' }}>
    {
      component.findings.map((finding) => {
        // a finding type the triage policy does not configure (anymore) has no categorisations
        const findingCfg = findingCfgForType({findingType: finding.type, findingCfgs})
        const categorisation = findingCfg ? findCategorisationById({id: finding.severity, findingCfg}) : null

        return <Tooltip
          key={finding.type}
          title={`${finding.open} open ${pluralise('finding', finding.open)}, counted per resource`}
        >
          <Chip
            label={`${findingTypeToDisplayName(finding.type)} ${categorisation?.display_name ?? finding.severity}`}
            color={categorisation ? categorisationValueToColor(categorisation.value) : 'default'}
            variant='outlined'
            size='small'
          />
        </Tooltip>
      })
    }
  </Stack>
}
Findings.displayName = 'Findings'
Findings.propTypes = {
  component: PropTypes.object.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}


const TrackedComponentRow = ({
  component,
  showTenant,
  findingCfgs,
}) => {
  // the newest version the policy covers; before that is known, the greatest there is
  const href = `#${componentPathQuery({
    name: component.name,
    version: component.versions.length > 0 ? component.versions[0] : 'greatest',
  })}`

  return <TableRow hover>
    <TableCell>
      <Stack direction='row' spacing={1} useFlexGap sx={{ flexWrap: 'wrap', alignItems: 'center' }}>
        <Link href={href} color='secondary' underline='hover'>
          {
            component.name
          }
        </Link>
        {
          component.isSuspended && <Tooltip title='The scan policy is suspended: no versions are resolved and no scans are scheduled'>
            <Chip label='Suspended' variant='outlined' size='small'/>
          </Tooltip>
        }
        {
          component.error && <Tooltip title={component.error}>
            <Chip label='Not Resolved' color='warning' variant='outlined' size='small'/>
          </Tooltip>
        }
      </Stack>
      <Typography variant='caption' sx={{ color: 'text.secondary' }}>
        Scan policy <Tooltip title='Export the findings, import a VEX document'>
          <Link
            href={`#${scanPolicyPathQuery({id: component.id})}`}
            color='inherit'
          >
            {
              component.id
            }
          </Link>
        </Tooltip>
      </Typography>
    </TableCell>
    {
      showTenant && <TableCell>
        <TenantChip tenant={component.tenant}/>
      </TableCell>
    }
    <TableCell>
      <Versions component={component}/>
    </TableCell>
    <TableCell>
      <Scans component={component}/>
    </TableCell>
    <TableCell>
      <Findings component={component} findingCfgs={findingCfgs}/>
    </TableCell>
    <TableCell>
      {
        component.lastScanAt
          ? <Typography variant='body2'>{new Date(component.lastScanAt).toLocaleString(navigator.language)}</Typography>
          : <NotKnown reason='No resource of the scan policy was scanned yet'/>
      }
    </TableCell>
  </TableRow>
}
TrackedComponentRow.displayName = 'TrackedComponentRow'
TrackedComponentRow.propTypes = {
  component: PropTypes.object.isRequired,
  showTenant: PropTypes.bool.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}


/**
 * The components the service tracks: one row per scan policy the user sees, with links to the
 * versions of the component the policy covers and what the policy has found.
 *
 * This is how a user gets to a component: the service reads components from the repositories of
 * its scan policies, so these and what they refer to are the components the other pages can show.
 */
export const TrackedComponentsOverview = () => {
  const featureRegistrationContext = React.useContext(FeatureRegistrationContext)
  const [findingCfgsFeature, setFindingCfgsFeature] = React.useState()

  const [policies, state] = useFetchScanPolicies()

  const [page, setPage] = React.useState(0)
  const [rowsPerPage, setRowsPerPage] = React.useState(ROWS_PER_PAGE_OPTIONS[0])

  React.useEffect(() => {
    return registerCallbackHandler({
      featureRegistrationContext: featureRegistrationContext,
      featureName: features.FINDING_CONFIGURATIONS,
      callback: ({feature}) => setFindingCfgsFeature(feature),
    })
  }, [featureRegistrationContext])

  const components = React.useMemo(() => policies ? trackedComponents(policies) : [], [policies])

  if (state.error) return <Alert severity='error'>
    The tracked components could not be fetched: {state.error}
  </Alert>

  if (state.isLoading || !policies) return <Skeleton variant='rounded' height='8rem'/>

  if (components.length === 0) return <Alert severity='info'>
    No component is tracked yet. A component is listed here once a scan policy covers it.
  </Alert>

  const findingCfgs = findingCfgsFeature?.isAvailable ? findingCfgsFeature.finding_cfgs : []
  // policies of several tenants can cover the same component: only then the rows say whose they are
  const showTenant = severalTenants(components)
  // the list may have become shorter than the page that was shown
  const shownPage = page * rowsPerPage < components.length ? page : 0

  return <Stack spacing={1}>
    <Typography variant='h6'>Tracked Components</Typography>
    <Paper>
      <TableContainer>
        <Table>
          <TableHead>
            <TableRow>
              <TableCell>Component</TableCell>
              {
                showTenant && <TableCell>Tenant</TableCell>
              }
              <TableCell>Versions</TableCell>
              <TableCell>Scans</TableCell>
              <TableCell>Open Findings</TableCell>
              <TableCell>Last Scan</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {
              components.slice(shownPage * rowsPerPage, (shownPage + 1) * rowsPerPage).map((component) => <TrackedComponentRow
                key={component.id}
                component={component}
                showTenant={showTenant}
                findingCfgs={findingCfgs}
              />)
            }
          </TableBody>
        </Table>
      </TableContainer>
      {
        components.length > ROWS_PER_PAGE_OPTIONS[0] && <TablePagination
          rowsPerPageOptions={ROWS_PER_PAGE_OPTIONS}
          component='div'
          count={components.length}
          rowsPerPage={rowsPerPage}
          page={shownPage}
          onPageChange={(e, newPage) => setPage(newPage)}
          onRowsPerPageChange={(e) => {
            setRowsPerPage(parseInt(e.target.value, 10))
            setPage(0)
          }}
        />
      }
    </Paper>
  </Stack>
}
TrackedComponentsOverview.displayName = 'TrackedComponentsOverview'
