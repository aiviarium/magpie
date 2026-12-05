#!/bin/sh
# install.sh against a release with and without SHA256SUMS.sig, and with and
# without openssl 3.5. The fixtures in testdata/install are signed with a
# throwaway key (keys.txt), which the copy of install.sh under test trusts
# instead of the org's. Run it where openssl is 3.5 or newer (Alpine 3.22,
# macOS with Homebrew, Ubuntu 26.04); elsewhere the cases that need it skip.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
fx=$here/testdata/install
work=$(mktemp -d "${TMPDIR:-/tmp}/test-install.XXXXXX")
trap 'rm -rf "$work"' EXIT

failures=0
bad() { printf 'FAIL: %s\n' "$1"; failures=$((failures + 1)); }

# The copy of install.sh that trusts the fixture key.
awk -v keys="$fx/keys.txt" '
  /^KEYS$/ { skip = 0 }
  !skip { print }
  /cat <<.KEYS.$/ { skip = 1; while ((getline line < keys) > 0) if (line !~ /^#/) print line }
' "$here/../install.sh" > "$work/install-fixture.sh"

# A release folder: the fixture's files, the program under each name, and
# the signature as the case says (good, none, tampered, malformed).
release() {
  d=$work/$1; rm -rf "$d"; mkdir -p "$d"
  cp "$fx/SHA256SUMS" "$d/SHA256SUMS"
  for n in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64; do cp "$fx/asset" "$d/magpie-$n"; done
  case $2 in
    good) cp "$fx/SHA256SUMS.sig" "$d/" ;;
    none) ;;
    tampered) cp "$fx/SHA256SUMS.sig" "$d/"; echo "# not what was signed" >> "$d/SHA256SUMS" ;;
    malformed) echo "not a signature" > "$d/SHA256SUMS.sig" ;;
  esac
}

# install SCRIPT RELEASE: runs it; the output is in $work/out, the status in
# $rc, and bin/magpie exists when it installed.
install() {
  rm -rf "${work:?}/bin" "${work:?}/out"
  rc=0
  MAGPIE_DOWNLOAD_URL="file://$work/$2" MAGPIE_INSTALL_DIR="$work/bin" sh "$1" > "$work/out" 2>&1 || rc=$?
}

# expect NAME STATUS WARNING: the install succeeded (ok) or was refused
# (refused), and its output has WARNING or, for none, no warning.
expect() {
  case $2 in
    ok) [ "$rc" = 0 ] && [ -x "$work/bin/magpie" ] || bad "$1: not installed ($(cat "$work/out"))" ;;
    refused) [ "$rc" != 0 ] && [ ! -e "$work/bin/magpie" ] || bad "$1: not refused" ;;
  esac
  if [ "$3" = none ]; then
    ! grep -q 'warning' "$work/out" || bad "$1: unexpected warning: $(cat "$work/out")"
  else
    grep -q "$3" "$work/out" || bad "$1: no warning about $3: $(cat "$work/out")"
  fi
}

ossl=$(openssl version 2>/dev/null | sed -n 's/^OpenSSL \([0-9]*\)\.\([0-9]*\).*/\1 \2/p')
ossl=${ossl:-0 0}
if [ "${ossl% *}" -gt 3 ] || { [ "${ossl% *}" -eq 3 ] && [ "${ossl#* }" -ge 5 ]; }; then
  release signed good;    install "$work/install-fixture.sh" signed;    expect "signed" ok none
  release unsigned none;  install "$work/install-fixture.sh" unsigned;  expect "no signature" ok 'no SHA256SUMS.sig'
  release tampered tampered; install "$work/install-fixture.sh" tampered; expect "tampered sums" refused 'not a signature of this release'
  release malformed malformed; install "$work/install-fixture.sh" malformed; expect "malformed signature" refused 'not a signature of this release'
  # Signed with another key than the script trusts: the org's, in install.sh.
  install "$here/../install.sh" signed; expect "untrusted key" refused 'not a signature of this release'
else
  printf 'skip: the cases that need openssl 3.5 (this one is %s)\n' "$(openssl version 2>/dev/null || echo none)"
fi

# Without openssl 3.5, as a shim that says it is 3.0: the checksums alone.
mkdir -p "$work/shim"
cat > "$work/shim/openssl" <<'SHIM'
#!/bin/sh
[ "$1" = version ] && echo "OpenSSL 3.0.13 30 Jan 2024 (Library: OpenSSL 3.0.13 30 Jan 2024)"
exit 1
SHIM
chmod +x "$work/shim/openssl"
PATH="$work/shim:$PATH"
release old good; install "$work/install-fixture.sh" old; expect "openssl 3.0" ok 'openssl 3.5 or newer'
release oldtampered tampered; install "$work/install-fixture.sh" oldtampered; expect "openssl 3.0, tampered" ok 'openssl 3.5 or newer'

[ "$failures" = 0 ] && echo "ok: install.sh checks SHA256SUMS.sig"
[ "$failures" = 0 ]
