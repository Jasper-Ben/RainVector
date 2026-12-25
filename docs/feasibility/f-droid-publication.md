<!-- SPDX-License-Identifier: MIT -->

# F-Droid main-repository publication

This note describes F-Droid's published policy and workflow, not an assessment
of RainVector's readiness. Checked 2026-12-25. The main repository and an
independently operated F-Droid-compatible repository are different publication
routes; the former is subject to F-Droid's review and build policy.

## Nix, tools and dependencies

**Nix is not categorically prohibited.** The [inclusion policy](https://f-droid.org/docs/Inclusion_Policy/)
explicitly says prebuilt FLOSS binaries from the Nix cache, as well as certain
other ecosystems and tools not in Debian, *can* be acceptable; it prefers
Debian-packaged dependencies where possible. That is conditional acceptance of
a source of binaries, not a guarantee that a particular Nix derivation, cache,
package, or Nix-based build recipe will be accepted or supported by the build
server. The same policy requires a FLOSS build toolchain, prohibits proprietary
build tools, and permits official Android SDK, Flutter SDK and Hermes prebuilts
as stated exceptions. Keep a Debian-based recipe as a practical option, not as
a claimed rule that upstream development must avoid Nix.

The policy requires public source and FLOSS application code and dependencies.
Binary dependencies should be compiled from source or sourced under the listed
trusted-source exceptions; listed Maven repositories do not make a library free
by themselves. Proprietary tracking, advertising and analytics libraries are
forbidden. Non-functional assets have some licensing flexibility but must have
valid licenses and be redistributable. See the [policy](https://f-droid.org/docs/Inclusion_Policy/)
and [developer dependency FAQ](https://f-droid.org/docs/FAQ_-_App_Developers/#which-libraries-and-dependencies-are-good-to-use).

Builds run in a fresh, disposable Debian-based VM isolated from the signing
environment, not in the developer's local shell. The [build server guide](https://f-droid.org/docs/Build_Server_Setup/)
describes this isolation; it does **not** establish that the entire build has no
network access. The [metadata reference](https://f-droid.org/docs/Build_Metadata_Reference/#build_prebuild)
allows preparation before scanning, requires actual compilation in `build`, and
supports source libraries and Gradle builds; the policy permits downloads from
specified trusted sources. Thus neither a blanket offline-build mandate nor
unrestricted network fetching follows from these sources. Dependency acquisition,
cache availability, source provenance and any proposed recipe need validation
with F-Droid's build environment and reviewers. `scanignore` is for exceptional,
justified cases, not a way to make non-compliant dependencies acceptable
([reference](https://f-droid.org/docs/Build_Metadata_Reference/#build_scanignore)).

## Inclusion and metadata

F-Droid reviews source, licenses, dependencies, buildability, anti-features and
functionality. The [policy](https://f-droid.org/docs/Inclusion_Policy/) asks
for active maintenance, usefulness, a distinct application ID and ordinarily
six months of public development, with specified exceptions. It also says F-Droid
does not sign up for API keys and that keys supplied to builds are included in
binary and source releases. Anti-features are disclosures and do not necessarily
prevent inclusion; reviewers retain discretion.

The [submission guide](https://f-droid.org/docs/Submitting_to_F-Droid_Quick_Start_Guide/)
asks for a public source repository, release tags, and upstream listing metadata
(descriptions and graphics in a supported Fastlane/Triple-T layout; the tools
are not required). Each release's `versionName` and `versionCode` should match
the tagged source. F-Droid's separate `fdroiddata/metadata/<applicationId>.yml`
contains descriptive fields, source location, per-version build recipes and
update checking; the [reference](https://f-droid.org/docs/Build_Metadata_Reference/#build_commit)
prefers full commit hashes for build entries. Automatic update detection reads
version data without executing Gradle, so dynamically calculated values need
special consideration ([guide](https://f-droid.org/docs/Submitting_to_F-Droid_Quick_Start_Guide/#autoupdate-configuration)).

## Signing and submission

Normally F-Droid builds the APK from source and signs it with its own per-app
key. Android generally requires matching signing identity for in-place updates;
switching between independently signed distributions may require uninstalling,
which removes app-private data. Reproducible builds are encouraged but not
required. To publish an upstream-signed APK, F-Droid must independently rebuild
and verify it; the documented exclusive-upstream approach uses `Binaries` (or
`binary`) and `AllowedAPKSigningKeys` and skips publication on mismatch. The
[reproducible-build guide](https://f-droid.org/docs/Reproducible_Builds/)
also documents a dual-signature approach. See the [signing FAQ](https://f-droid.org/docs/FAQ_-_App_Developers/#what-about-signing).

For submission, prepare and test an `fdroiddata` metadata merge request, or file
an entry in the [Requests for Packaging tracker](https://gitlab.com/fdroid/rfp/-/issues).
The [quick-start guide](https://f-droid.org/docs/Submitting_to_F-Droid_Quick_Start_Guide/)
describes `fdroid lint`, `fdroid rewritemeta`, local or CI builds, and review.
After acceptance, F-Droid's build and publication cycle is separate from the
merge; timing is not guaranteed. Respond to reviewer feedback and monitor build
logs rather than treating a passing local build as inclusion approval.
