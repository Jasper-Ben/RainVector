#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# The last gate before an APK joins a GitHub Release (issue #35): prove the
# bytes answer for the release they are about to be published under. The APK
# must carry a valid signature from the one release identity — a valid
# signature from any other key, a debug key, or none at all fails — must be
# the package it claims, and must state the release's version and the
# versionCode the release mapped it to. Nothing here trusts the build that
# produced the file; every fact is read back from the APK itself.
#
#   tools/android-verify-apk.sh <apk> \
#       --fingerprint <sha256-hex>   the expected signing certificate,
#                                    recorded independently of the keystore
#                                    (docs/releasing.md)
#       --version-name <X.Y.Z>       what the release names this build
#       --version-code <n>           what the release mapped that version to
#                                    (tools/android-version.sh)
#       [--package <id>]             default: the app's applicationId,
#                                    dev.rainvector.app
#
# The tools it reads the APK with are the SDK's own, overridable for odd
# shells: APKSIGNER_BIN (apksigner) and AAPT2_BIN (aapt2). A missing tool, a
# missing fact or an unparseable answer is a failure, never a default.
set -euo pipefail

die() { printf 'android-verify-apk: %s\n' "$*" >&2; exit 1; }

apk=${1:-}
[[ -n $apk && $apk != --* ]] || die 'usage: android-verify-apk.sh <apk> --fingerprint <hex> --version-name <v> --version-code <n> [--package <id>]'
shift
fingerprint='' want_name='' want_code='' want_package=dev.rainvector.app
while [[ $# -gt 0 ]]; do
    case $1 in
        --fingerprint) fingerprint=${2:-}; shift 2 ;;
        --package) want_package=${2:-}; shift 2 ;;
        --version-name) want_name=${2:-}; shift 2 ;;
        --version-code) want_code=${2:-}; shift 2 ;;
        *) die "unknown option '$1'" ;;
    esac
done
[[ -n $fingerprint ]] || die 'the expected signing-certificate fingerprint must be given; an APK no one can vouch for is not verified'
[[ -n $want_name ]] || die '--version-name must be given: a badge nobody compared is not a check'
[[ -n $want_code ]] || die '--version-code must be given: a badge nobody compared is not a check'
[[ $fingerprint =~ ^[0-9a-fA-F]{64}$ ]] ||
    die "'$fingerprint' is not a 64-digit SHA-256 fingerprint"
want_fingerprint=${fingerprint,,}
[[ -f $apk ]] || die "'$apk' is not a file"

apksigner=${APKSIGNER_BIN:-apksigner}
aapt2=${AAPT2_BIN:-aapt2}
command -v "$apksigner" >/dev/null || die 'no apksigner (set APKSIGNER_BIN)'
command -v "$aapt2" >/dev/null || die 'no aapt2 (set AAPT2_BIN)'

# 1. The signature exists, and whose key signed it.
if ! certs=$("$apksigner" verify --print-certs "$apk" 2>&1); then
    printf '%s\n' "$certs" >&2
    die 'apksigner rejects the APK: unsigned, corrupt, or an unsupported scheme — never publish it'
fi
# Build-tools 37 prefixes signer lines with the signature scheme; older
# apksigner releases use "Signer #1" without a scheme.
mapfile -t digests < <(grep -E '^(Signer #[0-9]+ |V[0-9]+(\.[0-9]+)? Signer( #[0-9]+)?: )certificate SHA-256 digest:' <<<"$certs" |
    sed -E 's/.*: //' | tr 'A-F' 'a-f')
[[ ${#digests[@]} -gt 0 ]] ||
    die 'apksigner verified the APK but named no certificate digest: nothing proves who signed it'
(( ${#digests[@]} == 1 )) ||
    die "the APK carries ${#digests[@]} signer digests; a release ships the one signing identity"
if [[ ${digests[0]} != "$want_fingerprint" ]]; then
    die "signed by ${digests[0]}, not the release identity $want_fingerprint — a valid signature from a different key still fails"
fi

# 2. The identity and the version the badge states.
badge=$("$aapt2" dump badging "$apk" 2>/dev/null | head -n1) ||
    die 'aapt2 cannot read the package line'
[[ $badge == package:* ]] || die "not a package line: '$badge'"
[[ $badge =~ name=\'([^\']*)\'\ versionCode=\'([^\']*)\'\ versionName=\'([^\']*)\' ]] ||
    die "the package line does not state name, versionCode and versionName: '$badge'"
got_package=${BASH_REMATCH[1]} got_code=${BASH_REMATCH[2]} got_name=${BASH_REMATCH[3]}
[[ $got_package == "$want_package" ]] ||
    die "package identity is '$got_package', not '$want_package'"
[[ $got_code == "$want_code" ]] ||
    die "versionCode is $got_code, not the mapped $want_code"
[[ $got_name == "$want_name" ]] ||
    die "versionName is '$got_name', not the release version '$want_name'"

printf 'verified: %s is %s@%s (%s), signed by %s\n' \
    "$(basename "$apk")" "$got_package" "$got_name" "$got_code" "$want_fingerprint"
