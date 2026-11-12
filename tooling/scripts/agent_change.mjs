#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, realpathSync, statSync, writeFileSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { fileURLToPath, pathToFileURL } from "node:url";

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const defaultRoot = path.resolve(scriptDir, "../..");
const riskRank = { "": 0, tier3: 1, tier2: 2, tier1: 3 };

export const normalizeRelPath = (value) =>
  String(value || "")
    .replace(/\\/g, "/")
    .replace(/^\.\//, "")
    .replace(/\/+$/, "");

export const higherRisk = (a, b) => ((riskRank[b] || 0) > (riskRank[a] || 0) ? b : a);

export const resolveGraphPath = (rootDir = defaultRoot) => {
  const candidates = [
    path.join(rootDir, "tooling/agent_architecture_graph.json"),
    path.join(rootDir, "foundation/tooling/agent_architecture_graph.json"),
    path.join(defaultRoot, "tooling/agent_architecture_graph.json"),
  ];
  for (const candidate of candidates) {
    if (existsSync(candidate)) return candidate;
  }
  throw new Error("agent_architecture_graph.json not found");
};

export const loadArchitectureGraph = (rootDir = defaultRoot) => {
  const graphPath = resolveGraphPath(rootDir);
  return { graphPath, graph: JSON.parse(readFileSync(graphPath, "utf8")) };
};

export const resolveGitChangedPaths = (rootDir, baseRef = "") => {
  const paths = new Set();
  const runGit = (args) =>
    execFileSync("git", args, { cwd: rootDir, encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] })
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter(Boolean);

  try {
    const statusLines = execFileSync("git", ["status", "--porcelain"], {
      cwd: rootDir,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    }).split(/\r?\n/);
    for (const line of statusLines) {
      if (line.length < 4) continue;
      let entry = line.slice(3).trim();
      if (entry.includes(" -> ")) entry = entry.split(" -> ").pop().trim();
      const unquoted = entry.replace(/^"|"$/g, "");
      if (unquoted) paths.add(normalizeRelPath(unquoted));
    }
    if (baseRef) {
      for (const item of runGit(["diff", "--name-only", `${baseRef}...HEAD`])) {
        paths.add(normalizeRelPath(item));
      }
    }
  } catch {
    // Non-git directories return an empty changed path set.
  }
  return Array.from(paths).sort();
};

const pathVariants = (relPath) => {
  const norm = normalizeRelPath(relPath);
  const variants = [norm];
  if (norm.startsWith("foundation/")) variants.push(norm.slice("foundation/".length));
  return variants;
};

const matchPathToCapabilities = (relPath, graph) => {
  const variants = pathVariants(relPath);
  const matched = [];
  for (const node of graph.capabilities || []) {
    const prefixes = (node.paths || []).map((p) => normalizeRelPath(p));
    const hit = variants.some((v) =>
      prefixes.some((prefix) => v === prefix || v.startsWith(`${prefix}/`))
    );
    if (hit) matched.push(node);
  }
  return matched;
};

const matchPathRules = (relPath, graph) => {
  const variants = pathVariants(relPath);
  let matchedRisk = "";
  const reasons = [];
  for (const rule of graph.pathRules || []) {
    const regex = new RegExp(rule.pattern);
    if (variants.some((v) => regex.test(v) || regex.test(`${v}/`))) {
      matchedRisk = higherRisk(matchedRisk, rule.risk);
      reasons.push(`${relPath}: ${rule.reason} (${rule.risk})`);
    }
  }
  return { risk: matchedRisk, reasons };
};

const inspectGoFilesAST = (rootDir, graphPath, relPaths) => {
  const goPaths = relPaths.filter((p) => p.endsWith(".go") && existsSync(path.resolve(rootDir, p)));
  if (goPaths.length === 0) return { maxRisk: "", matchedCapabilities: [], reasons: [], files: [] };
  const analyzer = path.join(scriptDir, "ast_risk_inspect.go");
  if (!existsSync(analyzer)) {
    return { maxRisk: "tier1", matchedCapabilities: [], reasons: ["ast_risk_inspect.go missing (conservative tier1)"], files: [] };
  }
  const cacheDir = process.env.GOCACHE || "/tmp/ovasabi-foundation-go-build";
  mkdirSync(cacheDir, { recursive: true });
  const raw = execFileSync(
    "go",
    ["run", analyzer, "--root", rootDir, "--graph", graphPath, ...goPaths],
    {
      cwd: rootDir,
      env: { ...process.env, GOCACHE: cacheDir, GOWORK: "off" },
      encoding: "utf8",
    }
  );
  const parsed = JSON.parse(raw);
  const reasons = (parsed.files || []).flatMap((f) => (f.reasons || []).map((r) => `${f.path}: ${r}`));
  return {
    maxRisk: parsed.maxRisk || "",
    matchedCapabilities: parsed.matchedCapabilities || [],
    reasons,
    files: parsed.files || [],
  };
};

const inspectRustFileAST = (rootDir, relPath) => {
  const absPath = path.resolve(rootDir, relPath);
  if (!existsSync(absPath) || statSync(absPath).isDirectory()) return { risk: "", reasons: [] };
  const src = readFileSync(absPath, "utf8");
  const reasons = [];
  let risk = "";
  if (/\bunsafe\b/.test(src) || /#\[\s*no_mangle\s*\]/.test(src) || /extern\s+"C"/.test(src)) {
    risk = higherRisk(risk, "tier1");
    reasons.push(`${relPath}: Rust unsafe/FFI construct requires tier1`);
  }
  if (/\bstd::sync::atomic\b|\bloom::|\bovrt_(core|ffi|native|dispatch)\b/.test(src)) {
    risk = higherRisk(risk, "tier1");
    reasons.push(`${relPath}: Rust atomic/runtime-core dependency requires tier1`);
  }
  return { risk, reasons };
};

const inspectTypeScriptImports = (rootDir, relPath) => {
  const absPath = path.resolve(rootDir, relPath);
  if (!existsSync(absPath) || statSync(absPath).isDirectory()) return { risk: "", reasons: [], imports: [] };
  const src = readFileSync(absPath, "utf8");
  const imports = [];
  const importRegex = /(?:import\s+(?:[^'"]*from\s+)?|require\s*\()\s*['"]([^'"]+)['"]/g;
  for (const match of src.matchAll(importRegex)) {
    imports.push(match[1]);
  }
  let risk = "";
  const reasons = [];
  for (const imp of imports) {
    if (imp.startsWith("@ovasabi/runtime-sdk") || imp.startsWith("@ovasabi/runtime-native") || imp.startsWith("@ovasabi/config-contracts")) {
      risk = higherRisk(risk, "tier1");
      reasons.push(`${relPath}: imports ${imp} (tier1)`);
    } else if (imp.startsWith("@ovasabi/runtime-transport") || imp.startsWith("@ovasabi/frontend-kit")) {
      risk = higherRisk(risk, "tier2");
      reasons.push(`${relPath}: imports ${imp} (tier2)`);
    } else if (imp.startsWith("@ovasabi/ui-minimal")) {
      risk = higherRisk(risk, "tier3");
    }
  }
  return { risk, reasons, imports };
};

export const deriveRisk = ({ root = defaultRoot, paths = [], capabilities = [], fromGit = false, baseRef = "" }) => {
  const { graphPath, graph } = loadArchitectureGraph(root);
  const capByName = new Map((graph.capabilities || []).map((c) => [c.capability, c]));
  const combinedPaths = new Set(paths.map(normalizeRelPath).filter(Boolean));
  if (fromGit) {
    for (const p of resolveGitChangedPaths(root, baseRef)) combinedPaths.add(p);
  }
  const targetPaths = Array.from(combinedPaths).sort();
  if (targetPaths.length === 0 && capabilities.length === 0) {
    throw new Error("at least one of --paths, --capabilities, or --from-git is required");
  }

  let risk = "";
  const matchedCapNames = new Set();
  const reasons = [];

  for (const capName of capabilities) {
    const node = capByName.get(capName);
    if (!node) throw new Error(`unknown capability: ${capName}`);
    matchedCapNames.add(node.capability);
    const nodeRisk = node.risk || "tier2";
    risk = higherRisk(risk, nodeRisk);
    reasons.push(`capability ${node.capability} (${nodeRisk})`);
  }

  for (const relPath of targetPaths) {
    const capHits = matchPathToCapabilities(relPath, graph);
    for (const node of capHits) {
      matchedCapNames.add(node.capability);
      const nodeRisk = node.risk || "tier2";
      risk = higherRisk(risk, nodeRisk);
      reasons.push(`${relPath}: matched capability ${node.capability} (${nodeRisk})`);
    }
    const ruleHit = matchPathRules(relPath, graph);
    if (ruleHit.risk) {
      risk = higherRisk(risk, ruleHit.risk);
      reasons.push(...ruleHit.reasons);
    }
    if (capHits.length === 0 && !ruleHit.risk) {
      risk = higherRisk(risk, "tier2");
      reasons.push(`${relPath}: unmatched path defaults conservatively to tier2`);
    }
    if (relPath.endsWith(".rs")) {
      const rustHit = inspectRustFileAST(root, relPath);
      risk = higherRisk(risk, rustHit.risk);
      reasons.push(...rustHit.reasons);
    } else if (/\.(ts|tsx|mts|js|mjs|cjs)$/.test(relPath)) {
      const tsHit = inspectTypeScriptImports(root, relPath);
      risk = higherRisk(risk, tsHit.risk);
      reasons.push(...tsHit.reasons);
    }
  }

  const goAst = inspectGoFilesAST(root, graphPath, targetPaths);
  risk = higherRisk(risk, goAst.maxRisk);
  for (const capName of goAst.matchedCapabilities) matchedCapNames.add(capName);
  reasons.push(...goAst.reasons);

  if (!risk) risk = "tier2";
  const matchedCapabilities = Array.from(matchedCapNames)
    .sort()
    .map((name) => capByName.get(name))
    .filter(Boolean);

  const ownerDocs = Array.from(new Set(matchedCapabilities.flatMap((c) => c.ownerDocs || []))).sort();
  const fastChecks = Array.from(new Set(matchedCapabilities.flatMap((c) => c.fastChecks || []))).sort();
  const approval = risk === "tier1" ? "required" : risk === "tier2" ? "review" : "autonomous";
  const requiredEvidence =
    risk === "tier1"
      ? ["unit", "integration", "contract", "security-review", "human-approval"]
      : risk === "tier2"
        ? ["unit", "contract", "coverage"]
        : ["lint", "visual-review"];

  return {
    risk,
    approval,
    paths: targetPaths,
    capabilities: matchedCapabilities.map((c) => c.capability),
    ownerDocs,
    fastChecks,
    requiredEvidence,
    reasons: Array.from(new Set(reasons)),
  };
};

const parseCliArgs = (argv) => {
  const args = [...argv];
  const command = args.shift();
  const option = (name, fallback = "") => {
    const idx = args.indexOf(name);
    if (idx >= 0) return args[idx + 1] ?? fallback;
    const prefix = `${name}=`;
    const eq = args.find((a) => a.startsWith(prefix));
    return eq ? eq.slice(prefix.length) : fallback;
  };
  const listOption = (name) => {
    const values = [];
    for (let i = 0; i < args.length; i += 1) {
      if (args[i] === name && args[i + 1]) values.push(args[i + 1]);
      else if (args[i].startsWith(`${name}=`)) values.push(args[i].slice(name.length + 1));
    }
    return values
      .flatMap((v) => v.split(","))
      .map((v) => v.trim())
      .filter(Boolean);
  };
  const has = (name) => args.includes(name);
  return { command, option, listOption, has };
};

const readJSON = (file) => JSON.parse(readFileSync(path.resolve(file), "utf8"));
const writeJSON = (file, value) => {
  const target = path.resolve(file);
  mkdirSync(path.dirname(target), { recursive: true });
  writeFileSync(target, `${JSON.stringify(value, null, 2)}\n`);
  return target;
};

const validateModel = (model, rootDir) => {
  const errors = [];
  if (model.schemaVersion !== "1.0") errors.push("schemaVersion must be 1.0");
  if (!model.objective) errors.push("objective is required");
  if (!/^[a-z][a-z0-9-]*$/.test(model.feature ?? "")) errors.push("feature must be kebab-case");
  if (!Array.isArray(model.commands) || model.commands.length === 0) errors.push("at least one command is required");
  for (const item of model.commands ?? []) {
    if (!item.requested?.endsWith(":requested") || !item.success?.endsWith(":success") || !item.failed?.endsWith(":failed")) {
      errors.push(`command ${item.action ?? "unknown"} requires requested/success/failed terminals`);
    }
  }
  if (!model.worker?.bounded || !(model.worker.maxAttempts > 0)) errors.push("worker must be bounded with positive maxAttempts");
  if (!model.fallback) errors.push("fallback is required");
  if (!model.conflictPolicy) errors.push("conflictPolicy is required");
  if (model.realtime && !model.projection) errors.push("realtime changes require a projection");

  const hasScope = (Array.isArray(model.paths) && model.paths.length > 0) || (Array.isArray(model.capabilities) && model.capabilities.length > 0);
  if (!hasScope) {
    errors.push("at least one of paths or capabilities is required");
  } else {
    const derived = deriveRisk({ root: rootDir, paths: model.paths || [], capabilities: model.capabilities || [] });
    if ((riskRank[model.risk] || 0) < (riskRank[derived.risk] || 0)) {
      errors.push(`declared risk ${model.risk || "<empty>"} is lower than path/AST derived risk ${derived.risk}`);
    }
  }
  if (model.risk === "tier1" && !model.requiredEvidence?.includes("human-approval")) {
    errors.push("tier1 requires human-approval evidence");
  }
  if (model.risk === "tier1" && model.approval !== "required") {
    errors.push("tier1 requires approval: required");
  }
  return errors;
};

const runGraphCommand = (rootDir, option, listOption, has) => {
  const { graph } = loadArchitectureGraph(rootDir);
  const capability = option("--capability");
  const pkg = option("--package");
  const queryPaths = listOption("--path");

  if (capability) {
    const found = (graph.capabilities || []).find((item) => item.capability === capability);
    if (!found) throw new Error(`unknown capability: ${capability}`);
    return found;
  }
  if (pkg) {
    const matches = (graph.capabilities || []).filter((item) =>
      [...(item.goPackages || []), ...(item.rustCrates || []), ...(item.tsPackages || [])].some(
        (candidate) => candidate === pkg || candidate.endsWith(`/${pkg}`)
      )
    );
    if (matches.length === 0) throw new Error(`no capability matched package: ${pkg}`);
    return matches.length === 1 ? matches[0] : { package: pkg, capabilities: matches };
  }
  if (queryPaths.length > 0) {
    return deriveRisk({ root: rootDir, paths: queryPaths });
  }
  if (has("--list")) {
    return (graph.capabilities || []).map((item) => ({
      capability: item.capability,
      risk: item.risk,
      owner: item.owner,
      paths: item.paths,
      ownerDocs: item.ownerDocs,
    }));
  }
  return graph;
};

const runCli = () => {
  const { command, option, listOption, has } = parseCliArgs(process.argv.slice(2));
  const rootDir = path.resolve(option("--project-dir", process.cwd()));
  const graphRoot = existsSync(path.join(rootDir, "tooling/agent_architecture_graph.json")) || existsSync(path.join(rootDir, "foundation/tooling/agent_architecture_graph.json")) ? rootDir : defaultRoot;

  if (command === "graph") {
    const out = runGraphCommand(graphRoot, option, listOption, has);
    process.stdout.write(`${JSON.stringify(out, null, 2)}\n`);
    return;
  }
  if (command === "risk") {
    const out = deriveRisk({
      root: graphRoot,
      paths: listOption("--paths").concat(listOption("--path")),
      capabilities: listOption("--capabilities").concat(listOption("--capability")),
      fromGit: has("--from-git"),
      baseRef: option("--base"),
    });
    process.stdout.write(`${JSON.stringify(out, null, 2)}\n`);
    return;
  }
  if (command === "plan") {
    const feature = option("--feature");
    const actions = listOption("--commands");
    const projection = option("--projection") || null;
    const derived = deriveRisk({
      root: graphRoot,
      paths: listOption("--paths").concat(listOption("--path")),
      capabilities: listOption("--capabilities").concat(listOption("--capability")),
      fromGit: has("--from-git"),
      baseRef: option("--base"),
    });
    const model = {
      schemaVersion: "1.0",
      objective: option("--objective", `Add ${feature} capability`),
      feature,
      risk: derived.risk,
      approval: derived.approval,
      paths: derived.paths,
      capabilities: derived.capabilities,
      riskReasons: derived.reasons,
      commands: actions.map((action) => ({
        action,
        requested: `${feature}:${action}:v1:requested`,
        success: `${feature}:${action}:v1:success`,
        failed: `${feature}:${action}:v1:failed`,
      })),
      projection,
      worker: { bounded: true, maxAttempts: Number(option("--max-attempts", "5")) },
      offline: has("--offline"),
      realtime: has("--realtime"),
      conflictPolicy: option("--conflict-policy", "server-version-wins"),
      fallback: option("--fallback", has("--realtime") ? "HTTP after WebSocket loss" : "controlled error"),
      invariants: ["MetadataPreserved", "TenantScopeStable", "ExactlyOneTerminalVisible", "IdempotentRetry", "BoundedWork", "FallbackRefinement"],
      requiredEvidence: derived.requiredEvidence,
    };
    const errors = validateModel(model, graphRoot);
    if (errors.length) throw new Error(errors.join("; "));
    const out = option("--out", path.join(rootDir, ".foundation/changes", `${feature}.json`));
    process.stdout.write(`[OK] change model: ${writeJSON(out, model)}\n`);
    return;
  }
  if (command === "check") {
    const file = option("--file");
    const errors = validateModel(readJSON(file), graphRoot);
    if (errors.length) throw new Error(errors.join("; "));
    process.stdout.write(`[OK] agent change model valid: ${path.resolve(file)}\n`);
    return;
  }
  if (command === "evidence") {
    const planFile = option("--plan");
    const plan = readJSON(planFile);
    const errors = validateModel(plan, graphRoot);
    if (errors.length) throw new Error(errors.join("; "));
    const evidence = {
      schemaVersion: "1.0",
      objective: plan.objective,
      risk: plan.risk,
      filesTouched: plan.paths || [],
      capabilities: plan.capabilities || [],
      riskReasons: plan.riskReasons || [],
      contractsChanged: plan.commands.map((item) => item.requested),
      invariants: plan.invariants,
      commandsRun: [],
      coverageBefore: {},
      coverageAfter: {},
      benchmarks: {},
      fallback: plan.fallback,
      knownGaps: [],
      requiredEvidence: plan.requiredEvidence,
    };
    const out = option("--out", path.join(path.dirname(path.resolve(planFile)), `${plan.feature}.evidence.json`));
    process.stdout.write(`[OK] evidence ledger: ${writeJSON(out, evidence)}\n`);
    return;
  }
  throw new Error("usage: agent_change.mjs graph|risk|plan|check|evidence [options]");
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
  runCli();
}
