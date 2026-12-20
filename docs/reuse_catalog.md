# Reuse Catalog

Status: v0.3
Date: 2026-12-20
Owner: Platform Architecture

The reuse catalog lists each public Foundation symbol, component, hook, design token, Rust item, and protobuf contract.
Search it before you write a new function, component, style, or token.
An agent that finds existing code reuses it. An agent that finds nothing knows the name is free.

The design borrows from [reuse-index](https://github.com/wizzywit/reuse-index), a reuse-first index for TypeScript.
Foundation keeps the same idea but changes three things:

1. The catalog covers Go, TypeScript, design tokens, Rust, and protobuf, not TypeScript only.
2. The gate is deterministic. Semantic search with embeddings is not a merge dependency.
3. Each app has its own catalog. A query in an app searches app code and Foundation code together.
4. A fleet report finds duplicates across apps, so that shared code can move into Foundation.

---

## Search before you write

```bash
node tooling/scripts/reuse_catalog.mjs query format money currency
node tooling/scripts/reuse_catalog.mjs query --sig '(ctx)->(string)' tenant
node tooling/scripts/reuse_catalog.mjs query primary button --kind component
```

Each result shows a score, the catalog ID, the signature, and a one-line summary.
Planned names and names to avoid show in the same results.

Use the result as follows:

1. If an existing export does the job, import it through its package boundary.
2. If an export almost does the job, extend it in Foundation. Do not fork it in an app.
3. If nothing matches, use the canonical verb from the naming lexicon for the new name.
4. If you intend to build it later, add a `planned` row, so that nobody builds a second one.

NOTE: The query is keyword and fingerprint ranking. It does not understand code.
A name with no doc comment can only match on its name and signature.

A query word scores by where it occurs in a row:

| Location | Exact word | Lexicon family word |
| --- | --- | --- |
| Name | 3 | 1.5 |
| Summary, signature, or module | 1 | 0.5 |
| Rest of the doc comment (`detail`) | 0.5 | 0.25 |

For one word, a summary match outranks a match in the rest of the comment.
Put the words that an agent will search for in the first sentence.
Write a `CAUTION` or `WARNING` after it. The query also finds words there, at a lower score.

## Files

| File | Owner | Purpose |
| --- | --- | --- |
| `tooling/reuse_catalog.tsv` | Generated | One row per public symbol. Do not edit by hand. |
| `tooling/naming_lexicon.tsv` | Reviewed | Canonical verbs and noun families, with their aliases. |
| `tooling/reuse_planned.tsv` | Reviewed | Names that are planned, and names to avoid with their replacement. |
| `tooling/reuse_ack.tsv` | Reviewed | Duplicate export groups that must stay, each with a reason. |
| `tooling/reuse_baseline.psv` | Ratchet | Ceilings for exports without a doc comment, per language. |
| `tooling/scripts/reuse_catalog.mjs` | Tooling | Build, check, query, names, and fleet commands. |
| `tooling/scripts/reuse_catalog_go.go` | Tooling | Go extractor. Parses source; does not type-check. |
| `tooling/scripts/reuse_catalog_ts.mjs` | Tooling | TypeScript and token extractor. |
| `tooling/scripts/reuse_catalog_rust_proto.mjs` | Tooling | Rust and protobuf extractor. Line-based; does not compile. |
| `tooling/scripts/reuse_catalog_app.mjs` | Tooling | App catalog, app style ratchet, and app checks. |
| `tooling/scripts/reuse_catalog_fleet.mjs` | Tooling | Fleet report across apps. |

## Catalog columns

| Column | Content |
| --- | --- |
| `id` | `go:<dir>#<Name>`, `ts:<package>#<name>`, `token:<module>#<path>`, `rust:<crate::path>#<name>`, or `proto:<package>#<Name>` |
| `lang` | `go`, `ts`, `token`, `rust`, or `proto` |
| `kind` | For example `func`, `method`, `struct`, `component`, `hook`, `function`, `type`, `token` |
| `module` | The import path that a consumer uses |
| `name` | The exported name. Go methods use `Type.Method`, Rust methods `Type::method`, and RPCs `Service.Method`. |
| `signature` | The declaration, truncated to 200 characters |
| `fingerprint` | The shape without names, for example `(ctx,money.Money,money.Money)->(money.Money,error)` |
| `summary` | The first sentence of the doc comment or JSDoc |
| `file` | The source file, without a line number, so that edits do not churn the catalog |
| `status` | `built` or `deprecated` |
| `detail` | Up to 32 keyword stems from the rest of the doc comment. Stop words and words in the name or summary are left out. |

The TypeScript extractor keeps only names that the package `exports` map makes public.
It follows `export *` and named re-exports from each entry point.
The Go extractor skips tests, generated files, `package main`, and `internal` and `testdata` trees.
Tokens come from the runtime values in `ui-minimal/ts/src/tokens.ts`, not from parsed text.
Go fingerprints qualify local types with the package name, so `*adapter.Manager` and `*connector.Manager` differ.
The Rust extractor reads `pub` items and `impl` methods. It skips `pub(crate)` items and `#[cfg(test)]` modules.
The protobuf extractor reads messages, enums, services, and RPCs. A message fingerprint is its sorted field types.

## Naming lexicon

The lexicon gives one canonical verb or noun for each meaning, and lists its aliases.
For example, `format` turns a typed value into a display string, and `display` and `humanize` are aliases.

The lexicon does two jobs:

1. `query` expands each query word to its family. A search for `when` also finds `time` and `timestamp`.
2. `names` reports TypeScript exports that lead with an alias, for example `buildThing` instead of `createThing`.

Go is out of scope for `names`. Go idiom owns its verbs, for example `New`, `Read`, and `Marshal`.
A word can be in one family only. The check fails when a word is in two families.

## Planned and avoided names

`tooling/reuse_planned.tsv` has two row types:

1. `planned`: a name that someone intends to build. The intent column says what it will do.
2. `avoid`: a name not to use. The replacement column names what to use instead.

The check fails when a `planned` name now exists in the catalog. Remove the row in the same change.
The check also fails when an `avoid` row has no replacement.

## The gate

`make check-reuse-catalog` runs `tests/reuse_catalog_test.sh` and then the check.
The check has four parts:

1. Freshness. It rebuilds the catalog in memory and compares it with the checked-in file.
   It names up to ten new and removed IDs.
2. Support files. The lexicon and planned-name rules in the sections above.
3. Duplicate exports. See the next section.
4. Doc comments. See the doc-comment ratchet below.

A new export, a removed export, or a changed doc comment makes the catalog stale.
Run `make reuse-catalog` in the same change. The catalog diff then shows reviewers what changed in the public surface.

CAUTION: The check needs Go and the TypeScript dependencies. Run `make install-ts-deps` first.

## Duplicate exports

A duplicate group is two or more functions or components with one fingerprint and one of these:

1. The same name, for example `NormalizeSchemaVersion` in three modules.
2. The same intent: the same canonical verb and noun family, for example `formatMoney` and `displayCurrency`.

A group with the same members under both rules counts once.
Methods are out of scope, because types that satisfy one interface share method names by design.

The check fails on a group with no row in `tooling/reuse_ack.tsv`. Reuse one of the members if you can.
If each copy must stay, add a row with the group key and a reason. An empty reason fails.
The check also fails on an acknowledgment row that no longer matches a group, so the ledger stays current.

```bash
node tooling/scripts/reuse_catalog.mjs duplicates
```

## Doc-comment ratchet

Search quality depends on doc comments. A name with no comment matches on its name and signature only.
`tooling/reuse_baseline.psv` holds a ceiling per language for exports without a summary.

1. The check fails when a language has more undocumented exports than its ceiling.
2. When a count falls, the check prints a note. Run `tighten` to lower the ceiling.
3. `tighten` never raises a ceiling. Every language has a row, zero included.

```bash
node tooling/scripts/reuse_catalog.mjs tighten
```

## App catalog

A generated app gets the same tool in `scripts/checks/` and these Makefile targets:

| Target | Effect |
| --- | --- |
| `make reuse-catalog` | Writes `.foundation-reuse-catalog.tsv`: app Go, including `internal/`, and `frontend/src` exports. |
| `make check-reuse-catalog` | Runs in lint. Fails on a stale app catalog or a style count above its ceiling. |
| `make reuse-tighten` | Writes or lowers the ceilings in `.foundation-reuse-baseline.psv`. |
| `make reuse-query Q="format money"` | Searches app code and the vendored Foundation catalog together. |

The style ratchet counts hex color literals in `frontend/src` and raw `button`, `input`, `select`, and `textarea` elements.
Counts may only fall. Use `minimalVars` tokens and `Minimal*` primitives instead.

The app check also lists app exports that shadow a Foundation export. These lines are advisory.

NOTE: The check does not fail an app that has no catalog or no baseline yet. It prints a warning.
A Foundation update therefore never breaks app lint. Run `make reuse-catalog reuse-tighten` once to start.

NOTE: When Go or the TypeScript dependency is missing, the app check skips the catalog comparison and warns.
The style ratchet still runs.

Existing apps get the targets through the managed patch `patch_makefile_reuse_catalog`.
`tests/reuse_catalog_patch_test.sh` proves that the patch is idempotent and keeps project-owned lines.

## Fleet report

```bash
make reuse-fleet-report
node tooling/scripts/reuse_catalog.mjs fleet --out /tmp/fleet.md
```

The report reads the app list from `scaffolded-projects.tsv` beside this checkout.
It scans each app's handwritten `frontend/src` code. It skips scaffold-owned files and files with a generated-code header.

It has three sections:

1. Intent clusters: one canonical verb and noun family in two or more apps, or under two or more names.
2. Names that shadow Foundation exports: an app defines a name that a Foundation package already exports.
3. Style literals and raw controls: hex colors per app, the nearest token for each, and raw form controls.

The report is not a gate. Promotion of shared code into Foundation is a human decision.

## Known limits

1. Ranking is lexical. A function with no doc comment and an unusual name can hide from a query.
2. The Rust and protobuf extractors are line-based. A macro-generated item does not show.
3. CSS classes are not in the catalog. The style ratchet counts literals only.
4. Duplicate detection needs one fingerprint. Two functions with one intent but different shapes do not group.

## Next phases

1. Add a ratchet on app exports without a summary, as in Foundation core.
2. Add protobuf commands and events with their lifecycle state, so that an agent can find an event by intent.
3. Add an optional semantic search layer for queries. Keep it out of the gate.
