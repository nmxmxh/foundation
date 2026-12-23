#!/usr/bin/env bash
# Builds the reference ovrt-statemachine WASM module for the browser host tests.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
rust_dir="$(cd "$script_dir/../rust" && pwd)"
output="${1:-$script_dir/../ts/browser-host/fixtures/statemachine}"

compute_input_hash() {
    python3 - "$rust_dir" "$(rustc --version 2>/dev/null || echo unknown)" <<'PY'
import hashlib, os, sys
rust_dir, rustc_ver = sys.argv[1:3]
h = hashlib.sha256()
h.update(rustc_ver.encode("utf-8") + b"\0")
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

stamp_file="$output/.statemachine-wasm.sha256"
wasm_out="$output/ovrt_statemachine.wasm"
input_hash=""
if command -v python3 >/dev/null 2>&1; then
    input_hash="$(compute_input_hash)"
fi

if [[ "${WASM_FORCE_REBUILD:-0}" != "1" && -n "$input_hash" && -f "$stamp_file" && -f "$wasm_out" ]]; then
    if [[ "$(cat "$stamp_file" 2>/dev/null || true)" == "$input_hash" ]]; then
        echo "[OK] statemachine WASM artifact up to date (input hash ${input_hash:0:12})"
        exit 0
    fi
fi

mkdir -p "$output"
cargo build --locked --manifest-path "$rust_dir/Cargo.toml" -p ovrt-statemachine --release \
  --target wasm32-unknown-unknown --features reference-wasm
cp "$rust_dir/target/wasm32-unknown-unknown/release/ovrt_statemachine.wasm" "$wasm_out"

if [[ -n "$input_hash" ]]; then
    printf '%s\n' "$input_hash" > "$stamp_file"
fi
