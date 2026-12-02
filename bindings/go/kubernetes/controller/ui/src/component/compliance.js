import React from 'react'

import {
  Alert,
  Box,
  Button,
  Checkbox,
  FormControl,
  FormControlLabel,
  FormGroup,
  Grid,
  InputAdornment,
  InputLabel,
  List,
  ListItem,
  MenuItem,
  Paper,
  Select,
  Skeleton,
  Stack,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TablePagination,
  TableRow,
  TableSortLabel,
  TextField,
  Tooltip,
  Typography
} from '@mui/material'
import { alpha } from '@mui/material/styles'
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined'
import SearchIcon from '@mui/icons-material/Search'
import SendIcon from '@mui/icons-material/Send'

import PropTypes from 'prop-types'
import { useTheme } from '@emotion/react'

import {
  useFetchAuthUser,
  useFetchComplianceSummary,
  useFetchComponentResponsibles,
} from '../fetch'
import { CategorisationIndicator } from '../ocm/model'
import {
  matchObjectWithSearchQuery,
  NoMaxWidthTooltip,
  toYamlString,
  trimLongString,
} from '../util'
import CopyOnClickChip from '../util/copyOnClickChip'
import {
  PROFILE_KEY,
  USER_IDENTITIES,
} from '../consts'
import { OcmNode } from '../ocm/iter'
import { RescoringModal } from '../rescoring'
import {
  categorisationValueToColor,
  findCategorisationById,
  findingCfgForType,
  findingCfgMatchesOcmNode,
  findingTypeToDisplayName,
  findMinimumCategorisation,
  rescorableFindingTypes,
} from '../findings'
import MultilineTextViewer from '../util/multilineTextViewer'
import {
  canFilterByResponsibility,
  githubIdentifierOf,
} from '../responsibility'
import { severalTenants } from '../tenant'
import {
  TenantChip,
  TenantSelect,
  useSelectedTenant,
  useTenantChoice,
} from '../util/tenantFilter'


const filterModes = {
  PERSONAL: 'personal',
  CUSTOM: 'custom',
}
Object.freeze(filterModes)


const CategorisationFilter = ({
  findingType,
  setCategorisationFilter,
  findingCfg,
}) => {
  const categorisations = findingCfg.categorisations
  const [categorisation, setCategorisation] = React.useState(findMinimumCategorisation({categorisations}))

  React.useEffect(() => {
    // reset selected minimum categorisation in case selected finding type changes
    // and the new type does not support the last selected categorisation
    if (categorisations.map((c) => c.id).includes(categorisation.id)) return
    setCategorisation(findMinimumCategorisation({categorisations}))
  }, [findingType])

  React.useEffect(() => {
    setCategorisationFilter(() => (aggregatedOcmNode) => aggregatedOcmNode.categorisationValue >= categorisation.value)
  }, [setCategorisationFilter, categorisation])

  return <FormControl variant='standard' fullWidth>
    <InputLabel>Minimum Categorisation</InputLabel>
    <Select
      value={categorisation.id}
      label='Minimum Categorisation'
      onChange={(e) => setCategorisation(findCategorisationById({
        id: e.target.value,
        findingCfg: findingCfg,
      }))}
    >
      {
        categorisations.map((categorisation) => <MenuItem
          key={categorisation.id}
          value={categorisation.id}
        >
          <Typography
            color={categorisationValueToColor(categorisation.value)}
            variant='body2'
          >
            {categorisation.display_name}
          </Typography>
        </MenuItem>)
      }
    </Select>
  </FormControl>
}
CategorisationFilter.displayName = 'CategorisationFilter'
CategorisationFilter.propTypes = {
  findingType: PropTypes.string.isRequired,
  setCategorisationFilter: PropTypes.func.isRequired,
  findingCfg: PropTypes.object.isRequired,
}


const TypeFilter = ({
  findingType,
  setFindingType,
  findingCfgs,
}) => {
  const findingTypes = findingCfgs.map((findingCfg) => findingCfg.type)

  return <FormControl variant='standard' fullWidth>
    <InputLabel>Finding Type</InputLabel>
    <Select
      value={findingType}
      label='Finding Type'
      onChange={(e) => setFindingType(e.target.value)}
    >
      {
        findingTypes.map((findingType) => <MenuItem
          key={findingType}
          value={findingType}
        >
          <Typography variant='body2'>
            {
              findingTypeToDisplayName(findingType)
            }
          </Typography>
        </MenuItem>)
      }
    </Select>
  </FormControl>
}
TypeFilter.displayName = 'TypeFilter'
TypeFilter.propTypes = {
  findingType: PropTypes.string.isRequired,
  setFindingType: PropTypes.func.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}


const FreeTextFilter = ({
  setFreeTextFilter,
}) => {
  const [freeText, setFreeText] = React.useState()

  React.useEffect(() => {
    if (!freeText) {
      setFreeTextFilter(null)
      return
    }

    setFreeTextFilter(() => (aggregatedOcmNode) => matchObjectWithSearchQuery(
      {
        artefact: aggregatedOcmNode.ocmNode.artefact,
        component: {
          name: aggregatedOcmNode.ocmNode.component.name
        },
      },
      freeText,
    ))
  }, [setFreeTextFilter, freeText])

  const [searchQueryTimer, setSearchQueryTimer] = React.useState(null)

  const delayFilterUpdate = (change) => {
    if (searchQueryTimer) {
      clearTimeout(searchQueryTimer)
      setSearchQueryTimer(null)
    }
    setSearchQueryTimer(
      setTimeout(() => {
        setFreeText(change)
      }, 300)
    )
  }

  return (
    <TextField
      onChange={(e) => delayFilterUpdate(e.target.value)}
      // filtering is expensive for large component-descriptors
      // short delay so it still feels responsive
      label='Search Artefacts, Components, or Responsibles'
      defaultValue={freeText}
      variant='standard'
      fullWidth
      slotProps={{
        input: {
          endAdornment: (
            <InputAdornment position='start'>
              <SearchIcon/>
            </InputAdornment>
          ),
        }
      }}
    />
  )
}
FreeTextFilter.displayName = 'FreeTextFilter'
FreeTextFilter.propTypes = {
  setFreeTextFilter: PropTypes.func.isRequired,
}


const Filters = ({
  addOrUpdateFilter,
  removeFilter,
  findingType,
  setFindingType,
  findingCfgs,
}) => {
  const [freeTextFilter, setFreeTextFilter] = React.useState()
  const FREE_TEXT_FILTER_ID = 'filter-freetext'

  const [categorisationFilter, setCategorisationFilter] = React.useState()
  const CATEGORISATION_FILTER_ID = 'filter-categorisation'

  const findingCfg = findingCfgForType({findingType, findingCfgs})
  const {isOffered: tenantIsOffered} = useTenantChoice()

  React.useEffect(() => {
    if (freeTextFilter) {
      addOrUpdateFilter({
        id: FREE_TEXT_FILTER_ID,
        filter: freeTextFilter,
      })
    } else {
      removeFilter(FREE_TEXT_FILTER_ID)
    }

    if (categorisationFilter) addOrUpdateFilter({
      id: CATEGORISATION_FILTER_ID,
      filter: categorisationFilter,
    })
  }, [addOrUpdateFilter, removeFilter, CATEGORISATION_FILTER_ID, categorisationFilter, FREE_TEXT_FILTER_ID, freeTextFilter])

  return (
    <>
      <Grid size={tenantIsOffered ? 2.5 : 4}>
        <FreeTextFilter setFreeTextFilter={setFreeTextFilter}/>
      </Grid>
      {
        tenantIsOffered && <Grid size={1.5}>
          <TenantSelect/>
        </Grid>
      }
      <Grid size={1.5}>
        <TypeFilter
          findingType={findingType}
          setFindingType={setFindingType}
          findingCfgs={findingCfgs}
        />
      </Grid>
      <Grid size={1.5}>
        <CategorisationFilter
          findingType={findingType}
          setCategorisationFilter={setCategorisationFilter}
          findingCfg={findingCfg}
        />
      </Grid>
    </>
  )
}
Filters.displayName = 'Filters'
Filters.propTypes = {
  addOrUpdateFilter: PropTypes.func.isRequired,
  removeFilter: PropTypes.func.isRequired,
  findingType: PropTypes.string.isRequired,
  setFindingType: PropTypes.func.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}


const ComponentOrArtefactItem = ({
  name,
  extraId,
  iconProps,
}) => {
  return (
    <Box
      sx={{
        alignItems: 'center',
        display: 'flex',
        flexDirection: 'row'
      }}>
      <Typography>{name}</Typography>
      <div style={{width: '1rem'}}/>
      {
        (extraId && Object.keys(extraId).length > 0) && <NoMaxWidthTooltip
          title={
            <MultilineTextViewer
              text={toYamlString(extraId)}
            />
          }
        >
          <div style={{ display: 'flex', margin: '0.4rem' }}>
            <InfoOutlinedIcon fontSize='small' {...iconProps}/>
          </div>
        </NoMaxWidthTooltip>
      }
    </Box>
  )
}
ComponentOrArtefactItem.displayName = 'ComponentOrArtefactItem'
ComponentOrArtefactItem.propTypes = {
  name: PropTypes.string.isRequired,
  extraId: PropTypes.object,
  iconProps: PropTypes.object,
}


const ArtefactRow = ({
  aggregatedOcmNode,
  selectedAggregatedOcmNodes,
  setSelectedAggregatedOcmNodes,
  findingCfg,
  showTenant,
}) => {
  const theme = useTheme()

  const formatResponsibles = () => {
    if (!aggregatedOcmNode?.responsibles) return null

    return aggregatedOcmNode.responsibles.map((responsible) => {
      if (responsible.personalName) {
        return responsible.personalName
      }
      if (responsible.githubUsers?.length > 0) {
        // prefer usernames from public GitHub instead of GitHub enterprise instances
        return responsible.githubUsers.sort((a, _) => a.host === 'github.com' ? -1 : 1)[0].username
      }
      return null
    }).filter((responsible) => responsible).sort((a, b) => a.localeCompare(b))
  }
  const responsibles = formatResponsibles()

  return <TableRow
    onClick={() => {
      if (!aggregatedOcmNode) return // still loading

      if (selectedAggregatedOcmNodes.some((selectedAggregatedOcmNode) => {
        return selectedAggregatedOcmNode.ocmNode.identity() === aggregatedOcmNode.ocmNode.identity()
      })) {
        // node has already been selected, thus remove selection
        setSelectedAggregatedOcmNodes((prev) => prev.filter((selectedAggregatedOcmNode) => {
          return selectedAggregatedOcmNode.ocmNode.identity() !== aggregatedOcmNode.ocmNode.identity()
        }))
      } else {
        // node has not been selected yet, thus add selection
        setSelectedAggregatedOcmNodes((prev) => [
          ...prev,
          aggregatedOcmNode,
        ])
      }
    }}
    sx={{
      '&:hover': {
        backgroundColor: alpha(theme.palette.common.black, 0.15),
        cursor: 'pointer',
      },
    }}
  >
    <TableCell>
      <Checkbox
        checked={aggregatedOcmNode && selectedAggregatedOcmNodes.some((selectedAggregatedOcmNode) => {
          return selectedAggregatedOcmNode.ocmNode.identity() === aggregatedOcmNode.ocmNode.identity()
        })}
      />
    </TableCell>
    <TableCell>
      {
        aggregatedOcmNode ? <ComponentOrArtefactItem
          name={aggregatedOcmNode.ocmNode.artefact.name}
          extraId={aggregatedOcmNode.ocmNode.artefact.extraIdentity}
        /> : <Skeleton/>
      }
      {
        showTenant && aggregatedOcmNode && <TenantChip tenant={aggregatedOcmNode.ocmNode.tenant}/>
      }
    </TableCell>
    <TableCell>
      {
        aggregatedOcmNode ? <CopyOnClickChip
          value={aggregatedOcmNode.ocmNode.artefact.version}
          label={trimLongString(aggregatedOcmNode.ocmNode.artefact.version, 30)}
          chipProps={{
            variant: 'outlined'
          }}
        /> : <Skeleton/>
      }
    </TableCell>
    <TableCell>
      {
        aggregatedOcmNode ? <ComponentOrArtefactItem
          name={aggregatedOcmNode.ocmNode.component.name}
        /> : <Skeleton/>
      }
    </TableCell>
    <TableCell>
      {
        aggregatedOcmNode ? <CopyOnClickChip
          value={aggregatedOcmNode.ocmNode.component.version}
          label={trimLongString(aggregatedOcmNode.ocmNode.component.version, 30)}
          chipProps={{
            variant: 'outlined'
          }}
        /> : <Skeleton/>
      }
    </TableCell>
    <TableCell>
      {
        aggregatedOcmNode ? <CategorisationIndicator
          categorisation={findCategorisationById({
            id: aggregatedOcmNode.categorisationId,
            findingCfg: findingCfg,
          })}
        /> : <Skeleton/>
      }
    </TableCell>
    <TableCell>
      {
        responsibles ? <Typography>
          {
            responsibles.join(', ')
          }
        </Typography> : <Skeleton/>
      }
    </TableCell>
  </TableRow>
}
ArtefactRow.displayName = 'ArtefactRow'
ArtefactRow.propTypes = {
  aggregatedOcmNode: PropTypes.object,
  selectedAggregatedOcmNodes: PropTypes.arrayOf(PropTypes.object).isRequired,
  setSelectedAggregatedOcmNodes: PropTypes.func.isRequired,
  findingCfg: PropTypes.object.isRequired,
  showTenant: PropTypes.bool,
}


const ArtefactList = ({
  aggregatedOcmNodes,
  selectedAggregatedOcmNodes,
  setSelectedAggregatedOcmNodes,
  findingCfg,
}) => {
  const [order, setOrder] = React.useState('asc')
  const [orderBy, setOrderBy] = React.useState('artefact')

  // two tenants can have a usage of the same artefact: only then the rows say whose they are
  const showTenant = severalTenants((aggregatedOcmNodes ?? []).map((aggregatedOcmNode) => aggregatedOcmNode.ocmNode))

  const orderAttributes = {
    ARTEFACT: 'artefact',
    CATEGORISATION: 'categorisation',
    COMPONENT: 'component',
  }

  const initialRowsPerPage = 10
  const [page, setPage] = React.useState(0)
  const [rowsPerPage, setRowsPerPage] = React.useState(initialRowsPerPage)
  const maxPage = aggregatedOcmNodes ? parseInt(aggregatedOcmNodes.length / rowsPerPage) : 0

  const resetPagination = () => {
    setRowsPerPage(initialRowsPerPage)
    setPage(0)
  }

  if (page > maxPage) resetPagination()

  const descendingComparator = (l, r) => {
    if (r < l) return -1
    if (r > l) return 1
    return 0
  }

  const getAccessMethod = (orderBy) => {
    if (orderBy === orderAttributes.ARTEFACT) {
      return (aggregatedOcmNode) => [
        aggregatedOcmNode.ocmNode.artefact.name,
        aggregatedOcmNode.ocmNode.artefact.version,
      ].join(':')
    } else if (orderBy === orderAttributes.CATEGORISATION) {
      return (aggregatedOcmNode) => aggregatedOcmNode.categorisationValue
    } else if (orderBy === orderAttributes.COMPONENT) {
      return (aggregatedOcmNode) => [
        aggregatedOcmNode.ocmNode.component.name,
        aggregatedOcmNode.ocmNode.component.version,
      ].join(':')
    }
  }

  const getComparator = (order, orderBy) => {
    const accessOrderByProperty = getAccessMethod(orderBy)
    return order === 'desc'
      ? (l, r) => descendingComparator(accessOrderByProperty(l), accessOrderByProperty(r))
      : (l, r) => -descendingComparator(accessOrderByProperty(l), accessOrderByProperty(r))
  }

  const handleSort = (orderBy) => {
    setOrder(order === 'asc' ? 'desc' : 'asc')
    setOrderBy(orderBy)
  }

  const sortData = (data, comparator) => {
    return data.sort((l ,r) => {
      return comparator(l, r)
    })
  }

  const handleChangePage = (event, newPage) => {
    setPage(newPage)
  }

  const handleChangeRowsPerPage = (event) => {
    setRowsPerPage(parseInt(event.target.value, 10))
    setPage(0)
  }

  const countEmptyRows = (aggregatedOcmNodes) => {
    return page > 0 ? Math.max(0, (1 + page) * rowsPerPage - aggregatedOcmNodes.length) : 0
  }

  const allSelected = (aggregatedOcmNodes, selectedAggregatedOcmNodes) => {
    return aggregatedOcmNodes.every((aggregatedOcmNode) => {
      return selectedAggregatedOcmNodes.map((s) => s.ocmNode.identity()).includes(aggregatedOcmNode.ocmNode.identity())
    })
  }

  return <Paper>
    <TableContainer>
      <Table
        stickyHeader
        sx={{
          tableLayout: 'fixed'
        }}
      >
        <TableHead>
          <TableRow>
            <TableCell
              width={'4%'}
              onClick={() => {
                if (!aggregatedOcmNodes) return // still loading

                if (allSelected(aggregatedOcmNodes, selectedAggregatedOcmNodes)) {
                  setSelectedAggregatedOcmNodes([])
                } else {
                  setSelectedAggregatedOcmNodes([...aggregatedOcmNodes])
                }
              }}
              sx={{
                '&:hover': {
                  cursor: 'pointer',
                },
              }}
            >
              <Checkbox checked={aggregatedOcmNodes && allSelected(aggregatedOcmNodes, selectedAggregatedOcmNodes)}/>
            </TableCell>
            <TableCell
              width={'24%'}
            >
              <TableSortLabel
                onClick={() => handleSort(orderAttributes.ARTEFACT)}
                active={orderBy === orderAttributes.ARTEFACT}
                direction={order}
              >
                Artefact
              </TableSortLabel>
            </TableCell>
            { /* artefact version, no column title required */ }
            <TableCell
              width={'8%'}
            />
            <TableCell
              width={'24%'}
            >
              <TableSortLabel
                onClick={() => handleSort(orderAttributes.COMPONENT)}
                active={orderBy === orderAttributes.COMPONENT}
                direction={order}
              >
                Component
              </TableSortLabel>
            </TableCell>
            { /* component version, no column title required */ }
            <TableCell
              width={'8%'}
            />
            <TableCell
              width={'8%'}
            >
              <TableSortLabel
                onClick={() => handleSort(orderAttributes.CATEGORISATION)}
                active={orderBy === orderAttributes.CATEGORISATION}
                direction={order}
              >
                Categorisation
              </TableSortLabel>
            </TableCell>
            <TableCell
              width={'24%'}
            >
              Responsibility
            </TableCell>
          </TableRow>
        </TableHead>
        <TableBody>
          {
            aggregatedOcmNodes ? sortData(
              [...aggregatedOcmNodes], // do not sort in place so sort stays stable
              getComparator(order, orderBy),
            ).slice(page * rowsPerPage, page * rowsPerPage + rowsPerPage).map((aggregatedOcmNode) => <ArtefactRow
              key={aggregatedOcmNode.ocmNode.identity()}
              aggregatedOcmNode={aggregatedOcmNode}
              selectedAggregatedOcmNodes={selectedAggregatedOcmNodes}
              setSelectedAggregatedOcmNodes={setSelectedAggregatedOcmNodes}
              findingCfg={findingCfg}
              showTenant={showTenant}
            />) : Array.from(Array(initialRowsPerPage).keys()).map((key) => <ArtefactRow
              key={key}
              selectedAggregatedOcmNodes={selectedAggregatedOcmNodes}
              setSelectedAggregatedOcmNodes={setSelectedAggregatedOcmNodes}
              findingCfg={findingCfg}
            />)
          }
          {
            // avoid a layout jump when reaching the last page with empty rows
            countEmptyRows(aggregatedOcmNodes) > 0 && <TableRow
              sx={{
                height: 75 * countEmptyRows(aggregatedOcmNodes),
              }}
            >
              <TableCell colSpan={5}/>
            </TableRow>
          }
        </TableBody>
      </Table>
    </TableContainer>
    <TablePagination
      rowsPerPageOptions={[10, 25, 50]}
      component='div'
      count={aggregatedOcmNodes ? aggregatedOcmNodes.length : initialRowsPerPage}
      rowsPerPage={rowsPerPage}
      page={page > maxPage ? 0 : page} // ensure page does not exceed limit
      onPageChange={handleChangePage}
      onRowsPerPageChange={handleChangeRowsPerPage}
    />
  </Paper>
}
ArtefactList.displayName = 'ArtefactList'
ArtefactList.propTypes = {
  aggregatedOcmNodes: PropTypes.arrayOf(PropTypes.object),
  selectedAggregatedOcmNodes: PropTypes.arrayOf(PropTypes.object).isRequired,
  setSelectedAggregatedOcmNodes: PropTypes.func.isRequired,
  findingCfg: PropTypes.object.isRequired,
}


const Header = ({
  addOrUpdateFilter,
  removeFilter,
  selectedAggregatedOcmNodes,
  filterMode,
  toggleFilterMode,
  setMountRescoring,
  findingType,
  setFindingType,
  findingCfgs,
  user,
  offersPersonalFilter,
}) => {
  const githubUserIdentifier = githubIdentifierOf(user)
  const username = githubUserIdentifier?.username ?? 'no username found'
  const email_address = githubUserIdentifier?.email_address ?? 'no email found'

  return (
    <Box>
      <Grid container spacing={2}>
        <Filters
          addOrUpdateFilter={addOrUpdateFilter}
          removeFilter={removeFilter}
          findingType={findingType}
          setFindingType={setFindingType}
          findingCfgs={findingCfgs}
        />
        {
          // the switch would hide every artefact without what it compares, see `responsibility.js`
          offersPersonalFilter && <Grid size={2}>
            <Box
              sx={{
                display: 'flex',
                justifyContent: 'center',
                padding: 1
              }}>
              <FormGroup>
                <Tooltip
                  title={`Filter artefacts for your responsibility (${username}, ${email_address}).`}
                >
                  <FormControlLabel
                    control={
                      <Switch
                        checked={filterMode === filterModes.PERSONAL}
                        onChange={() => toggleFilterMode()}
                      />
                    }
                    label='My Action Items'
                  />
                </Tooltip>
              </FormGroup>
            </Box>
          </Grid>
        }
        <Grid
          size={3}
          sx={{
            justifyContent: 'center',
            alignItems: 'center',
            display: 'flex'
          }}>
          <NoMaxWidthTooltip
            title={selectedAggregatedOcmNodes.length === 0 ? 'Select at least one artefact' : <Box
              sx={{
                maxHeight: '50vh',
                overflow: 'auto'
              }}>
              <List>
                {
                  selectedAggregatedOcmNodes.sort((left, right) => {
                    return left.ocmNode.name().localeCompare(right.ocmNode.name())
                  }).map((aggregatedOcmNode) => <ListItem
                    key={aggregatedOcmNode.ocmNode.identity()}
                  >
                    <Stack
                      direction='row'
                      spacing={1}
                    >
                      <Box
                        sx={{
                          display: 'flex',
                          justifyContent: 'center',
                          alignItems: 'center'
                        }}>
                        <Typography variant='body2'>{aggregatedOcmNode.ocmNode.artefact.name}</Typography>
                      </Box>
                      <Box
                        sx={{
                          display: 'flex',
                          justifyContent: 'center',
                          alignItems: 'center'
                        }}>
                        <CopyOnClickChip
                          value={aggregatedOcmNode.ocmNode.artefact.version}
                          label={trimLongString(aggregatedOcmNode.ocmNode.artefact.version, 12)}
                          chipProps={{
                            variant: 'filled',
                            size: 'small',
                            sx: {
                              '& .MuiChip-label': {
                                color: 'white'
                              }
                            }
                          }}
                        />
                      </Box>
                    </Stack>
                  </ListItem>)
                }
              </List>
            </Box>}
          >
            <span>
              <Button
                color='secondary'
                disabled={selectedAggregatedOcmNodes.length === 0 || !rescorableFindingTypes({findingCfgs}).includes(findingType)}
                fullWidth
                onClick={() => setMountRescoring(true)}
                endIcon={<SendIcon/>}
              >
                {
                  `Rescore Selected Artefacts (${selectedAggregatedOcmNodes.length})`
                }
              </Button>
            </span>
          </NoMaxWidthTooltip>
        </Grid>
      </Grid>
    </Box>
  )
}
Header.displayName = 'Header'
Header.propTypes = {
  addOrUpdateFilter: PropTypes.func.isRequired,
  removeFilter: PropTypes.func.isRequired,
  selectedAggregatedOcmNodes: PropTypes.arrayOf(PropTypes.object).isRequired,
  filterMode: PropTypes.string.isRequired,
  toggleFilterMode: PropTypes.func.isRequired,
  setMountRescoring: PropTypes.func.isRequired,
  findingType: PropTypes.string.isRequired,
  setFindingType: PropTypes.func.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
  user: PropTypes.object,
  offersPersonalFilter: PropTypes.bool.isRequired,
}


const FetchResponsibles = ({
  aggregatedOcmNode,
  setAggregatedOcmNodes,
  ocmRepo,
}) => {
  const [responsibles] = useFetchComponentResponsibles({
    componentName: aggregatedOcmNode.ocmNode.component.name,
    componentVersion: aggregatedOcmNode.ocmNode.component.version,
    artefactName: aggregatedOcmNode.ocmNode.artefact.name,
    ocmRepo: ocmRepo,
  })

  React.useEffect(() => {
    if (!responsibles) return

    aggregatedOcmNode['responsibles'] = responsibles.responsibles.map((responsible) => {
      return responsible.reduce((identity, identifier) => {
        if (identifier.type === USER_IDENTITIES.GITHUB_USER && identifier.username) return {
          ...identity,
          githubUsers: [
            ...identity.githubUsers,
            {
              username: identifier.username,
              host: identifier.github_hostname,
            },
          ],
        }

        if (identifier.type === USER_IDENTITIES.EMAIL_ADDRESS && identifier.email) return {
          ...identity,
          emails: [
            ...identity.emails,
            identifier.email,
          ],
        }

        if (identifier.type === USER_IDENTITIES.PERSONAL_NAME) return {
          ...identity,
          personalName: `${identifier.first_name} ${identifier.last_name}`,
        }

        return identity
      }, {
        githubUsers: [],
        emails: []
      })
    }).filter((responsible) => Boolean(responsible))

    setAggregatedOcmNodes((prev) => [
      ...prev.filter((aom) => aom.ocmNode.identity() !== aggregatedOcmNode.ocmNode.identity()),
      aggregatedOcmNode,
    ])
  }, [responsibles])
}
FetchResponsibles.displayName = 'FetchResponsibles'
FetchResponsibles.propTypes = {
  aggregatedOcmNode: PropTypes.object.isRequired,
  setAggregatedOcmNodes: PropTypes.func.isRequired,
  ocmRepo: PropTypes.string,
}


const Artefacts = ({
  aggregatedOcmNodes,
  setAggregatedOcmNodes,
  selectedAggregatedOcmNodes,
  setSelectedAggregatedOcmNodes,
  findingType,
  setFindingType,
  findingCfgs,
  ocmRepo,
  addOrUpdateFilter,
  removeFilter,
  filterMode,
  toggleFilterMode,
  mountRescoring,
  setMountRescoring,
  refreshComplianceSummary,
  user,
  offersPersonalFilter,
}) => {
  return (
    <Box>
      {
        mountRescoring && <RescoringModal
          ocmNodes={selectedAggregatedOcmNodes.map((aggregatedOcmNode) => aggregatedOcmNode.ocmNode)}
          ocmRepo={ocmRepo}
          handleClose={() => setMountRescoring(false)}
          fetchComplianceSummary={refreshComplianceSummary}
          initialFindingType={findingType}
          findingCfgs={findingCfgs}
        />
      }
      <Header
        addOrUpdateFilter={addOrUpdateFilter}
        removeFilter={removeFilter}
        selectedAggregatedOcmNodes={selectedAggregatedOcmNodes}
        filterMode={filterMode}
        toggleFilterMode={toggleFilterMode}
        setMountRescoring={setMountRescoring}
        findingType={findingType}
        setFindingType={setFindingType}
        findingCfgs={findingCfgs}
        user={user}
        offersPersonalFilter={offersPersonalFilter}
      />
      <div style={{ padding: '1em' }} />
      {
        aggregatedOcmNodes.length > 0 ? <ArtefactList
          aggregatedOcmNodes={aggregatedOcmNodes}
          selectedAggregatedOcmNodes={selectedAggregatedOcmNodes}
          setSelectedAggregatedOcmNodes={setSelectedAggregatedOcmNodes}
          findingCfg={findingCfgForType({findingType, findingCfgs})}
        /> : <Box
          sx={{
            display: 'flex',
            justifyContent: 'center'
          }}>
          {
            filterMode === filterModes.PERSONAL
              ? <Typography>No open findings, good job! {String.fromCodePoint('0x1F973')} {/* "Party-Face" symbol */}</Typography>
              : <Typography>No artefacts matching filters</Typography>
          }
        </Box>
      }
      {
        aggregatedOcmNodes.map((aggregatedOcmNode) => <FetchResponsibles
          key={`${aggregatedOcmNode.ocmNode.identity()}${findingType}`}
          aggregatedOcmNode={aggregatedOcmNode}
          setAggregatedOcmNodes={setAggregatedOcmNodes}
          ocmRepo={ocmRepo}
        />)
      }
    </Box>
  )
}
Artefacts.displayName = 'Artefacts'
Artefacts.propTypes = {
  aggregatedOcmNodes: PropTypes.arrayOf(PropTypes.object).isRequired,
  setAggregatedOcmNodes: PropTypes.func.isRequired,
  selectedAggregatedOcmNodes: PropTypes.arrayOf(PropTypes.object).isRequired,
  setSelectedAggregatedOcmNodes: PropTypes.func.isRequired,
  findingType: PropTypes.string.isRequired,
  setFindingType: PropTypes.func.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
  ocmRepo: PropTypes.string,
  addOrUpdateFilter: PropTypes.func.isRequired,
  removeFilter: PropTypes.func.isRequired,
  filterMode: PropTypes.string.isRequired,
  toggleFilterMode: PropTypes.func.isRequired,
  mountRescoring: PropTypes.bool.isRequired,
  setMountRescoring: PropTypes.func.isRequired,
  refreshComplianceSummary: PropTypes.func.isRequired,
  user: PropTypes.object,
  offersPersonalFilter: PropTypes.bool.isRequired,
}


const ComplianceTab = ({
  component,
  ocmRepo,
  findingCfgs,
}) => {
  const [profile, setProfile] = React.useState(localStorage.getItem(PROFILE_KEY))
  addEventListener('profile', () => setProfile(localStorage.getItem(PROFILE_KEY)))

  const tenant = useSelectedTenant()
  const [user] = useFetchAuthUser()
  const githubUserIdentifier = githubIdentifierOf(user)

  const [complianceSummary, complianceSummaryState, refreshComplianceSummary] = useFetchComplianceSummary({
    componentName: component.name,
    componentVersion: component.version,
    ocmRepo: ocmRepo,
    profile: profile,
    tenant: tenant,
  })

  const [findingType, setFindingType] = React.useState(findingCfgs[0].type) // we checked there is at least one cfg
  const [filterMode, setFilterMode] = React.useState(filterModes.CUSTOM)

  const personalFilters = [
    {
      id: 'filter-responsibility',
      filter: (aggregatedOcmNode) => {
        // If user or responsibles are still loading (i.e. undefined), evaluate to true to pessimistically
        // determine responsibility. If responsibles have been loaded, those falsy declared artefacts
        // will be filtered out.
        if (aggregatedOcmNode.responsibles === undefined || githubUserIdentifier === undefined) return true

        const githubHostname = githubUserIdentifier.hostname === 'api.github.com' ? 'github.com' : githubUserIdentifier.hostname

        return aggregatedOcmNode.responsibles.some((responsible) => {
          return responsible.githubUsers.some((githubUser) => (
            githubUser.username.toLowerCase() === githubUserIdentifier.username.toLowerCase()
            && githubUser.host === githubHostname
          )) || responsible.emails.some((email) => (
            email.toLowerCase() == githubUserIdentifier.email_address?.toLowerCase()
          ))
        })
      }
    },
  ]
  const [customFilters, setCustomFilters] = React.useState([])

  const [aggregatedOcmNodes, setAggregatedOcmNodes] = React.useState([])
  const [selectedAggregatedOcmNodes, setSelectedAggregatedOcmNodes] = React.useState([])
  const [customSelectedAggregatedOcmNodes, setCustomSelectedAggregatedOcmNodes] = React.useState([])

  const selected = filterMode === filterModes.CUSTOM ? customSelectedAggregatedOcmNodes : selectedAggregatedOcmNodes
  const setSelected = filterMode === filterModes.CUSTOM ? setCustomSelectedAggregatedOcmNodes : setSelectedAggregatedOcmNodes

  const [mountRescoring, setMountRescoring] = React.useState(false)

  // "My Action Items" is offered if it has something to compare, and for as long as it is on
  const offersPersonalFilter = filterMode === filterModes.PERSONAL || canFilterByResponsibility({
    user: user,
    artefacts: aggregatedOcmNodes,
  })

  const addOrUpdateFilter = React.useCallback((filter) => {
    setCustomFilters((prev) => {
      return [
        ...prev.filter((f) => f.id !== filter.id),
        filter,
      ]
    })
  }, [])

  const removeFilter = React.useCallback((filterID) => {
    setCustomFilters((prev) => prev.filter((f) => f.id !== filterID))
  }, [])

  const filterAggregatedOcmNodes = React.useCallback((aggregatedOcmNodes) => {
    const getFilters = () => {
      if (filterMode === filterModes.PERSONAL && personalFilters.length > 0) return personalFilters.concat(customFilters)
      return customFilters
    }

    if (getFilters().length === 0) return aggregatedOcmNodes

    return getFilters().reduce((aggregatedOcmNodes, filter) => {
      return aggregatedOcmNodes.filter((aggregatedOcmNode) => filter.filter(aggregatedOcmNode))
    }, aggregatedOcmNodes)
  }, [customFilters, filterMode])

  React.useEffect(() => {
    setFindingType(findingCfgs[0].type)
  }, [profile])

  React.useEffect(() => {
    setSelectedAggregatedOcmNodes([])
    setCustomSelectedAggregatedOcmNodes([])
  }, [findingType, tenant])

  React.useEffect(() => {
    if (!complianceSummary) return

    const findingCfg = findingCfgForType({findingType, findingCfgs})

    setAggregatedOcmNodes(complianceSummary.complianceSummary.reduce((aggregatedNodes, componentSummary) => {
      return componentSummary.artefacts.reduce((nodes, artefactSummary) => {
        const ocmNode = new OcmNode(
          [{
            name: artefactSummary.artefact.component_name,
            version: artefactSummary.artefact.component_version,
          }],
          {
            name: artefactSummary.artefact.artefact.artefact_name,
            version: artefactSummary.artefact.artefact.artefact_version,
            type: artefactSummary.artefact.artefact.artefact_type,
            extraIdentity: artefactSummary.artefact.artefact.artefact_extra_id,
          },
          artefactSummary.artefact.artefact_kind,
          artefactSummary.tenant,
        )

        if (!findingCfgMatchesOcmNode({findingCfg, ocmNode})) return nodes

        const entry = artefactSummary.entries.find((entry) => entry.type === findingType)

        const aggregatedOcmNode = {
          ocmNode: ocmNode,
          categorisationId: entry.categorisation,
          categorisationValue: entry.value,
        }

        return [
          ...nodes.filter((node) => node.ocmNode.identity() !== aggregatedOcmNode.ocmNode.identity()),
          aggregatedOcmNode,
        ]
      }, aggregatedNodes)
    }, []))
  }, [complianceSummary, findingType])

  // a tenant that has no usage of the component is one reason: the choice stays available
  if (complianceSummaryState.error) return <Stack spacing={2}>
    <Alert severity='error'>
      Unable to load components
    </Alert>
    <Box sx={{ maxWidth: '16em' }}>
      <TenantSelect/>
    </Box>
  </Stack>

  if (complianceSummaryState.isLoading) return <Box>
    <Header
      addOrUpdateFilter={addOrUpdateFilter}
      removeFilter={removeFilter}
      selectedAggregatedOcmNodes={selected}
      filterMode={filterMode}
      toggleFilterMode={() => setFilterMode((prev) => prev === filterModes.CUSTOM ? filterModes.PERSONAL : filterModes.CUSTOM)}
      setMountRescoring={setMountRescoring}
      findingType={findingType}
      setFindingType={setFindingType}
      findingCfgs={findingCfgs}
      user={user}
      offersPersonalFilter={offersPersonalFilter}
    />
    <div style={{ padding: '1em' }} />
    <ArtefactList
      selectedAggregatedOcmNodes={selected}
      setSelectedAggregatedOcmNodes={setSelected}
      findingCfg={findingCfgForType({findingType, findingCfgs})}
    />
  </Box>

  return <Artefacts
    aggregatedOcmNodes={filterAggregatedOcmNodes(aggregatedOcmNodes)}
    setAggregatedOcmNodes={setAggregatedOcmNodes}
    selectedAggregatedOcmNodes={selected}
    setSelectedAggregatedOcmNodes={setSelected}
    findingType={findingType}
    setFindingType={setFindingType}
    findingCfgs={findingCfgs}
    ocmRepo={ocmRepo}
    addOrUpdateFilter={addOrUpdateFilter}
    removeFilter={removeFilter}
    filterMode={filterMode}
    toggleFilterMode={() => setFilterMode((prev) => prev === filterModes.CUSTOM ? filterModes.PERSONAL : filterModes.CUSTOM)}
    mountRescoring={mountRescoring}
    setMountRescoring={setMountRescoring}
    refreshComplianceSummary={refreshComplianceSummary}
    user={user}
    offersPersonalFilter={offersPersonalFilter}
  />
}
ComplianceTab.displayName = 'ComplianceTab'
ComplianceTab.propTypes = {
  component: PropTypes.object.isRequired,
  ocmRepo: PropTypes.string,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}

export default ComplianceTab
