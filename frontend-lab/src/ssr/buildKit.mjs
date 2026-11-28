#!/usr/bin/env node
/**
 * Build @ovasabi/ui-minimal the way a production app does — through wyw-in-js,
 * with styles extracted to a static CSS file — and write:
 *
 *   results/kit-build/ui-minimal.js    the built module (React externals)
 *   results/kit-build/ui-minimal.css   every rule the kit ships
 *
 * The cascade harness renders from this build and reads this CSS, because
 * after the Linaria port there is no runtime stylesheet to collect: the CSS a
 * user downloads is the CSS that must be proven equivalent.
 *
 *   node src/ssr/buildKit.mjs
 */
import { createHash } from "node:crypto";
import { existsSync, readdirSync, readFileSync, renameSync, statSync, writeFileSync } from "node:fs";
import { gzipSync, brotliCompressSync } from "node:zlib";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { build } from "vite";
import wyw from "@wyw-in-js/vite";

const here = (p) => fileURLToPath(new URL(p, import.meta.url));
const outDir = here("../../results/kit-build/");
const jsPath = outDir + "ui-minimal.js";
const cssPath = outDir + "ui-minimal.css";

/*
 * The build is skipped when every input is byte-identical to the last build.
 *
 * The key is a content hash, not file times. It covers the kit sources, this
 * script, both lockfiles, the installed versions of the build tools, and the
 * Node version. A tool upgrade then rebuilds, so the cascade eval never reads
 * a stale build. FORCE_BUILD_KIT=1 always rebuilds.
 */
const stampPath = outDir + ".inputs.sha256";
const BUILD_TOOLS = ["vite", "@wyw-in-js/vite", "@wyw-in-js/transform", "@linaria/core", "@linaria/react", "react", "react-dom"];

const hashTree = (hash, dir) => {
  const entries = readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name));
  for (const entry of entries) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) hashTree(hash, full);
    else if (entry.isFile()) hash.update(`file:${full}\0`).update(readFileSync(full));
  }
};

const hashOptionalFile = (hash, label, path) => {
  hash.update(`${label}\0`);
  if (existsSync(path)) hash.update(readFileSync(path));
};

const installedVersion = (name) => {
  const manifest = here(`../../node_modules/${name}/package.json`);
  return existsSync(manifest) ? JSON.parse(readFileSync(manifest, "utf8")).version : "absent";
};

const inputFingerprint = () => {
  const hash = createHash("sha256");
  hashTree(hash, here("../../../ui-minimal/ts/src"));
  hashOptionalFile(hash, "script", fileURLToPath(import.meta.url));
  hashOptionalFile(hash, "lab-lock", here("../../package-lock.json"));
  hashOptionalFile(hash, "kit-package", here("../../../ui-minimal/ts/package.json"));
  hashOptionalFile(hash, "kit-lock", here("../../../ui-minimal/ts/package-lock.json"));
  for (const name of BUILD_TOOLS) hash.update(`tool:${name}@${installedVersion(name)}\0`);
  hash.update(`node:${process.version}`);
  return hash.digest("hex");
};

const fingerprint = inputFingerprint();
if (
  process.env.FORCE_BUILD_KIT !== "1" &&
  existsSync(jsPath) &&
  existsSync(cssPath) &&
  existsSync(stampPath) &&
  readFileSync(stampPath, "utf8").trim() === fingerprint
) {
  console.log("cached kit-build matches every input");
  process.exit(0);
}

const started = performance.now();

await build({
  configFile: false,
  logLevel: "warn",
  root: here("../.."),
  resolve: {
    alias: [
      { find: /^@ovasabi\/ui-minimal\/tokens$/, replacement: here("../../../ui-minimal/ts/src/tokens.ts") },
    ],
    dedupe: ["react", "react-dom"],
  },
  plugins: [
    wyw({
      include: ["**/ui-minimal/ts/src/**/*.{ts,tsx}"],
      prefixer: false,
    }),
  ],
  build: {
    outDir,
    emptyOutDir: true,
    minify: false,
    sourcemap: false,
    cssCodeSplit: false,
    lib: { entry: here("../../../ui-minimal/ts/src/index.ts"), formats: ["es"], fileName: () => "ui-minimal.js" },
    rollupOptions: { external: [/^react($|\/)/, /^react-dom($|\/)/, /^styled-components/] },
  },
});

// Vite names the single stylesheet after the package; give it a stable name.
for (const file of readdirSync(outDir)) {
  if (file.endsWith(".css") && file !== "ui-minimal.css") renameSync(outDir + file, outDir + "ui-minimal.css");
}
if (!existsSync(cssPath)) throw new Error("kit build produced no CSS");
const css = readFileSync(cssPath);
const js = readFileSync(outDir + "ui-minimal.js");
const kb = (n) => `${(n / 1024).toFixed(1)} KB`;
console.log(
  `built in ${Math.round(performance.now() - started)} ms — css ${kb(css.length)} (gzip ${kb(gzipSync(css).length)}, br ${kb(brotliCompressSync(css).length)}), js ${kb(js.length)} (gzip ${kb(gzipSync(js).length)}, br ${kb(brotliCompressSync(js).length)})`,
);
// Written last: a build that failed above leaves no stamp, so the next run rebuilds.
writeFileSync(stampPath, `${fingerprint}\n`);
console.log(`styled-components in js: ${js.includes("styled-components") ? "present" : "absent"}; stylis: ${js.includes("stylis") ? "present" : "absent"}; size check ${statSync(cssPath).size > 0}`);
