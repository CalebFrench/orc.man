#!/usr/bin/env bash
# Fetches the renderer the mockups use, at the exact version they were reviewed with.
#
# Not committed: Vditor's dist is 21MB and includes every highlight theme, language pack
# and icon set. The real app will vendor a subset through its own build; this script is
# only so a checkout of these mockups can be viewed as it was reviewed.
set -euo pipefail
cd "$(dirname "$0")"

VERSION=3.10.4

mkdir -p vditor
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

curl -sSL "https://registry.npmjs.org/vditor/-/vditor-${VERSION}.tgz" -o "$tmp/vditor.tgz"
tar xzf "$tmp/vditor.tgz" --strip-components=1 -C vditor package/dist

echo "vendored vditor ${VERSION} into $(cd vditor && pwd)/dist"
echo "open index.html over http — Vditor fetches its parts at runtime, so file:// will half-render"
