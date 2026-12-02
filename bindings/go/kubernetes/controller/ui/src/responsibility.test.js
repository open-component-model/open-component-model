import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  canFilterByResponsibility,
  githubIdentifierOf,
} from './responsibility.js'


// as `GET auth/user` of the service answers: one identifier, of the OpenID Connect provider
const oidcUser = {
  id: '6f1c',
  identifiers: [{
    type: 'oidc',
    identifier: {
      username: 'Ada',
      email_address: 'ada@example.org',
      hostname: 'idp.example.org',
      sub: 'ada',
      issuer: 'https://idp.example.org',
    },
  }],
}
// as odg-core answered for a user who logged in with GitHub
const githubUser = {
  identifiers: [{
    type: 'github',
    identifier: {
      username: 'ada',
      email_address: 'ada@example.org',
      hostname: 'github.com',
    },
  }],
}

const responsible = {githubUsers: [{username: 'ada', host: 'github.com'}], emails: []}


describe('githubIdentifierOf', () => {
  it('finds the identifier of type github', () => {
    assert.equal(githubIdentifierOf(githubUser).username, 'ada')
  })

  it('is undefined for a user of another provider and for no user', () => {
    for (const user of [oidcUser, {}, {identifiers: []}, null, undefined]) {
      assert.equal(githubIdentifierOf(user), undefined)
    }
  })
})


describe('canFilterByResponsibility', () => {
  it('needs a GitHub identity and an artefact that names responsibles', () => {
    assert.equal(canFilterByResponsibility({
      user: githubUser,
      artefacts: [{responsibles: []}, {responsibles: [responsible]}],
    }), true)
  })

  it('cannot filter for a user the service knows by OpenID Connect', () => {
    assert.equal(canFilterByResponsibility({
      user: oidcUser,
      artefacts: [{responsibles: [responsible]}],
    }), false)
  })

  it('cannot filter while no artefact names responsibles', () => {
    for (const artefacts of [[], [{}], [{responsibles: undefined}], [{responsibles: []}, {responsibles: []}]]) {
      assert.equal(canFilterByResponsibility({user: githubUser, artefacts}), false)
    }
  })

  it('cannot filter while the user is not known', () => {
    for (const user of [null, undefined]) {
      assert.equal(canFilterByResponsibility({user, artefacts: [{responsibles: [responsible]}]}), false)
    }
  })
})
