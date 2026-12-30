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

scripts=('*.test.ts' '*.test.mjs' '*.node-test.mjs' 'frontend/screenshots/*.ts' 'frontend/screenshots/*.mjs')
report "$(git grep --untracked -nE 'waitForTimeout\(|timers/promises' -- "${scripts[@]}" || true)"

# A delay on a fake clock takes no time. The callback comes before the delay, so
# Playwright's test.setTimeout(limit) doesn't match.
while IFS= read -r file; do
  if ! grep -qE 'useFakeTimers|mock\.timers\.enable' "$file"; then
    report "$(grep -nHE 'setTimeout\([A-Za-z_(][^;]*, *[1-9]' "$file")"
  fi
done < <(git grep --untracked -lE 'setTimeout\([A-Za-z_(][^;]*, *[1-9]' -- "${scripts[@]}" || true)

if ((found)); then
  echo "Tests must not wait on the real clock. See docs/internal/development.md#timing-checks." >&2
  exit 1
fi
