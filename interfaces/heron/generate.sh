#!/usr/bin/env bash
# Writes documents/<interface>.sparrow, the canonical interface documents
# Go embeds, from the Heron tree of each interface here, with
# `heron generate sparrow`. With --check it writes nothing and fails when a
# document is stale. HERON names a heron binary; otherwise the version
# below is built into .heron/bin.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
docs="$here/../documents"
# heron is our own tool: pinned so that every checkout writes the same bytes.
version=86b2c793d3418f6c9cb31b443b63868c4549320f
heron="${HERON:-}"
if [ -z "$heron" ]; then
  heron="$here/.heron/bin/heron"
  if [ ! -x "$heron" ] || [ "$(cat "$here/.heron/bin/version" 2>/dev/null)" != "$version" ]; then
    GOBIN="$here/.heron/bin" go install "github.com/aiviarium/heron/cmd/heron@$version"
    echo "$version" > "$here/.heron/bin/version"
  fi
fi
check=false
[ "${1:-}" = "--check" ] && check=true
stale=0
for tree in "$here"/*/index.heron; do
  dir="$(dirname "$tree")"
  name="$(basename "$dir")"
  [ "$name" = lib ] && continue
  (cd "$dir" && "$heron" generate sparrow >/dev/null)
  out="$dir/.heron/sparrow/$name.interface.sparrow"
  if $check; then
    cmp -s "$out" "$docs/$name.sparrow" || { echo "stale: documents/$name.sparrow" >&2; stale=1; }
  else
    mkdir -p "$docs"
    cp "$out" "$docs/$name.sparrow"
  fi
done
[ "$stale" = 0 ] || { echo "run interfaces/heron/generate.sh" >&2; exit 1; }
