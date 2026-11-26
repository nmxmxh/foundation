# Rust Dependency Update: Wasmtime 36.0.21 (2026-11-24)

## Result and scope

`runtime-sdk/rust/crates/ovrt-wasm-host/Cargo.toml` now requires `wasmtime` `36.0.21`.
`runtime-sdk/rust/Cargo.lock` resolves `wasmtime` and matching `cranelift-*` crates to the `36.0.23` / `0.123.23` patch release.
This update addresses `RUSTSEC-2026-0566`, `RUSTSEC-2026-0569`, and `RUSTSEC-2026-0571`.
The `wasm-runtime` feature remains optional.

## Evidence

- `make check-rust-static-analysis` (`cargo audit`, `cargo fmt --check`, `cargo clippy --all-targets --all-features`) passed with zero vulnerabilities.
- `cargo test --manifest-path runtime-sdk/rust/Cargo.toml --all-features` passed.
- `make check-rust-runtime-practices` passed.

## Limits

These checks establish local source and lockfile conformance only.
Rebuild and redeploy native hosts that enable `wasm-runtime` before claiming production remediation.
