// Fleet report for the reuse catalog.
//
// The report scans the handwritten frontend code of each app. It finds names
// that shadow Foundation exports, intent clusters (one canonical verb and noun
// family across apps), and style literals that bypass the design tokens.
// It is a report, not a gate. Promotion into Foundation is a human decision.
import { existsSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { dirname, join, relative, resolve, sep } from "node:path";
import { COLUMNS, intentKey, loadLexicon, readTsv, tsSearchDirs } from "./reuse_catalog.mjs";
import { fileRows, loadTypeScript, sourceFiles } from "./reuse_catalog_ts.mjs";

const MAX_LISTED = 40;
const TOP_LITERALS = 5;
const STYLE_FILE_RE = /\.(ts|tsx|css)$/;
const SKIP_DIRS = new Set(["node_modules", "dist", "build", "generated", "target", "coverage"]);
const HEX_RE = /#(?:[0-9a-fA-F]{8}|[0-9a-fA-F]{6})\b|(?<=["'`\s:(,])#[0-9a-fA-F]{3}\b/g;
const RAW_CONTROL_RE = /<(button|input|select|textarea)[\s>/]/g;
const posix = (p) => p.split(sep).join("/");

function readApps(fleetRoot, appsFile) {
  if (!existsSync(appsFile)) throw new Error(`apps file not found: ${appsFile}. Pass --apps FILE (columns: slug, path).`);
  return readFileSync(appsFile, "utf8").split("\n").filter((l) => l.trim() && !l.startsWith("#")).map((l) => {
    const [slug, path] = l.split("\t");
    return { slug, dir: resolve(fleetRoot, path ?? slug) };
  }).filter((a) => existsSync(join(a.dir, "frontend/src")));
}

// templateFiles lists the scaffold-owned frontend files. Their exports repeat in every app by design.
function templateFiles(root) {
  const base = join(root, "templates/frontend/src");
  return new Set(sourceFiles(base).map((f) => posix(relative(base, f))));
}

function styleFiles(dir, out = []) {
  if (!existsSync(dir)) return out;
  for (const e of readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
    const full = join(dir, e.name);
    if (e.isDirectory()) {
      if (!SKIP_DIRS.has(e.name) && !e.name.startsWith(".")) styleFiles(full, out);
    } else if (STYLE_FILE_RE.test(e.name) && !/\.(test|spec)\.tsx?$/.test(e.name)) out.push(full);
  }
  return out;
}

export function styleStats(app) {
  const hex = new Map();
  let raw = 0;
  for (const file of styleFiles(join(app.dir, "frontend/src"))) {
    const text = readFileSync(file, "utf8");
    for (const m of text.match(HEX_RE) ?? []) hex.set(m.toLowerCase(), (hex.get(m.toLowerCase()) ?? 0) + 1);
    if (file.endsWith(".tsx")) raw += (text.match(RAW_CONTROL_RE) ?? []).length;
  }
  const total = [...hex.values()].reduce((a, b) => a + b, 0);
  const top = [...hex.entries()].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0])).slice(0, TOP_LITERALS);
  return { total, distinct: hex.size, raw, top };
}

const rgb = (hex) => {
  const h = hex.length === 4 ? hex.slice(1).split("").map((c) => c + c).join("") : hex.slice(1, 7);
  return [0, 2, 4].map((i) => parseInt(h.slice(i, i + 2), 16));
};

// nearestToken returns the closest color token by RGB distance. Distance 0 is an exact match.
export function nearestToken(hex, tokens) {
  let best = null;
  const [r, g, b] = rgb(hex);
  for (const t of tokens) {
    const [tr, tg, tb] = rgb(t.fingerprint);
    const d = Math.round(Math.hypot(r - tr, g - tg, b - tb));
    if (!best || d < best.d || (d === best.d && t.name < best.name)) best = { name: t.name, d };
  }
  return best;
}

// isGenerated matches the standard generated-code header. App copies of generated contracts are not app code.
const GENERATED_RE = /^\/\/ Code generated .* DO NOT EDIT\.?$|@generated/m;
export const isGenerated = (file) => GENERATED_RE.test(readFileSync(file, "utf8").slice(0, 1024));

export function appRows(ts, app, skip) {
  const src = join(app.dir, "frontend/src");
  return sourceFiles(src, skip).filter((file) => !isGenerated(file))
    .flatMap((file) => fileRows(ts, app.dir, file, `app:${app.slug}`, "*"))
    .map((r) => ({ ...r, app: app.slug }));
}

function clusters(rows, lexicon) {
  const byKey = new Map();
  for (const r of rows) {
    if (!["function", "hook"].includes(r.kind)) continue;
    const key = intentKey(r.name, lexicon);
    if (key) byKey.set(key, [...(byKey.get(key) ?? []), r]);
  }
  return [...byKey.entries()]
    .map(([key, members]) => ({ key, members, apps: new Set(members.map((m) => m.app)) }))
    .filter((c) => c.apps.size >= 2 || new Set(c.members.map((m) => m.name)).size >= 2)
    .sort((a, b) => b.apps.size - a.apps.size || b.members.length - a.members.length || a.key.localeCompare(b.key));
}

function shadows(rows, catalog) {
  const foundation = new Map(catalog.filter((r) => r.lang === "ts").map((r) => [r.name, r.id]));
  return rows.filter((r) => foundation.has(r.name)).map((r) => ({ ...r, foundationId: foundation.get(r.name) }));
}

function render(report) {
  const lines = ["# Fleet reuse report", "", `Apps scanned: ${report.apps.join(", ")}`, ""];
  lines.push("## Intent clusters", "", "One canonical verb and noun family, in two or more apps or under two or more names.", "");
  for (const c of report.clusters.slice(0, MAX_LISTED)) {
    lines.push(`- \`${c.key}\`: ${c.apps.size} app(s), ${c.members.length} definition(s)`);
    for (const m of c.members) lines.push(`  - ${m.app}: \`${m.name}\` \`${m.fingerprint}\` (${m.file})`);
  }
  lines.push("", "## Names that shadow Foundation exports", "");
  for (const s of report.shadows.slice(0, MAX_LISTED)) lines.push(`- ${s.app}: \`${s.name}\` in ${s.file} shadows \`${s.foundationId}\``);
  if (report.shadows.length === 0) lines.push("- none");
  lines.push("", "## Style literals and raw controls", "", "| App | Hex literals | Distinct | Raw controls | Top literals (nearest token, RGB distance) |", "| --- | ---: | ---: | ---: | --- |");
  for (const s of report.styles) {
    const top = s.top.map(([hex, n]) => `${hex}×${n} → ${s.nearest[hex]?.name ?? "?"} (${s.nearest[hex]?.d ?? "?"})`).join("; ");
    lines.push(`| ${s.app} | ${s.total} | ${s.distinct} | ${s.raw} | ${top} |`);
  }
  return `${lines.join("\n")}\n`;
}

export function fleetReport(root, opts) {
  const fleetRoot = resolve(opts["fleet-root"] ?? dirname(root));
  const apps = readApps(fleetRoot, resolve(opts.apps ?? join(fleetRoot, "scaffolded-projects.tsv")));
  const ts = loadTypeScript(tsSearchDirs(root));
  const lexicon = loadLexicon(root);
  const catalog = readTsv(join(root, "tooling/reuse_catalog.tsv"), COLUMNS);
  const colorTokens = catalog.filter((r) => r.lang === "token" && /^#[0-9a-f]{6}$/.test(r.fingerprint));
  const skip = templateFiles(root);
  const rows = apps.flatMap((app) => appRows(ts, app, skip));
  const styles = apps.map((app) => {
    const s = styleStats(app);
    const nearest = Object.fromEntries(s.top.map(([hex]) => [hex, nearestToken(hex, colorTokens)]));
    return { app: app.slug, ...s, nearest };
  });
  return { apps: apps.map((a) => a.slug), clusters: clusters(rows, lexicon), shadows: shadows(rows, catalog), styles };
}

export function cmdFleet(root, opts) {
  const text = render(fleetReport(root, opts));
  if (opts.out) {
    writeFileSync(resolve(opts.out), text);
    console.log(`[OK] wrote ${opts.out}`);
  } else process.stdout.write(text);
  return 0;
}
