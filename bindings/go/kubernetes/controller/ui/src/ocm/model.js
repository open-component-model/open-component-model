import React from 'react'
import { useSnackbar } from 'notistack'

import {
  Accordion,
  AccordionDetails,
  AccordionSummary,
  Button,
  Box,
  Chip,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Divider,
  FormControl,
  Grid,
  InputLabel,
  MenuItem,
  Paper,
  Select,
  Stack,
  Typography,
  useTheme,
} from '@mui/material'

import ArrowDownwardIcon from '@mui/icons-material/ArrowDownward'
import ArrowUpwardIcon from '@mui/icons-material/ArrowUpward'
import ExpandMoreIcon from '@mui/icons-material/ExpandMore'

import PropTypes from 'prop-types'

import {
  ExtraIdentityHover,
  mixupFindingsWithRescorings,
  toYamlString,
  trimLongString,
} from '../util'
import {
  artefactMetadataFilter,
  generateArtefactID,
} from './util'
import MultilineTextViewer from '../util/multilineTextViewer'
import { useFetchComponentDescriptor, useFetchQueryMetadata } from '../fetch'
import CopyOnClickChip from '../util/copyOnClickChip'
import {
  artefactMetadataCategorisationComparator,
  artefactMetadataCategorisationFilter,
  artefactsCategorisationComparator,
  categorisationValueToColor,
  categoriseFinding,
  FINDING_TYPES,
  findingCfgForType,
  findingTypeToDisplayName,
  worstCategorisation,
} from '../findings'
import {noMetadataInfoCfg} from '../consts'
import { severalTenants } from '../tenant'
import { TenantChip, useSelectedTenant } from '../util/tenantFilter'

const notificationNoMetadata = 'No metadata available for the selected component.'

const knownLabelNames = {
  cveCategorisation: ['security.ocm.software/risk-profile', 'gardener.cloud/cve-categorisation'],
  responsible: ['odg.ocm.software/responsibles', 'cloud.gardener.cnudie/responsibles'],
}
Object.freeze(knownLabelNames)


const cryptoAssetTypes = {
  ALGORITHM: 'algorithm',
  CERTIFICATE: 'certificate',
  LIBRARY: 'library',
  PROTOCOL: 'protocol',
  RELATED_CRYPTO_MATERIAL: 'related-crypto-material',
}
Object.freeze(cryptoAssetTypes)


const artefactMetadataTypes = {
  ARTEFACT_SCAN_INFO: 'meta/artefact_scan_info',
  STRUCTURE_INFO: 'structure_info',
  CRYPTO_ASSET: 'crypto_asset',
  RESCORINGS: 'rescorings',
  OSID: 'osid',
}
Object.freeze(artefactMetadataTypes)


const datasources = {
  BDBA: 'bdba',
  CLAMAV: 'clamav',
  CODEQL: 'codeql',
  SAST: 'sast',
  OSID: 'osid',
  CC_UTILS: 'cc-utils',
  CRYPTO: 'crypto',
  BLACKDUCK: 'blackduck',
  SBOM_GENERATOR: 'sbom-generator',
  DELIVERY_DASHBOARD: 'delivery-dashboard',
  TRIVY: 'trivy',
}
Object.freeze(datasources)


const asKey = ({
  props,
  separator = '|',
  absentIndicator = 'null',
}) => {
  return props.map((prop) => prop === null || prop === undefined ? absentIndicator : prop).join(separator)
}


/**
 * Generates a key to uniquely identify artefact metadata `data` properties. Mirrors key defintions
 * from https://github.com/open-component-model/odg-core/blob/master/odg/model.py.
 *
 * @param {String} type - artefact metadata type
 * @param {Object} data - the artefact metadata `data` payload
 * @returns {String} data key
 */
export const dataKey = ({type, data}) => {
  if (type === artefactMetadataTypes.STRUCTURE_INFO) return asKey({
    props: [data.package_name, data.package_version],
  })

  if (type === FINDING_TYPES.LICENSE) return asKey({
    props: [data.package_name, data.package_version, data.license.name],
  })

  if (type === FINDING_TYPES.VULNERABILITY) return asKey({
    props: [data.package_name, data.package_version, data.cve],
  })

  if (type === FINDING_TYPES.MALWARE) return asKey({
    props: [data.finding.content_digest, data.finding.filename, data.finding.malware],
  })

  if (type === FINDING_TYPES.SAST) return asKey({
    props: [data.sast_status, data.sub_type],
  })

  if (type === FINDING_TYPES.CODEQL) return asKey({
    props: [data.codeql_status, data.repo_url, data.language],
  })

  if (type === cryptoAssetTypes.ALGORITHM) return asKey({
    props: [data.name, data.primitive, data.parameter_set_identifier, data.curve, data.padding],
  })

  if (type === cryptoAssetTypes.CERTIFICATE) return asKey({
    props: [data.kind, data.validity_years?.toString(), data.signature_algorithm_ref, data.subject_public_key_ref],
  })

  if (type === cryptoAssetTypes.LIBRARY) return asKey({
    props: [data.name, data.version],
  })

  if (type === cryptoAssetTypes.PROTOCOL) return asKey({
    props: [data.type, data.version],
  })

  if (type === cryptoAssetTypes.RELATED_CRYPTO_MATERIAL) return asKey({
    props: [data.type, data.algorithm_ref, data.curve, data.size?.toString()],
  })

  if (type === artefactMetadataTypes.CRYPTO_ASSET) return asKey({
    props: [data.asset_type, dataKey({type: data.asset_type, data: data.properties})],
  })

  if (type === FINDING_TYPES.CRYPTO) return asKey({
    props: [data.standard, dataKey({type: artefactMetadataTypes.CRYPTO_ASSET, data: data.asset})],
  })

  if (type === FINDING_TYPES.OSID) return asKey({
    props: [data.osid.ID],
  })

  if (type === FINDING_TYPES.DIKI) return asKey({
    props: [data.provider_id, data.ruleset_id, data.rule_id]
  })

  if (type === FINDING_TYPES.FALCO) return asKey({
    props: [data.finding.group_hash],
  })
  if (type === FINDING_TYPES.IP) {
    const labelsKey = data.labels.slice().sort().join(',')
    return asKey({
      props: [data.package_name, data.package_version, data.license?.name, labelsKey, data.policy_violation?.name],
    })
  }

  // a type this dashboard has no view for: the key the service gives a finding of such a type
  return data?.key
}


const CategorisationIndicator = ({ categorisation }) => {
  if (!categorisation) return null

  return <Chip
    variant={'outlined'}
    label={categorisation.display_name}
    color={categorisationValueToColor(categorisation.value)}
  />
}
CategorisationIndicator.displayName = 'CategorisationIndicator'
CategorisationIndicator.propTypes = {
  categorisation: PropTypes.object,
}


const displayNameForData = ({
  type,
  data,
}) => {
  const displayName = findingTypeToDisplayName(type)

  const cryptoAssetToDisplayName = (cryptoAsset) => {
    const assetType = cryptoAsset.asset_type

    // if asset type is certificate, don't show all names as they are not of interest
    return `${assetType} ${assetType !== cryptoAssetTypes.CERTIFICATE ? cryptoAsset.names.sort().join(', ') : ''}`
  }

  if (type === FINDING_TYPES.VULNERABILITY) {
    return `${displayName} ${data.cve}`
  } else if (type === FINDING_TYPES.LICENSE) {
    return `${displayName} ${data.license.name}`
  } else if (type === FINDING_TYPES.SAST) {
    return `${displayName} ${data.sub_type}`
  } else if (type === FINDING_TYPES.CODEQL) {
    return `${displayName} ${data.language}`
  } else if (type === artefactMetadataTypes.STRUCTURE_INFO) {
    return `Package ${data.package_name} ${data.package_version}`
  } else if (type === FINDING_TYPES.CRYPTO) {
    return `${displayName} ${cryptoAssetToDisplayName(data.asset)} (${data.standard})`
  } else if (type === artefactMetadataTypes.CRYPTO_ASSET) {
    return `${displayName} ${cryptoAssetToDisplayName(data)}`
  } else {
    return displayName
  }
}


const MetadataViewer = ({
  type,
  data,
  categorisation,
  timestamp,
  tenant,
}) => {
  return (
    <Accordion
      slotProps={{
        transition: { unmountOnExit: true }
      }}
    >
      <AccordionSummary
        expandIcon={<ExpandMoreIcon />}
      >
        <Grid container sx={{
          alignItems: 'center',
          flexGrow: 1
        }}>
          <Grid size={3}>
            <Typography>
              {
                displayNameForData({type, data})
              }
            </Typography>
          </Grid>
          <Grid size={2}>
            <TenantChip tenant={tenant}/>
          </Grid>
          <Grid size={3}>
            <CategorisationIndicator categorisation={categorisation}/>
          </Grid>
          <Grid size={1} />
          <Grid size={2}>
            <Chip
              variant='outlined'
              label={new Date(timestamp).toLocaleString(navigator.language)}
            />
          </Grid>
          <Grid size={1} />
        </Grid>
      </AccordionSummary>
      <AccordionDetails>
        <MultilineTextViewer
          text={toYamlString(data)}
        />
      </AccordionDetails>
    </Accordion>
  )
}
MetadataViewer.displayName = 'MetadataViewer'
MetadataViewer.propTypes = {
  type: PropTypes.string.isRequired,
  data: PropTypes.object.isRequired,
  categorisation: PropTypes.object,
  timestamp: PropTypes.string,
  tenant: PropTypes.string, // given if the entry would look like that of another tenant without
}


const CategorisationSelector = ({
  selectedCategorisations,
  setSelectedCategorisations,
  categorisations,
}) => {
  const theme = useTheme()

  return <Stack direction='column' spacing={2}>
    <Typography>
      Categorisation Filter
    </Typography>
    <Box
      sx={{
        display: 'flex',
        justifyContent: 'center',
        flexWrap: 'wrap',
        listStyle: 'none',
        p: 0.5,
        m: 0,
      }}
      component='ul'
    >
      {
        categorisations.map((categorisation) => <li
          key={categorisation.id}
          style={{
            margin: theme.spacing(0.5),
          }}
        >
          {
            selectedCategorisations.find((c) => c.id === categorisation.id) ? <Chip
              label={categorisation.display_name}
              variant='filled'
              onClick={() => setSelectedCategorisations(selectedCategorisations.filter(c => c.id !== categorisation.id))}
              color={categorisationValueToColor(categorisation.value)}
              size='small'
            /> : <Chip
              label={categorisation.display_name}
              variant='outlined'
              onClick={() => setSelectedCategorisations([...selectedCategorisations, categorisation])}
              color={categorisationValueToColor(categorisation.value)}
              size='small'
            />
          }
        </li>)
      }
    </Box>
  </Stack>
}
CategorisationSelector.displayName = 'CategorisationSelector'
CategorisationSelector.propTypes = {
  selectedCategorisations: PropTypes.arrayOf(PropTypes.object).isRequired,
  setSelectedCategorisations: PropTypes.func.isRequired,
  categorisations: PropTypes.arrayOf(PropTypes.object).isRequired,
}


const MetadataFilter = ({
  selectedCategorisations,
  setSelectedCategorisations,
  categorisations,
  metadataType,
  setMetadataType,
  metadataTypes,
}) => {

  return (
    <Stack
      direction='row'
      spacing={5}
      sx={{
        display: 'flex',
        alignItems: 'center'
      }}>
      <MetadataTypeSelector
        metadataType={metadataType}
        setMetadataType={setMetadataType}
        metadataTypes={metadataTypes}
      />
      {
        categorisations && <>
          <Divider
            orientation='vertical'
            flexItem
          />
          <CategorisationSelector
            selectedCategorisations={selectedCategorisations}
            setSelectedCategorisations={setSelectedCategorisations}
            categorisations={categorisations}
          />
        </>
      }
    </Stack>
  )
}
MetadataFilter.displayName = 'MetadataFilter'
MetadataFilter.propTypes = {
  selectedCategorisations: PropTypes.arrayOf(PropTypes.object).isRequired,
  setSelectedCategorisations: PropTypes.func.isRequired,
  categorisations: PropTypes.arrayOf(PropTypes.object),
  metadataType: PropTypes.string.isRequired,
  setMetadataType: PropTypes.func.isRequired,
  metadataTypes: PropTypes.arrayOf(PropTypes.string).isRequired,
}


const MetadataTypeSelector = ({
  metadataType,
  setMetadataType,
  metadataTypes,
}) => {
  return <FormControl variant='standard' sx={{ width: '10vw'}}>
    <InputLabel>Metadata Type</InputLabel>
    <Select
      value={metadataType}
      label='Metadata Type'
      onChange={(e) => setMetadataType(e.target.value)}
    >
      {
        metadataTypes.map((type) => <MenuItem key={type} value={type}>
          <Typography variant='body2'>
            {findingTypeToDisplayName(type)}
          </Typography>
        </MenuItem>)
      }
    </Select>
  </FormControl>
}
MetadataTypeSelector.displayName = 'MetadataTypeSelector'
MetadataTypeSelector.propTypes = {
  metadataType: PropTypes.string.isRequired,
  setMetadataType: PropTypes.func.isRequired,
  metadataTypes: PropTypes.arrayOf(PropTypes.string).isRequired,
}


const AccordionHeader = ({
  expandAll,
  setExpandAll,
  attributeToSortBy,
  sortDirection,
  setAttributeToSortBy,
  setSortDirection,
  categorisations,
}) => {
  const sortByAttribute = ({ attribute }) => {
    if (attributeToSortBy !== attribute) {
      // attribute changed, keep sort direction
      setAttributeToSortBy(attribute)
    } else {
      let newSortDirection
      if (sortDirection === 'asc') {
        newSortDirection = 'desc'
      } else {
        newSortDirection = 'asc'
      }

      setSortDirection(newSortDirection)
    }
  }
  sortByAttribute.propTypes = {
    handleSortClick: PropTypes.string.isRequired,
  }

  return (
    <Paper
      elevation={0}
    >
      <Grid container sx={{
        alignItems: 'center'
      }}>
        <Grid size={2}>
          <Button
            color='secondary'
            onClick={() => sortByAttribute({attribute: 'name'})}
            endIcon={
              attributeToSortBy === 'name' && <SortDirectionIcon
                sortDirection={sortDirection}
              />
            }
          >
              Sort by Artefact
          </Button>
        </Grid>
        <Grid size={4} />
        <Grid size={3}>
          {
            categorisations && <Box
              sx={{
                display: 'flex',
                justifyContent: 'center'
              }}>
              <Button
                color='secondary'
                onClick={() => sortByAttribute({attribute: 'categorisation'})}
                endIcon={
                  attributeToSortBy === 'categorisation' && <SortDirectionIcon
                    sortDirection={sortDirection}
                  />
                }
              >
                  Sort by Categorisation
              </Button>
            </Box>
          }
        </Grid>
        <Grid size={2} />
        <Grid size={1}>
          <Box
            sx={{
              display: 'flex',
              justifyContent: 'right'
            }}>
            <Button
              color='secondary'
              onClick={() => setExpandAll(!expandAll)}
            >
              {
                expandAll ? 'Fold All' : 'Expand All'
              }
            </Button>
          </Box>
        </Grid>
      </Grid>
    </Paper>
  )
}
AccordionHeader.displayName = 'AccordionHeader'
AccordionHeader.propTypes = {
  expandAll: PropTypes.bool.isRequired,
  setExpandAll: PropTypes.func.isRequired,
  attributeToSortBy: PropTypes.string.isRequired,
  sortDirection: PropTypes.string.isRequired,
  setAttributeToSortBy: PropTypes.func.isRequired,
  setSortDirection: PropTypes.func.isRequired,
  categorisations: PropTypes.arrayOf(PropTypes.object),
}


const MetadataViewerAccordion = ({
  artefact,
  artefactMetadata,
  findingCfg,
  expandAll,
  showTenant,
}) => {
  const [expanded, setExpanded] = React.useState(expandAll)
  const [allExpanded, setAllExpanded] = React.useState(expandAll)

  if (allExpanded !== expandAll) {
    setExpanded(expandAll)
    setAllExpanded(expandAll)
  }

  return (
    <Accordion
      expanded={expanded}
      onChange={() => setExpanded(!expanded)}
      key={generateArtefactID(artefact)}
      slotProps={{
        transition: { unmountOnExit: true }
      }}
    >
      <AccordionSummary
        expandIcon={<ExpandMoreIcon />}
      >
        <Grid container sx={{
          alignItems: 'center',
          flexGrow: 1
        }}>
          <Grid size={5}>
            <ExtraIdentityHover
              displayName={artefact.name}
              extraIdentity={artefact.extraIdentity}
            />
          </Grid>
          <Grid size={3}>
            <CopyOnClickChip
              value={artefact.version}
              label={trimLongString(artefact.version, 30)}
              chipProps={{
                variant: 'outlined'
              }}
            />
          </Grid>
          <Grid size={2}>
            <CategorisationIndicator categorisation={worstCategorisation({
              findings: artefactMetadata,
              findingCfg: findingCfg,
            })}/>
          </Grid>
          <Grid size={2} />
        </Grid>
      </AccordionSummary>
      <AccordionDetails>
        {
          artefactMetadata.map((data) => {
            // an artefact two tenants use has its metadata once per tenant
            const key = asKey({
              props: [
                data.meta.type,
                dataKey({
                  type: data.meta.type,
                  data: data.data,
                }),
                data.tenant,
              ],
            })

            return (
              <MetadataViewer
                key={key}
                type={data.meta.type}
                data={{
                  ...data.data,
                  ...(data.rescorings && { rescorings: data.rescorings }),
                }}
                categorisation={categoriseFinding({
                  finding: data,
                  findingCfg: findingCfg,
                })}
                timestamp={data.meta.last_update ?? data.meta.creation_date}
                tenant={showTenant ? data.tenant : undefined}
              />
            )
          })
        }
      </AccordionDetails>
    </Accordion>
  )
}
MetadataViewerAccordion.displayName = 'MetadataViewerAccordion'
MetadataViewerAccordion.propTypes = {
  artefact: PropTypes.object.isRequired,
  artefactMetadata: PropTypes.arrayOf(PropTypes.object).isRequired,
  findingCfg: PropTypes.object,
  expandAll: PropTypes.bool.isRequired,
  showTenant: PropTypes.bool.isRequired,
}


const SortDirectionIcon = ({ sortDirection }) => {
  if (sortDirection === 'asc') {
    return <ArrowUpwardIcon/>
  } else if (sortDirection === 'desc') {
    return <ArrowDownwardIcon/>
  }
}
SortDirectionIcon.displayName = 'SortDirectionIcon'
SortDirectionIcon.propTypes = {
  sortDirection: PropTypes.string.isRequired,
}


const MetadataViewerPopover = ({
  popoverProps,
  handleClose,
}) => {
  const { componentName, componentVersion, ocmRepo, findingCfgs } = popoverProps

  const [open, setOpen] = React.useState(false)
  const [metadataType, setMetadataType] = React.useState()

  const [cd, state] = useFetchComponentDescriptor({
    componentName: componentName,
    componentVersion: componentVersion,
    ocmRepo: ocmRepo,
  })

  const components = React.useMemo(() => [{
    component_name: componentName,
    component_version: componentVersion,
  }], [componentName, componentVersion])

  // structure info might also be available in case at least one finding cfg is available which
  // uses BDBA for scanning
  const includeStructureInfo = findingCfgs.find((findingCfg) => [
    FINDING_TYPES.LICENSE,
    FINDING_TYPES.VULNERABILITY,
  ].includes(findingCfg.type))

  // crypto assets might also be available in case crypto findings are enabled
  const includeCryptoAssets = findingCfgs.find((findingCfg) => findingCfg.type === FINDING_TYPES.CRYPTO)

  const includeOsId = findingCfgs.find((findingCfg) => findingCfg.type === FINDING_TYPES.OSID)

  const types = React.useMemo(() => [
    ...findingCfgs.map((findingCfg) => findingCfg.type),
    ...(includeStructureInfo ? [artefactMetadataTypes.STRUCTURE_INFO] : []),
    ...(includeCryptoAssets ? [artefactMetadataTypes.CRYPTO_ASSET] : []),
    ...(includeOsId ? [artefactMetadataTypes.OSID] : []),
  ], [artefactMetadataTypes])

  // whose usages are shown, `null`: those of every tenant the user sees
  const tenant = useSelectedTenant()

  const [findings, findingsState] = useFetchQueryMetadata({
    artefacts: components,
    types: types,
    tenant: tenant,
  })

  const rescoringTypes = React.useMemo(() => [artefactMetadataTypes.RESCORINGS], [])

  const [rescorings, rescoringsState] = useFetchQueryMetadata({
    artefacts: components,
    types: rescoringTypes,
    referenced_types: types,
    tenant: tenant,
  })

  const [selectedCategorisations, setSelectedCategorisations] = React.useState([])

  const [attributeToSortBy, setAttributeToSortBy] = React.useState('categorisation')
  const [sortDirection, setSortDirection] = React.useState('desc')

  const [expandAll, setExpandAll] = React.useState(false)

  const { enqueueSnackbar } = useSnackbar()

  // only show those types for which some metadata is actually available
  const metadataTypes = [...new Set((findings ?? []).map((finding) => finding.meta.type))].sort()

  React.useEffect(() => {
    setSelectedCategorisations([])
  }, [metadataType])

  if (
    !open &&
    cd &&
    !state.isLoading &&
    !state.error &&
    findings &&
    rescorings &&
    metadataTypes &&
    !findingsState.isLoading &&
    !findingsState.error &&
    !rescoringsState.isLoading &&
    !rescoringsState.error) {
    setMetadataType(metadataTypes[0])
    setOpen(true)
  }

  React.useEffect(() => {
    if ( open && !metadataType) {
      enqueueSnackbar( notificationNoMetadata, {
        ...noMetadataInfoCfg,
      })
    }
  }, [open, metadataType, enqueueSnackbar, noMetadataInfoCfg])

  if ( !metadataType ) {
    return null
  }

  // finding cfg might not be available as we also allow plain informational metadata (e.g. structure info)
  const findingCfg = findingCfgForType({
    findingType: metadataType,
    findingCfgs: findingCfgs,
  })

  const compliance = mixupFindingsWithRescorings(findings, rescorings)
  const artefactMetadataCount = compliance.length
  let filteredArtefactMetadataCount = 0

  /**
   * Component is not passend from parent, but retrieved locally.
   * Thus, it is mutable and modifying (e.g. sort by categorisation) influences other components.
   *
   * --> work on a deep copy
   */
  const component = JSON.parse(JSON.stringify(cd.component))
  const artefacts = [...component.resources, ...component.sources]

  const sortArtefacts = (artefacts) => {
    if (attributeToSortBy === 'name') {
      if (sortDirection === 'asc') {
        // a -> Z
        return artefacts.sort((left, right) => left.name.localeCompare(right.name))
      } else if (sortDirection === 'desc') {
        // Z -> a
        return artefacts.sort((left, right) => -left.name.localeCompare(right.name))
      }
    } else if (attributeToSortBy === 'categorisation') {
      return artefacts.sort((left, right) => artefactsCategorisationComparator({
        left: left,
        right: right,
        artefactMetadata: compliance,
        metadataType: metadataType,
        positiveListCategorisations: selectedCategorisations,
        findingCfg: findingCfg,
        ascending: (sortDirection === 'asc'),
      }))
    }
  }

  const sortArtefactMetadata = ({
    artefactMetadata,
  }) => {
    if (attributeToSortBy === 'name') {
      if (sortDirection === 'asc') {
        // a -> Z
        return artefactMetadata.sort((left, right) => left.meta.type.localeCompare(right.meta.type))
      } else if (sortDirection === 'desc') {
        // Z -> a
        return artefactMetadata.sort((left, right) => -left.meta.type.localeCompare(right.meta.type))
      }
    } else if (attributeToSortBy === 'categorisation') {
      return artefactMetadata.sort((left, right) => artefactMetadataCategorisationComparator({
        left: left,
        right: right,
        findingCfg: findingCfg,
        ascending: (sortDirection === 'asc'),
      }))
    }
  }
  sortArtefactMetadata.propTypes = {
    artefactMetadata: PropTypes.arrayOf(PropTypes.object).isRequired,
  }

  return (
    <Dialog
      open={open}
      onClose={handleClose}
      maxWidth={false}
      fullWidth
      slotProps={{
        paper: {
          sx: {
            width: '75%',
            height: '95%'
          }
        }
      }}
    >
      <DialogTitle
        sx={{
          bgcolor: 'background.paper',
          border: '1px solid #000',
        }}
      >
        <Stack direction='column' spacing={4}>
          <Grid container sx={{
            alignItems: 'center'
          }}>
            <Grid size={1} />
            <Grid size={10}>
              <Typography
                variant='h6'
                component='h2'
                align='center'
                color='secondary'
              >
                {`${component.name}:${component.version}`}
              </Typography>
            </Grid>
            <Grid size={1} />
          </Grid>
          <Box
            sx={{
              display: 'flex',
              justifyContent: 'center'
            }}>
            <MetadataFilter
              selectedCategorisations={selectedCategorisations}
              setSelectedCategorisations={setSelectedCategorisations}
              categorisations={findingCfg?.categorisations}
              metadataType={metadataType}
              setMetadataType={setMetadataType}
              metadataTypes={metadataTypes}
            />
          </Box>
          <AccordionHeader
            expandAll={expandAll}
            setExpandAll={setExpandAll}
            attributeToSortBy={attributeToSortBy}
            sortDirection={sortDirection}
            setAttributeToSortBy={setAttributeToSortBy}
            setSortDirection={setSortDirection}
            categorisations={findingCfg?.categorisations}
          />
        </Stack>
      </DialogTitle>
      <DialogContent
        sx={{
          bgcolor: 'background.paper',
          border: '1px solid #000',
          boxShadow: 24,
        }}
      >
        <div style={{height: '1em'}}/>
        <Stack direction='column' spacing={1}>
          {
            sortArtefacts(artefacts).map((artefact) => {
              const artefactMetadata = compliance.filter(artefactMetadataFilter({
                artefactName: artefact.name,
                artefactVersion: artefact.version,
                artefactType: artefact.type,
                artefactExtraId: artefact.extraIdentity,
                metadataType: metadataType,
              }))

              const filteredArtefactMetadata = artefactMetadata.filter(artefactMetadataCategorisationFilter({
                positiveList: selectedCategorisations,
                findingCfg: findingCfg,
              }))

              filteredArtefactMetadataCount += filteredArtefactMetadata.length

              if (filteredArtefactMetadata.length === 0) return null

              return <MetadataViewerAccordion
                key={generateArtefactID(artefact)}
                artefact={artefact}
                artefactMetadata={sortArtefactMetadata({
                  artefactMetadata: filteredArtefactMetadata,
                })}
                findingCfg={findingCfg}
                expandAll={expandAll}
                showTenant={severalTenants(compliance)}
              />
            })
          }
        </Stack>
      </DialogContent>
      <DialogActions
        sx={{
          bgcolor: 'background.paper',
          border: '1px solid #000',
        }}
      >
        <Grid container sx={{
          alignItems: 'center',
          flexGrow: 1
        }}>
          <Grid size={3}>
            <Box
              sx={{
                display: 'flex',
                justifyContent: 'left'
              }}>
              <Typography
                variant='body1'
                color='secondary'
              >
                {`${filteredArtefactMetadataCount}/${artefactMetadataCount} records are shown.`}
              </Typography>
            </Box>
          </Grid>
          <Grid size={8} />
          <Grid size={1}>
            <Box
              sx={{
                display: 'flex',
                justifyContent: 'right'
              }}>
              <Button sx={{height: '100%', width: '100%'}} onClick={handleClose} color='secondary'>
                  Close
              </Button>
            </Box>
          </Grid>
        </Grid>
      </DialogActions>
    </Dialog>
  )
}
MetadataViewerPopover.displayName = 'MetadataViewerPopover'
MetadataViewerPopover.propTypes = {
  popoverProps: PropTypes.object.isRequired,
  handleClose: PropTypes.func.isRequired,
}


export {
  artefactMetadataTypes,
  datasources,
  knownLabelNames,
  MetadataViewerPopover,
  CategorisationIndicator,
}
