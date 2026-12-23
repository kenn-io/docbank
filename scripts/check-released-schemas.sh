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
  if ! git show "refs/tags/$tag:internal/store/schema.sql" | cmp - "$fixture"; then
    echo "$fixture must be an exact copy of internal/store/schema.sql at the existing tag $tag" >&2
    status=1
  fi
done
exit "$status"
