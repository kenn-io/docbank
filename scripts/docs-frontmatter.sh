#!/usr/bin/env bash
set -euo pipefail

base=$(git rev-parse --verify --end-of-options "${DOCS_BASE-HEAD}^{commit}")
# Local checks compare tracked working files with HEAD. Prek hides unstaged
# changes, and CI checks the merge candidate against its event's base commit.
git diff --name-only -z --diff-filter=ACMR "$base" -- ':(icase)*.md' \
  ':(exclude,glob)**/testdata/**' ':(exclude)internal/mcp/agentguide/**' | {
    files=()
    while IFS= read -r -d '' file; do
      files+=("$file")
    done
    if ((${#files[@]})); then
      go run go.kenn.io/kit/cmd/kennlint@v0.71.0 frontmatter -changed "$base" -- "${files[@]}" || {
        echo "Add type, title, description and generated, or advance generated.at for a substantive edit. See https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md and rerun make docs-frontmatter." >&2
        exit 1
      }
    fi
  }
