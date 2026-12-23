#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
manifest="${1:-$script_dir/../rust/Cargo.toml}"
output="${2:-$script_dir/../ts/browser-host/fixtures/browser-abi}"
profile="${3:-release}"
package="${4:-}"
if [[ $# -eq 0 ]]; then package="ovrt-parity-fixture"; fi
rust_dir="$(cd "$(dirname "$manifest")" && pwd)"
target_dir="$rust_dir/target"
toolchain="${RUST_WASM_TOOLCHAIN:-nightly}"

if [[ "$profile" != release && "$profile" != debug ]]; then
    echo "browser WASM profile must be release or debug" >&2
    exit 1
fi

shared_rustflags="-C target-feature=+atomics,+bulk-memory,+mutable-globals -C link-arg=--shared-memory -C link-arg=--import-memory -C link-arg=--export-memory -C link-arg=--initial-memory=2097152 -C link-arg=--max-memory=134217728"

compute_input_hash() {
    python3 - "$rust_dir" "$profile" "$package" "$toolchain" "$shared_rustflags" "$(rustc --version 2>/dev/null || echo unknown)" <<'PY'
import hashlib, os, sys
rust_dir, profile, package, toolchain, rustflags, rustc_ver = sys.argv[1:7]
h = hashlib.sha256()
for meta in (profile, package, toolchain, rustflags, rustc_ver):
    h.update(meta.encode("utf-8") + b"\0")
files = []
for root_file in ("Cargo.toml", "Cargo.lock"):
    p = os.path.join(rust_dir, root_file)
    if os.path.isfile(p):
        files.append(p)
crates_dir = os.path.join(rust_dir, "crates")
scan_root = crates_dir if os.path.isdir(crates_dir) else rust_dir
for dirpath, dirnames, filenames in os.walk(scan_root):
    dirnames[:] = sorted(d for d in dirnames if d not in ("target", ".git", "node_modules"))
    for name in sorted(filenames):
        if name.endswith((".rs", ".toml")):
            files.append(os.path.join(dirpath, name))
for p in sorted(set(files)):
    rel = os.path.relpath(p, rust_dir)
    h.update(rel.encode("utf-8") + b"\0")
    with open(p, "rb") as fh:
        h.update(fh.read())
    h.update(b"\0")
print(h.hexdigest())
PY
}

stamp_file="$output/.browser-wasm.sha256"
expected_list="$output/.browser-wasm.files"
input_hash=""
if command -v python3 >/dev/null 2>&1; then
    input_hash="$(compute_input_hash)"
fi

if [[ "${WASM_FORCE_REBUILD:-0}" != "1" && -n "$input_hash" && -f "$stamp_file" && -f "$expected_list" ]]; then
    recorded_hash="$(cat "$stamp_file" 2>/dev/null || true)"
    if [[ "$recorded_hash" == "$input_hash" ]]; then
        all_present=1
        has_any=0
        while IFS= read -r artifact_name; do
            [[ -n "$artifact_name" ]] || continue
            has_any=1
            if [[ ! -f "$output/$artifact_name" ]]; then
                all_present=0
                break
            fi
        done < "$expected_list"
        if [[ "$has_any" -eq 1 && "$all_present" -eq 1 ]]; then
            echo "[OK] browser WASM artifacts up to date (input hash ${input_hash:0:12})"
            exit 0
        fi
    fi
fi

build_args=(--locked --manifest-path "$manifest" --target wasm32-unknown-unknown)
if [[ -n "$package" ]]; then build_args+=(-p "$package"); fi
if [[ "$profile" == release ]]; then build_args+=(--release); fi

mkdir -p "$output"
CARGO_TARGET_DIR="$target_dir" cargo build "${build_args[@]}"
shopt -s nullglob
artifacts=("$target_dir/wasm32-unknown-unknown/$profile/"*.wasm)
if [[ ${#artifacts[@]} -eq 0 ]]; then
    echo "no browser WASM artifacts were produced" >&2
    exit 1
fi
written=()
for artifact in "${artifacts[@]}"; do
    base="$(basename "$artifact")"
    cp "$artifact" "$output/$base"
    written+=("$base")
done

# Rebuild std so allocator synchronization uses WASM atomics.
CARGO_TARGET_DIR="$target_dir/browser-shared" \
RUSTFLAGS="$shared_rustflags" \
cargo "+$toolchain" build -Z build-std=std,panic_abort "${build_args[@]}"
for artifact in "${artifacts[@]}"; do
    name="$(basename "$artifact" .wasm)"
    cp "$target_dir/browser-shared/wasm32-unknown-unknown/$profile/$name.wasm" "$output/$name.shared.wasm"
    written+=("$name.shared.wasm")
done

if [[ -n "$input_hash" ]]; then
    printf '%s\n' "${written[@]}" > "$expected_list"
    printf '%s\n' "$input_hash" > "$stamp_file"
fi
