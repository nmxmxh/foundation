// TypeScript and token extraction for the reuse catalog.
//
// The extractor parses syntax only. It does not type-check. Rows carry the
// same columns as reuse_catalog_go.go. Package mode keeps only names that the
// package exports map makes public. App mode keeps every exported name.
import { existsSync, readFileSync, readdirSync, statSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join, relative, resolve, sep } from "node:path";
import { pathToFileURL } from "node:url";

export const MAX_CELL = 200;
const MAX_REEXPORT_DEPTH = 32;
const SKIP_DIRS = new Set(["node_modules", "dist", "build", "generated", "target", "__tests__", "test", "tests"]);
const SOURCE_RE = /\.(ts|tsx|mts|cts)$/;
const SKIP_FILE_RE = /(\.d\.ts|\.test\.tsx?|\.spec\.tsx?|\.bench\.tsx?|\.profile\.test\.tsx?|\.stories\.tsx?)$/;

export const cell = (text) => {
  const flat = String(text ?? "").replace(/[\t\r\n]+/g, " ").replace(/\s+/g, " ").trim();
  return flat.length > MAX_CELL ? `${flat.slice(0, MAX_CELL - 3)}...` : flat;
};

const posix = (path) => path.split(sep).join("/");

// loadTypeScript finds the typescript package in the first package that has it.
export function loadTypeScript(searchDirs) {
  for (const dir of searchDirs) {
    const manifest = join(dir, "package.json");
    if (!existsSync(manifest)) continue;
    try {
      return createRequire(manifest)("typescript");
    } catch {
      // Try the next package.
    }
  }
  throw new Error("typescript is not installed in any Foundation package. Run: make install-ts-deps");
}

// resolveSpecifier maps a relative import to a source file, or returns null.
function resolveSpecifier(fromFile, spec) {
  if (!spec.startsWith(".")) return null;
  const base = resolve(dirname(fromFile), spec);
  const stem = base.replace(/\.(js|jsx|mjs|ts|tsx)$/, "");
  const tries = [base, `${stem}.ts`, `${stem}.tsx`, join(base, "index.ts"), join(base, "index.tsx")];
  return tries.find((p) => existsSync(p) && statSync(p).isFile()) ?? null;
}

function parse(ts, file) {
  const text = readFileSync(file, "utf8");
  const kind = file.endsWith(".tsx") ? ts.ScriptKind.TSX : ts.ScriptKind.TS;
  return ts.createSourceFile(file, text, ts.ScriptTarget.Latest, true, kind);
}

// entryFiles reads the package exports map. It returns [subpath, absolute file] pairs.
function entryFiles(pkgDir, pkg) {
  const exportsMap = typeof pkg.exports === "string" ? { ".": pkg.exports } : (pkg.exports ?? { ".": pkg.main ?? "./src/index.ts" });
  const pairs = [];
  for (const [sub, target] of Object.entries(exportsMap).sort(([a], [b]) => a.localeCompare(b))) {
    const file = typeof target === "string" ? target : (target.import ?? target.default ?? target.types);
    if (typeof file === "string" && SOURCE_RE.test(file)) pairs.push([sub, resolve(pkgDir, file)]);
  }
  return pairs;
}

// publicNames follows export-star and named re-exports from each entry.
// It returns a map of file to { module, names }, where names "*" means all exports.
export function publicNames(ts, pkgDir) {
  const pkg = JSON.parse(readFileSync(join(pkgDir, "package.json"), "utf8"));
  const out = new Map();
  // merge records names for file and reports whether anything new became public.
  const merge = (file, module, names) => {
    const prior = out.get(file);
    if (!prior) {
      out.set(file, { module, names: names === "*" ? "*" : new Set(names) });
      return true;
    }
    if (prior.names === "*") return false;
    if (names === "*") {
      prior.names = "*";
      return true;
    }
    const before = prior.names.size;
    for (const n of names) prior.names.add(n);
    return prior.names.size !== before;
  };
  const visit = (file, module, names, depth) => {
    if (!file || depth > MAX_REEXPORT_DEPTH || !merge(file, module, names)) return;
    // A file reached through a named re-export forwards only those names.
    const narrow = (list) => (names === "*" ? list : (list === "*" ? [...names] : list.filter((n) => names.has(n))));
    for (const stmt of parse(ts, file).statements) {
      if (!ts.isExportDeclaration(stmt) || !stmt.moduleSpecifier) continue;
      const target = resolveSpecifier(file, stmt.moduleSpecifier.text);
      if (!stmt.exportClause) visit(target, module, narrow("*"), depth + 1);
      else if (ts.isNamedExports(stmt.exportClause)) {
        visit(target, module, narrow(stmt.exportClause.elements.map((e) => (e.propertyName ?? e.name).text)), depth + 1);
      }
    }
  };
  for (const [sub, file] of entryFiles(pkgDir, pkg)) {
    visit(file, sub === "." ? pkg.name : `${pkg.name}/${sub.replace(/^\.\//, "")}`, "*", 0);
  }
  return out;
}

const hasExport = (ts, node) => (ts.getCombinedModifierFlags(node) & ts.ModifierFlags.Export) !== 0;

function jsDocOf(ts, node) {
  const docs = ts.getJSDocCommentsAndTags(node).filter((d) => ts.isJSDoc(d));
  const last = docs.at(-1);
  if (!last) return { summary: "", deprecated: false, detail: "" };
  const text = ts.getTextOfJSDocComment(last.comment) ?? "";
  const deprecated = (last.tags ?? []).some((t) => t.tagName.text === "deprecated");
  const first = text.split(/\n\s*\n/)[0].split(/(?<=[.!?])\s/)[0];
  return { summary: first, deprecated, detail: text };
}

// typeFingerprint drops member names from object types and sorts the members.
function typeFingerprint(ts, typeNode) {
  if (!typeNode) return "unknown";
  if (ts.isTypeLiteralNode(typeNode)) {
    const members = typeNode.members.map((m) => `${m.questionToken ? "?" : ""}${cell(m.type?.getText() ?? "unknown").replace(/\s/g, "")}`);
    return `{${members.sort().join(",")}}`;
  }
  return cell(typeNode.getText()).replace(/\s/g, "");
}

function fnShape(ts, fn) {
  const params = fn.parameters.map((p) => `${p.dotDotDotToken ? "..." : ""}${p.questionToken || p.initializer ? "?" : ""}${typeFingerprint(ts, p.type)}`);
  const ret = fn.type ? typeFingerprint(ts, fn.type) : "?";
  const paramText = fn.parameters.map((p) => p.getText()).join(", ");
  return { fingerprint: `(${params.join(",")})->${ret}`, signature: `(${paramText})${fn.type ? `: ${fn.type.getText()}` : ""}` };
}

const containsJsx = (ts, node) => {
  let found = false;
  const walk = (n) => {
    if (found) return;
    if (ts.isJsxElement(n) || ts.isJsxSelfClosingElement(n) || ts.isJsxFragment(n)) found = true;
    else ts.forEachChild(n, walk);
  };
  walk(node);
  return found;
};

function fnKind(ts, name, fn, file) {
  if (/^use[A-Z0-9]/.test(name)) return "hook";
  if (/^[A-Z]/.test(name) && (file.endsWith(".tsx") || containsJsx(ts, fn))) return "component";
  return "function";
}

// unwrapFn returns the function inside memo(...), forwardRef(...), or a plain function value.
function unwrapFn(ts, init) {
  if (!init) return null;
  if (ts.isArrowFunction(init) || ts.isFunctionExpression(init)) return init;
  if (ts.isCallExpression(init)) return init.arguments.map((a) => unwrapFn(ts, a)).find(Boolean) ?? null;
  if (ts.isAsExpression(init) || ts.isSatisfiesExpression?.(init) || ts.isParenthesizedExpression(init)) return unwrapFn(ts, init.expression);
  return null;
}

function declRows(ts, stmt, file) {
  const named = (name, kind, signature, fingerprint, docNode) => ({ name, kind, signature, fingerprint, ...jsDocOf(ts, docNode) });
  if (ts.isFunctionDeclaration(stmt) && stmt.name) {
    const shape = fnShape(ts, stmt);
    return [named(stmt.name.text, fnKind(ts, stmt.name.text, stmt, file), `function ${stmt.name.text}${shape.signature}`, shape.fingerprint, stmt)];
  }
  if (ts.isVariableStatement(stmt)) {
    return stmt.declarationList.declarations.filter((d) => ts.isIdentifier(d.name)).map((d) => {
      const fn = unwrapFn(ts, d.initializer);
      if (fn) {
        const shape = fnShape(ts, fn);
        return named(d.name.text, fnKind(ts, d.name.text, fn, file), `const ${d.name.text} = ${shape.signature} =>`, shape.fingerprint, stmt);
      }
      const typeText = d.type ? d.type.getText() : "";
      return named(d.name.text, "const", `const ${d.name.text}${typeText ? `: ${typeText}` : ""}`, typeText ? typeFingerprint(ts, d.type) : "", stmt);
    });
  }
  if (ts.isClassDeclaration(stmt) && stmt.name) return [named(stmt.name.text, "class", `class ${stmt.name.text}`, "", stmt)];
  if (ts.isInterfaceDeclaration(stmt)) {
    const members = stmt.members.map((m) => m.name?.getText() ?? "").filter(Boolean).sort();
    return [named(stmt.name.text, "interface", `interface ${stmt.name.text}`, `{${members.join(",")}}`, stmt)];
  }
  if (ts.isTypeAliasDeclaration(stmt)) return [named(stmt.name.text, "type", `type ${stmt.name.text} = ${stmt.type.getText()}`, typeFingerprint(ts, stmt.type), stmt)];
  if (ts.isEnumDeclaration(stmt)) return [named(stmt.name.text, "enum", `enum ${stmt.name.text}`, "", stmt)];
  return [];
}

// fileRows returns rows for the exported declarations of one file.
export function fileRows(ts, root, file, module, allowed) {
  const rel = posix(relative(root, file));
  const rows = [];
  for (const stmt of parse(ts, file).statements) {
    if (!hasExport(ts, stmt)) continue;
    for (const d of declRows(ts, stmt, file)) {
      if (allowed !== "*" && !allowed.has(d.name)) continue;
      rows.push({
        id: `ts:${module}#${d.name}`, lang: "ts", kind: d.kind, module, name: d.name,
        signature: cell(d.signature), fingerprint: cell(d.fingerprint), summary: cell(d.summary),
        file: rel, status: d.deprecated ? "deprecated" : "built", detail: d.detail,
      });
    }
  }
  return rows;
}

// packageRows returns rows for the public surface of one TypeScript package.
export function packageRows(ts, root, pkgRel) {
  const pkgDir = join(root, pkgRel);
  if (!existsSync(join(pkgDir, "package.json"))) return [];
  const rows = [];
  for (const [file, { module, names }] of publicNames(ts, pkgDir)) {
    if (SKIP_FILE_RE.test(file)) continue;
    rows.push(...fileRows(ts, root, file, module, names));
  }
  return rows;
}

// sourceFiles lists handwritten TypeScript files under dir, in sorted order.
export function sourceFiles(dir, skipRel = new Set(), base = dir) {
  if (!existsSync(dir)) return [];
  const out = [];
  for (const entry of readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      if (!SKIP_DIRS.has(entry.name) && !entry.name.startsWith(".")) out.push(...sourceFiles(full, skipRel, base));
    } else if (SOURCE_RE.test(entry.name) && !SKIP_FILE_RE.test(entry.name) && !skipRel.has(posix(relative(base, full)))) {
      out.push(full);
    }
  }
  return out;
}

// flatten turns a nested token object into [path, value] pairs.
function flatten(value, prefix, out, depth = 0) {
  if (depth > 8) return out;
  if (value && typeof value === "object" && !Array.isArray(value)) {
    for (const key of Object.keys(value).sort()) flatten(value[key], prefix ? `${prefix}.${key}` : key, out, depth + 1);
  } else if (typeof value === "string" || typeof value === "number") {
    out.push([prefix, String(value)]);
  }
  return out;
}

export const normalizeTokenValue = (value) => String(value).toLowerCase().replace(/\s+/g, "");

// tokenRows loads the runtime-free token module and returns one row per leaf token.
export async function tokenRows(root, tokensRel, module) {
  const file = join(root, tokensRel);
  if (!existsSync(file)) return [];
  const mod = await import(pathToFileURL(file).href);
  const varFor = new Map(flatten(mod.minimalVars ?? {}, "", []));
  return flatten(mod.minimalBaseTheme ?? {}, "", []).map(([path, value]) => {
    const cssVar = /var\((--[a-z0-9-]+)/.exec(varFor.get(path) ?? "")?.[1] ?? "";
    return {
      id: `token:${module}#${path}`, lang: "token", kind: "token", module, name: path,
      signature: cell(value), fingerprint: cell(normalizeTokenValue(value)),
      summary: cssVar ? `CSS variable ${cssVar}; use minimalVars.${path}` : "", file: posix(tokensRel), status: "built",
    };
  });
}
