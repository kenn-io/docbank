#!/usr/bin/env bash
set -euo pipefail

check="$PWD/scripts/docs-frontmatter.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd -P "$tmp"
git init -q
git config user.name Fixture
git config user.email fixture@example.org
mkdir -p docs internal/mcp/agentguide document/testdata
echo legacy > docs/legacy.md
echo obsolete > docs/obsolete.md
cat > "docs/a guide.md" << 'PAGE'
---
type: Guide
title: Sample guide
description: Learn how to use the sample.
generated: { by: human:test, at: "2026-01-01T12:00:00Z" }
---
# Sample guide

Text here.
PAGE
git add docs
git commit -qm base
bash "$check"
if DOCS_BASE=missing bash "$check" 2> /dev/null; then
  exit 1
fi

git rm -q docs/obsolete.md
echo exempt > docs/README.md
echo embedded > internal/mcp/agentguide/new.md
echo fixture > document/testdata/new.md
git add docs/README.md internal/mcp/agentguide/new.md document/testdata/new.md
bash "$check"

expect_failure() {
  if bash "$check" > output 2>&1; then
    echo "Expected failure for $1" >&2
    exit 1
  fi
  grep -F -- "$1" output
  grep -F 'make docs-frontmatter' output
}

echo missing > ./-new.md
git add -- -new.md
expect_failure -new.md
git rm -qf -- -new.md
sed 's/Text here./Edited text./' "docs/a guide.md" > edited
mv edited "docs/a guide.md"
bash "$check" > output 2>&1
grep -F 'content changed without a later generated.at' output
grep -F 'Warning: advance generated.at' output
git show 'HEAD:docs/a guide.md' | sed 's/Text here./Text\
here./' > "docs/a guide.md"
bash "$check" > output 2>&1
if grep -F 'Warning:' output; then
  exit 1
fi
