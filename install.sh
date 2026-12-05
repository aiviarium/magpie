#!/bin/sh
# Installs magpie, one program for the server and its command line, from
# the release for this machine, checked against the release's SHA256SUMS and,
# with openssl 3.5 or newer, the signature of that list (SHA256SUMS.sig).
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
  -h|--help) sed -n '2,14p' "$0" 2>/dev/null | sed 's/^# \{0,1\}//'; exit 0 ;;
  '') ;;
  *) printf 'install: %s is not client or server\n' "$1" >&2; exit 2 ;;
esac

fail() { printf 'install: %s\n' "$1" >&2; exit 1; }
warn() { printf 'install: warning: %s\n' "$1" >&2; }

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
# The org's release keys, one per line as sparrow's go/releasesig/keys.txt has
# them: "mldsa65-ed25519 " and the base64 of the ML-DSA-65 public key (1952
# bytes) and the Ed25519 one (32). Two while a key rotates.
release_keys() {
  cat <<'KEYS'
mldsa65-ed25519 DVVFce7rYSE3SxPzimZmBaSfzsUYfNsZuNTJviNYs+zKeceBR8o+2vXanHQqiYNtRLQ8WPnob8tXiq/vEwqoh15Vj7YWU1kP5CkMnxpqQg22//8o8nTScB+hlop/19MGgnBACnkeCjJjflZvnKXne1dCkM6+tsaZq5vqdLHlikdNba0uTlYclTExfXfNAiKLc4siqgZJcdiSQo/cnzRCTqW8+CFNice5+cl+IGjIXgEWFQiRjYJZaQHdgFBsQcpZPR8yd5HqVwASfPs578ZMZNKilm0EC2uXGDn9bi4lfm1Qu9+VljUC531i9dnUa4OVyxu+8XUEp5JrKPTM8G9RrdI9KOqtrVIKlhBetCf7bwFXQ91oFmhOvvtfS2m5i4Bab9+/DR5/EFEAkPG3Ys2os8upR/2r5q3AJvQxrqt4m8nm1vka9BbCGWy29whK+r6wiwZUuzKnTBKYfJ2hvISXzzebJitJ5MW6ybEiOCcKJuekbXIP5g9jJ415nXgH/uBEZXjye/ycplyy7pw1syVlblnPzA3RKJbK1QZMljsWtaNbPvZLRMilsw5LffWyZtScJC13FNeeeGH2NBFJyUuM6+kVLODO/hUUTy1l/hlEtrXuKTP703N87cBGcX/pJmlKD2R5em2N0GI8mPO8U/rraxQHUghJFyImKi/1xHSO9R6m/4qi8YNLSWu4E6PD25jfTRFAjpgx38nyQ6ZxNwm4jqvt7LvuqutXdkE4o9V1J/x8OArQABm6s6D0CgRM3feWl3nIAyRX6S7bWaQta15cmSe7cXWOaI7piynJbSnDDzqTNLc68wuophEwMBHlC02xlwYHsHsVSxT3h8J5TkKzaoIdWJxiLaI0L2Mf7LcAuEYlO4AWYpM4aA3heLl9MK1gTtmEZ+W4nrFjvN/IT6ZHrrvYWTMB97RJhjQlRZPkgbuaLz42FumzJu7tOAIpqC9fqhk4eY1Xpc3smNmrWlWN63HUFm7eCZtI0kD/0L4ZvJzdZbgyL4ydXFK5dkixVrZIOSz2FYKfSmONpxZREh4DUnMOtY7qmj3rvS4RTnTohLW+dN02jqrZOJi4JuP5xqnZaR950Jbsfq5QbGkYJj698x6jeoAOFeu9XyU97dWpWcyctgQh1N7V6jGXdkqA9ZhcCrPfCgQpvijXX8TmSbdhrbQgq/ECYzbKKYaveaJsz0aMFRT0zAYQk0tEfC808yn7u8eX2PrKYLIWig2VO+LmDpYP3QVDVEoP3kvc60TcVOThGnmldUUsSgzcDiYeg5Wbyhxc2ClzKcnutQxi95wmyoPdXIJW/5aE4SSmRELOtr26UHjjBMvBlHL8pyq1l7fE/uBfGlXneAi/A7ugFYtNXTYc7++lBmtB27kXprScRCquG1Dyzi+q7N0xx2cwT8Wu2PktVhL0CfBotUfn7sNtfG3kkgoD97ByGm4PLt3m3Bnpz/kWrxapyvbevFkw5/ipVeyMPnWjYnNqqo/JGnpYDkTdIf0J6mJlGk5zERF76E35q7jK5EacwuWThqaGahk4m8wFvk90MflTh/XSn1KcY9Jamm5aIjuz7brT3YwtZzzscmjAlK9LYRqZOWzC1TMwIWtowXKH/3CBOWWt3QUrRfSFbTObxHKqvBB1b/ubDrSNNHYM21VY8fdrGYq81fefkXyyTldM3XC2ZBtIGYehK8zMHAGgir0oldMhoKa9UQVguMlWRrUvyOlI7Q79/MBV1By1UCVtp7TRjjlqV/My1uEfdfzn22C0ERvuQGum/4HclX+sfQ+EDDP9iI98rv0f4YgGy/7qCG/1fl2w8SN84NhGbnoTo4EyK+J+bd5JNeXdfTj35YukJiKtNMSCmlnUwDjU1KZ4VTBMXTn/mhqPNRSyCgxgAnJy5BX2aouU1oNDyhFLdJaZf8xXBriVy7j3iKIx3cTCBsx+GkxwSgnyWruzuFEULuHXl6HOl8xdW/zZOlLl8K1i4RGn0HTerky4KLe14StCyo4B8EwpPIs8qTbz57XKfeo2mYYyDLBnkt+2SKGJQ/al9Fjb2rI/DMZrSaBUAohuH8cLXsvi9xEZ2RzHec+Aq3W1GlU/ZdKk4VGO8WpzpxKow0S5EgThmoAZMuxsIFqhUD3ho+fxut6gAkj5zMVd5EabBaJEolxf4YYQ5y3xwMYWYWbBvxr6iEUjm73Re62nlFjob+naUcOevoiWmgF3/m15Z3WMKToFvnXMxObwzZnJhupanybM/UraFKnUVS8QtAHp71wnyc6EYA2/JEsM5TAH1L8HzFjIuOv20T8nn0gFPl171HDmmoO8oFJpT+blECpuWGTqh3ExBqocPgcRDRpoqP+3S1Opdf7/etghsDiYikOV2RZ73cTBGw0O0ih566tSooYRtG5Vypjh075dRsw09WSqya39XEfAq5SJAkUvcFGY7N8b7UieQ0P92IVxCUqYc46KdL+lyRN+w3JzI2eNh5vCTHDKoMAj8q7kGSCsH34zTOftp1999PKSAUiSGBg8W/sZ68wtJyJ+/Lg6AjuxzA+9d1nmMivYrSk1v9TQdopIDJaynTf6a1AUrOYRzyH7dt4bHYrgsWjBNNBzeOwMsefnOH7IIfMTc4rJP4nU25TGN6NmWSyctCGa0g/yXp5m85pafCKtIg==
KEYS
}

# verify_sums checks SHA256SUMS against SHA256SUMS.sig: the composite
# signature of sparrow.compat.signatures, an ML-DSA-65 signature and an
# Ed25519 one over M' = "CompositeAlgorithmSignatures2025" "COMPSIG-MLDSA65-
# Ed25519-SHA512" len(ctx) ctx SHA-512(SHA256SUMS), with ctx the release
# context (28 bytes, \034). A release without the file, or a machine
# without openssl 3.5, says so and goes on with the checksums alone; a
# signature no embedded key made stops the install.
verify_sums() {
  code=$(curl -sSL --retry 3 --connect-timeout 20 --max-time 60 -o "$work/SHA256SUMS.sig" -w '%{http_code}' "$url/SHA256SUMS.sig") && rc=0 || rc=$?
  # 404 on a server, 37 for a file:// url that isn't there.
  if [ "$rc" = 37 ] || { [ "$rc" = 0 ] && [ "$code" = 404 ]; }; then
    warn "the release has no SHA256SUMS.sig; only its checksums were checked"
    return 0
  fi
  # 000 is what curl says of a file:// url it read.
  if [ "$rc" != 0 ] || { [ "$code" != 200 ] && [ "$code" != 000 ]; }; then fail "could not download $url/SHA256SUMS.sig"; fi
  ossl=$(openssl version 2>/dev/null | sed -n 's/^OpenSSL \([0-9]*\)\.\([0-9]*\).*/\1 \2/p') || ossl=
  ossl=${ossl:-0 0}
  if [ "${ossl% *}" -lt 3 ] || { [ "${ossl% *}" -eq 3 ] && [ "${ossl#* }" -lt 5 ]; }; then
    warn "openssl 3.5 or newer is needed to check SHA256SUMS.sig; only the checksums were checked"
    return 0
  fi
  v=$work/verify
  mkdir -p "$v"
  sig=$(sed -n 's/^mldsa65-ed25519 \([A-Za-z0-9+\/=]*\)$/\1/p' "$work/SHA256SUMS.sig")
  printf %s "$sig" | base64 -d > "$v/sig" 2>/dev/null || sig=
  [ -n "$sig" ] && [ "$(wc -c < "$v/sig")" -eq 3373 ] || fail "SHA256SUMS.sig is not a signature of this release (refusing it)"
  head -c 3309 "$v/sig" > "$v/sig.mldsa"
  tail -c 64 "$v/sig" > "$v/sig.ed"
  { printf 'CompositeAlgorithmSignatures2025COMPSIG-MLDSA65-Ed25519-SHA512\034aiviarium release SHA256SUMS'
    openssl dgst -sha512 -binary "$work/SHA256SUMS"; } > "$v/rep"
  release_keys | while read -r name key; do
    [ "$name" = mldsa65-ed25519 ] || continue
    printf %s "$key" | base64 -d > "$v/key"
    { printf '\060\202\007\262\060\013\006\011\140\206\110\001\145\003\004\003\022\003\202\007\241\000'; head -c 1952 "$v/key"; } > "$v/mldsa.der"
    { printf '\060\052\060\005\006\003\053\145\160\003\041\000'; tail -c 32 "$v/key"; } > "$v/ed.der"
    # Both halves must verify.
    if openssl pkeyutl -verify -pubin -keyform DER -inkey "$v/mldsa.der" -rawin -in "$v/rep" -sigfile "$v/sig.mldsa" \
         -pkeyopt context-string:COMPSIG-MLDSA65-Ed25519-SHA512 >/dev/null 2>&1 &&
       openssl pkeyutl -verify -pubin -keyform DER -inkey "$v/ed.der" -rawin -in "$v/rep" -sigfile "$v/sig.ed" >/dev/null 2>&1; then
      touch "$v/ok"
    fi
  done
  [ -e "$v/ok" ] || fail "SHA256SUMS.sig is not a signature of this release's SHA256SUMS by a trusted key (refusing it)"
}

get "$asset"
get SHA256SUMS
verify_sums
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
