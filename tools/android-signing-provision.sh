#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Provisioning of the Android signing identity (issue #35). One identity
# signs every release; the same bytes and the same five GitHub secrets serve
# every release; and the same encrypted backup stands at the end of every
# recovery path. This script is run by a maintainer on a trusted machine —
# it creates the keystore, encrypts the backup to the PGP key in
# .keystore/public-key.asc, and configures the GitHub Actions secrets. It is
# never run by the release itself, and the release private key never lives
# in the repository: .keystore/ is gitignored, and what lives there after a
# provisioning is a keystore protected by its password and a ciphertext.
#
#   provision
#       First setup. Generates the release keystore (RSA 4096, 10000 days,
#       the rainvector-release alias), writes the encrypted backup beside
#       it, and sets the five secrets on the protected `release`
#       environment. Refuses — doing nothing at all — if a backup, a local
#       keystore, or any of the secrets already exists: those states belong
#       to `restore-secrets` and `rotate`, not to a casual rerun.
#   verify-backup --fingerprint <sha256>
#       Decrypts the backup (the corresponding PGP private key must be in
#       the local keyring) and proves its signing certificate is the
#       published fingerprint. Recovered credentials are never printed.
#   restore-secrets --fingerprint <sha256> --confirm-recover
#       Recovery: re-sets the five secrets from the verified backup. The
#       explicit confirmation stands because GitHub secrets are write-only:
#       what is replaced cannot be read back and compared.
#   rotate --confirm-rotation
#       Break-glass rotation: archives the old backup (it is never
#       discarded) and provisions a new identity. Users of older APKs cannot
#       upgrade across a rotated key — Android refuses it — so this is only
#       ever for a compromised key, and docs/releasing.md owns that story.
#
# Environment:
#   KEYSTORE_DIR           where the keystore and backup live
#                          (default: <repo>/.keystore)
#   KEYTOOL_BIN / GPG_BIN / GH_BIN
#                          the tools, for unusual machines
#   GH_ENVIRONMENT         the GitHub environment holding the secrets
#                          (default: release)
#   GH_REPOSITORY          owner/repo, when not inferred from `origin`
#
# The five secrets, on the `release` environment (docs/releasing.md):
#   RAINVECTOR_ANDROID_KEYSTORE            base64 of the keystore file
#   RAINVECTOR_ANDROID_KEYSTORE_PASSWORD   the keystore password
#   RAINVECTOR_ANDROID_KEY_ALIAS           rainvector-release
#   RAINVECTOR_ANDROID_KEY_PASSWORD        the key password
#   RAINVECTOR_ANDROID_CERT_FINGERPRINT    the expected certificate SHA-256,
#                                          what every release checks the APK
#                                          against — set independently of
#                                          the keystore use, so publishing
#                                          trusts the fingerprint and never
#                                          the key's own claims
#
# A credential never enters a command line, a log, or the repository:
# passwords reach keytool through -storepass:env/-keypass:env and reach gh
# through stdin; plaintext material exists only in a private scratch
# directory, shredded on the way out.
set -euo pipefail

umask 077

die() { printf 'android-signing-provision: %s\n' "$*" >&2; exit 1; }
say() { printf '\n==> %s\n' "$*"; }

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
dir=${KEYSTORE_DIR:-$REPO/.keystore}
keytool=${KEYTOOL_BIN:-keytool}
gpg=${GPG_BIN:-gpg}
gh=${GH_BIN:-gh}
environment=${GH_ENVIRONMENT:-release}
alias_name=rainvector-release
keystore=$dir/rainvector-release-keystore.jks
backup=$dir/rainvector-release-signing-backup.tar.gz.gpg
public_key=$dir/public-key.asc
secret_names=(RAINVECTOR_ANDROID_KEYSTORE RAINVECTOR_ANDROID_KEYSTORE_PASSWORD \
    RAINVECTOR_ANDROID_KEY_ALIAS RAINVECTOR_ANDROID_KEY_PASSWORD \
    RAINVECTOR_ANDROID_CERT_FINGERPRINT)

for tool in "$keytool" "$gpg" "$gh"; do
    command -v "$tool" >/dev/null || die "no '$tool' on PATH (KEYTOOL_BIN/GPG_BIN/GH_BIN name the tools)"
done
[[ -d $dir ]] || die "$dir does not exist; the public key belongs there before anything else"

# Scratch with the same 077 umask inherited: nothing written here is readable
# by anyone else, and everything written here is shredded, not deleted.
WORK=$(mktemp -d)
cleanup() {
    if command -v shred >/dev/null; then
        find "$WORK" -type f -exec shred -u {} + 2>/dev/null || true
    fi
    rm -rf "$WORK"
}
trap cleanup EXIT

gh_repo_args=()
if [[ -n ${GH_REPOSITORY:-} ]]; then
    gh_repo_args=(-R "$GH_REPOSITORY")
fi
gh_env_args=(-e "$environment")

# --- shared helpers ------------------------------------------------------------

new_password() { od -An -N24 -tx1 /dev/urandom | tr -d ' \n'; }

# recipient_fprs <keyring-file> — every non-revoked, unexpired,
# encryption-capable fingerprint the public keyring offers. The backup is
# encrypted to all of them, so any one holder of a corresponding private key
# can recover it.
recipient_fprs() {
    local home
    home=$WORK/pubring
    mkdir -p "$home"
    GNUPGHOME=$home "$gpg" --batch --quiet --import "$1" ||
        die "$1 holds no importable public key"
    # A `pub` line opens a key family; a revocation (a `rev` line, or the
    # `r` validity flag) or a past expiration date kills the whole family.
    # Within a live family, every `fpr` whose key carries the `e` capability
    # — primary or subkey — is a recipient.
    GNUPGHOME=$home "$gpg" --batch --with-colons --list-keys |
        awk -F: -v now="$(date +%s)" '
            function flush(   i) {
                if (fam && !revoked && !expired)
                    for (i = 1; i <= n; i++)
                        if (cap[i] ~ /e/) print fpr[i]
                fam = 0; revoked = 0; expired = 0; n = 0
            }
            $1 == "pub" { flush(); fam = 1; revoked = ($2 == "r")
                expired = ($9 != "" && $9 + 0 > 0 && $9 + 0 < now) }
            $1 == "rev" { revoked = 1 }
            $1 == "pub" || $1 == "sub" { lastcap = $12 }
            $1 == "fpr" { n++; fpr[n] = $10; cap[n] = lastcap }
            END { flush() }
        '
}

# fingerprint_of <keystore> <storepass-env-name> — the SHA-256 of the
# signing certificate, read back from the keystore, never from a file that
# merely claims it.
fingerprint_of() {
    local der=$WORK/cert.der
    # The DER goes to a file, never through a shell variable: binary data
    # loses its zero bytes that way, and a fingerprint of mutilated bytes
    # would match nobody.
    "$keytool" -exportcert -keystore "$1" -alias "$alias_name" \
        "-storepass:env" "$2" >"$der" ||
        die 'the keystore would not give up its certificate (wrong password?)'
    sha256sum <"$der" | cut -d' ' -f1
}

# decrypt_backup <dest-dir> — the backup unpacked; the PGP private key of
# one of its recipients must be in the local keyring.
decrypt_backup() {
    local dest=$1
    [[ -f $backup ]] || die "no backup at $backup; recovery without the encrypted backup is rotation, not restore"
    "$gpg" --batch --quiet --output "$WORK/backup.tar" --decrypt "$backup" 2>/dev/null ||
        die 'the backup will not decrypt: is the PGP private key of .keystore/public-key.asc in this keyring?'
    tar -xf "$WORK/backup.tar" -C "$dest" || die 'the backup unpacked as garbage'
    [[ -f $dest/rainvector-release-keystore.jks ]] || die 'the backup holds no keystore'
    [[ -f $dest/credentials.env ]] || die 'the backup holds no recovery credentials'
}

# read_credentials <credentials.env> — sets the recovered values silently.
RECOVERED_STOREPASS='' RECOVERED_KEYPASS='' RECOVERED_ALIAS='' RECOVERED_FINGERPRINT=''
read_credentials() {
    # Only the documented names are read, from a private file; nothing here
    # evaluates the file.
    RECOVERED_STOREPASS=$(sed -nE 's/^RAINVECTOR_ANDROID_KEYSTORE_PASSWORD=//p' "$1" | head -1)
    RECOVERED_KEYPASS=$(sed -nE 's/^RAINVECTOR_ANDROID_KEY_PASSWORD=//p' "$1" | head -1)
    RECOVERED_ALIAS=$(sed -nE 's/^RAINVECTOR_ANDROID_KEY_ALIAS=//p' "$1" | head -1)
    RECOVERED_FINGERPRINT=$(sed -nE 's/^RAINVECTOR_ANDROID_CERT_FINGERPRINT=//p' "$1" | head -1)
    [[ -n $RECOVERED_STOREPASS && -n $RECOVERED_KEYPASS && -n $RECOVERED_ALIAS ]] ||
        die 'the recovered credentials are incomplete'
}

# expect_fingerprint <fingerprint> — parse the --fingerprint argument value.
parse_expect=''
parse_expect_fingerprint() { # sets parse_expect from the flag list
    parse_expect=''
    while [[ $# -gt 0 ]]; do
        case $1 in
            --fingerprint) parse_expect=${2:-}; shift 2 ;;
            *) shift ;;
        esac
    done
    [[ $parse_expect =~ ^[0-9a-fA-F]{64}$ ]] ||
        die '--fingerprint <64 hex digits> is required: recovery proves the identity, not just the password'
    parse_expect=${parse_expect,,}
}

# existing_secrets <name…> — exit code 0 when any named secret is configured.
existing_secrets() {
    local listed name hit=0
    listed=$("$gh" secret list "${gh_repo_args[@]+"${gh_repo_args[@]}"}" "${gh_env_args[@]+"${gh_env_args[@]}"}" 2>/dev/null |
        awk '{print $1}') ||
        die 'gh could not list the current secrets; refusing without knowing what is already set'
    for name in "$@"; do
        if grep -qxF "$name" <<<"$listed"; then
            printf '%s\n' "secret $name is already configured" >&2
            hit=1
        fi
    done
    return $((1 - hit))
}

# set_secret <name> <file|-> — a secret value from a file (or stdin), never
# an argument, so it stays out of every process list.
set_secret() {
    "$gh" secret set "$1" "${gh_repo_args[@]+"${gh_repo_args[@]}"}" "${gh_env_args[@]+"${gh_env_args[@]}"}" <"$2"
}

# set_all_secrets <keystore> <credentials.env> — the five, in a documented
# order; any failure aborts, and the message names the retry path.
set_all_secrets() {
    local ks=$1 name
    base64 <"$ks" >"$WORK/keystore.b64"
    printf '%s' "$RECOVERED_ALIAS" >"$WORK/alias"
    printf '%s' "$RECOVERED_STOREPASS" >"$WORK/storepass"
    printf '%s' "$RECOVERED_KEYPASS" >"$WORK/keypass"
    printf '%s' "$RECOVERED_FINGERPRINT" >"$WORK/fingerprint"
    local -A files=([RAINVECTOR_ANDROID_KEYSTORE]="$WORK/keystore.b64"
        [RAINVECTOR_ANDROID_KEYSTORE_PASSWORD]="$WORK/storepass"
        [RAINVECTOR_ANDROID_KEY_ALIAS]="$WORK/alias"
        [RAINVECTOR_ANDROID_KEY_PASSWORD]="$WORK/keypass"
        [RAINVECTOR_ANDROID_CERT_FINGERPRINT]="$WORK/fingerprint")
    for name in "${secret_names[@]}"; do
        if ! set_secret "$name" "${files[$name]}"; then
            die "secret $name could not be set. Nothing was claimed; the keystore and backup are intact — retry the setup with: $0 restore-secrets --fingerprint <published fingerprint> --confirm-recover"
        fi
    done
    value=$("$gh" secret list "${gh_repo_args[@]+"${gh_repo_args[@]}"}" "${gh_env_args[@]+"${gh_env_args[@]}"}" 2>/dev/null || true)
    for name in "${secret_names[@]}"; do
        grep -q "^[[:space:]]*$name" <<<"$value" ||
            die "secret $name is not listed after being set; the environment is not configured as claimed"
    done
}

# generate_identity — the keystore itself, then its fingerprint; passwords
# only ever existed in the environment and the credentials file.
generate_identity() {
    local storepass
    storepass=$(new_password)
    # PKCS12 — keytool's default keystore type — stores one password for
    # the whole file: a distinct key password would be generated, warned
    # about, and ignored. One password, named twice, so the secret layout
    # keeps its meaning if the format ever allows the split.
    export RV_TMP_STOREPASS=$storepass RV_TMP_KEYPASS=$storepass
    rm -f "$keystore"
    "$keytool" -genkeypair -keystore "$keystore" -alias "$alias_name" \
        -keyalg RSA -keysize 4096 -validity 10000 \
        -storepass:env RV_TMP_STOREPASS -keypass:env RV_TMP_KEYPASS \
        -dname 'CN=RainVector Release, O=RainVector, C=NL' ||
        die 'keytool refused to generate the identity'
    RECOVERED_STOREPASS=$storepass RECOVERED_KEYPASS=$storepass RECOVERED_ALIAS=$alias_name
    # Read the certificate back while the password is still in the
    # environment: the fingerprint comes from the keystore's own key, not
    # from a claim beside it. It travels in the backup, so recovery can
    # restore all five secrets, not four and a gap.
    RECOVERED_FINGERPRINT=$(fingerprint_of "$keystore" RV_TMP_STOREPASS)
    printf 'RAINVECTOR_ANDROID_KEYSTORE_PASSWORD=%s\nRAINVECTOR_ANDROID_KEY_PASSWORD=%s\nRAINVECTOR_ANDROID_KEY_ALIAS=%s\nRAINVECTOR_ANDROID_CERT_FINGERPRINT=%s\n' \
        "$storepass" "$storepass" "$alias_name" "$RECOVERED_FINGERPRINT" >"$WORK/credentials.env"
    unset RV_TMP_STOREPASS RV_TMP_KEYPASS
}

# write_backup — keystore and credentials together, encrypted to every
# valid recipient of the public key; an encryption failure fails here,
# before any secret is touched.
write_backup() {
    [[ -f $public_key ]] || die "$public_key is missing; the backup must be encrypted to it, not to hope"
    mapfile -t recipients < <(recipient_fprs "$public_key")
    [[ ${#recipients[@]} -gt 0 ]] ||
        die "$public_key offers no valid encryption key; fix the public key before provisioning"
    local enc=() f
    for f in "${recipients[@]}"; do enc+=(-r "$f"); done
    # The two files travel together or the recovery is worthless.
    cp "$keystore" "$WORK/rainvector-release-keystore.jks"
    (cd "$WORK" && tar -cf "$WORK/payload.tar" rainvector-release-keystore.jks credentials.env) ||
        die 'could not assemble the backup payload'
    # Encrypt inside the throwaway home that the import created, not the
    # maintainer's default keyring: the public key file is the promise, and
    # a workstation running the gpg keyboxd service silently ignores an
    # explicit --keyring. Encryption must read exactly the home the import
    # built, wherever gpg's keys normally live.
    GNUPGHOME="$WORK/pubring" "$gpg" --batch --quiet --trust-model always \
        "${enc[@]}" --encrypt -o "$WORK/backup.gpg" "$WORK/payload.tar" ||
        die 'encryption of the backup failed; nothing was configured'
    # Structure check of the ciphertext: the packet dump must open with a
    # recipient packet (PKESK). The exit status cannot be the test — gpg
    # tries to decrypt while listing, and a machine that legitimately holds
    # only the public key (any maintainer who is not the key holder) must
    # still be able to verify that the bytes demand that key.
    packets=$("$gpg" --batch --list-packets "$WORK/backup.gpg" 2>&1) || true
    grep -q ':pubkey enc packet:' <<<"$packets" ||
        die 'the encrypted backup is not encrypted to a recipient key'
    grep -qE ':encrypted (data|packet)' <<<"$packets" ||
        die 'the encrypted backup carries no data'
    mv "$WORK/backup.gpg" "$backup"
    rm -f "$WORK/payload.tar"
}

# --- commands ------------------------------------------------------------------

cmd=${1:-}
shift || true

case $cmd in
    provision)
        if [[ -f $backup ]]; then
            die "a backup already exists at $backup. Provisioning will not replace a signing identity; recovery is restore-secrets, rotation is rotate."
        fi
        if [[ -f $keystore ]]; then
            die "a keystore already exists at $keystore. Provisioning generates one identity once; rotate replaces it deliberately."
        fi
        if existing_secrets "${secret_names[@]}"; then
            die "the signing secrets are already configured. GitHub secrets are write-only, so their current values cannot be trusted to match a new key; use restore-secrets (same identity) or rotate (compromise)."
        fi
        say 'Generating the release signing identity'
        generate_identity
        say 'Writing the encrypted backup to .keystore/'
        write_backup
        say 'Configuring the GitHub Actions secrets'
        set_all_secrets "$keystore" "$WORK/credentials.env"
        say "Provisioned one signing identity; certificate SHA-256: $RECOVERED_FINGERPRINT"
        printf 'Publish that fingerprint (docs/releasing.md), move a copy of the keystore and the backup into cold storage,\n'
        printf 'and remember: %s is gitignored and is NOT restored by a clone.\n' "$dir"
        ;;
    verify-backup)
        parse_expect_fingerprint "$@"
        say 'Decrypting the backup'
        d=$WORK/restore
        mkdir -p "$d"
        decrypt_backup "$d"
        read_credentials "$d/credentials.env"
        export RV_VERIFY_STOREPASS=$RECOVERED_STOREPASS
        got=$(fingerprint_of "$d/rainvector-release-keystore.jks" RV_VERIFY_STOREPASS)
        unset RV_VERIFY_STOREPASS
        if [[ $got != "$parse_expect" ]]; then
            die "the backup signed by $got, not the expected $parse_expect"
        fi
        say "Backup verified: certificate SHA-256 $got, matching the published fingerprint"
        ;;
    restore-secrets)
        confirmed=0
        for a in "$@"; do [[ $a == --confirm-recover ]] && confirmed=1; done
        parse_expect_fingerprint "$@"
        [[ $confirmed == 1 ]] ||
            die 'restore-secrets replaces write-only secrets; it needs --confirm-recover (see docs/releasing.md)'
        say 'Verifying the backup against the published fingerprint'
        d=$WORK/restore
        mkdir -p "$d"
        decrypt_backup "$d"
        read_credentials "$d/credentials.env"
        export RV_VERIFY_STOREPASS=$RECOVERED_STOREPASS
        got=$(fingerprint_of "$d/rainvector-release-keystore.jks" RV_VERIFY_STOREPASS)
        unset RV_VERIFY_STOREPASS
        [[ $got == "$parse_expect" ]] ||
            die "the backup is not the expected identity ($got ≠ $parse_expect); refusing to publish secrets for a key nobody vouched for"
        # The fingerprint secret is set to what was just verified against
        # the keystore's own certificate — not to what the file claimed.
        RECOVERED_FINGERPRINT=$got
        say 'Restoring the GitHub Actions signing secrets'
        set_all_secrets "$d/rainvector-release-keystore.jks" "$d/credentials.env"
        say 'Secrets restored from the verified backup'
        ;;
    rotate)
        confirmed=0
        for a in "$@"; do [[ $a == --confirm-rotation ]] && confirmed=1; done
        [[ $confirmed == 1 ]] ||
            die 'rotation strands every installed APK (Android will not upgrade across keys); it needs --confirm-rotation and the procedure in docs/releasing.md'
        if [[ -f $backup ]]; then
            archive=$dir/rainvector-release-signing-backup.$(date -u +%Y%m%dT%H%M%SZ).gpg
            mv "$backup" "$archive"
            printf 'The old backup is archived at %s — keep it with the old certificate for existing users.\n' "$archive"
        fi
        say 'Generating a replacement identity'
        generate_identity
        write_backup
        set_all_secrets "$keystore" "$WORK/credentials.env"
        say "Rotated; new certificate SHA-256: $RECOVERED_FINGERPRINT — publish it, and the fact that upgrades stop for old users"
        ;;
    '' | --help | -h)
        sed -n '2,60p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
        exit 0
        ;;
    *) die "unknown command '$cmd' (provision, verify-backup, restore-secrets, rotate)" ;;
esac
