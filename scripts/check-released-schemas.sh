#!/usr/bin/env bash
# Compare each fixture named for a release with that tag's schema.sql. Requires
# release tags. Read only the tags that fixtures name: a new release must never
# change the result for a tree that has not changed.
set -euo pipefail

status=0
for fixture in internal/store/testdata/schema-v[0-9]*.sql; do
  tag=${fixture##*/schema-}
  tag=${tag%.sql}
  # This fixture holds one release's added statements, not a whole schema.
  if [[ $tag == *-addition ]]; then
    continue
  fi
  if ! git rev-parse -q --verify "refs/tags/$tag^{commit}" >/dev/null; then
    echo "$fixture names tag $tag, which is not in this clone. Run git fetch --tags against the upstream repository. If no release has that tag, rename the file to schema-nightly-v<version>.sql." >&2
    status=1
    continue
  fi
  if ! git show "refs/tags/$tag:internal/store/schema.sql" | cmp - "$fixture"; then
    echo "$fixture must be an exact copy of internal/store/schema.sql at tag $tag" >&2
    status=1
  fi
done
exit "$status"
