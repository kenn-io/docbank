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
      lint=(go run go.kenn.io/kit/cmd/kennlint@v0.86.0 frontmatter)
      "${lint[@]}" -- "${files[@]}" || {
        echo "Add type, title, description and generated. See https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md and rerun make docs-frontmatter." >&2
        exit 1
      }
      # An old edit time is only a reminder: whether an edit is substantive is
      # the writer's call.
      "${lint[@]}" -changed "$base" -- "${files[@]}" ||
        echo "Warning: advance generated.at on these pages if the edit is substantive." >&2
    fi
  }
