#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
WORKSPACE_DIR="$(dirname "$FOUNDATION_DIR")"

if ! (
    cd "$WORKSPACE_DIR"
    "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh"
) >/tmp/ovasabi-coding-practices-check-test.out 2>&1; then
    # Show the cause. Without this output the gate fails with no message.
    cat /tmp/ovasabi-coding-practices-check-test.out >&2
    exit 1
fi

if ! rg -n "coding practices check passed" /tmp/ovasabi-coding-practices-check-test.out >/dev/null; then
    cat /tmp/ovasabi-coding-practices-check-test.out >&2
    echo "expected aggregate-root coding practices check to pass for canonical foundation scope" >&2
    exit 1
fi

# Negative test: the rg-backed gates once passed without searching (pattern and
# path arguments were swapped). A planted violation must now fail them.
plant_dir="$(mktemp -d "${TMPDIR:-/tmp}/cpgate.XXXXXX")"
trap 'rm -rf "$plant_dir"' EXIT
mkdir -p "$plant_dir/pkg"
cat >"$plant_dir/pkg/plant.go" <<'GO'
package plant

func f() {
	_, _ = scratch.AllocSlice[string](a, 1)
loop:
	goto loop
}
GO
if "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$plant_dir" >/tmp/ovasabi-coding-practices-plant.out 2>&1; then
    cat /tmp/ovasabi-coding-practices-plant.out >&2
    echo "expected planted violations to fail the coding practices check" >&2
    exit 1
fi
for label in "CP no goto in handwritten sources" "CP-49 scratch arena typed allocations hold no Go pointers"; do
    if ! grep -F "[FAIL] $label" /tmp/ovasabi-coding-practices-plant.out >/dev/null; then
        cat /tmp/ovasabi-coding-practices-plant.out >&2
        echo "expected gate to fire: $label" >&2
        exit 1
    fi
done

# Two-sided Rust #[cfg(test)] guard: inline test unwrap passes; runtime unwrap fails.
rust_ok_dir="$(mktemp -d "${TMPDIR:-/tmp}/cprustok.XXXXXX")"
mkdir -p "$rust_ok_dir/rust/crates/demo/src"
cat >"$rust_ok_dir/rust/crates/demo/src/lib.rs" <<'RS'
pub fn ok() -> u8 { 1 }
#[cfg(test)]
mod tests {
    #[test]
    fn inline_test_allows_unwrap() {
        assert_eq!(Some(1).unwrap(), 1);
    }
}
RS
if ! "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$rust_ok_dir" >/tmp/ovasabi-cp-rust-ok.out 2>&1; then
    cat /tmp/ovasabi-cp-rust-ok.out >&2
    rm -rf "$rust_ok_dir"
    echo "expected inline #[cfg(test)] unwrap to pass coding practices check" >&2
    exit 1
fi
rm -rf "$rust_ok_dir"

rust_bad_dir="$(mktemp -d "${TMPDIR:-/tmp}/cprustbad.XXXXXX")"
mkdir -p "$rust_bad_dir/rust/crates/demo/src"
cat >"$rust_bad_dir/rust/crates/demo/src/lib.rs" <<'RS'
pub fn bad() -> u8 { Some(1).unwrap() }
RS
if "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$rust_bad_dir" >/tmp/ovasabi-cp-rust-bad.out 2>&1; then
    cat /tmp/ovasabi-cp-rust-bad.out >&2
    rm -rf "$rust_bad_dir"
    echo "expected runtime Rust unwrap to fail coding practices check" >&2
    exit 1
fi
if ! grep -F "[FAIL] CP no unwrap/todo/dbg in Rust runtime code" /tmp/ovasabi-cp-rust-bad.out >/dev/null; then
    cat /tmp/ovasabi-cp-rust-bad.out >&2
    rm -rf "$rust_bad_dir"
    echo "expected gate to fire: CP no unwrap/todo/dbg in Rust runtime code" >&2
    exit 1
fi
rm -rf "$rust_bad_dir"

# Two-sided CP-31 MutationObserver guard: waived passes; unwaived fails.
mo_ok_dir="$(mktemp -d "${TMPDIR:-/tmp}/cpmook.XXXXXX")"
mkdir -p "$mo_ok_dir/frontend/src"
cat >"$mo_ok_dir/frontend/src/ok.ts" <<'TS'
// cp:allow-mutation-observer: narrow DOM adapter
const a = new MutationObserver(() => {});
const b = new MutationObserver(() => {}); // cp:allow-mutation-observer: inline waiver
export { a, b };
TS
if ! "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$mo_ok_dir" >/tmp/ovasabi-cp-mo-ok.out 2>&1; then
    cat /tmp/ovasabi-cp-mo-ok.out >&2
    rm -rf "$mo_ok_dir"
    echo "expected waived MutationObserver to pass coding practices check" >&2
    exit 1
fi
rm -rf "$mo_ok_dir"

mo_bad_dir="$(mktemp -d "${TMPDIR:-/tmp}/cpmobad.XXXXXX")"
mkdir -p "$mo_bad_dir/frontend/src"
cat >"$mo_bad_dir/frontend/src/bad.ts" <<'TS'
export const c = new MutationObserver(() => {});
TS
if "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$mo_bad_dir" >/tmp/ovasabi-cp-mo-bad.out 2>&1; then
    cat /tmp/ovasabi-cp-mo-bad.out >&2
    rm -rf "$mo_bad_dir"
    echo "expected unwaived MutationObserver to fail coding practices check" >&2
    exit 1
fi
if ! grep -F "[FAIL] CP no direct MutationObserver construction" /tmp/ovasabi-cp-mo-bad.out >/dev/null; then
    cat /tmp/ovasabi-cp-mo-bad.out >&2
    rm -rf "$mo_bad_dir"
    echo "expected gate to fire: CP no direct MutationObserver construction" >&2
    exit 1
fi
rm -rf "$mo_bad_dir"

# Two-sided CP-32 blocking wait guard: a waived worker wait passes; an unwaived wait fails.
wait_dir="$(mktemp -d "${TMPDIR:-/tmp}/cpwait.XXXXXX")"
mkdir -p "$wait_dir/frontend/src"
cat >"$wait_dir/frontend/src/worker.ts" <<'TS'
export function park(view: Int32Array): void {
  // cp:allow-worker-wait: planted worker loop
  Atomics.wait(view, 0, 0);
  Atomics.wait(view, 1, 0); // cp:allow-worker-wait: inline waiver
}
TS
if ! "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$wait_dir" >/tmp/ovasabi-cp-wait-ok.out 2>&1; then
    cat /tmp/ovasabi-cp-wait-ok.out >&2
    rm -rf "$wait_dir"
    echo "expected a waived worker wait to pass coding practices check" >&2
    exit 1
fi
cat >"$wait_dir/frontend/src/main.ts" <<'TS'
export const block = (view: Int32Array): string => Atomics.wait(view, 0, 0);
TS
if "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$wait_dir" >/tmp/ovasabi-cp-wait-bad.out 2>&1 ||
    ! grep -F "main.ts" /tmp/ovasabi-cp-wait-bad.out >/dev/null ||
    grep -F "worker.ts" /tmp/ovasabi-cp-wait-bad.out >/dev/null; then
    cat /tmp/ovasabi-cp-wait-bad.out >&2
    rm -rf "$wait_dir"
    echo "expected only the unwaived wait in main.ts to fail coding practices check" >&2
    exit 1
fi
rm -rf "$wait_dir"

# Two-sided runtime SDK JSON guard: a waived ABI boundary passes; unwaived JSON fails.
json_dir="$(mktemp -d "${TMPDIR:-/tmp}/cpjson.XXXXXX")"
mkdir -p "$json_dir/foundation/runtime-sdk/ts/src"
cat >"$json_dir/foundation/runtime-sdk/ts/src/abi.ts" <<'TS'
// cp:allow-json-boundary: the planted ABI is JSON.
export const read = (text: string): unknown => JSON.parse(text);
TS
"$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$json_dir/foundation" >/tmp/ovasabi-cp-json-ok.out 2>&1 || true
if grep -F "[FAIL] CP foundation runtime SDK hot path avoids JSON materialization" /tmp/ovasabi-cp-json-ok.out >/dev/null; then
    cat /tmp/ovasabi-cp-json-ok.out >&2
    rm -rf "$json_dir"
    echo "expected a waived JSON ABI boundary to pass the runtime SDK JSON gate" >&2
    exit 1
fi
cat >"$json_dir/foundation/runtime-sdk/ts/src/hot.ts" <<'TS'
export const hot = (text: string): unknown => JSON.parse(text);
TS
"$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh" "$json_dir/foundation" >/tmp/ovasabi-cp-json-bad.out 2>&1 || true
if ! grep -F "hot.ts" /tmp/ovasabi-cp-json-bad.out >/dev/null || grep -F "abi.ts" /tmp/ovasabi-cp-json-bad.out >/dev/null; then
    cat /tmp/ovasabi-cp-json-bad.out >&2
    rm -rf "$json_dir"
    echo "expected only the unwaived JSON in hot.ts to fail the runtime SDK JSON gate" >&2
    exit 1
fi
rm -rf "$json_dir"

echo "coding practices check test passed"
