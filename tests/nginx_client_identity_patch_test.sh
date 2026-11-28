#!/bin/bash
# Managed-patch contract for the nginx client identity (real IP) change.
#
# Three properties matter:
#
#   1. Convergence. The real-IP block that the patch writes into an older
#      project's start.sh is byte-identical to the block in the template.
#   2. Idempotence. A second run changes nothing.
#   3. Safe default. Without REAL_IP_TRUSTED_CIDRS, nginx trusts no forwarded
#      address. If the default trusted the attached subnets, any client behind
#      Docker's userland proxy could forge its rate-limit key.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FOUNDATION_DIR="$(dirname "$SCRIPT_DIR")"
PATCHER="$FOUNDATION_DIR/tooling/scripts/scaffold_managed_patches.sh"
TEMPLATE_START="$FOUNDATION_DIR/templates/docker/start.sh"
failed=0

pass() { echo "[OK] $1"; }
fail() {
    echo "[FAIL] $1" >&2
    shift
    for d in "$@"; do echo "  $d" >&2; done
    failed=1
}

WORK="$(mktemp -d "${TMPDIR:-/tmp}/client-identity-test.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

project="$WORK/project"
mkdir -p "$project/config"
fixture="$SCRIPT_DIR/fixtures/nginx_edge_legacy"
cp "$fixture/nginx.conf" "$project/config/nginx.conf"
cp "$fixture/default.conf.template" "$project/config/default.conf.template"
cp "$fixture/start.sh" "$project/start.sh"

run_patch() {
    bash "$PATCHER" "$project" --only nginx_edge_transport,static_precompression,nginx_client_identity 2>&1
}

# Prints the real-IP block: from its heading to the `fi` that closes it.
# That `fi` is the first one at column 0 after the X-Forwarded-For echo.
real_ip_block() {
    awk '/^# Real client address for per-client limits and logs\.$/ { on = 1 }
         on { print }
         on && /Client address: X-Forwarded-For from/ { last = 1 }
         on && last && /^fi$/ { exit }' "$1"
}

run_patch >/dev/null
if [[ -z "$(real_ip_block "$project/start.sh")" ]]; then
    fail "patch wrote no real-IP block into start.sh"
elif ! diff <(real_ip_block "$project/start.sh") <(real_ip_block "$TEMPLATE_START") >/dev/null; then
    fail "patched real-IP block differs from the template" \
        "$(diff <(real_ip_block "$project/start.sh") <(real_ip_block "$TEMPLATE_START") | head -20)"
else
    pass "patched real-IP block matches the template"
fi

before="$(cat "$project/start.sh" "$project/config/nginx.conf" "$project/config/default.conf.template" | shasum)"
run_patch >/dev/null
after="$(cat "$project/start.sh" "$project/config/nginx.conf" "$project/config/default.conf.template" | shasum)"
if [[ "$before" == "$after" ]]; then
    pass "second patch run changes nothing"
else
    fail "second patch run changed the project"
fi

if grep -Fq 'burst=150' "$project/config/default.conf.template"; then
    pass "/v1/ burst raised for the projection fan-out"
else
    fail "/v1/ burst was not raised"
fi

# Runs the template's block with a stub `ip` and a temporary config path.
# Prints the exit code, then the generated config.
render() {
    local env_value="$1" set_env="$2"
    local dir="$WORK/render"
    rm -rf "$dir" && mkdir -p "$dir/bin"
    cat > "$dir/bin/ip" <<'STUB'
#!/bin/sh
# IPv4 has one attached subnet and one route via a gateway; IPv6 has none.
if [ "$1" = "-4" ]; then
    echo "default via 172.18.0.1 dev eth0"
    echo "172.18.0.0/16 dev eth0 proto kernel scope link src 172.18.0.5"
fi
STUB
    chmod +x "$dir/bin/ip"
    real_ip_block "$TEMPLATE_START" | sed "s|/etc/nginx/conf.d/00-real-ip.conf|$dir/00-real-ip.conf|" > "$dir/block.sh"
    local code=0
    if [[ "$set_env" == "set" ]]; then
        PATH="$dir/bin:$PATH" REAL_IP_TRUSTED_CIDRS="$env_value" sh "$dir/block.sh" >/dev/null 2>&1 || code=$?
    else
        (unset REAL_IP_TRUSTED_CIDRS; PATH="$dir/bin:$PATH" sh "$dir/block.sh" >/dev/null 2>&1) || code=$?
    fi
    echo "exit=$code"
    [[ -f "$dir/00-real-ip.conf" ]] && cat "$dir/00-real-ip.conf"
    return 0
}

out="$(render "" unset)"
if [[ "$out" == "exit=0" ]]; then
    pass "unset trusts no forwarded address (empty config)"
else
    fail "unset must write an empty real-IP config" "$out"
fi

out="$(render "none" set)"
if [[ "$out" == "exit=0" ]]; then
    pass "\"none\" trusts no forwarded address"
else
    fail "\"none\" must write an empty real-IP config" "$out"
fi

out="$(render "10.0.0.0/8, 192.168.1.0/24" set)"
if grep -Fq "set_real_ip_from 10.0.0.0/8;" <<<"$out" \
    && grep -Fq "set_real_ip_from 192.168.1.0/24;" <<<"$out" \
    && grep -Fq "real_ip_recursive on;" <<<"$out" \
    && ! grep -Fq "172.18.0.0/16" <<<"$out"; then
    pass "a CIDR list trusts exactly those ranges"
else
    fail "a CIDR list must trust exactly the named ranges" "$out"
fi

out="$(render "auto" set)"
if grep -Fq "set_real_ip_from 172.18.0.0/16;" <<<"$out" && ! grep -Fq "default" <<<"$out"; then
    pass "\"auto\" trusts only the attached subnets"
else
    fail "\"auto\" must trust the connected subnets and skip routes via a gateway" "$out"
fi

out="$(render "10.0.0.1" set)"
if grep -Fq "exit=1" <<<"$out"; then
    pass "a bare address is refused as not a CIDR"
else
    fail "a bare address must be refused" "$out"
fi

if [[ "$failed" -ne 0 ]]; then
    echo "nginx client identity patch test failed" >&2
    exit 1
fi
echo "nginx client identity patch test passed"
