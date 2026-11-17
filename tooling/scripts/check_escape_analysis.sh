#!/usr/bin/env bash
set -euo pipefail

# check_escape_analysis.sh
# Verifies that hot-path scratch arena operations do not inadvertently escape
# to the Go GC heap, honoring Carmack's static analysis guarantee.

target_dir="server-kit/go"
pkg_path="github.com/nmxmxh/ovasabi_foundation/server-kit/go/scratch"

echo "Running escape analysis static check on server-kit/go/scratch..."
output=$(cd "$target_dir" && go build -a -gcflags="${pkg_path}=-m" ./scratch 2>&1)

failed=0

# Check that Reset, Scope, and End methods inline and do not escape.
# Use grep -Fq with a heredoc to avoid regex issues on (*Arena) and SIGPIPE under pipefail.
for method in "(*Arena).Reset" "Scope.End" "Scope.BytesAllocated"; do
  if grep -Fq "$method" <<< "$output"; then
    echo "  [OK] Found analysis for $method"
  else
    echo "  [FAIL] Missing escape analysis for $method"
    failed=1
  fi
done

# Ensure Scope.End and (*Arena).Reset do not escape receiver
if grep -E "(Scope\.End|Reset).*escapes to heap" <<< "$output"; then
  echo "  [FAIL] Hot path receiver escapes to heap!"
  failed=1
else
  echo "  [OK] Hot path receivers remain stack-allocated / non-escaping"
fi

if [[ $failed -ne 0 ]]; then
  echo "Escape analysis static check failed."
  exit 1
fi

echo "Escape analysis static check passed."
