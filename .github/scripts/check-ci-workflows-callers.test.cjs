"use strict";

const assert = require("node:assert/strict");
const { resolve } = require("node:path");
const test = require("node:test");

const {
  findRetiredWorkflows,
  ownedCallers,
  parseCallers,
  readCallers,
  verifyOwnedCallers,
} = require("./check-ci-workflows-callers.cjs");

const repositoryRoot = resolve(__dirname, "..", "..");
const reference = "melodic-software/ci-workflows/.github/actions/actionlint";
const syncedWorkflow = ".github/workflows/synced.yml";
const syncedFiles = JSON.stringify({
  targets: { "melodic-software/ci-runner": [syncedWorkflow] },
});

function serve(t, { index = new Response(syncedFiles), mainStatus = 404 }) {
  t.mock.method(globalThis, "fetch", async (_url, { method } = {}) =>
    method === "HEAD" ? new Response(null, { status: mainStatus }) : index,
  );
}

test("this repository's own callers match the inventory and run at main", () => {
  verifyOwnedCallers(readCallers(repositoryRoot));
});

test("an added, removed or duplicated caller in an owned workflow fails", () => {
  const file = "release-publish-image.yml";
  const expected = ownedCallers[file];
  for (const actual of [
    [...expected, ".github/actions/zizmor"],
    expected.slice(1),
    undefined,
  ]) {
    assert.throws(
      () => verifyOwnedCallers({ ...ownedCallers, [file]: actual }),
      /release-publish-image\.yml calls ci-workflows .*Fix: .*Not a fix: /u,
    );
  }
});

test("callers at main are read in step, job and commented form", () => {
  assert.deepEqual(
    parseCallers(
      "a.yml",
      `  - uses: ${reference}@main\r\n    uses: ${reference}@main # why\n# uses: ${reference}@v1\n`,
    ),
    [".github/actions/actionlint", ".github/actions/actionlint"],
  );
});

test("a reference that is not written at main fails with its line and the required form", () => {
  for (const line of [
    `uses: ${reference}@v1`,
    `uses: ${reference}`,
    `uses: ${reference}@${"a".repeat(40)} # v1`,
    `uses: "${reference}@main"`,
    `uses: Melodic-Software/ci-workflows/.github/actions/actionlint@v1`,
    "run: curl https://raw.githubusercontent.com/melodic-software/ci-workflows/main/README.md",
  ]) {
    assert.throws(
      () => parseCallers("a.yml", `name: A\n${line}\n`),
      /a\.yml:2 does not run ci-workflows at main\. Fix: write the reference as "uses: melodic-software\/ci-workflows\/<path>@main"/u,
      line,
    );
  }
});

test("a synced workflow needs no inventory entry", async (t) => {
  serve(t, {});
  assert.deepEqual(
    await findRetiredWorkflows({ ...ownedCallers, "synced.yml": ["x"] }),
    [],
  );
});

test("a new workflow that is neither owned nor synced fails", async (t) => {
  serve(t, {});
  await assert.rejects(
    findRetiredWorkflows({ "new.yml": ["x"] }),
    /new\.yml calls ci-workflows.*Fix: add its callers to ownedCallers/u,
  );
});

test("a workflow standards stopped syncing is reported without failing", async (t) => {
  serve(t, { mainStatus: 200 });
  assert.deepEqual(await findRetiredWorkflows({ "retired.yml": ["x"] }), [
    ".github/workflows/retired.yml",
  ]);
});

test("an unreadable main branch fails instead of passing", async (t) => {
  serve(t, { mainStatus: 503 });
  await assert.rejects(
    findRetiredWorkflows({ "new.yml": ["x"] }),
    /Cannot tell whether .*new\.yml is already on main.*503\. Fix: rerun/u,
  );
});

test("an unreadable standards index fails with the URL and the fix", async (t) => {
  for (const index of [
    new Response("missing", { status: 404 }),
    new Response("<html>oops"),
    new Response("{}"),
    new Response('{"targets":{"melodic-software/ci-runner":[]}}'),
  ]) {
    serve(t, { index });
    await assert.rejects(
      findRetiredWorkflows({}),
      /Cannot read which files standards syncs here from https:.*Fix: rerun/u,
    );
    t.mock.restoreAll();
  }
});
