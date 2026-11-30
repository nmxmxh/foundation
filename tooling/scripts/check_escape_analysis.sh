#!/usr/bin/env bash
set -euo pipefail

# check_escape_analysis.sh
# Verifies that hot-path scratch arena and stack-first operations do not
# inadvertently escape to the Go GC heap.

target_dir="server-kit/go"
pkg_pattern="github.com/nmxmxh/ovasabi_foundation/server-kit/go/..."

echo "Running escape analysis static check on scratch, logger, extension, auth, and projectiongw..."
output=$(cd "$target_dir" && go build -a -gcflags="${pkg_pattern}=-m" ./scratch ./logger ./extension ./auth ./projectiongw 2>&1)

failed=0

# Check that Reset, Scope, and End methods inline and do not escape.
# Use grep -Fq to avoid regex issues on (*Arena) and SIGPIPE under pipefail.
for symbol in "(*Arena).Reset" "Scope.End" "Scope.BytesAllocated" "Object.sortedKeysInto" "discriminator.func1"; do
  if grep -Fq "$symbol" <<< "$output"; then
    echo "  [OK] Found analysis for $symbol"
  else
    echo "  [FAIL] Missing escape analysis for $symbol"
    failed=1
  fi
done

# Ensure Scope.End and (*Arena).Reset do not escape receiver.
if grep -E "(Scope\.End|Reset).*escapes to heap" <<< "$output"; then
  echo "  [FAIL] Hot path receiver escapes to heap!"
  failed=1
else
  echo "  [OK] Hot path receivers remain stack-allocated / non-escaping"
fi

# Ensure stack-first buffers in audited packages stay on the stack.
if grep -E "extension/value\.go:.*moved to heap: stack|logger/handler\.go:.*moved to heap: (stack|found|present)|auth/jwt\.go:.*moved to heap: (innerBuf|outerBuf|expected|actual|srcBuf|dstBuf)|projectiongw/snapshot_cache\.go:.*moved to heap: (stack|stackBuf|hexBuf)" <<< "$output"; then
  echo "  [FAIL] Stack-first buffer moved to heap!"
  failed=1
else
  echo "  [OK] Audited stack-first buffers remain on the stack"
fi

if [[ $failed -ne 0 ]]; then
  echo "Escape analysis static check failed."
  exit 1
fi

echo "Escape analysis static check passed."
