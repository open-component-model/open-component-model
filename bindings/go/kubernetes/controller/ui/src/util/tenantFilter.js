import React from 'react'

import {
  Chip,
  FormControl,
  InputLabel,
  MenuItem,
  Select,
  Tooltip,
  Typography,
} from '@mui/material'

import PropTypes from 'prop-types'

import {
  TENANTS_SEEN_EVENT,
  tenantsSeen,
} from '../api'
import { TENANT_KEY } from '../consts'
import { useFetchAuthUser } from '../fetch'
import {
  bindingsCover,
  knownTenants,
  tenantLabel,
} from '../tenant'


const TENANT_SELECTED_EVENT = 'tenant'


const storedTenant = () => {
  try {
    const tenant = JSON.parse(localStorage.getItem(TENANT_KEY))
    return typeof tenant === 'string' ? tenant : null
  } catch {
    return null
  }
}


/**
 * Narrows the views to the usages of one tenant (`''` is the empty tenant), or with `null` shows
 * those of every tenant the user sees again. The selection is kept like the profile is.
 */
export const selectTenant = (tenant) => {
  if (tenant === null) {
    localStorage.removeItem(TENANT_KEY)
  } else {
    localStorage.setItem(TENANT_KEY, JSON.stringify(tenant))
  }
  dispatchEvent(new Event(TENANT_SELECTED_EVENT))
}


/**
 * The tenant the views are narrowed to, `null` if they are not: requests then name no tenant and
 * the service answers with the usages of every tenant the user sees, one entry per tenant.
 */
export const useSelectedTenant = () => {
  const [tenant, setTenant] = React.useState(storedTenant)
  const [user] = useFetchAuthUser()

  React.useEffect(() => {
    const handler = () => setTenant(storedTenant())
    addEventListener(TENANT_SELECTED_EVENT, handler)
    return () => removeEventListener(TENANT_SELECTED_EVENT, handler)
  }, [])

  // a tenant no role of the user is for (anymore) would be refused by every route
  if (tenant !== null && user?.bindings && !bindingsCover(user.bindings, tenant)) return null

  return tenant
}


/**
 * What there is to choose from: the tenants the role bindings of the user name and those seen in
 * what the service answered. A choice is offered once there are two, and for as long as a tenant
 * is selected.
 */
export const useTenantChoice = () => {
  const tenant = useSelectedTenant()
  const [user] = useFetchAuthUser()
  const [seen, setSeen] = React.useState(tenantsSeen)

  React.useEffect(() => {
    const handler = () => setSeen(tenantsSeen())
    addEventListener(TENANTS_SEEN_EVENT, handler)
    handler() // answers may have arrived since the first render
    return () => removeEventListener(TENANTS_SEEN_EVENT, handler)
  }, [])

  const known = knownTenants({bindings: user?.bindings, seen})
  const tenants = tenant === null || known.includes(tenant) ? known : [...known, tenant].sort()

  return {
    tenant: tenant,
    tenants: tenants,
    isOffered: tenant !== null || tenants.length > 1,
  }
}


const ALL_TENANTS = 'all'
const optionOf = (tenant) => `tenant:${tenant}`


/**
 * The tenant filter. Renders nothing while there is nothing to choose from.
 */
export const TenantSelect = ({
  sx,
}) => {
  const {tenant, tenants, isOffered} = useTenantChoice()

  if (!isOffered) return null

  return <FormControl variant='standard' fullWidth sx={sx}>
    <InputLabel>Tenant</InputLabel>
    <Select
      value={tenant === null ? ALL_TENANTS : optionOf(tenant)}
      label='Tenant'
      onChange={(e) => selectTenant(tenants.find((t) => optionOf(t) === e.target.value) ?? null)}
    >
      <MenuItem value={ALL_TENANTS}>
        <Typography variant='body2'>All Tenants</Typography>
      </MenuItem>
      {
        tenants.map((t) => <MenuItem
          key={optionOf(t)}
          value={optionOf(t)}
        >
          <Typography variant='body2'>
            {
              tenantLabel(t)
            }
          </Typography>
        </MenuItem>)
      }
    </Select>
  </FormControl>
}
TenantSelect.displayName = 'TenantSelect'
TenantSelect.propTypes = {
  sx: PropTypes.object,
}


/**
 * Says whose usage an entry is about. Meant for entries that look identical otherwise: callers
 * show it only if the entries on screen belong to more than one tenant.
 */
export const TenantChip = ({
  tenant,
}) => {
  if (typeof tenant !== 'string') return null

  return <Tooltip title='Tenant'>
    <Chip
      label={tenantLabel(tenant)}
      variant='outlined'
      size='small'
    />
  </Tooltip>
}
TenantChip.displayName = 'TenantChip'
TenantChip.propTypes = {
  tenant: PropTypes.string,
}
