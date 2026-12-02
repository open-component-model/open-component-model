import React from 'react'

import {
  Alert,
  Autocomplete,
  Box,
  Button,
  capitalize,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
  Fab,
  FormControl,
  Grid,
  IconButton,
  InputLabel,
  List,
  ListItem,
  ListItemButton,
  ListItemText,
  MenuItem,
  Paper,
  Popover,
  Select,
  Skeleton,
  Stack,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material'
import CheckCircleOutlineIcon from '@mui/icons-material/CheckCircleOutlined'
import WarningAmberIcon from '@mui/icons-material/WarningAmber'
import LandscapeIcon from '@mui/icons-material/Landscape'
import TrendingFlatIcon from '@mui/icons-material/TrendingFlat'
import AddIcon from '@mui/icons-material/Add'
import DeleteIcon from '@mui/icons-material/Delete'
import EditIcon from '@mui/icons-material/Edit'
import EditOffIcon from '@mui/icons-material/EditOff'
import HomeIcon from '@mui/icons-material/Home'
import LaunchIcon from '@mui/icons-material/Launch'
import MoreVertIcon from '@mui/icons-material/MoreVert'
import { styled, useTheme } from '@mui/material/styles'

import { DndContext, PointerSensor, closestCenter, useSensor, useSensors } from '@dnd-kit/core'
import { SortableContext, verticalListSortingStrategy } from '@dnd-kit/sortable'
import PropTypes from 'prop-types'

import {
  useFetchUpgradePRs,
  useFetchSpecialComponentCurrentDependencies,
  useFetchComponentDescriptor,
  useFetchBom,
  useFetchComplianceSummary,
} from './fetch'
import { FeatureRegistrationContext } from './App'
import {
  componentPathQuery,
  getMergedSpecialComponents,
  shortenComponentName,
  urlsFromOcmRepositoryCfgsFeature,
} from './util'
import { ComponentChip } from './component/bom'
import { PersistentDrawerLeft } from './layout'
import { SprintInfo } from './util/sprint'
import {
  features,
  FEATURES_CFG_KEY,
  fetchBomPopulate,
  OCM_REPO_AUTO_OPTION,
  PROFILE_KEY,
  pullRequestsStates,
  tabConfig,
} from './consts'
import FeatureDependent from './util/featureDependent'
import ErrorBoundary from './util/errorBoundary'
import { VersionOverview, evaluateVersionMatch } from './util/versionOverview'
import { TrackedComponentsOverview } from './util/trackedComponentsOverview'
import { registerCallbackHandler } from './feature'


export const LandingPage = () => {
  return <PersistentDrawerLeft
    open={true}
    specialComponentId={null}
    browserLocalOnly={null}
  >
    <Stack
      direction='column'
      spacing={5}
    >
      <Typography variant='h4'>Component Overview</Typography>
      <SpecialComponents/>
      <TrackedComponentsOverview/>
    </Stack>
  </PersistentDrawerLeft>
}


const SpecialComponent = ({
  component,
  specialComponentsFeature,
  findingCfgs,
}) => {
  const [isEditMode, setIsEditMode] = React.useState(false)

  const [componentDependencies, state] = useFetchBom({
    componentName: component.name,
    componentVersion: component.version,
    ocmRepo: component.ocmRepo,
    populate: fetchBomPopulate.COMPONENT_REFS,
  })

  const toggleEditMode = () => {
    if (isEditMode) specialComponentsFeature.triggerRerender()
    setIsEditMode(!isEditMode)
  }

  return (
    <Grid sx={{ width: 500 }}>
      <Paper
        sx={{
          padding: 1,
          textAlign: 'center',
        }}
      >
        <ComponentBody
          component={component}
          componentDependenciesFetchDetails={{
            componentDependencies: componentDependencies,
            isComponentDependenciesLoading: state.isLoading,
            isComponentDependenciesError: state.error,
          }}
          specialComponentsFeature={specialComponentsFeature}
          isEditMode={isEditMode}
          toggleEditMode={toggleEditMode}
        />
        <div style={{ padding: '0.3em' }} />
        <DefaultFooter
          component={component}
          findingCfgs={findingCfgs}
        />
      </Paper>
    </Grid>
  )
}
SpecialComponent.displayName = 'SpecialComponent'
SpecialComponent.propTypes = {
  component: PropTypes.object.isRequired,
  specialComponentsFeature: PropTypes.object.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}

const editDepOfCompActions = {
  ADD: 'add',
  REMOVE: 'remove',
  REORDER: 'reorder',
}
Object.freeze(editDepOfCompActions)

const editDepOfComp = (depName, component, actionObject) => {
  const addDep = (dependencies) => {
    const maxPosition = Math.max(...dependencies.filter((d) => d.disabled === false).map((d) => d.position !== undefined ? d.position : -1))

    return [
      ...dependencies.filter((d) => d.name !== depName),
      {
        name: depName,
        disabled: false,
        position: maxPosition >= 0 ? maxPosition + 1 : 0,
      }
    ]
  }
  const removeDep = (dependencies) => {
    const oldPosition = dependencies.find((d) => d.name === depName).position

    return [
      ...dependencies.filter((d) => d.name !== depName),
      {
        name: depName,
        disabled: true,
      }
    ].map((d) => {
      if (!d.disabled && d.position > oldPosition) d.position -= 1
      return d
    })
  }
  const reorderDep = (dependencies, fromIndex, toIndex) => {
    return dependencies.map((d) => {
      if (d.disabled) return d

      if (d.name === depName) d.position = toIndex
      else if (d.position > fromIndex && d.position <= toIndex) d.position -= 1
      else if (d.position < fromIndex && d.position >= toIndex)  d.position += 1
      return d
    })
  }
  const updateDeps = (dependencies) => {
    if (actionObject.action === editDepOfCompActions.ADD) {
      return addDep(dependencies)
    } else if (actionObject.action === editDepOfCompActions.REMOVE) {
      return removeDep(dependencies)
    } else if (actionObject.action === editDepOfCompActions.REORDER) {
      return reorderDep(dependencies, actionObject.fromIndex, actionObject.toIndex)
    } else {
      return dependencies
    }
  }

  const featuresCfg = JSON.parse(localStorage.getItem(FEATURES_CFG_KEY)) ?? {}
  const components = component.browserLocalOnly ? (featuresCfg.userComponents ?? []) : (featuresCfg.specialComponents ?? [])

  const cfg = components.find((comp) => comp.id.toString() === component.id)
  const dependencies = cfg?.dependencies ?? []

  const modifiedComponents = [
    ...components.filter((comp) => comp.id.toString() !== component.id),
    {
      ...cfg,
      id: component.id,
      dependencies: updateDeps(dependencies),
    },
  ]

  if (component.browserLocalOnly) {
    featuresCfg.userComponents = modifiedComponents
  } else {
    featuresCfg.specialComponents = modifiedComponents
  }

  localStorage.setItem(FEATURES_CFG_KEY, JSON.stringify(featuresCfg))
}

const SpecialComponents = () => {
  const theme = useTheme()
  const featureRegistrationContext = React.useContext(FeatureRegistrationContext)
  const [specialComponentsFeature, setSpecialComponentsFeature] = React.useState()
  const [ocmRepositoryCfgsFeature, setOcmRepositoryCfgsFeature] = React.useState()
  const [findingCfgsFeature, setFindingCfgsFeature] = React.useState()
  const [dialogOpen, setDialogOpen] = React.useState(false)

  React.useEffect(() => {
    return registerCallbackHandler({
      featureRegistrationContext: featureRegistrationContext,
      featureName: features.OCM_REPOSITORY_CFGS,
      callback: ({feature}) => setOcmRepositoryCfgsFeature(feature),
    })
  }, [featureRegistrationContext])

  React.useEffect(() => {
    return registerCallbackHandler({
      featureRegistrationContext: featureRegistrationContext,
      featureName: features.SPECIAL_COMPONENTS,
      callback: ({feature}) => setSpecialComponentsFeature(feature),
    })
  }, [featureRegistrationContext])

  React.useEffect(() => {
    return registerCallbackHandler({
      featureRegistrationContext: featureRegistrationContext,
      featureName: features.FINDING_CONFIGURATIONS,
      callback: ({feature}) => setFindingCfgsFeature(feature),
    })
  }, [featureRegistrationContext])

  // activation constraint: only start dragging after the pointer moved a few pixels,
  // so plain clicks on interactive elements inside sortable rows (e.g. the
  // remove-dependency button) still work
  const sensors = useSensors(
    useSensor(PointerSensor, {
      activationConstraint: {
        distance: 5,
      },
    })
  )

  if (!specialComponentsFeature?.isAvailable || !ocmRepositoryCfgsFeature?.isAvailable) return null

  const findingCfgs = findingCfgsFeature?.isAvailable ? findingCfgsFeature.finding_cfgs : []

  const handleOpenNewSpecialComponent = () => {
    setDialogOpen(true)
  }
  const handleCloseNewSpecialComponent = () => {
    setDialogOpen(false)
  }

  const mergedSpecialComponents = getMergedSpecialComponents(specialComponentsFeature)
  const specialComponentsByType = mergedSpecialComponents.reduce((group, element) => {
    return {
      ...group,
      [element.type]: group[element.type]
        ? [...group[element.type], element]
        : [element],
    }
  }, {})

  const handleDragEnd = ({ active, over }) => {
    if (!over || active.id === over.id) return
    const [depName, specialComponentId, browserLocalOnly] = active.id.split('|')

    const componentIdentity = (comp) => {
      return JSON.stringify({
        id: comp.id,
        browserLocalOnly: String(comp.browserLocalOnly),
      })
    }

    const localComp = {
      id: specialComponentId,
      browserLocalOnly: browserLocalOnly,
    }

    const component = mergedSpecialComponents.find((comp) => {
      return componentIdentity(comp) === componentIdentity(localComp)
    })

    const deps = [...(component.dependencies ?? [])].filter((d) => !d.disabled).sort((a, b) => a.position - b.position)
    const fromIndex = deps.findIndex((d) => d.name === depName)
    const toIndex = deps.findIndex((d) => d.name === over.id.split('|')[0])

    editDepOfComp(depName, component, { action: editDepOfCompActions.REORDER, fromIndex, toIndex })
    specialComponentsFeature.triggerRerender()
  }

  const specialComponentTypes = Object.keys(specialComponentsByType)

  return <>
    <DndContext onDragEnd={handleDragEnd} collisionDetection={closestCenter} sensors={sensors}>
      <Stack
        direction='column'
        spacing={2}
      >
        {
          Object.entries(specialComponentsByType).map(([type, components]) => {
            return <Box key={type}>
              <Typography>{type}</Typography>
              <Grid container spacing={2}>
                {
                  components.map((component) => {
                    return <SpecialComponent
                      key={`${component.id}-${component.browserLocalOnly}`}
                      component={component}
                      specialComponentsFeature={specialComponentsFeature}
                      findingCfgs={findingCfgs}
                    />
                  })
                }
              </Grid>
            </Box>
          } )
        }
      </Stack>
    </DndContext>
    <Fab
      style={{
        backgroundColor: theme.odg.light,
        color: 'white',
        position: 'fixed',
        bottom: '1.5rem',
        right: '1.5rem',
      }}
      onClick={handleOpenNewSpecialComponent}
    >
      <AddIcon/>
    </Fab>
    {
      dialogOpen && <SpecialComponentDialog
        handleClose={handleCloseNewSpecialComponent}
        specialComponentsFeature={specialComponentsFeature}
        ocmRepositoryCfgsFeature={ocmRepositoryCfgsFeature}
        specialComponentTypes={specialComponentTypes}
      />
    }
  </>
}
SpecialComponents.displayName = 'SpecialComponents'

const SpecialComponentDialog = ({
  handleClose,
  specialComponentsFeature,
  ocmRepositoryCfgsFeature,
  specialComponentTypes,
}) => {
  const theme = useTheme()
  const [dialogError, setDialogError] = React.useState()

  const [componentName, setComponentName] = React.useState()
  const [displayName, setDisplayName] = React.useState()
  const [type, setType] = React.useState(specialComponentTypes[0])
  const [ocmRepo, setOcmRepo] = React.useState(OCM_REPO_AUTO_OPTION)
  const [icon, setIcon] = React.useState('')

  const add = () => {
    if (!componentName) {
      setDialogError('Please specify a component name')
      return
    }
    if (!displayName) {
      setDialogError('Please specify a display name')
      return
    }
    if (!type) {
      setDialogError('Please specify a component type')
      return
    }

    const featuresCfg = JSON.parse(localStorage.getItem(FEATURES_CFG_KEY)) ?? {}

    const id = featuresCfg.nextUserComponentId ? featuresCfg.nextUserComponentId : 0
    featuresCfg.nextUserComponentId = id + 1

    const specialComponent = {
      id: id.toString(),
      name: componentName,
      displayName: displayName,
      type: type,
      version: 'greatest',
      ocmRepo: ocmRepo,
      ...(icon !== '' && {icon: icon}),
      browserLocalOnly: true,
    }

    featuresCfg.userComponents = [
      ...(featuresCfg.userComponents ?? []),
      specialComponent,
    ]

    localStorage.setItem(FEATURES_CFG_KEY, JSON.stringify(featuresCfg))

    specialComponentsFeature.triggerRerender()

    handleClose()
  }

  return (
    <Dialog open={true} onClose={handleClose}>
      <DialogTitle>Add Component to Overview</DialogTitle>
      <DialogContent>
        <DialogContentText>
          To add a component, please enter its component name and the preferred
          displayed name. Also, specify the type which is used to group multiple
          components as well as the OCM repository.
        </DialogContentText>
        <Stack spacing={1} sx={{ mt: 2 }}>
          {dialogError && <Alert severity='error'>{dialogError}</Alert>}
          <TextField
            autoFocus
            placeholder='e.g. github.com/gardener/gardener'
            margin='dense'
            label='Name'
            fullWidth
            variant='standard'
            onChange={(e) => {
              setComponentName(e.target.value)
            }}
          />
          <TextField
            margin='dense'
            label='Display Name'
            fullWidth
            variant='standard'
            onChange={(e) => {
              setDisplayName(e.target.value)
            }}
            slotProps={{
              htmlInput: { maxLength: 30 }
            }}
          />
          <Autocomplete
            value={type}
            freeSolo
            disableClearable
            options={specialComponentTypes}
            onInputChange={(e, newValue) => {
              setType(newValue)
            }}
            renderInput={(params) => {
              return (
                <TextField
                  {...params}
                  variant='standard'
                  label='Type'
                  slotProps={{
                    ...params.slotProps,

                    input: {
                      ...params.slotProps.input,
                    },

                    htmlInput: {
                      ...params.slotProps.htmlInput,
                      maxLength: 20,
                    }
                  }} />
              )
            }}
          />
          <Autocomplete
            value={ocmRepo}
            freeSolo
            disableClearable
            options={urlsFromOcmRepositoryCfgsFeature(ocmRepositoryCfgsFeature)}
            onInputChange={(e, newValue) => {
              setOcmRepo(newValue)
            }}
            renderInput={(params) => {
              return (
                <TextField
                  {...params}
                  variant='standard'
                  label='OCM Repository'
                  slotProps={{
                    ...params.slotProps,

                    input: {
                      ...params.slotProps.input,
                    }
                  }}
                />
              )
            }}
          />
          <FormControl style={{marginTop: '1rem'}}>
            <InputLabel id='new-special-component-icon-label'>Icon</InputLabel>
            <Select
              labelId='new-special-component-icon-label'
              value={icon}
              label='Icon'
              onChange={(e) => setIcon(e.target.value)}
            >
              <MenuItem value={''}>None</MenuItem>
              <MenuItem value={'home'}><HomeIcon style={{color: theme.bomButton.color}}/></MenuItem>
              <MenuItem value={'landscape'}><LandscapeIcon style={{color: theme.bomButton.color}}/></MenuItem>
            </Select>
          </FormControl>
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button color='inherit' onClick={handleClose}>
          Cancel
        </Button>
        <Button color='inherit' onClick={add}>
          Ok
        </Button>
      </DialogActions>
    </Dialog>
  )
}
SpecialComponentDialog.displayName = 'SpecialComponentDialog'
SpecialComponentDialog.propTypes = {
  handleClose: PropTypes.func.isRequired,
  specialComponentsFeature: PropTypes.object.isRequired,
  ocmRepositoryCfgsFeature: PropTypes.object.isRequired,
  specialComponentTypes: PropTypes.array.isRequired,
}

const ComponentBody = ({
  component,
  componentDependenciesFetchDetails,
  specialComponentsFeature,
  isEditMode,
  toggleEditMode,
}) => {
  const theme = useTheme()
  const [addDepDialogOpen, setAddDepDialogOpen] = React.useState(false)
  const [specialComponentStatus, specialComponentStatusState] = useFetchSpecialComponentCurrentDependencies({
    id: component.id,
  })

  const componentUrl = `#${componentPathQuery({
    name: component.name,
    version: component.version,
    view: 'bom',
    ocmRepo: component.ocmRepo,
    specialComponentId: component.id,
    specialComponentBrowserLocalOnly: component.browserLocalOnly,
  })}`

  // component derived from specialComponents has version 'greatest', therefore retrieve again
  const [cd, state] = useFetchComponentDescriptor({
    componentName: component.name,
    componentVersion: component.version,
    ocmRepo: component.ocmRepo,
  })
  const { componentDependencies, isComponentDependenciesLoading, isComponentDependenciesError } = componentDependenciesFetchDetails

  if (specialComponentStatusState.isLoading || state.isLoading || isComponentDependenciesLoading) {
    return <div>
      <ComponentHeader
        component={component}
        specialComponentsFeature={specialComponentsFeature}
        isEditMode={isEditMode}
        toggleEditMode={toggleEditMode}
        isLoading
        componentUrl={componentUrl}
      />
      <a
        style={{ textDecoration: 'none', color: 'inherit' }}
        {...(isEditMode ? {} : { href: componentUrl })}
      >
        <VersionOverview isLoading />
      </a>
    </div>
  }
  if (specialComponentStatusState.error || state.error || isComponentDependenciesError) {
    return <ComponentHeader
      component={component}
      specialComponentsFeature={specialComponentsFeature}
      isEditMode={isEditMode}
      toggleEditMode={toggleEditMode}
      isError
      componentUrl={componentUrl}
    />
  }

  const dependencies = [...new Set(componentDependencies.componentDependencies.map((dep) => dep.name))].map((depName, idx) => {
    const userCfgDep = component.dependencies?.find((d) => d.name === depName)
    const remoteDep = !component.browserLocalOnly && specialComponentStatus.componentDependencies?.find((d) => d.name === depName)

    // Init position property of displayed deps (only applies for the first run)
    if (!userCfgDep?.disabled && // Dep is not manually disabled
      userCfgDep?.position === undefined && // Dep has no position specified yet
      (remoteDep || component.name === depName || userCfgDep?.disabled === false)) { // Remote deps, the component itself and manually added deps should be displayed by default
      editDepOfComp(depName, component, { action: editDepOfCompActions.ADD })
      specialComponentsFeature.triggerRerender()
    }

    if (component.name === depName) {
      return {
        name: component.name,
        displayName: component.displayName,
        localVersions: [cd.component.version],
        remoteVersion: !component.browserLocalOnly ? specialComponentStatus.version : null,
        disabled: userCfgDep ? userCfgDep.disabled : false,
        position: userCfgDep ? userCfgDep.position : idx,
      }
    }

    const localVersions = componentDependencies.componentDependencies.filter((d) => d.name === depName).map((d) => d.version)
    return {
      name: depName,
      displayName: remoteDep?.displayName ? remoteDep.displayName : capitalize(shortenComponentName(depName)),
      localVersions: localVersions,
      remoteVersion: remoteDep?.version,
      disabled: userCfgDep ? userCfgDep.disabled : !remoteDep, // if it is a remote dep defaults to enabled, otherwise disabled
      position: userCfgDep ? userCfgDep.position : idx,
    }
  })

  const versionsMatch = !component.browserLocalOnly && specialComponentStatus.componentDependencies
    ? evaluateVersionMatch(dependencies.filter((dep) => dep.name !== component.name))
    : undefined

  const handleAddDep = (e) => {
    e.preventDefault()
    setAddDepDialogOpen(true)
  }
  const handleAddDepDialogClose = () => {
    setAddDepDialogOpen(false)
  }

  const disabledDependencyNames = dependencies
    .filter((dep) => dep.disabled)
    .map((dep) => dep.name)
    .sort((a, b) => a.localeCompare(b))

  return (
    <>
      <ComponentHeader
        component={component}
        releaseSucceeded={versionsMatch}
        specialComponentsFeature={specialComponentsFeature}
        isEditMode={isEditMode}
        toggleEditMode={toggleEditMode}
        componentUrl={componentUrl}
      />
      <a
        style={{ textDecoration: 'none', color: 'inherit' }}
        {...(isEditMode ? {} : { href: componentUrl })}
      >
        {
          (isEditMode || dependencies.some((dep) => !dep.disabled)) && <DependentComponentBox sx={{
            borderRadius: '0.5rem',
            padding: '0.5rem',
            marginTop: '0.5rem',
            marginBottom: '0.5rem',
          }}>
            <SortableContext
              items={dependencies.filter((dep) => !dep.disabled).sort((a, b) => a.position - b.position).map((dep) => `${dep.name}|${component.id}|${component.browserLocalOnly}`)}
              strategy={verticalListSortingStrategy}
            >
              <Stack direction='column'>
                <VersionOverview
                  component={component}
                  dependencies={dependencies.filter((dep) => !dep.disabled)}
                  removeDepFromComp={(depName, component) => editDepOfComp(depName, component, { action: editDepOfCompActions.REMOVE })}
                  specialComponentsFeature={specialComponentsFeature}
                  isEditMode={isEditMode}
                />
                {
                  isEditMode && disabledDependencyNames.length > 0 && <Grid container columns={11} spacing={1} sx={{py: 0}}>
                    <Grid size={5} />
                    <Grid size={1}>
                      <IconButton onClick={handleAddDep}>
                        <AddIcon style={{color: theme.bomButton.color}}/>
                      </IconButton>
                    </Grid>
                    <Grid size={5} />
                  </Grid>
                }
              </Stack>
            </SortableContext>
          </DependentComponentBox>
        }
      </a>
      {
        addDepDialogOpen && <AddDependencyDialog
          handleClose={handleAddDepDialogClose}
          component={component}
          dependencies={dependencies.filter((dep) => dep.disabled).sort((a, b) => {
            // Show dep for component itself always as first elem
            if (a.name === component.name) return -1
            if (b.name === component.name) return 1
            // Show deps with remote versions always before deps without remote versions
            if (a.remoteVersion && !b.remoteVersion) return -1
            if (b.remoteVersion && !a.remoteVersion) return 1
            // Otherwise order by dep name
            return a.displayName.localeCompare(b.displayName)
          }).map((dep) => dep.name)}
          specialComponentsFeature={specialComponentsFeature}
        />
      }
    </>
  )
}
ComponentBody.displayName = 'ComponentBody'
ComponentBody.propTypes = {
  component: PropTypes.object.isRequired,
  componentDependenciesFetchDetails: PropTypes.object.isRequired,
  specialComponentsFeature: PropTypes.object.isRequired,
  isEditMode: PropTypes.bool.isRequired,
  toggleEditMode: PropTypes.func.isRequired,
}

const AddDependencyDialog = ({
  handleClose,
  component,
  dependencies,
  specialComponentsFeature,
}) => {
  const handleAddDep = (depName) => {
    editDepOfComp(depName, component, { action: editDepOfCompActions.ADD })
    specialComponentsFeature.triggerRerender()
    handleClose()
  }

  return <Dialog open={true} onClose={handleClose}>
    <DialogTitle>Add Dependency to Component Overview</DialogTitle>
    <DialogContent>
      <DialogContentText>
        To add a dependency, please click its name.
      </DialogContentText>
      <Stack spacing={1} sx={{ mt: 2 }}>
        {
          dependencies.map((depName) => {
            return <Button
              key={`dep-${depName}`}
              color='secondary'
              style={{textTransform: 'none', justifyContent: 'flex-start'}}
              onClick={() => handleAddDep(depName)}
            >
              {depName}
            </Button>
          })
        }
      </Stack>
    </DialogContent>
    <DialogActions>
      <Button color='inherit' onClick={handleClose}>
        Cancel
      </Button>
    </DialogActions>
  </Dialog>
}
AddDependencyDialog.displayName = 'AddDependencyDialog'
AddDependencyDialog.propTypes = {
  handleClose: PropTypes.func.isRequired,
  component: PropTypes.object.isRequired,
  dependencies: PropTypes.array.isRequired,
  specialComponentsFeature: PropTypes.object.isRequired,
}

const ReleaseSucceededIcon = ({ releaseSucceeded }) => {
  if (releaseSucceeded === undefined) {
    // Just a placeholder to ensure the layout has the same size
    return <CheckCircleOutlineIcon style={{visibility: 'hidden'}}/>
  }
  if (releaseSucceeded) return <Tooltip
    title='Release Succeeded'
  >
    <CheckCircleOutlineIcon color='success' fontSize='medium' />
  </Tooltip>
  return <Tooltip
    title='Release Pending'
  >
    <WarningAmberIcon color='warning' fontSize='medium' />
  </Tooltip>
}
ReleaseSucceededIcon.displayName = 'ReleaseSucceededIcon'
ReleaseSucceededIcon.propTypes = {
  releaseSucceeded: PropTypes.bool,
}

const ComponentHeader = ({
  component,
  releaseSucceeded,
  specialComponentsFeature,
  isEditMode,
  toggleEditMode,
  isLoading,
  isError,
  componentUrl,
}) => {
  const theme = useTheme()
  const [optionsAnchorElement, setOptionsAnchorElement] =  React.useState(null)
  const [deleteDialogOpen, setDeleteDialogOpen] = React.useState(false)

  const handleOpenOptions = (e) => {
    e.preventDefault()
    setOptionsAnchorElement(e.currentTarget)
  }
  const handleCloseOptions = () => {
    setOptionsAnchorElement(null)
  }

  const handleClickEditMode = () => {
    handleCloseOptions()
    toggleEditMode()
  }

  const handleCancelEdit = (e) => {
    e.preventDefault()
    toggleEditMode()
  }

  const handleDeleteDialogOpen = () => {
    handleCloseOptions()
    setDeleteDialogOpen(true)
  }
  const handleDeleteDialogClose = () => {
    setDeleteDialogOpen(false)
  }

  const handleChangeDisplayName = (e) => {
    const featuresCfg = JSON.parse(localStorage.getItem(FEATURES_CFG_KEY)) ?? {}
    const components = component.browserLocalOnly ? (featuresCfg.userComponents ?? []) : (featuresCfg.specialComponents ?? [])

    let cfg = components.find((comp) => comp.id.toString() === component.id)

    if (cfg) {
      cfg.displayName = e.target.value
    } else {
      cfg = {
        id: component.id,
        displayName: e.target.value,
      }
    }

    if (component.browserLocalOnly) {
      featuresCfg.userComponents = [
        ...components.filter((comp) => comp.id.toString() !== component.id),
        cfg,
      ]
    } else {
      featuresCfg.specialComponents = [
        ...components.filter((comp) => comp.id.toString() !== component.id),
        cfg,
      ]
    }
    localStorage.setItem(FEATURES_CFG_KEY, JSON.stringify(featuresCfg))
  }

  const getSpecialComponentFeature = () => {
    if (!specialComponentsFeature?.isAvailable) return null

    return specialComponentsFeature.specialComponents.find(c => c.id === component.id)
  }

  const specialComponentFeature = getSpecialComponentFeature()

  return (
    <>
      <Grid
        container
        sx={{
          alignItems: 'center',
          marginTop: '0.5rem',
          marginBottom: '0.5rem'
        }}>
        <Grid
          size={2}
          sx={{
            marginLeft: '0.5rem',
            marginRight: '-0.5rem'
          }}>
          {
            isLoading ? <Skeleton /> : <Stack spacing={1} direction='row'>
              <Box
                sx={{
                  display: 'flex',
                  justifyContent: 'center',
                  alignItems: 'center'
                }}>
                <ReleaseSucceededIcon releaseSucceeded={releaseSucceeded} />
              </Box>
              {
                specialComponentFeature?.releasePipelineUrl && <Box
                  sx={{
                    display: 'flex',
                    justifyContent: 'center',
                    alignItems: 'center'
                  }}>
                  <Tooltip
                    title={'Jump to Release Pipeline'}
                  >
                    <IconButton
                      component='a'
                      href={specialComponentFeature.releasePipelineUrl}
                      target='_blank'
                    >
                      <LaunchIcon/>
                    </IconButton>
                  </Tooltip>
                </Box>
              }
            </Stack>
          }
        </Grid>
        <Grid size={8}>
          <a
            style={{ textDecoration: 'none', color: 'inherit' }}
            {...(isEditMode ? {} : { href: componentUrl })}
          >
            <Stack direction='row' spacing={1} sx={{
              justifyContent: 'center'
            }}>
              {
                component.icon === 'landscape' ? <LandscapeIcon/> : (
                  component.icon === 'home' ? <HomeIcon/> : null
                )
              }
              {
                isError ? <Typography variant='caption'>Error fetching Component</Typography> : (isEditMode ? <form onSubmit={(e) => e.preventDefault()}>
                  <input type='text' onClick={(e) => e.preventDefault()} onChange={handleChangeDisplayName} defaultValue={component.displayName} maxLength={30}/>
                </form> : <Typography style={{ fontSize: 'medium', fontWeight: 'bold' }}>
                  {component.displayName}
                </Typography>)
              }
            </Stack>
          </a>
        </Grid>
        <Grid size={2}>
          {
            isEditMode ? <IconButton onClick={handleCancelEdit} size='small'>
              <EditOffIcon style={{color: theme.bomButton.color}}/>
            </IconButton> : <IconButton onClick={handleOpenOptions} size='small'>
              <MoreVertIcon style={{color: theme.bomButton.color}}/>
            </IconButton>
          }
        </Grid>
      </Grid>
      <Popover
        anchorOrigin={{
          vertical: 'bottom',
          horizontal: 'right',
        }}
        transformOrigin={{
          vertical: 'top',
          horizontal: 'right',
        }}
        open={!!optionsAnchorElement}
        anchorEl={optionsAnchorElement}
        onClose={handleCloseOptions}
      >
        <Box sx={{ width: '100%', maxWidth: 360, bgcolor: 'background.paper' }}>
          <List>
            <ListItemButton onClick={handleClickEditMode}>
              <EditIcon/>
              <div style={{ padding: '0.3em' }} />
              <ListItemText primary={'Edit Component'} />
            </ListItemButton>
            {
              component.browserLocalOnly && <ListItem disablePadding>
                <ListItemButton onClick={handleDeleteDialogOpen}>
                  <DeleteIcon/>
                  <div style={{ padding: '0.3em' }} />
                  <ListItemText primary={'Remove Component'} />
                </ListItemButton>
              </ListItem>
            }
          </List>
        </Box>
      </Popover>
      {
        deleteDialogOpen && <DeleteUserComponentDialog
          handleClose={handleDeleteDialogClose}
          component={component}
          specialComponentsFeature={specialComponentsFeature}
        />
      }
    </>
  )
}
ComponentHeader.displayName = 'ComponentHeader'
ComponentHeader.propTypes = {
  component: PropTypes.object,
  releaseSucceeded: PropTypes.bool,
  specialComponentsFeature: PropTypes.object.isRequired,
  isEditMode: PropTypes.bool,
  toggleEditMode: PropTypes.func,
  isLoading: PropTypes.bool,
  isError: PropTypes.bool,
  componentUrl: PropTypes.string,
}

const DeleteUserComponentDialog = ({
  handleClose,
  component,
  specialComponentsFeature,
}) => {
  const submit = () => {
    const featuresCfg = JSON.parse(localStorage.getItem(FEATURES_CFG_KEY))

    featuresCfg.userComponents = [
      ...featuresCfg.userComponents.filter((comp) => comp.id.toString() !== component.id),
    ]
    localStorage.setItem(FEATURES_CFG_KEY, JSON.stringify(featuresCfg))

    specialComponentsFeature.triggerRerender()

    handleClose()
  }

  return <Dialog open={true} onClose={handleClose}>
    <DialogTitle>Remove Component from Overview</DialogTitle>
    <DialogContent>
      <DialogContentText>
        Do you really want to remove this component from your overview page?
        This action cannot be undone.
      </DialogContentText>
    </DialogContent>
    <DialogActions>
      <Button color='inherit' onClick={handleClose}>
        Cancel
      </Button>
      <Button color='inherit' onClick={submit}>
        Ok
      </Button>
    </DialogActions>
  </Dialog>
}
DeleteUserComponentDialog.displayName = 'DeleteUserComponentDialog'
DeleteUserComponentDialog.propTypes = {
  handleClose: PropTypes.func.isRequired,
  component: PropTypes.object.isRequired,
  specialComponentsFeature: PropTypes.object.isRequired,
}

const DependentComponentBox = styled(Box)(({ theme }) => ({
  backgroundColor: theme.dependentComponentOverview.color,
}))

const DefaultFooter = ({
  component,
  findingCfgs,
}) => {
  const featureRegistrationContext = React.useContext(FeatureRegistrationContext)
  const [specialComponentsFeature, setSpecialComponentsFeature] = React.useState()

  React.useEffect(() => {
    return registerCallbackHandler({
      featureRegistrationContext: featureRegistrationContext,
      featureName: features.SPECIAL_COMPONENTS,
      callback: ({feature}) => setSpecialComponentsFeature(feature),
    })
  }, [featureRegistrationContext])

  const now = new Date()

  return (
    <Grid
      container
      spacing={2}
      sx={{
        display: 'flex',
        alignItems: 'center'
      }}>
      <Grid size={5}>
        <FeatureDependent requiredFeatures={[features.SPRINTS]}>
          <ErrorBoundary>
            <SprintInfo
              sprintRules={specialComponentsFeature?.specialComponents.find(c => c.id === component.id)?.sprintRules}
              date={now}
            />
          </ErrorBoundary>
        </FeatureDependent>
      </Grid>
      <Grid size={2}>
        <FeatureDependent requiredFeatures={[features.DELIVERY_DB]}>
          {
            findingCfgs.length > 0 && <ComponentCompliance
              component={component}
              findingCfgs={findingCfgs}
            />
          }
        </FeatureDependent>
      </Grid>
      <Grid size={5}>
        <FeatureDependent requiredFeatures={[features.UPGRADE_PRS]}>
          <PullRequestsOverview
            component={component}
          />
        </FeatureDependent>
      </Grid>
    </Grid>
  )
}
DefaultFooter.displayName = 'DefaultFooter'
DefaultFooter.propTypes = {
  component: PropTypes.object.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}

const PullRequestsOverview = ({
  component,
}) => {
  const [prs, state] = useFetchUpgradePRs({
    componentName: component.name,
    state: pullRequestsStates.OPEN,
  })

  if (state.isLoading) {
    return <Skeleton />
  }
  if (state.error) {
    return <Typography variant='caption'> error while fetching useFetchUpgradePRs</Typography>
  }
  if (prs.length === 0) {
    return <Button
      disabled
      style={{ textTransform: 'none' }}
      variant='outlined'
      fullWidth
      color='success'
    >
      PRs(0)
    </Button>
  }

  return (
    <Tooltip
      title={
        <List>
          {prs.map((pr) => {
            return <PullRequestReference
              key={pr.pr.title}
              pr={pr}
            />
          })}
        </List>
      }
    >
      <Box
        sx={{
          display: 'flex',
          alignItems: 'right',
          justifyContent: 'center'
        }}>
        <Button
          style={{ textDecoration: 'none', textTransform: 'none' }}
          variant='outlined'
          fullWidth
          color='success'
          href={`#${componentPathQuery({
            name: component.name,
            version: component.version,
            view: tabConfig.COMPONENT_DIFF.id,
            ocmRepo: component.ocmRepo,
            specialComponentId: component.id,
            specialComponentBrowserLocalOnly: component.browserLocalOnly,
          })}`}>
          {`PRs(${prs.length})`}
        </Button>
      </Box>
    </Tooltip>
  )
}
PullRequestsOverview.displayName = 'PullRequestsOverview'
PullRequestsOverview.propTypes = {
  component: PropTypes.object.isRequired,
}

const PullRequestReference = ({ pr }) => {
  return (
    <ListItem disablePadding>
      <ListItemButton href={pr.pr.html_url}>
        <Grid container columns={10} rowSpacing={{ md: 0 }} columnSpacing={{ md: 1 }} style={{ alignItems: 'center' }}>
          <Grid size={4}>
            {pr.from.version}
          </Grid>
          <Grid size={2}>
            <TrendingFlatIcon fontSize='small' style={{ float: 'center', verticalAlign: 'middle' }} />
          </Grid>
          <Grid style={{ float: 'right' }} size={4}>
            {pr.to.version}
          </Grid>
        </Grid>
      </ListItemButton>
    </ListItem>
  )
}
PullRequestReference.displayName = 'PullRequestReference'
PullRequestReference.propTypes = {
  pr: PropTypes.object.isRequired,
}


const ComponentCompliance = ({
  component,
  findingCfgs,
}) => {
  const [profile, setProfile] = React.useState(localStorage.getItem(PROFILE_KEY))
  addEventListener('profile', () => setProfile(localStorage.getItem(PROFILE_KEY)))

  const [complianceSummary, state] = useFetchComplianceSummary({
    componentName: component.name,
    componentVersion: component.version,
    ocmRepo: component.ocmRepo,
    profile: profile,
  })

  const worstEntries = complianceSummary ? Object.values(complianceSummary.complianceSummary.reduce((summariesByType, summary) => {
    summary.entries.forEach((entry) => {
      if (summariesByType[entry.type] && summariesByType[entry.type].value >= entry.value) return

      summariesByType = {
        ...summariesByType,
        [entry.type]: entry,
      }
    })
    return summariesByType
  }, {})) : []

  const componentSummary = {
    complianceSummary: [{
      componentId: {
        name: component.name,
        version: component.version,
      },
      entries: worstEntries,
    }],
  }

  return <ComponentChip
    component={component}
    complianceSummaryFetchDetails={{
      complianceSummary: componentSummary,
      isSummaryLoading: state.isLoading,
      isSummaryError: state.error,
    }}
    findingCfgs={findingCfgs}
  />
}
ComponentCompliance.displayName = 'ComponentCompliance'
ComponentCompliance.propTypes = {
  component: PropTypes.object.isRequired,
  findingCfgs: PropTypes.arrayOf(PropTypes.object).isRequired,
}
