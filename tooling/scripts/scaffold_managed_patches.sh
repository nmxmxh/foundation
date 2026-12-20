#!/usr/bin/env bash

set -euo pipefail

target="${1:-}"
if [[ -z "$target" ]]; then
  echo "usage: scaffold_managed_patches.sh <project-path> [--only patch_name,...]" >&2
  exit 2
fi

if [[ ! -d "$target" ]]; then
  echo "project path not found: $target" >&2
  exit 2
fi

foundation_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
versions_tsv="$foundation_root/tooling/versions.tsv"
foundation_version="$(cat "$foundation_root/VERSION" 2>/dev/null || echo "unknown")"

patched=0
version_conflicts=0

# The patch ledger makes "which fixes has this project received" answerable.
#
# log_patch used to print and forget, so the only record that a patch had ever
# run was the console scrollback of whoever ran the update. That is also why
# stale patches are hard to retire: without evidence that every project has
# passed through a fix, nobody can safely delete it.
ledger_path() {
  printf '%s/.foundation-patches.tsv' "$target"
}

log_patch() {
  local label="$1"
  printf '[PATCH] %s\n' "$label"
  patched=$((patched + 1))

  local ledger
  ledger="$(ledger_path)"
  if [[ ! -f "$ledger" ]]; then
    printf '# applied_at\tfoundation_version\tpatch\n' >"$ledger"
  fi
  printf '%s\t%s\t%s\n' \
    "$(date -u +"%Y-%m-%dT%H:%M:%SZ")" "$foundation_version" "$label" >>"$ledger"
}

# ---------------------------------------------------------------------------
# Manifest-driven version patching
#
# The old form of this hardcoded a migration pair per bump — "rewrite 1.25 to
# 1.26" — which has two failure modes. A project sitting on 1.24 matches no pair
# and is silently stranded, and every historical pair has to be kept forever or
# older projects stop upgrading. Over a decade that is an accumulating ladder
# nobody can safely prune.
#
# Instead: read the wanted value from tooling/versions.tsv and rewrite whatever
# is there. State stays O(1) per key, and no project can be stranded by not
# matching a literal.
#
# The class column decides whether the rewrite is allowed at all.
# ---------------------------------------------------------------------------

version_field() {
  local key="$1" field="$2"
  [[ -f "$versions_tsv" ]] || return 0
  awk -F'\t' -v k="$key" -v f="$field" '
    /^#/ { next }
    NF && $1 == k { print $f; exit }
  ' "$versions_tsv"
}

# retarget_version FILE KEY
#
# Rewrites every declaration of KEY in FILE to the manifest value, covering the
# three shapes the templates use: `ARG KEY=x`, `KEY=x`, and `${KEY:-x}`.
#
# Reversible keys are rewritten, because reverting one costs a number change and
# nothing else. Irreversible keys are never rewritten here — a Postgres or Redis
# major rewrites the data directory, so moving it is a migration the project
# plans, not something an update does on its way past.
retarget_version() {
  local file="$1" key="$2"
  [[ -f "$file" ]] || return 0

  local want class
  want="$(version_field "$key" 2)"
  class="$(version_field "$key" 3)"
  [[ -n "$want" ]] || return 0

  if [[ "$class" != "reversible" ]]; then
    # Irreversible: report a project value that differs, never touch it.
    local found
    found="$(perl -ne "print \$1 if /(?:ARG\\s+)?${key}(?::-|=)([^\"'}\\s]+)/" "$file" | head -n 1)"
    if [[ -n "$found" && "$found" != "$want" ]]; then
      printf '[HOLD] %s=%s in %s is project-owned (%s); Foundation ships %s and will not move it.\n' \
        "$key" "$found" "${file#$target/}" "$class" "$want"
    fi
    return 0
  fi

  local before
  before="$(mktemp)"
  cp "$file" "$before"
  PATCH_KEY="$key" PATCH_WANT="$want" perl -0pi -e '
    my $k = $ENV{PATCH_KEY};
    my $w = $ENV{PATCH_WANT};
    s/(ARG\s+\Q$k\E=)[^\s"]+/$1$w/g;
    s/(^|\n)(\Q$k\E=)[^\s"]*/$1$2$w/g;
    s/(\$\{\Q$k\E:-)[^}]*(\})/$1$w$2/g;
  ' "$file"

  if ! cmp -s "$before" "$file"; then
    log_patch "$key retargeted to $want: ${file#$target/}"
  fi
  rm -f "$before"
}

# Raise Go requirements without reducing newer project requirements.
# @since 0.0.1
patch_go_security() {
  local want file before
  want="$(version_field GO_VERSION 2)"
  [[ "$want" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  for file in "$target/go.mod" "$target/go.work"; do
    [[ -f "$file" ]] || continue
    before="$(mktemp)"
    cp "$file" "$before"
    GO_SECURITY_FLOOR="$want" perl -0pi -e '
      sub older {
        my @a = split /\./, shift;
        my @b = split /\./, $ENV{GO_SECURITY_FLOOR};
        for my $i (0..2) {
          my $cmp = ($a[$i] // 0) <=> $b[$i];
          return $cmp < 0 if $cmp;
        }
        return 0;
      }
      s/^(go )(\d+\.\d+(?:\.\d+)?)([ \t]*)$/$1 . (older($2) ? $ENV{GO_SECURITY_FLOOR} : $2) . $3/gme;
      s/^(toolchain go)(\d+\.\d+(?:\.\d+)?)([ \t]*)$/$1 . (older($2) ? $ENV{GO_SECURITY_FLOOR} : $2) . $3/gme;
    ' "$file"
    if ! cmp -s "$before" "$file"; then
      log_patch "Go security floor $want: ${file#$target/}"
    fi
    rm -f "$before"
  done
  retarget_version "$target/.env" GO_VERSION
  retarget_version "$target/.env.example" GO_VERSION
  retarget_version "$target/Dockerfile" GO_VERSION
  for file in "$target/docker-compose.yml" "$target/docker-compose.dev.yml" "$target/docker-compose.test.yml"; do
    retarget_version "$file" GO_VERSION
  done
}

# Copy reviewed Rust dependency metadata from Core into its read-only references.
# @since 0.0.1
patch_rust_security() {
  local relative source destination
  for relative in runtime-sdk/rust/Cargo.lock runtime-sdk/rust/crates/ovrt-wasm-host/Cargo.toml; do
    source="$foundation_root/$relative"
    destination="$target/foundation/$relative"
    [[ -f "$destination" ]] || continue
    if ! cmp -s "$source" "$destination"; then
      cp "$source" "$destination"
      log_patch "Rust security metadata: foundation/$relative"
    fi
  done
  local row
  local assets=(
    "tooling/scripts/rust_dependency_check.sh:scripts/checks/rust_dependency_check.sh"
    "tooling/scripts/rust_static_analysis_check.sh:scripts/checks/rust_static_analysis_check.sh"
    "templates/github/workflows/security.yml:.github/workflows/security.yml"
    "tooling/scripts/rust_dependency_check.sh:foundation/tooling/scripts/rust_dependency_check.sh"
    "tooling/scripts/rust_static_analysis_check.sh:foundation/tooling/scripts/rust_static_analysis_check.sh"
  )
  for row in "${assets[@]}"; do
    source="$foundation_root/${row%%:*}"
    destination="$target/${row#*:}"
    [[ -d "$(dirname "$destination")" ]] || continue
    if [[ ! -f "$destination" ]] || ! cmp -s "$source" "$destination"; then
      cp "$source" "$destination"
      log_patch "Rust audit control: ${row#*:}"
    fi
  done
}

# report_irreversible_range checks the project's own .env — what Compose
# actually resolves — against the supported range, and fails the update when an
# irreversible service is outside it. This is the one version condition that
# stops an update rather than warning, because proceeding would mean running
# migrations against an engine Foundation no longer supports.
report_irreversible_range() {
  local env_file="$target/.env"
  [[ -f "$env_file" ]] || return 0
  [[ -f "$versions_tsv" ]] || return 0

  local key class supported found lo hi major
  while IFS=$'\t' read -r key _value class supported _notes; do
    [[ -z "${key:-}" || "${key:0:1}" == "#" ]] && continue
    [[ "$class" == "irreversible" ]] || continue
    [[ "$supported" == *".."* ]] || continue

    found="$(perl -ne "print \$1 if /^${key}=(.+?)\\s*\$/" "$env_file" | head -n 1)"
    [[ -n "$found" ]] || continue

    major="$(printf '%s\n' "${found##*:}" | perl -ne 'if (/-pg(\d+)/) { print $1; exit } print $1 if /^(\d+)/')"
    lo="$(printf '%s\n' "${supported%%..*}" | perl -ne 'print $1 if /^(\d+)/')"
    hi="$(printf '%s\n' "${supported##*..}" | perl -ne 'print $1 if /^(\d+)/')"
    [[ -n "$major" && -n "$lo" && -n "$hi" ]] || continue

    if (( major < lo || major > hi )); then
      printf '[CONFLICT] %s=%s is outside the supported range %s.\n' "$key" "$found" "$supported"
      printf '           Upgrading rewrites on-disk state and cannot be undone by\n'
      printf '           setting the old value back. Plan the data migration, then\n'
      printf '           re-run the update.\n'
      version_conflicts=$((version_conflicts + 1))
    fi
  done < "$versions_tsv"
}

# @since 0.0.1
replace_in_file() {
  local file="$1"
  local search="$2"
  local replace="$3"
  local label="$4"

  [[ -f "$file" ]] || return 0
  if ! grep -Fq -- "$search" "$file"; then
    return 0
  fi

  # Compare before and after rather than logging on the search hit alone.
  #
  # A match does not imply a change: where the search string is a substring of
  # the replacement, the substitution is a no-op on an already-patched file and
  # the patch would report work it did not do. That was invisible while
  # log_patch only printed; once it writes a ledger entry, an untruthful log
  # becomes drift, and the idempotency invariant catches it.
  local before
  before="$(mktemp)"
  cp "$file" "$before"

  PATCH_SEARCH="$search" PATCH_REPLACE="$replace" perl -0pi -e 's/\Q$ENV{PATCH_SEARCH}\E/$ENV{PATCH_REPLACE}/g' "$file"

  if ! cmp -s "$before" "$file"; then
    log_patch "$label: ${file#$target/}"
  fi
  rm -f "$before"
}

# replace_go_version_defaults now retargets every reversible toolchain version
# from tooling/versions.tsv rather than carrying a hardcoded 1.25 -> 1.26 pair.
# Adding Go 1.27 later is a one-line manifest edit, and a project on any older
# version is picked up rather than stranded for not matching a literal.
# @since 0.0.1
replace_go_version_defaults() {
  local file="$1"
  [[ -f "$file" ]] || return 0

  retarget_version "$file" GO_VERSION
  retarget_version "$file" ALPINE_VERSION
  retarget_version "$file" NODE_VERSION
  retarget_version "$file" MIGRATE_VERSION
  # POSTGRES_VERSION and REDIS_VERSION are deliberately absent: they are
  # irreversible and project-owned. retarget_version would refuse them anyway,
  # but leaving them out states the intent at the call site.
}

# @since 0.0.1
patch_generated_ignore_contract() {
  local file="$1"
  [[ -f "$file" ]] || return 0

  local broad_generated_ignore='# Generated files
**/generated/
'
  replace_in_file "$file" "$broad_generated_ignore" "" "remove blanket generated ignore"
}

# @since 0.0.1
patch_compose_targets() {
  local compose="$1"
  local dockerfile="$target/Dockerfile"
  [[ -f "$compose" && -f "$dockerfile" ]] || return 0

  local before
  before="$(mktemp)"
  cp "$compose" "$before"

  if grep -q ' AS final$' "$dockerfile"; then
    perl -0pi -e 's/target:\s+final-app/target: final/g' "$compose"
  fi

  if grep -q ' AS frontend$' "$dockerfile"; then
    perl -0pi -e 's/target:\s+final-nginx/target: frontend/g' "$compose"
  fi

  if ! cmp -s "$before" "$compose"; then
    log_patch "Docker Compose build target drift: ${compose#$target/}"
  fi
  rm -f "$before"
}

project_name_from_metadata() {
  local file="$target/.foundation"
  if [[ -f "$file" ]] && grep -q '^PROJECT_NAME=' "$file"; then
    sed -n 's/^PROJECT_NAME=//p' "$file" | head -n 1
    return 0
  fi
  basename "$target" | sed 's/_v[0-9]*$//'
}

# The compose Postgres service is app-postgres, not "postgres": on a shared
# proxy network (Coolify's) the bare alias collides with the platform's own
# database and Docker DNS round-robins between the two. Existing projects that
# still carry the old name are renamed in place — service key, depends_on
# entries, DB_HOST defaults, and the migrate guard message — never credentials
# like POSTGRES_USER/DB_USER, whose value "postgres" is unrelated to the alias.
# @since 0.0.1
rename_compose_postgres_service() {
  local compose="$1"
  [[ -f "$compose" ]] || return 0
  grep -Eq '^  postgres:' "$compose" || return 0

  local before
  before="$(mktemp)"
  cp "$compose" "$before"
  perl -0pi -e '
    s/^  postgres:/  app-postgres:/mg;
    s/^      postgres:/      app-postgres:/mg;
    s/\{DB_HOST:-postgres\}/{DB_HOST:-app-postgres}/g;
    s/^(\s*- DB_HOST)=postgres$/$1=app-postgres/mg;
    s/use DB_HOST=postgres,/use DB_HOST=app-postgres,/g;
  ' "$compose"
  if ! cmp -s "$before" "$compose"; then
    log_patch "Docker Compose Postgres service renamed to app-postgres: ${compose#$target/}"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_compose_database_contract() {
  local compose="$target/docker-compose.yml"
  [[ -f "$compose" ]] || return 0

  local project_name
  project_name="$(project_name_from_metadata)"

  rename_compose_postgres_service "$compose"
  rename_compose_postgres_service "$target/docker-compose.dev.yml"

  if ! grep -Eq '^  app-postgres:' "$compose"; then
    local postgres_block
    postgres_block="$(cat <<EOF
  # PostgreSQL Database
  app-postgres:
    build:
      context: .
      dockerfile: Dockerfile.postgres
      args:
        POSTGRES_BASE_IMAGE: "\${POSTGRES_BASE_IMAGE:-postgres}"
        POSTGRES_VERSION: "\${POSTGRES_VERSION:-18}"
    container_name: \${SERVICE_NAME:-$project_name}-postgres
    command: ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf", "-c", "hba_file=/etc/postgresql/pg_hba.conf"]
    expose:
      - "5432"
    volumes:
      # PostgreSQL 18+ stores data in major-version-specific subdirectories.
      # Mount the parent directory so pg_upgrade can work across versions.
      - postgres_data:/var/lib/postgresql
    environment:
      POSTGRES_USER: "\${DB_USER:-postgres}"
      POSTGRES_PASSWORD: "\${DB_PASSWORD:-postgres}"
      POSTGRES_DB: "\${DB_NAME:-$project_name}"
      POSTGRES_INITDB_ARGS: "--auth-host=scram-sha-256 --auth-local=trust"
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "\${DB_USER:-postgres}", "-d", "\${DB_NAME:-$project_name}"]
      interval: 5s
      timeout: 3s
      retries: 10
      start_period: 10s
    networks:
      - app-network
    restart: unless-stopped
EOF
)"
    insert_before_marker_or_append "$compose" "  # Redis Cache" "$postgres_block" "Docker Compose managed Postgres service"
  fi

  if ! grep -Fq '      DB_HOST: "${DB_HOST:-app-postgres}"' "$compose"; then
    local server_db_env
    server_db_env="$(cat <<EOF
      DATABASE_URL: "\${DATABASE_URL:-}"
      DB_HOST: "\${DB_HOST:-app-postgres}"
      DB_PORT: "\${DB_PORT:-5432}"
      DB_USER: "\${DB_USER:-postgres}"
      DB_PASSWORD: "\${DB_PASSWORD:-postgres}"
      DB_NAME: "\${DB_NAME:-$project_name}"
      DB_SSLMODE: "\${DB_SSLMODE:-disable}"
EOF
)"
    replace_in_file "$compose" '      DATABASE_URL: "${DATABASE_URL:-}"' "$server_db_env" "Docker Compose server database environment"
  fi

  replace_in_file "$compose" '      - DB_HOST=${DB_HOST:-}' '      - DB_HOST=${DB_HOST:-app-postgres}' "Docker Compose migrate database host default"
  replace_in_file "$compose" '      - DB_PASSWORD=${DB_PASSWORD:-}' '      - DB_PASSWORD=${DB_PASSWORD:-postgres}' "Docker Compose migrate database password default"

  local before_frontend
  before_frontend="$(mktemp)"
  cp "$compose" "$before_frontend"
  perl -0pi -e 's/(^  frontend:\n(?:(?!^  [A-Za-z0-9_-]+:).)*?    networks:\n      - app-network\n)    depends_on:\n      (?:app-)?postgres:\n        condition: service_healthy\n    environment:/${1}    environment:/ms' "$compose"
  if ! cmp -s "$before_frontend" "$compose"; then
    log_patch "Docker Compose removes accidental frontend Postgres dependency: ${compose#$target/}"
  fi
  rm -f "$before_frontend"

  if ! awk '
    /^  migrate:/ { in_migrate = 1; next }
    /^  [A-Za-z0-9_-]+:/ && in_migrate { in_migrate = 0 }
    in_migrate && /depends_on:/ { found = 1 }
    END { exit found ? 0 : 1 }
  ' "$compose"; then
    local before_migrate
    before_migrate="$(mktemp)"
    cp "$compose" "$before_migrate"
    perl -0pi -e 's/(^  migrate:\n(?:(?!^  [A-Za-z0-9_-]+:).)*?    networks:\n      - app-network\n)    environment:/${1}    depends_on:\n      app-postgres:\n        condition: service_healthy\n    environment:/ms' "$compose"
    if ! cmp -s "$before_migrate" "$compose"; then
      log_patch "Docker Compose migrate waits for Postgres: ${compose#$target/}"
    fi
    rm -f "$before_migrate"
  fi

  if ! grep -Fq 'DATABASE_URL points at localhost' "$compose"; then
    local db_url_line='        db_url="$${DATABASE_URL:-}"'
    local db_url_guard='        db_url="$${DATABASE_URL:-}"
        if printf '\''%s'\'' "$$db_url" | grep -Eqi '\''@(localhost|127\.0\.0\.1|\[::1\]|::1)(:|/)'\''; then
          echo "DATABASE_URL points at localhost, which is the migrate container itself."
          echo "Unset DATABASE_URL and use DB_HOST=app-postgres, or set DATABASE_URL to the reachable Postgres service hostname."
          exit 1
        fi'
    replace_in_file "$compose" "$db_url_line" "$db_url_guard" "Docker Compose migrate rejects container-local DATABASE_URL"
  fi

  if ! grep -Eq '^  postgres_data:' "$compose"; then
    local before
    before="$(mktemp)"
    cp "$compose" "$before"
    if grep -q '^volumes:' "$compose"; then
      perl -0pi -e 's/^volumes:\n/volumes:\n  postgres_data:\n    driver: local\n/m' "$compose"
    else
      printf '\nvolumes:\n  postgres_data:\n    driver: local\n' >>"$compose"
    fi
    if ! cmp -s "$before" "$compose"; then
      log_patch "Docker Compose Postgres volume: ${compose#$target/}"
    fi
    rm -f "$before"
  fi
}

# @since 0.0.1
patch_coolify_deploy_contract() {
  local compose="$target/docker-compose.yml"
  local dev_compose="$target/docker-compose.dev.yml"
  local project_name
  project_name="$(project_name_from_metadata)"
  local pg_hba="$target/config/pg_hba.conf"

  if [[ -f "$pg_hba" ]]; then
    replace_in_file "$pg_hba" 'local   all             all                                     scram-sha-256' 'local   all             all                                     trust' "Postgres hba keeps local operator recovery auth"
    replace_in_file "$pg_hba" '# Require SCRAM for local, IPv4, and IPv6 clients so migration/app containers
# can connect without relying on PGDATA-generated localhost-only defaults.' '# Container-local socket access is trusted for operator recovery through
# `docker exec`. TCP clients, including migrations and app containers on the
# Compose network, must authenticate with SCRAM.' "Postgres hba documents local operator recovery auth"
  fi

  if [[ -f "$compose" ]]; then
    replace_in_file "$compose" '    image: postgres:${POSTGRES_VERSION:-18}' '    build:
      context: .
      dockerfile: Dockerfile.postgres
      args:
        POSTGRES_BASE_IMAGE: "${POSTGRES_BASE_IMAGE:-postgres}"
        POSTGRES_VERSION: "${POSTGRES_VERSION:-18}"' "Docker Compose bakes Postgres config"

    replace_in_file "$compose" '    command: ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf"]' '    command: ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf", "-c", "hba_file=/etc/postgresql/pg_hba.conf"]' "Docker Compose uses baked Postgres hba"

    replace_in_file "$compose" '      - ./config/postgresql.conf:/etc/postgresql/postgresql.conf:ro
' '' "Docker Compose removes Postgres config bind"

    replace_in_file "$compose" '      POSTGRES_INITDB_ARGS: "--auth-host=scram-sha-256 --auth-local=scram-sha-256"' '      POSTGRES_INITDB_ARGS: "--auth-host=scram-sha-256 --auth-local=trust"' "Docker Compose keeps local Postgres recovery auth"

    if ! grep -Fq 'POSTGRES_INITDB_ARGS: "--auth-host=scram-sha-256 --auth-local=trust"' "$compose"; then
      replace_in_file "$compose" '      POSTGRES_DB: "${DB_NAME:-'"$project_name"'}"' '      POSTGRES_DB: "${DB_NAME:-'"$project_name"'}"
      POSTGRES_INITDB_ARGS: "--auth-host=scram-sha-256 --auth-local=trust"' "Docker Compose sets Postgres SCRAM init auth"
      replace_in_file "$compose" '      POSTGRES_DB: "${DB_NAME:-{{PROJECT_NAME}}}"' '      POSTGRES_DB: "${DB_NAME:-{{PROJECT_NAME}}}"
      POSTGRES_INITDB_ARGS: "--auth-host=scram-sha-256 --auth-local=trust"' "Docker Compose sets Postgres SCRAM init auth"
    fi

    replace_in_file "$compose" '    image: ${REDIS_IMAGE:-redis:8-alpine}' '    build:
      context: .
      dockerfile: Dockerfile.redis
      args:
        REDIS_BASE_IMAGE: "${REDIS_BASE_IMAGE:-redis}"
        REDIS_VERSION: "${REDIS_VERSION:-8-alpine}"' "Docker Compose bakes Redis config"

    replace_in_file "$compose" '      - ./config/redis.conf:/usr/local/etc/redis/redis.conf:ro
' '' "Docker Compose removes Redis config bind"

    replace_in_file "$compose" '      # SSL CA certificate (for managed databases)
      - ${SSL_CA_CERT_PATH:-./config/certs/ca.crt}:/etc/ssl/certs/ca.crt:ro
' '' "Docker Compose removes default CA bind"

    replace_in_file "$compose" '    volumes:
      - ${SSL_CA_CERT_PATH:-./config/certs/ca.crt}:/etc/ssl/certs/ca.crt:ro
' '' "Docker Compose removes migrate CA bind"

    # Insert auth-fail handling if it's missing entirely. Emit the grace-window
    # form so cold-volume boots (pg_isready flips healthy before the initdb role
    # exists) don't hard-exit on the first "password authentication failed".
    if ! grep -Fq 'password authentication failed' "$compose"; then
      local auth_fail_block
      auth_fail_block='          if printf '\''%s'\'' "$$output" | grep -qi '\''Dirty database version'\''; then
            echo "Database is dirty - manual intervention required"
            exit $$status
          fi
          if printf '\''%s'\'' "$$output" | grep -Eqi '\''password authentication failed|failed SASL auth|no pg_hba\.conf entry'\''; then
            elapsed=$$(( $$(date +%s) - start_ts ))
            if [ $$elapsed -ge $$auth_grace ]; then
              echo "Migration failed: database authentication still failing after $${auth_grace}s grace."
              echo "Check DB_USER, DB_PASSWORD, DB_NAME, DATABASE_URL, and the existing Postgres volume credentials."
              exit $$status
            fi
            echo "Auth not ready yet ($${elapsed}s/$${auth_grace}s grace) - retrying..."
          fi'
      replace_in_file "$compose" '          if printf '\''%s'\'' "$$output" | grep -qi '\''Dirty database version'\''; then
            echo "Database is dirty - manual intervention required"
            exit $$status
          fi' "$auth_fail_block" "Docker Compose migration retries auth during Postgres cold-boot grace window"
    fi

    # Migrate the older hard-exit auth block to the grace-window form.
    if grep -Fq 'database authentication is not retryable' "$compose"; then
      local old_auth_block new_auth_block
      old_auth_block='          if printf '\''%s'\'' "$$output" | grep -Eqi '\''password authentication failed|failed SASL auth|no pg_hba\.conf entry'\''; then
            echo "Migration failed: database authentication is not retryable."
            echo "Check DB_USER, DB_PASSWORD, DB_NAME, DATABASE_URL, and the existing Postgres volume credentials."
            exit $$status
          fi'
      new_auth_block='          if printf '\''%s'\'' "$$output" | grep -Eqi '\''password authentication failed|failed SASL auth|no pg_hba\.conf entry'\''; then
            elapsed=$$(( $$(date +%s) - start_ts ))
            if [ $$elapsed -ge $$auth_grace ]; then
              echo "Migration failed: database authentication still failing after $${auth_grace}s grace."
              echo "Check DB_USER, DB_PASSWORD, DB_NAME, DATABASE_URL, and the existing Postgres volume credentials."
              exit $$status
            fi
            echo "Auth not ready yet ($${elapsed}s/$${auth_grace}s grace) - retrying..."
          fi'
      replace_in_file "$compose" "$old_auth_block" "$new_auth_block" "Docker Compose migration retries auth during Postgres cold-boot grace window"
    fi

    # Introduce start_ts / auth_grace bookkeeping alongside attempt/max_attempts.
    if ! grep -Fq 'auth_grace=$${MIGRATE_AUTH_GRACE_SECONDS' "$compose"; then
      replace_in_file "$compose" '        attempt=1
        max_attempts=$${MIGRATE_MAX_RETRIES:-120}
        while' '        attempt=1
        max_attempts=$${MIGRATE_MAX_RETRIES:-120}
        auth_grace=$${MIGRATE_AUTH_GRACE_SECONDS:-30}
        start_ts=$$(date +%s)
        while' "Docker Compose migration tracks auth-grace elapsed time"
    fi

    # Publish MIGRATE_AUTH_GRACE_SECONDS in the migrate env list.
    if ! grep -Fq 'MIGRATE_AUTH_GRACE_SECONDS' "$compose"; then
      replace_in_file "$compose" '      - MIGRATE_MAX_RETRIES=${MIGRATE_MAX_RETRIES:-120}
      - MIGRATE_PATH=/migrations' '      - MIGRATE_MAX_RETRIES=${MIGRATE_MAX_RETRIES:-120}
      - MIGRATE_AUTH_GRACE_SECONDS=${MIGRATE_AUTH_GRACE_SECONDS:-30}
      - MIGRATE_PATH=/migrations' "Docker Compose exposes MIGRATE_AUTH_GRACE_SECONDS"
    fi

    # Retract a shared JWT fallback that shipped as a hardening patch.
    #
    # It replaced `dev-change-me` with a 64-character random-looking literal, on
    # the reasoning that a longer default is a stronger default. It is not. The
    # literal is public in every repository that ran the patch and identical
    # across every project built from Foundation, so it is a published signing
    # key, not a secret — and unlike `dev-change-me` it reads as a real secret to
    # anyone reviewing a deployed config, so nothing flags it.
    #
    # The failure path was closed at both ends by accident: config validation
    # rejected an *empty* JWT_SECRET in production, and this fallback guaranteed
    # the value was never empty. A deploy that forgot to set JWT_SECRET passed
    # validation and signed tokens with a key on GitHub.
    #
    # This reverse patch restores the placeholder in projects that already
    # applied it. Rotating the deployed key is a separate operator action; the
    # patch cannot do it. config.validateSecurity now rejects both literals in
    # production, so a project that has not rotated fails at startup instead of
    # signing with a known key.
    # An update can restore the placeholder; it cannot rotate a key already in
    # use. Say so where the operator will see it.
    if grep -Fq 'Nx7Qk2vZpR8mYcJ4hLwT9sBdF3aVuGeHqMoI1jXnKrPyZ0AbCdEfSgUvWiOhLtMn' "$compose"; then
      echo "[SECURITY] $compose shipped a shared JWT fallback that is public in every Foundation project." >&2
      echo "[SECURITY] Restoring the placeholder. Rotate JWT_SECRET/JWT_SECRET_KEY in every deployed environment" >&2
      echo "[SECURITY] (openssl rand -base64 48) and invalidate tokens signed with the old key." >&2
      echo "[SECURITY] See docs/foundation/security_practices.md, Advisory 2026-08-25." >&2
    fi

    replace_in_file "$compose" '      JWT_SECRET: "${JWT_SECRET:-Nx7Qk2vZpR8mYcJ4hLwT9sBdF3aVuGeHqMoI1jXnKrPyZ0AbCdEfSgUvWiOhLtMn}"' '      JWT_SECRET: "${JWT_SECRET:-dev-change-me}"' "Docker Compose retracts shared JWT_SECRET fallback"
    replace_in_file "$compose" '      JWT_SECRET_KEY: "${JWT_SECRET_KEY:-Nx7Qk2vZpR8mYcJ4hLwT9sBdF3aVuGeHqMoI1jXnKrPyZ0AbCdEfSgUvWiOhLtMn}"' '      JWT_SECRET_KEY: "${JWT_SECRET_KEY:-dev-change-me}"' "Docker Compose retracts shared JWT_SECRET_KEY fallback"
  fi

  if [[ -f "$dev_compose" ]]; then
    replace_in_file "$dev_compose" '    image: postgres:${POSTGRES_VERSION:-18}
' '' "dev Compose inherits baked Postgres image"
    replace_in_file "$dev_compose" '    command: ["postgres", "-c", "config_file=/etc/postgresql/postgresql.conf"]
' '' "dev Compose inherits baked Postgres command"
    replace_in_file "$dev_compose" '      - ./config/postgresql.conf:/etc/postgresql/postgresql.conf:ro
' '' "dev Compose removes Postgres config bind"
  fi
}

# @since 0.0.1
patch_coolify_routing_labels() {
  local compose="$target/docker-compose.yml"
  [[ -f "$compose" ]] || return 0

  # Coolify generates Traefik routers from the service FQDN configuration. The
  # scaffold-level labels used shell-style defaults inside Docker label keys,
  # which Docker Compose leaves literal and Traefik treats as invalid/noisy
  # router names. Keep routing ownership with Coolify for generated apps.
  if ! grep -Fq 'traefik.http.routers.${SERVICE_NAME:-' "$compose"; then
    return 0
  fi

  local before
  before="$(mktemp)"
  cp "$compose" "$before"
  perl -0pi -e 's/\n    labels:\n      # Traefik routing \(customize paths as needed\)\n      - "traefik\.enable=true"\n      - "traefik\.http\.routers\.\$\{SERVICE_NAME:-[^"]+-api\.rule=[^"]+"\n      - "traefik\.http\.routers\.\$\{SERVICE_NAME:-[^"]+-api\.priority=10"\n      - "traefik\.http\.services\.\$\{SERVICE_NAME:-[^"]+-api\.loadbalancer\.server\.port=8080"\n      - "traefik\.http\.services\.\$\{SERVICE_NAME:-[^"]+-api\.loadbalancer\.server\.scheme=http"\n/\n/g' "$compose"
  perl -0pi -e 's/\n    labels:\n      - "traefik\.enable=true"\n      - "traefik\.http\.routers\.\$\{SERVICE_NAME:-[^"]+-web\.rule=PathPrefix\(`\/`\)"\n      - "traefik\.http\.routers\.\$\{SERVICE_NAME:-[^"]+-web\.priority=1"\n      - "traefik\.http\.services\.\$\{SERVICE_NAME:-[^"]+-web\.loadbalancer\.server\.port=80"\n/\n/g' "$compose"
  if ! cmp -s "$before" "$compose"; then
    log_patch "Docker Compose removes scaffold Traefik labels for Coolify-owned routing: ${compose#$target/}"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_reframe_frontend_dockerfile() {
  local file="$target/frontend/Dockerfile"
  [[ -f "$file" ]] || return 0

  local search='FROM fholzer/nginx-brotli:v1.24.0
COPY --from=build /app/frontend/dist /usr/share/nginx/html
COPY frontend/nginx.conf /etc/nginx/conf.d/default.conf
EXPOSE 80
CMD ["-g", "daemon off;"]'

  local replace='FROM alpine:3.23
RUN apk add --no-cache nginx nginx-mod-http-brotli ca-certificates && \
    mkdir -p /var/cache/nginx /var/run /var/log/nginx /var/lib/nginx
COPY --from=build /app/frontend/dist /usr/share/nginx/html
COPY frontend/nginx.conf /etc/nginx/conf.d/default.conf
EXPOSE 80
CMD ["nginx", "-g", "daemon off;"]'

  PATCH_SEARCH="$search" PATCH_REPLACE="$replace" replace_in_file "$file" "$search" "$replace" "removed nginx brotli image"
}

# @since 0.0.1
patch_runtime_native_dockerfile() {
  local file="$target/Dockerfile"
  local package_json="$target/frontend/package.json"
  [[ -f "$file" && -f "$package_json" ]] || return 0
  local entry package_path package_name search replace
  for entry in 'runtime-native/ts|@ovasabi/runtime-native' 'config-contracts/ts|@ovasabi/config-contracts' 'runtime-sdk/ts/browser-host|@ovasabi/runtime-browser'; do
    package_path="${entry%%|*}"
    package_name="${entry#*|}"
    grep -Fq "\"$package_name\"" "$package_json" || continue
    grep -Fq "file:../foundation/$package_path" "$package_json" || continue
    if ! grep -Fq "COPY foundation/$package_path/package.json ./foundation/$package_path/" "$file"; then
      search='COPY foundation/ui-minimal/ts/package.json ./foundation/ui-minimal/ts/'
      replace="$search
COPY foundation/$package_path/package.json ./foundation/$package_path/"
      replace_in_file "$file" "$search" "$replace" "runtime Docker package manifest: $package_path"
    fi
    if ! grep -Fq "COPY foundation/$package_path ./foundation/$package_path" "$file"; then
      search='COPY foundation/ui-minimal/ts ./foundation/ui-minimal/ts'
      replace="$search
COPY foundation/$package_path ./foundation/$package_path"
      replace_in_file "$file" "$search" "$replace" "runtime Docker source: $package_path"
    fi
  done
}

# patch_agent_guide_api_names corrects server-kit names in the scaffolded guides.
#
# AGENTS.md and README.md told agents to derive the tenant with
# auth.OrgIDFromContext. That function never existed; the real one is
# security.GetOrganizationIDFromContext. Agents copied the wrong name and met
# a compile error in every app. Text-only and reversible.
#
# @since 0.0.1
patch_agent_guide_api_names() {
  local file
  for file in "$target/AGENTS.md" "$target/README.md"; do
    replace_in_file "$file" '`auth.OrgIDFromContext(ctx)`' '`security.GetOrganizationIDFromContext(ctx)`' \
      "agent guide names the real tenant helper"
  done
}

# patch_docker_build_cache makes the Go image layers cacheable in CI.
#
# Three defects, all in the scaffolded Dockerfile:
#   1. go-deps never ran `go mod download`. Modules were fetched inside the
#      builder through a cache mount, and CI layer caches (type=gha) do not
#      export cache mounts. Every CI build fetched every module again.
#   2. The builder ran `COPY . .`, so a frontend or docs edit invalidated the
#      Go compile layer.
#   3. The frontend builder used node:22 while CI and versions.tsv use 24.
#
# Fixes 1 and 2 must land together or not at all. A builder FROM go-deps that
# still mounts /go/pkg/mod hides the downloaded layer. The group is applied to a
# scratch copy and kept only when every step matched; otherwise it warns.
#
# @since 0.0.1
patch_docker_build_cache() {
  local file="$target/Dockerfile"
  [[ -f "$file" ]] || return 0
  grep -Fq 'FROM go-base AS go-deps' "$file" || return 0

  if ! grep -Fq 'FROM go-deps AS builder' "$file"; then
    local work
    work="$(mktemp)"
    cp "$file" "$work"
    if perl -0pi -e '
      my $n = 0;
      $n += s{RUN --mount=type=cache,id=\$\{CACHE_NAMESPACE\}-gomod,target=/go/pkg/mod,sharing=locked \\\n    --mount=type=cache,id=\$\{CACHE_NAMESPACE\}-gobuild,target=/root/.cache/go-build,sharing=locked \\\n    set -eux; \\\n    go env GOMOD GOWORK GOPROXY; \\\n    find \. -path \x27\*/go\.mod\x27 -maxdepth 5 -print \| sort; \\\n    touch /tmp/deps-ready\n}{# The download is a layer, so CI layer caches keep it until a go.mod or go.sum\n# changes. A cache mount is not exported by type=gha.\nRUN go mod download\n};
      $n += s{^FROM go-base AS builder$}{FROM go-deps AS builder}m;
      $n += s{^COPY --from=go-deps /tmp/deps-ready /tmp/deps-ready\n\n?}{}m;
      $n += s{RUN --mount=type=cache,id=\$\{CACHE_NAMESPACE\}-gomod,target=/go/pkg/mod,sharing=locked \\\n    --mount=type=cache,id=\$\{CACHE_NAMESPACE\}-gobuild,}{RUN --mount=type=cache,id=\$\{CACHE_NAMESPACE\}-gobuild,};
      # A tree that a later stage copies out of the builder must stay in it,
      # for example COPY --from=builder /app/frontend/public.
      my $doc = $_;
      my @trees = grep { my $t = $_; $doc !~ /^\s*COPY --from=builder \/app\/\Q$t\E(\/|\s)/m } qw(frontend rust docs);
      my $exclude = join(" ", (map { "--exclude=$_" } @trees), "--exclude=**/node_modules", "--exclude=**/target");
      $n += s{^COPY \. \.$}{# Go inputs only: edits to excluded trees keep the Go layers cached.\nCOPY $exclude . .}m;
      $n += s{^# syntax=docker/dockerfile:1\.[0-9]+(?:-labs)?$}{# syntax=docker/dockerfile:1.10-labs}m;
      exit(1) unless $n == 6;
      # A builder that still mounts the module cache would hide the layer.
      exit(1) if /AS builder.*?--mount=type=cache,id=\$\{CACHE_NAMESPACE\}-gomod/s;
    ' "$work"; then
      cp "$work" "$file"
      log_patch "Docker Go modules download into a cacheable layer; builder copies Go inputs only: ${file#$target/}"
    else
      echo "[WARN] ${file#$target/} has a customised Go build stage; apply the go-deps download and COPY --exclude fix by hand (see templates/docker/Dockerfile)"
    fi
    rm -f "$work"
  fi

  if grep -Fq 'COPY --exclude=' "$file" && grep -Fqx '# syntax=docker/dockerfile:1.10' "$file"; then
    replace_in_file "$file" '# syntax=docker/dockerfile:1.10' '# syntax=docker/dockerfile:1.10-labs' \
      "Dockerfile enables labs syntax for COPY --exclude"
  fi

  replace_in_file "$file" 'FROM node:22-alpine AS frontend-builder' 'FROM node:24-alpine AS frontend-builder' \
    "Docker frontend builder uses Node 24"
}

# patch_tsconfig_base_dockerfile copies the shared tsconfig base into frontend builds.
#
# App and package tsconfigs extend foundation/tooling/tsconfig/{base,dom}.json.
# Dockerfiles copy foundation packages one by one, so tooling/ never reached
# the build context. tsc then failed with TS5083 and every frontend deploy broke.
# The COPY goes after the ui-minimal source line, which every frontend stage has.
#
# @since 0.0.1
patch_tsconfig_base_dockerfile() {
  grep -Fqs 'foundation/tooling/tsconfig/' "$target"/frontend/tsconfig*.json || return 0
  local file search replace
  search='COPY foundation/ui-minimal/ts ./foundation/ui-minimal/ts'
  replace="$search
COPY foundation/tooling/tsconfig ./foundation/tooling/tsconfig"
  for file in "$target/Dockerfile" "$target/frontend/Dockerfile"; do
    [[ -f "$file" ]] || continue
    grep -Fq 'COPY foundation/tooling/tsconfig ' "$file" && continue
    if grep -Fq "$search" "$file"; then
      replace_in_file "$file" "$search" "$replace" "Docker frontend build copies shared tsconfig base"
    elif grep -Eq '(npm run|yarn) build' "$file" && ! grep -Fq 'COPY foundation ./foundation' "$file"; then
      echo "[WARN] ${file#$target/} builds the frontend but has no ui-minimal COPY; add COPY foundation/tooling/tsconfig by hand"
    fi
  done
}

# @since 0.0.1
patch_openapi_dockerfile() {
  local file="$target/Dockerfile"
  [[ -f "$file" ]] || return 0

  if ! grep -Fq 'go run ./cmd/docgen > /tmp/openapi.json' "$file"; then
    local search='    --mount=type=cache,id=${CACHE_NAMESPACE}-gobuild,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED="${CGO_ENABLED:-0}" go build \'
    local replace='    --mount=type=cache,id=${CACHE_NAMESPACE}-gobuild,target=/root/.cache/go-build,sharing=locked \
    go run ./cmd/docgen > /tmp/openapi.json && \
    CGO_ENABLED="${CGO_ENABLED:-0}" go build \'
    replace_in_file "$file" "$search" "$replace" "Docker server image generates OpenAPI spec"
  fi

  if ! grep -Fq 'COPY --from=builder /tmp/openapi.json ./openapi.json' "$file"; then
    replace_in_file "$file" 'COPY --from=builder /bin/server ./server' 'COPY --from=builder /bin/server ./server
COPY --from=builder /tmp/openapi.json ./openapi.json' "Docker server image embeds OpenAPI spec"
  fi
}

# @since 0.0.1
patch_apidocs_server() {
  local file="$target/internal/server/server.go"
  [[ -f "$file" ]] || return 0

  if ! grep -Fq 'server-kit/go/apidocs' "$file"; then
    replace_in_file "$file" '	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/auth"' '	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/apidocs"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/auth"' "server imports Foundation API docs handler"
  fi

  if ! grep -Fq 'apiDocs  *apidocs.Handler' "$file"; then
    if grep -Fq '	routes   []registry.HTTPRoute' "$file"; then
      replace_in_file "$file" '	routes   []registry.HTTPRoute' '	routes   []registry.HTTPRoute
	apiDocs  *apidocs.Handler' "server stores API docs handler"
    elif grep -Fq '	rbac     *security.Authorizer' "$file"; then
      replace_in_file "$file" '	rbac     *security.Authorizer' '	rbac     *security.Authorizer
	apiDocs  *apidocs.Handler' "server stores API docs handler"
    else
      replace_in_file "$file" '	jwt      *auth.JWTManager' '	jwt      *auth.JWTManager
	apiDocs  *apidocs.Handler' "server stores API docs handler"
    fi
  fi

  if ! grep -Fq '"/openapi.json"' "$file"; then
    local before_public_paths
    before_public_paths="$(mktemp)"
    cp "$file" "$before_public_paths"
    perl -0pi -e 's/(publicPaths:\s*\[\]string\{\n(?:(?!\n\t\t\},).)*?\n\t\t\t"\/ws",)/$1\n\t\t\t"\/openapi.json",\n\t\t\t"\/docs",/s' "$file"
    if ! cmp -s "$before_public_paths" "$file"; then
      log_patch "server marks API docs public: ${file#$target/}"
    fi
    rm -f "$before_public_paths"
  fi

  if ! grep -Fq 'apidocs.New(apidocs.Options{})' "$file"; then
    if grep -Fq '		apiRateLimitEnabled:     true,' "$file"; then
      replace_in_file "$file" '		apiRateLimitEnabled:     true,' '		apiDocs:                 apidocs.New(apidocs.Options{}),
		apiRateLimitEnabled:     true,' "server initializes API docs handler"
    else
      replace_in_file "$file" '		apiRateLimitEnabled:  true,' '		apiDocs:              apidocs.New(apidocs.Options{}),
		apiRateLimitEnabled:  true,' "server initializes API docs handler"
    fi
  fi

  if ! grep -Fq 's.apiDocs.Register(mux)' "$file"; then
    if grep -Fq '	mux := http.NewServeMux()

	// Health endpoints' "$file"; then
      local search='	mux := http.NewServeMux()

	// Health endpoints'
      local replace='	mux := http.NewServeMux()

	if s.apiDocs != nil {
		s.apiDocs.Register(mux)
		if s.apiDocs.Loaded() {
			s.log.Info("api docs registered", "spec_path", s.apiDocs.SpecPath())
		} else if err := s.apiDocs.LoadError(); err != nil {
			s.log.Warn("openapi spec not found; api docs will return 404", "error", err)
		}
	}

	// Health endpoints'
      replace_in_file "$file" "$search" "$replace" "server registers public API docs endpoints"
    else
      local search='	mux := http.NewServeMux()'
      local replace='	mux := http.NewServeMux()
	if s.apiDocs != nil {
		s.apiDocs.Register(mux)
		if s.apiDocs.Loaded() {
			s.log.Info("api docs registered", "spec_path", s.apiDocs.SpecPath())
		} else if err := s.apiDocs.LoadError(); err != nil {
			s.log.Warn("openapi spec not found; api docs will return 404", "error", err)
		}
	}'
      replace_in_file "$file" "$search" "$replace" "server registers public API docs endpoints"
    fi
  fi
}

# @since 0.0.1
patch_docgen_pointer_helper() {
  local file="$target/cmd/docgen/main.go"
  [[ -f "$file" ]] || return 0

  replace_in_file "$file" 'schema.MinLength = intPtr(8)' 'schema.MinLength = new(8)' "docgen password min length pointer modernization"

  if grep -Fq 'func intPtr(v int) *int' "$file"; then
    local before
    before="$(mktemp)"
    cp "$file" "$before"
    perl -0pi -e 's/\nfunc intPtr\(v int\) \*int \{\n\treturn &v\n\}\n//g' "$file"
    if ! cmp -s "$before" "$file"; then
      log_patch "docgen removes obsolete int pointer helper: ${file#$target/}"
    fi
    rm -f "$before"
  fi
}

# @since 0.0.1
patch_docgen_named_schema_refs() {
  local file="$target/cmd/docgen/main.go"
  [[ -f "$file" ]] || return 0

  if ! grep -Fq 'ensureNamedSchema' "$file"; then
    local request_search='		if route.RequestSchema != "" && method != "get" && method != "delete" {
			op.RequestBody = &RequestBody{
				Required: true,
				Content: map[string]MediaType{
					"application/json": {
						Schema: Schema{Ref: "#/components/schemas/" + route.RequestSchema},
					},
				},
			}
		} else if route.RequestType != nil {'
    local request_replace='		if route.RequestType != nil {'
    replace_in_file "$file" "$request_search" "$request_replace" "docgen prefers typed request schemas"

    local request_tail_search='			}
		}

		successStatus := route.SuccessStatusCode'
    local request_tail_replace='			}
		} else if route.RequestSchema != "" && method != "get" && method != "delete" {
			requestSchemaName := generator.ensureNamedSchema(route.RequestSchema, "Request body for "+route.EventType)
			op.RequestBody = &RequestBody{
				Required: true,
				Content: map[string]MediaType{
					"application/json": {
						Schema: Schema{Ref: "#/components/schemas/" + requestSchemaName},
					},
				},
			}
		}

		successStatus := route.SuccessStatusCode'
    replace_in_file "$file" "$request_tail_search" "$request_tail_replace" "docgen registers string request schemas"

    local response_search='		if route.NoContentResponse {
			op.Responses[successCode] = Response{Description: successDescription}
		} else if route.ResponseSchema != "" {
			op.Responses[successCode] = Response{
				Description: successDescription,
				Content: map[string]MediaType{
					"application/json": {
						Schema: Schema{Ref: "#/components/schemas/" + route.ResponseSchema},
					},
				},
			}
		} else if route.ResponseType != nil {
			responseSchemaName := generator.generateSchema(route.ResponseType)'
    local response_replace='		if route.NoContentResponse {
			op.Responses[successCode] = Response{Description: successDescription}
		} else if route.ResponseType != nil {
			responseSchemaName := generator.generateSchema(route.ResponseType)'
    replace_in_file "$file" "$response_search" "$response_replace" "docgen prefers typed response schemas"

    local response_tail_search='			}
		} else {
			defaultSchemaRef := "#/components/schemas/StandardSuccessResponse"'
    local response_tail_replace='			}
		} else if route.ResponseSchema != "" {
			responseSchemaName := generator.ensureNamedSchema(route.ResponseSchema, "Successful response for "+route.EventType)
			op.Responses[successCode] = Response{
				Description: successDescription,
				Content: map[string]MediaType{
					"application/json": {
						Schema: Schema{Ref: "#/components/schemas/" + responseSchemaName},
					},
				},
			}
		} else {
			defaultSchemaRef := "#/components/schemas/StandardSuccessResponse"'
    replace_in_file "$file" "$response_tail_search" "$response_tail_replace" "docgen registers string response schemas"

    local schema_search='func (g *schemaGenerator) generateSchema(msg proto.Message) string {
	if msg == nil {
		return ""
	}
	return g.generateMessage(msg.ProtoReflect().Descriptor())
}
'
    local schema_replace='func (g *schemaGenerator) generateSchema(msg proto.Message) string {
	if msg == nil {
		return ""
	}
	return g.generateMessage(msg.ProtoReflect().Descriptor())
}

func (g *schemaGenerator) ensureNamedSchema(name, description string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if _, exists := g.schemas[name]; !exists {
		anySchema := Schema{}
		g.schemas[name] = Schema{
			Type:                 "object",
			Description:          strings.TrimSpace(description),
			AdditionalProperties: &anySchema,
		}
	}
	if _, exists := g.bySchemaName[name]; !exists {
		g.bySchemaName[name] = ""
	}
	return name
}
'
    replace_in_file "$file" "$schema_search" "$schema_replace" "docgen named schema fallback"
  fi
}

# @since 0.0.1
patch_docgen_route_catalog() {
  # Evolve the create-managed docgen command so existing projects gain the
  # `route-catalog` subcommand that emits route_catalog.json for the frontend
  # command registry generator. Idempotent: skips once the branch is present.
  local file="$target/cmd/docgen/main.go"
  [[ -f "$file" ]] || return 0
  if grep -Fq 'os.Args[1] == "route-catalog"' "$file"; then
    return 0
  fi
  # The subcommand needs httpapi and bootstrap; bail out if the file does not
  # match the known scaffold shape so we never corrupt a customized docgen.
  grep -Fq 'server-kit/go/registry"' "$file" || return 0
  grep -Fq '/internal/bootstrap"' "$file" || return 0
  # Anchor after cfg is built so the branch can reuse cfg.Routes — accessor
  # agnostic, independent of which route accessor the app's bootstrap exposes.
  grep -Fq $'\tspec := Generate(cfg)' "$file" || return 0

  local before
  before="$(mktemp)"
  cp "$file" "$before"

  if ! grep -Fq 'server-kit/go/httpapi"' "$file"; then
    PATCH_SEARCH=$'\t"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"' \
    PATCH_REPLACE=$'\t"github.com/nmxmxh/ovasabi_foundation/server-kit/go/httpapi"\n\t"github.com/nmxmxh/ovasabi_foundation/server-kit/go/registry"' \
      perl -0pi -e 's/\Q$ENV{PATCH_SEARCH}\E/$ENV{PATCH_REPLACE}/' "$file"
  fi

  PATCH_SEARCH=$'\tspec := Generate(cfg)' \
  PATCH_REPLACE=$'\t// `docgen route-catalog` emits the client route catalog JSON (consumed by\n\t// tooling/scripts/generate_frontend_commands.mjs) instead of the OpenAPI\n\t// spec. It reuses cfg.Routes so it stays correct regardless of which route\n\t// accessor the app'"'"'s bootstrap exposes.\n\tif len(os.Args) > 1 && os.Args[1] == "route-catalog" {\n\t\tdata, err := httpapi.MarshalRouteCatalog(cfg.Routes)\n\t\tif err != nil {\n\t\t\tfmt.Fprintf(os.Stderr, "Error encoding route catalog: %v\\n", err)\n\t\t\tos.Exit(1)\n\t\t}\n\t\tif _, err := os.Stdout.Write(data); err != nil {\n\t\t\tfmt.Fprintf(os.Stderr, "Error writing route catalog: %v\\n", err)\n\t\t\tos.Exit(1)\n\t\t}\n\t\treturn\n\t}\n\n\tspec := Generate(cfg)' \
    perl -0pi -e 's/\Q$ENV{PATCH_SEARCH}\E/$ENV{PATCH_REPLACE}/' "$file"

  if ! cmp -s "$before" "$file"; then
    log_patch "docgen route-catalog subcommand: ${file#$target/}"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_native_tauri_startup_expect() {
  local file="$target/native/src-tauri/src/lib.rs"
  [[ -f "$file" ]] || return 0

  local search='    tauri::Builder::default()
        .manage(NativeState::new())
        .invoke_handler(tauri::generate_handler![
            foundation_runtime_dispatch,
            foundation_runtime_capabilities,
            foundation_secure_store_get,
            foundation_secure_store_put,
            foundation_secure_store_delete
        ])
        .run(tauri::generate_context!())
        .expect("error while running Tauri application");'

  local replace='    let result = tauri::Builder::default()
        .manage(NativeState::new())
        .invoke_handler(tauri::generate_handler![
            foundation_runtime_dispatch,
            foundation_runtime_capabilities,
            foundation_secure_store_get,
            foundation_secure_store_put,
            foundation_secure_store_delete
        ])
        .run(tauri::generate_context!());

    if let Err(error) = result {
        eprintln!("tauri runtime failed: {error}");
    }'

  PATCH_SEARCH="$search" PATCH_REPLACE="$replace" replace_in_file "$file" "$search" "$replace" "native Tauri startup avoids expect"
}

# @since 0.0.1
patch_native_tauri_command_acl() {
  local build="$target/native/src-tauri/build.rs"
  local capability="$target/native/src-tauri/capabilities/main.json"
  local lib="$target/native/src-tauri/src/lib.rs"

  replace_in_file "$build" 'fn main() {
    tauri_build::build();
}' 'fn main() {
    tauri_build::try_build(
        tauri_build::Attributes::new().app_manifest(
            tauri_build::AppManifest::new().commands(&[
                "foundation_runtime_dispatch",
                "foundation_runtime_capabilities",
            ]),
        ),
    )
    .expect("failed to build the bounded Foundation Tauri command manifest");
}' "native Tauri command ACL manifest"

  replace_in_file "$capability" '"core:default"' '"allow-foundation-runtime-dispatch",
    "allow-foundation-runtime-capabilities"' "native Tauri least-privilege capability"

  replace_in_file "$lib" 'use ovasabi_runtime_native::{NativeRuntimeBridge, NativeSecureStore};' 'use ovasabi_runtime_native::NativeRuntimeBridge;' "native Tauri removes ephemeral store import"
  replace_in_file "$lib" '    secure_store: NativeSecureStore,
' '' "native Tauri removes ephemeral store state"
  replace_in_file "$lib" '            secure_store: NativeSecureStore::default(),
' '' "native Tauri removes ephemeral store initialization"

  local store_commands='#[tauri::command]
fn foundation_secure_store_get(
    key: String,
    state: State<'\''_, NativeState>,
) -> Result<Option<Vec<u8>>, String> {
    state.secure_store.get(&key).map_err(|error| error.to_string())
}

#[tauri::command]
fn foundation_secure_store_put(
    key: String,
    value: Vec<u8>,
    state: State<'\''_, NativeState>,
) -> Result<(), String> {
    state.secure_store.put(&key, &value).map_err(|error| error.to_string())
}

#[tauri::command]
fn foundation_secure_store_delete(
    key: String,
    state: State<'\''_, NativeState>,
) -> Result<bool, String> {
    state.secure_store.delete(&key).map_err(|error| error.to_string())
}

'
  replace_in_file "$lib" "$store_commands" '' "native Tauri removes unbacked secure-store commands"
  replace_in_file "$lib" '            foundation_runtime_capabilities,
            foundation_secure_store_get,
            foundation_secure_store_put,
            foundation_secure_store_delete' '            foundation_runtime_capabilities' "native Tauri narrows invoke handler"
}

# @since 0.0.1
patch_dockerfile_build_bounds() {
  local file="$target/Dockerfile"
  [[ -f "$file" ]] || return 0

  # Compose builds the service and frontend images in parallel and BuildKit
  # fans out independent stages, so Go, Rust, and Vite compilers can run at
  # once on a deployment host next to the running instance. Unbounded, that
  # OOM-kills deploys on small hosts (observed: 8 GB host, zero swap, kernel
  # killed a build mid-Vite while cargo held the real memory). The template
  # now ships bounded by default; this patch delivers the same bounds to
  # Dockerfiles seeded before the change. Each stage is patched only when its
  # canonical marker exists and its bound is absent, so customized files are
  # left alone and re-runs are no-ops.

  if grep -Fq 'ARG CGO_ENABLED=0' "$file" && ! grep -Fq 'GO_BUILD_PARALLELISM' "$file"; then
    PATCH_INSERT=$'\n# Bound compile fan-out so concurrent image builds cannot OOM the host.\nARG GO_BUILD_PARALLELISM=2\nENV GOFLAGS="-p=${GO_BUILD_PARALLELISM}"' \
      perl -0pi -e 's/(ARG CGO_ENABLED=0\n)/$1$ENV{PATCH_INSERT}\n/' "$file"
    log_patch "dockerfile-build-bounds-go"
  fi

  if grep -Eq 'FROM node:[^ ]+ AS frontend-builder' "$file" && ! grep -Fq 'NODE_HEAP_MB' "$file"; then
    PATCH_INSERT=$'# Bound the Vite/TypeScript heap for hosts that build next to a live instance.\nARG NODE_HEAP_MB=1536\nENV NODE_OPTIONS="--max-old-space-size=${NODE_HEAP_MB}"' \
      perl -0pi -e 's/(FROM node:[^ ]+ AS frontend-builder\n\nARG CACHE_NAMESPACE\n)/$1$ENV{PATCH_INSERT}\n/' "$file"
    log_patch "dockerfile-build-bounds-node"
  fi

  if grep -Eq 'FROM rust:[^ ]+ AS rust-builder' "$file" && ! grep -Fq 'CARGO_BUILD_JOBS' "$file"; then
    PATCH_INSERT=$'# Bound cargo parallelism: an unbounded release build of a multi-crate\n# workspace is the largest single memory consumer in the build graph.\nARG CARGO_BUILD_JOBS=2\nENV CARGO_BUILD_JOBS=${CARGO_BUILD_JOBS}' \
      perl -0pi -e 's/(FROM rust:[^ ]+ AS rust-builder\n)/$1\n$ENV{PATCH_INSERT}\n/' "$file"
    log_patch "dockerfile-build-bounds-rust"
  fi
}

# @since 0.0.1
patch_gitignore_root_bin() {
  local file="$target/.gitignore"
  [[ -f "$file" ]] || return 0

  if grep -Fq '# Binaries' "$file" && grep -Fq $'# Binaries\nbin/' "$file"; then
    PATCH_SEARCH='# Binaries
bin/'
    PATCH_REPLACE='# Binaries
/bin/'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Gitignore scopes binary output to root /bin/"
  fi
}

# @since 0.0.1
patch_makefile_docker_redeploy() {
  local file="$target/Makefile"
  [[ -f "$file" ]] || return 0

  if ! grep -Fq 'docker-redeploy:' "$file"; then
    if grep -Fq 'docker-up:' "$file"; then
      PATCH_SEARCH='docker-up:
	@if [ -f docker-compose.yml ]; then $(DOCKER_COMPOSE) up -d; fi'
      PATCH_REPLACE='docker-up:
	@if [ -f docker-compose.dev.yml ]; then \
		$(DOCKER_COMPOSE) -f docker-compose.yml -f docker-compose.dev.yml up -d; \
	elif [ -f docker-compose.yml ]; then \
		$(DOCKER_COMPOSE) up -d; \
	fi

docker-redeploy:
	@if [ -f docker-compose.yml ]; then $(DOCKER_COMPOSE) -f docker-compose.yml -f docker-compose.dev.yml up -d --no-deps --force-recreate $(or $(SERVICE),server); fi'
      replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Makefile adds docker-redeploy target"
    fi
  fi
}

# @since 0.0.1
#
# The projection read path decides authorization by wire scope, so a project
# that never declares an audience policy broadcasts every record of a scope to
# every subscriber in its organization. Documentation cannot reach app code, so
# the check ships as a lint target. The root Makefile is force-managed but only
# overwritten with --force, so an ordinary update would never deliver the
# target; this patch adds it in place instead of rewriting a file that carries
# project-owned settings.
# @since 0.0.1
patch_makefile_projection_audience() {
  local file="$target/Makefile"
  [[ -f "$file" ]] || return 0

  if ! grep -Fq 'check-projection-audience:' "$file"; then
    if grep -Fq 'check-contract-drift:' "$file"; then
      PATCH_SEARCH='check-contract-drift:
	@zsh ./scripts/checks/contract_drift_check.sh .'
      PATCH_REPLACE='check-contract-drift:
	@zsh ./scripts/checks/contract_drift_check.sh .

check-projection-audience:
	@zsh ./scripts/checks/projection_audience_check.sh .'
      replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Makefile adds check-projection-audience target"
    fi
  fi

  # Register it in the lint sweep as well, or the target exists and nothing
  # runs it.
  if ! grep -Fq 'check-contract-drift check-projection-audience' "$file"; then
    if grep -Fq 'check-contract-drift check-server-kit-module-contract' "$file"; then
      PATCH_SEARCH='check-contract-drift check-server-kit-module-contract'
      PATCH_REPLACE='check-contract-drift check-projection-audience check-server-kit-module-contract'
      replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Makefile runs check-projection-audience in lint-foundation"
    fi
  fi
}

# The reuse catalog lets agents search app and Foundation exports before they
# write new code. The Makefile is force-managed, so this patch adds the targets
# in place and keeps project-owned lines.
# @since 0.0.1
patch_makefile_reuse_catalog() {
  local file="$target/Makefile"
  [[ -f "$file" ]] || return 0

  if ! grep -Fq 'check-reuse-catalog:' "$file"; then
    PATCH_SEARCH='check-project-scaffold:
	@zsh ./scripts/checks/project_scaffold_check.sh .'
    PATCH_REPLACE='check-project-scaffold:
	@zsh ./scripts/checks/project_scaffold_check.sh .

# Reuse catalog: search app and Foundation exports before you write new code.
REUSE_CATALOG := scripts/checks/reuse_catalog.mjs

reuse-catalog:
	@node --no-warnings $(REUSE_CATALOG) app-build

check-reuse-catalog:
	@if [ -f $(REUSE_CATALOG) ] && [ -f foundation/tooling/naming_lexicon.tsv ]; then \
		node --no-warnings $(REUSE_CATALOG) app-check; \
	else \
		echo "reuse catalog tooling not vendored yet; run make foundation-update"; \
	fi

reuse-tighten:
	@node --no-warnings $(REUSE_CATALOG) app-tighten

reuse-query:
	@node --no-warnings $(REUSE_CATALOG) query $(Q)'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Makefile adds reuse catalog targets"
  fi

  # Register the check in the lint sweep, or the target exists and nothing runs it.
  if ! grep -Eq '^FOUNDATION_LINT_CHECKS :=.*check-reuse-catalog' "$file"; then
    PATCH_SEARCH='check-project-scaffold check-frontend-surface-practices'
    PATCH_REPLACE='check-project-scaffold check-frontend-surface-practices check-reuse-catalog'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Makefile runs check-reuse-catalog in lint-foundation"
  fi
}

# @since 0.0.1
patch_makefile_local_include() {
  local file="$target/Makefile"
  [[ -f "$file" ]] || return 0

  # The root Makefile is foundation-owned and force-overwritten on update, which
  # wipes any app-specific targets (e.g. fusion-binding, airplane) an app added
  # to it. Foundation now sources a project-owned Makefile.local that it never
  # overwrites; wire the include into existing apps and seed the file so app
  # targets have a durable home. Idempotent: guarded on the include line, and
  # only touches the canonical scaffold shape (the .env include block).
  local fresh_block='# Project-owned targets and variable overrides. Foundation force-overwrites this
# Makefile on update, so anything app-specific (e.g. a `fusion-binding` or
# `airplane` target) MUST live in Makefile.local, which foundation creates once
# and never overwrites. The leading '"'"'-'"'"' keeps make quiet when it is absent. The
# include is read before the `.DEFAULT_GOAL` assignment further down, so a target
# defined in Makefile.local cannot become the default goal.
-include Makefile.local'

  # Self-heal apps patched by an earlier revision that injected a dead
  # `.DEFAULT_GOAL := all` above the include: the root Makefile already pins
  # `.DEFAULT_GOAL := help` after this include, so that line was redundant and
  # its comment wrong. Guarded on the distinctive `:= all` string so it never
  # fires on an already-corrected app (whose only .DEFAULT_GOAL is `:= help`).
  if grep -Fq -- '.DEFAULT_GOAL := all' "$file"; then
    local stale_tail='# and never overwrites. The leading '"'"'-'"'"' keeps make quiet when it is absent.
# .DEFAULT_GOAL is pinned so a target defined in Makefile.local cannot displace
# `all` as the default goal, even though the include is read before `all:`.
.DEFAULT_GOAL := all'
    local fresh_tail='# and never overwrites. The leading '"'"'-'"'"' keeps make quiet when it is absent. The
# include is read before the `.DEFAULT_GOAL` assignment further down, so a target
# defined in Makefile.local cannot become the default goal.'
    replace_in_file "$file" "$stale_tail" "$fresh_tail" "Makefile corrects Makefile.local default-goal note"
  fi

  if ! grep -Fq -- '-include Makefile.local' "$file"; then
    PATCH_SEARCH='ifneq (,$(wildcard .env))
include .env
export
endif'
    PATCH_REPLACE='ifneq (,$(wildcard .env))
include .env
export
endif

'"$fresh_block"
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Makefile sources project-owned Makefile.local"
  fi

  # Seed Makefile.local if the app does not have one yet (create-mode file).
  local local_file="$target/Makefile.local"
  if [[ ! -f "$local_file" ]]; then
    cat > "$local_file" <<'MKEOF'
# Makefile.local — project-owned Make targets and overrides.
#
# This file is yours. Foundation creates it once and NEVER overwrites it, so
# anything app-specific belongs here and survives every `make foundation-update`.
# The root Makefile is foundation-owned and is replaced wholesale on update — do
# not add project targets there, they will be lost.
#
# Everything defined in the root Makefile is in scope here: variables such as
# $(DOCKER_COMPOSE), $(PROJECT_NAME) and $(GO_MODULE), and targets such as
# `docker-redeploy`. Declare your targets in .PHONY (it is additive) and, if you
# want them in `make help`, echo them from your own `help-local` target.
#
# Example (delete or replace):
#
# .PHONY: fusion-binding airplane
#
# fusion-binding: ## Regenerate this app's fusion bindings
# 	@echo "building fusion bindings..."
#
# airplane: ## Run the airplane workflow for this app
# 	@echo "running airplane..."
MKEOF
    log_patch "seeded project-owned Makefile.local: ${local_file#$target/}"
  fi
}

# @since 0.0.1
patch_go_mod_runtime_sdk() {
  local file="$target/go.mod"
  [[ -f "$file" ]] || return 0
  [[ -d "$target/foundation/runtime-sdk/go" ]] || return 0

  if ! grep -Fq '=> ./foundation/runtime-sdk/go' "$file"; then
    if grep -Fq 'replace github.com/nmxmxh/ovasabi_foundation/server-kit/go => ./foundation/server-kit/go' "$file"; then
      PATCH_SEARCH='replace github.com/nmxmxh/ovasabi_foundation/server-kit/go => ./foundation/server-kit/go'
      PATCH_REPLACE='replace github.com/nmxmxh/ovasabi_foundation/runtime-sdk/go => ./foundation/runtime-sdk/go

replace github.com/nmxmxh/ovasabi_foundation/server-kit/go => ./foundation/server-kit/go'
      replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Go module replace directive: runtime-sdk"
    fi
  fi
  # Do not force a require entry for runtime-sdk/go here. go mod tidy removes
  # unused requires on apps that do not import runtime-sdk/go, which would make
  # every subsequent update re-add the line and break idempotence.
}

# @since 0.0.1
patch_go_dependency_manifests() {
  local file="$target/Dockerfile"
  [[ -f "$file" ]] || return 0

  if grep -Fq 'go mod download && touch /tmp/deps-ready' "$file"; then
    PATCH_SEARCH='go mod download && touch /tmp/deps-ready'
    PATCH_REPLACE='set -eux; \
    go env GOMOD GOWORK GOPROXY; \
    find . -path '\''*/go.mod'\'' -maxdepth 5 -print | sort; \
    touch /tmp/deps-ready'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Docker Go dependency diagnostics"
  fi

  if grep -Fq '    go mod download; \' "$file"; then
    PATCH_SEARCH='    go mod download; \
'
    PATCH_REPLACE=''
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Docker Go dependency predownload gate"
  fi

  if grep -Fq '=> ./foundation/runtime-sdk/go' "$target/go.mod" && ! grep -Fq 'COPY foundation/runtime-sdk/go/go.mod ./foundation/runtime-sdk/go/' "$file"; then
    PATCH_SEARCH='COPY foundation/config-contracts/go/go.mod ./foundation/config-contracts/go/'
    PATCH_REPLACE='COPY foundation/config-contracts/go/go.mod ./foundation/config-contracts/go/
COPY foundation/runtime-sdk/go/go.mod ./foundation/runtime-sdk/go/
COPY foundation/runtime-sdk/go/go.sum ./foundation/runtime-sdk/go/'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Docker Go dependency manifest: runtime-sdk"
  fi

  if [[ -f "$target/api/protos/go.mod" ]] && grep -Fq '=> ./api/protos' "$target/go.mod" && ! grep -Fq 'COPY api/protos/go.mod ./api/protos/' "$file"; then
    PATCH_SEARCH='COPY go.sum ./'
    PATCH_REPLACE='COPY go.sum ./
COPY api/protos/go.mod ./api/protos/'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Docker Go dependency manifest: api/protos"
  fi
}

# @since 0.0.1
patch_server_binary_path() {
  local file="$target/Dockerfile"
  [[ -f "$file" ]] || return 0

  PATCH_SEARCH='ARG PROJECT_NAME=server
' PATCH_REPLACE='' replace_in_file "$file" 'ARG PROJECT_NAME=server
' '' "Docker server binary fixed output"
  PATCH_SEARCH='CGO_ENABLED=${CGO_ENABLED} go build' PATCH_REPLACE='CGO_ENABLED="${CGO_ENABLED:-0}" go build' replace_in_file "$file" 'CGO_ENABLED=${CGO_ENABLED} go build' 'CGO_ENABLED="${CGO_ENABLED:-0}" go build' "Docker server CGO default"
  PATCH_SEARCH='-ldflags="-s -w -X main.Version=${VERSION}"' PATCH_REPLACE='-ldflags="-s -w -X main.Version=${VERSION:-dev}"' replace_in_file "$file" '-ldflags="-s -w -X main.Version=${VERSION}"' '-ldflags="-s -w -X main.Version=${VERSION:-dev}"' "Docker server version default"
  PATCH_SEARCH='-o /bin/${PROJECT_NAME} ./cmd/server' PATCH_REPLACE='-o /bin/server ./cmd/server' replace_in_file "$file" '-o /bin/${PROJECT_NAME} ./cmd/server' '-o /bin/server ./cmd/server' "Docker server binary fixed output"
  PATCH_SEARCH='COPY --from=builder /bin/${PROJECT_NAME} ./server' PATCH_REPLACE='COPY --from=builder /bin/server ./server' replace_in_file "$file" 'COPY --from=builder /bin/${PROJECT_NAME} ./server' 'COPY --from=builder /bin/server ./server' "Docker server binary fixed copy"
}

# @since 0.0.1
patch_websocket_runtime_backpressure() {
  local file="$target/internal/server/websocket.go"
  [[ -f "$file" ]] || return 0

  local field_search='	cancel   context.CancelFunc

	mu            sync.RWMutex'
  local field_replace='	cancel   context.CancelFunc
	reserved bool

	mu            sync.RWMutex'
  PATCH_SEARCH="$field_search" PATCH_REPLACE="$field_replace" replace_in_file "$file" "$field_search" "$field_replace" "WebSocket reserved slot field"

  local pre_upgrade_search='	current := int(s.ws.connectionCnt.Load())
	if current >= s.wsMaxConnections {
		domainerr.WriteHTTP(w, domainerr.Unavailable("ws_capacity_reached", "websocket capacity reached"), domainerr.ResponseOptions{
			Status: http.StatusServiceUnavailable,
		})
		return
	}'
  local pre_upgrade_replace='	if !s.reserveWSConnectionSlot() {
		domainerr.WriteHTTP(w, domainerr.Unavailable("ws_capacity_reached", "websocket capacity reached"), domainerr.ResponseOptions{
			Status: http.StatusServiceUnavailable,
		})
		return
	}'
  PATCH_SEARCH="$pre_upgrade_search" PATCH_REPLACE="$pre_upgrade_replace" replace_in_file "$file" "$pre_upgrade_search" "$pre_upgrade_replace" "WebSocket capacity reserves before upgrade"

  local upgrade_search='	conn, err := s.ws.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.log.Error("websocket upgrade failed", "error", err.Error())
		return
	}'
  local upgrade_replace='	conn, err := s.ws.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.releaseWSConnectionSlot()
		s.log.Error("websocket upgrade failed", "error", err.Error())
		return
	}'
  PATCH_SEARCH="$upgrade_search" PATCH_REPLACE="$upgrade_replace" replace_in_file "$file" "$upgrade_search" "$upgrade_replace" "WebSocket releases slot on failed upgrade"

  local literal
  literal='reserved:  true'
  if ! grep -Fq "$literal" "$file"; then
    local construct_search='		cancel:    cancel,
		createdAt: time.Now().UTC(),'
    local construct_replace='		cancel:    cancel,
		reserved:  true,
		createdAt: time.Now().UTC(),'
    PATCH_SEARCH="$construct_search" PATCH_REPLACE="$construct_replace" replace_in_file "$file" "$construct_search" "$construct_replace" "WebSocket connection marks reserved slot"
  fi

  local rejection_search='	if !s.registerWSConnection(ctx, wsConn) {
		cancel()
		if err := conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "websocket capacity reached"),
			time.Now().Add(5*time.Second),
		); err != nil {
			s.log.Warn("failed to send rejected websocket close frame", "connection_id", connectionID, "error", err)
		}
		if err := conn.Close(); err != nil {
			s.log.Warn("failed to close rejected websocket", "error", err)
		}
		return
	}'

  local rejection_replace='	if !s.registerWSConnection(ctx, wsConn) {
		s.releaseWSConnectionSlot()
		cancel()
		if err := conn.Close(); err != nil {
			s.log.Warn("failed to close rejected websocket", "error", err)
		}
		return
	}'

  PATCH_SEARCH="$rejection_search" PATCH_REPLACE="$rejection_replace" replace_in_file "$file" "$rejection_search" "$rejection_replace" "WebSocket avoids post-upgrade capacity close"

  if ! grep -Fq 'func (s *Server) reserveWSConnectionSlot() bool' "$file"; then
    local register_marker='func (s *Server) registerWSConnection(ctx context.Context, conn *wsConnection) bool {'
    local reserve_functions='func (s *Server) reserveWSConnectionSlot() bool {
	if s == nil || s.ws == nil {
		return false
	}
	next := s.ws.connectionCnt.Add(1)
	if int(next) > s.wsMaxConnections {
		s.ws.connectionCnt.Add(-1)
		if s.ws.metrics != nil {
			s.ws.metrics.RecordConnectionRejected()
		}
		return false
	}
	return true
}

func (s *Server) releaseWSConnectionSlot() {
	if s != nil && s.ws != nil {
		s.ws.connectionCnt.Add(-1)
	}
}

func (s *Server) registerWSConnection(ctx context.Context, conn *wsConnection) bool {'
    PATCH_SEARCH="$register_marker" PATCH_REPLACE="$reserve_functions" replace_in_file "$file" "$register_marker" "$reserve_functions" "WebSocket capacity reservation helpers"
  fi

  local register_search='	next := s.ws.connectionCnt.Add(1)
	if int(next) > s.wsMaxConnections {
		s.ws.connectionCnt.Add(-1)
		if s.ws.metrics != nil {
			s.ws.metrics.RecordConnectionRejected()
		}
		return false
	}
	s.ws.connections.Store(conn.id, conn)'
  local register_replace='	if !conn.reserved {
		next := s.ws.connectionCnt.Add(1)
		if int(next) > s.wsMaxConnections {
			s.ws.connectionCnt.Add(-1)
			if s.ws.metrics != nil {
				s.ws.metrics.RecordConnectionRejected()
			}
			return false
		}
	}
	s.ws.connections.Store(conn.id, conn)'
  PATCH_SEARCH="$register_search" PATCH_REPLACE="$register_replace" replace_in_file "$file" "$register_search" "$register_replace" "WebSocket registration honors reserved slots"

  local enqueue_search='	default:
		return errors.New("websocket outbound queue full")'

  local enqueue_replace='	default:
		if s.ws != nil && s.ws.metrics != nil {
			s.ws.metrics.RecordMessageFailed()
		}
		return errors.New("websocket outbound queue full")'

  PATCH_SEARCH="$enqueue_search" PATCH_REPLACE="$enqueue_replace" replace_in_file "$file" "$enqueue_search" "$enqueue_replace" "WebSocket backpressure metric"
}

# @since 0.0.1
patch_typed_server_runtime() {
  local server_file="$target/internal/server/server.go"
  if [[ -f "$server_file" ]]; then
    if ! grep -Fq 'server-kit/go/extension' "$server_file"; then
      PATCH_SEARCH='	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
'
      PATCH_REPLACE='	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
'
      replace_in_file "$server_file" "$PATCH_SEARCH" "$PATCH_REPLACE" "typed server runtime import"
    fi

    replace_in_file "$server_file" 'md := metadata.FromMap(req.Metadata)' 'md := metadata.FromObject(req.Metadata)' "typed server request metadata"
    replace_in_file "$server_file" 'req.Payload = map[string]any{}' 'req.Payload = extension.Object{}' "typed server empty payload"
    replace_in_file "$server_file" 'Metadata:        md.ToMap(),' 'Metadata:        md.ToObject(),' "typed server envelope metadata"
    replace_in_file "$server_file" 'Metadata:         md.ToMap(),' 'Metadata:         md.ToObject(),' "typed server dispatch metadata"
  fi

  local ws_file="$target/internal/server/websocket.go"
  if [[ -f "$ws_file" ]]; then
    if ! grep -Fq 'server-kit/go/extension' "$ws_file"; then
      PATCH_SEARCH='	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
'
      PATCH_REPLACE='	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/events"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/extension"
'
      replace_in_file "$ws_file" "$PATCH_SEARCH" "$PATCH_REPLACE" "typed websocket runtime import"
    fi

    local ack_payload_search='		EventType: "identity:connection_open:v1:ack",
		Payload: map[string]any{
			"connection_id": conn.id,
			"state":         "guest",
		},'
    local ack_payload_replace='		EventType: "identity:connection_open:v1:ack",
		Payload: extension.Object{
			"connection_id": extension.String(conn.id),
			"state":         extension.String("guest"),
		},'
    replace_in_file "$ws_file" "$ack_payload_search" "$ack_payload_replace" "typed websocket ack payload"

    replace_in_file "$ws_file" 'md := metadata.FromMap(env.Metadata)' 'md := metadata.FromObject(env.Metadata)' "typed websocket request metadata"
    replace_in_file "$ws_file" 'md := metadata.FromMap(envelope.Metadata)' 'md := metadata.FromObject(envelope.Metadata)' "typed websocket forwarded metadata"
    replace_in_file "$ws_file" 'Metadata:         md.ToMap(),' 'Metadata:         md.ToObject(),' "typed websocket dispatch metadata"
    replace_in_file "$ws_file" 'req.Payload = map[string]any{}' 'req.Payload = extension.Object{}' "typed websocket empty payload"

    local subscribe_pattern_search='func (s *Server) handleWSSubscribe(conn *wsConnection, env events.Envelope) {
	pattern, ok := env.Payload["pattern"].(string)
	if !ok {
		pattern = ""
	}
	pattern = strings.TrimSpace(pattern)'
    local subscribe_pattern_replace='func (s *Server) handleWSSubscribe(conn *wsConnection, env events.Envelope) {
	pattern, _ := env.Payload.GetString("pattern")
	pattern = strings.TrimSpace(pattern)'
    replace_in_file "$ws_file" "$subscribe_pattern_search" "$subscribe_pattern_replace" "typed websocket subscribe payload"

    local unsubscribe_pattern_search='func (s *Server) handleWSUnsubscribe(conn *wsConnection, env events.Envelope) {
	pattern, ok := env.Payload["pattern"].(string)
	if !ok {
		pattern = ""
	}
	pattern = strings.TrimSpace(pattern)'
    local unsubscribe_pattern_replace='func (s *Server) handleWSUnsubscribe(conn *wsConnection, env events.Envelope) {
	pattern, _ := env.Payload.GetString("pattern")
	pattern = strings.TrimSpace(pattern)'
    replace_in_file "$ws_file" "$unsubscribe_pattern_search" "$unsubscribe_pattern_replace" "typed websocket unsubscribe payload"

    replace_in_file "$ws_file" 'Payload:       map[string]any{"pattern": pattern},' 'Payload:       extension.Object{"pattern": extension.String(pattern)},' "typed websocket subscription ack payload"

    local auth_signature_search='func (s *Server) maybeUpgradeConnectionAuth(ctx context.Context, conn *wsConnection, eventType string, payload map[string]any) {'
    local auth_signature_replace='func (s *Server) maybeUpgradeConnectionAuth(ctx context.Context, conn *wsConnection, eventType string, payload extension.Object) {'
    replace_in_file "$ws_file" "$auth_signature_search" "$auth_signature_replace" "typed websocket auth payload signature"

    local auth_body_search='	userID, ok := payload["user_id"].(string)
	if !ok {
		userID = ""
	}
	orgID, ok := payload["organization_id"].(string)
	if !ok {
		orgID = ""
	}
	roleID, ok := payload["role_id"].(string)
	if !ok {
		roleID = ""
	}
	rawCaps, ok := payload["capabilities"].([]any)
	if !ok {
		rawCaps = nil
	}
	caps := make([]string, 0, len(rawCaps))
	for _, capability := range rawCaps {
		if text, ok := capability.(string); ok && strings.TrimSpace(text) != "" {
			caps = append(caps, strings.TrimSpace(text))
		}
	}'
    local auth_body_replace='	userID, _ := payload.GetString("user_id")
	orgID, _ := payload.GetString("organization_id")
	roleID, _ := payload.GetString("role_id")
	rawCaps := []extension.Value{}
	if value, ok := payload["capabilities"]; ok {
		rawCaps, _ = value.ListValue()
	}
	caps := make([]string, 0, len(rawCaps))
	for _, capability := range rawCaps {
		if text, ok := capability.StringValue(); ok && strings.TrimSpace(text) != "" {
			caps = append(caps, strings.TrimSpace(text))
		}
	}'
    replace_in_file "$ws_file" "$auth_body_search" "$auth_body_replace" "typed websocket auth payload fields"

    replace_in_file "$ws_file" 'Payload:       payload,' 'Payload:       objectFromJSONValue(payload),' "typed websocket error payload"

    if ! grep -Fq 'func objectFromJSONValue(value any) extension.Object' "$ws_file"; then
      local helper_marker='func (s *Server) ensureEventSubscription() {'
      local helper='func objectFromJSONValue(value any) extension.Object {
	raw, err := json.Marshal(value)
	if err != nil {
		return extension.Object{}
	}
	payload, err := extension.ObjectFromJSON(raw)
	if err != nil {
		return extension.Object{}
	}
	return payload
}

func (s *Server) ensureEventSubscription() {'
      replace_in_file "$ws_file" "$helper_marker" "$helper" "typed websocket JSON payload helper"
    fi

    local meta_env_search='func metadataForWSEnvelope(conn *wsConnection, env events.Envelope) map[string]any {
	md := metadata.FromMap(env.Metadata)
	enrichWSMetadata(conn, &md)
	return md.ToMap()
}'
    local meta_env_replace='func metadataForWSEnvelope(conn *wsConnection, env events.Envelope) extension.Object {
	md := metadata.FromObject(env.Metadata)
	enrichWSMetadata(conn, &md)
	return md.ToObject()
}'
    replace_in_file "$ws_file" "$meta_env_search" "$meta_env_replace" "typed websocket envelope metadata helper"
    replace_in_file "$ws_file" 'func metadataForWSEnvelope(conn *wsConnection, env events.Envelope) map[string]any {' 'func metadataForWSEnvelope(conn *wsConnection, env events.Envelope) extension.Object {' "typed websocket envelope metadata helper return"
    replace_in_file "$ws_file" 'return md.ToMap()' 'return md.ToObject()' "typed websocket metadata object return"

    local meta_conn_search='func metadataForWSConnection(conn *wsConnection) map[string]any {
	md := metadata.New()
	enrichWSMetadata(conn, &md)
	return md.ToMap()
}'
    local meta_conn_replace='func metadataForWSConnection(conn *wsConnection) extension.Object {
	md := metadata.New()
	enrichWSMetadata(conn, &md)
	return md.ToObject()
}'
    replace_in_file "$ws_file" "$meta_conn_search" "$meta_conn_replace" "typed websocket connection metadata helper"

    local response_meta_search='func buildWSDispatchResponseEnvelope(request events.Envelope, md metadata.EnvelopeMetadata, result registry.DispatchResult) events.Envelope {
	meta := md.ToMap()
	meta["status"] = http.StatusOK'
    local response_meta_replace='func buildWSDispatchResponseEnvelope(request events.Envelope, md metadata.EnvelopeMetadata, result registry.DispatchResult) events.Envelope {
	meta := md.ToObject()
	meta["status"] = extension.Int(int64(http.StatusOK))'
    replace_in_file "$ws_file" "$response_meta_search" "$response_meta_replace" "typed websocket response metadata"

    local error_builder_search='func buildWSDispatchErrorEnvelope(request events.Envelope, md metadata.EnvelopeMetadata, err error) (events.Envelope, error) {
	payload := map[string]any{}
	body := domainerr.Body(err, domainerr.ResponseOptions{
		CorrelationID: request.CorrelationID,
		EventType:     request.EventType,
	})
	raw, marshalErr := json.Marshal(body)
	if marshalErr != nil {
		return events.Envelope{}, marshalErr
	}
	if decodeErr := json.Unmarshal(raw, &payload); decodeErr != nil {
		return events.Envelope{}, decodeErr
	}
	meta := md.ToMap()
	meta["status"] = domainerr.HTTPStatus(err)'
    local error_builder_replace='func buildWSDispatchErrorEnvelope(request events.Envelope, md metadata.EnvelopeMetadata, err error) (events.Envelope, error) {
	body := domainerr.Body(err, domainerr.ResponseOptions{
		CorrelationID: request.CorrelationID,
		EventType:     request.EventType,
	})
	raw, marshalErr := json.Marshal(body)
	if marshalErr != nil {
		return events.Envelope{}, marshalErr
	}
	payload, decodeErr := extension.ObjectFromJSON(raw)
	if decodeErr != nil {
		return events.Envelope{}, decodeErr
	}
	meta := md.ToObject()
	meta["status"] = extension.Int(int64(domainerr.HTTPStatus(err)))'
    replace_in_file "$ws_file" "$error_builder_search" "$error_builder_replace" "typed websocket error envelope"
  fi
}

# @since 0.0.1
patch_foundation_event_log_trigger_function() {
  local migration
  while IFS= read -r migration; do
    if grep -Fq "CREATE OR REPLACE FUNCTION update_updated_at_column" "$migration"; then
      continue
    fi
    if ! grep -Fq "update_foundation_event_log_updated_at" "$migration"; then
      continue
    fi
    if ! grep -Fq "EXECUTE FUNCTION update_updated_at_column()" "$migration"; then
      continue
    fi

    perl -0pi -e 's/-- Foundation durable event log/CREATE OR REPLACE FUNCTION update_updated_at_column()\nRETURNS TRIGGER AS \$\$\nBEGIN\n    NEW.updated_at = NOW();\n    RETURN NEW;\nEND;\n\$\$ LANGUAGE plpgsql;\n\n-- Foundation durable event log/' "$migration"
    log_patch "Foundation event log trigger function: ${migration#$target/}"
  done < <(find "$target/migrations" -maxdepth 1 -type f -name '*.up.sql' 2>/dev/null | sort)
}

# @since 0.0.1
patch_foundation_event_log_publish_claim_schema() {
  local migration

  while IFS= read -r migration; do
    if ! grep -Fq "CREATE TABLE IF NOT EXISTS foundation_event_log" "$migration"; then
      continue
    fi
    if grep -Fq "publish_claim_expires_at" "$migration"; then
      continue
    fi

    PATCH_SEARCH='    last_publish_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),'
    PATCH_REPLACE='    last_publish_error TEXT,
    publish_claim_token TEXT,
    publish_claimed_at TIMESTAMPTZ,
    publish_claim_expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),'
    replace_in_file "$migration" "$PATCH_SEARCH" "$PATCH_REPLACE" "Foundation event log publish claim columns"

    PATCH_SEARCH='CREATE INDEX IF NOT EXISTS idx_foundation_event_log_pending
    ON foundation_event_log (id)
    WHERE published_at IS NULL;'
    PATCH_REPLACE='CREATE INDEX IF NOT EXISTS idx_foundation_event_log_pending
    ON foundation_event_log (id)
    WHERE published_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_foundation_event_log_claim
    ON foundation_event_log (publish_claim_expires_at, id)
    WHERE published_at IS NULL;'
    replace_in_file "$migration" "$PATCH_SEARCH" "$PATCH_REPLACE" "Foundation event log publish claim index"
  done < <(find "$target/migrations" -maxdepth 1 -type f -name '*.up.sql' 2>/dev/null | sort)
}

# patch_worker_eventlog_maintenance wires eventlog.RegisterMaintenance into the
# worker main. The call registers nothing until EVENTLOG_ARCHIVE_DIR is set, so
# the patch changes no behavior by itself. It is atomic: all three edits land,
# or the file is restored and a manual step is reported.
# @since 0.0.1
patch_worker_eventlog_maintenance() {
  local main="$target/cmd/worker/main.go"
  [[ -f "$main" ]] || return 0
  grep -Fq 'eventlog.RegisterMaintenance' "$main" && return 0

  local manual="[PATCH] manual step: ${main#$target/} has no canonical worker shape; call eventlog.RegisterMaintenance before engine.AddToWorkers and append its jobs to PeriodicJobs"
  if ! grep -Eq '^	if [A-Za-z]+ := engine\.AddToWorkers\(workers\); [A-Za-z]+ != nil \{$' "$main" \
    || ! grep -Eq 'PeriodicJobs:[[:space:]]+worker\.PeriodicJobs\(cfg\),' "$main" \
    || ! grep -Fq '	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"' "$main" \
    || ! grep -Eq '^	dbPool(, err)? :?= ' "$main"; then
    printf '%s\n' "$manual"
    return 0
  fi

  local before
  before="$(mktemp)"
  cp "$main" "$before"
  perl -0pi -e 's/(\t"github\.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/database"\n)/$1\t"github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/eventlog"\n/' "$main"
  perl -0pi -e 's/(\n)(\tif (\w+) := engine\.AddToWorkers\(workers\); \3 != nil \{\n\t\t(\w+)\.Error)/$1\t\/\/ Foundation event log maintenance: settled rows past retention go to daily\n\t\/\/ archive files, then leave the table. Off until EVENTLOG_ARCHIVE_DIR is set.\n\teventLogJobs, eventLogErr := eventlog.RegisterMaintenance(engine, database.WrapPostgresPool(dbPool), os.Getenv)\n\tif eventLogErr != nil {\n\t\t$4.Error("invalid event log maintenance config", "error", eventLogErr)\n\t\tos.Exit(1)\n\t}\n$2/' "$main"
  perl -0pi -e 's/(PeriodicJobs:[ \t]+)worker\.PeriodicJobs\(cfg\),/${1}append(worker.PeriodicJobs(cfg), eventLogJobs...),/' "$main"

  if grep -Fq 'server-kit/go/eventlog"' "$main" \
    && grep -Fq 'eventlog.RegisterMaintenance(engine' "$main" \
    && grep -Fq 'append(worker.PeriodicJobs(cfg), eventLogJobs...)' "$main"; then
    log_patch "worker main wires event log maintenance: ${main#$target/}"
  else
    cp "$before" "$main"
    printf '%s\n' "$manual"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_test_postgres_platform() {
  local file="$target/docker-compose.test.yml"
  [[ -f "$file" ]] || return 0
  grep -Fq "TEST_POSTGRES_PLATFORM" "$file" && return 0

  if grep -Fq 'image: ${TEST_POSTGRES_IMAGE:-postgres:18-alpine}' "$file"; then
    PATCH_SEARCH='    image: ${TEST_POSTGRES_IMAGE:-postgres:18-alpine}'
    PATCH_REPLACE='    image: ${TEST_POSTGRES_IMAGE:-postgres:18-alpine}
    platform: ${TEST_POSTGRES_PLATFORM:-linux/amd64}'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "test Postgres service platform"
  fi
}

# @since 0.0.1
patch_test_compose_ephemeral_ports() {
  local file="$target/docker-compose.test.yml"
  [[ -f "$file" ]] || return 0

  local before
  before="$(mktemp)"
  cp "$file" "$before"

  perl -0pi -e 's/#   TEST_DB_PORT: Port to expose PostgreSQL \(default: 5433\)/#   TEST_DB_PORT: Host port to expose PostgreSQL (default: 0, Docker assigns an ephemeral port)/g' "$file"
  perl -0pi -e 's/#   TEST_REDIS_PORT: Port to expose Redis \(default: 6380\)/#   TEST_REDIS_PORT: Host port to expose Redis (default: 0, Docker assigns an ephemeral port)/g' "$file"
  perl -0pi -e 's/"\$\{TEST_DB_PORT:-5433\}:5432"/"\${TEST_DB_PORT:-0}:5432"/g' "$file"
  perl -0pi -e 's/"\$\{TEST_REDIS_PORT:-6380\}:6379"/"\${TEST_REDIS_PORT:-0}:6379"/g' "$file"
  perl -0pi -e 's/^[[:blank:]]*container_name:[^\n]*\n//mg' "$file"

  if ! cmp -s "$before" "$file"; then
    log_patch "test Compose ephemeral ports and scoped container names: ${file#$target/}"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_postgres_config_baseline() {
  local file="$target/config/postgresql.conf"
  [[ -f "$file" ]] || return 0

  local before
  before="$(mktemp)"
  cp "$file" "$before"

  perl -0pi -e 's/^max_wal_size\s*=.*$/max_wal_size = 4GB/m' "$file"
  perl -0pi -e 's/^min_wal_size\s*=.*$/min_wal_size = 512MB/m' "$file"
  perl -0pi -e 's/^checkpoint_timeout\s*=.*$/checkpoint_timeout = 15min/m' "$file"
  perl -0pi -e 's/^autovacuum_work_mem\s*=.*$/autovacuum_work_mem = 128MB/m' "$file"

  if ! grep -Fq 'max_wal_size = 4GB' "$file"; then
    PATCH_SEARCH='wal_level = replica'
    PATCH_REPLACE='wal_level = replica
max_wal_size = 4GB'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Postgres WAL headroom baseline"
  fi
  if ! grep -Fq 'min_wal_size = 512MB' "$file"; then
    PATCH_SEARCH='max_wal_size = 4GB'
    PATCH_REPLACE='max_wal_size = 4GB
min_wal_size = 512MB'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Postgres WAL floor baseline"
  fi
  if ! grep -Fq 'checkpoint_timeout = 15min' "$file"; then
    PATCH_SEARCH='min_wal_size = 512MB'
    PATCH_REPLACE='min_wal_size = 512MB
checkpoint_timeout = 15min'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Postgres checkpoint cadence baseline"
  fi
  if ! grep -Fq 'autovacuum_work_mem = 128MB' "$file"; then
    PATCH_SEARCH='autovacuum_max_workers = 5'
    PATCH_REPLACE='autovacuum_max_workers = 5
autovacuum_work_mem = 128MB'
    replace_in_file "$file" "$PATCH_SEARCH" "$PATCH_REPLACE" "Postgres autovacuum work memory baseline"
  fi

  if ! cmp -s "$before" "$file"; then
    log_patch "Postgres WAL/autovacuum config baseline: ${file#$target/}"
  fi
  rm -f "$before"
}

insert_before_marker_or_append() {
  local file="$1"
  local marker="$2"
  local insert="$3"
  local label="$4"

  [[ -f "$file" ]] || return 0

  local before
  before="$(mktemp)"
  cp "$file" "$before"

  if grep -Fq -- "$marker" "$file"; then
    PATCH_MARKER="$marker" PATCH_INSERT="$insert" perl -0pi -e '
      my $marker = $ENV{PATCH_MARKER};
      my $insert = $ENV{PATCH_INSERT};
      s/\n\Q$marker\E/\n$insert\n\n$marker/;
    ' "$file"
  else
    printf '\n%s\n' "$insert" >>"$file"
  fi

  if ! cmp -s "$before" "$file"; then
    log_patch "$label: ${file#$target/}"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_agent_native_guides() {
  local agents="$target/AGENTS.md"
  if [[ -f "$agents" ]] && ! grep -Fq "agent_operating_contract.md" "$agents"; then
    local agents_section='## Agent Operating Baseline

Before editing architecture-sensitive code, read these files in order:

1. `docs/foundation/foundation_tour.md`
2. `docs/foundation/agent_operating_contract.md`
3. `docs/foundation/foundation_architecture_contract.md`
4. `docs/foundation/practice_controls.md`
5. `docs/foundation/ai_threat_model.md` when tool, model, retrieved, generated, package, or security-sensitive input affects the change
6. The relevant practice file for the lane you are changing
7. `docs/foundation/future_practices_research.md` when proposing a new practice, security posture, performance lane, or agent workflow

Definition of Done for agent-authored changes:

1. State whether a public contract changed.
2. Identify the invariant that must still hold.
3. Leave evidence: test, benchmark, static check, review note, or migration proof.
4. Preserve or document the fallback path.
5. Name the scope boundary touched.
6. Add or update a regression guard.
7. Update docs or explain why no documentation changed.'

    insert_before_marker_or_append "$agents" "## Tech Stack" "$agents_section" "agent operating baseline"
  fi

  local claude="$target/CLAUDE.md"
  if [[ -f "$claude" ]] && ! grep -Fq "agent_operating_contract.md" "$claude"; then
    local claude_section='## Agent-Native Workflow

Before changing architecture-sensitive code, read `AGENTS.md`,
`.agents/DOMAIN_GUIDE.md`, `docs/foundation/agent_operating_contract.md`, and
`docs/foundation/practice_controls.md`. For tool, model, retrieved, generated,
package, or security-sensitive input, also read
`docs/foundation/ai_threat_model.md`.

Run `make check-agent-contract` and `make check-practice-controls` after
changing docs, scaffold, practices, or agent instructions.'

    insert_before_marker_or_append "$claude" "## Commands" "$claude_section" "Claude agent-native workflow"
  fi
  if [[ -f "$claude" ]] && ! grep -Fq "check-runtime-performance-contracts" "$claude"; then
    local claude_quality='## Runtime, Formal, and Operations Checks

Run `make check-runtime-performance-contracts`, `make check-formal-methods`, and
`make check-operational-excellence` after changing runtime lanes, formal specs,
delivery telemetry, SBOM/provenance hooks, or operations workflows.'

    insert_before_marker_or_append "$claude" "## Commands" "$claude_quality" "Claude runtime/formal/ops checks"
  fi

  local domain_guide="$target/.agents/DOMAIN_GUIDE.md"
  if [[ -f "$domain_guide" ]] && ! grep -Fq "agent_operating_contract.md" "$domain_guide"; then
    local domain_section='Before changing domain structure, read `AGENTS.md` and
`docs/foundation/agent_operating_contract.md`. Domain changes must leave
evidence for contract shape, tenant isolation, event lifecycle, and fallback
behavior.'

    insert_before_marker_or_append "$domain_guide" "You provide:" "$domain_section" "domain guide agent contract"
  fi

  local post_init="$target/.agents/POST_INIT.md"
  if [[ -f "$post_init" ]] && ! grep -Fq "agent_operating_contract.md" "$post_init"; then
    local post_section='- [ ] Read `AGENTS.md` and `docs/foundation/agent_operating_contract.md`
- [ ] Read `docs/foundation/practice_controls.md` before changing scaffold or practice rules'

    if grep -Fq -- '- [ ] Copy `.env.example` to `.env`' "$post_init"; then
      PATCH_SEARCH='- [ ] Copy `.env.example` to `.env`'
      PATCH_REPLACE="$post_section"'
- [ ] Copy `.env.example` to `.env`'
      replace_in_file "$post_init" "$PATCH_SEARCH" "$PATCH_REPLACE" "post-init agent contract"
    elif grep -Fq -- '- [x] Copy `.env.example` to `.env`' "$post_init"; then
      PATCH_SEARCH='- [x] Copy `.env.example` to `.env`'
      PATCH_REPLACE="$post_section"'
- [x] Copy `.env.example` to `.env`'
      replace_in_file "$post_init" "$PATCH_SEARCH" "$PATCH_REPLACE" "post-init agent contract"
    else
      insert_before_marker_or_append "$post_init" "## Phase 2" "$post_section" "post-init agent contract"
    fi
  fi
  if [[ -f "$post_init" ]] && ! grep -Fq "check-runtime-performance-contracts" "$post_init"; then
    local post_quality='- [ ] Run `make check-runtime-performance-contracts` for runtime, benchmark, GPU, WASM, FFI, or native-lane changes
- [ ] Run `make check-formal-methods` for queue, retry, cache, projection, socket, or fallback-ladder changes
- [ ] Run `make check-operational-excellence` for delivery metrics, incident, SBOM, provenance, or OpenTelemetry changes'

    insert_before_marker_or_append "$post_init" "- [ ] Review security checklist" "$post_quality" "post-init runtime/formal/ops checks"
  fi

  local readme="$target/README.md"
  if [[ -f "$readme" ]] && ! grep -Fq "Agent-Native Workflow" "$readme"; then
    local readme_section='## Agent-Native Workflow

Before changing architecture-sensitive code, read `AGENTS.md`,
`docs/foundation/agent_operating_contract.md`, and
`docs/foundation/practice_controls.md`. For new practices, performance lanes,
security posture, or AI-agent workflow changes, also read
`docs/foundation/future_practices_research.md`.

Agent-authored changes must leave evidence through tests, benchmarks, static
checks, review notes, or migration proof. Run `make check-agent-contract` and
`make check-practice-controls` after changing docs, scaffold, practices, or
agent instructions.'

    insert_before_marker_or_append "$readme" 'Run `make lint-foundation`' "$readme_section" "README agent-native workflow"
  fi
  if [[ -f "$readme" ]] && ! grep -Fq "check-runtime-performance-contracts" "$readme"; then
    local readme_quality='## Runtime, Formal, and Operations Checks

Use `make check-runtime-performance-contracts` for low-level runtime or
benchmark evidence hooks, `make check-formal-methods` for queue/retry/cache/
projection/socket specs, and `make check-operational-excellence` for DORA,
SPACE/DevEx, OpenTelemetry, SBOM, and provenance hooks.'

    insert_before_marker_or_append "$readme" 'Run `make lint-foundation`' "$readme_quality" "README runtime/formal/ops checks"
  fi
}

# @since 0.0.1
patch_product_agent_guide() {
  local agents="$target/AGENTS.md"
  local template_agents="$foundation_root/templates/AGENTS.md"
  if [[ -f "$agents" && -f "$template_agents" ]] \
    && head -n 1 "$agents" | grep -Fq "# Foundation Intelligence" \
    && ! grep -Fq "docs/foundation/recipes/README.md" "$agents" \
    && (grep -Fq "## Server-Kit Modules" "$agents" || grep -Fq "## Go SIMD Posture" "$agents"); then
    local before
    before="$(mktemp)"
    cp "$agents" "$before"
    python3 - "$agents" "$template_agents" <<'PY'
import re, sys

agents_path, template_path = sys.argv[1], sys.argv[2]
src = open(agents_path, encoding="utf-8", errors="replace").read().replace("\r\n", "\n")
tpl = open(template_path, encoding="utf-8").read().replace("\r\n", "\n").rstrip("\n")

legacy_headings = {
    "terminology",
    "project context",
    "agent operating baseline",
    "tech stack",
    "tech stack (2026 standards)",
    "architecture overview",
    "critical rules",
    "critical rules (mandatory)",
    "commands",
    "server-kit modules",
    "server-kit modules (key primitives)",
    "go simd posture",
    "frontend & high-performance",
    "communicative connections",
    "development context",
    "gotchas and anti-patterns",
    "testing requirements",
    "coding practice rules",
    "coding practice rules (cp-*)",
    "file references",
    "security checklist",
}

lines = src.splitlines()
sections = []
cur_heading = None
cur_lines = []
in_fence = False
for line in lines:
    stripped = line.strip()
    if stripped.startswith("```"):
        in_fence = not in_fence
    if not in_fence and line.startswith("## "):
        if cur_heading is not None:
            sections.append((cur_heading, cur_lines))
        cur_heading = line[3:].strip()
        cur_lines = [line]
    elif cur_heading is not None:
        cur_lines.append(line)
if cur_heading is not None:
    sections.append((cur_heading, cur_lines))

custom_blocks = []
for heading, body_lines in sections:
    if heading.lower() in legacy_headings:
        continue
    # Drop trailing legacy footer if it sat at the end of a custom section.
    cleaned = list(body_lines)
    while cleaned and cleaned[-1].strip() == "":
        cleaned.pop()
    if cleaned and re.match(r"^Version:\s+\S+\s*\|\s*Last updated:", cleaned[-1].strip()):
        cleaned.pop()
        while cleaned and cleaned[-1].strip() == "":
            cleaned.pop()
        if cleaned and cleaned[-1].strip() == "---":
            cleaned.pop()
    while cleaned and cleaned[-1].strip() == "":
        cleaned.pop()
    if cleaned:
        custom_blocks.append("\n".join(cleaned))

out = tpl + "\n"
if custom_blocks:
    out = tpl + "\n\n" + "\n\n".join(custom_blocks) + "\n"

with open(agents_path, "w", encoding="utf-8") as f:
    f.write(out)
PY
    if ! cmp -s "$before" "$agents"; then
      log_patch "product agent guide: AGENTS.md"
    fi
    rm -f "$before"
  fi

  local claude="$target/CLAUDE.md"
  if [[ -f "$claude" ]] && ! grep -Fq "docs/foundation/recipes/README.md" "$claude"; then
    local claude_product='## Routine Product Workflow

1. Read `AGENTS.md` and select a recipe from `docs/foundation/recipes/README.md`.
2. Look up public imports in `docs/foundation/api_surface_index.md` (`foundation/` internals are hidden from routine search).
3. Verify edits with `make check-fast` (and `make communication-contracts` after proto edits).'

    insert_before_marker_or_append "$claude" "## Commands" "$claude_product" "product workflow pointers"
  fi

  local clauderules="$target/.clauderules"
  if [[ -f "$clauderules" ]] && ! grep -Fq "docs/foundation/recipes/README.md" "$clauderules"; then
    local cr_product='Routine product workflow:

- Select a recipe from `docs/foundation/recipes/README.md` and look up public imports in `docs/foundation/api_surface_index.md`.
- `/foundation/` is hidden from routine search; verify routine changes with `make check-fast`.'

    insert_before_marker_or_append "$clauderules" "Mandatory rules:" "$cr_product" "product workflow pointers"
  fi

  local cursorrules="$target/.cursorrules"
  if [[ -f "$cursorrules" ]] && ! grep -Fq "docs/foundation/recipes/README.md" "$cursorrules"; then
    local cur_before
    cur_before="$(mktemp)"
    cp "$cursorrules" "$cur_before"
    cat >>"$cursorrules" <<'EOF'

# Routine product workflow:
# - Follow docs/foundation/recipes/README.md and look up imports in docs/foundation/api_surface_index.md.
# - /foundation/ internals are excluded from routine search; verify edits with make check-fast.
EOF
    if ! cmp -s "$cur_before" "$cursorrules"; then
      log_patch "product workflow pointers: .cursorrules"
    fi
    rm -f "$cur_before"
  fi
}

# @since 0.0.1
sync_go_work() {
  [[ -f "$target/go.mod" ]] || return 0

  local modules=(".")
  local optional_modules=(
    "./api/protos"
    "./foundation/config-contracts/go"
    "./foundation/runtime-sdk/go"
    "./foundation/runtime-transport/go"
    "./foundation/server-kit/go"
  )

  local module
  for module in "${optional_modules[@]}"; do
    [[ -f "$target/${module#./}/go.mod" ]] && modules+=("$module")
  done

  local tmp
  tmp="$(mktemp)"
  {
    printf 'go %s\n\n' "$(awk '$1 == "go" {print $2; exit}' "$target/go.mod")"
    printf 'use (\n'
    for module in "${modules[@]}"; do
      printf '\t%s\n' "$module"
    done
    printf ')\n'
  } >"$tmp"

  if [[ ! -f "$target/go.work" ]] || ! cmp -s "$tmp" "$target/go.work"; then
    cp "$tmp" "$target/go.work"
    log_patch "Go workspace scaffold: go.work"
  fi
  rm -f "$tmp"
}

# @since 0.0.1
patch_startup_dependencies_double_close_redis() {
  local file="$target/internal/startup/dependencies.go"
  [[ -f "$file" ]] || return 0

  # closeBus already closes the shared redis client. A separate
  # redisClient.Close() cleanup runs LIFO after closeBus, double-closing the
  # client and producing the "redis: client is closed" / "failed to close event
  # bus" pair on any startup that fails after event bus init.
  #
  # Match the whole `if redisClient != nil { cleanups = append(...) { redisClient.Close() ... } }`
  # block with a regex so we tolerate downstream drift (e.g. `closeErr` vs `err`
  # as the inner variable name). Only touch files that still have the double-close.
  if ! grep -Fq 'redisClient.Close()' "$file"; then
    return 0
  fi
  local before after
  before="$(mktemp)"
  after="$(mktemp)"
  cp "$file" "$before"
  perl -0pi -e 's/\n\tif redisClient != nil \{\n\t\tcleanups = append\(cleanups, func\(cleanupCtx context\.Context\) \{\n\t\t\tif \w+ := redisClient\.Close\(\); \w+ != nil \{\n\t\t\t\tkitLog\.ErrorContext\(cleanupCtx, "failed to close redis", "error", \w+\)\n\t\t\t\}\n\t\t\}\)\n\t\}\n//' "$file"
  if ! cmp -s "$before" "$file"; then
    log_patch "startup dependencies drops double-close of redis client: ${file#$target/}"
  fi
  rm -f "$before" "$after"
}

# nginx_replace_once applies a substitution unless the replacement's distinctive
# marker is already present.
#
# replace_in_file compares before and after, which does not make a substitution
# idempotent: where the search string also occurs inside the replacement, perl
# re-matches it on the next run and appends a second copy every time. Guarding on
# a marker that only the replacement introduces is what makes repeated
# foundation-update runs converge instead of growing the file.
nginx_replace_once() {
  local file="$1" marker="$2" search="$3" replace="$4" label="$5"

  [[ -f "$file" ]] || return 0
  grep -Fq -- "$marker" "$file" && return 0
  replace_in_file "$file" "$search" "$replace" "$label"
}

# @since 0.0.1
patch_nginx_seo_canonical() {
  local server_conf="$target/config/default.conf.template"

  nginx_replace_once "$server_conf" 'www_canonical' \
    '    root /usr/share/nginx/html;
    index index.html;

    charset utf-8;' \
    '    root /usr/share/nginx/html;
    index index.html;
    # Behind a TLS-terminating proxy nginx listens on plain HTTP; relative
    # Location headers keep redirects on the scheme and host the client used.
    absolute_redirect off;

    # The bare domain is the one canonical host. Redirect www. to apex so
    # crawlers never index duplicate copies across both hosts, keeping /sw.js
    # reachable so any existing service worker on www can retire itself.
    set $www_canonical "";
    if ($host ~* ^www\.(.+)$) {
        set $www_canonical $1;
    }
    if ($uri = /sw.js) {
        set $www_canonical "";
    }
    if ($www_canonical != "") {
        return 301 https://$www_canonical$request_uri;
    }

    charset utf-8;' \
    "nginx disables absolute redirects and redirects www. to the canonical apex host"

  nginx_replace_once "$server_conf" 'location = / {' \
    '    location = /index.html {
        expires -1;
        add_header Cache-Control "no-store, no-cache, must-revalidate" always;
    }' \
    '    # /index.html is the homepage under a second name. Redirect permanently to /
    # so crawlers do not report it as an alternate page with proper canonical.
    location = /index.html {
        return 301 /;
    }

    location = / {
        try_files /index.html =404;
        expires -1;
        add_header Cache-Control "no-store, no-cache, must-revalidate" always;
        add_header X-Frame-Options "DENY" always;
        add_header X-Content-Type-Options "nosniff" always;
        add_header Referrer-Policy "strict-origin-when-cross-origin" always;
        add_header Cross-Origin-Opener-Policy "same-origin" always;
        add_header Cross-Origin-Embedder-Policy "require-corp" always;
        add_header Cross-Origin-Resource-Policy "same-origin" always;
        add_header Origin-Agent-Cluster "?1" always;
        add_header Permissions-Policy "geolocation=(), microphone=(), camera=()" always;
    }' \
    "nginx redirects /index.html permanently to / and serves / explicitly"

  nginx_replace_once "$server_conf" 'no_slash' \
    '    location / {
        try_files $uri $uri/ /index.html;
        expires -1;
        add_header Cache-Control "no-store, no-cache, must-revalidate" always;
    }' \
    '    # Trailing slashes are not a second address. ^~ prefix blocks above (/api/,
    # /v1/) win before regexes, so API paths are untouched while every page
    # route redirects permanently to its canonical non-slash URL.
    location ~ ^(?<no_slash>/.+)/$ {
        return 301 $no_slash$is_args$args;
    }

    location @spa {
        internal;
        try_files /index.html =404;
        expires -1;
        add_header Cache-Control "no-store, no-cache, must-revalidate" always;
        add_header X-Frame-Options "DENY" always;
        add_header X-Content-Type-Options "nosniff" always;
        add_header Referrer-Policy "strict-origin-when-cross-origin" always;
        add_header Cross-Origin-Opener-Policy "same-origin" always;
        add_header Cross-Origin-Embedder-Policy "require-corp" always;
        add_header Cross-Origin-Resource-Policy "same-origin" always;
        add_header Origin-Agent-Cluster "?1" always;
        add_header Permissions-Policy "geolocation=(), microphone=(), camera=()" always;
    }

    location / {
        # No bare $uri/ term: that issues a directory redirect back to the
        # trailing-slash form stripped above, which would loop.
        try_files $uri $uri/index.html @spa;
        expires -1;
        add_header Cache-Control "no-store, no-cache, must-revalidate" always;
    }' \
    "nginx strips trailing slashes on page routes and serves SPA fallback via @spa"

  nginx_replace_once "$server_conf" 'Cross-Origin-Embedder-Policy "require-corp" always;
        add_header Cross-Origin-Resource-Policy "same-origin" always;
        try_files $uri =404;' \
    '    location ~* \.(js|css|png|jpg|jpeg|gif|svg|ico|woff2?|ttf|json|webmanifest)$ {
        expires 1y;
        add_header Cache-Control "public, max-age=31536000, immutable" always;
        try_files $uri =404;
    }' \
    '    location ~* \.(js|css|png|jpg|jpeg|gif|svg|ico|woff2?|ttf|json|webmanifest)$ {
        expires 1y;
        add_header Cache-Control "public, max-age=31536000, immutable" always;
        add_header X-Content-Type-Options "nosniff" always;
        add_header Cross-Origin-Embedder-Policy "require-corp" always;
        add_header Cross-Origin-Resource-Policy "same-origin" always;
        try_files $uri =404;
    }' \
    "nginx sends COEP and CORP on static JS workers so COEP documents never block Dedicated Workers"
}

# @since 0.0.1
patch_nginx_client_identity() {
  local global_conf="$target/config/nginx.conf"
  local server_conf="$target/config/default.conf.template"
  local start_sh="$target/start.sh"

  # Behind a reverse proxy every request reached nginx from the proxy's address,
  # so the per-client limit zones were one site-wide bucket. start.sh trusts
  # X-Forwarded-For only when REAL_IP_TRUSTED_CIDRS opts in: a CIDR list, or
  # "auto" for the attached subnets. Unset keeps the connection peer.
  nginx_replace_once "$start_sh" 'REAL_IP_CONF' \
    '    > /etc/nginx/conf.d/default.conf
' \
'    > /etc/nginx/conf.d/default.conf

# Real client address for per-client limits and logs.
#
# Behind a reverse proxy, every request reaches nginx from the proxy. A limit
# keyed on the connection address is then one bucket for the whole site. nginx
# can take the client address from X-Forwarded-For, but only from a trusted hop.
# Otherwise any client can choose its own rate-limit key with that header.
#
# Trust is opt-in. REAL_IP_TRUSTED_CIDRS selects it:
#   unset, empty, or "none"  trust no hop; the connection peer is the client.
#   "auto"                   trust every subnet this container is attached to.
#   CIDR list                trust only these ranges (space- or comma-separated).
#
# WARNING: Use "auto" only when every peer on those subnets is a proxy you run.
# With Docker'"'"'s userland proxy, internet traffic arrives from the bridge gateway,
# which is on an attached subnet. Any client can then forge its address.
# Behind a cloud load balancer or CDN, name its published ranges instead.
REAL_IP_CONF=/etc/nginx/conf.d/00-real-ip.conf
real_ip_mode=$(printf '"'"'%s'"'"' "${REAL_IP_TRUSTED_CIDRS:-}" | tr '"'"','"'"' '"'"' '"'"' | tr -s '"'"' '"'"' | sed '"'"'s/^ //; s/ $//'"'"')
real_ip_cidrs=$real_ip_mode
if [ "$real_ip_mode" = "auto" ]; then
    # Connected routes only: a destination with no gateway is a network this
    # container sits on. Link-local and multicast IPv6 are never proxies.
    real_ip_cidrs=$({ ip -4 route show 2>/dev/null; ip -6 route show 2>/dev/null; } \
        | awk '"'"'$1 ~ /\// && $0 !~ / via / && $1 !~ /^(fe80|ff[0-9a-f][0-9a-f]):/ { print $1 }'"'"' \
        | sort -u | tr '"'"'\n'"'"' '"'"' '"'"' | tr -s '"'"' '"'"' | sed '"'"'s/^ //; s/ $//'"'"')
    if [ -z "$real_ip_cidrs" ]; then
        echo "start.sh: REAL_IP_TRUSTED_CIDRS=auto found no attached subnets" >&2
        exit 1
    fi
fi
if [ -z "$real_ip_cidrs" ] || [ "$real_ip_cidrs" = "none" ]; then
    : > "$REAL_IP_CONF"
    echo "  Client address: connection peer (REAL_IP_TRUSTED_CIDRS not set)"
else
    {
        echo "# Generated by start.sh at container start; edits are overwritten."
        for cidr in $real_ip_cidrs; do
            case "$cidr" in
                */*) ;;
                *) echo "start.sh: REAL_IP_TRUSTED_CIDRS entry is not a CIDR: $cidr" >&2; exit 1 ;;
            esac
            case "$cidr" in
                *[!0-9A-Fa-f.:/]*) echo "start.sh: REAL_IP_TRUSTED_CIDRS entry is not a CIDR: $cidr" >&2; exit 1 ;;
            esac
            echo "set_real_ip_from $cidr;"
        done
        echo "real_ip_header X-Forwarded-For;"
        # Walk X-Forwarded-For from the right past trusted hops, so a value the
        # client sent itself is never the one used.
        echo "real_ip_recursive on;"
    } > "$REAL_IP_CONF"
    echo "  Client address: X-Forwarded-For from ${real_ip_cidrs}"
fi
' \
    "start.sh trusts X-Forwarded-For only from opted-in proxy ranges"

  nginx_replace_once "$global_conf" '00-real-ip.conf' \
    '    limit_req_zone $binary_remote_addr zone=api_limit:10m rate=30r/s;' \
'    # $binary_remote_addr is the visitor only when REAL_IP_TRUSTED_CIDRS names
    # the proxy ranges; start.sh then writes conf.d/00-real-ip.conf. Unset, it
    # is the connection peer.
    limit_req_zone $binary_remote_addr zone=api_limit:10m rate=30r/s;' \
    "nginx documents where the client address comes from"

  # A signed-in page opens with one snapshot per projection scope at once.
  if [[ -f "$server_conf" ]] && ! grep -Fq 'burst=150' "$server_conf"; then
    local burst_before
    burst_before="$(mktemp)"
    cp "$server_conf" "$burst_before"
    perl -0pi -e '
      s{(location \^~ /v1/ \{.*?)        limit_req zone=api_limit burst=60 nodelay;(\n    \})}{$1        # A signed-in page opens with one snapshot per projection scope, all at\n        # once (40+ for an operator). At burst=60 the tail of that fan-out was\n        # refused with 429 and those screens rendered empty.\n        limit_req zone=api_limit burst=150 nodelay;$2}s;
    ' "$server_conf"
    if ! cmp -s "$burst_before" "$server_conf"; then
      log_patch "nginx /v1/ allows a projection fan-out burst: ${server_conf#$target/}"
    fi
    rm -f "$burst_before"
  fi
}

# @since 0.0.1
patch_wasm_speed_profile() {
  local makefile="$target/Makefile"
  [[ -f "$makefile" ]] || return 0

  # The shipped default optimized the WASM artifact for size (-Oz). This module
  # is the compute lane: it is fetched once and then executed on every frame, so
  # runtime speed outranks a few kilobytes of transfer. A project that serves it
  # from a warm cache and prefers size overrides WASM_OPT_FLAGS in
  # Makefile.local, which is read before this assignment.
  if grep -Fq 'WASM_OPT_FLAGS ?= -Oz' "$makefile"; then
    PATCH_SEARCH='WASM_OPT_FLAGS ?= -Oz --enable-bulk-memory-opt --enable-nontrapping-float-to-int'
    PATCH_REPLACE='# -O3, not -Oz. This artifact is the compute lane: it is downloaded once and
# then executed on every frame, so runtime speed outranks a few kilobytes of
# transfer. Override WASM_OPT_FLAGS in Makefile.local to prefer size.
WASM_OPT_FLAGS ?= -O3 --enable-bulk-memory-opt --enable-nontrapping-float-to-int --enable-sign-ext'
    replace_in_file "$makefile" "$PATCH_SEARCH" "$PATCH_REPLACE" "Makefile optimizes WASM for speed"
  fi

  # A missing wasm-opt used to fall through silently, so a build could ship an
  # unoptimized artifact with no sign anything was wrong.
  if ! grep -Fq 'shipping the unoptimized artifact' "$makefile"; then
    PATCH_SEARCH='for wasm in "$(WASM_MODULE_DIR)"/*.wasm; do tmp="$$wasm.opt"; if "$(WASM_OPT)" $(WASM_OPT_FLAGS) -o "$$tmp" "$$wasm"; then mv "$$tmp" "$$wasm"; else rm -f "$$tmp"; echo "wasm-opt failed; keeping unoptimized $$wasm"; fi; done; fi;'
    PATCH_REPLACE='for wasm in "$(WASM_MODULE_DIR)"/*.wasm; do tmp="$$wasm.opt"; if "$(WASM_OPT)" $(WASM_OPT_FLAGS) -o "$$tmp" "$$wasm"; then mv "$$tmp" "$$wasm"; else rm -f "$$tmp"; echo "wasm-opt failed; keeping unoptimized $$wasm" >&2; fi; done; else echo "wasm-opt not found; shipping the unoptimized artifact. Install binaryen for a tuned build." >&2; fi;'
    replace_in_file "$makefile" "$PATCH_SEARCH" "$PATCH_REPLACE" "Makefile reports a missing wasm-opt"
  fi
}

# @since 0.0.1
patch_nginx_edge_transport() {
  local global_conf="$target/config/nginx.conf"
  local server_conf="$target/config/default.conf.template"
  local start_sh="$target/start.sh"

  # Upstream keepalive pool.
  #
  # A raw host target bypasses the configured upstream pool.
  # Plain requests also require an empty Connection header to preserve reuse.
  #
  # The block lives in the server template, not the global one, because only the
  # server template is rendered by start.sh. Putting it in the global file would
  # mean templating the global file too, which changes how the image is built.
  if [[ -f "$server_conf" ]] && ! grep -Fq 'upstream foundation_backend' "$server_conf"; then
    local upstream='upstream foundation_backend {
    server ${UPSTREAM_HOST}:${UPSTREAM_PORT};
    keepalive ${UPSTREAM_KEEPALIVE_CONNECTIONS};
    keepalive_requests ${UPSTREAM_KEEPALIVE_REQUESTS};
    keepalive_timeout ${UPSTREAM_KEEPALIVE_TIMEOUT};
}'
    insert_before_marker_or_append "$server_conf" 'server {' "$upstream" \
      "nginx adds an upstream keepalive pool"
  fi

  # Keep Docker DNS refresh when routing through the named connection pool.
  replace_in_file "$server_conf" 'upstream foundation_backend {
    server ${UPSTREAM_HOST}:${UPSTREAM_PORT};' \
'upstream foundation_backend {
    zone foundation_backend 64k;
    resolver 127.0.0.11 valid=30s ipv6=off;
    server ${UPSTREAM_HOST}:${UPSTREAM_PORT} resolve;' \
    "nginx pool refreshes Docker DNS"

  replace_in_file "$global_conf" '    log_format main_json '"'"'{"time":"$time_iso8601","remote_addr":"$remote_addr","request_method":"$request_method","request_uri":"$request_uri","status":$status,"body_bytes_sent":$body_bytes_sent,"request_time":$request_time,"upstream_response_time":"$upstream_response_time"}'"'"';' \
'    log_format main_json escape=json '"'"'{"time":"$time_iso8601","remote_addr":"$remote_addr","request_method":"$request_method","request_uri":"$uri","status":$status,"body_bytes_sent":$body_bytes_sent,"request_time":$request_time,"upstream_response_time":"$upstream_response_time","cache_status":"$upstream_cache_status","upstream_addr":"$upstream_addr","upstream_connect_time":"$upstream_connect_time","upstream_header_time":"$upstream_header_time","request_id":"$request_id","http_user_agent":"$http_user_agent"}'"'"';' "nginx records escaped cache diagnostics without query strings"

  # Log the path only. A query string can carry an access token.
  replace_in_file "$global_conf" '    log_format main_json escape=json '"'"'{"time":"$time_iso8601","remote_addr":"$remote_addr","request_method":"$request_method","request_uri":"$request_uri","status":$status,"body_bytes_sent":$body_bytes_sent,"request_time":$request_time,"upstream_response_time":"$upstream_response_time","cache_status":"$upstream_cache_status","upstream_addr":"$upstream_addr","upstream_connect_time":"$upstream_connect_time","upstream_header_time":"$upstream_header_time","request_id":"$request_id","http_user_agent":"$http_user_agent"}'"'"';' \
'    log_format main_json escape=json '"'"'{"time":"$time_iso8601","remote_addr":"$remote_addr","request_method":"$request_method","request_uri":"$uri","status":$status,"body_bytes_sent":$body_bytes_sent,"request_time":$request_time,"upstream_response_time":"$upstream_response_time","cache_status":"$upstream_cache_status","upstream_addr":"$upstream_addr","upstream_connect_time":"$upstream_connect_time","upstream_header_time":"$upstream_header_time","request_id":"$request_id","http_user_agent":"$http_user_agent"}'"'"';' "nginx access log omits query strings"

  # Connection header value for upgrade-capable locations. An empty value is
  # what returns the socket to the pool; "close" is what defeats it.
  if [[ -f "$global_conf" ]] && ! grep -Fq 'api_connection' "$global_conf"; then
    local map_comment='    # Connection value for locations that may carry an upgrade. A plain'
    local map_open='    map $http_upgrade $api_connection {'
    local map_upgrade='        default upgrade;'
    local map_empty="        '' '';"
    local map_close='    }'

    local anchor='    map $http_x_forwarded_proto $proxy_forwarded_proto {'
    if grep -Fq "$anchor" "$global_conf"; then
      local before
      before="$(mktemp)"
      cp "$global_conf" "$before"
      {
        printf '%s\n' "$map_comment"
        printf '%s\n' '    # request needs an empty header, not "close": an empty value is what lets'
        printf '%s\n' '    # nginx keep the upstream socket alive for the next request.'
        printf '%s\n' "$map_open"
        printf '%s\n' "$map_upgrade"
        printf '%s\n' "$map_empty"
        printf '%s\n' "$map_close"
        printf '%s\n' ''
      } >"$global_conf.api_map"
      PATCH_ANCHOR="$anchor" PATCH_BLOCK="$(cat "$global_conf.api_map")" perl -0pi -e '
        my $anchor = $ENV{PATCH_ANCHOR};
        my $block = $ENV{PATCH_BLOCK};
        $block =~ s/\n\z//;
        s/\Q$anchor\E/$block\n\n$anchor/;
      ' "$global_conf"
      rm -f "$global_conf.api_map"
      if ! cmp -s "$before" "$global_conf"; then
        log_patch "nginx adds an empty-Connection map: ${global_conf#$target/}"
      fi
      rm -f "$before"
    fi
  fi

  # Point /api/ at the pool, clear Connection there, and stream request bodies.
  if [[ -f "$server_conf" ]]; then
    # The variable must select the named group, rather than its raw host.
    if ! grep -Fq '$upstream_keepalive' "$server_conf"; then
      replace_in_file "$server_conf" '    set $upstream_backend http://${UPSTREAM_HOST}:${UPSTREAM_PORT};' \
'    set $upstream_backend http://${UPSTREAM_HOST}:${UPSTREAM_PORT};
    # Select the named upstream group for connection reuse.
    set $upstream_keepalive "http://${UPSTREAM_HOST}:${UPSTREAM_PORT}";' \
        "nginx defines the keepalive pool variable"
    fi

    replace_in_file "$server_conf" 'location ^~ /api/ {
        proxy_pass $upstream_backend;' \
'location ^~ /api/ {
        proxy_pass $upstream_keepalive;' \
      "nginx /api/ uses the keepalive pool"

    replace_in_file "$server_conf" \
      'location ^~ /api/ {
        proxy_pass $upstream_keepalive;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;' \
'location ^~ /api/ {
        proxy_pass $upstream_keepalive;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        # An empty Connection header is what returns the socket to the pool.
        proxy_set_header Connection $api_connection;' \
      "nginx /api/ clears Connection on plain requests"

    replace_in_file "$server_conf" \
'        proxy_read_timeout 120s;
        proxy_send_timeout 120s;
        limit_req zone=api_limit burst=60 nodelay;' \
'        proxy_read_timeout 120s;
        proxy_send_timeout 120s;
        # Stream an upload to the backend instead of spooling it to disk first.
        proxy_request_buffering off;
        # Buffer proxied JSON, sized in the global config. Turn this off for any
        # /api/ route that returns a streamed body.
        proxy_buffering on;
        limit_req zone=api_limit burst=60 nodelay;
        limit_conn conn_limit 64;' \
      "nginx /api/ streams request bodies and bounds buffering"
  fi

  if [[ -f "$global_conf" ]]; then
    # Cap the disk spill for an oversized proxied response. Unset, nginx
    # defaults to 1024m, so one large response can fill the volume.
    #
    # Each guard below is explicit because replace_in_file cannot detect a
    # no-op: where the search string is a substring of the replacement, the
    # substitution re-matches on the next run and appends another copy.
    nginx_replace_once "$global_conf" 'proxy_max_temp_file_size' \
      '    proxy_temp_path /var/cache/nginx/proxy_temp;' \
'    proxy_temp_path /var/cache/nginx/proxy_temp;

    proxy_buffer_size 16k;
    proxy_buffers 16 16k;
    proxy_busy_buffers_size 32k;
    proxy_max_temp_file_size 256m;' \
      "nginx bounds the proxy temp-file spill"

    nginx_replace_once "$global_conf" 'client_body_buffer_size' \
      '    keepalive_timeout 65;' \
'    keepalive_timeout 65s;
    # Bound a slow client that is still sending a body, and a stalled response.
    client_header_timeout 15s;
    client_body_timeout 300s;
    send_timeout 300s;
    reset_timedout_connection on;
    # Cap the keep-alive budget so one client cannot hold a worker connection
    # for an unbounded stretch.
    keepalive_requests 1000;
    keepalive_time 1000s;
    # Keep the first part of a large upload in memory rather than spooling the
    # whole body to disk.
    client_body_buffer_size 256k;
    large_client_header_buffers 4 16k;' \
      "nginx adds large-body and keepalive budgets"

    nginx_replace_once "$global_conf" 'limit_conn_zone' \
      '    limit_req_status 429;' \
'    limit_req_status 429;
    # Rate limiting alone does not stop a client holding many slow connections.
    limit_conn_zone $binary_remote_addr zone=conn_limit:10m;' \
      "nginx adds a connection limit zone"

    nginx_replace_once "$global_conf" 'gzip_min_length' \
      '    gzip_comp_level 6;' \
'    gzip_comp_level 6;
    gzip_min_length 256;' \
      "nginx sets gzip_min_length"

    nginx_replace_once "$global_conf" 'brotli_min_length' \
      '    brotli_comp_level 6;' \
'    brotli_comp_level 6;
    brotli_min_length 256;' \
      "nginx sets brotli_min_length"

    nginx_replace_once "$global_conf" 'gzip_disable' \
      '    gzip_min_length 256;' \
'    gzip_min_length 256;
    gzip_disable "msie6";' \
      "nginx skips gzip for a client that cannot decompress it"

    # More connections per worker. worker_rlimit_nofile is 8192, so a worker can
    # carry this many sockets plus the listener and upstream sockets.
    replace_in_file "$global_conf" '    worker_connections 1024;' \
'    worker_connections 4096;
    multi_accept on;' \
      "nginx raises worker connections"
  fi

  # Export the keepalive sizes and add them to the substitution list. Without
  # this the rendered upstream block carries empty values.
  if [[ -f "$start_sh" ]]; then
    if ! grep -Fq 'UPSTREAM_KEEPALIVE_CONNECTIONS' "$start_sh"; then
      replace_in_file "$start_sh" 'export NGINX_CONFIG=${NGINX_CONFIG:-/etc/nginx/nginx.conf}' \
'export UPSTREAM_KEEPALIVE_CONNECTIONS=${UPSTREAM_KEEPALIVE_CONNECTIONS:-64}
export UPSTREAM_KEEPALIVE_REQUESTS=${UPSTREAM_KEEPALIVE_REQUESTS:-1000}
export UPSTREAM_KEEPALIVE_TIMEOUT=${UPSTREAM_KEEPALIVE_TIMEOUT:-60s}
export NGINX_CONFIG=${NGINX_CONFIG:-/etc/nginx/nginx.conf}' \
        "start.sh exports the upstream keepalive sizes"
    fi

    replace_in_file "$start_sh" \
      "envsubst '\${UPSTREAM_HOST} \${UPSTREAM_PORT}'" \
      "envsubst '\${UPSTREAM_HOST} \${UPSTREAM_PORT} \${UPSTREAM_KEEPALIVE_CONNECTIONS} \${UPSTREAM_KEEPALIVE_REQUESTS} \${UPSTREAM_KEEPALIVE_TIMEOUT}'" \
      "start.sh substitutes the keepalive variables"
  fi
  if [[ -f "$server_conf" ]]; then
    local pool_before
    pool_before="$(mktemp)"
    cp "$server_conf" "$pool_before"
    perl -0pi -e '
      s{set \$upstream_keepalive "http://\$\{UPSTREAM_HOST\}:\$\{UPSTREAM_PORT\}";}{set \$upstream_keepalive "http://foundation_backend";}g;
      s{proxy_set_header Host \$proxy_host;}{proxy_set_header Host \$\{UPSTREAM_HOST\}:\$\{UPSTREAM_PORT\};}g;
      s{(location \^~ /(?:api|v1)/ \{)(.*?)(\n    \})}{
        my ($open, $body, $close) = ($1, $2, $3);
        $body =~ s/proxy_pass \$upstream_backend;/proxy_pass \$upstream_keepalive;/g;
        $body =~ s/Connection \$connection_upgrade;/Connection \$api_connection;/g;
        if ($body !~ /Accept-Encoding/) {
          $body =~ s/(proxy_set_header Upgrade \$http_upgrade;)/$1\n        proxy_set_header Accept-Encoding \$upgrade_accept_encoding;/;
        }
        $open . $body . $close;
      }gse;
    ' "$server_conf"
    if ! cmp -s "$pool_before" "$server_conf"; then
      log_patch "nginx routes select the named pool: ${server_conf#$target/}"
    fi
    rm -f "$pool_before"
  fi

}

# @since 0.0.1
patch_remove_base_ui_dependency() {
  local file="$target/frontend/package.json"
  [[ -f "$file" ]] || return 0

  # Base UI is CommonJS-only, so any @ovasabi/ui-minimal import dragged it into
  # every module graph, SSR included. ui-minimal interaction primitives are
  # ESM-native now, and the template manifest no longer ships the dependency.
  # Drop it from generated apps; npm install regenerates the lockfile. Guarded
  # on the package name so it is a no-op once applied.
  grep -Fq '"@base-ui/react"' "$file" || return 0
  local before
  before="$(mktemp)"
  cp "$file" "$before"
  perl -0pi -e 's/[ \t]*"\@base-ui\/react":\s*"[^"]*",\r?\n//' "$file"
  if ! cmp -s "$before" "$file"; then
    log_patch "frontend drops CJS-only Base UI dependency: ${file#$target/}"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_frontend_tsconfig_baseurl() {
  local file="$target/frontend/tsconfig.app.json"
  [[ -f "$file" ]] || return 0

  # TypeScript 7 removed the baseUrl compiler option (TS5102) and rejects
  # non-relative path targets that relied on it (TS5090), breaking `tsc` for
  # every scaffolded frontend. Drop baseUrl and make the scaffold's path aliases
  # relative so the app keeps typechecking under tsc 7. Guarded on baseUrl so it
  # is a no-op once applied.
  grep -Fq '"baseUrl"' "$file" || return 0
  local before
  before="$(mktemp)"
  cp "$file" "$before"
  perl -0pi -e 's/[ \t]*"baseUrl":\s*"\.",\r?\n//' "$file"
  perl -0pi -e 's{"\@/\*":\s*\["src/\*"\]}{"\@/*": ["./src/*"]}' "$file"
  perl -0pi -e 's{"\@generated/\*":\s*\["src/types/protos/\*"\]}{"\@generated/*": ["./src/types/protos/*"]}' "$file"
  if ! cmp -s "$before" "$file"; then
    log_patch "frontend tsconfig drops removed baseUrl for TS7: ${file#$target/}"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_rust_unit_output() {
  command -v python3 >/dev/null 2>&1 || { echo "Rust unit migration requires python3" >&2; return 1; }
  local output line
  if ! output=$(python3 "$foundation_root/tooling/scripts/rust_unit_output_patch.py" "$target"); then
    printf '[PATCH] %s\n' "$output"
    return 1
  fi
  while IFS= read -r line; do
    case "$line" in
      patched\ *) log_patch "Rust unit output contract: ${line#patched }" ;;
    esac
  done <<< "$output"
}

# @since 0.0.1
patch_retire_go_wasm() {
  command -v node >/dev/null 2>&1 || return 0
  local output line
  if ! output=$(node "$foundation_root/tooling/scripts/retire_go_wasm_patch.mjs" "$target"); then
    printf '[PATCH] %s\n' "$output"
    return 1
  fi
  while IFS= read -r line; do
    case "$line" in
      patched\ *) log_patch "Go WASM retirement: ${line#patched }" ;;
    esac
  done <<< "$output"
}

# @since 0.0.1
patch_browser_wasm_build() {
  command -v node >/dev/null 2>&1 || return 0
  local line
  while IFS= read -r line; do
    case "$line" in
      patched\ *) log_patch "browser WASM build: ${line#patched }" ;;
      manual\ *) printf '[PATCH] manual step: %s\n' "${line#manual }" ;;
    esac
  done < <(node "$foundation_root/tooling/scripts/browser_wasm_build_patch.mjs" "$target")
}

# @since 0.0.1
patch_frontend_linaria() {
  local root="$target/frontend"
  [[ -d "$root" ]] || return 0
  command -v node >/dev/null 2>&1 || return 0

  # ui-minimal's styles are Linaria, extracted at build time (Foundation research
  # doc 14.8). The app's Vite build and Vitest runner both need the wyw-in-js
  # plugin, and an app whose own styled-components read the theme needs the
  # styled-components bridge. vite.config.ts and styles/theme.ts are
  # project-owned, so the edit is made in place by frontend_linaria_patch.mjs,
  # which is idempotent and reports a diverged file instead of rewriting it.
  local line
  while IFS= read -r line; do
    [[ -n "$line" ]] || continue
    case "$line" in
      patched\ *) log_patch "frontend Linaria build: ${line#patched }" ;;
      manual\ *) printf '[PATCH] manual step: %s\n' "${line#manual }" ;;
    esac
  done < <(node "$foundation_root/tooling/scripts/frontend_linaria_patch.mjs" "$root")
}

# @since 0.0.1
patch_frontend_prerender() {
  local root="$target/frontend"
  [[ -d "$root" ]] || return 0
  command -v node >/dev/null 2>&1 || return 0

  # Paint the first screen from HTML and CSS instead of waiting for script
  # (docs/frontend_paint_performance_handover.md, P1). src/entry-server.tsx
  # seeds through the ordinary update, but vite.config.ts and src/main.tsx are
  # project-owned, so the plugin and the mountRoot swap are made in place by
  # frontend_prerender_patch.mjs. It is idempotent, and it reports a manual step
  # rather than editing an app that has grown its own Vite plugins or paints its
  # own markup inside #root — a prerender is only correct when the server and
  # the client render the same thing for a URL.
  local line
  while IFS= read -r line; do
    [[ -n "$line" ]] || continue
    case "$line" in
      patched\ *) log_patch "frontend prerender: ${line#patched }" ;;
      manual\ *) printf '[PATCH] manual step: %s\n' "${line#manual }" ;;
    esac
  done < <(node "$foundation_root/tooling/scripts/frontend_prerender_patch.mjs" "$root")
}

# @since 0.0.1
patch_native_shell() {
  local root="$target/native"
  [[ -d "$root" ]] || return 0
  command -v node >/dev/null 2>&1 || return 0

  # native/package.json and the three tauri*.conf.json files are create-mode, so
  # a template change never reaches an app that already exists. The before-
  # commands run from native/, and an app seeded before that was settled still
  # says `cd ../../frontend`, which walks one level past the frontend; Tauri's
  # mobile build phases also shell out to `npm run tauri`, which has to exist.
  # native_shell_patch.mjs makes both edits in place, touching nothing else —
  # frontendDist and any app-specific environment in the command survive.
  local line
  while IFS= read -r line; do
    [[ -n "$line" ]] || continue
    case "$line" in
      patched\ *) log_patch "native shell: ${line#patched }" ;;
      manual\ *) printf '[PATCH] manual step: %s\n' "${line#manual }" ;;
    esac
  done < <(node "$foundation_root/tooling/scripts/native_shell_patch.mjs" "$root")
}

# @since 0.0.1
patch_frontend_nginx_security_headers() {
  local file="$target/frontend/nginx.conf"
  [[ -f "$file" ]] || return 0

  # The frontend nginx template historically shipped with no security headers,
  # so a passive scan of the public web origin (served by this config, not the
  # Go API server) flags missing X-Content-Type-Options, X-Frame-Options and
  # HSTS. Inject the baseline set foundation now ships. CSP is deliberately not
  # added here (it must be tuned per-app). nginx drops inherited add_header in a
  # location that sets its own, so the block is repeated into the two locations
  # that add headers. Guarded on the nosniff header: no-op once applied, and a
  # skip on apps that already added their own headers so we never double them.
  grep -Fq 'X-Content-Type-Options' "$file" && return 0
  # Only patch the canonical scaffold shape; a diverged config is left untouched.
  grep -Fq 'index index.html;' "$file" || return 0

  local headers='    add_header X-Content-Type-Options "nosniff" always;
    add_header X-Frame-Options "DENY" always;
    add_header Referrer-Policy "strict-origin-when-cross-origin" always;
    add_header Strict-Transport-Security "max-age=31536000" always;'
  local loc_headers='        add_header X-Content-Type-Options "nosniff" always;
        add_header X-Frame-Options "DENY" always;
        add_header Referrer-Policy "strict-origin-when-cross-origin" always;
        add_header Strict-Transport-Security "max-age=31536000" always;'

  local before
  before="$(mktemp)"
  cp "$file" "$before"

  # server level (covers locations that do not set their own add_header)
  PATCH_REPLACE="$headers" perl -0pi -e 's/(\n    index index.html;\n)/$1\n$ENV{PATCH_REPLACE}\n/' "$file"
  # location / (the HTML documents a passive scan actually fetches)
  PATCH_REPLACE="$loc_headers" perl -0pi -e 's/(\n        add_header Cache-Control "no-cache";\n)/$1$ENV{PATCH_REPLACE}\n/' "$file"
  # location /assets/ (hashed subresources)
  PATCH_REPLACE="$loc_headers" perl -0pi -e 's/(\n        add_header Cache-Control "public, immutable";\n)/$1$ENV{PATCH_REPLACE}\n/' "$file"

  if ! cmp -s "$before" "$file"; then
    log_patch "frontend nginx adds baseline security headers: ${file#$target/}"
  fi
  rm -f "$before"
}

# @since 0.0.1
patch_env_example_hermes_warm_scopes() {
  local file="$target/.env.example"
  [[ -f "$file" ]] || return 0

  # HERMES_WARM_SCOPES lets the projected store warm scopes from Postgres at
  # startup so the projection gateway serves out-of-band (e.g. SQL-seeded) rows
  # instead of "projection not found". Keep the example in sync with the new
  # server-kit capability. Idempotent: skip if the key already exists.
  grep -q '^HERMES_WARM_SCOPES=' "$file" && return 0
  grep -q '^HERMES_INDEXED_FIELDS=' "$file" || return 0
  printf '# Projection scopes to warm from Postgres at startup so the projection gateway\n# serves out-of-band (e.g. SQL-seeded) rows. Comma-separated\n# "domain:collection:organization" triples.\nHERMES_WARM_SCOPES=\n' >> "$file"
  log_patch "env example adds HERMES_WARM_SCOPES: ${file#$target/}"
}

# @since 0.0.1
patch_startup_projection_warming() {
  local deps="$target/internal/startup/dependencies.go"
  local cfg="$target/internal/config/config.go"
  [[ -f "$deps" && -f "$cfg" ]] || return 0

  # Wire the projected store's WarmScope (shipped in server-kit) into startup so
  # the projection gateway serves out-of-band (e.g. SQL-seeded) rows instead of
  # "projection not found". This is an *additive* injection into project-owned
  # (create-mode) files, so it is heavily guarded: bail unless the file still has
  # the exact canonical scaffold shape and identifiers we depend on. A diverged
  # app is left untouched and can adopt the wiring by hand.
  grep -Fq 'deps.Projected = projected' "$deps" || return 0
  grep -Fq $'\nfunc initDatabase(' "$deps" || return 0
  grep -Fq 'cfg *config.Config' "$deps" || return 0
  grep -Fq 'kitLog :=' "$deps" || return 0
  grep -Fq 'server-kit/go/hermes' "$deps" || return 0
  grep -Fq 'HermesIndexedFields []string' "$cfg" || return 0
  grep -Fq 'HERMES_INDEXED_FIELDS' "$cfg" || return 0

  local touched=0

  # --- config.go: struct field + env load line ---
  if ! grep -Fq 'HermesWarmScopes' "$cfg"; then
    local before; before="$(mktemp)"; cp "$cfg" "$before"
    perl -0pi -e 's/(\tHermesIndexedFields \[\]string\n)/$1\t\/\/ HermesWarmScopes lists projection scopes to eagerly warm from the database\n\t\/\/ at startup so the projection gateway serves out-of-band (e.g. SQL-seeded)\n\t\/\/ rows instead of "projection not found". Each entry is\n\t\/\/ "domain:collection:organization"; empty organization is invalid.\n\tHermesWarmScopes []string\n/' "$cfg"
    perl -0pi -e 's/(HermesIndexedFields:\s*splitCSV\(getEnv\("HERMES_INDEXED_FIELDS"[^\n]*\n)/$1\t\tHermesWarmScopes: splitCSV(getEnv("HERMES_WARM_SCOPES", "")),\n/' "$cfg"
    if ! cmp -s "$before" "$cfg"; then
      touched=1
      log_patch "config adds HermesWarmScopes: ${cfg#$target/}"
    fi
    rm -f "$before"
  fi

  # --- dependencies.go: call site + helper function ---
  if ! grep -Fq 'warmProjectionScopes' "$deps"; then
    local before; before="$(mktemp)"; cp "$deps" "$before"

    # The helper uses strings.Split/TrimSpace; not every scaffold-era file
    # imports strings.
    if ! grep -Eq $'^\t"strings"$' "$deps"; then
      perl -0pi -e 's/(\n\t"fmt"\n)/$1\t"strings"\n/' "$deps"
    fi

    # Call site: warm right after the projected store is captured.
    perl -0pi -e 's/(\n\t\tdeps\.Projected = projected\n)/$1\t\twarmProjectionScopes(ctx, projected, cfg.HermesWarmScopes, kitLog)\n/' "$deps"

    # Helper function: insert immediately before initDatabase.
    local helper; helper="$(mktemp)"
    cat > "$helper" <<'GOEOF'
// warmProjectionScopes eagerly rebuilds the hermes hot partitions for the
// configured scopes so the projection gateway serves out-of-band (e.g.
// SQL-seeded) rows instead of "projection not found". Each scope is
// "domain:collection:organization". Warming failures are logged, not fatal:
// the projected store falls back to the database on read, and a warm scope is
// re-attempted lazily on the first read-through.
func warmProjectionScopes(ctx context.Context, projected *hermes.ProjectedRuntimeStore, scopes []string, log kitlogger.Logger) {
	for _, scope := range scopes {
		parts := strings.Split(scope, ":")
		if len(parts) != 3 {
			log.WarnContext(ctx, "skipping malformed hermes warm scope; want domain:collection:organization", "scope", scope)
			continue
		}
		domain, collection, organization := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
		if domain == "" || collection == "" || organization == "" {
			log.WarnContext(ctx, "skipping hermes warm scope with empty component", "scope", scope)
			continue
		}
		if err := projected.WarmScope(ctx, domain, collection, organization); err != nil {
			log.WarnContext(ctx, "failed to warm hermes projection scope; will warm lazily on first read",
				"domain", domain, "collection", collection, "organization", organization, "error", err)
			continue
		}
		log.InfoContext(ctx, "warmed hermes projection scope",
			"domain", domain, "collection", collection, "organization", organization)
	}
}

GOEOF
    HELPER="$helper" perl -0pi -e 'BEGIN{local $/; open(F,"<",$ENV{HELPER}) or die; $h=<F>; close F} s/\nfunc initDatabase\(/\n$h\nfunc initDatabase(/' "$deps"
    rm -f "$helper"

    if ! cmp -s "$before" "$deps"; then
      touched=1
      log_patch "startup wires projection warming: ${deps#$target/}"
    fi
    rm -f "$before"
  fi

  # gofmt the injected Go so the changes stay lint-clean (alignment/tabs).
  if [[ "$touched" -eq 1 ]] && command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$cfg" "$deps"
  fi
}

# @since 0.0.1
patch_startup_envelope_fallback() {
  local deps="$target/internal/startup/dependencies.go"
  local cfg="$target/internal/config/config.go"
  local env="$target/.env.example"
  [[ -f "$deps" && -f "$cfg" ]] || return 0

  # Wire the hardened EnvelopeTailer fallback (server-kit hermes) behind
  # HERMES_ENVELOPE_FALLBACK. Runs after patch_startup_projection_warming and
  # anchors on its output plus the canonical scaffold shape; a diverged app is
  # left untouched. All injections are symbol-guarded and idempotent.
  grep -Fq 'warmProjectionScopes' "$deps" || return 0
  grep -Fq 'HermesWarmScopes' "$cfg" || return 0
  grep -Fq 'deps.HealthChecker = initHealthChecker(deps.DB, deps.Redis)' "$deps" || return 0
  grep -Fq $'\nfunc initDatabase(' "$deps" || return 0
  grep -Fq 'rediskit "github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"' "$deps" || return 0
  # The injected helper passes deps.Redis as rediskit.Client; an app whose
  # Dependencies struct types Redis as a raw driver client would not compile.
  grep -Eq 'Redis[[:space:]]+rediskit\.Client' "$deps" || return 0
  grep -Fq 'getEnvBool' "$cfg" || return 0

  local touched=0

  # --- config.go: struct field + env load line ---
  if ! grep -Fq 'HermesEnvelopeFallback' "$cfg"; then
    local before; before="$(mktemp)"; cp "$cfg" "$before"
    perl -0pi -e 's/(\tHermesWarmScopes \[\]string\n)/$1\t\/\/ HermesEnvelopeFallback runs a hardened EnvelopeTailer per warm scope,\n\t\/\/ consuming canonical projection envelopes from Redis Streams\n\t\/\/ (hermes:projection:<domain>:<collection>:<organization>). It is the\n\t\/\/ fallback population path for producers that cannot share the Postgres\n\t\/\/ job queue the canonical RecordWorkerProcessor uses.\n\tHermesEnvelopeFallback bool\n/' "$cfg"
    perl -0pi -e 's/(\t*HermesWarmScopes:\s*splitCSV\(getEnv\("HERMES_WARM_SCOPES", ""\)\),\n)/$1\t\tHermesEnvelopeFallback: getEnvBool("HERMES_ENVELOPE_FALLBACK", false),\n/' "$cfg"
    if ! cmp -s "$before" "$cfg"; then
      touched=1
      log_patch "config adds HermesEnvelopeFallback: ${cfg#$target/}"
    fi
    rm -f "$before"
  fi

  # --- dependencies.go: os import + call site + helper ---
  if ! grep -Fq 'startProjectionEnvelopeFallback' "$deps"; then
    local before; before="$(mktemp)"; cp "$deps" "$before"

    if ! grep -Eq $'^\t"os"$' "$deps"; then
      perl -0pi -e 's/(\n\t"fmt"\n)/$1\t"os"\n/' "$deps"
    fi

    perl -0pi -e 's/(\n\tdeps\.HealthChecker = initHealthChecker\(deps\.DB, deps\.Redis\)\n)/\n\t\/\/ Fallback projection population: tail canonical projection envelopes from\n\t\/\/ Redis Streams for each warm scope. The canonical path is a\n\t\/\/ hermes.RecordWorkerProcessor on the River queue (durable, tx-coupled);\n\t\/\/ this tailer covers producers that cannot share the Postgres job queue.\n\tif cfg.HermesEnvelopeFallback && deps.Projected != nil \&\& deps.Redis != nil {\n\t\tstartProjectionEnvelopeFallback(ctx, deps.Projected, deps.Redis, cfg.HermesWarmScopes, kitLog)\n\t}\n$1/' "$deps"

    local helper; helper="$(mktemp)"
    cat > "$helper" <<'GOEOF'
// startProjectionEnvelopeFallback runs one hardened hermes.EnvelopeTailer per
// warm scope, consuming canonical projection envelopes
// (foundation.v1.RecordMutationBatch) from the Redis stream
// hermes:projection:<domain>:<collection>:<organization>. Poison envelopes are
// quarantined by the tailer, so only system errors (e.g. Redis down) surface
// here; each tailer restarts with a fixed backoff until ctx ends. WarmScope
// runs first so the partition is registered and seeded before deltas apply.
func startProjectionEnvelopeFallback(ctx context.Context, projected *hermes.ProjectedRuntimeStore, client rediskit.Client, scopes []string, log kitlogger.Logger) {
	consumer, err := os.Hostname()
	if err != nil || strings.TrimSpace(consumer) == "" {
		consumer = "envelope_fallback"
	}
	for _, scope := range scopes {
		parts := strings.Split(scope, ":")
		if len(parts) != 3 {
			continue // warmProjectionScopes already logged the malformed scope
		}
		domain, collection, organization := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
		if domain == "" || collection == "" || organization == "" {
			continue
		}
		if err := projected.WarmScope(ctx, domain, collection, organization); err != nil {
			log.WarnContext(ctx, "envelope fallback: warm before tail failed; skipping scope",
				"domain", domain, "collection", collection, "organization", organization, "error", err)
			continue
		}
		stream := "hermes:projection:" + domain + ":" + collection + ":" + organization
		source, err := hermes.NewRedisStreamEnvelopeSource(client, stream, "hermes_projection", consumer, "")
		if err != nil {
			log.WarnContext(ctx, "envelope fallback: source init failed", "stream", stream, "error", err)
			continue
		}
		projection := projected.ProjectionName(domain, collection, organization)
		tailer, err := hermes.NewEnvelopeTailer(projected.Store(), projection, source, hermes.TailerOptions{})
		if err != nil {
			log.WarnContext(ctx, "envelope fallback: tailer init failed", "projection", projection, "error", err)
			continue
		}
		log.InfoContext(ctx, "envelope fallback: tailing projection envelopes", "stream", stream, "projection", projection)
		go func() {
			for {
				err := tailer.Run(ctx)
				if ctx.Err() != nil {
					return
				}
				log.WarnContext(ctx, "envelope fallback: tailer stopped; restarting", "stream", stream, "error", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
		}()
	}
}

GOEOF
    HELPER="$helper" perl -0pi -e 'BEGIN{local $/; open(F,"<",$ENV{HELPER}) or die; $h=<F>; close F} s/\nfunc initDatabase\(/\n$h\nfunc initDatabase(/' "$deps"
    rm -f "$helper"

    if ! cmp -s "$before" "$deps"; then
      touched=1
      log_patch "startup wires envelope fallback tailers: ${deps#$target/}"
    fi
    rm -f "$before"
  fi

  # --- .env.example: document the flag ---
  if [[ -f "$env" ]] && ! grep -q '^HERMES_ENVELOPE_FALLBACK=' "$env" && grep -q '^HERMES_WARM_SCOPES=' "$env"; then
    perl -0pi -e 's/(^HERMES_WARM_SCOPES=[^\n]*\n)/$1# Fallback projection population: tail canonical projection envelopes from\n# Redis Streams (hermes:projection:<domain>:<collection>:<organization>) for\n# each warm scope. Canonical path is the RecordWorkerProcessor on the River\n# queue; enable this for producers that cannot share the Postgres job queue.\nHERMES_ENVELOPE_FALLBACK=false\n/m' "$env"
    log_patch "env example adds HERMES_ENVELOPE_FALLBACK: ${env#$target/}"
  fi

  if [[ "$touched" -eq 1 ]] && command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$cfg" "$deps"
  fi
}

# @since 0.0.1
patch_startup_snapshot_shadow() {
  local deps="$target/internal/startup/dependencies.go"
  local cfg="$target/internal/config/config.go"
  local env="$target/.env.example"
  [[ -f "$deps" && -f "$cfg" ]] || return 0

  # Wire the shadow-mode snapshot rollout (HERMES_SNAPSHOT_DIR ->
  # hermessnapshot.FileStore -> RuntimeStoreOptions.SnapshotStore). Anchored on
  # the exact canonical WrapRuntimeStore block; a diverged app is left
  # untouched. Symbol-guarded and idempotent.
  grep -Fq 'HermesWarmScopes []string' "$cfg" || return 0
  grep -Fq 'HERMES_WARM_SCOPES' "$cfg" || return 0
  grep -Fq '"github.com/nmxmxh/ovasabi_foundation/server-kit/go/hermes"' "$deps" || return 0

  local touched=0

  if ! grep -Fq 'HermesSnapshotDir' "$cfg"; then
    local before; before="$(mktemp)"; cp "$cfg" "$before"
    perl -0pi -e 's/(\tHermesWarmScopes \[\]string\n)/$1\t\/\/ HermesSnapshotDir enables the shadow-mode snapshot rollout: after every\n\t\/\/ source rebuild the projected store diffs and refreshes a durable snapshot\n\t\/\/ artifact under this directory (evidence counters in hermes runtime\n\t\/\/ stats). Empty disables the shadow lane. The served warm path never\n\t\/\/ changes: snapshots are compared and produced, not yet preferred.\n\tHermesSnapshotDir string\n/' "$cfg"
    perl -0pi -e 's/(\t*HermesWarmScopes:\s*splitCSV\(getEnv\("HERMES_WARM_SCOPES", ""\)\),\n)/$1\t\tHermesSnapshotDir: getEnv("HERMES_SNAPSHOT_DIR", ""),\n/' "$cfg"
    if ! cmp -s "$before" "$cfg"; then
      touched=1
      log_patch "config adds HermesSnapshotDir: ${cfg#$target/}"
    fi
    rm -f "$before"
  fi

  if ! grep -Fq 'hermessnapshot' "$deps"; then
    local before; before="$(mktemp)"; cp "$deps" "$before"
    perl -0pi -e 's/(\t"github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/hermes"\n)/$1\t"github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/hermessnapshot"\n/' "$deps"
    perl -0pi -e 's/\tprojected, err := hermes\.WrapRuntimeStore\(db, hermes\.RuntimeStoreOptions\{\n\t\tIndexedFields:      cfg\.HermesIndexedFields,\n\t\tMaxRecordsPerScope: cfg\.HermesMaxRecords,\n\t\tMaxBytesPerScope:   cfg\.HermesMaxBytes,\n\t\}\)\n/\tstoreOpts := hermes.RuntimeStoreOptions{\n\t\tIndexedFields:      cfg.HermesIndexedFields,\n\t\tMaxRecordsPerScope: cfg.HermesMaxRecords,\n\t\tMaxBytesPerScope:   cfg.HermesMaxBytes,\n\t}\n\t\/\/ Shadow-mode snapshot rollout: with a snapshot directory configured, every\n\t\/\/ source rebuild diffs and refreshes a durable artifact (evidence counters\n\t\/\/ in hermes runtime stats). The served warm path is unchanged.\n\tif dir := strings.TrimSpace(cfg.HermesSnapshotDir); dir != "" {\n\t\tsnaps, err := hermessnapshot.NewFileStore(dir)\n\t\tif err != nil {\n\t\t\tdb.Close()\n\t\t\treturn nil, nil, fmt.Errorf("init hermes snapshot store: %w", err)\n\t\t}\n\t\tstoreOpts.SnapshotStore = snaps\n\t}\n\tprojected, err := hermes.WrapRuntimeStore(db, storeOpts)\n/' "$deps"
    if grep -Fq 'storeOpts.SnapshotStore' "$deps" && ! cmp -s "$before" "$deps"; then
      touched=1
      log_patch "startup wires shadow-mode snapshot store: ${deps#$target/}"
    else
      # WrapRuntimeStore block diverged: revert the import-only change.
      cp "$before" "$deps"
    fi
    rm -f "$before"
  fi

  if [[ -f "$env" ]] && ! grep -q '^HERMES_SNAPSHOT_DIR=' "$env" && grep -q '^HERMES_ENVELOPE_FALLBACK=' "$env"; then
    perl -0pi -e 's/(^HERMES_ENVELOPE_FALLBACK=[^\n]*\n)/$1# Shadow-mode snapshot rollout: with a directory set, every source rebuild\n# diffs and refreshes a durable snapshot artifact (evidence counters in hermes\n# runtime stats). Served warm path unchanged; empty disables.\nHERMES_SNAPSHOT_DIR=\n/m' "$env"
    log_patch "env example adds HERMES_SNAPSHOT_DIR: ${env#$target/}"
  fi

  if [[ "$touched" -eq 1 ]] && command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$cfg" "$deps"
  fi
}

# @since 0.0.1
patch_worker_engine_canonical() {
  local main="$target/cmd/worker/main.go"
  local reg="$target/internal/worker/registry.go"
  [[ -f "$main" && -f "$reg" ]] || return 0

  # Resolve the worker drift: the foundation worker.Engine becomes the
  # canonical seam. Worker main gains the engine (bridged onto the existing
  # river bundle via AddToWorkers); the registry gains the RegisterProcessors
  # seam, projection dependencies, and the projection queue. All transforms are
  # anchored on the canonical scaffold shape and symbol-guarded; app-custom
  # river.Worker registrations and Dependencies fields are preserved verbatim.
  local touched=0

  # --- internal/worker/registry.go (additive) ---
  local skip_reg=0
  grep -Eq 'Config[[:space:]]+\*config\.Config' "$reg" || skip_reg=1
  grep -Fq '"scheduled_maintenance"' "$reg" || skip_reg=1
  grep -Fq '"github.com/jackc/pgx/v5/pgxpool"' "$reg" || skip_reg=1
  if [[ "$skip_reg" -eq 0 ]] && ! grep -Fq 'RegisterProcessors' "$reg"; then
    local before; before="$(mktemp)"; cp "$reg" "$before"

    perl -0pi -e 's/(\t"github.com\/jackc\/pgx\/v5\/pgxpool"\n)/$1\t"github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/hermes"\n\tworkerkit "github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/worker"\n/' "$reg"
    perl -0pi -e 's/(\tConfig[ \t]+\*config\.Config\n)/$1\t\/\/ Projected + ProjectionFetch arm the canonical hermes record-projection\n\t\/\/ processor: repos enqueue hermes.NewRecordProjectionJob in their command\n\t\/\/ transactions, and the processor resolves committed rows through\n\t\/\/ ProjectionFetch (read-back from your normalized tables) into the\n\t\/\/ projected store. Leave nil until the app wires its fetcher.\n\tProjected       *hermes.ProjectedRuntimeStore\n\tProjectionFetch hermes.RecordFetcher\n/' "$reg"
    perl -0pi -e 's/(\n\/\/ DefaultQueueConfig returns queue configuration for River\.)/\n\/\/ RegisterProcessors registers foundation worker.Processor implementations on\n\/\/ the engine; they bridge onto the river bundle via engine.AddToWorkers. This\n\/\/ is the canonical seam for foundation-shaped jobs - raw river.Worker\n\/\/ registrations in RegisterAll coexist on the same client.\nfunc RegisterProcessors(engine *workerkit.Engine, deps *Dependencies) {\n\tif engine == nil || deps == nil {\n\t\treturn\n\t}\n\tif deps.Projected != nil \&\& deps.ProjectionFetch != nil {\n\t\tif processor, err := hermes.NewRecordProjectionProcessor(deps.Projected, deps.ProjectionFetch); err == nil {\n\t\t\t_ = engine.Register(processor)\n\t\t}\n\t}\n}\n$1/' "$reg"
    perl -0pi -e 's/(\t\t"scheduled_maintenance":\s*\{MaxWorkers: envInt\("QUEUE_WORKERS_SCHEDULED", 2\)\},\n)/$1\t\thermes.RecordProjectionQueue: {MaxWorkers: envInt("QUEUE_WORKERS_PROJECTION", 4)},\n/' "$reg"

    if grep -Fq 'func RegisterProcessors' "$reg" && grep -Fq 'hermes.RecordProjectionQueue' "$reg"; then
      touched=1
      log_patch "worker registry gains processor seam: ${reg#$target/}"
    else
      cp "$before" "$reg"
    fi
    rm -f "$before"
  fi

  # --- cmd/worker/main.go ---
  local skip_main=0
  grep -Fq 'workers := river.NewWorkers()' "$main" || skip_main=1
  grep -Fq 'worker.RegisterAll(workers, &worker.Dependencies{' "$main" || skip_main=1
  grep -Eq 'Queues:[[:space:]]+worker\.DefaultQueueConfig\(cfg\),' "$main" || skip_main=1
  # Main references worker.RegisterProcessors: only transform once the registry
  # carries the seam (patched below on the first pass, so main lands on the
  # second guard evaluation in the same run via the reordering that follows).
  grep -Fq 'RegisterProcessors' "$reg" || skip_main=1
  # Apps rename the logger variable (log vs logger); detect it from the
  # canonical river-client error line so injected code compiles either way.
  local logvar
  logvar="$(perl -ne 'if (/(\w+)\.Error\("failed to initialize River client"/) { print $1; exit }' "$main")"
  [[ -n "$logvar" ]] || skip_main=1
  if [[ "$skip_main" -eq 0 ]] && ! grep -Fq 'AddToWorkers' "$main"; then
    local before; before="$(mktemp)"; cp "$main" "$before"

    export LOGVAR="$logvar"
    perl -0pi -e 's/(\t"github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/database"\n)/$1\tworkerkit "github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/worker"\n/' "$main"
    # Lift the Dependencies literal into a variable (app-custom fields kept
    # verbatim in the captured middle) and append the engine block.
    perl -0pi -e 's/\tworkers := river\.NewWorkers\(\)\n\tworker\.RegisterAll\(workers, &worker\.Dependencies\{\n(.*?)\n\t\}\)\n/\tworkers := river.NewWorkers()\n\tdeps := &worker.Dependencies{\n$1\n\t}\n\tworker.RegisterAll(workers, deps)\n\n\t\/\/ Foundation worker engine: the canonical seam for Processor-based jobs\n\t\/\/ (e.g. the hermes record-projection processor). Engine processors bridge\n\t\/\/ onto the same river bundle as the raw river.Worker registrations above,\n\t\/\/ and the engine is the EnqueueTx\/Enqueue surface for foundation jobs.\n\tengine := workerkit.NewEngine(nil, $ENV{LOGVAR})\n\tworker.RegisterProcessors(engine, deps)\n\tif err := engine.AddToWorkers(workers); err != nil {\n\t\t$ENV{LOGVAR}.Error("failed to bridge engine processors onto river", "error", err)\n\t\tos.Exit(1)\n\t}\n/s' "$main"
    perl -0pi -e 's/(\t\tQueues:[ \t]+)worker\.DefaultQueueConfig\(cfg\),/$1engine.RiverQueueConfig(worker.DefaultQueueConfig(cfg)),/' "$main"
    perl -0pi -e 's/(\triverClient, err := river\.NewClient\(riverpgxv5\.New\(dbPool\), &river\.Config\{\n.*?\n\t\}\)\n\tif err != nil \{\n\t\t$ENV{LOGVAR}\.Error\("failed to initialize River client", "error", err\)\n\t\tos\.Exit\(1\)\n\t\}\n)/$1\tengine.SetRiverClient(riverClient, dbPool)\n/s' "$main"

    if grep -Fq 'engine.SetRiverClient(riverClient, dbPool)' "$main" && grep -Fq 'worker.RegisterProcessors(engine, deps)' "$main"; then
      touched=1
      log_patch "worker main binds foundation engine: ${main#$target/}"
    else
      cp "$before" "$main"
    fi
    rm -f "$before"
  fi

  if [[ -f "$main" ]] && ! grep -Fq 'ResyncRiverJobSequence' "$main" && grep -Fq 'database.NewRiverPool' "$main"; then
    local logvar
    logvar="$(perl -ne 'if (/(\w+)\.Error\("failed to initialize River client"/) { print $1; exit }' "$main")"
    [[ -n "$logvar" ]] || logvar="log"
    export LOGVAR="$logvar"
    perl -0pi -e 's/(\tlog\.Info\("database connected"\)\n)/$1\n\tif resyncErr := database.ResyncRiverJobSequence(context.Background(), riverPool); resyncErr != nil {\n\t\t$ENV{LOGVAR}.Warn("unable to resynchronize river_job sequence", "error", resyncErr)\n\t}\n/' "$main"
    if grep -Fq 'ResyncRiverJobSequence' "$main"; then
      touched=1
      log_patch "worker main resynchronizes river_job sequence: ${main#$target/}"
    fi
  fi


  # --- internal/startup/dependencies.go (additive, canonical apps only) ---
  local deps_file="$target/internal/startup/dependencies.go"
  if [[ -f "$deps_file" ]] && ! grep -Fq 'initWorkerEngine' "$deps_file" \
    && grep -Fq 'warmProjectionScopes' "$deps_file" \
    && grep -Fq 'deps.HealthChecker = initHealthChecker(deps.DB, deps.Redis)' "$deps_file" \
    && grep -Eq 'FrameRouter[[:space:]]+\*grpcsvc\.Router' "$deps_file" \
    && grep -Fq '"github.com/nmxmxh/ovasabi_foundation/server-kit/go/resilience"' "$deps_file" \
    && grep -Eq '^\t"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"$' "$deps_file"; then
    local before; before="$(mktemp)"; cp "$deps_file" "$before"

    perl -0pi -e 's/(\t"github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/resilience"\n)/$1\tworkerkit "github.com\/nmxmxh\/ovasabi_foundation\/server-kit\/go\/worker"\n\t"github.com\/riverqueue\/river"\n\t"github.com\/riverqueue\/river\/riverdriver\/riverpgxv5"\n/' "$deps_file"
    perl -0pi -e 's/(\n\/\/ Dependencies holds all initialized dependencies\n)/\n\/\/ ProjectionFetcher is the app'"'"'s read-back seam for the canonical hermes\n\/\/ record-projection processor: given a record identity, return its committed\n\/\/ data from the app'"'"'s normalized tables (Data keys = the column names your\n\/\/ projection consumers read). Assign it from an app-owned file in this package\n\/\/ (e.g. projection_fetcher.go) before InitDependencies runs; while nil the\n\/\/ projection processor is not registered and the worker engine is insert-only.\nvar ProjectionFetcher hermes.RecordFetcher\n$1/' "$deps_file"
    perl -0pi -e 's/(\tFrameRouter[ \t]+\*grpcsvc\.Router\n)/$1\t\/\/ WorkerEngine is the canonical job seam: repos EnqueueTx foundation jobs\n\t\/\/ (e.g. hermes projection jobs) in their command transactions, and - when\n\t\/\/ ProjectionFetcher is assigned - this process works the projection queue\n\t\/\/ so hot applies (and their WS deltas) happen in the serving process.\n\tWorkerEngine *workerkit.Engine\n/' "$deps_file"
    perl -0pi -e 's/(\n\tdeps\.HealthChecker = initHealthChecker\(deps\.DB, deps\.Redis\)\n)/\n\t\/\/ Canonical worker engine: EnqueueTx surface for foundation jobs and - when\n\t\/\/ the app assigns ProjectionFetcher - the in-process worker for the hermes\n\t\/\/ projection queue, so hot applies fan WS deltas out of the serving process.\n\tif deps.Projected != nil {\n\t\tengine, stopWorkers, err := initWorkerEngine(ctx, deps.Projected, kitLog)\n\t\tif err != nil {\n\t\t\tkitLog.WarnContext(ctx, "worker engine unavailable; foundation job enqueue disabled", "error", err)\n\t\t} else {\n\t\t\tdeps.WorkerEngine = engine\n\t\t\tif stopWorkers != nil {\n\t\t\t\tcleanups = append(cleanups, stopWorkers)\n\t\t\t}\n\t\t}\n\t}\n$1/' "$deps_file"

    local helper; helper="$(mktemp)"
    cat > "$helper" <<'GOEOF'
// initWorkerEngine builds the canonical foundation worker engine over the
// projected store's Postgres pool. With ProjectionFetcher assigned, the hermes
// record-projection processor registers and this process works the projection
// queue (river client started; stopped via the returned cleanup). Without it,
// the engine is insert-only: EnqueueTx works, and a separate worker binary —
// which bridges the same processors via engine.AddToWorkers — executes jobs.
func initWorkerEngine(ctx context.Context, projected *hermes.ProjectedRuntimeStore, log kitlogger.Logger) (*workerkit.Engine, func(context.Context), error) {
	pg, ok := projected.Base().(*database.PostgresDB)
	if !ok || pg.Pool() == nil {
		return nil, nil, fmt.Errorf("worker engine requires the postgres driver")
	}
	pool := pg.Pool()

	engine := workerkit.NewEngine(nil, log)
	registered := false
	if ProjectionFetcher != nil {
		processor, err := hermes.NewRecordProjectionProcessor(projected, ProjectionFetcher)
		if err != nil {
			return nil, nil, fmt.Errorf("init projection processor: %w", err)
		}
		if err := engine.Register(processor); err != nil {
			return nil, nil, fmt.Errorf("register projection processor: %w", err)
		}
		registered = true
	}

	riverCfg := &river.Config{}
	workerkit.ApplyRetentionPolicy(riverCfg, workerkit.RetentionPolicyForTier(workerkit.RetentionTierHighFrequency))
	if registered {
		workers := river.NewWorkers()
		if err := engine.AddToWorkers(workers); err != nil {
			return nil, nil, err
		}
		riverCfg.Workers = workers
		riverCfg.Queues = engine.RiverQueueConfig(nil)
	}
	client, err := river.NewClient(riverpgxv5.New(pool), riverCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("init river client: %w", err)
	}
	engine.SetRiverClient(client, pool)

	if !registered {
		return engine, nil, nil // insert-only: nothing to start or stop
	}
	if err := database.WaitForRiverTableReady(ctx, pool, 30*time.Second); err != nil {
		return nil, nil, fmt.Errorf("wait for river_job table: %w", err)
	}
	if err := client.Start(ctx); err != nil {
		return nil, nil, fmt.Errorf("start river client: %w", err)
	}
	stop := func(cleanupCtx context.Context) {
		if err := client.Stop(cleanupCtx); err != nil {
			log.ErrorContext(cleanupCtx, "failed to stop river client", "error", err)
		}
	}
	return engine, stop, nil
}

GOEOF
    HELPER="$helper" perl -0pi -e 'BEGIN{local $/; open(F,"<",$ENV{HELPER}) or die; $h=<F>; close F} s/\n\/\/ warmProjectionScopes eagerly/\n$h\n\/\/ warmProjectionScopes eagerly/' "$deps_file"
    rm -f "$helper"

    if grep -Fq 'func initWorkerEngine' "$deps_file" && grep -Fq 'WorkerEngine *workerkit.Engine' "$deps_file"; then
      touched=1
      log_patch "startup binds canonical worker engine: ${deps_file#$target/}"
    else
      cp "$before" "$deps_file"
    fi
    rm -f "$before"
  fi

  if [[ "$touched" -eq 1 ]] && command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$main" "$reg" 2>/dev/null
    [[ -f "$deps_file" ]] && gofmt -w "$deps_file" 2>/dev/null
  fi
}

# @since 0.0.1
patch_river_retention_config() {
  local changed
  changed="$(python3 "$foundation_root/tooling/scripts/river_retention_patch.py" "$target")" || return 1
  while IFS= read -r file; do
    [[ -n "$file" ]] && log_patch "River retention configuration: $file"
  done <<< "$changed"
  return 0
}

# @since 0.0.1
patch_compose_stop_grace_period() {
  local compose="$target/docker-compose.yml"
  [[ -f "$compose" ]] || return 0
  if grep -Fq 'stop_grace_period:' "$compose"; then
    return 0
  fi
  if grep -q 'container_name:.*-server' "$compose"; then
    perl -0pi -e 's/(container_name:.*-server\n)/$1    stop_grace_period: 15s\n/' "$compose"
    log_patch "Docker Compose server service added stop_grace_period: 15s: ${compose#$target/}"
  fi
}

# Push notifications run through Foundation's sw-push.js, which sw.js loads
# with importScripts after the app's sw-push-themes.js. sw.js is create-mode,
# so existing apps get the line here. A worker that already handles 'push' has
# its own notification code: adopting sw-push.js there means moving its rules
# into themes, so it is reported rather than double-handled. The PUSH_ONLY
# guard lets development register the worker for push without its caching.
# @since 0.0.1
patch_service_worker_push() {
  local worker="$target/frontend/public/sw.js"
  [[ -f "$worker" ]] || return 0
  if grep -Eq "addEventListener\(['\"]push['\"]" "$worker"; then
    printf '[PATCH] manual step: %s has its own push handler; move its rules into sw-push-themes.js and load sw-push.js\n' "${worker#$target/}"
    return 0
  fi
  if ! grep -Fq 'PUSH_ONLY' "$worker" && grep -Fq "if (request.method !== 'GET') return" "$worker" \
    && grep -Fq 'const isSameOrigin = (url) => url.origin === self.location.origin' "$worker"; then
    perl -0pi -e "s/(const isSameOrigin = \(url\) => url\.origin === self\.location\.origin\n)/\$1\n\/\/ Registered as \/sw.js?mode=push in development: notifications only, so the\n\/\/ dev server's modules are never served from this cache.\nconst PUSH_ONLY = new URL(self.location.href).searchParams.get('mode') === 'push'\n/; s/if \(request\.method !== 'GET'\) return/if (PUSH_ONLY || request.method !== 'GET') return/" "$worker"
    if grep -Fq 'PUSH_ONLY ||' "$worker"; then
      log_patch "service worker skips caching when registered for push only: ${worker#$target/}"
    fi
  fi
  if ! grep -Fq "sw-push.js" "$worker"; then
    printf "\n// Push notifications: Foundation's handler (sw-push.js, updated with\n// Foundation) shows them in the themes this app sets in sw-push-themes.js.\nimportScripts('/sw-push-themes.js', '/sw-push.js')\n" >>"$worker"
    log_patch "service worker loads Foundation push notifications: ${worker#$target/}"
  fi
}

# The frontend build precompresses its assets (frontend-kit precompress-static.mjs)
# and nginx serves the copies through brotli_static and gzip_static, so a request
# costs a file read instead of a compression. Brotli 11 is about 11 percent smaller
# than on-the-fly brotli 6 (docs/foundation_benchmarks.md). The Dockerfile step is
# added only where the build copies frontend-kit source, or the script would be
# missing from the image and the build would fail.
# @since 0.0.1
patch_static_precompression() {
  local dockerfile="$target/Dockerfile"
  local nginx="$target/config/nginx.conf"
  local step='RUN node foundation/frontend-kit/ts/scripts/precompress-static.mjs frontend/dist'
  if [[ -f "$dockerfile" ]] && ! grep -Fq 'precompress-static.mjs' "$dockerfile" \
    && grep -Eq '^COPY foundation/frontend-kit/ts \./foundation/frontend-kit/ts' "$dockerfile" \
    && grep -Eq '^RUN cd frontend && .*npm run build[[:space:]]*$' "$dockerfile"; then
    export PRECOMPRESS_STEP="$step"
    perl -0pi -e 's/(^RUN cd frontend && [^\n]*npm run build[ \t]*\n)/$1\n# Precompress the built assets once, so nginx serves them through brotli_static\n# and gzip_static instead of compressing on every request.\n$ENV{PRECOMPRESS_STEP}\n/m' "$dockerfile"
    if grep -Fq 'precompress-static.mjs' "$dockerfile"; then
      log_patch "Dockerfile precompresses frontend assets at build: ${dockerfile#$target/}"
    fi
  fi
  if [[ -f "$nginx" ]] && ! grep -Eq '^[[:space:]]*gzip_static[[:space:]]' "$nginx" \
    && grep -Eq '^[[:space:]]*gzip on;' "$nginx"; then
    perl -0pi -e 's/^([ \t]*)gzip on;\n/$1gzip on;\n$1# Serve the .gz copies the frontend build writes.\n$1gzip_static on;\n/m' "$nginx"
    if grep -Eq '^[[:space:]]*gzip_static on;' "$nginx"; then
      log_patch "nginx serves precompressed .gz assets: ${nginx#$target/}"
    fi
  fi
}

# Browser TCP connections end in the frontend (or, without it, the server)
# container. Linux restarts slow start after an idle gap, so a WebSocket push
# after a quiet period pays extra round trips: on typical 4G a 269 KB push went
# from 162 ms to 336 ms (docs/foundation_benchmarks.md, frame tuning). The
# sysctl is namespaced and reversible, so every Docker host accepts it; BBR is
# a host setting and stays out of Compose (ops/README.md).
# @since 0.0.1
patch_compose_tcp_idle_restart() {
  local compose="$target/docker-compose.yml"
  [[ -f "$compose" ]] || return 0
  local changed
  changed="$(python3 - "$compose" <<'PY'
import re, sys

path = sys.argv[1]
lines = open(path).read().split("\n")
SETTING = "net.ipv4.tcp_slow_start_after_idle"
service = re.compile(r"^  [A-Za-z0-9_.-]+:\s*$")
out, i, changed = [], 0, []
while i < len(lines):
    if not service.match(lines[i]):
        out.append(lines[i]); i += 1; continue
    end = i + 1
    while end < len(lines) and (lines[end] == "" or lines[end].startswith("   ")):
        end += 1
    block = lines[i:end]
    name = next((l for l in block if "container_name:" in l), "")
    role = "frontend" if name.rstrip().endswith("-frontend") else "server" if name.rstrip().endswith("-server") else ""
    if role and not any(SETTING in l for l in block):
        sysctls = next((k for k, l in enumerate(block) if l.strip() == "sysctls:"), None)
        if sysctls is not None:
            listed = sysctls + 1 < len(block) and block[sysctls + 1].lstrip().startswith("- ")
            entry = f"      - {SETTING}=0" if listed else f"      {SETTING}: 0"
            block.insert(sysctls + 1, entry)
        else:
            at = next(k for k, l in enumerate(block) if "container_name:" in l) + 1
            block[at:at] = ["    sysctls:", f"      {SETTING}: 0"]
        changed.append(role)
    out.extend(block); i = end
if changed:
    open(path, "w").write("\n".join(out))
print(" ".join(changed))
PY
)" || return 1
  if [[ -n "$changed" ]]; then
    log_patch "Docker Compose keeps the TCP window across idle gaps ($changed): ${compose#$target/}"
  fi
}

# @since 0.0.1
patch_river_table_readiness_gate() {
  local main="$target/cmd/worker/main.go"

  # The pool is read out of the file rather than assumed, the same way the
  # logger variable already is.
  #
  # This used to inject a literal `riverPool`, which only some projects declare:
  # the template opens a dedicated River pool, but a project scaffolded before
  # that runs River on its single dbPool. Five of eleven fleet projects were
  # left with a reference to an undeclared riverPool in cmd/worker/main.go, and
  # since the guard below is "have we already injected WaitForRiverTableReady",
  # the broken line satisfied it and nothing ever came back.
  #
  # riverpgxv5.New(...) names the pool River itself runs on, which is exactly
  # the pool whose river_job table we are waiting on — so it is both the safe
  # answer and the correct one.
  local riverpool
  riverpool="$(perl -ne 'if (/riverpgxv5\.New\((\w+)\)/) { print $1; exit }' "$main" 2>/dev/null)"
  [[ -n "$riverpool" ]] || riverpool="riverPool"

  # Repair pass for files already carrying the undeclared reference.
  if [[ -f "$main" ]] \
    && grep -Fq 'WaitForRiverTableReady(ctx, riverPool,' "$main" \
    && ! grep -qE '(^|[^A-Za-z0-9_])riverPool[[:space:]]*(,[[:space:]]*[A-Za-z0-9_]+)?[[:space:]]*:=' "$main" \
    && [[ "$riverpool" != "riverPool" ]]; then
    replace_in_file "$main" 'WaitForRiverTableReady(ctx, riverPool,' "WaitForRiverTableReady(ctx, $riverpool," "worker main points river readiness at the pool River uses"
  fi

  if [[ -f "$main" ]] && ! grep -Fq 'WaitForRiverTableReady' "$main" && grep -Fq 'riverClient.Start(ctx)' "$main"; then
    local logvar
    logvar="$(perl -ne 'if (/(\w+)\.Error(?:Context)?\((?:ctx,\s*)?"failed to start River client"/) { print $1; exit }' "$main")"
    [[ -n "$logvar" ]] || logvar="log"
    export LOGVAR="$logvar"
    export RIVERPOOL="$riverpool"
    perl -0pi -e 's/(\t\/\/ Start River Client\n\tif err := riverClient\.Start\(ctx\); err != nil \{\n)/\t\/\/ Wait for River tables to be ready before starting queue polling\n\tif err := database.WaitForRiverTableReady(ctx, $ENV{RIVERPOOL}, 30*time.Second); err != nil {\n\t\t$ENV{LOGVAR}.ErrorContext(ctx, "river_job table not ready", "error", err)\n\t\tos.Exit(1)\n\t}\n\n$1/' "$main"
    if grep -Fq 'WaitForRiverTableReady' "$main"; then
      log_patch "worker main gates startup on river_job readiness: ${main#$target/}"
    fi
  fi

  local deps_file="$target/internal/startup/dependencies.go"
  if [[ -f "$deps_file" ]] && ! grep -Fq 'WaitForRiverTableReady' "$deps_file" && grep -Fq 'client.Start(ctx)' "$deps_file"; then
    perl -0pi -e 's/(\tif err := client\.Start\(ctx\); err != nil \{\n)/\tif err := database.WaitForRiverTableReady(ctx, pool, 30*time.Second); err != nil {\n\t\treturn nil, nil, fmt.Errorf("wait for river_job table: %w", err)\n\t}\n$1/' "$deps_file"
    if grep -Fq 'WaitForRiverTableReady' "$deps_file"; then
      log_patch "startup dependencies gates worker engine on river_job readiness: ${deps_file#$target/}"
    fi
  fi
}

# @since 0.0.1
patch_redundant_foundation_test_files() {
  local foundation_root="$target/foundation"
  [[ -d "$foundation_root" ]] || return 0

  local relative
  local removed=0
  # Includes the 2026-07-16 TE-42 mirror consolidation: fragment test files
  # folded into their source file's mirror (foo.go -> foo_test.go). Stale
  # copies left behind by non-mirror syncs would redeclare the moved tests and
  # break the vendored module's compile.
  local retired=(
    server-kit/go/bulk/capabilities_probed_test.go
    server-kit/go/bulk/manager_filerange_test.go
    server-kit/go/database/connect_test.go
    server-kit/go/database/pool_options_test.go
    server-kit/go/events/coverage_edges_test.go
    server-kit/go/events/envelope_binary_test.go
    server-kit/go/events/envelope_correlation_test.go
    server-kit/go/events/envelope_edges_test.go
    server-kit/go/events/object_test.go
    server-kit/go/extension/value_branches_test.go
    server-kit/go/extension/value_convert_test.go
    server-kit/go/extension/value_coverage_test.go
    server-kit/go/graceful/emitters_edge_test.go
    server-kit/go/hermes/columnar_extra_test.go
    server-kit/go/hermes/contract_extra_test.go
    server-kit/go/hermes/coverage_extra_test.go
    server-kit/go/hermes/drift_extra_test.go
    server-kit/go/hermes/helpers_extra_test.go
    server-kit/go/hermes/indexes_extra_test.go
    server-kit/go/hermes/state_store_extra_test.go
    server-kit/go/hermes/store_observer_test.go
    server-kit/go/hermes/test_record_data_test.go
    server-kit/go/hermessnapshot/filestore_errors_test.go
    server-kit/go/httpserver/dispatch_test.go
    server-kit/go/httpserver/protobuf_dispatch_test.go
    server-kit/go/httpserver/residual_test.go
    server-kit/go/httpserver/server_extra_test.go
    server-kit/go/httpserver/server_internal_test.go
    server-kit/go/httpserver/server_operational_test.go
    server-kit/go/httpserver/server_rbac_test.go
    server-kit/go/httpserver/smoke_test.go
    server-kit/go/httpserver/websocket_decode_test.go
    server-kit/go/httpserver/websocket_lifecycle_test.go
    server-kit/go/httpserver/websocket_metrics_test.go
    server-kit/go/logger/coverage_edges_test.go
    server-kit/go/projectiongw/coverage_test.go
    server-kit/go/projectiongw/encode_frame_test.go
    server-kit/go/projectiongw/residual_test.go
    server-kit/go/protoapi/binding_branches_test.go
    server-kit/go/protoapi/binding_scalar_test.go
    server-kit/go/servicebacked/gate_residual_test.go
    server-kit/go/worker/conformance_trace_test.go
  )

  for relative in "${retired[@]}"; do
    if [[ -f "$foundation_root/$relative" ]]; then
      rm -f "$foundation_root/$relative"
      removed=$((removed + 1))
    fi
  done
  if [[ "$removed" -gt 0 ]]; then
    log_patch "removed $removed retired Foundation overflow test files"
  fi
}

# internal/config/config.go is create-mode, so a template fix never reaches a
# project that has already been scaffolded. This carries the weak-secret
# denylist across that boundary, because the gap it closes is a published
# signing key: validation rejected an empty JWT_SECRET in production while the
# compose fallback guaranteed the value was never empty.
#
# @since 0.0.1
# patch_config_test_shape keeps internal/config tests compilable in every project.
#
# config_test.go is force-managed but used to test the scaffold-shaped
# config.go (validateSecurity, knownWeakJWTSecrets, a two-value Load). Nine of
# twelve fleet projects own a diverged config.go, so the foundation-owned test
# did not compile there. The shape-specific tests now live in
# config_security_test.go (create-mode). This patch:
#   1. replaces a stale config_test.go only when it holds nothing but the
#      foundation's own tests (no project-added test is ever lost);
#   2. declines the security seed through .foundation-seeds.ignore when
#      config.go lacks a symbol those tests call, and removes the seeded copy
#      only when it is still byte-identical to the template.
# patch_frontend_tsconfig_shared_base moves app frontends onto the shared base.
#
# tsconfig.app.json and tsconfig.node.json are force-managed, so ordinary
# updates never rewrite them. Apps targeted ES2020 while foundation packages,
# compiled from source by every app build, targeted ES2022; a replaceAll in
# runtime-transport then broke pronto and chowdash deploys. The new template
# extends ../foundation/tooling/tsconfig/{dom,base}.json, so language level
# has one source. A file is replaced only when it is byte-identical to a stock
# template (sha256 below); a customised file gets a warning, never an overwrite.
# @since 0.0.1
patch_frontend_tsconfig_shared_base() {
  local fe="$target/frontend"
  [[ -d "$fe" ]] || return 0
  local tpl="$foundation_root/templates/frontend"
  local name stock_sha current_sha
  for name in tsconfig.app.json tsconfig.node.json; do
    [[ -f "$fe/$name" ]] || continue
    grep -Fq 'foundation/tooling/tsconfig/' "$fe/$name" && continue
    case "$name" in
      tsconfig.app.json) stock_sha="9baaea82409a3560e5fd2fa9a4fb17c5f3f79d4238ac77d81291bd709bf9aa84" ;;
      tsconfig.node.json) stock_sha="08793fea097aafbaa30af30c8a35496f5668359dc5d3a542a4cbd6b2c8518938" ;;
    esac
    current_sha="$(shasum -a 256 "$fe/$name" 2>/dev/null | cut -c1-64 || sha256sum "$fe/$name" | cut -c1-64)"
    if [[ "$current_sha" == "$stock_sha" ]]; then
      cp "$tpl/$name" "$fe/$name"
      log_patch "frontend/$name extends the shared foundation tsconfig base"
    else
      echo "[WARN] frontend/$name is customised; make it extend ../foundation/tooling/tsconfig/ by hand"
    fi
  done

  # A standalone root tsconfig.json (an older scaffold shape) makes `tsc -b`
  # build src with its own options: old target, no preserveSymlinks, so foundation
  # packages resolve react/vite from foundation/ and fail. Replace it with the
  # references stub only when it carries nothing project-specific.
  local root="$fe/tsconfig.json"
  if [[ -f "$root" && -f "$fe/tsconfig.app.json" ]] && ! grep -Fq '"references"' "$root" \
    && grep -Fq 'foundation/tooling/tsconfig/' "$fe/tsconfig.app.json" \
    && node -e '
      const c = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"));
      const known = new Set(["target","useDefineForClassFields","lib","module","skipLibCheck","moduleResolution","allowImportingTsExtensions","resolveJsonModule","isolatedModules","noEmit","jsx","strict","noUnusedLocals","noUnusedParameters","noFallthroughCasesInSwitch"]);
      const opts = Object.keys(c.compilerOptions ?? {});
      const ok = JSON.stringify(c.include) === JSON.stringify(["src"]) && !c.files && !c.exclude && opts.every((k) => known.has(k));
      process.exit(ok ? 0 : 1);
    ' "$root" 2>/dev/null; then
    cp "$tpl/tsconfig.json" "$root"
    log_patch "frontend/tsconfig.json converted to project references (standalone root config bypassed the shared base)"
  fi
}

# @since 0.0.1
patch_config_test_shape() {
  local dir="$target/internal/config"
  local cfg="$dir/config.go"
  [[ -f "$cfg" ]] || return 0
  local tpl_dir="$foundation_root/templates/backend/internal/config"
  local test_file="$dir/config_test.go"
  local sec_rel="internal/config/config_security_test.go"
  local sec_file="$target/$sec_rel"
  local ignore_file="$target/.foundation-seeds.ignore"

  if [[ -f "$test_file" ]] && grep -Eq 'func (TestProductionRejectsKnownWeakJWTSecrets|TestRetentionOverrideIsOptional|TestEnvSpellingCannotDowngradePosture)\(' "$test_file"; then
    local extra
    extra="$(grep -Eo '^func Test[A-Za-z0-9_]+' "$test_file" | grep -Ev '^func (TestRetentionOverrideIsOptional|TestConfigScaffoldPackageCompiles|TestProductionRejectsKnownWeakJWTSecrets|TestProductionAcceptsUnknownJWTSecret|TestEnvSpellingCannotDowngradePosture|TestUnrecognizedEnvIsRefused)$' || true)"
    if [[ -z "$extra" ]]; then
      cp "$tpl_dir/config_test.go" "$test_file"
      log_patch "config_test.go reduced to shape-agnostic foundation tests: internal/config/config_test.go"
    else
      echo "[WARN] internal/config/config_test.go holds project tests beside foundation shape tests; move them by hand"
    fi
  fi

  local missing=""
  local symbol
  for symbol in 'func Load() (*Config, error)' 'func (c *Config) validateSecurity() error' 'var knownWeakJWTSecrets' 'func normalizeEnv(' 'RiverRetentionTier ' 'RiverCompletedJobRetention ' 'AllowedOrigins ' 'func (c *Config) IsProduction() bool'; do
    grep -Fq "$symbol" "$cfg" || missing+="${symbol}; "
  done
  if [[ -z "$missing" ]]; then
    return 0
  fi
  if [[ -f "$sec_file" ]] && cmp -s "$sec_file" "$tpl_dir/config_security_test.go"; then
    rm -f "$sec_file"
    log_patch "removed seeded config_security_test.go; project config.go lacks: ${missing%; }"
  fi
  if ! grep -Fxq "$sec_rel" "$ignore_file" 2>/dev/null; then
    printf '%s\n' "$sec_rel" >>"$ignore_file"
    log_patch "declined config_security_test.go seed (diverged config.go): .foundation-seeds.ignore"
  fi
}

# @since 0.0.1
patch_config_weak_jwt_denylist() {
  local file="$target/internal/config/config.go"
  [[ -f "$file" ]] || return 0

  # Declaration and use are applied as separate steps, each guarded on its own
  # presence rather than on a shared "have we run before" flag.
  #
  # The earlier form guarded both on `grep -Fq knownWeakJWTSecrets`, and placed
  # the declaration by anchoring on `func (c *Config) validateSecurity()`. Most
  # scaffolded projects keep that validation inline in Validate() and have no
  # such function, so the declaration silently did not land while the use —
  # anchored on the RequireAuth block, which every project does have — did. The
  # result was a config.go referencing an undeclared symbol, which does not
  # compile; five of eleven fleet projects were left in that state. The shared
  # guard then made it permanent, because the injected use satisfied the very
  # grep that decided the patch had already run.
  #
  # Ordering matters below: the use is only injected once the declaration is
  # known to be present, so a missing anchor can leave the file unchanged but
  # never leaves it uncompilable.
  #
  # The use anchor is checked first and the whole patch declines without it.
  # Three fleet projects have config shapes this cannot reach — one validates
  # JWTSecretKey rather than JWTSecret, another has no RequireAuth validation at
  # all — and adding a declaration nothing references would leave dead code
  # standing in for a protection that was never installed. Declining is the
  # honest outcome: those projects need the check written by hand, and a silent
  # half-application is what hid the problem the first time.
  if ! grep -Fq 'if c.RequireAuth && c.JWTSecret == ""' "$file"; then
    return 0
  fi

  if ! grep -Fq 'var knownWeakJWTSecrets' "$file"; then
    replace_in_file "$file" 'func (c *Config) validateSecurity() error {' '// knownWeakJWTSecrets are signing keys that are public knowledge: scaffold
// placeholders and, historically, a shared "hardened" literal that shipped in
// every generated project'"'"'s compose file. Rejecting only the empty string is
// not enough, because a compose fallback guarantees the value is never empty —
// a deploy that forgets to set JWT_SECRET then passes validation and signs
// tokens with a key anyone can read. Length is not the property that matters
// here; publication is.
var knownWeakJWTSecrets = map[string]struct{}{
	"dev-change-me": {},
	"change-this-to-a-secure-random-string-in-production": {},
	"test-secret-key": {},
	"Nx7Qk2vZpR8mYcJ4hLwT9sBdF3aVuGeHqMoI1jXnKrPyZ0AbCdEfSgUvWiOhLtMn": {},
}

func (c *Config) validateSecurity() error {' "config declares the weak JWT secret denylist"
  fi

  # Fallback for the common shape that has no validateSecurity function. A
  # package-level declaration is valid anywhere in the file, so appending is
  # always available where anchoring is not.
  if ! grep -Fq 'var knownWeakJWTSecrets' "$file"; then
    cat >>"$file" <<'WEAK_JWT_DENYLIST'

// knownWeakJWTSecrets are signing keys that are public knowledge: scaffold
// placeholders and, historically, a shared "hardened" literal that shipped in
// every generated project's compose file. Rejecting only the empty string is
// not enough, because a compose fallback guarantees the value is never empty —
// a deploy that forgets to set JWT_SECRET then passes validation and signs
// tokens with a key anyone can read. Length is not the property that matters
// here; publication is.
var knownWeakJWTSecrets = map[string]struct{}{
	"dev-change-me": {},
	"change-this-to-a-secure-random-string-in-production": {},
	"test-secret-key": {},
	"Nx7Qk2vZpR8mYcJ4hLwT9sBdF3aVuGeHqMoI1jXnKrPyZ0AbCdEfSgUvWiOhLtMn": {},
}
WEAK_JWT_DENYLIST
    echo "[PATCH] config declares the weak JWT secret denylist (appended): ${file#"$target/"}"
  fi

  if grep -Fq 'var knownWeakJWTSecrets' "$file" && ! grep -Fq 'knownWeakJWTSecrets[c.JWTSecret]' "$file"; then
    replace_in_file "$file" '	if c.RequireAuth && c.JWTSecret == "" {
		return fmt.Errorf("JWT_SECRET is required when REQUIRE_AUTH is true")
	}
' '	if c.RequireAuth && c.JWTSecret == "" {
		return fmt.Errorf("JWT_SECRET is required when REQUIRE_AUTH is true")
	}
	if _, weak := knownWeakJWTSecrets[c.JWTSecret]; weak && c.IsProduction() {
		return fmt.Errorf("JWT_SECRET is a known placeholder or previously published value; " +
			"generate a fresh secret (openssl rand -base64 48) and rotate any tokens signed with the old one")
	}
' "config rejects known weak JWT secrets in production"
  fi

  if command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$file" 2>/dev/null || true
  fi
}

# Canonicalises APP_ENV before any deployment-posture default reads it.
#
# RequireAuth, ProtectOperationalEndpoints, the weak-JWT-secret rejection and
# the CORS wildcard rejection are each decided by comparing APP_ENV against
# "production" exactly, while the logger decides the same question with
# EqualFold. An APP_ENV of "Production" or "prod" therefore produced a server
# that logged as production and ran the development posture: auth optional,
# /metricsz and /debug/pprof unauthenticated, placeholder signing keys
# accepted, wildcard origins allowed. Nothing in the running process said so.
#
# Three anchored steps, each guarded on its own presence. The declaration lands
# before anything references it, and the whole patch declines when its anchor
# is missing rather than leaving config.go referencing an undeclared symbol —
# the failure mode patch_config_weak_jwt_denylist records above.
# @since 0.0.1
patch_config_env_canonicalization() {
  local file="$target/internal/config/config.go"
  [[ -f "$file" ]] || return 0

  # Nothing to canonicalise if the project never reads APP_ENV.
  if ! grep -Fq 'getEnv("APP_ENV"' "$file"; then
    return 0
  fi

  # getEnv is the anchor for the declaration. Every project derived from the
  # template has it — it is what every line of Load calls — but a project that
  # does not gets no edit at all rather than a helper hung on an invented shape.
  if ! grep -Fq 'func getEnv(key, fallback string) string {' "$file"; then
    return 0
  fi

  if ! grep -Fq 'func normalizeEnv(' "$file"; then
    replace_in_file "$file" 'func getEnv(key, fallback string) string {' '// normalizeEnv canonicalises APP_ENV before anything reads it.
//
// The entire deployment posture — RequireAuth, ProtectOperationalEndpoints,
// the weak-JWT-secret check, the CORS wildcard rejection — is decided by
// comparing this value against "production" exactly. An APP_ENV of
// "Production" or "prod" therefore produced a server that logged as
// production (logger compares with EqualFold) while running the development
// posture. Nothing in the running system announced the difference.
//
// Unrecognised values are refused rather than defaulted. A refused boot is a
// bug report; a silent downgrade to development is an incident.
func normalizeEnv(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "development", "dev":
		return "development", nil
	case "test", "testing":
		return "test", nil
	case "production", "prod":
		return "production", nil
	default:
		return "", fmt.Errorf(
			"APP_ENV %q is not a recognized environment: use development, test, or production",
			raw,
		)
	}
}

func getEnv(key, fallback string) string {' "config canonicalises APP_ENV before posture defaults read it"
  fi

  # Every later step references normalizeEnv. If the declaration did not land,
  # stop here: an unchanged file is recoverable, an uncompilable one is not.
  if ! grep -Fq 'func normalizeEnv(' "$file"; then
    return 0
  fi

  # Predicates and their helper are replaced as one unit, so the use can never
  # outlive its declaration. Anchored on the template bodies; a project that
  # has rewritten them keeps its own.
  if ! grep -Fq 'func (c *Config) envIs(' "$file"; then
    replace_in_file "$file" 'func (c *Config) IsDevelopment() bool {
	return c.Env == "development"
}

func (c *Config) IsProduction() bool {
	return c.Env == "production"
}

func (c *Config) IsTest() bool {
	return c.Env == "test"
}' '// The predicates below canonicalise through normalizeEnv, so a Config
// assembled without Load — in a test, or by an embedder — cannot read as
// development merely because its Env is spelled "Production" or "prod".

func (c *Config) IsDevelopment() bool {
	return c.envIs("development")
}

func (c *Config) IsProduction() bool {
	return c.envIs("production")
}

func (c *Config) IsTest() bool {
	return c.envIs("test")
}

func (c *Config) envIs(name string) bool {
	normalized, err := normalizeEnv(c.Env)
	if err != nil {
		// An Env that Load would have refused names no posture at all, so it
		// cannot answer true to any of them — least of all production.
		return false
	}
	return normalized == name
}' "config posture predicates canonicalise APP_ENV spelling"
  fi

  # The load-time rewrite. Only the local-variable shape is anchored; the
  # inlined shape is reported below rather than rewritten, because the edit
  # has to add an error return and there is no safe way to infer where.
  if grep -Fq 'env := getEnv("APP_ENV", "development")' "$file" \
    && ! grep -Fq 'normalizeEnv(getEnv("APP_ENV"' "$file"; then
    replace_in_file "$file" '	env := getEnv("APP_ENV", "development")' '	env, err := normalizeEnv(getEnv("APP_ENV", "development"))
	if err != nil {
		return nil, err
	}' "config refuses an unrecognized APP_ENV at load"
  fi

  if command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$file" 2>/dev/null || true
  fi

  # A project computing its posture defaults straight from getEnv, with no
  # local to rewrite, still reads an uncanonicalised APP_ENV. Say so: the
  # predicates above are hardened, but REQUIRE_AUTH and
  # PROTECT_OPERATIONAL_ENDPOINTS still default off for APP_ENV=Production.
  if grep -Fq 'getEnv("APP_ENV", "development") ==' "$file"; then
    printf '[PATCH] NOTE: %s computes posture defaults from an uncanonicalised APP_ENV read;\n' "${file#$target/}" >&2
    printf '        REQUIRE_AUTH and PROTECT_OPERATIONAL_ENDPOINTS still default off unless\n' >&2
    printf '        APP_ENV is exactly "production". Hoist it to a local and re-run.\n' >&2
  fi
}

# Wires the env-gated pprof surface (server-kit/go/profiling) into projects
# created before httpserver.Config gained EnableProfiling. Three anchored,
# individually idempotent edits; each is skipped when its marker or its anchor
# shape is absent, so customized files are never touched.
#
# The cmd/server wiring additionally requires the project's vendored httpserver
# to already carry the field. A partial update that has not synced foundation
# modules yet therefore leaves the wiring for the next run instead of breaking
# the build — the same self-gating posture patch_go_mod_runtime_sdk uses.
# @since 0.0.1
patch_server_enable_profiling() {
  local config_file="$target/internal/config/config.go"
  local main_file="$target/cmd/server/main.go"
  local vendored_httpserver="$target/foundation/server-kit/go/httpserver/server.go"

  # Every anchor here is a regex on the stable tokens, never a literal line.
  #
  # The first version matched gofmt-aligned literals copied from the template.
  # Across the fleet those are not literals: alignment follows the longest key
  # in each project's own struct, the production test is written as either
  # `env == "production"` or the inlined `getEnv("APP_ENV", "development") ==
  # "production"`, and cmd/server/main.go writes httpserver.Config either
  # one-key-per-line or entirely on a single line. The literal form reached
  # 4 of 9 eligible projects for the env load and 2 of 9 for the server
  # wiring, leaving the rest holding a config field nothing ever populated —
  # profiling permanently unswitchable, and silent about it.
  #
  # A project with no ProtectOperationalEndpoints at all still takes no edit:
  # absent anchor, no patch, rather than inventing a shape.

  if [[ -f "$config_file" ]]; then
    if ! grep -qE '^[[:space:]]*EnableProfiling[[:space:]]+bool' "$config_file" \
      && grep -qE '^[[:space:]]*ProtectOperationalEndpoints[[:space:]]+bool' "$config_file"; then
      perl -0pi -e 's{^([ \t]*)ProtectOperationalEndpoints([ \t]+bool[ \t]*)$}{$1ProtectOperationalEndpoints$2\n\n$1// EnableProfiling exposes /debug/pprof behind operational-endpoint\n$1// protection. Keep off except during a performance investigation;\n$1// ENABLE_PPROF=true flips it on without a rebuild.\n$1EnableProfiling bool}m' "$config_file"
      if grep -qE '^[[:space:]]*EnableProfiling[[:space:]]+bool' "$config_file"; then
        log_patch "config gains the EnableProfiling pprof gate: ${config_file#$target/}"
      fi
    fi

    # Guarded on the struct-literal key, not the field name: the comment
    # injected above already contains ENABLE_PPROF, so guarding on the
    # variable name would suppress this edit on the very same run. The tail
    # of the matched line is whatever this project writes for its production
    # test, and is carried through untouched.
    if ! grep -Fq 'EnableProfiling:' "$config_file" \
      && grep -qE 'ProtectOperationalEndpoints:[[:space:]]*getEnvBool\(' "$config_file"; then
      perl -0pi -e 's{^([ \t]*)(ProtectOperationalEndpoints:[ \t]*getEnvBool\("PROTECT_OPERATIONAL_ENDPOINTS".*,)[ \t]*$}{$1$2\n$1EnableProfiling: getEnvBool("ENABLE_PPROF", false),}m' "$config_file"
      if grep -Fq 'EnableProfiling:' "$config_file"; then
        log_patch "config loads ENABLE_PPROF: ${config_file#$target/}"
      fi
    fi

    if command -v gofmt >/dev/null 2>&1; then
      gofmt -w "$config_file" 2>/dev/null || true
    fi
  fi

  # The server wiring additionally requires the project's vendored httpserver
  # to already carry the field. A partial update that has not synced
  # foundation modules yet therefore leaves the wiring for the next run
  # instead of breaking the build.
  # Both declarations must already exist: the vendored httpserver's Config
  # field, and the project's OWN config field. Wiring main.go without the
  # latter emits cfg.EnableProfiling against a type that has no such member,
  # which does not compile — the same way an earlier patch left five projects
  # referencing an undeclared riverPool. A project whose config.go took no
  # edit above therefore takes none here either.
  if [[ -f "$main_file" && -f "$vendored_httpserver" && -f "$config_file" ]] \
    && grep -qE '^[[:space:]]*EnableProfiling[[:space:]]+bool' "$vendored_httpserver" \
    && grep -qE '^[[:space:]]*EnableProfiling[[:space:]]+bool' "$config_file" \
    && ! grep -Fq 'EnableProfiling:' "$main_file" \
    && grep -qE 'ProtectOperationalEndpoints:[[:space:]]*[A-Za-z_][A-Za-z0-9_.]*\.ProtectOperationalEndpoints' "$main_file"; then
    # The receiver is captured from the existing line rather than assumed:
    # projects write cfg.ProtectOperationalEndpoints or
    # deps.Config.ProtectOperationalEndpoints, and the new key has to address
    # the same value the neighbouring one does.
    #
    # Single-line literal: the key is followed directly by the closing brace.
    perl -0pi -e 's{(ProtectOperationalEndpoints:[ \t]*([A-Za-z_][A-Za-z0-9_.]*)\.ProtectOperationalEndpoints)[ \t]*\}}{$1, EnableProfiling: $2.EnableProfiling\}}g' "$main_file"
    # One-key-per-line literal: the key is followed by a comma and a newline.
    if ! grep -Fq 'EnableProfiling:' "$main_file"; then
      perl -0pi -e 's{^([ \t]*)(ProtectOperationalEndpoints:[ \t]*([A-Za-z_][A-Za-z0-9_.]*)\.ProtectOperationalEndpoints,)[ \t]*$}{$1$2\n$1EnableProfiling: $3.EnableProfiling,}m' "$main_file"
    fi
    if grep -Fq 'EnableProfiling:' "$main_file"; then
      log_patch "server maps EnableProfiling into httpserver.Config: ${main_file#$target/}"
    fi

    if command -v gofmt >/dev/null 2>&1; then
      gofmt -w "$main_file" 2>/dev/null || true
    fi
  fi
}

# @since 0.0.1
patch_config_state_store_cache() {
  local file="$target/internal/config/config.go"
  [[ -f "$file" ]] || return 0

  # Struct fields: River session lane + state-store cache knobs.
  if ! grep -Fq 'StateStoreCacheDriver' "$file"; then
    replace_in_file "$file" '	DBShardCount        int
' '	DBShardCount        int
	// RiverDirectURL points River at a session-mode Postgres endpoint that
	// bypasses PgBouncer transaction pooling, restoring LISTEN/NOTIFY wakes.
	RiverDirectURL string
	// StateStoreCacheDriver enables cache-aside point reads for direct
	// StateStore consumers: off, memory, or redis.
	StateStoreCacheDriver      string
	StateStoreCacheTTL         time.Duration
	StateStoreCacheNegativeTTL time.Duration
' "config gains RiverDirectURL and state-store cache fields"
  fi

  if ! grep -Fq 'RIVER_DIRECT_URL' "$file"; then
    replace_in_file "$file" '		DBShardCount:                        getEnvInt("DB_SHARD_COUNT", 1),
' '		DBShardCount:                        getEnvInt("DB_SHARD_COUNT", 1),
		RiverDirectURL:                      getEnv("RIVER_DIRECT_URL", ""),
		StateStoreCacheDriver:               strings.ToLower(getEnv("STATE_STORE_CACHE", "off")),
		StateStoreCacheTTL:                  getEnvDuration("STATE_STORE_CACHE_TTL", time.Minute),
		StateStoreCacheNegativeTTL:          getEnvDuration("STATE_STORE_CACHE_NEG_TTL", 10*time.Second),
' "config loads river and cache environment"
  fi

  if ! grep -Fq 'STATE_STORE_CACHE must be off, memory, or redis' "$file"; then
    replace_in_file "$file" '	if c.DBMaxConns > 0 && c.DBMinConns > c.DBMaxConns {
		return fmt.Errorf("DB_MIN_CONNS cannot exceed DB_MAX_CONNS")
	}
' '	if c.DBMaxConns > 0 && c.DBMinConns > c.DBMaxConns {
		return fmt.Errorf("DB_MIN_CONNS cannot exceed DB_MAX_CONNS")
	}
	if !oneOf(c.StateStoreCacheDriver, "off", "memory", "redis") {
		return fmt.Errorf("STATE_STORE_CACHE must be off, memory, or redis")
	}
	if c.StateStoreCacheTTL <= 0 || c.StateStoreCacheNegativeTTL <= 0 {
		return fmt.Errorf("state store cache TTL settings must be positive")
	}
' "config validates state-store cache settings"
  fi

  if command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$file" 2>/dev/null || true
  fi
}

# @since 0.0.1
patch_worker_main_river_direct_lane() {
  local main="$target/cmd/worker/main.go"
  [[ -f "$main" ]] || return 0
  grep -Fq 'NewRiverPool' "$main" || return 0
  grep -Fq 'RIVER_DIRECT_URL' "$main" && return 0

  if ! grep -Fq '"strings"' "$main"; then
    replace_in_file "$main" '	"os/signal"
	"syscall"' '	"os/signal"
	"strings"
	"syscall"' "worker main imports strings"
  fi

  replace_in_file "$main" '	riverPool, err := database.NewRiverPool(context.Background(), cfg.DatabaseURL, workerPoolOptions(cfg))' '	riverDSN := cfg.DatabaseURL
	if strings.TrimSpace(cfg.RiverDirectURL) != "" {
		riverDSN = cfg.RiverDirectURL
	}
	riverPool, err := database.NewRiverPool(context.Background(), riverDSN, workerPoolOptions(cfg))' "worker main routes River through RIVER_DIRECT_URL when set"

  if command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$main" 2>/dev/null || true
  fi
}

# Delivers the state-store cache seam and the River direct session lane to
# startup. Assumes the canonical scaffold shape (post envelope-fallback,
# snapshot-shadow, and worker-engine-canonical patches); every sub-edit is a
# guarded no-op when its anchor is absent, so customized files are left alone.
# @since 0.0.1
patch_startup_state_store_cache_and_river_lane() {
  local file="$target/internal/startup/dependencies.go"
  [[ -f "$file" ]] || return 0
  grep -Fq 'server-kit/go/hermes"' "$file" || return 0

  # Require configuration and supported aliases before changing startup references.
  local cfg_file="$target/internal/config/config.go"
  local field
  for field in StateStore StateStoreCacheDriver StateStoreCacheTTL StateStoreCacheNegativeTTL RedisPrefix; do
    if ! grep -Eq "^[[:space:]]*$field[[:space:]]+" "$cfg_file"; then
      printf '[PATCH] manual step: startup cache migration requires config.%s\n' "$field"
      return 0
    fi
  done
  if ! grep -Eq '^[[:space:]]*"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"' "$file" \
    || ! grep -Eq '^[[:space:]]*rediskit[[:space:]]+"github.com/nmxmxh/ovasabi_foundation/server-kit/go/redis"' "$file"; then
    printf '[PATCH] manual step: startup cache migration requires supported database and Redis aliases\n'
    return 0
  fi

  if ! grep -Fq 'server-kit/go/cache"' "$file"; then
    replace_in_file "$file" '	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"' '	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/cache"
	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/database"' "startup imports cache package"
  fi
  if ! grep -q '^	"sync"$' "$file"; then
    replace_in_file "$file" '	"strings"
	"time"' '	"strings"
	"sync"
	"time"' "startup imports sync"
  fi

  # Move event-bus init ahead of the database so the cache can share its
  # Redis client. Remove the later duplicate FIRST (its trailing cleanup
  # anchor keeps the match unique), then rewrite the init order in place.
  if grep -Fq 'initDatabase(ctx, cfg, kitLog)' "$file"; then
    replace_in_file "$file" '	redisClient, bus, closeBus, err := initEventBus(ctx, cfg, kitLog)
	if err != nil {
		if cfg.IsProduction() {
			return nil, nil, fmt.Errorf("init event bus: %w", err)
		}
		kitLog.WarnContext(ctx, "failed to initialize redis event bus, using in-memory bus", "error", err)
		bus = events.NewInMemoryBus(200)
	}
	deps.Redis = redisClient
	deps.Bus = bus
	deps.closeBus = closeBus
	if closeBus != nil {' '	if closeBus != nil {' "startup drops late event bus init block"

    replace_in_file "$file" '	db, hermesStore, err := initDatabase(ctx, cfg, kitLog)
	if err != nil {
		return nil, nil, fmt.Errorf("init database: %w", err)
	}' '	// The event bus initializes first so the state-store cache can share its
	// Redis client when STATE_STORE_CACHE=redis.
	redisClient, bus, closeBus, err := initEventBus(ctx, cfg, kitLog)
	if err != nil {
		if cfg.IsProduction() {
			return nil, nil, fmt.Errorf("init event bus: %w", err)
		}
		kitLog.WarnContext(ctx, "failed to initialize redis event bus, using in-memory bus", "error", err)
		bus = events.NewInMemoryBus(200)
	}
	deps.Redis = redisClient
	deps.Bus = bus
	deps.closeBus = closeBus

	db, hermesStore, err := initDatabase(ctx, cfg, redisClient, kitLog)
	if err != nil {
		return nil, nil, fmt.Errorf("init database: %w", err)
	}' "startup moves event bus ahead of database init"
  fi

  # initDatabase wraps the connected store with CachedStateStore. Each
  # sub-edit guards its own precondition instead of chaining under one outer
  # guard. A chained guard tore once: an app-owned seam between the connect
  # error check and storeOpts made one anchor miss while its siblings still
  # applied, and the file compiled a reference to a wrapper it never built.
  # Independent guards let the next run heal a partial application.
  if grep -Fq 'func initDatabase(ctx context.Context, cfg *config.Config, log kitlogger.Logger)' "$file"; then
    replace_in_file "$file" 'func initDatabase(ctx context.Context, cfg *config.Config, log kitlogger.Logger) (database.RuntimeStore, *hermes.Store, error) {' 'func initDatabase(ctx context.Context, cfg *config.Config, redisClient rediskit.Client, log kitlogger.Logger) (database.RuntimeStore, *hermes.Store, error) {' "startup passes shared redis client into initDatabase"
  fi

  if grep -Fq 'initDatabase(ctx context.Context, cfg *config.Config, redisClient rediskit.Client' "$file" \
    && ! grep -Fq ':= wrapCachedStateStore(ctx, cfg, db, redisClient, log)' "$file"; then
    # Anchored on the storeOpts line alone: projects may insert app seams
    # between connect and here, so a long-range anchor silently misses exactly
    # where the wrapper matters most.
    replace_in_file "$file" '	storeOpts := hermes.RuntimeStoreOptions{' '	wrapped, wrapErr := wrapCachedStateStore(ctx, cfg, db, redisClient, log)
	if wrapErr != nil {
		db.Close()
		return nil, nil, wrapErr
	}
	storeOpts := hermes.RuntimeStoreOptions{' "startup wraps state store with cache layer"
  fi

  if grep -Fq ':= wrapCachedStateStore(ctx, cfg, db, redisClient, log)' "$file"; then
  replace_in_file "$file" '			db.Close()
			return nil, nil, fmt.Errorf("init hermes snapshot store: %w", snapErr)' '			wrapped.Close()
			return nil, nil, fmt.Errorf("init hermes snapshot store: %w", snapErr)' "startup closes wrapped store on snapshot error"

  replace_in_file "$file" '			db.Close()
			return nil, nil, fmt.Errorf("init hermes snapshot store: %w", err)' '			wrapped.Close()
			return nil, nil, fmt.Errorf("init hermes snapshot store: %w", err)' "startup closes wrapped store on snapshot error"

  if grep -Fq 'hermes.WrapRuntimeStore(db, storeOpts)' "$file"; then
    replace_in_file "$file" 'projected, err := hermes.WrapRuntimeStore(db, storeOpts)
	if err != nil {
		db.Close()' 'projected, err := hermes.WrapRuntimeStore(wrapped, storeOpts)
	if err != nil {
		wrapped.Close()' "startup projects over cached store"
  fi
  fi

  if ! grep -Fq 'func wrapCachedStateStore' "$file"; then
    cat >>"$file" <<'DEPSEOF'

// wrapCachedStateStore adds a shared cache-aside layer for direct StateStore
// point reads. Warm hermes partitions stay the preferred read lane; this
// guards callers that bypass projections. Cache errors degrade to Postgres
// reads and never fail requests.
func wrapCachedStateStore(ctx context.Context, cfg *config.Config, db database.RuntimeStore, redisClient rediskit.Client, log kitlogger.Logger) (database.RuntimeStore, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.StateStoreCacheDriver))
	if driver == "" || driver == "off" || !strings.EqualFold(cfg.StateStore, database.DriverPostgres) {
		return db, nil
	}
	var backend cache.Backend = cache.NewMemoryBackend()
	switch driver {
	case "redis":
		if redisClient == nil {
			log.WarnContext(ctx, "STATE_STORE_CACHE=redis without a redis client; using process-local memory cache")
		} else {
			backend = cache.NewRedisBackend(redisClient)
		}
	case "memory":
	default:
		return db, fmt.Errorf("unknown state store cache driver %q", cfg.StateStoreCacheDriver)
	}
	storeCache := cache.New(cache.Config{
		Backend:    backend,
		DefaultTTL: cfg.StateStoreCacheTTL,
		Prefix:     strings.TrimSpace(cfg.RedisPrefix) + ":state:",
	})
	cached, err := database.NewCachedStateStore(db, storeCache, database.CachedStateStoreOptions{
		TTL:         cfg.StateStoreCacheTTL,
		NegativeTTL: cfg.StateStoreCacheNegativeTTL,
		OnFallback:  firstCacheFallbackLogger(log),
	})
	if err != nil {
		return nil, err
	}
	log.InfoContext(ctx, "state store cache enabled", "driver", driver,
		"ttl", cfg.StateStoreCacheTTL, "negative_ttl", cfg.StateStoreCacheNegativeTTL)
	return cached, nil
}

// firstCacheFallbackLogger reports the first degradation once per process so
// sustained Redis outages stay visible without flooding logs.
func firstCacheFallbackLogger(log kitlogger.Logger) func(op string, err error) {
	var once sync.Once
	return func(op string, err error) {
		once.Do(func() {
			log.WarnContext(context.Background(), "state store cache degraded to postgres; further occurrences suppressed",
				"op", op, "error", err)
		})
	}
}
DEPSEOF
    log_patch "startup adds state-store cache wrapper helpers: ${file#$target/}"
  fi

  # Repair pass, before the widening below. A project can already carry the
  # four-argument signature next to a three-argument call: the call-site rewrite
  # used to match only the `engineErr` spelling while the injector that wrote
  # the call originally named it `err`, so the declaration grew and the caller
  # did not. That does not compile, and once RIVER_DIRECT_URL is present the
  # guard below no longer fires, so nothing would ever come back to fix it. Two
  # of eleven fleet projects were left in exactly that state.
  if grep -Fq 'func initWorkerEngine(ctx context.Context, cfg *config.Config' "$file" \
    && grep -Fq 'initWorkerEngine(ctx, deps.Projected' "$file"; then
    replace_in_file "$file" 'initWorkerEngine(ctx, deps.Projected, kitLog)' 'initWorkerEngine(ctx, cfg, deps.Projected, kitLog)' "startup repairs worker engine call arity"
  fi

  # Worker engine: dedicated River session lane plus wrapper-aware handle.
  #
  # The call site is part of the guard, not just of the body: widening the
  # declaration is only safe if there is a call this patch knows how to widen
  # with it. Both spellings of the error variable are handled, because both
  # exist in the fleet.
  if ! grep -Fq 'RIVER_DIRECT_URL' "$file" \
    && grep -Fq 'func initWorkerEngine(ctx context.Context, projected *hermes.ProjectedRuntimeStore, log kitlogger.Logger)' "$file" \
    && grep -Fq 'projected.Base().(*database.PostgresDB)' "$file" \
    && grep -Fq 'initWorkerEngine(ctx, deps.Projected, kitLog)' "$file"; then

    replace_in_file "$file" '		engine, stopWorkers, engineErr := initWorkerEngine(ctx, deps.Projected, kitLog)' '		engine, stopWorkers, engineErr := initWorkerEngine(ctx, cfg, deps.Projected, kitLog)' "startup passes config into worker engine init"

    replace_in_file "$file" '		engine, stopWorkers, err := initWorkerEngine(ctx, deps.Projected, kitLog)' '		engine, stopWorkers, err := initWorkerEngine(ctx, cfg, deps.Projected, kitLog)' "startup passes config into worker engine init"

    replace_in_file "$file" 'func initWorkerEngine(ctx context.Context, projected *hermes.ProjectedRuntimeStore, log kitlogger.Logger) (*workerkit.Engine, func(context.Context), error) {' 'func initWorkerEngine(ctx context.Context, cfg *config.Config, projected *hermes.ProjectedRuntimeStore, log kitlogger.Logger) (*workerkit.Engine, func(context.Context), error) {' "startup worker engine takes config"

    replace_in_file "$file" '	pg, ok := projected.Base().(*database.PostgresDB)' '	pg, ok := database.AsPostgresDB(projected.Base())' "startup unwraps postgres through wrapper chain"

    replace_in_file "$file" '	pool := pg.Pool()
' '	pool := pg.Pool()

	// RIVER_DIRECT_URL gives River a session-mode Postgres endpoint that
	// bypasses PgBouncer transaction pooling, so native LISTEN/NOTIFY wakes
	// work and FetchPollInterval stays a safety net.
	riverLane := pool
	closeRiver := func(context.Context) {}
	if dsn := strings.TrimSpace(cfg.RiverDirectURL); dsn != "" && dsn != cfg.DatabaseURL {
		opts := database.DefaultPoolOptionsFor(database.RuntimeLaneBackground)
		opts.HealthCheckPeriod = cfg.DBHealthCheckPeriod
		opts.ConnectTimeout = cfg.DBConnectTimeout
		direct, directErr := database.NewRiverPool(ctx, dsn, opts)
		if directErr != nil {
			return nil, nil, fmt.Errorf("init river session pool: %w", directErr)
		}
		riverLane = direct
		closeRiver = func(context.Context) {
			direct.Close()
		}
		log.InfoContext(ctx, "river using direct session lane for LISTEN/NOTIFY")
	}' "startup opens dedicated river session lane"

    replace_in_file "$file" 'client, err := river.NewClient(riverpgxv5.New(pool), riverCfg)' 'client, err := river.NewClient(riverpgxv5.New(riverLane), riverCfg)' "startup binds river client to session lane"

    replace_in_file "$file" 'WaitForRiverTableReady(ctx, pool, 30*time.Second)' 'WaitForRiverTableReady(ctx, riverLane, 30*time.Second)' "startup checks river readiness on session lane"

    replace_in_file "$file" '	stop := func(cleanupCtx context.Context) {
		if err := client.Stop(cleanupCtx); err != nil {' '	stop := func(cleanupCtx context.Context) {
		defer closeRiver(cleanupCtx)
		if err := client.Stop(cleanupCtx); err != nil {' "startup closes river session lane after drain"
  fi

  if command -v gofmt >/dev/null 2>&1; then
    gofmt -w "$file" 2>/dev/null || true
  fi
}

export PATCH_SEARCH PATCH_REPLACE

if [[ "${2:-}" == "--only" ]]; then
  IFS=',' read -r -a selected_patches <<< "${3:-}"
  [[ ${#selected_patches[@]} -gt 0 && ${#selected_patches[@]} -le 32 ]] || exit 2
  for name in "${selected_patches[@]}"; do
    case "$name" in
      frontend_linaria|browser_wasm_build|retire_go_wasm|rust_unit_output|runtime_native_dockerfile|tsconfig_base_dockerfile|nginx_edge_transport|wasm_speed_profile|go_security|rust_security|compose_tcp_idle_restart|static_precompression|service_worker_push|worker_eventlog_maintenance|product_agent_guide|nginx_client_identity|nginx_seo_canonical|docker_build_cache|agent_guide_api_names|makefile_reuse_catalog) ;;
      *) printf 'unsupported selected patch: %s\n' "$name" >&2; exit 2 ;;
    esac
  done
  for name in "${selected_patches[@]}"; do "patch_$name"; done
  [[ "$patched" -gt 0 ]] || printf '[PATCH] no selected patch drift found\n'
  exit 0
fi
if [[ -n "${2:-}" ]]; then
  printf 'usage: scaffold_managed_patches.sh <project-path> [--only patch_name,...]\n' >&2
  exit 2
fi

patch_agent_native_guides
patch_product_agent_guide
replace_go_version_defaults "$target/.env.example"
replace_go_version_defaults "$target/Dockerfile"
replace_go_version_defaults "$target/docker-compose.yml"
replace_go_version_defaults "$target/docker-compose.dev.yml"
replace_go_version_defaults "$target/docker-compose.test.yml"
patch_generated_ignore_contract "$target/.gitignore"
patch_generated_ignore_contract "$target/foundation/.gitignore"

patch_compose_targets "$target/docker-compose.yml"
patch_compose_targets "$target/docker-compose.dev.yml"
patch_compose_targets "$target/docker-compose.test.yml"
patch_compose_database_contract
patch_compose_stop_grace_period
patch_compose_tcp_idle_restart
patch_static_precompression
patch_service_worker_push
patch_coolify_deploy_contract
patch_coolify_routing_labels
patch_reframe_frontend_dockerfile
patch_runtime_native_dockerfile
patch_tsconfig_base_dockerfile
patch_docker_build_cache
patch_agent_guide_api_names
patch_openapi_dockerfile
patch_apidocs_server
patch_docgen_pointer_helper
patch_docgen_named_schema_refs
patch_docgen_route_catalog
patch_native_tauri_startup_expect
patch_native_tauri_command_acl
patch_gitignore_root_bin
patch_dockerfile_build_bounds
patch_go_mod_runtime_sdk
patch_go_dependency_manifests
patch_makefile_docker_redeploy
patch_makefile_projection_audience
patch_makefile_reuse_catalog
patch_makefile_local_include
patch_server_binary_path
patch_websocket_runtime_backpressure
patch_typed_server_runtime
patch_foundation_event_log_trigger_function
patch_foundation_event_log_publish_claim_schema
patch_test_postgres_platform
patch_test_compose_ephemeral_ports
patch_postgres_config_baseline
patch_startup_dependencies_double_close_redis
patch_frontend_tsconfig_baseurl
patch_frontend_linaria
patch_retire_go_wasm
patch_rust_unit_output
patch_browser_wasm_build
patch_frontend_prerender
patch_native_shell
patch_remove_base_ui_dependency
patch_frontend_nginx_security_headers
patch_nginx_edge_transport
patch_nginx_client_identity
patch_nginx_seo_canonical
patch_wasm_speed_profile
patch_env_example_hermes_warm_scopes
patch_startup_projection_warming
patch_startup_envelope_fallback
patch_startup_snapshot_shadow
patch_worker_engine_canonical
patch_river_retention_config
patch_river_table_readiness_gate
patch_config_state_store_cache
patch_config_weak_jwt_denylist
patch_config_env_canonicalization
patch_config_test_shape
patch_frontend_tsconfig_shared_base
patch_worker_main_river_direct_lane
patch_worker_eventlog_maintenance
patch_startup_state_store_cache_and_river_lane
patch_server_enable_profiling
patch_redundant_foundation_test_files
sync_go_work

report_irreversible_range

patch_go_security
patch_rust_security

if [[ "$patched" -eq 0 ]]; then
  printf '[PATCH] no managed scaffold drift found\n'
fi

# Reversible drift warns and is fixed in passing; irreversible drift stops here.
# An update that silently proceeded past an unsupported database major would be
# the one failure this whole boundary exists to prevent.
if [[ "$version_conflicts" -gt 0 ]]; then
  printf '\nmanaged patches halted: %d irreversible version conflict(s)\n' "$version_conflicts" >&2
  printf 'See tooling/versions.tsv and docs/scaffold_ownership_boundary.md\n' >&2
  exit 1
fi
