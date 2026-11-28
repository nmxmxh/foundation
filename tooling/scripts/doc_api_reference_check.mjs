#!/usr/bin/env node
// Fails when an agent-facing document names a server-kit identifier that does
// not exist.
//
// Agents copy names from AGENTS.md, the glossary, and the recipes. A name that
// was renamed or never built sends them to an API that is not there; the
// 2026-11-28 audit found `auth.OrgIDFromContext` in the mandatory rules of
// every app. This check resolves each `pkg.Name` reference, in prose or in a
// code block, against the exported Go identifiers of server-kit/go/<pkg>.
//
// Some server-kit package names also name a standard-library or common module
// package (errors, gRPC metadata, go-redis). For those, identifiers known to
// belong to the other package are skipped; every other name is checked.
//
// Usage: node tooling/scripts/doc_api_reference_check.mjs [repo-root]
import { readFileSync, readdirSync, existsSync, statSync } from "node:fs";
import { join, relative } from "node:path";

const root = process.argv[2] ?? process.cwd();
const kit = join(root, "server-kit/go");

const DOCS = [
  "AGENTS.md",
  "templates/AGENTS.md",
  "templates/README.md",
  "docs/foundation_glossary.md",
  "docs/api_surface_index.md",
  "docs/foundation_guide.md",
  "docs/state_event_model.md",
  "docs/foundation_quick_start.md",
  "docs/foundation_architecture_contract.md",
  "docs/agent_operating_contract.md",
];
const DOC_DIRS = ["docs/recipes"];

// Identifiers that belong to a same-named standard-library or common package.
const FOREIGN = {
  errors: ["New", "Is", "As", "Unwrap", "Join", "ErrUnsupported"],
  metadata: ["FromIncomingContext", "FromOutgoingContext", "NewIncomingContext", "NewOutgoingContext", "AppendToOutgoingContext", "Pairs", "MD", "New", "Join"],
  redis: ["NewClient", "NewClusterClient", "NewUniversalClient", "Nil", "Options", "Client", "UniversalClient", "XAddArgs", "Z"],
  database: [],
};
const isForeign = (pkg, name) => (FOREIGN[pkg] ?? []).includes(name);

/** Exported identifiers, including methods and fields, of one package. */
const exportsOf = new Map();
const loadExports = (pkg) => {
  if (exportsOf.has(pkg)) return exportsOf.get(pkg);
  const dir = join(kit, pkg);
  const names = new Set();
  for (const file of readdirSync(dir)) {
    if (!file.endsWith(".go") || file.endsWith("_test.go")) continue;
    const src = readFileSync(join(dir, file), "utf8");
    for (const m of src.matchAll(/^func (?:\([^)]*\) )?([A-Z]\w*)/gm)) names.add(m[1]);
    for (const m of src.matchAll(/^(?:type|var|const) ([A-Z]\w*)/gm)) names.add(m[1]);
    for (const m of src.matchAll(/^\t([A-Z]\w*)\b/gm)) names.add(m[1]); // grouped decls and fields
  }
  exportsOf.set(pkg, names);
  return names;
};

const packages = new Set(
  readdirSync(kit).filter((d) => statSync(join(kit, d)).isDirectory() && readdirSync(join(kit, d)).some((f) => f.endsWith(".go"))),
);

const files = [...DOCS.map((d) => join(root, d)).filter(existsSync)];
for (const dir of DOC_DIRS) {
  const abs = join(root, dir);
  if (!existsSync(abs)) continue;
  for (const f of readdirSync(abs)) if (f.endsWith(".md")) files.push(join(abs, f));
}

const failures = [];
let checked = 0;
for (const file of files) {
  const lines = readFileSync(file, "utf8").split("\n");
  lines.forEach((line, i) => {
    for (const m of line.matchAll(/(server-kit\/go\/)?\b([a-z][a-z0-9]*)\.([A-Z]\w*)\b/g)) {
      const [, qualified, pkg, name] = m;
      if (!packages.has(pkg)) continue;
      if (!qualified && isForeign(pkg, name)) continue;
      checked += 1;
      if (!loadExports(pkg).has(name)) failures.push(`${relative(root, file)}:${i + 1}: ${pkg}.${name} is not exported by server-kit/go/${pkg}`);
    }
  });
}

if (failures.length > 0) {
  console.error(failures.join("\n"));
  console.error(`[FAIL] ${failures.length} of ${checked} server-kit references do not exist`);
  process.exit(1);
}
console.log(`[OK] ${checked} server-kit references in ${files.length} agent-facing documents resolve`);
