#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Bump the VERSION files of every module to YY.MM.<short-sha>.
# Run from the repo root (or anywhere — the script resolves its own path).
#
#   $ ./scripts/bump-version.sh
#   wrote 26.05.2ce6d86 to backend, agent, ui
#
# CI hook: call this from the build pipeline before `docker compose build`
# so the image carries the SHA it was built from. Manual hook: call before
# tagging a release.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

if ! command -v git >/dev/null 2>&1; then
    echo "git not in PATH" >&2
    exit 1
fi

short_sha="$(git rev-parse --short HEAD 2>/dev/null || true)"
if [ -z "$short_sha" ]; then
    echo "not a git repository (or no commits yet)" >&2
    exit 1
fi

yymm="$(date +%y.%m)"
version="${yymm}.${short_sha}"

# Append `-dirty` when the working tree has uncommitted changes — makes it
# obvious which artefacts came off a clean tag vs an in-flight branch.
if ! git diff --quiet HEAD -- 2>/dev/null || ! git diff --cached --quiet 2>/dev/null; then
    version="${version}-dirty"
fi

modules=("modules/backend" "modules/agent" "modules/ui")
for m in "${modules[@]}"; do
    printf '%s\n' "$version" > "$m/VERSION"
done

echo "wrote $version to ${modules[*]##modules/}"
