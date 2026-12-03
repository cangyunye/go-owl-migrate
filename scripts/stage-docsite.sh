#!/usr/bin/env bash
# Stage the docs portal into web/docsite/ so the web package can go:embed it
# (go:embed cannot reach parent directories, so the copy is regenerated before
# every build/test — mirrors are in the Makefile `web/docsite` target, the
# Taskfile `docsite` task and .github/workflows/build.yml).
#
# Besides docs-site/ itself this copies every markdown file under docs/,
# keeping subdirectories: the portal index links into docs/database-metadata/,
# docs/plans/, docs/test-plans/, … which a top-level-only copy turned into 404s
# inside release binaries. Internal working material (docs/superpowers) and the
# non-markdown diagram assets (docs/diagrams) stay out.
#
# The staged files are gitignored placeholders-overwrites; run
# `git restore web/docsite/` before committing.
set -euo pipefail

cd "$(dirname "$0")/.."

rm -rf web/docsite
mkdir -p web/docsite/docs
cp docs-site/index.html web/docsite/
cp -R docs-site/vendor web/docsite/vendor

staged=0
while IFS= read -r f; do
  rel="${f#docs/}"
  mkdir -p "web/docsite/docs/$(dirname "$rel")"
  cp "$f" "web/docsite/docs/$rel"
  staged=$((staged + 1))
done < <(find docs -name '*.md' -not -path 'docs/diagrams/*' -not -path 'docs/superpowers/*')

echo "Docs staged into web/docsite/ ($staged markdown files; placeholders overwritten; git restore web/docsite/ before committing)"
