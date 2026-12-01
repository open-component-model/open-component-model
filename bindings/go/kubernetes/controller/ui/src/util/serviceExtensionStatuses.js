import React from 'react'

import {
  Badge,
  Skeleton,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material'
import { tableCellClasses } from '@mui/material/TableCell'
import CheckCircleOutlineIcon from '@mui/icons-material/CheckCircleOutlined'
import HelpOutlineOutlinedIcon from '@mui/icons-material/HelpOutlineOutlined'
import ReportProblemOutlinedIcon from '@mui/icons-material/ReportProblemOutlined'
import WarningAmberIcon from '@mui/icons-material/WarningAmber'

import PropTypes from 'prop-types'
import { useNavigate } from 'react-router'

import { useFetchScanners } from '../fetch'
import {
  camelCaseToDisplayText,
  getScannerStatus,
} from '../util'
import {
  MONITORING_PATH,
  SERVICES_PATH,
  healthStatuses,
} from '../consts'
import ExtraWideTooltip from './extraWideTooltip.js'
import { ServiceStatus } from '../extensions/service.js'


const ServiceExtensionStatus = () => {
  const [scanners, state] = useFetchScanners({})

  if (!scanners || state.isLoading || state.error) {
    return <a href={`#${SERVICES_PATH}`}>
      <Skeleton sx={{
        width: '1rem',
      }}/>
    </a>
  }

  const aggregatedServiceStatuses = scanners.map((scanner) => {
    const aggregatedContainerStatus = getScannerStatus({scanner})
    const worstStatus = aggregatedContainerStatus.status
    return {
      service: scanner.name,
      aggregatedContainerStatus,
      worstStatus,
    }
  })

  return <ServiceExtensionStatusChip serviceStatuses={aggregatedServiceStatuses}/>
}


const ServiceExtensionStatusChip = ({
  serviceStatuses,
}) => {
  const navigate = useNavigate()

  const worstHealthStatus = serviceStatuses.reduce((worstStatus, cur) => {
    return cur.worstStatus.severity > worstStatus.severity ? cur.worstStatus : worstStatus
  }, healthStatuses.HEALTHY)

  const worstServices = serviceStatuses.filter((serviceStatus) => {
    if (worstHealthStatus === healthStatuses.NOT_FOUND) {
      // Handle both `NOT_FOUND` and `HEALTHY` the same in the general status chip,
      // but differently in the detailed status overview table
      return serviceStatus.worstStatus.severity <= worstHealthStatus.severity
    } else {
      return serviceStatus.worstStatus === worstHealthStatus
    }
  })

  const tooltipContent = <Table
    padding='checkbox'
    sx={{
      [`& .${tableCellClasses.root}`]: {borderBottom: 'none'},
      borderCollapse: 'separate',
      borderSpacing: '0 0.5rem',
    }}
  >
    <TableHead>
      <TableRow>
        <TableCell sx={{width: '50%'}}>
          <Typography variant='inherit' sx={{color: 'white', marginRight: '8rem'}}>Name</Typography>
        </TableCell>
        <TableCell sx={{width: '50%'}}>
          <Typography variant='inherit' sx={{color: 'white', marginRight: '8rem'}}>Scanner Status</Typography>
        </TableCell>
      </TableRow>
    </TableHead>
    <TableBody>
      {
        serviceStatuses.map((serviceStatus) => <TableRow
          key={serviceStatus.service}
          onClick={() => {
            const query = new URLSearchParams({
              service: serviceStatus.service,
            })
            navigate(`${MONITORING_PATH}?${query.toString()}`)
          }}
          sx={{':hover': {
            cursor: 'pointer',
            backgroundColor: 'grey',
          }}}
        >
          <TableCell sx={{width: '50%'}}>
            <Typography variant='inherit' sx={{color: 'white'}}>
              {camelCaseToDisplayText(serviceStatus.service)}
            </Typography>
          </TableCell>
          <TableCell sx={{width: '50%'}}>
            <ServiceStatus serviceStatus={serviceStatus.aggregatedContainerStatus} />
          </TableCell>
        </TableRow>)
      }
    </TableBody>
  </Table>

  return <a href={`#${SERVICES_PATH}`}>
    <ExtraWideTooltip title={tooltipContent}>
      <Badge
        badgeContent={worstServices.length}
        invisible={worstServices.length <= 1}
        color='primary'
      >
        <ServiceStatusIndicator serviceStatus={worstHealthStatus}/>
      </Badge>
    </ExtraWideTooltip>
  </a>
}
ServiceExtensionStatusChip.displayName = 'ServiceExtensionStatusChip'
ServiceExtensionStatusChip.propTypes = {
  serviceStatuses: PropTypes.arrayOf(PropTypes.object).isRequired,
}


const ServiceStatusIndicator = ({
  serviceStatus,
}) => {
  if (serviceStatus === healthStatuses.UNHEALTHY)
    return <ReportProblemOutlinedIcon color={serviceStatus.color}/>

  if (serviceStatus === healthStatuses.CHECKING)
    return <WarningAmberIcon color={serviceStatus.color}/>

  if (serviceStatus === healthStatuses.HEALTHY || serviceStatus === healthStatuses.NOT_FOUND)
    return <CheckCircleOutlineIcon color={serviceStatus.color}/>

  return <HelpOutlineOutlinedIcon color={serviceStatus.color}/>
}
ServiceStatusIndicator.displayName = 'ServiceStatusIndicator'
ServiceStatusIndicator.propTypes = {
  serviceStatus: PropTypes.object.isRequired,
}


export default ServiceExtensionStatus
