// @ts-check
import assert from "assert";
import { test } from "node:test";
import labelPr, {
  deriveSizeLabel,
  deriveTitleLabels,
  matchPathLabels,
  reconcile,
  resolvePullRequestNumber,
} from "./label-pr.js";

// Mirrors the maps configured in .github/workflows/label-pr.yaml.
const maps = {
  typeToLabel: {
    feat: ["kind/feature"],
    fix: ["kind/bugfix"],
    chore: ["kind/chore"],
    refactor: ["kind/chore"],
    docs: ["kind/chore", "area/documentation"],
    test: ["kind/chore", "area/quality"],
    perf: ["kind/chore", "area/quality"],
    revert: ["kind/chore"],
  },
  scopeToLabel: {
    deps: ["kind/dependency"],
  },
  breakingLabel: "!BREAKING-CHANGE!",
};

const sizeLabels = [
  { label: "size/xs", maxSize: 10 },
  { label: "size/s", maxSize: 100 },
  { label: "size/m", maxSize: 500 },
  { label: "size/l", maxSize: 10000 },
  { label: "size/xl" },
];

const pathToLabel = { "component/github-actions": [".github/"] };

test("type maps to its label", () => {
  const { valid, labels } = deriveTitleLabels("feat: add feature", maps);
  assert.strictEqual(valid, true);
  assert.deepStrictEqual(labels, ["kind/feature"]);
});

test("scope adds its label on top of the type", () => {
  const { labels } = deriveTitleLabels("chore(deps): bump x", maps);
  assert.deepStrictEqual(labels, ["kind/chore", "kind/dependency"]);
});

test("breaking marker adds the breaking label first", () => {
  const { labels } = deriveTitleLabels("feat(deps)!: drop old API", maps);
  assert.deepStrictEqual(labels, ["!BREAKING-CHANGE!", "kind/feature", "kind/dependency"]);
});

// A scope that names an Object.prototype member must not resolve to the
// inherited value; spreading it would throw or yield a non-string label.
test("scope naming an Object.prototype member is ignored", () => {
  const { labels } = deriveTitleLabels("feat(toString): add feature", maps);
  assert.deepStrictEqual(labels, ["kind/feature"]);
});

test("duplicate labels from type and scope are de-duplicated", () => {
  const { labels } = deriveTitleLabels("docs(deps): document deps", {
    ...maps,
    scopeToLabel: { deps: ["kind/chore"] },
  });
  assert.deepStrictEqual(labels, ["kind/chore", "area/documentation"]);
});

test("title that is not a Conventional Commit is invalid", () => {
  assert.deepStrictEqual(deriveTitleLabels("wip: something", maps), { valid: false, labels: [] });
});

test("size buckets match on their upper bound", () => {
  assert.strictEqual(deriveSizeLabel(0, sizeLabels), "size/xs");
  assert.strictEqual(deriveSizeLabel(10, sizeLabels), "size/xs");
  assert.strictEqual(deriveSizeLabel(11, sizeLabels), "size/s");
  assert.strictEqual(deriveSizeLabel(500, sizeLabels), "size/m");
  assert.strictEqual(deriveSizeLabel(10001, sizeLabels), "size/xl");
});

test("path labels match on prefixes of changed files", () => {
  assert.deepStrictEqual(matchPathLabels([".github/workflows/ci.yml"], pathToLabel), [
    "component/github-actions",
  ]);
  assert.deepStrictEqual(matchPathLabels(["bindings/go/go.mod"], pathToLabel), []);
});

test("reconcile removes only managed labels that are no longer desired", () => {
  const { add, remove } = reconcile(
    ["kind/feature", "size/s", "do-not-merge"],
    ["kind/bugfix", "size/s"],
    ["kind/feature", "kind/bugfix", "size/s", "size/m"],
  );
  assert.deepStrictEqual(add, ["kind/bugfix"]);
  assert.deepStrictEqual(remove, ["kind/feature"]);
});

test("reconcile is a no-op when the labels already match", () => {
  const { add, remove } = reconcile(["kind/chore"], ["kind/chore"], ["kind/chore"]);
  assert.deepStrictEqual(add, []);
  assert.deepStrictEqual(remove, []);
});

/**
 * Minimal stand-in for the github-script octokit client.
 *
 * @param {object} state
 * @param {any[][]} [state.openPullRequestPages] - pages of open pull requests.
 * @param {any} [state.pullRequest] - the pull request returned by pulls.get.
 * @param {string[][]} [state.filePages] - pages of changed file names.
 */
function fakeGithub({ openPullRequestPages = [], pullRequest, filePages = [] }) {
  const calls = { addLabels: [], removeLabel: [], filePages: 0 };
  const github = {
    rest: {
      pulls: {
        list: "pulls.list",
        get: async () => ({ data: pullRequest }),
        listFiles: "pulls.listFiles",
      },
      issues: {
        addLabels: async (params) => void calls.addLabels.push(params),
        removeLabel: async (params) => void calls.removeLabel.push(params),
      },
    },
    paginate: {
      iterator: async function* (route) {
        if (route === "pulls.list") {
          for (const page of openPullRequestPages) {
            yield { data: page };
          }
          return;
        }
        for (const page of filePages) {
          calls.filePages += 1;
          yield { data: page.map((filename) => ({ filename })) };
        }
      },
    },
  };
  return { github, calls };
}

const core = { info: () => {}, setFailed: () => {} };
const context = { repo: { owner: "o", repo: "r" }, payload: { workflow_run: { head_sha: "abc" } } };

function setEnv() {
  process.env.TYPE_TO_LABEL = JSON.stringify(maps.typeToLabel);
  process.env.SCOPE_TO_LABEL = JSON.stringify(maps.scopeToLabel);
  process.env.BREAKING_CHANGE_LABEL = maps.breakingLabel;
  process.env.SIZE_LABELS = JSON.stringify(sizeLabels);
  process.env.PATH_TO_LABEL = JSON.stringify(pathToLabel);
}

// workflow_run.pull_requests is empty for fork pull requests, so the run is
// matched to an open pull request by its head commit.
test("resolvePullRequestNumber matches the open PR carrying the head commit", async () => {
  const { github } = fakeGithub({
    openPullRequestPages: [
      [{ number: 2, head: { sha: "def" } }],
      [{ number: 3, head: { sha: "abc" } }],
    ],
  });
  assert.strictEqual(
    // @ts-expect-error minimal octokit stand-in
    await resolvePullRequestNumber({ github, owner: "o", repo: "r", headSha: "abc" }),
    3,
  );

  const { github: stale } = fakeGithub({
    openPullRequestPages: [[{ number: 2, head: { sha: "def" } }]],
  });
  assert.strictEqual(
    // @ts-expect-error minimal octokit stand-in
    await resolvePullRequestNumber({ github: stale, owner: "o", repo: "r", headSha: "abc" }),
    undefined,
  );
});

test("labels a fork PR from title, size and paths and drops stale labels", async () => {
  setEnv();
  const { github, calls } = fakeGithub({
    openPullRequestPages: [[{ number: 7, head: { sha: "abc" } }]],
    pullRequest: {
      title: "fix(deps)!: bump runtime",
      additions: 40,
      deletions: 5,
      labels: [{ name: "kind/feature" }, { name: "size/xl" }, { name: "do-not-merge" }],
    },
    filePages: [[".github/workflows/label-pr.yaml"]],
  });

  // @ts-expect-error minimal octokit/context stand-ins
  await labelPr({ github, context, core });

  assert.deepStrictEqual(calls.addLabels[0].labels, [
    "!BREAKING-CHANGE!",
    "kind/bugfix",
    "kind/dependency",
    "size/s",
    "component/github-actions",
  ]);
  assert.strictEqual(calls.addLabels[0].issue_number, 7);
  // kind/feature and size/xl are managed and no longer apply; do-not-merge is not managed.
  assert.deepStrictEqual(
    calls.removeLabel.map((call) => call.name),
    ["kind/feature", "size/xl"],
  );
});

test("stops paginating changed files once every path label matched", async () => {
  setEnv();
  const { github, calls } = fakeGithub({
    openPullRequestPages: [[{ number: 7, head: { sha: "abc" } }]],
    pullRequest: { title: "chore: tidy", additions: 1, deletions: 1, labels: [] },
    filePages: [[".github/workflows/ci.yml"], ["bindings/go/go.mod"]],
  });

  // @ts-expect-error minimal octokit/context stand-ins
  await labelPr({ github, context, core });

  assert.strictEqual(calls.filePages, 1);
});

test("leaves labels untouched when the title is not a Conventional Commit", async () => {
  setEnv();
  const { github, calls } = fakeGithub({
    openPullRequestPages: [[{ number: 7, head: { sha: "abc" } }]],
    pullRequest: { title: "wip", additions: 1, deletions: 0, labels: [{ name: "kind/feature" }] },
  });

  // @ts-expect-error minimal octokit/context stand-ins
  await labelPr({ github, context, core });

  assert.deepStrictEqual(calls.addLabels, []);
  assert.deepStrictEqual(calls.removeLabel, []);
});

test("does nothing when no open PR has the run's head commit", async () => {
  setEnv();
  const { github, calls } = fakeGithub({ openPullRequestPages: [[]] });

  // @ts-expect-error minimal octokit/context stand-ins
  await labelPr({ github, context, core });

  assert.deepStrictEqual(calls.addLabels, []);
  assert.deepStrictEqual(calls.removeLabel, []);
});
