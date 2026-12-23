"use strict";

const { readdirSync, readFileSync } = require("node:fs");
const { join, resolve } = require("node:path");
const { isDeepStrictEqual } = require("node:util");

const repository = "melodic-software/ci-runner";
const workflowPath = ".github/workflows";
const inventoryPath = ".github/scripts/check-ci-workflows-callers.cjs";
const syncedFilesUrl =
  "https://raw.githubusercontent.com/melodic-software/standards/main/distribution/dest-paths.json";
const mainBranchUrl = `https://raw.githubusercontent.com/${repository}/main`;

const ownedCallers = {
  "maintenance-bump-pinned-versions.yml": [
    ".github/actions/bump-versions",
    ".github/actions/bump-versions",
    ".github/actions/bump-versions",
  ],
  "pr-require-checks.yml": [
    ".github/actions/detect-changes",
    ".github/actions/pr-require-checks/report-ci-status",
    ".github/workflows/pr-audit-workflows.yml",
    ".github/workflows/pr-run-checks-go.yml",
    ".github/workflows/run-checks.yml",
  ],
  "release-publish-image.yml": [
    ".github/actions/actionlint",
    ".github/actions/download-standards",
    ".github/actions/resolve-zizmor-config",
    ".github/actions/zizmor",
  ],
};

const ciWorkflowsReference = "melodic-software/ci-workflows/";
const callerAtMain =
  /^\s*(?:-\s+)?uses:\s+melodic-software\/ci-workflows\/(?<reference>[^\s@#]+)@main(?:\s+#.*)?$/u;
const schemaAtMain =
  /^\s*schemafile:\s+https:\/\/raw\.githubusercontent\.com\/melodic-software\/ci-workflows\/main\/schemas\/\S+$/u;

function parseCallers(file, source) {
  const callers = [];
  for (const [index, line] of source.split(/\r?\n/u).entries()) {
    if (
      !line.toLowerCase().includes(ciWorkflowsReference) ||
      /^\s*#/u.test(line) ||
      schemaAtMain.test(line)
    ) {
      continue;
    }
    const match = callerAtMain.exec(line);
    if (!match) {
      throw new Error(
        `${workflowPath}/${file}:${index + 1} does not run ci-workflows at main. Fix: write the reference as "uses: ${ciWorkflowsReference}<path>@main", lowercase, unquoted and on its own line; if standards syncs this file, fix it in standards. Not a fix: changing the pattern in ${inventoryPath} or skipping the file.`,
      );
    }
    callers.push(match.groups.reference);
  }
  return callers.sort((left, right) => left.localeCompare(right, "en"));
}

function readCallers(repositoryRoot) {
  const directory = join(repositoryRoot, workflowPath);
  return Object.fromEntries(
    readdirSync(directory, { recursive: true })
      .filter((name) => /\.ya?ml$/u.test(name))
      .map((name) => [
        name.replaceAll("\\", "/"),
        parseCallers(name, readFileSync(join(directory, name), "utf8")),
      ])
      .filter(([, callers]) => callers.length > 0),
  );
}

function verifyOwnedCallers(callers) {
  for (const [file, expected] of Object.entries(ownedCallers)) {
    const actual = callers[file] ?? [];
    if (!isDeepStrictEqual(actual, expected)) {
      throw new Error(
        `${workflowPath}/${file} calls ci-workflows [${actual.join(", ")}], but ownedCallers in ${inventoryPath} lists [${expected.join(", ")}]. Fix: restore a caller changed by mistake, or update ownedCallers, sorted, so an intended change is reviewed; delete the entry if the file is gone or standards now syncs it. Not a fix: removing this comparison.`,
      );
    }
  }
}

async function fetchSyncedFiles() {
  try {
    const response = await fetch(syncedFilesUrl, {
      signal: AbortSignal.timeout(30_000),
    });
    if (!response.ok) {
      throw new Error(`HTTP ${response.status}`);
    }
    const { targets } = await response.json();
    if (!targets?.[repository]?.length) {
      throw new Error(`no files listed for ${repository}`);
    }
    return new Set(targets[repository]);
  } catch (error) {
    throw new Error(
      `Cannot read which files standards syncs here from ${syncedFilesUrl}: ${error.message}. Fix: rerun once the URL answers; if standards moved or changed that index, update how ${inventoryPath} reads it. Not a fix: adding synced files to ownedCallers.`,
    );
  }
}

async function fetchCallersOnMain(file) {
  const url = `${mainBranchUrl}/${workflowPath}/${file}`;
  try {
    const response = await fetch(url, { signal: AbortSignal.timeout(30_000) });
    if (response.status === 404) {
      return [];
    }
    if (!response.ok) {
      throw new Error(`HTTP ${response.status}`);
    }
    return parseCallers(file, await response.text());
  } catch (error) {
    throw new Error(
      `Cannot read the ci-workflows callers on main from ${url}: ${error.message}. Fix: rerun once the URL answers. Not a fix: skipping this check.`,
    );
  }
}

async function findRetiredWorkflows(callers) {
  const synced = await fetchSyncedFiles();
  const unowned = Object.keys(callers).filter(
    (file) => !Object.hasOwn(ownedCallers, file) && !synced.has(`${workflowPath}/${file}`),
  );
  for (const file of unowned) {
    if (!isDeepStrictEqual(callers[file], await fetchCallersOnMain(file))) {
      throw new Error(
        `${workflowPath}/${file} adds or changes ci-workflows callers, but ownedCallers in ${inventoryPath} does not list it and standards does not sync it. Fix: add its callers to ownedCallers, sorted, so they are reviewed; if standards started syncing it in the last five minutes, rerun instead. Not a fix: listing a file standards syncs.`,
      );
    }
  }
  return unowned.map((file) => `${workflowPath}/${file}`);
}

async function main() {
  const callers = readCallers(resolve(__dirname, "..", ".."));
  verifyOwnedCallers(callers);
  for (const path of await findRetiredWorkflows(callers)) {
    process.stdout.write(
      `::warning file=${path}::standards no longer syncs this workflow. Fix: delete it, or add its callers to ownedCallers in ${inventoryPath} if this repository now owns it.\n`,
    );
  }
  process.stdout.write("Every ci-workflows caller runs at main and has an owner.\n");
}

if (require.main === module) {
  main().catch((error) => {
    process.stderr.write(`${error.message}\n`);
    process.exitCode = 1;
  });
}

module.exports = {
  findRetiredWorkflows,
  ownedCallers,
  parseCallers,
  readCallers,
  verifyOwnedCallers,
};
