// @ts-check

import { buildTitleRegex } from "./verify-pr-title.js";

/**
 * Copy the entries of a plain object into a prototype-less object.
 *
 * Lookups on the result cannot resolve inherited members: a key such as
 * "constructor" or "toString" returns undefined instead of the corresponding
 * Object.prototype value. This makes every bracket lookup on the map safe.
 *
 * @param {Record<string,string[]>} source
 * @returns {Record<string,string[]>}
 */
export function nullProtoMap(source) {
  return Object.assign(Object.create(null), source);
}

/**
 * Derive the labels for a PR title following the Conventional Commit format.
 *
 * @param {string} prTitle - The pull request title.
 * @param {object} maps
 * @param {Record<string,string[]>} maps.typeToLabel - type -> labels.
 * @param {Record<string,string[]>} maps.scopeToLabel - scope -> labels.
 * @param {string} maps.breakingLabel - label added for breaking changes.
 * @returns {{ valid: boolean, labels: string[] }} valid is false when the title
 *   does not follow the Conventional Commit format; labels is then empty.
 */
export function deriveTitleLabels(prTitle, { typeToLabel, scopeToLabel, breakingLabel }) {
  // Scope is free-form input from the PR title. On a plain object, a scope
  // equal to an Object.prototype member (e.g. "toString") would resolve to the
  // inherited function and spreading it below would throw; the prototype-less
  // maps make such lookups return undefined instead.
  const types = nullProtoMap(typeToLabel);
  const scopes = nullProtoMap(scopeToLabel);

  const match = prTitle.match(buildTitleRegex(Object.keys(types)));
  if (!match || !match.groups) {
    return { valid: false, labels: [] };
  }

  const { type, scope, breaking } = match.groups;
  const labels = [];

  if (breaking) {
    labels.push(breakingLabel);
  }
  if (type) {
    labels.push(...(types[type] ?? []));
  }
  if (scope) {
    labels.push(...(scopes[scope] ?? []));
  }

  // De-duplicate while preserving order: a type's labels and a scope's labels
  // can both contribute the same label (e.g. kind/chore).
  return { valid: true, labels: [...new Set(labels)] };
}

/**
 * Pick the size label for the number of changed lines.
 *
 * Buckets are evaluated in order; the first one whose maxSize is not exceeded
 * wins. A bucket without maxSize is the overflow bucket and always matches, so
 * it must come last.
 *
 * @param {number} changedLines - additions + deletions of the pull request.
 * @param {{label: string, maxSize?: number}[]} buckets
 * @returns {string|undefined} the matching label, undefined when no bucket matches.
 */
export function deriveSizeLabel(changedLines, buckets) {
  for (const bucket of buckets) {
    if (bucket.maxSize === undefined || changedLines <= bucket.maxSize) {
      return bucket.label;
    }
  }
  return undefined;
}

/**
 * Match changed file names against path prefixes.
 *
 * @param {string[]} filenames - repository-relative paths of changed files.
 * @param {Record<string,string[]>} pathToLabel - label -> path prefixes.
 * @returns {string[]} the labels whose prefixes match at least one file.
 */
export function matchPathLabels(filenames, pathToLabel) {
  const map = nullProtoMap(pathToLabel);
  return Object.keys(map).filter((label) =>
    filenames.some((filename) => map[label].some((prefix) => filename.startsWith(prefix))),
  );
}

/**
 * Split the current and desired label sets into the API calls to make.
 *
 * Only labels this workflow manages are removed, so labels set by hand (or by
 * another automation) survive.
 *
 * @param {string[]} current - labels currently on the pull request.
 * @param {string[]} desired - labels the pull request should carry.
 * @param {string[]} managed - labels this workflow owns.
 * @returns {{ add: string[], remove: string[] }}
 */
export function reconcile(current, desired, managed) {
  const currentSet = new Set(current);
  const desiredSet = new Set(desired);
  const managedSet = new Set(managed);

  return {
    add: [...desiredSet].filter((label) => !currentSet.has(label)),
    remove: [...currentSet].filter((label) => managedSet.has(label) && !desiredSet.has(label)),
  };
}

/**
 * Resolve the pull request a workflow_run belongs to.
 *
 * Neither shortcut works for pull requests from forks, which is the case this
 * labeler exists for: workflow_run.pull_requests is empty for them, and
 * GET /repos/{owner}/{repo}/commits/{sha}/pulls returns no association for a
 * head commit that lives in the fork. The open pull requests are therefore
 * scanned for the head commit of the run, which costs one request as long as
 * fewer than 100 pull requests are open.
 *
 * Runs whose head commit is no longer the head of a pull request are ignored:
 * a newer run labels the newer head.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {string} deps.owner
 * @param {string} deps.repo
 * @param {string} deps.headSha
 * @returns {Promise<number|undefined>}
 */
export async function resolvePullRequestNumber({ github, owner, repo, headSha }) {
  for await (const response of github.paginate.iterator(github.rest.pulls.list, {
    owner,
    repo,
    state: "open",
    per_page: 100,
  })) {
    const pullRequest = response.data.find((candidate) => candidate.head.sha === headSha);
    if (pullRequest) {
      return pullRequest.number;
    }
  }

  return undefined;
}

/**
 * Derive the path labels of a pull request from its changed files.
 *
 * Pagination stops as soon as every label has matched, so the common case
 * costs a single request.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {string} deps.owner
 * @param {string} deps.repo
 * @param {number} deps.pullNumber
 * @param {Record<string,string[]>} deps.pathToLabel - label -> path prefixes.
 * @returns {Promise<string[]>}
 */
export async function derivePathLabels({ github, owner, repo, pullNumber, pathToLabel }) {
  const pending = { ...pathToLabel };
  const labels = [];

  for await (const response of github.paginate.iterator(github.rest.pulls.listFiles, {
    owner,
    repo,
    pull_number: pullNumber,
    per_page: 100,
  })) {
    const filenames = response.data.map((file) => file.filename);
    for (const label of matchPathLabels(filenames, pending)) {
      labels.push(label);
      delete pending[label];
    }
    if (Object.keys(pending).length === 0) {
      break;
    }
  }

  return labels;
}

/**
 * github-script entry point: label a pull request from its title, size and paths.
 *
 * Runs on workflow_run in the base repository's context: no pull request code
 * is checked out or executed, the pull request is only read through the API.
 * Reads TYPE_TO_LABEL, SCOPE_TO_LABEL, BREAKING_CHANGE_LABEL, SIZE_LABELS and
 * PATH_TO_LABEL from the environment.
 *
 * @param {object} deps
 * @param {import("@actions/github-script").AsyncFunctionArguments["github"]} deps.github
 * @param {import("@actions/github-script").AsyncFunctionArguments["context"]} deps.context
 * @param {import("@actions/github-script").AsyncFunctionArguments["core"]} deps.core
 */
export default async function labelPr({ github, context, core }) {
  const typeToLabel = JSON.parse(process.env.TYPE_TO_LABEL);
  const scopeToLabel = JSON.parse(process.env.SCOPE_TO_LABEL);
  const breakingLabel = process.env.BREAKING_CHANGE_LABEL;
  const sizeLabels = JSON.parse(process.env.SIZE_LABELS);
  const pathToLabel = JSON.parse(process.env.PATH_TO_LABEL);

  const { owner, repo } = context.repo;
  const headSha = context.payload.workflow_run.head_sha;

  const pullNumber = await resolvePullRequestNumber({ github, owner, repo, headSha });
  if (!pullNumber) {
    core.info(`No open pull request with head commit ${headSha}, nothing to label.`);
    return;
  }

  const { data: pullRequest } = await github.rest.pulls.get({
    owner,
    repo,
    pull_number: pullNumber,
  });

  core.info(`PR #${pullNumber}: ${pullRequest.title}`);

  const { valid, labels: titleLabels } = deriveTitleLabels(pullRequest.title, {
    typeToLabel,
    scopeToLabel,
    breakingLabel,
  });
  if (!valid) {
    // The Pull Request workflow already fails on such a title; leave the
    // existing labels alone instead of stripping them over a typo.
    core.info("PR title does not follow the Conventional Commit format, leaving labels unchanged.");
    return;
  }

  const sizeLabel = deriveSizeLabel(pullRequest.additions + pullRequest.deletions, sizeLabels);
  const pathLabels = await derivePathLabels({ github, owner, repo, pullNumber, pathToLabel });

  const desired = [...titleLabels, ...(sizeLabel ? [sizeLabel] : []), ...pathLabels];
  const managed = [
    breakingLabel,
    ...Object.values(typeToLabel).flat(),
    ...Object.values(scopeToLabel).flat(),
    ...sizeLabels.map((bucket) => bucket.label),
    ...Object.keys(pathToLabel),
  ];

  const { add, remove } = reconcile(
    pullRequest.labels.map((label) => label.name),
    desired,
    managed,
  );

  if (add.length > 0) {
    core.info(`Adding labels: ${add.join(", ")}`);
    await github.rest.issues.addLabels({ owner, repo, issue_number: pullNumber, labels: add });
  }

  for (const name of remove) {
    core.info(`Removing label: ${name}`);
    await github.rest.issues.removeLabel({ owner, repo, issue_number: pullNumber, name });
  }

  if (add.length === 0 && remove.length === 0) {
    core.info(`Labels already up to date: ${desired.join(", ") || "none"}`);
  }
}
