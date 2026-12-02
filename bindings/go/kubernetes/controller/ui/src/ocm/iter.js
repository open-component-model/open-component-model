import React from 'react'

import { Box, Divider, Link, Stack, Typography } from '@mui/material'
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined'

import PropTypes from 'prop-types'

import { NoMaxWidthTooltip, componentPathQuery, normaliseExtraIdentity, toYamlString, trimLongString } from '../util'
import CopyOnClickChip from '../util/copyOnClickChip'
import MultilineTextViewer from '../util/multilineTextViewer'
import { tenantLabel, usageKey } from '../tenant'


/**
 * represents either componentNode or artefactNode
 * artefact and artefactKind must only be set for artefactNode
 * holds full component path to ocm-node
 * 
 * path: array of components
 * artefact: optional
 * artefactKind: optional
 * tenant: optional, the tenant whose usage of the artefact the node stands for ('' is the empty
 *   tenant); without it the node stands for the artefact as the component descriptor has it
 */
class OcmNode {

  constructor(
    path,
    artefact,
    artefactKind,
    tenant,
  ) {
    if (
      artefact && !artefactKind
      || (!artefact && artefactKind)
    ) throw Error('either pass artefact and artefactKind for artefactNode, or none for componentNode')

    this.path = path
    this.artefact = artefact
    this.artefactKind = artefactKind
    this.tenant = typeof tenant === 'string' ? tenant : null
  }

  get component() {
    return this.path.at(-1)
  }

  isComponentNode() {
    return Boolean(!this.artefact)
  }

  /**
   * the same node for the usage of a tenant, the node itself if `tenant` is not a tenant
   */
  withTenant(tenant) {
    if (typeof tenant !== 'string' || tenant === this.tenant) return this
    return new OcmNode(this.path, this.artefact, this.artefactKind, tenant)
  }

  identity() {
    const componentIdentity = `${this.component.name}:${this.component.version}`

    if (this.isComponentNode()) return componentIdentity

    const artefactIdentity = `${this.artefact.name}:${this.artefact.version}:${this.normalisedExtraIdentity()}`
    // the usages two tenants have of an artefact are two nodes
    return usageKey(`${componentIdentity}_${artefactIdentity}_${this.artefactKind}`, this.tenant)
  }

  name() {
    if (this.isComponentNode()) return `${this.component.name}:${this.component.version}`
    return `${this.artefact.name}:${this.artefact.version}`
  }

  findLabel(labelName) {
    const names = Array.isArray(labelName) ? labelName : [labelName]
    return [
      ...(this.isComponentNode() ? [] : this.artefact.labels), // most specific first
      ...this.component.labels,
    ].find(l => names.includes(l.name))
  }

  normalisedExtraIdentity() {
    return normaliseExtraIdentity(this.artefact.extraIdentity)
  }
}


const OcmNodeDetails = ({
  ocmNode,
  ocmRepo,
  iconProps,
}) => {
  return (
    <NoMaxWidthTooltip
      title={<Stack direction='column' spacing={1} onBlur={(e) => e.stopPropagation()}>
        <Box>
          <Typography>Component</Typography>
          <Stack spacing={2} direction='row' sx={{
            padding: 2
          }}>
            <Box
              sx={{
                display: 'flex',
                alignItems: 'center'
              }}>
              <Link
                color='inherit'
                href={`#${componentPathQuery({
                  name: ocmNode.component.name,
                  version: ocmNode.component.version,
                  view: 'bom',
                  ocmRepo: ocmRepo,
                })}`}
                variant='body2'
                target='_blank'
              >
                {ocmNode.component.name}
              </Link>
            </Box>
            <CopyOnClickChip
              value={ocmNode.component.version}
              label={trimLongString(ocmNode.component.version, 12)}
              chipProps={{
                variant: 'filled',
                sx: {
                  '& .MuiChip-label': {
                    color: 'white'
                  }
                }
              }}
            />
          </Stack>
        </Box>
        <Divider/>
        <Box>
          <Typography>Artefact</Typography>
          <Stack spacing={2} direction='row' sx={{
            padding: 2
          }}>
            <Box
              sx={{
                display: 'flex',
                alignItems: 'center'
              }}>
              <Typography variant='body2'>{ocmNode.artefact.name}</Typography>
            </Box>
            <CopyOnClickChip
              value={ocmNode.artefact.version}
              chipProps={{
                variant: 'filled',
                sx: {
                  '& .MuiChip-label': {
                    color: 'white'
                  }
                }
              }}
            />
          </Stack>
          <Stack spacing={2} direction='row' sx={{
            padding: 2
          }}>
            <Box
              sx={{
                display: 'flex',
                alignItems: 'center'
              }}>
              <Typography variant='body2'>Kind</Typography>
            </Box>
            <CopyOnClickChip
              value={ocmNode.artefactKind}
              chipProps={{
                variant: 'filled',
                sx: {
                  '& .MuiChip-label': {
                    color: 'white'
                  }
                }
              }}
              message='Artefact Kind copied!'
            />
          </Stack>
        </Box>
        {
          ocmNode.tenant !== null && <Divider/>
        }
        {
          ocmNode.tenant !== null && <Box>
            <Typography>Tenant</Typography>
            <Stack spacing={2} direction='row' sx={{
              padding: 2
            }}>
              <Typography variant='body2'>{tenantLabel(ocmNode.tenant)}</Typography>
            </Stack>
          </Box>
        }
        {
          Object.keys(ocmNode.artefact.extraIdentity).length > 0 && <Divider/>
        }
        {
          Object.keys(ocmNode.artefact.extraIdentity).length > 0 && <Stack
            direction='column'
            spacing={1}
          >
            <Typography>Artefact Extra Identity</Typography>
            <MultilineTextViewer
              text={toYamlString(ocmNode.artefact.extraIdentity)}
            />
          </Stack>
        }
      </Stack>}
    >
      <div style={{ display: 'flex', margin: '0.4rem' }}>
        <InfoOutlinedIcon fontSize='small' {...iconProps}/>
      </div>
    </NoMaxWidthTooltip>
  )
}
OcmNodeDetails.displayName = 'OcmNodeDetails'
OcmNodeDetails.propTypes = {
  ocmNode: PropTypes.instanceOf(OcmNode).isRequired,
  ocmRepo: PropTypes.string,
  iconProps: PropTypes.object,
}


export {
  OcmNode,
  OcmNodeDetails,
}
