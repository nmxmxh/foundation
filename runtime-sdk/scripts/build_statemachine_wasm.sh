#!/usr/bin/env bash
# Builds the reference ovrt-statemachine WASM module for the browser host tests.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
rust_dir="$script_dir/../rust"
output="${1:-$script_dir/../ts/browser-host/fixtures/statemachine}"

mkdir -p "$output"
cargo build --locked --manifest-path "$rust_dir/Cargo.toml" -p ovrt-statemachine --release \
  --target wasm32-unknown-unknown --features reference-wasm
cp "$rust_dir/target/wasm32-unknown-unknown/release/ovrt_statemachine.wasm" "$output/ovrt_statemachine.wasm"
