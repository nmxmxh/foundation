#!/bin/bash
# Regression tests for tooling/scripts/statemachine_purity_check.sh (CP-10B).
# Each case writes one Go file with a statemachine.Machine literal. Pure cases must pass.
# Each impure case must fail and name the reason.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHECK="$ROOT/tooling/scripts/statemachine_purity_check.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/foundation-sm-purity.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

if ! command -v go >/dev/null 2>&1; then
  echo "[WARN] statemachine purity check test skipped: go toolchain unavailable" >&2
  exit 0
fi

fail() {
  echo "statemachine purity check test failed: $1" >&2
  exit 1
}

# machine writes a package with one Machine literal. $1 is the Decide value; $2 is extra code.
machine() {
  rm -rf "$TMP/p"
  mkdir -p "$TMP/p/svc"
  cat >"$TMP/p/svc/svc.go" <<EOF
package svc

import "example.com/statemachine"

type state struct{ N int }

var m = statemachine.Machine[state, int, ev]{
	Type:    "svc",
	Initial: func() state { return state{} },
	Decide:  $1,
	Evolve:  func(s state, _ ev) state { return s },
}

${2:-}
EOF
}

expect() {
  local want="$1" label="$2" reason="${3:-}" rc=0
  bash "$CHECK" "$TMP/p" >"$TMP/out" 2>&1 || rc=$?
  if [[ "$want" == pass && "$rc" -ne 0 ]]; then
    cat "$TMP/out" >&2
    fail "$label: expected pass, got rc=$rc"
  fi
  if [[ "$want" == fail ]]; then
    if [[ "$rc" -eq 0 ]]; then
      cat "$TMP/out" >&2
      fail "$label: expected failure, got pass"
    fi
    if [[ -n "$reason" ]] && ! grep -qF -e "$reason" "$TMP/out"; then
      cat "$TMP/out" >&2
      fail "$label: failure does not name $reason"
    fi
  fi
}

machine 'func(s state, c int) ([]ev, error) { if c < 0 { return nil, errNegative }; return []ev{{}}, nil }'
expect pass "pure literal"

machine 'decide' 'func decide(s state, c int) ([]ev, error) { return helper(c), nil }
func helper(c int) []ev { return make([]ev, c) }'
expect pass "pure named function with a pure helper"

machine 'func(s state, c int) ([]ev, error) { _ = time.Now(); return nil, nil }'
expect fail "clock in a literal" "time.Now"

machine 'func(s state, c int) ([]ev, error) { _ = time.Duration(c) * time.Second; return nil, nil }'
expect pass "time arithmetic without the clock"

machine 'decide' 'func decide(s state, c int) ([]ev, error) { return stamp(), nil }
func stamp() []ev { _ = rand.IntN(4); return nil }'
expect fail "entropy in a same-package helper" "rand.IntN"

machine 'svc.decide' 'func (d *decider) decide(s state, c int) ([]ev, error) { d.db.QueryRow(ctx, "q"); return nil, nil }'
expect fail "database call in a method value" "method QueryRow"

machine 'func(s state, c int) ([]ev, error) { go audit(); return nil, nil }'
expect fail "goroutine" "go statement"

machine 'func(s state, c int) ([]ev, error) { done <- struct{}{}; return nil, nil }'
expect fail "channel send" "channel send"

machine 'func(s state, c int) ([]ev, error) { <-done; return nil, nil }'
expect fail "channel receive" "channel receive"

machine 'func(s state, c int) ([]ev, error) { fmt.Println(c); return nil, nil }'
expect fail "print" "fmt.Println"

machine 'func(s state, c int) ([]ev, error) { return nil, fmt.Errorf("bad %d", c) }'
expect pass "fmt.Errorf builds a value"

machine 'newDecider(cfg)' 'func newDecider(c config) func(state, int) ([]ev, error) { _ = os.Getenv("X"); return nil }'
expect fail "impure factory" "os.Getenv"

machine 'func(s state, c int) ([]ev, error) { _ = time.Now() // cp:allow-impure-transition
	return nil, nil }'
expect pass "waiver on the line"

machine 'func(s state, c int) ([]ev, error) { return loop(c), nil }' 'func loop(c int) []ev { if c > 0 { return loop(c - 1) }; _ = time.Since(t0); return nil }'
expect fail "recursive helper terminates and is still checked" "time.Since"

# A struct that only shares the field names is not a Machine.
rm -rf "$TMP/p"
mkdir -p "$TMP/p/svc"
cat >"$TMP/p/svc/svc.go" <<'EOF'
package svc

var r = Rule{Decide: func() { _ = time.Now() }}
EOF
expect pass "other struct with a Decide field"

echo "statemachine purity check tests passed"
