#!/usr/bin/env node
/**
 * generate_frontend_commands.mjs
 *
 * Transforms the backend-authoritative route catalog into the per-app frontend
 * route registry consumed by `@ovasabi/runtime-transport` (createCommandBus /
 * createRouteRegistry).
 *
 * Source of truth: route_catalog.json, emitted by the app's Go route-catalog
 * command via `httpapi.MarshalRouteCatalog([]registry.HTTPRoute)`. Because the
 * catalog comes from the routes the server actually registers, this generator
 * never re-derives method/capability/permission (which would drift from
 * server-kit's catalog.go) and it automatically includes hand-registered,
 * non-event routes such as the transfer/upload routes.
 *
 * Output: a generated `RuntimeRoute[]` plus a typed `createAppRouteRegistry()`
 * helper and an `AppEventType` union. The app wires the registry into the
 * command bus itself (matching the "generate data, app wires the bus" split).
 *
 * Second output: `runtimeCodecs.ts`, the ts-proto codecs of each command, for
 * `createAppRuntime({ codecs })`. A command with a codec travels as protobuf.
 * It is written only when the generated types have encoders
 * (`outputEncodeMethods` in TS_PROTO_OPT).
 *
 * Protobuf is the default. A command without a codec fails `--check`, unless
 * command_exceptions.tsv beside the catalog lists it with a reason. A row that is
 * no longer true fails too, so the list can only shrink without a visible change.
 * Its columns are event_type, format, and reason. The format is `json`, or `own`
 * for a command that the app encodes as protobuf itself.
 *
 * Usage:
 *   node tooling/scripts/generate_frontend_commands.mjs [options]
 *
 * Options:
 *   --catalog <file>   Route catalog JSON. Default: docs/references/lifecycle/route_catalog.json
 *   --out <file>       Generated TypeScript. Default: frontend/src/generated/runtimeRoutes.ts
 *   --codecs <file>    Generated codecs. Default: runtimeCodecs.ts beside --out
 *   --types <dir>      ts-proto output. Default: types/protos beside the folder of --out
 *   --exceptions <file> Accepted exceptions. Default: command_exceptions.tsv beside --catalog
 *   --accept-json <reason>  List every command that has no codec and no row as JSON, with this
 *                      reason. For a project that adopts the rule. Review the result.
 *   --package <name>   runtime-transport import specifier. Default: @ovasabi/runtime-transport
 *   --check            Fail if the output is missing or stale (CI mode).
 *   --help             Print this message.
 */

import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import process from "node:process";

// 1.1 adds the optional request and response messages.
const SUPPORTED_SCHEMAS = ["1.0", "1.1"];
const DEFAULT_CATALOG = "docs/references/lifecycle/route_catalog.json";
const DEFAULT_OUT = "frontend/src/generated/runtimeRoutes.ts";
const EXCEPTIONS_HEADER = `# Commands that do not travel through a generated protobuf codec, and why.
# Protobuf is the default. Remove a row when its command is converted.
# format: json, or own (the app encodes the command as protobuf itself)
# event_type\tformat\treason
`;
const DEFAULT_PACKAGE = "@ovasabi/runtime-transport";

function main() {
  const args = parseArgs(process.argv.slice(2));
  if (args.help) {
    printHelp();
    return;
  }
  const catalogPath = path.resolve(args.catalog ?? DEFAULT_CATALOG);
  const outPath = path.resolve(args.out ?? DEFAULT_OUT);
  const pkg = args.package ?? DEFAULT_PACKAGE;
  const codecsPath = path.resolve(args.codecs ?? path.join(path.dirname(outPath), "runtimeCodecs.ts"));
  const typesPath = path.resolve(args.types ?? path.join(path.dirname(outPath), "..", "types", "protos"));

  if (!existsSync(catalogPath)) {
    // No catalog yet (e.g. Foundation core, or an app before its first route
    // emit). Mirror the prototype generator: it is only a failure in --check
    // mode when an output already exists and would now be stale/orphaned.
    if (args.check && existsSync(outPath)) {
      fail(`route catalog missing but generated output exists: ${rel(outPath)}\n  run the app route-catalog command, then: make generate-contracts`);
    }
    console.log(`[SKIP] route catalog not found: ${rel(catalogPath)}`);
    return;
  }

  const catalog = loadCatalog(catalogPath);
  const codecs = renderCodecs(catalog, rel(catalogPath), typesPath, codecsPath);
  const exceptionsPath = path.resolve(args.exceptions ?? path.join(path.dirname(catalogPath), "command_exceptions.tsv"));
  const withCodec = new Set(codecs === null ? [] : catalog.routes.filter(isTyped).map((route) => route.event_type));
  const exceptions = loadExceptions(exceptionsPath);
  if (args.acceptJson && !args.check) {
    acceptJson(catalog, withCodec, exceptions, exceptionsPath, args.acceptJson);
  }
  const problems = exceptionProblems(catalog, withCodec, exceptions);
  const content = render(catalog, pkg, rel(catalogPath), exceptions);

  if (args.check) {
    if (!existsSync(outPath)) {
      fail(`frontend route registry missing: ${rel(outPath)}\n  run: make generate-contracts`);
    }
    if (readFileSync(outPath, "utf8") !== content) {
      fail(`frontend route registry is stale: ${rel(outPath)}\n  run: make generate-contracts`);
    }
    const hasTypes = catalog.routes.some(isTyped);
    const current = existsSync(codecsPath) ? readFileSync(codecsPath, "utf8") : undefined;
    if (codecs !== null && current !== codecs && (hasTypes || current !== undefined)) {
      fail(`frontend command codecs are missing or stale: ${rel(codecsPath)}\n  run: make generate-contracts`);
    }
    if (problems.length > 0) {
      fail(`${problems.length} command format problems. Protobuf is the default (${rel(exceptionsPath)}):\n${problems.join("\n")}`);
    }
    console.log(`[OK] frontend route registry current: ${rel(outPath)}`);
    const count = (format) => [...exceptions.values()].filter((row) => row.format === format).length;
    console.log(`[OK] command formats: ${withCodec.size} protobuf, ${count("own")} with their own codec, ${count("json")} JSON`);
    return;
  }

  mkdirSync(path.dirname(outPath), { recursive: true });
  writeFileSync(outPath, content);
  console.log(`[OK] generated ${catalog.routes.length} routes at ${rel(outPath)}`);
  for (const problem of problems) {
    console.warn(`[WARN]${problem}`);
  }
  if (codecs === null) {
    console.log("[SKIP] command codecs: the generated types have no encoders. Set TS_PROTO_OPT in Makefile.local");
    return;
  }
  writeFileSync(codecsPath, codecs);
  console.log(`[OK] generated command codecs at ${rel(codecsPath)}`);
}

function isTyped(route) {
  return Boolean(route.request && route.response);
}

function loadExceptions(file) {
  const rows = new Map();
  if (!existsSync(file)) {
    return rows;
  }
  for (const [index, line] of readFileSync(file, "utf8").split(/\r?\n/).entries()) {
    if (line.trim() === "" || line.startsWith("#")) {
      continue;
    }
    const [eventType, format, reason] = line.split("\t").map((value) => value.trim());
    if (!eventType || !["json", "own"].includes(format) || !reason || rows.has(eventType)) {
      fail(`${rel(file)}:${index + 1} must be one row for each command: event_type, json or own, and a reason`);
    }
    rows.set(eventType, { format, reason });
  }
  return rows;
}

function exceptionProblems(catalog, withCodec, exceptions) {
  const known = new Set(catalog.routes.map((route) => route.event_type));
  const problems = [];
  for (const eventType of uniqueSorted(known)) {
    if (!withCodec.has(eventType) && !exceptions.has(eventType)) {
      problems.push(`  ${eventType} has no protobuf codec. Give its route message types, or list it with a reason`);
    }
  }
  for (const eventType of exceptions.keys()) {
    if (withCodec.has(eventType)) {
      problems.push(`  ${eventType} has a codec now. Remove its row`);
    } else if (!known.has(eventType)) {
      problems.push(`  ${eventType} is not a route. Remove its row`);
    }
  }
  return problems;
}

function acceptJson(catalog, withCodec, exceptions, file, reason) {
  const events = uniqueSorted(catalog.routes.map((route) => route.event_type));
  const added = events.filter((eventType) => !withCodec.has(eventType) && !exceptions.has(eventType));
  if (added.length === 0) {
    return;
  }
  if (/[\t\r\n]/.test(reason)) {
    fail("--accept-json needs a reason on one line");
  }
  const start = existsSync(file) ? readFileSync(file, "utf8").replace(/\n*$/, "\n") : EXCEPTIONS_HEADER;
  writeFileSync(file, `${start}${added.map((eventType) => `${eventType}\tjson\t${reason}\n`).join("")}`);
  for (const eventType of added) {
    exceptions.set(eventType, { format: "json", reason });
  }
  console.log(`[OK] listed ${added.length} commands as JSON in ${rel(file)}`);
}

function loadCatalog(catalogPath) {
  let parsed;
  try {
    parsed = JSON.parse(readFileSync(catalogPath, "utf8"));
  } catch (error) {
    fail(`route catalog is not valid JSON: ${rel(catalogPath)}\n  ${error.message}`);
  }
  if (!SUPPORTED_SCHEMAS.includes(parsed.schema_version)) {
    fail(`route catalog schema ${parsed.schema_version} is unsupported (want ${SUPPORTED_SCHEMAS.join(" or ")})`);
  }
  const routes = Array.isArray(parsed.routes) ? parsed.routes : [];
  for (const route of routes) {
    validateRoute(route, catalogPath);
  }
  validateUniqueEventTypes(routes, catalogPath);
  return { schemaVersion: parsed.schema_version, routes };
}

// createRouteRegistry indexes routes by event type and throws on a duplicate
// while building — so a catalog naming one event twice generates a file that
// takes down every dispatch in the browser the moment it is imported, and the
// error surfaces in a test run or a user's console rather than here. Refuse to
// write it. The Go side removes the ordinary cause (a stated route and the
// fallback derived from the same event); this catches whatever reached the
// artifact anyway, including a hand-edited catalog.
function validateUniqueEventTypes(routes, catalogPath) {
  const seen = new Map();
  const conflicts = [];
  for (const route of routes) {
    const first = seen.get(route.event_type);
    if (first) {
      conflicts.push(`  ${route.event_type}: ${first} and ${route.method} ${route.path}`);
      continue;
    }
    seen.set(route.event_type, `${route.method} ${route.path}`);
  }
  if (conflicts.length > 0) {
    fail(
      `route catalog names an event type more than once in ${rel(catalogPath)}; ` +
        `the generated registry cannot be built from it:\n${conflicts.sort().join("\n")}`,
    );
  }
}

const PERMISSIONS = new Set(["view", "write", "admin"]);

function validateRoute(route, catalogPath) {
  for (const field of ["method", "path", "event_type", "permission"]) {
    if (typeof route[field] !== "string" || route[field].trim() === "") {
      fail(`route in ${rel(catalogPath)} is missing "${field}": ${JSON.stringify(route)}`);
    }
  }
  if (!PERMISSIONS.has(route.permission)) {
    fail(`route ${route.event_type} has invalid permission "${route.permission}" (want view|write|admin)`);
  }
}

function render(catalog, pkg, sourceLabel, exceptions) {
  const lines = [];
  lines.push("// Code generated by generate_frontend_commands.mjs. DO NOT EDIT.");
  lines.push(`// Source: ${sourceLabel} (schema ${catalog.schemaVersion})`);
  lines.push("");
  lines.push(`import { createRouteRegistry, type RouteRegistry, type RuntimeRoute } from "${pkg}";`);
  lines.push("");

  if (catalog.routes.length === 0) {
    lines.push("export const runtimeRoutes: readonly RuntimeRoute[] = [] as const;");
    lines.push("");
    lines.push("export type AppEventType = never;");
  } else {
    lines.push("export const runtimeRoutes: readonly RuntimeRoute[] = [");
    for (const route of catalog.routes) {
      lines.push(`  ${renderRoute(route, exceptions.get(route.event_type)?.format === "json")},`);
    }
    lines.push("] as const;");
    lines.push("");
    lines.push("export type AppEventType =");
    const eventTypes = uniqueSorted(catalog.routes.map((route) => route.event_type));
    eventTypes.forEach((eventType, index) => {
      const suffix = index === eventTypes.length - 1 ? ";" : "";
      lines.push(`  | ${JSON.stringify(eventType)}${suffix}`);
    });
  }

  lines.push("");
  lines.push("export const createAppRouteRegistry = (): RouteRegistry =>");
  lines.push("  createRouteRegistry(runtimeRoutes as RuntimeRoute[]);");
  lines.push("");
  return lines.join("\n");
}

// Returns null when the app generates its types without encoders. One type without
// an encoder among types that have one is a stale or missing file, and fails.
function renderCodecs(catalog, sourceLabel, typesPath, codecsPath) {
  const typed = catalog.routes
    .filter(isTyped)
    .map((route) => ({ route, request: messageRef(route.request), response: messageRef(route.response) }));
  const messages = typed.flatMap(({ request, response }) => [request, response]);
  const missing = messages.filter((message) => !hasEncoder(typesPath, message));
  if (messages.length > 0 && missing.length === messages.length) {
    return null;
  }
  if (missing.length > 0) {
    fail(`no encoder for ${missing[0].name} in ${rel(path.join(typesPath, `${missing[0].file}.ts`))}\n  run: make proto-ts`);
  }

  const lines = [];
  lines.push("// Code generated by generate_frontend_commands.mjs. DO NOT EDIT.");
  lines.push(`// Source: ${sourceLabel} (schema ${catalog.schemaVersion})`);
  lines.push("");
  const base = path.relative(path.dirname(codecsPath), typesPath).split(path.sep).join("/");
  const prefix = base.startsWith(".") ? base : `./${base}`;
  for (const file of uniqueSorted(messages.map((message) => message.file))) {
    lines.push(`const ${alias(file)} = () => import("${prefix}/${file}");`);
  }
  lines.push("");
  lines.push("/** The request and answer types of each command that accepts protobuf. Each file loads on first use. */");
  if (typed.length === 0) {
    lines.push("export const runtimeCodecs = {};");
  } else {
    lines.push("export const runtimeCodecs = {");
    for (const { route, request, response } of typed) {
      const load =
        request.file === response.file
          ? `${alias(request.file)}().then((m) => ({ request: m.${request.name}, response: m.${response.name} }))`
          : `Promise.all([${alias(request.file)}(), ${alias(response.file)}()]).then(([a, b]) => ({ request: a.${request.name}, response: b.${response.name} }))`;
      lines.push(`  ${JSON.stringify(route.event_type)}: () => ${load},`);
    }
    // Not `satisfies CommandCodecs`: that widens each message type to unknown. createAppRuntime checks the shape.
    lines.push("};");
  }
  lines.push("");
  return lines.join("\n");
}

// ts-proto writes tax/v1/tax.proto to tax/v1/tax.ts, and the nested message A.B as A_B.
function messageRef(message) {
  if (!/^[\w/.-]+\.proto$/.test(message.file ?? "") || !/^[\w.]+$/.test(message.name ?? "")) {
    fail(`route catalog has an invalid message: ${JSON.stringify(message)}`);
  }
  return { file: message.file.replace(/\.proto$/, ""), name: message.name.replaceAll(".", "_") };
}

function hasEncoder(typesPath, { file, name }) {
  const target = path.join(typesPath, `${file}.ts`);
  if (!existsSync(target)) {
    return false;
  }
  const start = readFileSync(target, "utf8").split(new RegExp(`^export const ${name}\\b`, "m"))[1];
  return start !== undefined && /^\s+encode\(/m.test(start.split(/^};/m)[0]);
}

function alias(file) {
  return file.replace(/\W/g, "_");
}

function renderRoute(route, json) {
  const fields = [
    `method: ${JSON.stringify(route.method)}`,
    `path: ${JSON.stringify(route.path)}`,
    `eventType: ${JSON.stringify(route.event_type)}`,
    `requiredCapability: ${JSON.stringify(route.required_capability ?? "")}`,
    `permission: ${JSON.stringify(route.permission)}`,
    ...(json ? ["json: true"] : []),
  ];
  return `{ ${fields.join(", ")} }`;
}

function uniqueSorted(values) {
  return Array.from(new Set(values)).sort();
}

function parseArgs(argv) {
  const args = {};
  for (let index = 0; index < argv.length; index += 1) {
    const arg = argv[index];
    switch (arg) {
      case "--catalog":
        args.catalog = requireValue(argv, ++index, arg);
        break;
      case "--out":
        args.out = requireValue(argv, ++index, arg);
        break;
      case "--codecs":
        args.codecs = requireValue(argv, ++index, arg);
        break;
      case "--types":
        args.types = requireValue(argv, ++index, arg);
        break;
      case "--exceptions":
        args.exceptions = requireValue(argv, ++index, arg);
        break;
      case "--accept-json":
        args.acceptJson = requireValue(argv, ++index, arg);
        break;
      case "--package":
        args.package = requireValue(argv, ++index, arg);
        break;
      case "--check":
        args.check = true;
        break;
      case "--help":
      case "-h":
        args.help = true;
        break;
      default:
        fail(`unknown option: ${arg}`);
    }
  }
  return args;
}

function requireValue(argv, index, flag) {
  const value = argv[index];
  if (value === undefined || value.startsWith("--")) {
    fail(`${flag} requires a value`);
  }
  return value;
}

function rel(target) {
  return path.relative(process.cwd(), target) || path.basename(target);
}

function fail(message) {
  console.error(`[FAIL] ${message}`);
  process.exit(1);
}

function printHelp() {
  const text = readFileSync(new URL(import.meta.url), "utf8");
  const banner = text.slice(text.indexOf("/**"), text.indexOf("*/") + 2);
  console.log(banner.replace(/^\/\*\*?|\*\/$/g, "").replace(/^ \* ?/gm, ""));
}

main();
