#!/usr/bin/env bash
# Reports real waits in tests that the Go timing analyzers cannot see.
# See docs/internal/development.md#timing-checks.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

found=0
report() {
  if [[ -n $1 ]]; then
    printf '%s\n' "$1" >&2
    found=1
  fi
}

report "$(git grep --untracked -nE '\bsleep [0-9]|"sleep"|pg_sleep' -- '*_test.go' 'internal/*test/*.go' || true)"
report "$(git grep --untracked -nE '(^|[;&|({]|\bdo|\bthen|\belse) *sleep ' -- 'scripts/test-*.sh' '*.test.sh' || true)"

# Lint in frontend/ covers its own scripts. These tests run outside it.
report "$(git grep --untracked -nE 'timers/promises|setTimeout\([^;]*, *[1-9]' -- 'scripts/*.test.mjs' || true)"

if ((found)); then
  echo "Tests must not wait on the real clock. See docs/internal/development.md#timing-checks." >&2
  exit 1
fi
