#!/usr/bin/env bash
# Fetch the Polaris SDK source at its pinned commit into build/polaris (gitignored), for the composite build
# in settings.gradle.kts. The build never reads a neighbouring checkout.
set -euo pipefail
COMMIT=943502ad2170711b96e54ff7c91d976029fc044d
URL=https://github.com/zibyn/polaris.git
DEST="$(dirname "$0")/../build/polaris"
if [ -d "$DEST/.git" ] && [ "$(git -C "$DEST" rev-parse HEAD 2>/dev/null || true)" = "$COMMIT" ]; then
  echo "polaris: already at $COMMIT"
  exit 0
fi
TMP="$DEST.tmp"
rm -rf "$TMP"
mkdir -p "$TMP"
git -C "$TMP" init -q
git -C "$TMP" remote add origin "$URL"
if ! git -C "$TMP" fetch -q --depth 1 origin "$COMMIT"; then
  rm -rf "$TMP"
  echo "polaris: could not fetch $COMMIT from $URL" >&2
  exit 1
fi
HEAD="$(git -C "$TMP" rev-parse FETCH_HEAD)"
if [ "$HEAD" != "$COMMIT" ]; then
  rm -rf "$TMP"
  echo "polaris: fetched $HEAD, expected $COMMIT" >&2
  exit 1
fi
git -C "$TMP" checkout -q --detach FETCH_HEAD
HEAD="$(git -C "$TMP" rev-parse HEAD)"
if [ "$HEAD" != "$COMMIT" ]; then
  rm -rf "$TMP"
  echo "polaris: checked out $HEAD, expected $COMMIT" >&2
  exit 1
fi
rm -rf "$DEST"
mv "$TMP" "$DEST"
echo "polaris: fetched $COMMIT into build/polaris"
