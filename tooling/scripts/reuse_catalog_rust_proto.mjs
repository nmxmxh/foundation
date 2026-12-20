// Rust and protobuf extraction for the reuse catalog.
//
// Both extractors read source text line by line and track brace depth.
// They do not compile anything. They find public items, not every visible path:
// a Rust re-export can make an item public at a shorter path than the one listed.
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { basename, join, relative, sep } from "node:path";
import { cell } from "./reuse_catalog_ts.mjs";

const MAX_SIG_LINES = 12;
const posix = (p) => p.split(sep).join("/");

function walk(dir, ext, skip, out = []) {
  if (!existsSync(dir)) return out;
  for (const e of readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
    const full = join(dir, e.name);
    if (e.isDirectory()) {
      if (!skip.has(e.name) && !e.name.startsWith(".")) walk(full, ext, skip, out);
    } else if (e.name.endsWith(ext)) out.push(full);
  }
  return out;
}

const braceDelta = (line) => {
  const code = line.replace(/"(?:[^"\\]|\\.)*"/g, "").replace(/'(?:[^'\\]|\\.)'/g, "").replace(/\/\/.*$/, "");
  return (code.match(/{/g) ?? []).length - (code.match(/}/g) ?? []).length;
};

// splitTop splits on commas that are not inside brackets.
function splitTop(text) {
  const parts = [];
  let depth = 0;
  let cur = "";
  for (const ch of text) {
    if ("<([{".includes(ch)) depth++;
    if (">)]}".includes(ch)) depth--;
    if (ch === "," && depth === 0) {
      parts.push(cur);
      cur = "";
    } else cur += ch;
  }
  if (cur.trim()) parts.push(cur);
  return parts.map((p) => p.trim()).filter(Boolean);
}

// ---- Rust ----

function rustModulePath(crate, srcDir, file) {
  const rel = posix(relative(srcDir, file)).replace(/\.rs$/, "");
  const parts = rel.split("/").filter((p) => p !== "mod" && p !== "lib" && p !== "main");
  return [crate, ...parts].join("::");
}

// tightType keeps the spaces that carry meaning (dyn Trait, impl Fn, &'a mut T) and drops the rest.
const tightType = (t) => t.trim().replace(/\s+/g, " ").replace(/\s*([<>(),[\];&*]|->)\s*/g, "$1")
  .replace(/\b(dyn|impl|mut|const)(?=[A-Za-z_&(])/g, "$1 ").replace(/,([>)\]])/g, "$1").replace(/,$/, "");

function rustFingerprint(sig) {
  const open = sig.indexOf("(");
  if (open < 0) return "";
  let depth = 0;
  let close = open;
  for (let i = open; i < sig.length; i++) {
    if (sig[i] === "(") depth++;
    if (sig[i] === ")" && --depth === 0) {
      close = i;
      break;
    }
  }
  const params = splitTop(sig.slice(open + 1, close)).map((p) => p.trim()).filter(Boolean).map((p) => {
    if (/^&?\s*('\w+\s+)?(mut\s+)?self$/.test(p)) return p.replace(/\s+/g, " ").replace(/^& /, "&");
    if (/^(mut\s+)?self\s*:/.test(p)) return "self";
    const colon = p.indexOf(":");
    return tightType(colon >= 0 ? p.slice(colon + 1) : p);
  });
  const ret = /->\s*(.+?)\s*(where\b|$)/.exec(sig.slice(close + 1).replace(/[{;]\s*$/, ""))?.[1];
  return `(${params.join(",")})->${ret ? tightType(ret) : "()"}`;
}

const RUST_ITEM_RE = /^\s*pub\s+(?:(?:const|async|unsafe|extern\s+"[^"]*")\s+)*(fn|struct|enum|trait|type|const|static|union)\s+([A-Za-z_][A-Za-z0-9_]*)/;
const RUST_IMPL_RE = /^\s*impl\b(?:<[^>]*>)?\s+(?:[A-Za-z0-9_:<>, ]+\s+for\s+)?([A-Za-z_][A-Za-z0-9_]*)/;

// rustSignature reads an item header that may span lines. It stops at the first { or ; outside
// parentheses and brackets, so a body on the same line, or the next item, never joins the signature.
function rustSignature(lines, i) {
  const text = lines.slice(i, i + MAX_SIG_LINES).map((l) => l.trim()).join(" ");
  let depth = 0;
  for (let k = 0; k < text.length; k++) {
    const c = text[k];
    if (c === "(" || c === "[") depth++;
    else if (c === ")" || c === "]") depth--;
    else if ((c === "{" || c === ";") && depth <= 0) return text.slice(0, k).trim();
  }
  return text.trim();
}

// rustFileRows returns rows for the pub items of one file. It skips cfg(test) blocks.
function rustFileRows(root, crate, srcDir, file) {
  const lines = readFileSync(file, "utf8").split("\n");
  const module = rustModulePath(crate, srcDir, file);
  const rows = [];
  let depth = 0;
  let docs = [];
  let skipUntil = -1;
  let pendingTest = false;
  const impls = [];
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const trimmed = line.trim();
    if (skipUntil >= 0) {
      depth += braceDelta(line);
      if (depth <= skipUntil) skipUntil = -1;
      continue;
    }
    if (/^#\[cfg\(test\)\]/.test(trimmed)) pendingTest = true;
    if (pendingTest && /^(pub\s+)?mod\s+\w+\s*\{/.test(trimmed)) {
      skipUntil = depth;
      depth += braceDelta(line);
      pendingTest = false;
      if (depth <= skipUntil) skipUntil = -1;
      continue;
    }
    if (trimmed.startsWith("///")) docs.push(trimmed.replace(/^\/\/\/\s?/, ""));
    else if (!trimmed.startsWith("#[") && trimmed !== "") {
      const impl = RUST_IMPL_RE.exec(line);
      if (impl && trimmed.endsWith("{")) impls.push({ type: impl[1], depth });
      const item = RUST_ITEM_RE.exec(line);
      if (item) {
        const owner = impls.at(-1);
        const inImpl = owner && depth > owner.depth;
        if (item[1] !== "fn" || !inImpl || depth === owner.depth + 1) {
          const name = inImpl && item[1] === "fn" ? `${owner.type}::${item[2]}` : item[2];
          const sig = rustSignature(lines, i);
          const kind = inImpl && item[1] === "fn" ? "method" : item[1];
          rows.push({
            id: `rust:${module}#${name}`, lang: "rust", kind, module, name,
            signature: cell(sig), fingerprint: cell(item[1] === "fn" ? rustFingerprint(sig) : ""),
            summary: cell((docs.join(" ").split(/(?<=[.!?])\s/)[0]) ?? ""), file: posix(relative(root, file)),
            status: docs.some((d) => /deprecated/i.test(d)) || /#\[deprecated/.test(lines[i - 1] ?? "") ? "deprecated" : "built",
            detail: docs.join(" "),
          });
        }
      }
      if (!trimmed.startsWith("//")) docs = [];
      if (!trimmed.startsWith("#[")) pendingTest = false;
    }
    depth += braceDelta(line);
    while (impls.length && depth <= impls.at(-1).depth) impls.pop();
  }
  return rows;
}

const crateName = (crateDir) => {
  const text = readFileSync(join(crateDir, "Cargo.toml"), "utf8");
  const pkg = /\[package\][^[]*?\bname\s*=\s*"([^"]+)"/s.exec(text);
  return (pkg?.[1] ?? basename(crateDir)).replace(/-/g, "_");
};

// rustRows returns rows for each crate directory that has a Cargo.toml and a src directory.
export function rustRows(root, crateDirs) {
  const rows = [];
  for (const rel of crateDirs) {
    const dir = join(root, rel);
    const src = join(dir, "src");
    if (!existsSync(join(dir, "Cargo.toml")) || !existsSync(src)) continue;
    const crate = crateName(dir);
    for (const file of walk(src, ".rs", new Set(["tests", "benches", "examples", "target"]))) {
      rows.push(...rustFileRows(root, crate, src, file));
    }
  }
  return rows;
}

// ---- protobuf ----

const PROTO_BLOCK_RE = /^\s*(message|enum|service)\s+([A-Za-z_][A-Za-z0-9_]*)\s*\{/;
const PROTO_RPC_RE = /^\s*rpc\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(\s*(stream\s+)?([A-Za-z0-9_.]+)\s*\)\s*returns\s*\(\s*(stream\s+)?([A-Za-z0-9_.]+)\s*\)/;
const PROTO_FIELD_RE = /^\s*(?:(?:repeated|optional)\s+)?([A-Za-z0-9_.<>, ]+?)\s+[a-z_][A-Za-z0-9_]*\s*=\s*\d+/;

function protoFileRows(root, file) {
  const lines = readFileSync(file, "utf8").split("\n");
  const pkg = lines.map((l) => /^\s*package\s+([A-Za-z0-9_.]+)\s*;/.exec(l)?.[1]).find(Boolean) ?? "";
  const rows = [];
  const stack = [];
  let comments = [];
  let depth = 0;
  for (const line of lines) {
    const trimmed = line.trim();
    const block = PROTO_BLOCK_RE.exec(line);
    const rpc = PROTO_RPC_RE.exec(line);
    if (block) {
      const name = [...stack.filter((s) => s.kind !== "service").map((s) => s.name), block[2]].join(".");
      const row = {
        id: `proto:${pkg}#${name}`, lang: "proto", kind: block[1], module: pkg, name,
        signature: `${block[1]} ${name}`, fingerprint: "", summary: cell(comments.join(" ").split(/(?<=[.!?])\s/)[0]),
        file: posix(relative(root, file)), status: "built", fields: [], detail: comments.join(" "),
      };
      rows.push(row);
      stack.push({ kind: block[1], name: block[2], depth, row });
      // A one-line message such as "message Line { string memo = 1; }" carries its fields after the brace.
      if (block[1] === "message") {
        for (const part of line.slice(line.indexOf("{") + 1).split(";")) {
          const field = PROTO_FIELD_RE.exec(part);
          if (field && !/^\s*(option|reserved)\b/.test(part)) row.fields.push(field[1].replace(/\s+/g, ""));
        }
      }
    } else if (rpc && stack.at(-1)?.kind === "service") {
      const svc = stack.at(-1).name;
      const fp = `(${rpc[2] ? "stream " : ""}${rpc[3]})->(${rpc[4] ? "stream " : ""}${rpc[5]})`;
      rows.push({
        id: `proto:${pkg}#${svc}.${rpc[1]}`, lang: "proto", kind: "rpc", module: pkg, name: `${svc}.${rpc[1]}`,
        signature: cell(trimmed.replace(/[;{].*$/, "")), fingerprint: fp, summary: cell(comments.join(" ").split(/(?<=[.!?])\s/)[0]),
        file: posix(relative(root, file)), status: "built", detail: comments.join(" "),
      });
    } else if (stack.at(-1)?.kind === "message" && depth === stack.at(-1).depth + 1) {
      const field = PROTO_FIELD_RE.exec(line);
      if (field && !/^\s*(option|reserved)\b/.test(line)) stack.at(-1).row.fields.push(field[1].replace(/\s+/g, ""));
    }
    if (trimmed.startsWith("//")) comments.push(trimmed.replace(/^\/\/\s?/, ""));
    else if (trimmed !== "") comments = [];
    depth += braceDelta(line);
    while (stack.length && depth <= stack.at(-1).depth) stack.pop();
  }
  return rows.map(({ fields, ...r }) => (fields ? { ...r, fingerprint: cell(`{${[...fields].sort().join(",")}}`) } : r));
}

// protoRows returns rows for each .proto file under the given directories.
export function protoRows(root, protoDirs) {
  return protoDirs.flatMap((rel) => walk(join(root, rel), ".proto", new Set(["testprotos", "node_modules"])))
    .flatMap((file) => protoFileRows(root, file));
}
