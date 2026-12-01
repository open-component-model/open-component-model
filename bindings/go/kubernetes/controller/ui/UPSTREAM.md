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

Added here: `go.mod` (a stub that keeps `node_modules` out of the Go module `bindings/go`) and this file.

## Local changes

The dashboard talks to the Go service: the legacy routes of odg-core for everything that is unchanged, `/api/v2` for
monitoring, the scan trigger and revoking a rescoring. Login is OpenID Connect only and runs in the service.

| File | Change |
|---|---|
| `package.json` | `lint` and `lint:sast` call `eslint --max-warnings 0` directly (upstream: `.ci/lint`, which is not copied). Dependencies and `package-lock.json` are unchanged. |
| `vite.config.js` | `build.outDir` is `../internal/odg/ui/dist` (`emptyOutDir: true`), where the service embeds the build from. |
| `src/api.js` | New routes and functions on `/api/v2`: `scanTasks.list`, `.trigger`, `.update`, `.retry`, `.delete`, `scanners.list`, `rescorings.revoke`; `toApiV2Resource`; `auth.refresh`. Removed: `auth.auth` (login with a request body), `getQueryFields`, `runSearchQuery` and their routes, `serviceExtensions.containerStatuses`, `serviceExtensions.backlogItems.get`, `.update`, `.delete` and the container-status route. `raiseIfNotOk` puts the HTTP status on the error it throws. |
| `src/login.js` | One login button per entry of `GET auth/configs`, linking to its `login_url` with `&redirect=<current location>`. The `oauth` and `token` tabs and the provider selector are gone. |
| `src/App.js` | `AuthProvider` no longer handles `code` / `client_id` / `state`. Without session metadata in `localStorage` it calls `POST auth/refresh` once and stores the answer; the login page is shown only after that attempt. |
| `src/consts.js` | The `query` tab is gone from `tabConfig`; `OAUTH_STATE_KEY` is gone; `backlogItemPhases` became `scanTaskStates`. |
| `src/component/tabs.js` | No query tab, no import of the metadata browser, no `delivery-db` feature lookup (it only gated that tab). |
| `src/component/metadataBrowser.js`, `src/util/searchDsl.js` | Deleted (the query tab; `searchDsl.js` had no other user). |
| `src/fetch.js` | `useFetchScanners` and `useFetchScanTasks` replace `useFetchContainerStatuses` and `useFetchBacklogItems`. |
| `src/util.js` | `getScannerStatus` replaces `getAggregatedContainerStatus`. `mostSpecificRescoring` takes the first rescoring in the order the service returns (most specific scope, then newest) instead of sorting by creation date. |
| `src/extensions/service.js`, `src/util/serviceExtensionStatuses.js` | Read `scanners.list()`: one row per scanner, healthy or not, with the scanner entry as detail. |
| `src/extensions/monitoring.js` | Reads `scanners.list()` and `scanTasks.list()` (still every 5 s) for every scanner. Columns: Pos, Kind, Artifact, Priority (edited in place), State (state, attempts, lease owner, last error), Retry for failed tasks; "Delete Selected". |
| `src/util/triggerComplianceToolButton.js` | Calls `scanTasks.trigger`; the permission check is `POST /api/v2/scan-tasks`; a 409 is shown as "This resource is not covered by a scan policy". |
| `src/rescoring.js` | A Revoke button per row of the "Rescorings" table of a finding, shown to users who may `DELETE /api/v2/rescorings/<id>`; afterwards the proposal of that finding is fetched again. |

## Syncing with upstream

1. Fetch the new commit of `odg-ui` and diff it against the commit named above for the copied paths.
2. Apply that diff here, keep the local changes of the table, and update the commit above.
3. `task bindings/go/kubernetes/controller:ui/lint` and `…:ui/build`, then the tests of `internal/odg/ui` with `-tags odg_ui`.
