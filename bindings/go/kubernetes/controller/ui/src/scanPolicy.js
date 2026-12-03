import React from 'react'

import {
  Alert,
  Button,
  Chip,
  CircularProgress,
  FormControl,
  IconButton,
  InputLabel,
  Link,
  ListItemText,
  Menu,
  MenuItem,
  Paper,
  Select,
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
import CloudDownloadIcon from '@mui/icons-material/CloudDownload'
import UploadFileIcon from '@mui/icons-material/UploadFile'
import { useSnackbar } from 'notistack'

import PropTypes from 'prop-types'

import {
  FeatureRegistrationContext,
  SearchParamContext,
} from './App'
import {
  routes,
  scanPolicies,
} from './api'
import {
  errorSnackbarProps,
  features,
} from './consts'
import {
  EXPORT_FORMATS,
  exportNote,
  failureOf,
  resourceLabel,
  scopeWarning,
  VEX_DEFAULT_SCOPE,
  VEX_OUTCOMES,
  VEX_SCOPES,
  vexStatementRows,
  vexSummary,
} from './exchange'
import { registerCallbackHandler } from './feature'
import {
  useFetchAuthUser,
  useFetchPolicyResources,
  useFetchScanPolicy,
} from './fetch'
import {
  categorisationValueToColor,
  findCategorisationById,
  findingCfgForType,
  findingTypeToDisplayName,
} from './findings'
import { PersistentDrawerLeft } from './layout'
import {
  capitalise,
  componentPathQuery,
  hasUserAccess,
  pluralise,
} from './util'
import MissingPermissionsButton from './util/missingPermissionsButton'
import { TenantChip } from './util/tenantFilter'


const ROWS_PER_PAGE_OPTIONS = [25, 50, 100]

// the choice of the resource select of an import that narrows it to no resource
const ALL_RESOURCES = 'all'

// what the file picker of an import offers; the service tells the format from the content
const VEX_FILE_TYPES = '.json,application/json,application/vex+json,application/vnd.cyclonedx+json'


/**
 * Hands a document over to the browser as a download.
 */
const saveAs = ({
  blob,
  fileName,
}) => {
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = fileName
  document.body.appendChild(link)
  link.click()
  link.remove()
  // the browser has taken the document with the click
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}


/**
 * Exports the open findings of a scan policy and their triage as a document of a standard
 * format, with `resourceId` those of one resource of the policy (`resourceName` says which, to
 * whoever cannot see the row the control stands in).
 */
export const ExportButton = ({
  policyId,
  resourceId,
  resourceName,
}) => {
  const { enqueueSnackbar } = useSnackbar()

  const [anchor, setAnchor] = React.useState(null)
  const [isLoading, setIsLoading] = React.useState(false)

  const buttonId = React.useId()
  const menuId = React.useId()

  const exportAs = async (format) => {
    setAnchor(null)
    setIsLoading(true)

    try {
      const {blob, fileName, omitted} = await scanPolicies.export({
        id: policyId,
        format: format,
        resourceId: resourceId,
      })

      saveAs({blob, fileName})
      enqueueSnackbar(
        exportNote({fileName, omitted, format}),
        {
          // findings a format has no place for are no error, and worth more than a glance
          variant: omitted > 0 ? 'warning' : 'success',
          anchorOrigin: {
            vertical: 'bottom',
            horizontal: 'right',
          },
          autoHideDuration: omitted > 0 ? 15000 : 6000,
        },
      )
    } catch (error) {
      const failure = failureOf(error, 'The findings could not be exported')

      enqueueSnackbar(
        failure.message,
        {
          ...errorSnackbarProps,
          details: error.toString(),
          ...(failure.canRetry && {onRetry: () => exportAs(format)}),
        },
      )
    }

    setIsLoading(false)
  }

  const isOpen = Boolean(anchor)
  const buttonProps = {
    id: buttonId,
    'aria-haspopup': 'menu',
    'aria-controls': isOpen ? menuId : undefined,
    'aria-expanded': isOpen ? 'true' : undefined,
    onClick: (e) => setAnchor(e.currentTarget),
    disabled: isLoading,
  }
  const icon = isLoading ? <CircularProgress size='1em'/> : <CloudDownloadIcon/>

  return <>
    {
      resourceId === undefined ? <Button
        {...buttonProps}
        variant='outlined'
        color='secondary'
        startIcon={icon}
      >
        Export Findings
      </Button> : <Tooltip title='Export the findings of this resource'>
        <span>
          <IconButton
            {...buttonProps}
            aria-label={`Export the findings of ${resourceName}`}
            size='small'
          >
            {
              icon
            }
          </IconButton>
        </span>
      </Tooltip>
    }
    <Menu
      id={menuId}
      anchorEl={anchor}
      open={isOpen}
      onClose={() => setAnchor(null)}
      slotProps={{
        list: {
          'aria-labelledby': buttonId,
        },
      }}
    >
      {
        EXPORT_FORMATS.map((format) => <MenuItem
          key={format.id}
          onClick={() => exportAs(format.id)}
        >
          <ListItemText
            primary={format.label}
            secondary={format.carries}
          />
        </MenuItem>)
      }
    </Menu>
  </>
}
ExportButton.displayName = 'ExportButton'
ExportButton.propTypes = {
  policyId: PropTypes.string.isRequired,
  resourceId: PropTypes.number,
  resourceName: PropTypes.string,
}


const outcomeColor = (outcome) => {
  if (outcome === VEX_OUTCOMES.APPLIED) return 'success'
  if (outcome === VEX_OUTCOMES.UNMATCHED) return 'warning'
  return 'default'
}


/**
 * What became of the statements of an imported VEX document (`VEXImportResult`).
 */
export const VexImportResult = ({
  result,
  resources,
}) => {
  const [page, setPage] = React.useState(0)
  const [rowsPerPage, setRowsPerPage] = React.useState(ROWS_PER_PAGE_OPTIONS[0])

  const rows = React.useMemo(() => vexStatementRows(result, resources), [result, resources])
  // another result may have fewer statements than the page that was shown
  const shownPage = page * rowsPerPage < rows.length ? page : 0

  return <Stack spacing={1}>
    <Alert severity={result.created > 0 ? 'success' : 'info'}>
      {
        vexSummary(result)
      }
      {
        result.document_id && ` Document ${result.document_id}.`
      }
    </Alert>
    {
      rows.length > 0 && <Paper>
        <TableContainer>
          <Table size='small' aria-label='Statements of the imported document'>
            <TableHead>
              <TableRow>
                <TableCell>#</TableCell>
                <TableCell>Vulnerability</TableCell>
                <TableCell>Status</TableCell>
                <TableCell>Outcome</TableCell>
                <TableCell>Rescorings</TableCell>
                <TableCell>Resources</TableCell>
                <TableCell>Reason</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {
                rows.slice(shownPage * rowsPerPage, (shownPage + 1) * rowsPerPage).map((row) => <TableRow
                  key={row.index}
                  hover
                >
                  <TableCell>{row.index + 1}</TableCell>
                  <TableCell sx={{ whiteSpace: 'nowrap' }}>{row.vulnerability}</TableCell>
                  <TableCell sx={{ whiteSpace: 'nowrap' }}>{row.status}</TableCell>
                  <TableCell>
                    <Chip
                      label={capitalise(row.outcome)}
                      color={outcomeColor(row.outcome)}
                      variant='outlined'
                      size='small'
                    />
                  </TableCell>
                  <TableCell>
                    {
                      [
                        row.created > 0 && `${row.created} created`,
                        row.existing > 0 && `${row.existing} in force already`,
                      ].filter(Boolean).join(', ') || '–'
                    }
                  </TableCell>
                  <TableCell>
                    {
                      row.resources.join(', ') || '–'
                    }
                  </TableCell>
                  <TableCell>
                    {
                      row.reason ?? '–'
                    }
                  </TableCell>
                </TableRow>)
              }
            </TableBody>
          </Table>
        </TableContainer>
        {
          rows.length > ROWS_PER_PAGE_OPTIONS[0] && <TablePagination
            rowsPerPageOptions={ROWS_PER_PAGE_OPTIONS}
            component='div'
            count={rows.length}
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
    }
  </Stack>
}
VexImportResult.displayName = 'VexImportResult'
VexImportResult.propTypes = {
  result: PropTypes.object.isRequired,
  resources: PropTypes.arrayOf(PropTypes.object).isRequired,
}


/**
 * Imports a VEX document as rescorings of the findings of a scan policy. Offered to users who
 * may: whoever may create a rescoring of the tenant of the policy by hand.
 */
const VexImport = ({
  policyId,
  resources,
  onImported,
}) => {
  const { enqueueSnackbar } = useSnackbar()

  const [file, setFile] = React.useState(null)
  const [scope, setScope] = React.useState(VEX_DEFAULT_SCOPE)
  const [resourceId, setResourceId] = React.useState(ALL_RESOURCES)
  const [isLoading, setIsLoading] = React.useState(false)
  const [result, setResult] = React.useState(null)

  const fileInput = React.useRef(null)
  const scopeLabelId = React.useId()
  const resourceLabelId = React.useId()

  const [user] = useFetchAuthUser()
  const route = new URL(routes.scanPolicies.vex(policyId)).pathname
  const method = 'POST'
  const isAuthorised = hasUserAccess({
    permissions: user?.permissions,
    route: route,
    method: method,
  })

  if (!isAuthorised) return <div>
    <MissingPermissionsButton
      route={route}
      method={method}
      buttonText='Import VEX Document'
      fullWidth={false}
    />
  </div>

  const importDocument = async () => {
    setIsLoading(true)

    try {
      const imported = await scanPolicies.importVex({
        id: policyId,
        scope: scope,
        resourceId: resourceId === ALL_RESOURCES ? undefined : resourceId,
        document: file,
      })

      setResult(imported)
      enqueueSnackbar(
        `Imported ${file.name}`,
        {
          variant: 'success',
          anchorOrigin: {
            vertical: 'bottom',
            horizontal: 'right',
          },
          autoHideDuration: 6000,
        },
      )
      // the findings the rescorings decide count differently now
      if (imported.created > 0) onImported()
    } catch (error) {
      const failure = failureOf(error, 'The VEX document could not be imported')

      enqueueSnackbar(
        failure.message,
        {
          ...errorSnackbarProps,
          details: error.toString(),
          ...(failure.canRetry && {onRetry: () => importDocument()}),
        },
      )
    }

    setIsLoading(false)
  }

  const warning = scopeWarning(scope)

  return <Stack spacing={2}>
    <Stack direction='row' spacing={2} useFlexGap sx={{ flexWrap: 'wrap', alignItems: 'center' }}>
      <input
        ref={fileInput}
        type='file'
        accept={VEX_FILE_TYPES}
        aria-label='VEX document'
        onChange={(e) => {
          setFile(e.target.files[0] ?? null)
          setResult(null)
          // the same file can be chosen again, after it was changed
          e.target.value = ''
        }}
        hidden
      />
      <Button
        variant='outlined'
        color='secondary'
        startIcon={<UploadFileIcon/>}
        onClick={() => fileInput.current.click()}
        disabled={isLoading}
      >
        Choose VEX Document
      </Button>
      <Typography variant='body2' sx={{ color: file ? 'text.primary' : 'text.secondary' }}>
        {
          file ? file.name : 'No document chosen (OpenVEX or CycloneDX VEX)'
        }
      </Typography>
    </Stack>
    <Stack direction='row' spacing={2} useFlexGap sx={{ flexWrap: 'wrap' }}>
      <FormControl size='small' sx={{ minWidth: '12rem' }}>
        <InputLabel id={scopeLabelId}>Scope</InputLabel>
        <Select
          labelId={scopeLabelId}
          label='Scope'
          value={scope}
          onChange={(e) => setScope(e.target.value)}
          disabled={isLoading}
        >
          {
            VEX_SCOPES.map((scopeOption) => <MenuItem key={scopeOption} value={scopeOption}>
              {
                capitalise(scopeOption)
              }
            </MenuItem>)
          }
        </Select>
      </FormControl>
      <FormControl size='small' sx={{ minWidth: '20rem' }}>
        <InputLabel id={resourceLabelId}>Resource</InputLabel>
        <Select
          labelId={resourceLabelId}
          label='Resource'
          value={resourceId}
          onChange={(e) => setResourceId(e.target.value)}
          disabled={isLoading}
        >
          <MenuItem value={ALL_RESOURCES}>All Resources of the Scan Policy</MenuItem>
          {
            resources.map((tracked) => <MenuItem key={tracked.id} value={tracked.id}>
              {
                `${resourceLabel(tracked)} (${tracked.resource.component_name}:${tracked.resource.component_version})`
              }
            </MenuItem>)
          }
        </Select>
      </FormControl>
    </Stack>
    {
      warning && <Alert severity='warning'>
        {
          warning
        }
      </Alert>
    }
    <div>
      <Button
        variant='contained'
        color='secondary'
        startIcon={isLoading && <CircularProgress size='1em'/>}
        onClick={importDocument}
        disabled={!file || isLoading}
      >
        Import VEX Document
      </Button>
    </div>
    {
      result && <VexImportResult result={result} resources={resources}/>
    }
  </Stack>
}
VexImport.displayName = 'VexImport'
VexImport.propTypes = {
  policyId: PropTypes.string.isRequired,
  resources: PropTypes.arrayOf(PropTypes.object).isRequired,
  onImported: PropTypes.func.isRequired,
}


const ResourceScans = ({
  tracked,
}) => {
  if (tracked.link_error) return <Tooltip title={tracked.link_error}>
    <Chip label='Not Linked' color='warning' variant='outlined' size='small'/>
  </Tooltip>

  if (tracked.last_scans.length === 0) return <Typography variant='body2' sx={{ color: 'text.secondary' }}>
    Not scanned yet
  </Typography>

  return <Stack direction='row' spacing={1} useFlexGap sx={{ flexWrap: 'wrap' }}>
    {
      tracked.last_scans.map((scan) => <Tooltip
        key={scan.scanner}
        title={`Last scan ${new Date(scan.finished_at).toLocaleString(navigator.language)}`}
      >
        <Chip
          label={`${scan.scanner} ${scan.status}`}
          color={scan.status === 'failed' ? 'warning' : 'default'}
          variant='outlined'
          size='small'
        />
      </Tooltip>)
    }
  </Stack>
}
ResourceScans.displayName = 'ResourceScans'
ResourceScans.propTypes = {
  tracked: PropTypes.object.isRequired,
}


const ResourceFindings = ({
  tracked,
  findingCfgs,
}) => {
  const open = tracked.summary.filter((entry) => entry.open > 0)

  if (open.length === 0) return <Typography variant='body2' sx={{ color: 'text.secondary' }}>
    –
  </Typography>

  return <Stack direction='row' spacing={1} useFlexGap sx={{ flexWrap: 'wrap' }}>
    {
      open.map((entry) => {
        // a finding type the triage policy does not configure (anymore) has no categorisations
        const findingCfg = findingCfgForType({findingType: entry.type, findingCfgs})
        const categorisation = findingCfg ? findCategorisationById({id: entry.severity, findingCfg}) : null

        return <Tooltip
          key={`${entry.type}|${entry.datasource}`}
          title={`${entry.open} open ${pluralise('finding', entry.open)} reported by ${entry.datasource}`}
        >
          <Chip
            label={`${findingTypeToDisplayName(entry.type)} ${categorisation?.display_name ?? entry.severity}`}
            color={categorisation ? categorisationValueToColor(categorisation.value) : 'default'}
            variant='outlined'
            size='small'
          />
        </Tooltip>
      })
    }
  </Stack>
}
ResourceFindings.displayName = 'ResourceFindings'
ResourceFindings.propTypes = {
  tracked: PropTypes.object.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}


/**
 * The resources a scan policy selects, each with the export of its findings alone.
 */
const PolicyResources = ({
  policyId,
  resources,
  findingCfgs,
}) => {
  const [page, setPage] = React.useState(0)
  const [rowsPerPage, setRowsPerPage] = React.useState(ROWS_PER_PAGE_OPTIONS[0])

  if (resources.length === 0) return <Alert severity='info'>
    The scan policy selects no resource yet.
  </Alert>

  // the list may have become shorter than the page that was shown
  const shownPage = page * rowsPerPage < resources.length ? page : 0

  return <Paper>
    <TableContainer>
      <Table>
        <TableHead>
          <TableRow>
            <TableCell>Resource</TableCell>
            <TableCell>Component Version</TableCell>
            <TableCell>Scans</TableCell>
            <TableCell>Open Findings</TableCell>
            <TableCell align='center'>Export</TableCell>
          </TableRow>
        </TableHead>
        <TableBody>
          {
            resources.slice(shownPage * rowsPerPage, (shownPage + 1) * rowsPerPage).map((tracked) => <TableRow
              key={tracked.id}
              hover
            >
              <TableCell>
                <Typography variant='body2'>
                  {
                    resourceLabel(tracked)
                  }
                </Typography>
                <Typography variant='caption' sx={{ color: 'text.secondary' }}>
                  {
                    tracked.resource.type
                  }
                </Typography>
              </TableCell>
              <TableCell>
                <Link
                  href={`#${componentPathQuery({
                    name: tracked.resource.component_name,
                    version: tracked.resource.component_version,
                  })}`}
                  color='secondary'
                  underline='hover'
                >
                  {
                    `${tracked.resource.component_name}:${tracked.resource.component_version}`
                  }
                </Link>
              </TableCell>
              <TableCell>
                <ResourceScans tracked={tracked}/>
              </TableCell>
              <TableCell>
                <ResourceFindings tracked={tracked} findingCfgs={findingCfgs}/>
              </TableCell>
              <TableCell align='center'>
                <ExportButton
                  policyId={policyId}
                  resourceId={tracked.id}
                  resourceName={resourceLabel(tracked)}
                />
              </TableCell>
            </TableRow>)
          }
        </TableBody>
      </Table>
    </TableContainer>
    {
      resources.length > ROWS_PER_PAGE_OPTIONS[0] && <TablePagination
        rowsPerPageOptions={ROWS_PER_PAGE_OPTIONS}
        component='div'
        count={resources.length}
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
}
PolicyResources.displayName = 'PolicyResources'
PolicyResources.propTypes = {
  policyId: PropTypes.string.isRequired,
  resources: PropTypes.arrayOf(PropTypes.object).isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}


/**
 * One scan policy: the resources it selects, the export of their findings and triage in
 * standard formats, and the import of a VEX document as rescorings.
 */
const ScanPolicy = ({
  id,
}) => {
  const featureRegistrationContext = React.useContext(FeatureRegistrationContext)
  const [findingCfgsFeature, setFindingCfgsFeature] = React.useState()

  const [policy, policyState] = useFetchScanPolicy({id})
  const [resources, resourcesState, refreshResources] = useFetchPolicyResources({policyId: id})

  React.useEffect(() => {
    return registerCallbackHandler({
      featureRegistrationContext: featureRegistrationContext,
      featureName: features.FINDING_CONFIGURATIONS,
      callback: ({feature}) => setFindingCfgsFeature(feature),
    })
  }, [featureRegistrationContext])

  if (policyState.error) return <Alert severity='error'>
    The scan policy could not be fetched: {policyState.error}
  </Alert>

  if (policyState.isLoading || policy === undefined) return <Skeleton variant='rounded' height='8rem'/>

  if (policy === null) return <Alert severity='warning'>
    {
      `There is no scan policy ${id}, or you may not see it.`
    }
  </Alert>

  const findingCfgs = findingCfgsFeature?.isAvailable ? findingCfgsFeature.finding_cfgs : []

  return <Stack spacing={5}>
    <Stack spacing={1}>
      <Stack direction='row' spacing={1} useFlexGap sx={{ flexWrap: 'wrap', alignItems: 'center' }}>
        <Typography variant='h6'>
          {
            policy.id
          }
        </Typography>
        <TenantChip tenant={policy.tenant}/>
        {
          policy.spec.suspend && <Tooltip title='The scan policy is suspended: no versions are resolved and no scans are scheduled'>
            <Chip label='Suspended' variant='outlined' size='small'/>
          </Tooltip>
        }
      </Stack>
      <Typography variant='body2'>
        Tracks <Link
          href={`#${componentPathQuery({name: policy.spec.component, version: 'greatest'})}`}
          color='secondary'
          underline='hover'
        >
          {
            policy.spec.component
          }
        </Link>
      </Typography>
    </Stack>
    {
      policy.deleted_at ? <Alert severity='warning'>
        The scan policy is deleted: its findings are neither exported nor rescored by an import.
      </Alert> : <>
        <Stack spacing={1}>
          <Typography variant='h6'>Export</Typography>
          <Typography variant='body2'>
            The open findings of the resources the scan policy selects, each with its triage, as one
            document of a standard format.
          </Typography>
          <div>
            <ExportButton policyId={policy.id}/>
          </div>
        </Stack>
        <Stack spacing={1}>
          <Typography variant='h6'>Resources</Typography>
          {
            resourcesState.error && <Alert severity='error'>
              The resources of the scan policy could not be fetched: {resourcesState.error}
            </Alert>
          }
          {
            !resourcesState.error && !resources && <Skeleton variant='rounded' height='8rem'/>
          }
          {
            resources && <PolicyResources
              policyId={policy.id}
              resources={resources}
              findingCfgs={findingCfgs}
            />
          }
        </Stack>
        <Stack spacing={1}>
          <Typography variant='h6'>Import VEX</Typography>
          <Typography variant='body2'>
            The statements of an OpenVEX or CycloneDX VEX document that say a vulnerability does not
            affect a product, or is fixed, become rescorings of the findings of this scan policy
            they match.
          </Typography>
          <VexImport
            policyId={policy.id}
            resources={resources ?? []}
            onImported={refreshResources}
          />
        </Stack>
      </>
    }
  </Stack>
}
ScanPolicy.displayName = 'ScanPolicy'
ScanPolicy.propTypes = {
  id: PropTypes.string.isRequired,
}


export const ScanPolicyPage = () => {
  const searchParamContext = React.useContext(SearchParamContext)
  const id = searchParamContext.get('id')

  return <PersistentDrawerLeft open={true}>
    <Stack direction='column' spacing={5}>
      <Typography variant='h4'>Scan Policy</Typography>
      {
        id ? <ScanPolicy id={id}/> : <Alert severity='info'>
          No scan policy is named. The scan policies are listed on
          the <Link href='#/' color='secondary'>component overview</Link>.
        </Alert>
      }
    </Stack>
  </PersistentDrawerLeft>
}
ScanPolicyPage.displayName = 'ScanPolicyPage'
ScanPolicyPage.propTypes = {}
