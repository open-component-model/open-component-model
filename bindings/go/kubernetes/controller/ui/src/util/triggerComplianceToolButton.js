import React from 'react'

import {
  Avatar,
  ListItemAvatar,
  ListItemButton,
  ListItemText,
} from '@mui/material'
import PublishedWithChangesIcon from '@mui/icons-material/PublishedWithChanges'
import TroubleshootIcon from '@mui/icons-material/Troubleshoot'

import PropTypes from 'prop-types'
import { useSnackbar } from 'notistack'

import { errorSnackbarProps } from '../consts'
import {
  routes,
  scanTasks,
  toApiV2Resource,
} from '../api'
import { useFetchAuthUser } from '../fetch'
import {
  camelCaseToDisplayText,
  hasUserAccess,
} from '../util'
import { retryHint } from '../serviceError'
import {
  scheduledMessage,
  triggerLabel,
} from '../scanTrigger'


export const triggerComplianceTool = ({
  service,
  ocmNodes,
  enqueueSnackbar,
  priority,
  setIsLoading,
  content,
}) => {
  const fetchBacklogItems = async ({artefacts}) => {
    const artefactPhrase = artefacts.length === 1 ?
      `${artefacts[0].artefact.artefact_name}:${artefacts[0].artefact.artefact_version}` :
      `${ocmNodes.length} artefacts`
    if (setIsLoading) {
      setIsLoading(true)
    }
    try {
      await scanTasks.trigger({
        resources: artefacts.map((artefact) => toApiV2Resource(artefact)),
        scanners: [service],
        priority: (priority ? priority : 'Critical').toLowerCase(),
        content: content,
      })
    } catch(error) {
      if (error.status === 409) {
        // nothing changes by trying again
        enqueueSnackbar(
          'This resource is not covered by a scan policy',
          {
            ...errorSnackbarProps,
            details: error.toString(),
          },
        )
      } else if (error.status === 400) {
        // the request is refused as it is (the artefact is a usage of several tenants and they
        // are not the same content, the scanner is not configured, ...): the service says why,
        // and nothing changes by trying again
        enqueueSnackbar(
          error.serviceMessage ?? `Could not schedule ${artefactPhrase} for ${camelCaseToDisplayText(service).toLowerCase()}`,
          {
            ...errorSnackbarProps,
            details: error.toString(),
          },
        )
      } else if (error.status === 429) {
        enqueueSnackbar(
          `${error.serviceMessage ?? 'The service is busy'}, ${retryHint(error.retryAfter)}`,
          {
            ...errorSnackbarProps,
            details: error.toString(),
            onRetry: () => fetchBacklogItems({artefacts}),
          },
        )
      } else {
        enqueueSnackbar(
          `Could not schedule ${artefactPhrase} for ${camelCaseToDisplayText(service).toLowerCase()}`,
          {
            ...errorSnackbarProps,
            details: error.toString(),
            onRetry: () => fetchBacklogItems({artefacts}),
          },
        )
      }
      if (setIsLoading) {
        setIsLoading(false)
      }
      return false
    }

    enqueueSnackbar(
      scheduledMessage({
        artefacts: artefactPhrase,
        scanner: camelCaseToDisplayText(service),
        content: content,
      }),
      {
        variant: 'success',
        anchorOrigin: {
          vertical: 'bottom',
          horizontal: 'right',
        },
        autoHideDuration: 6000,
      },
    )
    if (setIsLoading) {
      setIsLoading(false)
    }
    return true
  }

  // the usage a node stands for is named by its tenant; a node of the component descriptor
  // alone names none and stands for the usage of every tenant (see `toApiV2Resource`)
  const artefacts = ocmNodes.map((ocmNode) => {
    return {
      ...(ocmNode.tenant !== null && {tenant: ocmNode.tenant}),
      component_name: ocmNode.component.name,
      component_version: ocmNode.component.version,
      artefact_kind: ocmNode.artefactKind,
      artefact: {
        artefact_name: ocmNode.artefact.name,
        artefact_version: ocmNode.artefact.version,
        artefact_type: ocmNode.artefact.type,
        artefact_extra_id: ocmNode.artefact.extraIdentity,
      },
    }
  })

  return fetchBacklogItems({artefacts})
}
triggerComplianceTool.propTypes = {
  service: PropTypes.string.isRequired,
  ocmNodes: PropTypes.arrayOf(PropTypes.object).isRequired,
  enqueueSnackbar: PropTypes.func.isRequired,
  priority: PropTypes.string,
  setIsLoading: PropTypes.func,
  content: PropTypes.bool,
}


/**
 * Asks the scanner `service` for a scan of the artefacts: the scan the service would ask for by
 * itself (the content for a scanner that has not scanned it, else the inventory it has), or, with
 * `content`, a scan of the content although the scanner has an inventory of it. The second is
 * only offered for a scanner that is given content.
 */
const TriggerComplianceToolButton = ({
  ocmNodes,
  service,
  content,
}) => {
  const { enqueueSnackbar } = useSnackbar()

  const [user] = useFetchAuthUser()
  const route = new URL(routes.scanTasks.base).pathname
  const isAuthorised = hasUserAccess({
    permissions: user?.permissions,
    route: route,
    method: 'POST',
  })

  if (!isAuthorised) return null

  return <ListItemButton
    onClick={(e) => {
      e.stopPropagation()
      triggerComplianceTool({
        service: service,
        ocmNodes: ocmNodes,
        enqueueSnackbar: enqueueSnackbar,
        content: content,
      })
    }}
    divider
  >
    <ListItemAvatar>
      <Avatar>
        {
          content ? <TroubleshootIcon/> : <PublishedWithChangesIcon/>
        }
      </Avatar>
    </ListItemAvatar>
    <ListItemText primary={triggerLabel({scanner: camelCaseToDisplayText(service), content: content})}/>
  </ListItemButton>
}
TriggerComplianceToolButton.displayName = 'TriggerComplianceToolButton'
TriggerComplianceToolButton.propTypes = {
  ocmNodes: PropTypes.arrayOf(PropTypes.object).isRequired,
  service: PropTypes.string.isRequired,
  content: PropTypes.bool,
}


export default TriggerComplianceToolButton
