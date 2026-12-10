#!/bin/zsh
# Sustained-load, data-entropy, and recovery-tail benchmark runner.
# Runs GPU (Metal WebGPU), Rust SIMD (ovrt-ffi), and Go CPU (runtimehost + hermes)
# stages sequentially so thermal headroom does not contaminate sibling lanes.
set -euo pipefail

target="${1:-.}"
target="$(cd "$target" && pwd)"
timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
out_dir="${FOUNDATION_SUSTAINED_OUT_DIR:-$target/benchmark-results/sustained_${timestamp}}"
cooldown="${FOUNDATION_SUSTAINED_COOLDOWN_SECONDS:-2}"
gocache="${FOUNDATION_GO_CACHE_DIR:-/tmp/ovasabi-foundation-go-build}"

mkdir -p "$out_dir" "$gocache"
export FOUNDATION_SUSTAINED_OUT_DIR="$out_dir"
export GOCACHE="$gocache"

if [[ "${FOUNDATION_SUSTAINED_SOAK:-0}" == "1" ]]; then
  export VITE_SUSTAINED_SOAK="1"
fi

cpu_brand="$(sysctl -n machdep.cpu.brand_string 2>/dev/null || uname -m)"
ncpu="$(sysctl -n hw.ncpu 2>/dev/null || nproc 2>/dev/null || echo unknown)"
pcpu="$(sysctl -n hw.perflevel0.physicalcpu 2>/dev/null || echo unknown)"
ecpu="$(sysctl -n hw.perflevel1.physicalcpu 2>/dev/null || echo unknown)"

cat >"$out_dir/machine.json" <<JSON
{
  "schema_version": "foundation.sustained_power_machine.v1",
  "captured_at": "$(date -u +"%Y-%m-%dT%H:%M:%SZ")",
  "uname": "$(uname -a)",
  "cpu_brand": "${cpu_brand}",
  "ncpu": "${ncpu}",
  "perf_cores": "${pcpu}",
  "eff_cores": "${ecpu}",
  "soak_mode": "${FOUNDATION_SUSTAINED_SOAK:-0}",
  "ranges_override": "${FOUNDATION_SUSTAINED_RANGES:-}",
  "go_version": "$(go version 2>/dev/null || true)",
  "rustc_version": "$(rustc --version 2>/dev/null || true)",
  "node_version": "$(node --version 2>/dev/null || true)"
}
JSON

echo "[1/4] Running Go runtimehost sustained pool, spin/park, recovery, and mimicked-GPU tests..."
(
  cd "$target/runtime-sdk/go" && \
  go test -tags sustained -v -count=1 -timeout=10m -run 'TestSustainedPowerAndColocation' ./runtimehost \
    2>&1 | tee "$out_dir/go_runtimehost_sustained.log"
)

sleep "$cooldown"

echo "[2/4] Running Go hermes sustained zero-vs-PRNG columnar entropy benchmarks..."
(
  cd "$target/server-kit/go" && \
  go test -tags sustained -run='^TestSustainedHermesParallelSum$' -bench='BenchmarkSustainedHermesEntropy' \
    -benchmem -benchtime=500ms -count=1 -v ./hermes \
    2>&1 | tee "$out_dir/go_hermes_sustained.log"
)

sleep "$cooldown"

echo "[3/4] Running Rust ovrt-ffi native SIMD sustained power & recovery benchmark..."
(
  cd "$target" && \
  cargo run --release --manifest-path runtime-sdk/rust/Cargo.toml -p ovrt-ffi --example sustained_power_bench \
    2>&1 | tee "$out_dir/rust_ovrt_sustained.log"
)

sleep "$cooldown"

echo "[4/4] Running frontend-lab real Metal WebGPU sustained power, entropy, and recovery test..."
if [[ -d "$target/frontend-lab/node_modules" ]]; then
  (
    cd "$target/frontend-lab" && \
    npx vitest run --project gpu src/gpu/sustainedPower.gpu.test.ts \
      2>&1 | tee "$out_dir/webgpu_metal_sustained.log"
  )
  if [[ -f "$target/frontend-lab/results/gpu/sustained-power.json" ]]; then
    cp "$target/frontend-lab/results/gpu/sustained-power.json" "$out_dir/webgpu_metal_sustained.json"
  fi
else
  echo "skip WebGPU sustained test: frontend-lab/node_modules not installed" | tee "$out_dir/webgpu_metal_sustained.log"
fi

echo "[OK] Sustained benchmark bundle written to ${out_dir#$target/}"
