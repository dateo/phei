#!/bin/sh
# Copies the dateo tokens and IBM Plex from the released @dateo/tokens package
# into internal/web/static/dateo/ (embedded, served at /dateo/). To update:
# raise VERSION and run this from the repository root. Never edit the copies.
set -eu
VERSION=0.1.1
out=internal/web/static/dateo
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
(cd "$tmp" && npm pack --silent "@dateo/tokens@$VERSION" >/dev/null && tar xzf "dateo-tokens-$VERSION.tgz")
rm -rf "$out" && mkdir -p "$out"
cp "$tmp/package/dist/tokens.css" "$out/"
cp -R "$tmp/package/dist/fonts" "$out/"
echo "@dateo/tokens $VERSION" > "$out/VERSION"
