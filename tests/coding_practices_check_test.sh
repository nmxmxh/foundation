#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
WORKSPACE_DIR="$(dirname "$FOUNDATION_DIR")"

(
    cd "$WORKSPACE_DIR"
    "$FOUNDATION_DIR/tooling/scripts/coding_practices_check.sh"
) >/tmp/ovasabi-coding-practices-check-test.out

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

echo "coding practices check test passed"
