#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Tests for the deterministic seams of the release pipeline (issue #35):
#
#   * tools/android-version.sh    the versionCode mapping and its monotonic
#                                 guard — the rule that decides whether an
#                                 installed APK can be upgraded
#   * tools/android-verify-apk.sh the APK verification: signer fingerprint,
#                                 package identity, version fields — fail
#                                 closed, never publish an APK that lies
#   * tools/android-signing-provision.sh
#                                 signing-identity provisioning: the keystore,
#                                 its PGP-encrypted backup, the GitHub secrets
#                                 — and the refusal to silently replace any
#
# External tools are the ones the real release would call (apksigner, keytool,
# gh): where the host cannot run them, the test supplies a stub that speaks
# the documented output shape, so what is under test is the decision logic —
# parse, compare, refuse. gpg is real, because the encryption of the backup
# is the point of that seam.
#
#   bash tools/android-release-test.sh
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

fails=0
checks=0
pass() { checks=$((checks + 1)); printf 'ok: %s\n' "$*"; }
fail() {
    fails=$((fails + 1))
    printf 'FAIL: %s\n' "$*" >&2
}

# assert_eq <what> <expected> <actual>
assert_eq() {
    if [[ $2 == "$3" ]]; then pass "$1"; else fail "$1 (expected '$2', got '$3')"; fi
}

# run <cmd...> — capture stdout+stderr and the exit status without dying.
run() {
    out='' status=0
    out=$("$@" 2>&1) || status=$?
    return $status
}

# --- seam: android-version.sh --------------------------------------------------

version_tool=tools/android-version.sh

expect_code() { # expect_code <semver> <expected code>
    if run "$version_tool" code "$1"; then
        assert_eq "code($1)" "$2" "$out"
    elif [[ $2 == refuse ]]; then
        pass "code($1) refused"
    else
        fail "code($1) failed (expected $2): $out"
    fi
    return 0
}

expect_code '0.2.0' 200099
expect_code '1.0.0' 100000099
expect_code '0.2.1' 200199
expect_code '0.3.0' 300099
expect_code '0.10.0' 1000099
expect_code '1.2.34' 100203499
# Prereleases sit strictly below their target release and above everything
# published before it; alpha < beta < rc < stable at every candidate number.
expect_code '0.3.0-alpha.1' 300000
expect_code '0.3.0-alpha.2' 300001
expect_code '0.3.0-beta.1' 300025
expect_code '0.3.0-rc.1' 300050
expect_code '0.3.0-rc.2' 300051
expect_code '0.3.0-rc.25' 300074
# 1.1.0's alpha must outrank 1.0.0 stable: prerelease of the next release
# still strictly increases across published releases.
expect_code '1.1.0-alpha.1' 100100000
# Build metadata is not part of the identity it encodes.
expect_code '1.2.3+build.7' 100200399
# Outside Android's allowed range, or outside the mapping's documented
# bands: refuse rather than publish a code that cannot install or collides.
expect_code '22.0.0' refuse
expect_code '2147483648.0.0' refuse
expect_code '1.2.1000' refuse
expect_code '0.3.0-rc.0' refuse
expect_code '0.03.0' refuse
expect_code '0.3.0-rc.26' refuse
expect_code '0.1000.0' refuse
expect_code '1.2' refuse
expect_code '1.2.3.4' refuse
expect_code 'v1.2.3' refuse
expect_code 'dev' refuse
# The exact edges of the documented range, and the zero code that 0.0.0
# would claim — bounded before arithmetic, so a wrapped integer cannot
# sneak past the ceiling.
expect_code '21.474.835' 2147483599
expect_code '21.474.836' refuse
expect_code '22.999.999' refuse
expect_code '0.0.0-alpha.1' refuse
expect_code '0.3.0-rc.01' refuse
expect_code '9999999999999999999999.0.0' refuse
expect_code '0.3.0-rc.0000000000000000000000001' refuse

# versionName: the plain semver, metadata stripped — what the APK badge
# prints and what `rainvector --version`-style honesty is checked against.
expect_name() {
    if run "$version_tool" name "$1"; then
        assert_eq "name($1)" "$2" "$out"
    elif [[ $2 == refuse ]]; then
        pass "name($1) refused"
    else
        fail "name($1) failed (expected '$2'): $out"
    fi
    return 0
}
expect_name '0.2.0' '0.2.0'
expect_name '1.2.3+build.7' '1.2.3'
expect_name '1.0.0-rc.2+build.4' '1.0.0-rc.2'
expect_name 'dev' refuse

# check: the new code must exceed every code a version tag already claimed.
expect_check() { # expect_check <ok|refuse> <semver> <tag…>
    local want=$1 v=$2
    shift 2
    if run "$version_tool" check "$v" "$@"; then
        [[ $want == ok ]] && pass "check $v over [$*]" || fail "check $v over [$*] passed, expected refusal: $out"
    else
        [[ $want == refuse ]] && pass "check $v over [$*] refused" || fail "check $v over [$*] failed: $out"
    fi
    return 0
}
expect_check ok '0.3.0' v0.1.0 v0.2.0
# Republishing (or retrying) a version whose own tag is the only tag is not
# a downgrade: the version's own tag is excluded from the comparison.
expect_check ok '0.2.0' v0.2.0
expect_check ok '0.3.0-rc.1' v0.2.0
expect_check refuse '0.2.1' v0.3.0-rc.1
expect_check ok '0.3.0' v0.2.0 v0.1-cache-preview
expect_check refuse '22.0.0' v0.2.0
# and a same-number tag carrying build metadata is the same claim, not a
# competing publication.
expect_check ok '0.3.0' v0.3.0 v0.2.0
expect_check ok '0.3.0' v0.3.0+build7 v0.2.0

# --- seam: android-verify-apk.sh -----------------------------------------------

verify_tool=tools/android-verify-apk.sh
stub=$(mktemp -d)
trap 'rm -rf "$stub"' EXIT

# Stub the APK-reading tools: each replays a canned answer kept in a file the
# test writes, so the script under test parses what the real apksigner/aapt2
# print, and the test decides what the APK "is".
cat >"$stub/apksigner" <<'EOF'
#!/usr/bin/env bash
cat "$STUB_APKSIGNER"
exit "${STUB_APKSIGNER_STATUS:-0}"
EOF
cat >"$stub/aapt2" <<'EOF'
#!/usr/bin/env bash
cat "$STUB_BADGING"
EOF
chmod +x "$stub/apksigner" "$stub/aapt2"
printf 'Dev keystore not found. Run "avd manager" etc\n' >"$stub/unsigned.txt"
: >"$stub/fake.apk"

# The canned answers for a well-made release APK.
cat >"$stub/good-certs.txt" <<'EOF'
Signer #1 certificate DN: CN=RainVector Release, O=RainVector, C=NL
Signer #1 certificate SHA-256 digest: ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56
Signer #1 certificate SHA-1 digest: 01aabb
Signer #1 certificate MD5 digest: deadbeef
EOF
cat >"$stub/good-badging.txt" <<'EOF'
package: name='dev.rainvector.app' versionCode='203099' versionName='0.3.0' platformBuildVersionName='15' compileSdkVersion='35'
sdkVersion:'30'
targetSdkVersion:'35'
application-label:'RainVector'
EOF
# The same badge with one field lying.
sed 's/203099/203098/' "$stub/good-badging.txt" >"$stub/bad-code.txt"
sed 's/versionName=.0.3.0./versionName='"'"'0.3.0-rc.1'"'"'/' "$stub/good-badging.txt" >"$stub/bad-name.txt"
sed 's/dev.rainvector.app/com.evil.rainvector/' "$stub/good-badging.txt" >"$stub/bad-package.txt"
verify_apk() { # verify_apk <ok|refuse> <certs-file> <badging-file> <status> <args…>
    local want=$1 certs=$2 badging=$3 status=$4
    shift 4
    if STUB_APKSIGNER=$certs STUB_BADGING=$badging STUB_APKSIGNER_STATUS=$status \
        APKSIGNER_BIN="$stub/apksigner" AAPT2_BIN="$stub/aapt2" \
        run "$verify_tool" "$stub/fake.apk" "$@"; then
        [[ $want == ok ]] && pass "verify-apk [$*] passed" || fail "verify-apk [$*] passed, expected refusal: $out"
    else
        [[ $want == refuse ]] && pass "verify-apk [$*] refused" || fail "verify-apk [$*] failed: $out"
    fi
    return 0
}
good_args=(--fingerprint ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56 \
    --version-name 0.3.0 --version-code 203099)
verify_apk ok "$stub/good-certs.txt" "$stub/good-badging.txt" 0 "${good_args[@]}"
# Build-tools 37 reports the signing scheme before the signer.
sed 's/^Signer #1 /V3.0 Signer: /' "$stub/good-certs.txt" >"$stub/v3-certs.txt"
sed 's/^Signer #1 /V2 Signer: /' "$stub/good-certs.txt" >"$stub/v2-certs.txt"
verify_apk ok "$stub/v3-certs.txt" "$stub/good-badging.txt" 0 "${good_args[@]}"
verify_apk ok "$stub/v2-certs.txt" "$stub/good-badging.txt" 0 "${good_args[@]}"
# A lowercase/uppercase hex difference is the same fingerprint.
verify_apk ok "$stub/good-certs.txt" "$stub/good-badging.txt" 0 \
    --fingerprint AB34EF56AB34EF56AB34EF56AB34EF56AB34EF56AB34EF56AB34EF56AB34EF56 \
    --version-name 0.3.0 --version-code 203099
# A valid signature by a different key must fail, though apksigner itself is happy.
verify_apk refuse "$stub/good-certs.txt" "$stub/good-badging.txt" 0 \
    --fingerprint 0000ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56 \
    --version-name 0.3.0 --version-code 203099
# An unsigned (or debug-fallback) APK: apksigner says no.
verify_apk refuse "$stub/unsigned.txt" "$stub/good-badging.txt" 1 "${good_args[@]}"
# Lying version fields: the badge must say the release it is.
verify_apk refuse "$stub/good-certs.txt" "$stub/bad-code.txt" 0 "${good_args[@]}"
verify_apk refuse "$stub/good-certs.txt" "$stub/bad-name.txt" 0 "${good_args[@]}"
# A different package identity is a different app, even under the right key.
verify_apk refuse "$stub/good-certs.txt" "$stub/bad-package.txt" 0 "${good_args[@]}"
# Two signers is not the one release identity.
cat >"$stub/two-signers.txt" <<'EOF'
Signer #1 certificate SHA-256 digest: ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56
Signer #2 certificate SHA-256 digest: ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56
EOF
verify_apk refuse "$stub/two-signers.txt" "$stub/good-badging.txt" 0 "${good_args[@]}"
sed -E 's/^Signer #([0-9]+) /V2 Signer #\1: /' "$stub/two-signers.txt" >"$stub/two-v2-signers.txt"
verify_apk refuse "$stub/two-v2-signers.txt" "$stub/good-badging.txt" 0 "${good_args[@]}"
# No certificate or a malformed digest must not be accepted.
printf 'V3.0 Signer: certificate DN: CN=Test\n' >"$stub/no-digest.txt"
printf 'V3.0 Signer: certificate SHA-256 digest: invalid\n' >"$stub/bad-digest.txt"
verify_apk refuse "$stub/no-digest.txt" "$stub/good-badging.txt" 0 "${good_args[@]}"
verify_apk refuse "$stub/bad-digest.txt" "$stub/good-badging.txt" 0 "${good_args[@]}"
# Missing facts are failures, not defaults: no fingerprint to compare against
# is an unverified APK.
verify_apk refuse "$stub/good-certs.txt" "$stub/good-badging.txt" 0 \
    --version-name 0.3.0 --version-code 203099
verify_apk refuse "$stub/good-certs.txt" "$stub/good-badging.txt" 0 \
    --fingerprint ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56ab34ef56

# --- seam: android-signing-provision.sh ----------------------------------------

provision_tool=tools/android-signing-provision.sh
pg=$(mktemp -d)
trap 'rm -rf "$stub" "$pg"' EXIT

# A maintainer workstation, simulated honestly: gpg is the real one with a
# test identity whose public key stands in for .keystore/public-key.asc;
# keytool and gh are stubs that record every invocation, so "credentials
# never enter a command line or a log" is an assertion, not a promise.
export GNUPGHOME=$pg/gnupg
mkdir -p "$GNUPGHOME"
gpg --batch --pinentry-mode loopback --passphrase '' --quick-generate-key \
    'Release Backup <backup@example.invalid>' default default never >/dev/null 2>&1

sandbox=$pg/repo
mkdir -p "$sandbox/.keystore"
gpg --armor --export >"$sandbox/.keystore/public-key.asc"

cat >"$stub/keytool" <<'EOF'
#!/usr/bin/env bash
printf 'keytool %s\n' "$*" >>"$KEYTOOL_LOG"
# find -keystore <path>
state=; for a in "$@"; do
    if [[ $state == ks ]]; then ks=$a; state=; fi
    [[ $a == -keystore ]] && state=ks
done
case $* in
    *-genkeypair*)
        printf 'IDENTITY-%s' "${KEYSTUB_SEQ:-1}" >"$ks"
        ;;
    *-exportcert*)
        sed 's/IDENTITY/CERT/' "$ks"
        ;;
esac
exit 0
EOF
cat >"$stub/gh" <<'EOF'
#!/usr/bin/env bash
printf 'gh %s\n' "$*" >>"$GH_LOG"
case $1 in
    secret)
        case $2 in
            list)
                [[ -f $GH_SECRETS ]] && cut -d= -f1 "$GH_SECRETS" | grep -v '^$' || true
                exit 0 ;;
            set)
                name=$3
                if [[ ${GH_FAIL_ON:-} == "$name" ]]; then
                    echo "gh: could not set $name (simulated outage)" >&2
                    exit 1
                fi
                value=$(cat)
                grep -v "^$name=" "$GH_SECRETS" 2>/dev/null >"$GH_SECRETS.new" || true
                mv "$GH_SECRETS.new" "$GH_SECRETS" 2>/dev/null || true
                printf '%s=%s\n' "$name" "$value" >>"$GH_SECRETS"
                exit 0 ;;
        esac ;;
esac
exit 0
EOF
chmod +x "$stub/keytool" "$stub/gh"

run_provision() {
    local argv
    read -r -a argv <<<"$1"
    out='' status=0
    out=$(KEYTOOL_LOG="$pg/keytool.log" GH_LOG="$pg/gh.log" GH_SECRETS="$pg/secrets" \
        PATH="$stub:$PATH" KEYSTORE_DIR="$sandbox/.keystore" \
        "${@:2}" bash "$provision_tool" "${argv[@]}" 2>&1) || status=$?
    [[ -f $pg/keytool.log ]] || : >"$pg/keytool.log"
    [[ -f $pg/gh.log ]] || : >"$pg/gh.log"
    [[ -f $pg/secrets ]] || : >"$pg/secrets"
    return $status
}

backup=$sandbox/.keystore/rainvector-release-signing-backup.tar.gz.gpg
ksfile=$sandbox/.keystore/rainvector-release-keystore.jks
# The stub keytool's certificate for alias N is the bytes CERT-N; the
# fingerprint published for identity 1 is its SHA-256.
want_fp=$(sha256sum <(printf 'CERT-1') | cut -d' ' -f1)

# First provision: keystore, encrypted backup beside it, all secrets set.
if run_provision provision; then
    pass 'provision succeeds on a fresh identity'
else
    fail "provision failed: $out"
fi
[[ -f $ksfile ]] && pass 'provision created the keystore' || fail 'provision left no keystore'
[[ -f $backup ]] && pass 'provision wrote the encrypted backup' || fail 'provision wrote no backup'
# No plaintext credential files are left behind in the keystore directory.
if grep -REq 'PASSWORD|storepass' "$sandbox/.keystore" --include='*.env' --include='*.json' --include='*credentials*' 2>/dev/null; then
    fail 'plaintext credentials left in .keystore'
else
    pass 'no plaintext credentials left in .keystore'
fi
# The backup decrypts to the keystore and the credentials.
b=$(mktemp -d)
if gpg --quiet --output "$b/backup.tar" --decrypt "$backup" 2>/dev/null && tar -tf "$b/backup.tar" >/dev/null 2>&1; then
    tar -xf "$b/backup.tar" -C "$b"
    pass 'the backup decrypts and unpacks'
    if cmp -s "$b/rainvector-release-keystore.jks" "$ksfile" 2>/dev/null ||
        cmp -s "$b/keystore/rainvector-release-keystore.jks" "$ksfile" 2>/dev/null; then
        pass 'the backup holds the very keystore it generated'
    else
        fail 'the backup does not hold the keystore it generated'
    fi
    cred=$(find "$b" -name 'credentials*' -o -name '*.env' | head -1)
    if [[ -n $cred ]] && grep -q 'KEYSTORE_PASSWORD=' "$cred" && grep -q 'KEY_ALIAS=' "$cred" &&
        grep -q 'CERT_FINGERPRINT=' "$cred"; then
        pass 'the backup carries the recovery credentials'
    else
        fail "the backup lacks the recovery credentials: $(tar -tf "$b/backup.tar")"
    fi
    assert_eq 'the backed-up fingerprint is the certificate hash' \
        "$want_fp" "$(sed -nE 's/RAINVECTOR_ANDROID_CERT_FINGERPRINT=//p' "$cred" | head -1)"
    stored_pw=$(sed -nE 's/RAINVECTOR_ANDROID_KEYSTORE_PASSWORD=//p' "$cred" | head -1)
    [[ -n $stored_pw ]] &&
        { grep -qF "$stored_pw" "$pg/keytool.log" && fail 'a password reached a keytool command line' ||
            pass 'no password ever reached a command line'; }
else
    fail 'the backup cannot be decrypted or unpacked'
fi
# The five secrets, by their documented names, with the keystore intact
# inside the base64 one.
for name in RAINVECTOR_ANDROID_KEYSTORE RAINVECTOR_ANDROID_KEYSTORE_PASSWORD \
    RAINVECTOR_ANDROID_KEY_ALIAS RAINVECTOR_ANDROID_KEY_PASSWORD \
    RAINVECTOR_ANDROID_CERT_FINGERPRINT; do
    grep -q "^$name=" "$pg/secrets" && pass "secret $name set" || fail "secret $name missing"
done
if base64 -d <(sed -nE 's/^RAINVECTOR_ANDROID_KEYSTORE=//p' "$pg/secrets") |
    cmp -s - "$ksfile"; then
    pass 'the keystore secret decodes to the keystore bytes'
else
    fail 'the keystore secret does not decode to the keystore bytes'
fi
got_fp=$(sed -nE 's/^RAINVECTOR_ANDROID_CERT_FINGERPRINT=//p' "$pg/secrets")
assert_eq 'the published fingerprint is the certificate SHA-256' "$want_fp" "$got_fp"
# keytool was told RSA 4096 and 10000 days, the documented identity.
grep -q 'genkeypair' "$pg/keytool.log" &&
    grep 'genkeypair' "$pg/keytool.log" | grep -q '4096' &&
    grep 'genkeypair' "$pg/keytool.log" | grep -q '10000' &&
    pass 'the identity is RSA 4096, 10000 days' || fail "keytool did not get the documented pins: $(cat "$pg/keytool.log")"

# A second provision must refuse: same identity or nothing.
before_backup=$(sha256sum "$backup") before_secrets=$(sha256sum "$pg/secrets")
if run_provision provision; then
    fail 'a second provision passed; it must refuse'
else
    pass 'a second provision refuses'
fi
[[ $before_backup == $(sha256sum "$backup") ]] &&
    pass 'the refusal left the backup alone' || fail 'the refusal replaced the backup'
[[ $before_secrets == $(sha256sum "$pg/secrets") ]] &&
    pass 'the refusal left the secrets alone' || fail 'the refusal rewrote the secrets'

# Configured secrets with no local backup (write-only state): refuse, too.
sandbox2=$pg/repo2
mkdir -p "$sandbox2/.keystore"
cp "$sandbox/.keystore/public-key.asc" "$sandbox2/.keystore/"
if out=$(KEYTOOL_LOG="$pg/keytool2.log" GH_LOG=/dev/null GH_SECRETS="$pg/secrets" \
    PATH="$stub:$PATH" KEYSTORE_DIR="$sandbox2/.keystore" \
    bash "$provision_tool" provision 2>&1); then
    fail 'provision overwrote existing secrets; it must refuse'
else
    pass 'provision refuses when the secrets already exist'
fi

# A publishing outage mid-secrets is a failed provisioning, not a partial one.
sandbox3=$pg/repo3
mkdir -p "$sandbox3/.keystore"
cp "$sandbox/.keystore/public-key.asc" "$sandbox3/.keystore/"
: >"$pg/secrets3"
if out=$(KEYTOOL_LOG=/dev/null GH_LOG=/dev/null GH_SECRETS="$pg/secrets3" GH_FAIL_ON=RAINVECTOR_ANDROID_KEY_ALIAS \
    PATH="$stub:$PATH" KEYSTORE_DIR="$sandbox3/.keystore" \
    bash "$provision_tool" provision 2>&1); then
    fail 'provision reported success through a gh failure'
else
    ! grep -qi 'provisioned\|success\|done' <<<"$out" &&
        pass 'a gh failure fails provisioning without a success claim' ||
        fail "provision claimed success through a gh failure: $out"
fi

# verify-backup: the holder proves the backup against the published identity.
if run_provision "verify-backup --fingerprint $want_fp"; then
    pass 'verify-backup confirms the published fingerprint'
else
    fail "verify-backup failed: $out"
fi
if run_provision "verify-backup --fingerprint 0000000000000000000000000000000000000000000000000000000000000000"; then
    fail 'verify-backup passed a foreign fingerprint'
else
    pass 'verify-backup refuses a foreign fingerprint'
fi
if run_provision verify-backup; then
    fail 'verify-backup passed without an expected fingerprint'
else
    pass 'verify-backup demands the expected fingerprint'
fi
cp "$backup" "$pg/backup-copy.gpg"
printf 'corrupted' >"$backup"
if run_provision "verify-backup --fingerprint $want_fp"; then
    fail 'verify-backup passed a corrupted backup'
else
    pass 'verify-backup refuses a corrupted backup'
fi
cp "$pg/backup-copy.gpg" "$backup"

# restore-secrets is the documented recovery path and needs the explicit
# confirmation plus the fingerprint proof.
if run_provision "restore-secrets --fingerprint $want_fp --confirm-recover"; then
    pass 'restore-secrets restores from the backup'
    grep -q '^RAINVECTOR_ANDROID_KEYSTORE=' "$pg/secrets" &&
        pass 'the restored keystore secret is in place' || fail 'restore-secrets set no keystore'
    assert_eq 'the restored fingerprint secret is the verified identity' "$want_fp" \
        "$(sed -nE 's/^RAINVECTOR_ANDROID_CERT_FINGERPRINT=//p' "$pg/secrets")"
else
    fail "restore-secrets failed: $out"
fi
if run_provision "restore-secrets --fingerprint $want_fp"; then
    fail 'restore-secrets ran without --confirm-recover'
else
    pass 'restore-secrets requires --confirm-recover'
fi
if run_provision "restore-secrets --fingerprint 1111111111111111111111111111111111111111111111111111111111111111 --confirm-recover"; then
    fail 'restore-secrets ran with the wrong identity'
else
    pass 'restore-secrets refuses when the backup is not the expected identity'
fi

# Encryption honours the public key file, not the maintainer's keyring:
# provisioning on a machine whose keyring never saw those keys still works,
# because the recipients were imported from .keystore/public-key.asc.
sandbox4=$pg/repo4
mkdir -p "$sandbox4/.keystore" "$pg/empty-keyring"
cp "$sandbox/.keystore/public-key.asc" "$sandbox4/.keystore/"
: >"$pg/secrets4"
# shellcheck disable=SC1007  # GH_FAIL_ON= is a deliberate empty assignment
if out=$(KEYTOOL_LOG=/dev/null GH_LOG=/dev/null GH_SECRETS="$pg/secrets4" GH_FAIL_ON= \
    PATH="$stub:$PATH" GNUPGHOME="$pg/empty-keyring" KEYSTORE_DIR="$sandbox4/.keystore" \
    bash "$provision_tool" provision 2>&1) &&
    gpg --output "$pg/dec4.tar" --decrypt "$sandbox4/.keystore/rainvector-release-signing-backup.tar.gz.gpg" 2>/dev/null &&
    tar -tf "$pg/dec4.tar" credentials.env >/dev/null 2>&1; then
    pass 'provision encrypts to the public key file alone, and the holder can decrypt'
else
    fail "provision on an empty keyring failed: $out"
fi

# Rotation is never a side effect of provisioning.
if run_provision rotate; then
    fail 'rotate ran without --confirm-rotation'
else
    pass 'rotate requires --confirm-rotation'
fi

printf '\n%d checks, %d failures\n' "$checks" "$fails"
exit "$fails"
