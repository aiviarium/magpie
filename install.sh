#!/bin/sh
# Installs magpie, one program for the server and its command line, from
# the release for this machine, checked against the release's SHA256SUMS.
#
#   curl -fsSL https://raw.githubusercontent.com/aiviarium/magpie/main/install.sh | sh
#       the command line, into ~/.local/bin (/usr/local/bin as root), on Linux or macOS
#   ... | sudo sh -s -- server [FLAGS]
#       then `magpie server install FLAGS` on this machine (Ubuntu 24.04)
#
# MAGPIE_VERSION picks a release tag such as v0.1.0 (default: the latest).
# MAGPIE_INSTALL_DIR picks the command line's folder. MAGPIE_DOWNLOAD_URL
# takes the files from another place instead of the release, such as
# file:///tmp/dist.
set -eu

repo=aiviarium/magpie
version=${MAGPIE_VERSION:-latest}
mode=client
case "${1:-}" in
  server) mode=$1; shift ;;
  client) shift ;;
  -h|--help) sed -n '2,13p' "$0" 2>/dev/null | sed 's/^# \{0,1\}//'; exit 0 ;;
  '') ;;
  *) printf 'install: %s is not client or server\n' "$1" >&2; exit 2 ;;
esac

fail() { printf 'install: %s\n' "$1" >&2; exit 1; }

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) fail "no release for $(uname -s)" ;;
esac
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) fail "no release for $(uname -m)" ;;
esac
if [ "$mode" = server ]; then
  [ "$os" = linux ] || fail "a Magpie server runs on Linux"
  [ "$(id -u)" = 0 ] || fail "installing a server needs root: run it with sudo sh -s -- server ..."
  dir=/usr/local/bin
elif [ -n "${MAGPIE_INSTALL_DIR:-}" ]; then
  dir=$MAGPIE_INSTALL_DIR
elif [ "$(id -u)" = 0 ]; then
  dir=/usr/local/bin
else
  dir=$HOME/.local/bin
fi

asset=magpie-$os-$arch
command -v curl >/dev/null || fail "curl is needed"
# macOS has shasum rather than sha256sum.
if command -v sha256sum >/dev/null; then
  sum() { sha256sum "$1" | cut -d' ' -f1; }
elif command -v shasum >/dev/null; then
  sum() { shasum -a 256 "$1" | cut -d' ' -f1; }
else
  fail "sha256sum or shasum is needed"
fi

if [ -n "${MAGPIE_DOWNLOAD_URL:-}" ]; then
  url=${MAGPIE_DOWNLOAD_URL%/}
elif [ "$version" = latest ]; then
  url=https://github.com/$repo/releases/latest/download
else
  url=https://github.com/$repo/releases/download/$version
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
get() {
  curl -fsSL --retry 3 --connect-timeout 20 --max-time 600 -o "$work/$1" "$url/$1" || fail "could not download $url/$1"
}
get "$asset"
get SHA256SUMS
want=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1; exit }' "$work/SHA256SUMS")
[ -n "$want" ] || fail "SHA256SUMS names no $asset"
[ "$(sum "$work/$asset")" = "$want" ] || fail "$asset does not match its SHA-256 in SHA256SUMS"
chmod 755 "$work/$asset"
"$work/$asset" --version >/dev/null 2>&1 || fail "$asset does not run on this machine"

mkdir -p "$dir"
# A rename over the old program, so a running magpie keeps its file.
cp "$work/$asset" "$dir/.magpie.new"
mv -f "$dir/.magpie.new" "$dir/magpie"
printf 'Installed %s as %s\n' "$("$dir/magpie" --version)" "$dir/magpie"

if [ "$mode" = server ]; then
  # Run from curl | sh, standard input is this script: questions are asked
  # on the terminal instead.
  if [ ! -t 0 ] && (: </dev/tty) 2>/dev/null; then
    exec </dev/tty
  fi
  exec "$dir/magpie" server install "$@"
fi
case ":$PATH:" in
  *":$dir:"*) ;;
  *) printf 'Add %s to your PATH to run it as magpie.\n' "$dir" ;;
esac
