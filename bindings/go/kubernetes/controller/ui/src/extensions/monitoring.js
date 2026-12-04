import React from 'react'

import {
  Alert,
  Button,
  Checkbox,
  CircularProgress,
  FormControl,
  IconButton,
  InputLabel,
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
  TableSortLabel,
  Tooltip,
  Typography,
  useTheme,
} from '@mui/material'
import DeleteIcon from '@mui/icons-material/Delete'
import HourglassBottomIcon from '@mui/icons-material/HourglassBottom'
import RefreshIcon from '@mui/icons-material/Refresh'
import ReplayIcon from '@mui/icons-material/Replay'
import { alpha } from '@mui/material/styles'

import PropTypes from 'prop-types'
import { useSnackbar } from 'notistack'

import {
  useFetchAuthUser,
  useFetchScanners,
  useFetchScanTasks,
} from '../fetch'
import CopyOnClickChip from '../util/copyOnClickChip'
import { PersistentDrawerLeft } from '../layout'
import {
  errorSnackbarProps,
  PRIORITIES,
  scanTaskStates,
} from '../consts'
import {
  camelCaseToDisplayText,
  getScannerStatus,
  pluralise,
  trimLongString,
  useInterval,
  hasUserAccess,
} from '../util'
import { routes, scanTasks } from '../api'
import { ServiceStatus } from './service'
import { ConfigContext, SearchParamContext } from '../App'
import { monitoredScanner } from '../scanners'
import ExtraWideTooltip from '../util/extraWideTooltip'
import MissingPermissionsButton from '../util/missingPermissionsButton'
import { tenantLabel } from '../tenant'


// api/v2 names the priority of a scan task (`low`, `medium`, `high`, `critical`)
const priorityOfScanTask = (scanTask) => {
  return Object.values(PRIORITIES).find((p) => p.name.toLowerCase() === scanTask.priority) ?? PRIORITIES.NONE
}


const scanTaskIsRunning = (scanTask) => {
  return scanTask.state === scanTaskStates.RUNNING
}


// A task is shown by the resource the service names for it: a usage the user sees of the artifact
// the task scans, or the resource whose digest is not known yet. A task without one (no usage of
// its artifact is visible to the user) is shown by the digest.
const artifactOfScanTask = (scanTask) => {
  const resource = [scanTask.resource?.name, scanTask.resource?.version].filter(Boolean).join(':')

  return resource || scanTask.digest || ''
}


export const MonitoringPage = () => {
  const searchParamContext = React.useContext(SearchParamContext)
  const requestedService = searchParamContext.get('service')

  // use cache during initial load
  const skipCache = React.useRef(false)

  const [scanners, scannersState, refreshScanners] = useFetchScanners({
    skipCache: skipCache.current,
  })
  // an address without `service` shows the first scanner once the scanners are known
  const service = monitoredScanner({
    requested: requestedService,
    scanners: scanners,
  })
  const aggregatedContainerStatus = getScannerStatus({
    scanner: scanners?.find((scanner) => scanner.name === service),
    scannersAreLoading: scannersState.isLoading,
  })

  const [priority, setPriority] = React.useState(PRIORITIES.NONE)

  // refreshing should bypass cache
  const refreshWithoutCache = React.useCallback((callable) => {
    skipCache.current = true
    callable()
  }, [])

  const refresh = {
    statuses: () => refreshWithoutCache(refreshScanners),
  }

  if (!service) return <PersistentDrawerLeft open>
    <Stack spacing={1}>
      <Typography variant='h4' style={{marginBottom: '2rem'}}>
        Monitoring
      </Typography>
      {
        scannersState.error ? <Alert severity='error'>
          The scanners could not be fetched
        </Alert> : scannersState.isLoading || !scanners ? <CircularProgress/> : <Alert severity='info'>
          The service has no scanner to monitor
        </Alert>
      }
    </Stack>
  </PersistentDrawerLeft>

  return <PersistentDrawerLeft open>
    <Stack spacing={1}>
      <Typography variant='h4' style={{marginBottom: '2rem'}}>
        {`Monitoring - ${camelCaseToDisplayText(service)}`}
      </Typography>
      <BacklogTab
        service={service}
        aggregatedContainerStatus={aggregatedContainerStatus}
        priorityState={{priority, setPriority}}
        refresh={refresh}
      />
    </Stack>
  </PersistentDrawerLeft>
}
MonitoringPage.displayName = 'MonitoringPage'
MonitoringPage.propTypes = {}


const BacklogTab = ({
  service,
  aggregatedContainerStatus,
  priorityState,
  refresh,
}) => {
  const {priority} = priorityState

  // use cache during initial load
  const skipCache = React.useRef(false)

  const [backlogItems, backlogItemsState, refreshBacklogItems] = useFetchScanTasks({
    scanner: service,
    skipCache: skipCache.current,
  })
  const backlogItemsFetchDetails = {
    backlogItems: backlogItems,
    isLoading: backlogItemsState.isLoading,
    isError: backlogItemsState.error,
  }
  const [selectedBacklogItems, setSelectedBacklogItems] = React.useState([])

  const filteredBacklogItems = React.useCallback(() => {
    if (backlogItems === undefined) return []
    return [...backlogItems].sort((a, b) => {
      // running tasks first
      if (scanTaskIsRunning(a) && !scanTaskIsRunning(b)) return -1
      if (scanTaskIsRunning(b) && !scanTaskIsRunning(a)) return 1

      // highest priority first
      if (priorityOfScanTask(a).value > priorityOfScanTask(b).value) return -1
      if (priorityOfScanTask(b).value > priorityOfScanTask(a).value) return 1

      // oldest creation date first
      return a.enqueued_at.localeCompare(b.enqueued_at)
    }).map((backlogItem, idx) => {
      // indicating backlog position even if some backlog items are filtered out
      return {
        ...backlogItem,
        position: idx + 1,
      }
    }).filter((backlogItem) => {
      return priorityOfScanTask(backlogItem).value >= priority.value
    })
  }, [priority, backlogItems, backlogItemsState.isLoading, backlogItemsState.error])

  React.useEffect(() => {
    // remove selection of backlog items which were processed in the meantime
    if (!backlogItems) return

    setSelectedBacklogItems((prev) => prev.filter((backlogItem) => {
      return backlogItems.map((bli) => bli.id).includes(backlogItem.id)
    }))
  }, [backlogItems])

  // periodically update backlog items
  useInterval(() => {
    refresh.statuses()
    skipCache.current = true
    refreshBacklogItems()
  }, !(backlogItemsState.isLoading || backlogItemsState.error) ? 5000 : null)

  return <>
    <BacklogHeader
      aggregatedContainerStatus={aggregatedContainerStatus}
      priorityState={priorityState}
      backlogItemsFetchDetails={backlogItemsFetchDetails}
      selectedBacklogItems={selectedBacklogItems}
      setSelectedBacklogItems={setSelectedBacklogItems}
      refreshBacklogItems={refreshBacklogItems}
      refresh={refresh}
    />
    <div style={{height: '2rem'}}/>
    <BacklogItems
      filteredBacklogItems={filteredBacklogItems()}
      error={backlogItemsState.error}
      selectedBacklogItems={selectedBacklogItems}
      setSelectedBacklogItems={setSelectedBacklogItems}
      refreshBacklogItems={refreshBacklogItems}
      showLoadingAnimation={backlogItems === undefined && backlogItemsState.isLoading} // skip animation on re-fetch
    />
  </>
}
BacklogTab.displayName = 'BacklogTab'
BacklogTab.propTypes = {
  service: PropTypes.string.isRequired,
  aggregatedContainerStatus: PropTypes.object.isRequired,
  priorityState: PropTypes.object.isRequired,
  refresh: PropTypes.object.isRequired,
}


const BacklogHeader = ({
  aggregatedContainerStatus,
  priorityState,
  backlogItemsFetchDetails,
  selectedBacklogItems,
  setSelectedBacklogItems,
  refreshBacklogItems,
  refresh,
}) => {
  const theme = useTheme()
  const { enqueueSnackbar } = useSnackbar()

  const [deletionIsLoading, setDeletionIsLoading] = React.useState(false)

  const [user] = useFetchAuthUser()
  // the permission is the same for every task, the id only completes the route
  const route = new URL(routes.scanTasks.task(selectedBacklogItems[0]?.id ?? 0)).pathname
  const method = 'DELETE'
  const isAuthorised = hasUserAccess({
    permissions: user?.permissions,
    route: route,
    method: method,
  })

  const {priority, setPriority} = priorityState

  const fetchDeleteBacklogItem = async () => {
    setDeletionIsLoading(true)

    try {
      await Promise.all(selectedBacklogItems.map((backlogItem) => scanTasks.delete(backlogItem.id)))
    } catch(error) {
      enqueueSnackbar(
        `Could not delete ${selectedBacklogItems.length} scan ${pluralise('task', selectedBacklogItems.length)}`,
        {
          ...errorSnackbarProps,
          details: error.toString(),
          onRetry: () => fetchDeleteBacklogItem(),
        },
      )
      setDeletionIsLoading(false)
      refreshBacklogItems()
      return
    }

    enqueueSnackbar(
      `Successfully deleted ${selectedBacklogItems.length} scan ${pluralise('task', selectedBacklogItems.length)}`,
      {
        variant: 'success',
        anchorOrigin: {
          vertical: 'bottom',
          horizontal: 'right',
        },
        autoHideDuration: 6000,
      },
    )
    setSelectedBacklogItems([])
    setDeletionIsLoading(false)
    refreshBacklogItems()
  }

  return (
    <Stack
      direction='row'
      spacing={3}
      sx={{
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'space-between'
      }}>
      <Stack
        direction='row'
        spacing={3}
        sx={{
          display: 'flex',
          alignItems: 'center'
        }}>
        <PriorityFilter
          priority={priority}
          setPriority={setPriority}
        />
        <IconButton
          title='Refresh'
          sx={{
            backgroundColor: theme.palette.grey,
            border: `1px solid ${theme.palette.text.primary}`,
            color: theme.palette.text.primary,
          }}
          onClick={() => {
            refresh.statuses()
            refreshBacklogItems()
          }}
          disabled={backlogItemsFetchDetails.isLoading}
        >
          <RefreshIcon/>
        </IconButton>
        <ServiceStatus serviceStatus={aggregatedContainerStatus}/>
      </Stack>
      <span>
        {
          isAuthorised ? <Button
            color='secondary'
            endIcon={<DeleteIcon/>}
            onClick={fetchDeleteBacklogItem}
            startIcon={deletionIsLoading && <CircularProgress size='1em'/>}
            disabled={deletionIsLoading || backlogItemsFetchDetails.isLoading || selectedBacklogItems.length === 0}
            fullWidth
          >
            {`Delete Selected (${selectedBacklogItems.length})`}
          </Button> : <MissingPermissionsButton
            route={route}
            method={method}
            buttonText={`Delete Selected (${selectedBacklogItems.length})`}
          />
        }
      </span>
    </Stack>
  )
}
BacklogHeader.displayName = 'BacklogHeader'
BacklogHeader.propTypes = {
  aggregatedContainerStatus: PropTypes.object.isRequired,
  priorityState: PropTypes.object.isRequired,
  backlogItemsFetchDetails: PropTypes.object.isRequired,
  selectedBacklogItems: PropTypes.arrayOf(PropTypes.object).isRequired,
  setSelectedBacklogItems: PropTypes.func.isRequired,
  refreshBacklogItems: PropTypes.func.isRequired,
  refresh: PropTypes.object.isRequired,
}


const BacklogItems = ({
  filteredBacklogItems,
  selectedBacklogItems,
  setSelectedBacklogItems,
  refreshBacklogItems,
  showLoadingAnimation,
  error,
}) => {
  const context = React.useContext(ConfigContext)

  const [page, setPage] = React.useState(0)
  const [rowsPerPage, setRowsPerPage] = React.useState(25)

  const orderDirections = {
    ASCENDING: 'asc',
    DESCENDING: 'desc',
  }
  const orderAttributes = {
    POSITION: 'position',
    KIND: 'kind',
    ARTIFACT: 'artifact',
    PRIORITY: 'priority',
    STATE: 'state',
  }

  const [order, setOrder] = React.useState(orderDirections.ASCENDING)
  const [orderBy, setOrderBy] = React.useState(orderAttributes.POSITION)

  React.useEffect(() => {
    const calculateMaxPage = () => {
      if (!filteredBacklogItems) return 0
      return parseInt((filteredBacklogItems.length - 1) / rowsPerPage)
    }
    if (page > calculateMaxPage()) setPage(calculateMaxPage())
  }, [filteredBacklogItems, page, rowsPerPage])

  if (error) return <Alert severity='error' variant={context.prefersDarkMode ? 'outlined' : 'standard'}>
    Scan tasks could not be fetched.
  </Alert>
  // show loading skeleton if service changes (no items available yet) or no items found and is loading again
  else if (showLoadingAnimation) return <Skeleton/>
  else if (filteredBacklogItems.length === 0) return <Alert severity='success' variant={context.prefersDarkMode ? 'outlined' : 'standard'}>
    No open scan tasks {String.fromCodePoint('0x1F973')} {/* "Party-Face" symbol */}
  </Alert>

  const allSelected = () => {
    return filteredBacklogItems.every((backlogItem) => {
      return selectedBacklogItems.map((bli) => bli.id).includes(backlogItem.id)
    })
  }

  const handleSort = (orderBy) => {
    setOrder(order === orderDirections.ASCENDING ? orderDirections.DESCENDING : orderDirections.ASCENDING)
    setOrderBy(orderBy)
  }

  const sortData = (data, comparator) => {
    return data.sort(comparator)
  }

  const getAccessMethod = () => {
    if (orderBy === orderAttributes.POSITION)
      return (bli) => bli.position
    if (orderBy === orderAttributes.KIND)
      return (bli) => bli.kind
    if (orderBy === orderAttributes.ARTIFACT)
      return (bli) => artifactOfScanTask(bli)
    if (orderBy === orderAttributes.PRIORITY)
      return (bli) => priorityOfScanTask(bli).value
    if (orderBy === orderAttributes.STATE)
      return (bli) => bli.state
  }

  const descendingComparator = (l, r) => {
    if (r < l) return -1
    if (r > l) return 1
    return 0
  }

  const getComparator = () => {
    const accessOrderByProperty = getAccessMethod()
    return order === orderDirections.DESCENDING
      ? (l, r) => descendingComparator(accessOrderByProperty(l), accessOrderByProperty(r))
      : (l, r) => -descendingComparator(accessOrderByProperty(l), accessOrderByProperty(r))
  }

  const handleChangePage = (e, newPage) => {
    setPage(newPage)
  }

  const handleChangeRowsPerPage = (e) => {
    setRowsPerPage(parseInt(e.target.value, 10))
    setPage(0)
  }

  return <Paper>
    <TableContainer>
      <Table stickyHeader>
        <TableHead>
          <TableRow>
            <TableCell
              width='70em'
              onClick={() => {
                if (allSelected()) {
                  setSelectedBacklogItems([])
                  return
                }
                setSelectedBacklogItems((prev) => [
                  ...prev,
                  ...filteredBacklogItems.filter((backlogItem) => !selectedBacklogItems.map((bli) => bli.id).includes(backlogItem.id))
                ])
              }}
              sx={{
                '&:hover': {
                  cursor: 'pointer',
                },
              }}
            >
              <Checkbox checked={allSelected()}/>
            </TableCell>
            <TableCell sx={{textAlign: 'center'}}>
              <TableSortLabel
                onClick={() => handleSort(orderAttributes.POSITION)}
                active={orderBy === orderAttributes.POSITION}
                direction={order}
              >
                Pos
              </TableSortLabel>
            </TableCell>
            <TableCell>
              <TableSortLabel
                onClick={() => handleSort(orderAttributes.KIND)}
                active={orderBy === orderAttributes.KIND}
                direction={order}
              >
                Kind
              </TableSortLabel>
            </TableCell>
            <TableCell>
              <TableSortLabel
                onClick={() => handleSort(orderAttributes.ARTIFACT)}
                active={orderBy === orderAttributes.ARTIFACT}
                direction={order}
              >
                Artifact
              </TableSortLabel>
            </TableCell>
            <TableCell sx={{textAlign: 'center'}}>
              <TableSortLabel
                onClick={() => handleSort(orderAttributes.PRIORITY)}
                active={orderBy === orderAttributes.PRIORITY}
                direction={order}
              >
                Priority
              </TableSortLabel>
            </TableCell>
            <TableCell sx={{textAlign: 'center'}}>
              <TableSortLabel
                onClick={() => handleSort(orderAttributes.STATE)}
                active={orderBy === orderAttributes.STATE}
                direction={order}
              >
                State
              </TableSortLabel>
            </TableCell>
            <TableCell/>
          </TableRow>
        </TableHead>
        <TableBody>
          {
            sortData([...filteredBacklogItems], getComparator())
              .slice(page * rowsPerPage, page * rowsPerPage + rowsPerPage)
              .map((backlogItem) => <BacklogItemRow
                key={backlogItem.id}
                backlogItem={backlogItem}
                selectedBacklogItems={selectedBacklogItems}
                setSelectedBacklogItems={setSelectedBacklogItems}
                refreshBacklogItems={refreshBacklogItems}
              />)
          }
        </TableBody>
      </Table>
    </TableContainer>
    <TablePagination
      rowsPerPageOptions={[25, 50, 100]}
      component='div'
      count={filteredBacklogItems.length}
      rowsPerPage={rowsPerPage}
      page={page}
      onPageChange={handleChangePage}
      onRowsPerPageChange={handleChangeRowsPerPage}
    />
  </Paper>
}
BacklogItems.displayName = 'BacklogItems'
BacklogItems.propTypes = {
  filteredBacklogItems: PropTypes.arrayOf(PropTypes.object).isRequired,
  selectedBacklogItems: PropTypes.arrayOf(PropTypes.object).isRequired,
  setSelectedBacklogItems: PropTypes.func.isRequired,
  refreshBacklogItems: PropTypes.func.isRequired,
  showLoadingAnimation: PropTypes.bool.isRequired,
  error: PropTypes.any,
}


const BacklogItemRow = ({
  backlogItem,
  selectedBacklogItems,
  setSelectedBacklogItems,
  refreshBacklogItems,
}) => {
  const theme = useTheme()
  const { enqueueSnackbar } = useSnackbar()

  const [user] = useFetchAuthUser()
  const isAuthorised = hasUserAccess({
    permissions: user?.permissions,
    route: new URL(routes.scanTasks.task(backlogItem.id)).pathname,
    method: 'PATCH',
  })
  const isAuthorisedToRetry = hasUserAccess({
    permissions: user?.permissions,
    route: new URL(routes.scanTasks.retry(backlogItem.id)).pathname,
    method: 'POST',
  })

  const priority = priorityOfScanTask(backlogItem)
  const artifact = artifactOfScanTask(backlogItem)
  const resource = backlogItem.resource
  // what the chip abbreviates: the resource as the service names it, and the artifact it is
  const artifactDetails = [
    resource?.component_name && `Component: ${resource.component_name}${resource.component_version ? `:${resource.component_version}` : ''}`,
    resource && `Resource: ${[resource.name, resource.version].filter(Boolean).join(':')}`,
    resource && typeof resource.tenant === 'string' && `Tenant: ${tenantLabel(resource.tenant)}`,
    backlogItem.digest && `Digest: ${backlogItem.digest}`,
  ].filter(Boolean).join('\n')

  const updateBacklogItemPriority = async (backlogItem, priority) => {
    try {
      await scanTasks.update(backlogItem.id, {
        priority: priority.name.toLowerCase(),
      })
      refreshBacklogItems()
    } catch(error) {
      enqueueSnackbar(
        `Could not update priority of scan task to ${priority.name}`,
        {
          ...errorSnackbarProps,
          details: error.toString(),
          onRetry: () => updateBacklogItemPriority(backlogItem, priority),
        },
      )
    }
  }

  const retryBacklogItem = async (backlogItem) => {
    try {
      await scanTasks.retry(backlogItem.id)
      refreshBacklogItems()
    } catch(error) {
      enqueueSnackbar(
        'Could not retry scan task',
        {
          ...errorSnackbarProps,
          details: error.toString(),
          onRetry: () => retryBacklogItem(backlogItem),
        },
      )
    }
  }

  return <TableRow
    onClick={() => {
      if (selectedBacklogItems.find((selectedBacklogItem) => selectedBacklogItem.id === backlogItem.id)) {
        setSelectedBacklogItems((prev) => prev.filter((selectedBacklogItem) => selectedBacklogItem.id !== backlogItem.id))
        return
      }
      setSelectedBacklogItems((prev) => [
        ...prev,
        backlogItem,
      ])
    }}
    sx={{
      '&:hover': {
        backgroundColor: alpha(theme.palette.common.black, 0.15),
        cursor: 'pointer',
      },
    }}
  >
    <TableCell sx={{width: '5vw'}}>
      <Checkbox checked={Boolean(selectedBacklogItems.find((selectedBacklogItem) => selectedBacklogItem.id === backlogItem.id))}/>
    </TableCell>
    <TableCell sx={{width: '5vw', textAlign: 'center'}}>
      <Typography variant='inherit'>{backlogItem.position}</Typography>
    </TableCell>
    <TableCell sx={{width: '10vw'}}>
      <Typography variant='inherit'>{backlogItem.kind}</Typography>
    </TableCell>
    <TableCell sx={{width: '30vw'}}>
      {artifact && <CopyOnClickChip
        // the digest names the artifact whoever uses it
        value={backlogItem.digest || artifact}
        label={trimLongString(artifact, 26)}
        chipProps={{
          variant: 'outlined',
          title: artifactDetails,
        }}
      />
      }
    </TableCell>
    <TableCell sx={{width: '10vw', textAlign: 'center'}}>
      {
        // a priority that is not selectable (unknown to this dashboard) is only displayed
        isAuthorised && priority !== PRIORITIES.NONE ? <FormControl variant='standard'>
          <Select
            value={priority}
            onChange={(e) => updateBacklogItemPriority(backlogItem, e.target.value)}
            onClick={(e) => e.stopPropagation()}
          >
            {
              Object.values(PRIORITIES).filter((p) => p !== PRIORITIES.NONE).map((p) => <MenuItem key={p.name} value={p}>
                <Typography color={p.color} variant='body2'>
                  {p.name}
                </Typography>
              </MenuItem>)
            }
          </Select>
        </FormControl> : <Typography color={priority.color} variant='body2'>
          {
            priority === PRIORITIES.NONE ? backlogItem.priority : priority.name
          }
        </Typography>
      }
    </TableCell>
    <TableCell sx={{width: '15vw', textAlign: 'center'}}>
      {
        (() => {
          const lines = [
            `State: ${backlogItem.state}`,
            `Attempts: ${backlogItem.attempts}`,
            backlogItem.lease_owner && `Lease owner: ${backlogItem.lease_owner}`,
            backlogItem.lease_expires_at && `Lease expires at: ${new Date(backlogItem.lease_expires_at).toLocaleString(navigator.language)}`,
          ].filter(Boolean).join('\n')

          const state = <Stack direction='row' spacing={1} sx={{alignItems: 'center', justifyContent: 'center'}}>
            <Typography variant='inherit' color={backlogItem.state === scanTaskStates.FAILED ? 'error' : 'inherit'}>
              {backlogItem.state}
            </Typography>
            {
              backlogItem.state !== scanTaskStates.PENDING && <HourglassBottomIcon
                fontSize='small'
                color={backlogItem.last_error ? 'error' : 'inherit'}
              />
            }
          </Stack>

          if (!backlogItem.last_error) return <Tooltip title={<span style={{whiteSpace: 'pre-line'}}>{lines}</span>}>
            {state}
          </Tooltip>

          const title = <span style={{display: 'block', maxWidth: 1000}}>
            <span style={{whiteSpace: 'pre-line', fontWeight: 'bold', fontSize: 13}}>{lines}</span>
            <pre style={{margin: '4px 0 0', fontSize: 11, whiteSpace: 'pre-wrap', wordBreak: 'break-word', opacity: 0.8}}>
              {backlogItem.last_error}
            </pre>
          </span>

          return <ExtraWideTooltip title={title}>
            {state}
          </ExtraWideTooltip>
        })()
      }
    </TableCell>
    <TableCell sx={{width: '5vw', textAlign: 'center'}}>
      {
        backlogItem.state === scanTaskStates.FAILED && isAuthorisedToRetry && <IconButton
          title='Retry'
          size='small'
          onClick={(e) => {
            e.stopPropagation()
            retryBacklogItem(backlogItem)
          }}
        >
          <ReplayIcon fontSize='small'/>
        </IconButton>
      }
    </TableCell>
  </TableRow>
}
BacklogItemRow.displayName = 'BacklogItemRow'
BacklogItemRow.propTypes = {
  backlogItem: PropTypes.object.isRequired,
  selectedBacklogItems: PropTypes.arrayOf(PropTypes.object).isRequired,
  setSelectedBacklogItems: PropTypes.func.isRequired,
  refreshBacklogItems: PropTypes.func.isRequired,
}


const PriorityFilter = ({
  priority,
  setPriority,
}) => {
  return <FormControl variant='standard'>
    <InputLabel>Minimum Priority</InputLabel>
    <Select
      value={priority}
      onChange={(e) => setPriority(e.target.value)}
      sx={{ minWidth: '150px' }}
    >
      {
        Object.values(PRIORITIES).map((p) => <MenuItem key={p.name} value={p}>
          <Typography color={p.color} variant='body2'>
            {p.name}
          </Typography>
        </MenuItem>)
      }
    </Select>
  </FormControl>
}
PriorityFilter.displayName = 'PriorityFilter'
PriorityFilter.propTypes = {
  priority: PropTypes.object.isRequired,
  setPriority: PropTypes.func.isRequired,
}
