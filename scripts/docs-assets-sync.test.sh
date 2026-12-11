#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
test_root="$(mktemp -d)"
trap 'rm -rf -- "$test_root"' EXIT INT TERM

for variable in $(env | sed -n 's/^\(GIT_[A-Za-z0-9_]*\)=.*/\1/p'); do
  unset "$variable"
done
export GIT_CONFIG_GLOBAL="$test_root/gitconfig"
export GIT_CONFIG_NOSYSTEM=1

manifest="$test_root/docs-assets.txt"
cache="$test_root/cache"
# The script reads local branches from the repository it lives in.
local_repo="$test_root/repo"
sync_script="$local_repo/scripts/sync-docs-assets.sh"
mkdir -p "$local_repo/scripts"
cp "$script_dir/sync-docs-assets.sh" "$sync_script"
remote="$test_root/remote.git"
fixture="$test_root/fixture"
if command -v sha256sum >/dev/null 2>&1; then
  checksum() { sha256sum "$@"; }
else
  checksum() { shasum -a 256 "$@"; }
fi

# The Vercel build image has these tools but no diff utility.
sync_bin="$test_root/bin"
mkdir -p "$sync_bin"
for tool in awk bash basename dirname find git grep mkdir mktemp mv od rm sh sort tr uniq wc; do
  ln -s "$(command -v "$tool")" "$sync_bin/$tool"
done
for tool in sha256sum shasum; do
  if executable=$(command -v "$tool"); then
    ln -s "$executable" "$sync_bin/$tool"
  fi
done

fail() {
  printf 'docs asset sync test failed: %s\n' "$1" >&2
  exit 1
}

write_png() {
  local destination="$1"
  local payload="${2:-synthetic png payload}"
  mkdir -p "$(dirname "$destination")"
  printf '\211PNG\r\n\032\n' > "$destination"
  printf '%s\n' "$payload" >> "$destination"
}

# Publishes a new orphan docs-assets commit, replacing the branch like an
# accepted capture does.
publish() {
  local mode="$1"
  rm -rf -- "$fixture"
  git init --quiet "$fixture"
  git -C "$fixture" config user.name "Docbank Test"
  git -C "$fixture" config user.email "docbank-test@example.invalid"
  case "$mode" in
    valid)
      write_png "$fixture/one.png"
      ;;
    updated)
      write_png "$fixture/one.png" "updated synthetic png payload"
      ;;
    extra)
      write_png "$fixture/one.png"
      write_png "$fixture/extra.png"
      ;;
    malformed)
      printf 'not a png\n' > "$fixture/one.png"
      ;;
    oversized)
      write_png "$fixture/one.png"
      dd if=/dev/zero bs=1048576 count=11 >> "$fixture/one.png" 2>/dev/null
      ;;
    nested)
      write_png "$fixture/one.png"
      write_png "$fixture/nested/two.png"
      ;;
    *)
      fail "unknown fixture mode $mode"
      ;;
  esac
  git -C "$fixture" add .
  git -C "$fixture" commit --quiet -m "docs assets fixture"
  fixture_commit="$(git -C "$fixture" rev-parse HEAD)"
  git -C "$fixture" push --quiet --force "$remote" "HEAD:refs/heads/docs-assets"
}

create_remote() {
  rm -rf -- "$remote"
  git init --bare --quiet "$remote"
  publish "$1"
}

run_sync() {
  DOCBANK_DOCS_ASSETS_REMOTE="$remote" \
  DOCBANK_DOCS_ASSETS_MANIFEST="$manifest" \
  DOCBANK_DOCS_ASSETS_CACHE="$cache" \
  DOWNLOAD_RETRY='' \
  PATH="$sync_bin" \
    "$sync_script"
}

expect_synced() {
  local label="$1"
  local commit="$2"
  local source="$3"
  local synced
  synced="$(run_sync)" || fail "$label failed"
  test "$synced" = "$cache/$commit" || fail "$label synced $synced, not $commit"
  cmp "$source" "$synced/one.png" || fail "$label cached PNG differs from the source"
}

expect_failure() {
  local label="$1"
  if run_sync >"$test_root/stdout" 2>"$test_root/stderr"; then
    fail "$label unexpectedly succeeded"
  fi
}

printf 'one.png\n' > "$manifest"
create_remote valid
expect_synced "valid tip" "$fixture_commit" "$fixture/one.png"
destination="$cache/$fixture_commit"
test -f "$destination/.sha256" || fail "checksum record was not cached"
expect_synced "cached tip" "$fixture_commit" "$fixture/one.png"

publish updated
updated_commit="$fixture_commit"
cp "$fixture/one.png" "$test_root/updated.png"
expect_synced "new tip" "$updated_commit" "$test_root/updated.png"

# A local docs-assets branch is used only when asked for.
git init --quiet "$local_repo"
git -C "$local_repo" fetch --quiet "$remote" "refs/heads/docs-assets:refs/heads/docs-assets"
publish valid
local_commit="$(git -C "$local_repo" rev-parse refs/heads/docs-assets)"
test "$local_commit" = "$updated_commit" || fail "local branch fixture is wrong"
expect_synced "stale local branch" "$fixture_commit" "$fixture/one.png"
export DOCBANK_DOCS_USE_LOCAL_ASSET_BRANCHES=1
expect_synced "local branch" "$local_commit" "$test_root/updated.png"
unset DOCBANK_DOCS_USE_LOCAL_ASSET_BRANCHES
destination="$cache/$fixture_commit"
before_checksum="$(checksum "$destination/one.png")"

printf 'one.png\ntwo.png\n' > "$manifest"
expect_failure "missing manifest member"
test "$(checksum "$destination/one.png")" = "$before_checksum" ||
  fail "failed sync changed the previous cache"

printf 'nested/one.png\n' > "$manifest"
expect_failure "nested manifest name"

printf 'one.png\none.png\n' > "$manifest"
expect_failure "duplicate manifest name"

printf 'one.png\n\n' > "$manifest"
expect_failure "blank manifest entry"

printf 'one.jpg\n' > "$manifest"
expect_failure "unsupported manifest extension"

printf 'one.png\n' > "$manifest"
create_remote extra
expect_failure "unmanifested PNG"

create_remote malformed
expect_failure "invalid PNG signature"

create_remote oversized
expect_failure "oversized PNG"

create_remote nested
expect_failure "nested tree entry"

rm -rf -- "$remote"
git init --bare --quiet "$remote"
expect_failure "missing docs-assets branch"

printf 'docs asset sync tests passed\n'
