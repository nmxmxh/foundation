#!/bin/zsh
set -euo pipefail

target="${1:-.}"
failed=0
tmp_output="/tmp/ovasabi_cp_check.out"
git_root=""
strict_foundation=false

if [[ "$target" == "." && -d "./foundation" && ! -f "./go.mod" && ! -f "./package.json" && ! -f "./Cargo.toml" ]]; then
  target="./foundation"
fi

case "${target:A:t}" in
  foundation)
    strict_foundation=true
    ;;
esac

if git -C "$target" rev-parse --show-toplevel >/dev/null 2>&1; then
  git_root="$(git -C "$target" rev-parse --show-toplevel 2>/dev/null)"
fi

is_tracked_path() {
  local candidate="$1"
  if [[ -z "$git_root" ]]; then
    return 1
  fi

  local relative="$candidate"
  if [[ "$relative" = "$git_root/"* ]]; then
    relative="${relative#$git_root/}"
  fi
  relative="${relative#$target/}"
  relative="${relative#./}"
  if [[ -d "$candidate" ]]; then
    local tracked
    tracked="$(git -C "$git_root" ls-files -- "$relative" 2>/dev/null)"
    [[ -n "$tracked" ]]
    return $?
  else
    git -C "$git_root" ls-files --error-unmatch "$relative" >/dev/null 2>&1
    return $?
  fi
}

check_no_match() {
  local label="$1"
  local pattern="$2"
  shift 2
  # The pattern goes through -e. As a trailing positional it became a path,
  # "$@" put the target first as the pattern, rg exited 2, and every gate
  # reported OK without searching (negative-tested 2026-11-01).
  local rc=0
  # "$@" (target and include globs) comes first: in rg the last matching glob wins.
  # --no-ignore-dot keeps generated-project .ignore (which hides foundation/ from
  # routine agent search) from blinding this check while still respecting .gitignore.
  rg --no-ignore-dot -n -e "$pattern" "$@" \
    --glob '!**/generated/**' \
    --glob '!**/*test*' \
    --glob '!*_test.go' \
    --glob '!**/node_modules/**' \
    --glob '!**/dist/**' \
    --glob '!**/target/**' \
    --glob '!**/tooling/scripts/**' \
    --glob '!**/scripts/checks/**' \
    --glob '!**/docs/**' \
    --glob '!**/data/**' \
    >"$tmp_output" 2>"$tmp_output.err" || rc=$?
  case "$rc" in
    0)
      echo "[FAIL] $label"
      cat "$tmp_output"
      failed=1
      ;;
    1)
      echo "[OK] $label"
      ;;
    *)
      echo "[FAIL] $label (search error, rg exit $rc)"
      cat "$tmp_output.err"
      failed=1
      ;;
  esac
}

check_no_match_with_waiver() {
  local label="$1"
  local waiver_token="$2"
  local pattern="$3"
  shift 3
  local rc=0
  rg --no-ignore-dot -n -e "$pattern" "$@" \
    --glob '!**/generated/**' \
    --glob '!**/*test*' \
    --glob '!*_test.go' \
    --glob '!**/node_modules/**' \
    --glob '!**/dist/**' \
    --glob '!**/target/**' \
    --glob '!**/tooling/scripts/**' \
    --glob '!**/scripts/checks/**' \
    --glob '!**/docs/**' \
    --glob '!**/data/**' \
    >"$tmp_output" 2>"$tmp_output.err" || rc=$?
  case "$rc" in
    0)
      local unwaived
      unwaived="$(WAIVER_TOKEN="$waiver_token" perl -ne '
        chomp;
        next unless /^(.*):([0-9]+):(.*)$/;
        my ($file, $line_no, $text) = ($1, $2, $3);
        my $token = $ENV{WAIVER_TOKEN};
        my $comment_re = qr{(?://|/\*|\*)\s*\Q$token\E};
        if ($text =~ $comment_re) {
          next;
        }
        my $prev = "";
        if ($line_no > 1 && open my $fh, "<", $file) {
          my $n = 0;
          while (<$fh>) {
            $n++;
            if ($n == $line_no - 1) {
              $prev = $_;
              last;
            }
          }
          close $fh;
        }
        next if $prev =~ $comment_re;
        print "$_\n";
      ' "$tmp_output")"
      if [[ -n "$unwaived" ]]; then
        echo "[FAIL] $label"
        printf '%s\n' "$unwaived"
        failed=1
      else
        echo "[OK] $label"
      fi
      ;;
    1)
      echo "[OK] $label"
      ;;
    *)
      echo "[FAIL] $label (search error, rg exit $rc)"
      cat "$tmp_output.err"
      failed=1
      ;;
  esac
}

check_no_match_rust_before_tests() {
  local label="$1"
  local pattern="$2"
  shift 2
  : >"$tmp_output"
  local files_tmp="$tmp_output.files"
  local rc=0
  rg --no-ignore-dot --files "$@" \
    -g '*.rs' \
    -g '!**/generated/**' \
    -g '!**/*test*' \
    -g '!**/tests/**' \
    -g '!**/benches/**' \
    -g '!**/examples/**' \
    -g '!**/src/bin/**' \
    -g '!**/build.rs' \
    -g '!**/node_modules/**' \
    -g '!**/dist/**' \
    -g '!**/target/**' \
    -g '!**/tooling/scripts/**' \
    -g '!**/scripts/checks/**' \
    -g '!**/docs/**' \
    -g '!**/data/**' \
    >"$files_tmp" 2>"$tmp_output.err" || rc=$?
  case "$rc" in
    0) ;;
    1)
      rm -f "$files_tmp"
      echo "[OK] $label"
      return 0
      ;;
    *)
      rm -f "$files_tmp"
      echo "[FAIL] $label (search error, rg exit $rc)"
      cat "$tmp_output.err"
      failed=1
      return 0
      ;;
  esac
  local file
  while IFS= read -r file; do
    [[ -n "$file" ]] || continue
    awk -v pattern="$pattern" '
      /^[[:space:]]*#\[cfg\(test\)\]/ { exit }
      $0 ~ pattern { printf "%s:%d:%s\n", FILENAME, NR, $0 }
    ' "$file" >>"$tmp_output"
  done <"$files_tmp"
  rm -f "$files_tmp"
  if [[ -s "$tmp_output" ]]; then
    echo "[FAIL] $label"
    cat "$tmp_output"
    failed=1
  else
    echo "[OK] $label"
  fi
}

check_no_match_multiline() {
  local label="$1"
  local pattern="$2"
  shift 2
  # The pattern goes through -e. As a trailing positional it became a path,
  # "$@" put the target first as the pattern, rg exited 2, and every gate
  # reported OK without searching (negative-tested 2026-11-01).
  local rc=0
  # "$@" (target and include globs) comes first: in rg the last matching glob wins.
  # --no-ignore-dot keeps generated-project .ignore from blinding this check.
  rg --no-ignore-dot -n -U -e "$pattern" "$@" \
    --glob '!**/generated/**' \
    --glob '!**/*test*' \
    --glob '!*_test.go' \
    --glob '!**/node_modules/**' \
    --glob '!**/dist/**' \
    --glob '!**/target/**' \
    --glob '!**/tooling/scripts/**' \
    --glob '!**/scripts/checks/**' \
    --glob '!**/docs/**' \
    --glob '!**/data/**' \
    >"$tmp_output" 2>"$tmp_output.err" || rc=$?
  case "$rc" in
    0)
      echo "[FAIL] $label"
      cat "$tmp_output"
      failed=1
      ;;
    1)
      echo "[OK] $label"
      ;;
    *)
      echo "[FAIL] $label (search error, rg exit $rc)"
      cat "$tmp_output.err"
      failed=1
      ;;
  esac
}

check_no_match_with_waiver() {
  local label="$1"
  local waiver_token="$2"
  local pattern="$3"
  shift 3
  local rc=0
  rg --no-ignore-dot -n -e "$pattern" "$@" \
    --glob '!**/generated/**' \
    --glob '!**/*test*' \
    --glob '!*_test.go' \
    --glob '!**/node_modules/**' \
    --glob '!**/dist/**' \
    --glob '!**/target/**' \
    --glob '!**/tooling/scripts/**' \
    --glob '!**/scripts/checks/**' \
    --glob '!**/docs/**' \
    --glob '!**/data/**' \
    >"$tmp_output" 2>"$tmp_output.err" || rc=$?
  case "$rc" in
    0)
      local unwaived
      unwaived="$(WAIVER_TOKEN="$waiver_token" perl -ne '
        chomp;
        next unless /^(.*):([0-9]+):(.*)$/;
        my ($file, $line_no, $text) = ($1, $2, $3);
        my $token = $ENV{WAIVER_TOKEN};
        my $comment_re = qr{(?://|/\*|\*)\s*\Q$token\E};
        if ($text =~ $comment_re) {
          next;
        }
        my $prev = "";
        if ($line_no > 1 && open my $fh, "<", $file) {
          my $n = 0;
          while (<$fh>) {
            $n++;
            if ($n == $line_no - 1) {
              $prev = $_;
              last;
            }
          }
          close $fh;
        }
        next if $prev =~ $comment_re;
        print "$_\n";
      ' "$tmp_output")"
      if [[ -n "$unwaived" ]]; then
        echo "[FAIL] $label"
        printf '%s\n' "$unwaived"
        failed=1
      else
        echo "[OK] $label"
      fi
      ;;
    1)
      echo "[OK] $label"
      ;;
    *)
      echo "[FAIL] $label (search error, rg exit $rc)"
      cat "$tmp_output.err"
      failed=1
      ;;
  esac
}

check_no_match_rust_before_tests() {
  local label="$1"
  local pattern="$2"
  shift 2
  : >"$tmp_output"
  local files_tmp="$tmp_output.files"
  local rc=0
  rg --no-ignore-dot --files "$@" \
    -g '*.rs' \
    -g '!**/generated/**' \
    -g '!**/*test*' \
    -g '!**/tests/**' \
    -g '!**/benches/**' \
    -g '!**/examples/**' \
    -g '!**/src/bin/**' \
    -g '!**/build.rs' \
    -g '!**/node_modules/**' \
    -g '!**/dist/**' \
    -g '!**/target/**' \
    -g '!**/tooling/scripts/**' \
    -g '!**/scripts/checks/**' \
    -g '!**/docs/**' \
    -g '!**/data/**' \
    >"$files_tmp" 2>"$tmp_output.err" || rc=$?
  case "$rc" in
    0) ;;
    1)
      rm -f "$files_tmp"
      echo "[OK] $label"
      return 0
      ;;
    *)
      rm -f "$files_tmp"
      echo "[FAIL] $label (search error, rg exit $rc)"
      cat "$tmp_output.err"
      failed=1
      return 0
      ;;
  esac
  local file
  while IFS= read -r file; do
    [[ -n "$file" ]] || continue
    awk -v pattern="$pattern" '
      /^[[:space:]]*#\[cfg\(test\)\]/ { exit }
      $0 ~ pattern { printf "%s:%d:%s\n", FILENAME, NR, $0 }
    ' "$file" >>"$tmp_output"
  done <"$files_tmp"
  rm -f "$files_tmp"
  if [[ -s "$tmp_output" ]]; then
    echo "[FAIL] $label"
    cat "$tmp_output"
    failed=1
  else
    echo "[OK] $label"
  fi
}

check_absent_path() {
  local label="$1"
  # Not "path": in zsh that name is tied to PATH, and a local one hid git from
  # is_tracked_path, so tracked artifacts passed as "local ignored".
  local candidate="$2"
  if [[ -e "$candidate" ]]; then
    if is_tracked_path "$candidate"; then
      echo "[FAIL] $label"
      echo "$candidate"
      failed=1
    else
      echo "[OK] $label (local ignored artifact)"
    fi
  else
    echo "[OK] $label"
  fi
}

# A goto statement is `goto label`. A method named goto (Playwright's
# page.goto(url)) is a navigation call, not control flow, so the rule matches
# the statement form only: not after a dot, followed by a label.
check_no_match "CP no goto in handwritten sources" "(^|[^.[:alnum:]_])goto[[:space:]]+[[:alpha:]_]" "$target" --glob '*.go' --glob '*.rs' --glob '*.ts' --glob '*.tsx'
# Audited unsafe sites. Each one owns a documented contract and a test:
#   scratch/arena.go          typed arena views; CP-49 forbids pointer-carrying types
#   kernellane/punch_darwin.go fcntl(F_PUNCHHOLE) takes a struct pointer
#   transport/transport.go    allocator-backed envelope ids; borrow WARNING on callers
check_no_match "CP no unsafe in handwritten Go sources" "(\"unsafe\"|\\bunsafe\\.)" "$target" --glob '*.go' --glob '!**/*.pb.go' --glob '!**/foundation/runtime-sdk/**' --glob '!**/runtime-sdk/**' --glob '!**/server-kit/go/scratch/arena.go' --glob '!**/server-kit/go/kernellane/punch_darwin.go' --glob '!**/runtime-transport/go/transport/transport.go'
check_no_match "CP JSON marshal/unmarshal errors checked" "(_\\s*=\\s*json\\.Unmarshal|[A-Za-z0-9_]+\\s*,\\s*_\\s*:=\\s*json\\.Marshal|_\\s*,\\s*[A-Za-z0-9_]+\\s*:=\\s*json\\.Marshal)" "$target" --glob '*.go'
check_no_match_rust_before_tests "CP no unwrap/todo/dbg in Rust runtime code" "(^|[^[:alnum:]_])(unwrap|todo!|dbg!)[[:space:]]*[(]" "$target"
check_no_match_with_waiver "CP no blocking Atomics.wait on browser main/runtime code" "cp:allow-worker-wait" "\\bAtomics\\.wait\\s*\\(" "$target" --glob '*.ts' --glob '*.tsx' --glob '*.js' --glob '*.jsx'
check_no_match_with_waiver "CP no direct MutationObserver construction" "cp:allow-mutation-observer" "\\bnew\\s+([A-Za-z0-9_]+\\.)?MutationObserver\\s*\\(" "$target" --glob '*.ts' --glob '*.tsx' --glob '*.js' --glob '*.jsx'
check_no_match "CP no localeCompare on timestamp fields in frontend" "\\b(created_at|updated_at|timestamp)\\.localeCompare\\s*\\(" "$target" --glob '*.ts' --glob '*.tsx' --glob '*.js' --glob '*.jsx'
check_no_match "CP no transition-all in frontend motion" "transition\\s*:\\s*['\"]?all\\b|transition-all" "$target" --glob '*.ts' --glob '*.tsx' --glob '*.css'
check_no_match "CP no large runtime buffer expansion" "runtime.{0,32}buffer.{0,32}(8192|16384|32768|65536)|buffer.{0,32}runtime.{0,32}(8192|16384|32768|65536)" "$target" --glob '*.go' --glob '*.rs' --glob '*.ts' --glob '*.tsx'
check_no_match "CP internal Go avoids JSON gRPC compatibility dispatch" "grpcsvc\\.Dispatch\\s*\\(|grpcsvc\\.Envelope\\b" "$target" --glob '*.go' --glob '!**/foundation/**' --glob '!**/server-kit/go/grpcsvc/**'
check_no_match "CP no zero-duration Go timer placeholders" "\\btime\\.NewTimer\\s*\\(\\s*0\\s*\\)|\\bNewTimer\\s*\\(\\s*0\\s*\\)" "$target" --glob '*.go'
check_no_match "CP-49 scratch arena typed allocations hold no Go pointers" "\\b(scratch\\.)?(Alloc|AllocSlice|QueryAllArena)\\[\\s*(\\*|\\[\\]|map\\[|string\\b|any\\b|interface\\b|chan\\b|func\\b|error\\b)" "$target" --glob '*.go'
check_no_match_multiline "CP channel close must not use select-default race guard" "select\\s*\\{[\\s\\S]{0,240}default:\\s*\\n\\s*close\\s*\\(" "$target" --glob '*.go'
check_no_match_multiline "CP WaitGroup Add must happen before goroutine launch" "go\\s+func[\\s\\S]{0,240}\\b([A-Za-z0-9_]*wg|wg|group)\\.Add\\s*\\(" "$target" --glob '*.go'

if [[ "$strict_foundation" == "true" ]]; then
  # A JSON ABI boundary that runs once for each command, not on a hot path, needs an inline
  # cp:allow-json-boundary waiver with its reason. Unwaived JSON still fails.
  check_no_match_with_waiver "CP foundation runtime SDK hot path avoids JSON materialization" "cp:allow-json-boundary" "JSON\\.(parse|stringify)|map\\[string\\](any|interface\\{\\})" "$target/runtime-sdk" --glob '*.go' --glob '*.rs' --glob '*.ts' --glob '*.tsx'
  check_no_match "CP foundation consumers do not open raw websocket lanes" "__OVASABI_.*WEBSOCKET|window\\.__OVASABI_.*WS|new\\s+WebSocket\\s*\\(" "$target/frontend-kit" "$target/ui-minimal" --glob '*.ts' --glob '*.tsx'
  check_no_match "CP foundation no gRPC compatibility envelope as default" "grpcsvc\\.Envelope" "$target/server-kit" --glob '*.go'
  check_no_match "CP foundation app up migrations avoid destructive drops" "^\\s*drop\\s+(table|type|function|index|schema)\\b" "$target" --glob '*up.sql' --glob '!**/server-kit/sql/river_setup.up.sql'
fi

check_absent_path "No checked-in dist artifacts" "$target/dist"
check_absent_path "No checked-in frontend dist artifacts" "$target/frontend/dist"
check_absent_path "No checked-in node_modules" "$target/node_modules"
check_absent_path "No checked-in macOS residue" "$target/.DS_Store"

if [[ "$failed" -ne 0 ]]; then
  echo "coding practices check failed"
  exit 1
fi

echo "coding practices check passed"
