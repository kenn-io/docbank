#!/usr/bin/env bash
# Run the Go tests. DOCBANK_TEST_SHARD=1, 2 or 3 runs one of three parts, which
# together run every package once; unset runs them all.
set -euo pipefail

# The slowest packages, placed so that each shard takes about the same time on
# Linux and macOS. The other packages are dealt out in turn, so a new package
# always lands in one shard. A renamed package listed here fails its shard.
# Keep internal/blob in shard 1: CI starts its S3 test service only there.
hot_1='cmd/docbank internal/mcp internal/peoplestore internal/ingest internal/blob'
hot_2='internal/api internal/photostore internal/pdfproduction docbank document'
hot_3='internal/processing internal/store internal/querystore internal/processingstore'

# Name the results after the platform and SQLite build so every CI job
# writes a distinct gotestsum report.
cgo=purego
if [ "$(go env CGO_ENABLED)" = 1 ]; then
	cgo=cgo
fi
suite="$(go env GOOS)-$(go env GOARCH)-$cgo"

shard=${DOCBANK_TEST_SHARD:-}
packages=./...
case "$shard" in
"") ;;
1 | 2 | 3)
	module=$(go list -m)
	all=$(go list -tags fts5 ./...)
	hot=
	for name in $hot_1 $hot_2 $hot_3; do hot+="$module/$name"$'\n'; done
	rest=$(grep -vxF -- "$hot" <<<"$all" | awk -v shard="$shard" 'NR % 3 == shard - 1')
	mine="hot_$shard"
	packages=
	for name in ${!mine}; do packages+="./$name "; done
	packages+=${rest//$'\n'/ }
	suite+="-shard-$shard"
	;;
*)
	echo "DOCBANK_TEST_SHARD must be 1, 2 or 3, not $shard" >&2
	exit 1
	;;
esac

mkdir -p gotestsum
scripts/with-test-tmpdir.sh go tool gotestsum --format pkgname-and-test-fails --format-icons text \
	--jsonfile "gotestsum/$suite.json" \
	--packages "$packages" -- -shuffle=on -timeout 20m -tags fts5 "$@"
