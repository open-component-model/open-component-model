# Upstream of the Open Delivery Gear dashboard

The sources in this directory are a port of the `odg-ui` dashboard.

- Source repository: <https://github.com/open-component-model/odg-ui>
- Commit: `01c2e147a560a9d1f8818a7222f86f67175eec12`
- Licence: Apache-2.0 (`SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company and Open Component Model contributors`).
  The Roboto fonts in `src/resources` are Apache-2.0 as well (`src/resources/LICENSE.txt`, copyright Google Inc.);
  the repository `REUSE.toml` carries an annotation for them.

## What was copied

Byte-identical: `src/`, `public/`, `index.html`, `package.json`, `package-lock.json`, `vite.config.js`,
`eslint.config.mjs`, `eslint.sast.config.mjs`, `.npmrc`, `.env.development`, `.env.production`.

Not copied: `Dockerfile`, `lighttpd.conf`, `charts/`, `helmchart-imagemaps/`, `extension-definitions/`, `.github/`,
`.ci/`, `.ocm/`, `README.md`, `CODEOWNERS`, `LICENSE`, `LICENSES/`, `REUSE.toml`, `.gitignore`, `.gitattributes`,
`.dockerignore`. The dashboard is served by the `odg` binary (`internal/odg/ui`), not by its own image.

Added here: `go.mod` (a stub that keeps `node_modules` out of the Go module `bindings/go`), this file, and the files
marked "new" in the table below. Upstream has no tests; the `*.test.js` files beside the new modules run with
`npm test` (the test runner of Node, no dependency).

## Local changes

The dashboard talks to the Go service: the legacy routes of odg-core for everything that is unchanged, `/api/v2` for
monitoring, the scan trigger and revoking a rescoring. Login is OpenID Connect only and runs in the service.

Two things the service does differently from odg-core run through most of the changes:

- **Tenants.** An artefact is a usage of its own for every tenant that selects it. The legacy routes take an optional
  `tenant` and say in a member `tenant` whose usage an entry is about; without the parameter a user who sees several
  tenants gets one entry per tenant. The dashboard keys entries by artefact and tenant, shows the tenant where two
  entries would look the same, sends the tenant of an entry with every write for it, and offers a tenant filter.
- **Sessions.** A session ends a fixed time after the login (`session_exp`), a refresh that comes second in a race is
  answered 409 without being a logout, and a spent refresh token that is presented again ends every session of the
  user.

| File | Change | Why |
|---|---|---|
| `package.json` | `lint` and `lint:sast` call `eslint --max-warnings 0` directly. New script `test` (`node --test "src/**/*.test.js"`). Dependencies and `package-lock.json` are unchanged. | Upstream calls `.ci/lint`, which is not copied; upstream has no tests. |
| `vite.config.js` | `build.outDir` is `../internal/odg/ui/dist` (`emptyOutDir: true`). | The service embeds the build from there. |
| `src/api.js` | New routes and functions on `/api/v2`: `scanTasks.list`, `.trigger` (selectors and/or `resourceIds`), `.update`, `.retry`, `.delete`, `scanners.list`, `rescorings.revoke`; `toApiV2Resource` (a `UsageSelector`, with `tenant` when the artefact id names one). Removed: `auth.auth` (login with a request body), `getQueryFields`, `runSearchQuery` and their routes, `serviceExtensions.containerStatuses`, `serviceExtensions.backlogItems.get`, `.update`, `.delete`, the container-status route, and the route `ocm/artefacts/blob`. | The service provides these routes and not those. |
| `src/api.js` | `componentsComplianceSummary`, `artefactsQueryMetadata`, `rescore.get` and `serviceExtensions.backlogItems.create` take `tenant` and send it as the query parameter. The tenants seen in answers are remembered (`tenantsSeen`, event `tenants`). | Tenants: narrowing reads and naming the usage a write is for; the tenant filter offers what was seen. |
| `src/api.js` | `raiseIfNotOk` puts on the error it throws the HTTP status, the message of the service (`serviceMessage`) and the seconds of `Retry-After` (`retryAfter`). | Notifications show what the service says for 400 and 429. |
| `src/api.js` | Refresh: none is attempted once `session_exp` has passed (login instead); a 409 is no logout, the request is sent again once, and only if that is refused too the session is given up; for 30 s after a 409 the refresh token is not presented again. `auth.restoreSession` (was `auth.refresh`) runs under the lock every refresh takes and stores the session metadata itself. | Sessions, see above. Two tabs that restore at once would present one refresh token twice. |
| `src/api.js` | `ocmComponent` and `ocmComponentDependencies` pass components through `withDescriptorDefaults`; `ocmComponent` with `raw` returns text also when the service answers with an object. | The service leaves out empty `labels` and `extraIdentity` (odg-core wrote them, the pages read them unguarded: the BOM would not render), and answers `raw=true` with the descriptor, not with its text. |
| `src/ocm/descriptor.js` (new) | `withDescriptorDefaults`. | See the row above. |
| `src/tenant.js` (new) | `tenantOf`, `distinctTenants`, `severalTenants`, `usageKey`, `tenantLabel`, `literalTenant`, `bindingsCover`, `knownTenants`. | Tenants: the key of a usage, when a tenant is worth showing, what the role bindings of `auth/user` say. |
| `src/session.js` (new), `src/serviceError.js` (new) | `isSessionEnded`; `serviceMessage`, `retryAfterSeconds`, `retryHint`. | Used by `api.js` and the scan trigger; free of dependencies so they are tested. |
| `src/util/tenantFilter.js` (new) | `useSelectedTenant`, `selectTenant`, `useTenantChoice`, `TenantSelect` (the filter), `TenantChip`. The selection is kept in `localStorage` (`tenant`) like the profile, ignored when no role binding of the user covers it, and cleared at logout. The filter renders only when there are two tenants to choose from (named by the bindings or seen in answers) or one is selected. | Tenants: the filter and the label. |
| `src/login.js` | One login button per entry of `GET auth/configs`, linking to its `login_url` with `&redirect=<current location>`. The `oauth` and `token` tabs and the provider selector are gone. | The service runs the login. |
| `src/App.js` | `AuthProvider` no longer handles `code` / `client_id` / `state`. Without session metadata in `localStorage` it calls `auth.restoreSession` once; the login page is shown only after that attempt. | The session is in cookies a page cannot read. |
| `src/consts.js` | The `query` tab is gone from `tabConfig`; `OAUTH_STATE_KEY` is gone; `backlogItemPhases` became `scanTaskStates`; new `TENANT_KEY`. | Follows the other rows. |
| `src/component/tabs.js` | No query tab, no import of the metadata browser, no `delivery-db` feature lookup (it only gated that tab). | The service has no search route. |
| `src/component/metadataBrowser.js`, `src/util/searchDsl.js` | Deleted. | The query tab; `searchDsl.js` had no other user. |
| `src/fetch.js` | `useFetchScanners` and `useFetchScanTasks` replace `useFetchContainerStatuses` and `useFetchBacklogItems`. `useFetchComplianceSummary` and `useFetchQueryMetadata` take `tenant`. | `/api/v2` for monitoring; tenants. |
| `src/util.js` | `getScannerStatus` replaces `getAggregatedContainerStatus`. `mostSpecificRescoring` takes the first rescoring in the order the service returns (most specific scope, then newest) instead of sorting by creation date. `filterRescoringsForFinding` leaves out a rescoring of another tenant than the finding's. | The service decides precedence; a rescoring of a tenant applies to that tenant's usages only. |
| `src/ocm/iter.js` | `OcmNode` takes an optional `tenant` (the usage it stands for), has `withTenant`, and `identity()` includes the tenant; the node tooltip shows it. | Tenants: `identity()` is the key of rows and selections everywhere. |
| `src/ocm/util.js` | `artefactMetadataFilter` takes `tenant`. | Scan information of an artefact comes once per tenant. |
| `src/ocm/model.js` | The metadata viewer reads with the selected tenant, keys entries with their tenant and labels them when they belong to several tenants. | Tenants. |
| `src/component/bom.js` | The download link of local blobs is gone (with its imports and the `ocmRepo` prop of `ArtefactCell`). | It called `GET /ocm/artefacts/blob`, which the service does not provide, and no feature hid it. |
| `src/component/bom.js` | `ComplianceCell` shows one row of chips per usage of the artefact (`UsageCompliance`, the former body of the cell), labelled with the tenant when there are several; summary and scan information are read with the selected tenant; the tenant filter sits in the header of the tab. | Tenants: the summary lists an artefact once per tenant, and the first entry used to win. |
| `src/component/compliance.js` | Rows are usages (artefact and tenant), labelled when they belong to several tenants; the summary is read with the selected tenant; the tenant filter sits between the search and the type filter, and stays reachable when the summary cannot be loaded; the selection is reset when the tenant changes. | Tenants: two usages of one artefact replaced each other in the list. |
| `src/extensions/service.js`, `src/util/serviceExtensionStatuses.js` | Read `scanners.list()`: one row per scanner, healthy or not, with the scanner entry as detail. | `/api/v2` for monitoring. |
| `src/extensions/monitoring.js` | Reads `scanners.list()` and `scanTasks.list()` (still every 5 s) for every scanner. Columns: Pos, Kind, Artifact, Priority (edited in place), State (state, attempts, lease owner, last error), Retry for failed tasks; "Delete Selected". The artifact is the `resource` of the task (name and version; component, tenant and digest in the title), the digest when the task names none; the chip copies the digest. | `/api/v2` for monitoring; the service names a resource for every task of an artifact the user sees a usage of. |
| `src/util/triggerComplianceToolButton.js` | Calls `scanTasks.trigger` with the tenant of the node; the permission check is `POST /api/v2/scan-tasks`. 409: "This resource is not covered by a scan policy"; 400: the message of the service, without Retry; 429: the message of the service with when to try again. | `/api/v2` for the scan trigger; a selector without tenant is refused when tenants do not share the content. |
| `src/util/complianceToolsPopover.js` | The permission check is `POST /api/v2/scan-tasks`; the nodes stand for the usages of the selected tenant, if one is selected. | It is the route the popover calls; tenants. |
| `src/util/settingsMenu.js` | Logout clears the selected tenant. | The next user starts with every tenant it sees. |
| `src/rescoring.js` | A Revoke button per row of the "Rescorings" table of a finding, shown to users who may `DELETE /api/v2/rescorings/<id>`; afterwards the proposal of that finding is fetched again. | `/api/v2` for revoking. |
| `src/rescoring.js` | Proposals are fetched for the tenant of the node (else the selected tenant, else every tenant) and bound to the tenant they name, so rows and selections are per usage; rows, the header tooltip and the "Rescorings" table say the tenant when there are several; a rescoring is sent with the member `tenant` of its usage; the rescans of a scanner writeback send `tenant`; the scope help says that a rescoring is for one tenant. | Tenants: without it a user of several tenants gets 400 "the parameter tenant is required", and two tenants' findings shared one row key. |

## Syncing with upstream

1. Fetch the new commit of `odg-ui` and diff it against the commit named above for the copied paths.
2. Apply that diff here, keep the local changes of the table, and update the commit above.
3. `npm test` in this directory, `task bindings/go/kubernetes/controller:ui/lint` and `…:ui/build`, then the tests of
   `internal/odg/ui` with `-tags odg_ui`.
