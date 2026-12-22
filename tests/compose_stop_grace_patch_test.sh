#!/bin/bash
# Managed-patch contract for patch_compose_stop_grace_period.
#
# The server uses 30 seconds for requests, then 30 seconds for its cleanups. The
# patch raises the 15s value that Foundation shipped, and changes no other value.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
PATCHER="$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/stop-grace-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

# Usage: check <label> <server line before> <server line after> <worker line>
check() {
    local dir="$WORK/project"
    rm -rf "$dir"
    mkdir -p "$dir"
    render "$2" "$4" >"$dir/docker-compose.yml"
    render "$3" "$4" >"$WORK/want.yml"
    for _ in first second; do
        bash "$PATCHER" "$dir" --only compose_stop_grace_period >"$WORK/log" 2>&1 || {
            cat "$WORK/log" >&2
            exit 1
        }
        diff "$WORK/want.yml" "$dir/docker-compose.yml" >&2 || {
            echo "[FAIL] $1" >&2
            exit 1
        }
    done
    echo "[OK] $1"
}

render() {
    printf 'services:\n  server:\n    container_name: app-server\n'
    [[ -z "$1" ]] || printf '    %s\n' "$1"
    printf '\n    restart: always\n  worker:\n    container_name: app-worker\n'
    [[ -z "$2" ]] || printf '    %s\n' "$2"
}

old='stop_grace_period: 15s'
new='stop_grace_period: 65s'
check "raises the value that Foundation shipped" "$old" "$new" 'stop_grace_period: 35s'
check "adds a missing value" "" "$new" ""
check "keeps a custom value" 'stop_grace_period: 20s' 'stop_grace_period: 20s' ""
check "keeps the value of another service" "$new" "$new" "$old"
grep -Fq "$new" "$FOUNDATION_DIR/templates/docker/docker-compose.yml" || {
    echo "[FAIL] the template and the patch differ" >&2
    exit 1
}
echo "compose stop grace patch test passed"
