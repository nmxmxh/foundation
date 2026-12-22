#!/bin/bash
# Holds server-kit modules that no application uses at their current size.
#
# tooling/frozen_modules.tsv lists each frozen package with its export count.
# A frozen package accepts fixes, tests, and removals, but no new export.
# tooling/module_consumers.tsv says which packages have no application, so the
# two files must agree. Generated projects do not have them and skip this check.
#
# Usage: frozen_modules_check.sh [target-dir]
set -euo pipefail

target="$(cd "${1:-.}" && pwd)"
frozen="$target/tooling/frozen_modules.tsv"
consumers="$target/tooling/module_consumers.tsv"
catalog="$target/tooling/reuse_catalog.tsv"

if [[ ! -f "$target/tooling/scripts/scaffold_managed_patches.sh" ]]; then
  echo "[SKIP] frozen modules: not a Foundation checkout"
  exit 0
fi
for file in "$frozen" "$consumers" "$catalog"; do
  [[ -f "$file" ]] || { echo "[FAIL] frozen modules: missing ${file#"$target"/}"; exit 1; }
done

awk -F'\t' '
  FNR == 1 { source++ }
  /^#/ || NF == 0 { next }
  source == 1 { state[$1] = $2; limit[$1] = $3; next }
  source == 2 { apps[$1] = $2; next }
  index($1, "go:server-kit/go/") == 1 {
    name = substr($1, length("go:server-kit/go/") + 1)
    sub(/#.*/, "", name)
    exports[name]++
  }
  function fail(text) { print "[FAIL] " text; failed = 1 }
  END {
    for (name in apps) {
      if (apps[name] == 0 && !(name in state))
        fail(name " has no application; add it to tooling/frozen_modules.tsv")
    }
    for (name in state) {
      if (state[name] != "frozen" && state[name] != "harness") {
        fail(name " has the unknown state " state[name]); continue
      }
      if (!(name in apps)) {
        fail(name " is listed but tooling/module_consumers.tsv does not know it"); continue
      }
      if (state[name] == "harness") continue
      count++
      if (apps[name] > 0)
        fail(name " now has " apps[name] " application(s); remove it from tooling/frozen_modules.tsv")
      else if (exports[name] + 0 > limit[name] + 0)
        fail(name " is frozen at " limit[name] " export(s) but has " exports[name] "; an application must need it first")
      else if (exports[name] + 0 < limit[name] + 0)
        fail(name " shrank to " exports[name] + 0 " export(s); lower its limit from " limit[name])
    }
    if (failed) exit 1
    printf "[OK] %d frozen module(s) hold their export limits\n", count
  }
' "$frozen" "$consumers" "$catalog"
