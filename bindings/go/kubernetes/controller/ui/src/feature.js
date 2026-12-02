import React from 'react'

import { features } from './api'
import { FeatureContext } from './App'
import {
  features as featureNames,
  featureStates,
  PROFILE_KEY,
  TOKEN_KEY,
} from './consts'


const featureCfgsFromEnv = () => {
  return [
    {
      state: JSON.parse(import.meta.env.VITE_FEATURE_JOKES_API ?? 'false') ? featureStates.AVAILABLE : featureStates.UNAVAILABLE,
      name: featureNames.JOKES_API,
    },
    {
      state: import.meta.env.VITE_DASHBOARD_CREATE_ISSUE_URL ? featureStates.AVAILABLE : featureStates.UNAVAILABLE,
      name: featureNames.DASHBOARD_CREATE_ISSUE_URL,
      url: import.meta.env.VITE_DASHBOARD_CREATE_ISSUE_URL ? import.meta.env.VITE_DASHBOARD_CREATE_ISSUE_URL : null,
    },
  ]
}


/**
 * Fetches all (delivery-service and local cfg) features and invokes callbacks registered by others components.
 * Currently, the only trigger for callback invokes is the successful fetching of all features.
 *
 * This component is not meant to be re-used and should only exist one single time in app root.
 */
const FeatureProvider = () => {
  const [allFeatures, setAllFeatures] = React.useState()
  const [isFeaturesLoading, setIsFeaturesLoading] = React.useState()
  const featureContext = React.useContext(FeatureContext)
  const [profile, setProfile] = React.useState(localStorage.getItem(PROFILE_KEY))
  const [token, setToken] = React.useState(JSON.parse(localStorage.getItem(TOKEN_KEY)))
  // the service did not answer the features for the session there is
  const [isUnanswered, setIsUnanswered] = React.useState(false)

  addEventListener('profile', () => {
    // re-fetch features as they may differ based on the profile selection
    setAllFeatures()
    setProfile(localStorage.getItem(PROFILE_KEY))
  })
  addEventListener('token', () => {
    setIsUnanswered(false)
    setToken(JSON.parse(localStorage.getItem(TOKEN_KEY)))
  })

  React.useEffect(() => {
    const loadFeatures = async () => {
      setIsFeaturesLoading(true)
      const remoteFeatures = await features({profile})
      if (!remoteFeatures) {
        // no answer: the session is over and the user is sent to the login. The features are
        // asked for with the next session, not again with this one
        setIsUnanswered(true)
        setIsFeaturesLoading(false)
        return
      }
      const localFeatures = featureCfgsFromEnv()
      setAllFeatures([...remoteFeatures, ...localFeatures])
      setIsFeaturesLoading(false)
    }

    const triggerRerender = (feature) => {
      for (const onFeatureStateChangeCallback of featureContext[feature.name] || []) {
        onFeatureStateChangeCallback({'feature': {
          ...feature,
          isAvailable: feature.state === featureStates.AVAILABLE,
          triggerRerender: () => triggerRerender(feature)
        }})
      }
    }

    const callCallbacks = () => {
      for (const feature of allFeatures) {
        for (const onFeatureStateChangeCallback of featureContext[feature.name] || []) {
          onFeatureStateChangeCallback({'feature': {
            ...feature,
            isAvailable: feature.state === featureStates.AVAILABLE,
            triggerRerender: () => triggerRerender(feature)
          }})
        }
      }
    }

    if (isFeaturesLoading || !token)
      return

    if (allFeatures)
      callCallbacks()
    else if (!isUnanswered)
      loadFeatures()
  }, [featureContext, allFeatures, isFeaturesLoading, profile, token, isUnanswered])

  return null
}
FeatureProvider.displayName = 'FeatureProvider'


/**
 * registers callback for feature name and returns function to unregister said callback
 * useful to register on mount, and unregister on unmount
 */
const registerCallbackHandler = ({
  featureRegistrationContext,
  callback,
  featureName,
}) => {
  featureRegistrationContext({
    instruction: 'register',
    featureName: featureName,
    callback: callback
  })

  return () => {
    featureRegistrationContext({
      instruction: 'unregister',
      featureName: featureName,
      callback: callback
    })
  }
}


export {
  FeatureProvider,
  registerCallbackHandler,
}
