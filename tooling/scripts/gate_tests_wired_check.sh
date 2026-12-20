#!/bin/bash
# Every regression test under tests/ must have a runner.
#
# A gate test that no target runs cannot catch a broken gate. The gate then
# passes while its proof rots. The enforcement manifest hashes these tests,
# but a hash does not run them.
#
# A test is wired when the Makefile names it, or when a wired test names it.
# The check follows test-to-test calls, because some tests run other tests.
# Names match on whole file names, so "xa_test.sh" does not wire "a_test.sh".
#
# Limit: a Makefile reference counts as wired, even in a target that no
# gate runs. Service-backed tests live in such targets on purpose.
#
# Usage: gate_tests_wired_check.sh [target-dir]
set -euo pipefail

target="${1:-.}"
target="$(cd "$target" && pwd)"
tests_dir="$target/tests"
makefile="$target/Makefile"

if [[ ! -d "$tests_dir" || ! -f "$makefile" ]]; then
  echo "[SKIP] gate tests wired: no tests/ or Makefile at $target"
  exit 0
fi

# Tests that need no runner. Give a reason for each entry.
exempt_list=(
  # Manual local runner. It calls go test and other tests on demand.
  foundation_local_integration_test.sh
)

is_exempt() {
  local name="$1" entry
  for entry in "${exempt_list[@]}"; do
    [[ "$entry" == "$name" ]] && return 0
  done
  return 1
}

# names_file FILE NAME: FILE names NAME as a whole file name.
names_file() {
  local file="$1" name="$2"
  local escaped="${name//./[.]}"
  grep -qE "(^|[^A-Za-z0-9_.-])${escaped}([^A-Za-z0-9_.-]|\$)" "$file"
}

candidates=()
while IFS= read -r name; do
  candidates+=("$name")
done < <(find "$tests_dir" -maxdepth 1 -type f \
  \( -name '*_test.sh' -o -name '*_test.py' -o -name '*_test.mjs' \
     -o -name '*_test.cjs' -o -name '*.test.mjs' -o -name '*.test.cjs' \) \
  -exec basename {} \; | LC_ALL=C sort)

if [[ "${#candidates[@]}" -eq 0 ]]; then
  echo "[OK] gate tests wired: no regression tests under tests/"
  exit 0
fi

wired=" "
for name in "${candidates[@]}"; do
  if names_file "$makefile" "$name"; then
    wired+="$name "
  fi
done

# Each pass wires at least one more test or stops. The candidate count bounds it.
pass=0
while (( pass < ${#candidates[@]} )); do
  pass=$((pass + 1))
  grew=0
  for name in "${candidates[@]}"; do
    [[ "$wired" == *" $name "* ]] && continue
    for runner in $wired; do
      [[ "$runner" == "$name" ]] && continue
      if names_file "$tests_dir/$runner" "$name"; then
        wired+="$name "
        grew=1
        break
      fi
    done
  done
  (( grew == 0 )) && break
done

failed=0
count=0
for name in "${candidates[@]}"; do
  is_exempt "$name" && continue
  count=$((count + 1))
  if [[ "$wired" != *" $name "* ]]; then
    echo "[FAIL] tests/$name has no runner"
    echo "  Call it from the Makefile target of the gate it proves, or from a wired test."
    failed=1
  fi
done

if (( failed != 0 )); then
  echo "gate tests wired check failed"
  exit 1
fi

echo "[OK] gate tests wired: $count regression tests have a runner"
