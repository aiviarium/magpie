#!/usr/bin/env bash
# The rolling dev prerelease of main: the release files, stamped with the
# commit, on one permanent prerelease named dev. The pack scripts name the
# tarballs with the stamp already (DEV_SHA); this script stamps the other
# file names in DIST_DIR, writes SHA256SUMS-<sha> over the stamped files, and
# publishes them: it creates the dev release when it is missing, moves the
# dev tag to this commit (the only tag it writes), uploads with --clobber,
# and deletes the assets of commits older than the last 20 on origin/main.
# A vX.Y.Z tag still publishes a real release; this touches none of those.
#
#   scripts/dev-release.sh [--dry-run] DIST_DIR SHA
#
# SHA is the 12-character commit stamp. --dry-run stamps and prints the gh
# and git commands it would run, running none, so a branch can be tried
# before it merges. GITHUB_SHA, as GitHub Actions sets it, is the commit the
# release points at; without it the script uses HEAD. Needs gh signed in,
# except for the dry run.
set -euo pipefail

dry=0
if [ "${1:-}" = --dry-run ]; then dry=1; shift; fi
dir="${1:?usage: scripts/dev-release.sh [--dry-run] DIST_DIR SHA}"
sha="${2:?usage: scripts/dev-release.sh [--dry-run] DIST_DIR SHA}"
case "$sha" in
  [0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]) ;;
  *) echo "dev-release: $sha is not a 12-character commit stamp" >&2; exit 2 ;;
esac
dir="$(cd "$dir" && pwd)"
if [ -z "$(ls -A "$dir")" ]; then
  echo "dev-release: $dir is empty" >&2
  exit 2
fi

# The dist build wrote SHA256SUMS, and maybe its signature, over pre-stamp
# names; the stamped sums below replace both.
rm -f "$dir/SHA256SUMS" "$dir/SHA256SUMS.sig"

# A file name that already ends in a 12-character stamp is left alone (the
# pack scripts name the tarballs); every other one gets the stamp before its
# extension: rookery-linux-amd64[.exe] -> rookery-linux-amd64-<sha>[.exe],
# release.json -> release-<sha>.json.
stamp='-([0-9a-f]{12})(\.[A-Za-z0-9.]+)?$'
for f in "$dir"/*; do
  if [ ! -f "$f" ]; then continue; fi
  name="${f##*/}"
  if [[ "$name" =~ $stamp ]]; then continue; fi
  ext=
  case "$name" in *.*) ext=".${name##*.}"; name="${name%.*}" ;; esac
  mv "$f" "$dir/$name-$sha$ext"
done

(cd "$dir" && sha256sum -- * > "SHA256SUMS-$sha")

target="${GITHUB_SHA:-$(git rev-parse HEAD)}"
notes="Rolling builds of main, stamped with the commit. Not a release: use a vX.Y.Z release for anything you install. Assets of the last 20 commits are kept."

if [ "$dry" = 1 ]; then
  echo "dry run: $dir is stamped; these commands were not run:"
  echo "gh release create dev --prerelease --latest=false --title 'dev (rolling builds of main)' --notes '$notes' --target $target"
  echo "git tag -f dev $target && git push -f origin refs/tags/dev"
  echo "gh release upload dev --clobber $(cd "$dir" && echo *)"
  echo "gh release edit dev --prerelease --latest=false"
  echo "# then, every asset whose stamp is not one of the last 20 commits of origin/main: gh release delete-asset dev NAME -y"
  exit 0
fi

# One permanent release, created once; after that its tag moves and its
# assets change.
if ! gh release view dev >/dev/null 2>&1; then
  gh release create dev --prerelease --latest=false --title "dev (rolling builds of main)" \
    --notes "$notes" --target "$target"
fi

# The release's tag, moved to this commit. No workflow triggers on it:
# every tags: filter in this repository is v* or narrower.
git tag -f dev "$target"
git push -f origin refs/tags/dev

gh release upload dev --clobber -- "$dir"/*
gh release edit dev --prerelease --latest=false

# The assets of the last 20 commits of origin/main stay; the rest go. An
# asset with no stamp in its name is left alone.
ref=origin/main
if ! git rev-parse --verify -q "$ref" >/dev/null 2>&1; then
  echo "dev-release: no $ref here; keeping only this commit's assets" >&2
  kept=$sha
else
  kept=$(git log -20 --format=%H "$ref" | cut -c1-12)
fi
for name in $(gh release view dev --json assets --jq '.assets[].name'); do
  if ! [[ "$name" =~ $stamp ]]; then continue; fi
  if printf '%s\n' "$kept" | grep -qx "${BASH_REMATCH[1]}"; then continue; fi
  echo "dev-release: deleting $name"
  gh release delete-asset dev "$name" -y
done
