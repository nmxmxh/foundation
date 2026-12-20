# Rust Dependency Update: Wasmtime 36.0.25 (2026-12-20)

## Result and scope

`runtime-sdk/rust/crates/ovrt-wasm-host/Cargo.toml` now requires `wasmtime` `36.0.25`.
`runtime-sdk/rust/Cargo.lock` resolves `wasmtime` and matching `cranelift-*` crates to `36.0.25` / `0.123.25`.
This update addresses `RUSTSEC-2026-0633`, `RUSTSEC-2026-0634`, `RUSTSEC-2026-0637`, `RUSTSEC-2026-0638`, `RUSTSEC-2026-0639`, `RUSTSEC-2026-0640`, `RUSTSEC-2026-0642`, `RUSTSEC-2026-0646`, `RUSTSEC-2026-0648`, `RUSTSEC-2026-0691`, and `RUSTSEC-2026-0693`.
The lockfile also moves yanked `serde` 1.0.229 and `pin-project-lite` 0.2.17 to 1.0.230 and 0.2.19.
It moves `rustix` 1.1.4 to 1.1.6 for the `RUSTSEC-2026-0486` unsoundness warning.
The `wasm-runtime` feature remains optional.

## Evidence

- `cargo audit` on `runtime-sdk/rust/Cargo.lock` reports zero vulnerabilities and zero warnings.
- `cargo test -p ovrt-wasm-host --features wasm-runtime` passed.
- `make check-rust-static-analysis` passed after `cargo fmt` corrected `ovrt-ffi/examples/sustained_power_bench.rs`.

## Limits

These checks establish local source and lockfile conformance only.
Rebuild and redeploy native hosts that enable `wasm-runtime` before claiming production remediation.
