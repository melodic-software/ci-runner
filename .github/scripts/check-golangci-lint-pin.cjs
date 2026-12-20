"use strict";

const { execFileSync } = require("node:child_process");
const { existsSync, readdirSync, readFileSync } = require("node:fs");
const { join, relative, resolve } = require("node:path");

const DEFAULT_CI_WORKFLOW_URL =
  "https://raw.githubusercontent.com/melodic-software/ci-workflows/main/.github/workflows/pr-run-checks-go.yml";

const INSTALL_SCRIPT_REL = "scripts/install-golangci-lint.sh";

function parseLocalPin(scriptContent) {
  const matches = [
    ...scriptContent.matchAll(
      /^GOLANGCI_LINT_VERSION="([0-9]+\.[0-9]+\.[0-9]+)"$/gmu,
    ),
  ];
  if (matches.length !== 1) {
    throw new Error(
      `Expected exactly one GOLANGCI_LINT_VERSION="X.Y.Z" assignment in ${INSTALL_SCRIPT_REL}, found ${matches.length}`,
    );
  }
  return matches[0][1];
}

function parseCiWorkflowPin(workflowContent) {
  const versions = [
    ...workflowContent.matchAll(
      /^\s*GOLANGCI_LINT_VERSION:\s*([0-9]+\.[0-9]+\.[0-9]+)\s*$/gmu,
    ),
  ].map((match) => match[1]);
  if (versions.length === 0) {
    throw new Error(
      "Could not find GOLANGCI_LINT_VERSION in pr-run-checks-go.yml",
    );
  }
  const unique = [...new Set(versions)];
  if (unique.length !== 1) {
    throw new Error(
      `Inconsistent GOLANGCI_LINT_VERSION values in pr-run-checks-go.yml: ${unique.join(", ")}`,
    );
  }
  return unique[0];
}

function listFiles(repoRoot) {
  if (existsSync(join(repoRoot, ".git"))) {
    const raw = execFileSync("git", ["-C", repoRoot, "ls-files", "-z"], {
      encoding: "utf8",
      maxBuffer: 16 * 1024 * 1024,
    });
    return raw.split("\0").filter(Boolean);
  }
  const files = [];
  const walk = (dir) => {
    for (const entry of readdirSync(dir, { withFileTypes: true })) {
      if (entry.name === ".git") {
        continue;
      }
      const fullPath = join(dir, entry.name);
      if (entry.isDirectory()) {
        walk(fullPath);
      } else if (entry.isFile()) {
        files.push(relative(repoRoot, fullPath).replaceAll("\\", "/"));
      }
    }
  };
  walk(repoRoot);
  return files;
}

function checkNoDuplicatePins(repoRoot, localVersion) {
  const cursorEnv = readFileSync(
    resolve(repoRoot, ".cursor", "environment.json"),
    "utf8",
  );
  const agentsMd = readFileSync(resolve(repoRoot, "AGENTS.md"), "utf8");

  if (!cursorEnv.includes(INSTALL_SCRIPT_REL)) {
    throw new Error(
      `.cursor/environment.json must invoke ${INSTALL_SCRIPT_REL}`,
    );
  }
  if (!agentsMd.includes(INSTALL_SCRIPT_REL)) {
    throw new Error(`AGENTS.md must reference ${INSTALL_SCRIPT_REL}`);
  }

  for (const relPath of listFiles(repoRoot)) {
    if (relPath === INSTALL_SCRIPT_REL) {
      continue;
    }
    const text = readFileSync(resolve(repoRoot, relPath), "utf8");
    if (
      text.includes(localVersion) ||
      /golangci-lint(?:\/v2\/cmd\/golangci-lint)?@v[0-9]/u.test(text)
    ) {
      throw new Error(
        `${relPath} must not embed a golangci-lint version literal`,
      );
    }
  }
}

async function fetchWorkflow(url) {
  const response = await fetch(url, {
    headers: {
      "User-Agent": "melodic-software-ci-runner-golangci-lint-pin-check",
    },
  });
  if (!response.ok) {
    throw new Error(
      `Failed to fetch ${url}: HTTP ${response.status} ${response.statusText}`,
    );
  }
  return response.text();
}

async function verifyPin({
  repoRoot,
  scriptPath,
  ciWorkflowPath,
  ciWorkflowUrl,
} = {}) {
  const root = repoRoot ?? resolve(__dirname, "..", "..");
  const installScript =
    scriptPath ?? resolve(root, "scripts", "install-golangci-lint.sh");
  const localVersion = parseLocalPin(readFileSync(installScript, "utf8"));
  checkNoDuplicatePins(root, localVersion);

  const workflowText = ciWorkflowPath
    ? readFileSync(ciWorkflowPath, "utf8")
    : await fetchWorkflow(ciWorkflowUrl ?? DEFAULT_CI_WORKFLOW_URL);
  const ciVersion = parseCiWorkflowPin(workflowText);

  if (localVersion !== ciVersion) {
    throw new Error(
      `golangci-lint pin mismatch: ${INSTALL_SCRIPT_REL} pins ${localVersion}, but ci-workflows main pr-run-checks-go.yml pins ${ciVersion}`,
    );
  }
  return { localVersion, ciVersion };
}

function parseArgs(argv) {
  const options = {};
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === "--script" && i + 1 < argv.length) {
      options.scriptPath = argv[++i];
    } else if (argv[i] === "--ci-workflow" && i + 1 < argv.length) {
      options.ciWorkflowPath = argv[++i];
    } else if (argv[i] === "--ci-workflow-url" && i + 1 < argv.length) {
      options.ciWorkflowUrl = argv[++i];
    } else if (argv[i] === "--repo-root" && i + 1 < argv.length) {
      options.repoRoot = argv[++i];
    } else {
      throw new Error(`Unknown argument: ${argv[i]}`);
    }
  }
  return options;
}

if (require.main === module) {
  verifyPin(parseArgs(process.argv.slice(2)))
    .then(({ localVersion }) => {
      console.log(
        `golangci-lint pin matches ci-workflows main (${localVersion}).`,
      );
    })
    .catch((error) => {
      console.error(error.message);
      process.exitCode = 1;
    });
}

module.exports = {
  checkNoDuplicatePins,
  listFiles,
  parseCiWorkflowPin,
  parseLocalPin,
  verifyPin,
};
