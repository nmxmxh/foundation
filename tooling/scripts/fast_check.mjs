#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, realpathSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { fileURLToPath, pathToFileURL } from "node:url";
import { deriveRisk, normalizeRelPath, resolveGitChangedPaths } from "./agent_change.mjs";

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const fallbackRoot = path.resolve(scriptDir, "../..");

const parseArgs = (argv) => {
  const args = [...argv];
  const option = (name, fallback = "") => {
    const idx = args.indexOf(name);
    if (idx >= 0) return args[idx + 1] ?? fallback;
    const prefix = `${name}=`;
    const eq = args.find((a) => a.startsWith(prefix));
    return eq ? eq.slice(prefix.length) : fallback;
  };
  const has = (name) => args.includes(name);
  const cliPaths = option("--paths");
  const rawPaths = cliPaths || process.env.PATHS || "";
  const pathsRaw = rawPaths
    .split(/[,\s]+/)
    .map(normalizeRelPath)
    .filter(Boolean);
  return {
    rootDir: path.resolve(option("--root", process.cwd())),
    baseRef: option("--base", process.env.BASE || ""),
    paths: Array.from(new Set(pathsRaw)).sort(),
    dryRun: has("--dry-run"),
    json: has("--json") || process.env.FAST_CHECK_JSON === "1",
    noRace: has("--no-race"),
  };
};

const findNearestGoMod = (rootDir, relFile) => {
  let dir = path.dirname(path.resolve(rootDir, relFile));
  const stopDir = path.resolve(rootDir);
  while (dir.startsWith(stopDir)) {
    if (existsSync(path.join(dir, "go.mod"))) {
      return path.relative(stopDir, dir).replace(/\\/g, "/") || ".";
    }
    if (dir === stopDir) break;
    dir = path.dirname(dir);
  }
  return null;
};

const parseMakefileTargets = (rootDir) => {
  const makefilePath = path.join(rootDir, "Makefile");
  if (!existsSync(makefilePath)) return new Set();
  const content = readFileSync(makefilePath, "utf8");
  const targets = new Set();
  for (const line of content.split(/\r?\n/)) {
    const match = line.match(/^([A-Za-z0-9_.-]+):(?:\s|$)/);
    if (match && !match[1].startsWith(".")) targets.add(match[1]);
  }
  return targets;
};

const collectGoSlices = (rootDir, paths, derivedRisk) => {
  const byModule = new Map();
  for (const relPath of paths) {
    const isGoFile = relPath.endsWith(".go") || path.basename(relPath) === "go.mod" || path.basename(relPath) === "go.sum";
    if (!isGoFile) continue;
    const modDir = findNearestGoMod(rootDir, relPath);
    if (!modDir) continue;
    if (!byModule.has(modDir)) byModule.set(modDir, new Set());
    const pkgSet = byModule.get(modDir);
    if (path.basename(relPath) === "go.mod" || path.basename(relPath) === "go.sum") {
      pkgSet.add("./...");
    } else {
      const modAbs = path.resolve(rootDir, modDir);
      const fileDir = path.dirname(path.resolve(rootDir, relPath));
      if (!existsSync(fileDir)) {
        pkgSet.add("./...");
        continue;
      }
      const relPkg = path.relative(modAbs, fileDir).replace(/\\/g, "/");
      pkgSet.add(relPkg ? `./${relPkg}` : "./");
    }
  }

  const steps = [];
  for (const [modDir, pkgSet] of Array.from(byModule.entries()).sort((a, b) => a[0].localeCompare(b[0]))) {
    const pkgs = pkgSet.has("./...") ? ["./..."] : Array.from(pkgSet).sort();
    const goCwd = path.resolve(rootDir, modDir);
    const cacheDir = process.env.FOUNDATION_GO_CACHE_DIR || process.env.GOCACHE || "/tmp/ovasabi-foundation-go-build";
    const env = { ...process.env, GOCACHE: cacheDir };
    steps.push({ label: `go vet (${modDir}: ${pkgs.join(" ")})`, cmd: "go", args: ["vet", ...pkgs], cwd: goCwd, env });
    steps.push({ label: `go test (${modDir}: ${pkgs.join(" ")})`, cmd: "go", args: ["test", ...pkgs], cwd: goCwd, env });
    if (derivedRisk === "tier1") {
      steps.push({ label: `go test -race (${modDir}: ${pkgs.join(" ")})`, cmd: "go", args: ["test", "-race", ...pkgs], cwd: goCwd, env });
    }
  }
  return steps;
};

const collectRustSlices = (rootDir, paths) => {
  const sdkCrates = new Set();
  let runNative = false;
  let runDownstreamRust = false;
  let runDownstreamTauri = false;
  const clippyFlags = [
    "-D", "warnings",
    "-D", "unsafe-op-in-unsafe-fn",
    "-D", "clippy::undocumented_unsafe_blocks",
    "-D", "clippy::missing_safety_doc",
  ];

  for (const relPath of paths) {
    if (!relPath.endsWith(".rs") && path.basename(relPath) !== "Cargo.toml" && path.basename(relPath) !== "Cargo.lock") continue;
    const crateMatch = relPath.match(/^(?:foundation\/)?runtime-sdk\/rust\/crates\/([^/]+)\//);
    if (crateMatch) {
      sdkCrates.add(crateMatch[1]);
    } else if (/^(?:foundation\/)?runtime-sdk\/rust\//.test(relPath)) {
      sdkCrates.add("__all__");
    } else if (/^(?:foundation\/)?runtime-native\/rust\//.test(relPath)) {
      runNative = true;
    } else if (relPath.startsWith("rust/")) {
      runDownstreamRust = true;
    } else if (relPath.startsWith("native/src-tauri/")) {
      runDownstreamTauri = true;
    }
  }

  const steps = [];
  const sdkManifest = [
    path.join(rootDir, "runtime-sdk/rust/Cargo.toml"),
    path.join(rootDir, "foundation/runtime-sdk/rust/Cargo.toml"),
  ].find((p) => existsSync(p));
  if (sdkCrates.size > 0 && sdkManifest) {
    const pkgArgs = sdkCrates.has("__all__") ? [] : Array.from(sdkCrates).sort().flatMap((c) => ["-p", c]);
    steps.push({ label: `cargo test (runtime-sdk: ${pkgArgs.join(" ") || "workspace"})`, cmd: "cargo", args: ["test", "--manifest-path", sdkManifest, ...pkgArgs, "--lib", "--bins"], cwd: rootDir });
    steps.push({ label: `cargo clippy (runtime-sdk: ${pkgArgs.join(" ") || "workspace"})`, cmd: "cargo", args: ["clippy", "--manifest-path", sdkManifest, ...pkgArgs, "--all-targets", "--", ...clippyFlags], cwd: rootDir });
  }

  const nativeManifest = [
    path.join(rootDir, "runtime-native/rust/Cargo.toml"),
    path.join(rootDir, "foundation/runtime-native/rust/Cargo.toml"),
  ].find((p) => existsSync(p));
  if (runNative && nativeManifest) {
    steps.push({ label: "cargo test (runtime-native)", cmd: "cargo", args: ["test", "--manifest-path", nativeManifest, "--lib"], cwd: rootDir });
    steps.push({ label: "cargo clippy (runtime-native)", cmd: "cargo", args: ["clippy", "--manifest-path", nativeManifest, "--all-targets", "--", ...clippyFlags], cwd: rootDir });
  }

  if (runDownstreamRust && existsSync(path.join(rootDir, "rust/Cargo.toml"))) {
    const m = path.join(rootDir, "rust/Cargo.toml");
    steps.push({ label: "cargo test (rust)", cmd: "cargo", args: ["test", "--manifest-path", m], cwd: rootDir });
    steps.push({ label: "cargo clippy (rust)", cmd: "cargo", args: ["clippy", "--manifest-path", m, "--all-targets", "--", ...clippyFlags], cwd: rootDir });
  }
  if (runDownstreamTauri && existsSync(path.join(rootDir, "native/src-tauri/Cargo.toml"))) {
    const m = path.join(rootDir, "native/src-tauri/Cargo.toml");
    steps.push({ label: "cargo test (native/src-tauri)", cmd: "cargo", args: ["test", "--manifest-path", m], cwd: rootDir });
  }
  return steps;
};

const collectTsSlices = (rootDir, paths) => {
  const pkgRoots = [
    "runtime-transport/ts",
    "runtime-sdk/ts/browser-host",
    "runtime-native/ts",
    "frontend-kit/ts",
    "ui-minimal/ts",
    "config-contracts/ts",
    "frontend",
    "native",
  ];
  const touched = new Set();
  for (const relPath of paths) {
    if (!/\.(ts|tsx|mts|js|mjs|cjs|json|css)$/.test(relPath)) continue;
    for (const candidate of pkgRoots) {
      if (relPath === candidate || relPath.startsWith(`${candidate}/`)) {
        if (existsSync(path.join(rootDir, candidate, "package.json"))) touched.add(candidate);
      }
    }
  }

  const vitestRunner = [
    path.join(rootDir, "tooling/scripts/run_vitest.sh"),
    path.join(rootDir, "scripts/checks/run_vitest.sh"),
    path.join(fallbackRoot, "tooling/scripts/run_vitest.sh"),
  ].find((p) => existsSync(p));

  const steps = [];
  for (const pkg of Array.from(touched).sort()) {
    const pkgAbs = path.join(rootDir, pkg);
    const pkgJson = JSON.parse(readFileSync(path.join(pkgAbs, "package.json"), "utf8"));
    if (!existsSync(path.join(pkgAbs, "node_modules"))) continue;
    if (pkgJson.scripts?.typecheck) {
      steps.push({ label: `npm typecheck (${pkg})`, cmd: "npm", args: ["--prefix", pkgAbs, "run", "typecheck"], cwd: rootDir });
    }
    if (existsSync(path.join(pkgAbs, "vitest.config.ts")) && vitestRunner) {
      steps.push({ label: `vitest (${pkg})`, cmd: "bash", args: [vitestRunner, pkgAbs, "run"], cwd: rootDir });
    } else if (pkgJson.scripts?.test) {
      steps.push({ label: `npm test (${pkg})`, cmd: "npm", args: ["--prefix", pkgAbs, "run", "test"], cwd: rootDir });
    }
  }
  return steps;
};

const collectMakeLintTargets = (rootDir, paths, derived) => {
  const available = parseMakefileTargets(rootDir);
  const selected = new Set(derived.fastChecks || []);

  for (const relPath of paths) {
    if (relPath.startsWith("docs/") || relPath.endsWith(".md")) {
      selected.add("check-doc-references");
      selected.add("check-markdown-frontmatter");
    }
    if (relPath.startsWith("templates/") || relPath === "templates/scaffold.manifest.tsv") {
      selected.add("check-scaffold-manifest");
    }
    if (
      relPath === "tooling/agent_architecture_graph.json" ||
      relPath === "tooling/agent_change.schema.json" ||
      relPath === "tooling/scripts/agent_change.mjs" ||
      relPath === "tooling/scripts/ast_risk_inspect.go" ||
      relPath === "tooling/scripts/fast_check.mjs" ||
      relPath === "tests/agent_change_test.sh" ||
      relPath === "tests/fast_check_test.sh"
    ) {
      selected.add("check-agent-change");
    }
    if (relPath === "tooling/practice_controls.psv") selected.add("check-practice-controls");
    if (relPath === "tooling/enforcement_manifest.tsv") selected.add("check-enforcement-integrity");
    if (relPath.startsWith("cmd/ovasabi/")) selected.add("check-ovasabi-cli");
    if (relPath.startsWith("migrations/")) selected.add("check-migration-structure");
    if (relPath.startsWith("internal/")) selected.add("check-server-kit-usage");
  }

  return Array.from(selected)
    .filter((target) => available.has(target) && target !== "check-fast")
    .sort()
    .map((target) => ({
      label: `make ${target}`,
      cmd: "make",
      args: ["--no-print-directory", target],
      cwd: rootDir,
    }));
};

export const planFastCheck = ({ rootDir, paths, baseRef = "", noRace = false }) => {
  const targetPaths = paths.length > 0 ? paths : resolveGitChangedPaths(rootDir, baseRef);
  if (targetPaths.length === 0) {
    return {
      empty: true,
      paths: [],
      risk: "",
      approval: "",
      capabilities: [],
      ownerDocs: [],
      riskReasons: [],
      steps: [],
    };
  }
  const derived = deriveRisk({ root: rootDir, paths: targetPaths });
  const effectiveRisk = noRace ? "tier2" : derived.risk;
  const steps = [
    ...collectGoSlices(rootDir, targetPaths, effectiveRisk),
    ...collectRustSlices(rootDir, targetPaths),
    ...collectTsSlices(rootDir, targetPaths),
    ...collectMakeLintTargets(rootDir, targetPaths, derived),
  ];
  return {
    empty: false,
    paths: targetPaths,
    risk: derived.risk,
    approval: derived.approval,
    capabilities: derived.capabilities,
    ownerDocs: derived.ownerDocs,
    riskReasons: derived.reasons,
    steps,
  };
};

const runPlan = (plan, dryRun, jsonOut) => {
  if (plan.empty) {
    if (jsonOut) {
      process.stdout.write(`${JSON.stringify(plan, null, 2)}\n`);
    } else {
      process.stdout.write("[OK] check-fast: no changed paths detected (run make verify before merge)\n");
    }
    return;
  }

  if (jsonOut && dryRun) {
    process.stdout.write(`${JSON.stringify(plan, null, 2)}\n`);
    return;
  }

  if (!jsonOut) {
    process.stdout.write(`[FAST-CHECK] risk=${plan.risk} approval=${plan.approval} paths=${plan.paths.length}\n`);
    if (plan.capabilities.length > 0) process.stdout.write(`[CAPS] ${plan.capabilities.join(", ")}\n`);
    if (plan.ownerDocs.length > 0) process.stdout.write(`[DOCS] ${plan.ownerDocs.join(", ")}\n`);
    for (const reason of plan.riskReasons) process.stdout.write(`[RISK] ${reason}\n`);
  }

  const results = [];
  for (const step of plan.steps) {
    const start = Date.now();
    if (!jsonOut) process.stdout.write(`[RUN] ${step.label}\n`);
    if (!dryRun) {
      if (step.env?.GOCACHE) mkdirSync(step.env.GOCACHE, { recursive: true });
      execFileSync(step.cmd, step.args, {
        cwd: step.cwd,
        env: step.env || process.env,
        stdio: jsonOut ? "pipe" : "inherit",
      });
    }
    const ms = Date.now() - start;
    results.push({ label: step.label, ms });
    if (!jsonOut) process.stdout.write(`[OK] ${step.label} (${ms}ms)\n`);
  }

  if (jsonOut) {
    process.stdout.write(`${JSON.stringify({ ...plan, executed: results }, null, 2)}\n`);
  } else {
    process.stdout.write("[OK] check-fast passed (note: make verify remains the full merge gate)\n");
  }
};

const isDirectEntry = () => {
  if (!process.argv[1]) return false;
  try {
    return realpathSync(fileURLToPath(import.meta.url)) === realpathSync(process.argv[1]);
  } catch {
    return import.meta.url === pathToFileURL(process.argv[1]).href;
  }
};

if (isDirectEntry()) {
  const opts = parseArgs(process.argv.slice(2));
  const plan = planFastCheck(opts);
  runPlan(plan, opts.dryRun, opts.json);
}
