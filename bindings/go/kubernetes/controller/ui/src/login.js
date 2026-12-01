import React from 'react'

import {
  Alert,
  Button,
  CircularProgress,
  Paper,
  Skeleton,
  Typography,
  useTheme,
} from '@mui/material'

import PropTypes from 'prop-types'
import { useSnackbar } from 'notistack'

import { auth } from './api'
import { useFetchProfiles } from './fetch'
import { DASHBOARD_TITLE, errorSnackbarProps, PROFILE_KEY } from './consts'
import { ConfigContext } from './App'
import ProfileSelector from './util/profileSelector'

import ODGLogo from './resources/odg-logo.svg'


export const LoginPage = () => {
  const theme = useTheme()

  document.title = `Login | ${DASHBOARD_TITLE}`

  return <div style={{
    width: '100vw',
    height: '100vh',
    display: 'flex',
    flexDirection: 'column',
  }}>
    <LoginPanel/>
    <div style={{
      width: '100vw',
      height: '50vh',
      background: theme.palette.background.lightgrey,
    }}/>
    <div style={{
      width: '100vw',
      height: '50vh',
      background: theme.palette.background.main,
    }}/>
  </div>
}
LoginPage.displayName = 'LoginPage'


const LoginPanel = () => {
  const theme = useTheme()
  const context = React.useContext(ConfigContext)

  return <div style={{
    width: '100vw',
    height: '100vh',
    position: 'absolute',
    display: 'flex',
    alignItems: 'center',
    justifyContent: 'center',
  }}>
    <div style={{
      width: '29rem',
      height: '48rem',
    }}>
      <div style={{
        width: '100%',
        height: '51%',
        borderTopLeftRadius: '0.5rem',
        borderTopRightRadius: '0.5rem',
        background: theme.palette.background.grey,
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'center',
      }}>
        <LoginPanelTop/>
      </div>
      <Paper elevation={3} sx={{
        width: '100%',
        height: '49%',
        borderTopLeftRadius: '0',
        borderTopRightRadius: '0',
        borderBottomLeftRadius: '0.5rem',
        borderBottomRightRadius: '0.5rem',
        background: context.prefersDarkMode ? theme.palette.background.darkgrey : theme.palette.background.white,
        display: 'flex',
        alignItems: 'start',
        justifyContent: 'center',
      }}>
        <LoginPanelBottom/>
      </Paper>
    </div>
  </div>
}
LoginPanel.displayName = 'LoginPanel'


const LoginPanelTop = () => {
  const theme = useTheme()

  return (
    <div style={{
      height: '100%',
      display: 'flex',
      flexDirection: 'column',
      alignItems: 'center',
      justifyContent: 'center',
    }}>
      <img
        height='62%'
        src={ODGLogo}
        alt='odg-logo'
      />
      <Typography variant='h5' color={theme.odg.light} sx={{
        marginTop: '1rem'
      }}>
        {
          DASHBOARD_TITLE
        }
      </Typography>
    </div>
  )
}
LoginPanelTop.displayName = 'LoginPanelTop'


const LoginPanelBottom = () => {
  const configContext = React.useContext(ConfigContext)

  const theme = useTheme()
  const { enqueueSnackbar } = useSnackbar()

  const [authConfigs, setAuthConfigs] = React.useState()

  const [selectedProfile, setSelectedProfile] = React.useState(localStorage.getItem(PROFILE_KEY))
  const [profiles, profilesState] = useFetchProfiles()

  React.useEffect(() => {
    const retrieveAuthCfgs = async () => {
      try {
        const _authConfigs = await auth.authConfigs()
        setAuthConfigs(_authConfigs)
      } catch (e) {
        enqueueSnackbar(
          'Unable to fetch auth configs',
          {
            ...errorSnackbarProps,
            details: e.toString(),
            onRetry: () => retrieveAuthCfgs(),
          },
        )
      }
    }
    retrieveAuthCfgs()
  }, [enqueueSnackbar])

  React.useEffect(() => {
    if (!selectedProfile && profiles?.length > 0) {
      setSelectedProfile(profiles[0])
    }
  }, [selectedProfile, profiles])

  return <div style={{
    width: '100%',
    height: '100%',
    display: 'flex',
    flexDirection: 'column',
    alignItems: 'center',
  }}>
    <Typography
      color={theme.palette.text.grey}
      sx={{
        width: '80%',
        marginTop: '1rem',
        whiteSpace: 'wrap',
        textAlign: 'center'
      }}>
      Press Login to be redirected to the OpenID Connect Provider.
    </Typography>
    {
      (profilesState.isLoading || profiles.length > 0) && <ProfileSelector
        selectedProfile={selectedProfile}
        setSelectedProfile={setSelectedProfile}
        profiles={profiles}
        profilesState={profilesState}
        props={{
          sx: {
            width: '80%',
            marginTop: '1rem',
          },
        }}
        isLoginPending={configContext.isLoginPending}
      />
    }
    <LoginButtons
      authConfigs={authConfigs}
      isLoginPending={configContext.isLoginPending}
    />
  </div>
}
LoginPanelBottom.displayName = 'LoginPanelBottom'


const LoginButtons = ({authConfigs, isLoginPending}) => {
  const theme = useTheme()

  if (authConfigs?.length === 0) {
    return <Alert severity='warning' sx={{
      width: '80%',
      marginTop: '1rem',
    }}>
      No OpenID Connect provider configuration found.
    </Alert>
  }

  if (!authConfigs) {
    return <Skeleton style={{
      width: '80%',
      marginTop: '1rem',
    }}/>
  }

  return <div style={{
    width: '100%',
    height: '100%',
    display: 'flex',
    flexDirection: 'column',
    alignItems: 'center',
    justifyContent: 'end',
  }}>
    {
      authConfigs.map((authConfig) => <Button
        key={authConfig.name}
        // the service runs the login and redirects back to where the user is now
        href={`${authConfig.login_url}&redirect=${encodeURIComponent(window.location.href)}`}
        sx={{
          marginBottom: '1rem',
          paddingX: '1rem',
          paddingY: '0.4rem',
          color: theme.palette.text.white,
          background: theme.palette.secondary.main,
          '&:hover': {
            background: theme.palette.secondary.main,
          },
        }}
        disabled={isLoginPending}
        endIcon={isLoginPending && <CircularProgress size={20}/>}
      >
        {
          authConfigs.length > 1 ? `Login with ${authConfig.name}` : 'Login'
        }
      </Button>)
    }
  </div>
}
LoginButtons.displayName = 'LoginButtons'
LoginButtons.propTypes = {
  authConfigs: PropTypes.arrayOf(PropTypes.object),
  isLoginPending: PropTypes.bool.isRequired,
}
